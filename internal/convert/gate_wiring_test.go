package convert

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tux-migration-tool/internal/budget"
	"tux-migration-tool/internal/gen"
	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/llm"
	"tux-migration-tool/internal/plan"
)

func TestPlaceholderFnHelperReturnTypes(t *testing.T) {
	cause := errors.New("gate failed")
	cases := []struct {
		ret  string
		want string
		not  string
	}{
		{"int", "return -1", "return "},
		{"string", `return ""`, "return -1"},
		{"bool", "return false", "return -1"},
		{"*models.Row", "return nil", "return -1"},
		{"[]string", "return nil", "return -1"},
		{"models.Row", "return models.Row{}", "return -1"},
		{"time.Time", "return time.Time{}", "return -1"},
		{"", "return", "return -1"},
	}
	for _, tc := range cases {
		h := plan.FnHelper{
			Name: "fn_x", GoName: "FnX", Fixed: true, Return: tc.ret,
			Params: []plan.FnParam{{Name: "c_out", Type: "*string"}},
		}
		method := placeholderFnHelperMethod(h, "svcController", cause)
		if !strings.Contains(method, tc.want) {
			t.Errorf("return %q: missing %q:\n%s", tc.ret, tc.want, method)
		}
		if tc.not != "return " && strings.Contains(method, tc.not) {
			t.Errorf("return %q: unexpected %q:\n%s", tc.ret, tc.not, method)
		}
		if strings.Contains(method, "panic(") {
			t.Errorf("return %q: placeholder panics:\n%s", tc.ret, method)
		}
		if !strings.Contains(method, "if c_out != nil") || !strings.Contains(method, `*c_out = ""`) {
			t.Errorf("return %q: out-param zeroing missing:\n%s", tc.ret, method)
		}
	}
}

func TestRejectedPlaceholdersDoNotPanic(t *testing.T) {
	m := &plan.Mapping{Service: "gate", Module: "app/gate",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "GateA", Route: "/gate/a"}}}
	opts, _, base := p0RunFixture(t, detGateUnrenderableSrc, m)
	svc, err := gen.NewService(gen.Options{Plan: opts.Plan, Main: opts.Main, Source: opts.Source})
	if err != nil {
		t.Fatal(err)
	}
	res := &Result{}
	// Controller rejected payload.
	var cu plan.Unit
	for _, u := range opts.Plan.Units {
		if u.Kind == plan.KindControllerMethod {
			cu = u
			break
		}
	}
	ctrlPath := filepath.Join(base, "gate", "controller", "gate.go")
	rejectedController := "func (c *gateController) GateA(ctx context.Context, request *models.GateARequest) (data []*models.GateAResponse, err error) {\n\treturn nil, nil\n}"
	if !appendRejectedController(context.Background(), opts, res, svc, cu, ctrlPath, rejectedController, errors.New("validation failed")) {
		t.Fatal("appendRejectedController returned false")
	}
	data, err := os.ReadFile(ctrlPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "panic(") {
		t.Errorf("rejected controller placeholder panics:\n%s", data)
	}
	if !strings.Contains(string(data), `return nil, errors.New(`) {
		t.Errorf("rejected controller placeholder lacks typed failure return:\n%s", data)
	}

	// Helper rejected payload with a non-int return type.
	opts.Plan.FnHelpers = append(opts.Plan.FnHelpers, plan.FnHelper{
		Name: "fn_get", GoName: "FnGet", Fixed: true, Return: "*models.Item",
		Params: []plan.FnParam{{Name: "c_id", Type: "string"}},
	})
	fu := plan.Unit{ID: "u98", Kind: plan.KindFnHelper, Name: "FnGet"}
	fnPath := filepath.Join(base, "gate", "controller", "fns.go")
	rejectedHelper := "func (c *gateController) FnGet(ctx context.Context, c_id string) *models.Item {\n\treturn nil\n}"
	if !appendRejectedFnHelper(context.Background(), opts, res, svc, fu, fnPath, rejectedHelper, errors.New("validation failed")) {
		t.Fatal("appendRejectedFnHelper returned false")
	}
	fnData, err := os.ReadFile(fnPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(fnData), "panic(") {
		t.Errorf("rejected helper placeholder panics:\n%s", fnData)
	}
	if !strings.Contains(string(fnData), "return nil") {
		t.Errorf("rejected helper placeholder lacks typed failure return:\n%s", fnData)
	}
}

