package gen

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/plan"
)

func TestFnStubFileRendersTypedSeamNotVariadicPanic(t *testing.T) {
	f := &ir.File{Path: "sample.pc", Entry: "HANDLE"}
	p := &plan.Plan{
		Service: "sample",
		Mapping: &plan.Mapping{Service: "sample", Module: "app/sample"},
		Stubs: []plan.Stub{{
			Fn: "fn_calc", GoName: "fnCalc", Reason: "defining file not provided",
			Params: []plan.FnParam{{Name: "cName", Type: "string"}}, Return: "int",
			Signature: "func fnCalc(cName string) int", Typed: true, Kind: plan.StubKindPure,
		}},
	}
	svc, err := NewService(Options{Plan: p, Main: f})
	if err != nil {
		t.Fatal(err)
	}
	out, err := svc.FnStubFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "func fnCalc(cName string) int") {
		t.Errorf("typed signature missing:\n%s", out)
	}
	if !strings.Contains(out, "return -1") {
		t.Errorf("explicit failure return missing:\n%s", out)
	}
	if strings.Contains(out, "panic(") || strings.Contains(out, "...any") {
		t.Errorf("stub still variadic/panic:\n%s", out)
	}
	if strings.Contains(out, "TODO") && !strings.Contains(out, "TODO: implement") {
		t.Errorf("unexpected TODO marker:\n%s", out)
	}
	// A void seam renders no return value and never panics.
	p.Stubs = []plan.Stub{{
		Fn: "fn_notify", GoName: "fnNotify", Reason: "defining file not provided",
		Params: []plan.FnParam{{Name: "cMsg", Type: "string"}}, Return: "",
		Signature: "func fnNotify(cMsg string)", Typed: true, Kind: plan.StubKindExternal,
	}}
	voidOut, err := svc.FnStubFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(voidOut, "func fnNotify(cMsg string)") || strings.Contains(voidOut, "panic(") || strings.Contains(voidOut, "...any") {
		t.Errorf("void typed seam malformed:\n%s", voidOut)
	}
	// A synthesized body replaces the explicit-failure seam.
	p.Stubs = []plan.Stub{{
		Fn: "fn_calc", GoName: "fnCalc", Reason: "defining file not provided",
		Params: []plan.FnParam{{Name: "cName", Type: "string"}}, Return: "int",
		Signature: "func fnCalc(cName string) int", Typed: true, Kind: plan.StubKindPure,
	}}
	synthOut, err := svc.FnStubFileWithSynth(p, map[string]string{
		"fn_calc": "func fnCalc(cName string) int {\n\treturn len(cName)\n}",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(synthOut, "return len(cName)") || strings.Contains(synthOut, "return -1") {
		t.Errorf("synthesized body not rendered:\n%s", synthOut)
	}
}

func TestControllerContractFactsAndPromptContextStructured(t *testing.T) {
	f := &ir.File{
		Path:  "sample.pc",
		Entry: "HANDLE",
		Conditions: []ir.Condition{{
			Index: 1, StartLine: 2, EndLine: 20, Expr: "c_mode == 'A'", FlagVars: []string{"c_mode"},
			FmlOps: []ir.FmlOp{
				{Kind: ir.FmlGet, Field: "FML_MODE_FLG", Target: "sql_mode"},
				{Kind: ir.FmlGet, Field: "FML_OPT_FLD", Target: "sql_opt", Optional: true},
				{Kind: ir.FmlAdd, Field: "FML_OUT_FLD", Target: "sql_out"},
			},
		}},
	}
	m := &plan.Mapping{Service: "sample", Module: "app/sample", Endpoints: []plan.Endpoint{{Condition: 1, Name: "SampleOp", Route: "/sample/op"}}}
	p := &plan.Plan{
		Service: "sample", Mapping: m, Units: nil,
		Stubs: []plan.Stub{{
			Fn: "fn_calc", GoName: "fnCalc", Params: []plan.FnParam{{Name: "cName", Type: "string"}},
			Return: "int", Signature: "func fnCalc(cName string) int", Typed: true, Kind: plan.StubKindPure,
		}},
	}
	// NewService needs the entry source for sourceLines only when non-empty; pass a minimal valid file.
	dir := t.TempDir()
	src := "void HANDLE(TPSVCINFO *rqst) {\n\tif (c_mode == 'A') {\n\t\ttpreturn(TPSUCCESS, 0, ptr, 0, 0);\n\t}\n}\n"
	srcPath := filepath.Join(dir, "sample.pc")
	if err := os.WriteFile(srcPath, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(Options{Plan: p, Main: f, Source: src})
	if err != nil {
		t.Fatal(err)
	}
	opts := PromptFactOptions{
		Stubs: p.Stubs,
		DynamicSelectors: []DynamicSelectorFact{{
			Selector: "request.Mode", RequireLoop: true,
			Variants: []DynamicSelectorVariantFact{{Name: "A", Guard: `request.Mode == "A"`, Method: "GetA", Fields: []string{"ColA"}}},
		}},
		TxFacts: []string{"SampleOp runs inside ExecTransaction"},
	}
	facts, err := svc.ControllerContractFacts("SampleOp", p, nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts.ResponseFields) == 0 || facts.ResponseFields[0].Field != "OutFld" {
		t.Errorf("response field facts missing: %+v", facts.ResponseFields)
	}
	joinedVal := strings.Join(facts.Validation, "\n")
	if !strings.Contains(joinedVal, "FNOTPRES default") || !strings.Contains(joinedVal, "request.ModeFlg") {
		t.Errorf("validation/FNOTPRES facts missing: %v", facts.Validation)
	}
	if len(facts.DynamicSelectors) != 1 || len(facts.StubSignatures) != 1 {
		t.Errorf("selector/stub facts missing: %+v", facts)
	}
	ctx, err := svc.ControllerPromptContextWithOptions("SampleOp", p, nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Contract facts — response field provenance/completeness",
		"Contract facts — validation/required-field guards/FNOTPRES defaults",
		"Contract facts — dynamic cursor selectors",
		"Contract facts — transaction",
		"Contract facts — typed stub seams",
		"func fnCalc(cName string) int",
	} {
		if !strings.Contains(ctx, want) {
			t.Errorf("prompt context missing %q:\n%s", want, ctx)
		}
	}
}

func TestFnStubFileDerivesImportsAndStubStructModels(t *testing.T) {
	src := "struct st_row {\n\tchar *c_name;\n\tint i_count;\n};\n"
	f := &ir.File{Path: "sample.pc", Entry: "HANDLE"}
	p := &plan.Plan{
		Service: "sample",
		Mapping: &plan.Mapping{Service: "sample", Module: "app/sample"},
		Stubs: []plan.Stub{{
			Fn: "fn_use", GoName: "fnUse", Reason: "defining file not provided",
			Params: []plan.FnParam{{Name: "r", Type: "*models.StRow"}},
			Return: "*models.StRow", Signature: "func fnUse(r *models.StRow) *models.StRow",
			Typed: true, Kind: plan.StubKindPure,
		}},
	}
	svc, err := NewService(Options{Plan: p, Main: f, Source: src})
	if err != nil {
		t.Fatal(err)
	}
	out, err := svc.FnStubFileWithSynth(p, map[string]string{
		"fn_use": "func fnUse(r *models.StRow) *models.StRow {\n\tif r != nil && strings.TrimSpace(time.Now().String()) != \"\" {\n\t\treturn r\n\t}\n\treturn nil\n}",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"strings"`, `"time"`, `"app/sample/models"`, "func fnUse(r *models.StRow) *models.StRow"} {
		if !strings.Contains(out, want) {
			t.Errorf("fnstubs.go missing %q:\n%s", want, out)
		}
	}
	if _, err := parseMethodFileForTest(out); err != nil {
		t.Errorf("fnstubs.go does not parse: %v\n%s", err, out)
	}
	model, err := svc.ModelFile(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"type StRow struct", "CName", "ICount"} {
		if !strings.Contains(model, want) {
			t.Errorf("models missing struct-return stub model %q:\n%s", want, model)
		}
	}
}

func parseMethodFileForTest(src string) (interface{}, error) {
	_, err := parser.ParseFile(token.NewFileSet(), "fnstubs.go", src, 0)
	return nil, err
}

func TestContractFactsTxReadsUseSpanResolution(t *testing.T) {
	m := &plan.Mapping{Service: "txspan", Module: "app/txspan",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "TxSpanA", Route: "/txspan/a"}}}
	svc, p := synDetService(t, synTxSpanSrc, m)
	methods := []string{}
	for _, u := range p.Units {
		if u.Kind == plan.KindDBMethod {
			methods = append(methods, u.Name)
		}
	}
	facts, err := svc.ControllerContractFacts("TxSpanA", p, methods, PromptFactOptions{})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(facts.TxFacts, "\n")
	if !strings.Contains(joined, "requires tx *sqlx.Tx") {
		t.Errorf("tx facts missing span-resolved tx requirement: %v", facts.TxFacts)
	}
	foundRead := false
	for _, u := range p.Units {
		if u.Kind != plan.KindDBMethod {
			continue
		}
		q := svc.Query(u.QueryIDs[0])
		if q == nil || !strings.Contains(q.SQL, "T_B") {
			continue
		}
		if strings.Contains(joined, u.Name+" requires tx") {
			foundRead = true
		}
	}
	if !foundRead {
		t.Errorf("in-span read tx fact missing: %v", facts.TxFacts)
	}
}