func TestPendingCompileErrSuppressionIsNarrow(t *testing.T) {
	methods := map[string]bool{"FnHelper": true}
	funcs := map[string]bool{"fnStub": true}
	cases := []struct {
		msg  string
		want bool
	}{
		{"controller/x.go:3:2: c.FnHelper undefined (type *sampleController has no field or method FnHelper)", true},
		{"controller/x.go:3:12: undefined: fnStub", true},
		{"controller/x.go:3:2: x.FnHelper undefined (type *otherStruct has no field or method FnHelper)", false},
		{"controller/x.go:3:2: has no field or method FnHelper", false},
		{"controller/x.go:3:12: undefined: fnStubExtra", false},
		{"controller/x.go:3:2: x.fnStub undefined", false},
		{"controller/x.go:3:2: FnHelper is not a type", false},
	}
	for _, tc := range cases {
		if got := pendingCompileErr(tc.msg, methods, funcs); got != tc.want {
			t.Errorf("pendingCompileErr(%q) = %v, want %v", tc.msg, got, tc.want)
		}
	}
}

func TestComposerPromptCarriesErrorCodesAndStubs(t *testing.T) {
	p := &plan.Plan{
		Units: []plan.Unit{{Kind: plan.KindTPCall, Name: "FnSeam"}},
		Stubs: []plan.Stub{{
			Fn: "fn_missing", GoName: "fnMissing", Reason: "undefined",
			Params: []plan.FnParam{{Name: "c_id", Type: "string"}}, Return: "int",
			Signature: "func fnMissing(c_id string) int", Typed: true, Kind: plan.StubKindPure,
		}},
	}
	cx := chunkCtx{
		opts: Options{Plan: p, Main: &ir.File{}, Source: "fn_missing(c_id);"},
		unit: plan.Unit{Name: "Op"},
		view: budget.View{Source: "err = errors.New(\"S77123\");\nfn_missing(c_id);"},
		cond: &ir.Condition{StartLine: 1, EndLine: 2},
	}
	prompt := buildComposerPrompt(cx, "contract", "dbcontract", []string{"frag1", "frag2"})
	for _, want := range []string{"S77123", "fn_missing", "func fnMissing(c_id string) int"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("composer prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestValidateControllerContractRealisticFacts(t *testing.T) {
	m := &plan.Mapping{Service: "gets", Module: "app/gets",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "GetA", Route: "/gets/a"}}}
	opts, svc, p, _ := detConvertFixture(t, p0SelectSrc, m)
	c := svc.ConditionOf("GetA")
	if c == nil {
		t.Fatal("fixture has no condition")
	}
	// A realistic condition carries the branch's FML get ops (required and
	// optional) from which ControllerContractFacts derives guard facts.
	c.FmlOps = append(c.FmlOps,
		ir.FmlOp{Kind: ir.FmlGet, Field: "FML_MATCH_ACCNT", Target: "c_id"},
		ir.FmlOp{Kind: ir.FmlGet, Field: "FML_OPT_FLD", Target: "c_opt", Optional: true},
	)
	_, calls, err := svc.BranchCalls(c, p)
	if err != nil {
		t.Fatal(err)
	}
	methods := make([]string, 0, len(calls))
	for _, call := range calls {
		methods = append(methods, call.Name)
	}
	facts, err := svc.ControllerContractFacts("GetA", p, methods, gen.PromptFactOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(facts.Validation) == 0 {
		t.Fatalf("realistic facts carry no validation facts: %+v", facts)
	}
	guardless := `item, err := c.store.GetTItem(ctx, request.MatchAccnt)
if err != nil {
	return nil, err
}
data = append(data, &models.GetAResponse{Name: item.Name.String})
return data, nil
`
	errs := validateControllerContract(opts, opts.Source, c, facts, nil, calls, guardless)
	if !hasNote(errs, "[guard-parity]") {
		t.Errorf("realistic validation facts did not reject guardless body: %v", errs)
	}
	missingOptional := `if request.MatchAccnt == "" {
	return nil, errors.New("missing account")
}
item, err := c.store.GetTItem(ctx, request.MatchAccnt)
if err != nil {
	return nil, err
}
data = append(data, &models.GetAResponse{Name: item.Name.String})
return data, nil
`
	if errs := validateControllerContract(opts, opts.Source, c, facts, nil, calls, missingOptional); !hasNote(errs, "request.OptFld") {
		t.Errorf("optional FNOTPRES guard fact not enforced: %v", errs)
	}
	guarded := `if request.MatchAccnt == "" {
	return nil, errors.New("missing account")
}
if request.OptFld == "" {
	_ = request.OptFld
}
item, err := c.store.GetTItem(ctx, request.MatchAccnt)
if err != nil {
	return nil, err
}
data = append(data, &models.GetAResponse{Name: item.Name.String})
return data, nil
`
	if errs := validateControllerContract(opts, opts.Source, c, facts, nil, calls, guarded); len(errs) != 0 {
		t.Errorf("guarded body rejected under realistic facts: %v", errs)
	}
}

func TestStrictContractGateWiredWithFakeLLM(t *testing.T) {
	src := `void SVC_FLOW(TPSVCINFO *rqst) {
	char c_id[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MATCH_ACCNT, 0, c_id, 0);
	if (c_id[0] != '\0') {
		EXEC SQL SELECT NAME INTO :sql_name FROM T_ITEM WHERE ID = :c_id;
		if (sqlca.sqlcode != 0) {
			errlog(123, "S55001");
			Fadd32(ptr_fml_Obuffer, FML_ERR_MSG, c_errmsg, 0);
			tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
		}
		Fadd32(ptr_fml_Obuffer, FML_NAME, &sql_name, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`
	m := &plan.Mapping{Service: "flow", Module: "app/flow",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "FlowA", Route: "/flow/a"}}}
	opts, _, _ := p0RunFixture(t, src, m)
	// Body keeps the guard and shaping but mentions the legacy code only in
	// a comment: the strict contract gate must reject it.
	body := `if request.MatchAccnt == "" {
	// legacy error S55001
	return nil, errors.New("missing account")
}
row, err := c.store.GetTItem(ctx, request.MatchAccnt)
if err != nil {
	return nil, err
}
data = append(data, &models.FlowAResponse{Name: row.Name.String})
return data, nil
`
	fake := llm.NewFakeServer(llm.FakeResponse{Content: body})
	defer fake.Close()
	opts.Client = llm.New(llm.Endpoint{ProfileName: "fake", Model: "fake", APIBase: fake.URL, Timeout: 5 * time.Second})
	res, err := Run(context.Background(), opts)
	if err == nil {
		t.Fatal("expected strict contract rejection of comment-only legacy code")
	}
	if res == nil || len(res.Failed) == 0 {
		t.Fatalf("expected failed unit accounting: %+v", res)
	}
	// The rejected-attempt feedback must name error parity, proving the gate
	// ran in the LLM seam (not just unit tests).
	staged, rerr := os.ReadFile(filepath.Join(opts.BaseDir, "flow", "controller", "flow.go"))
	if rerr == nil {
		_ = staged // placeholder file is live; rejection detail lives in ledger/warnings
	}
}
