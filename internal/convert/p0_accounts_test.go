package convert

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tux-migration-tool/internal/budget"
	"tux-migration-tool/internal/gen"
	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/ledger"
	"tux-migration-tool/internal/llm"
	"tux-migration-tool/internal/plan"
	"tux-migration-tool/internal/validate"
)

func p0RunFixture(t *testing.T, src string, m *plan.Mapping) (Options, *ledger.Ledger, string) {
	t.Helper()
	if m.Module == "" {
		m.Module = "app/" + m.Service
	}
	path := filepath.Join(t.TempDir(), "SVC_P0.pc")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := ir.ExtractFileOpts(path, ir.Options{})
	if err != nil {
		t.Fatal(err)
	}
	bud := budget.New(12000, 4000, 4)
	p, err := plan.Build(plan.Options{Main: f, Source: src, Mapping: m, Budget: bud})
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	led, err := ledger.Load(t.TempDir(), m.Service)
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{
		Plan: p, Main: f, Source: src, Budget: bud, BaseDir: base,
		Ledger: led, Validator: validate.New(validate.Options{Compile: "auto"}),
		MaxRetries: 0,
		LLM:        &LLMRunSettings{},
	}
	return opts, led, base
}

func TestConvertNoLLMAccountingAndCompileGate(t *testing.T) {
	m := &plan.Mapping{Service: "gets", Module: "app/gets",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "GetA", Route: "/gets/a"}}}
	opts, led, base := p0RunFixture(t, p0SelectSrc, m)
	opts.SkipLLM = true
	res, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("clean no-llm deterministic run should not be incomplete: %v", err)
	}
	if res == nil {
		t.Fatal("nil result")
	}
	// Unique files.
	seen := map[string]bool{}
	for _, f := range res.Files {
		if seen[f] {
			t.Fatalf("duplicate file in Result.Files: %s", f)
		}
		seen[f] = true
	}
	if len(res.Files) == 0 {
		t.Fatal("expected emitted files")
	}
	if len(res.MissingUnits) != 0 {
		t.Fatalf("unexpected missing units: %v", res.MissingUnits)
	}
	if res.TierB == nil || !res.TierB.OK || !res.TierB.CompileOK || !res.CompileOK {
		t.Fatalf("generated compile gate should pass: %+v", res.TierB)
	}
	if res.PlaceholderControllers != 0 || res.PlaceholderHelpers != 0 || len(res.Placeholders) != 0 {
		t.Fatalf("clean deterministic fixture should have no placeholders: %+v", res)
	}
	if _, failed, _, _, placeholders, _ := led.Counts(); failed != 0 || placeholders != 0 {
		t.Fatalf("clean ledger should have no failed/placeholder units: failed=%d placeholders=%d", failed, placeholders)
	}
	if err := led.Save(); err != nil {
		t.Fatal(err)
	}
	_ = base
}

// TestDeterministicFailureFailsClosedWithPlaceholder forces a deterministic
// controller failure (the rendered body's planned store unit is removed so
// the deterministic render/gate contract fails). The run must emit a marked
// placeholder, record placeholder+gate-failure accounting in the ledger and
// result, and fail closed unless AllowIncomplete is set.
func TestDeterministicFailureFailsClosedWithPlaceholder(t *testing.T) {
	m := &plan.Mapping{Service: "gets", Module: "app/gets",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "GetA", Route: "/gets/a"}}}
	opts, led, base := p0RunFixture(t, p0SelectSrc, m)
	opts.SkipLLM = true
	// Drop the DB method units so StoreCallsFor cannot resolve the branch's
	// query: deterministicController returns an error and the placeholder
	// branch runs.
	var kept []plan.Unit
	for _, u := range opts.Plan.Units {
		if u.Kind == plan.KindDBMethod {
			continue
		}
		kept = append(kept, u)
	}
	opts.Plan.Units = kept
	res, err := Run(context.Background(), opts)
	if err == nil {
		t.Fatalf("deterministic failure must fail closed, got nil error: %+v", res)
	}
	if !strings.Contains(err.Error(), "placeholder") {
		t.Fatalf("incomplete error should name placeholder gap: %v", err)
	}
	if res == nil {
		t.Fatal("expected non-nil result alongside incomplete error")
	}
	if res.GateFailures == 0 {
		t.Fatalf("expected GateFailures > 0: %+v", res)
	}
	if res.PlaceholderControllers != 1 || len(res.Placeholders) != 1 || res.Placeholders[0] != "GetA" {
		t.Fatalf("placeholder accounting wrong: %+v", res)
	}
	uid := unitIDOf(opts.Plan, plan.KindControllerMethod)
	e := led.Units[uid]
	if e == nil || e.Status != ledger.StatusPlaceholder || !e.Placeholder || e.Error == "" {
		t.Fatalf("expected ledger placeholder entry with flag+error, got %+v", e)
	}
	if _, failed, _, _, placeholders, _ := led.Counts(); failed != 0 || placeholders != 1 {
		t.Fatalf("ledger counts wrong: failed=%d placeholders=%d", failed, placeholders)
	}
	if res.Reconcile == nil || len(res.Reconcile.PlaceholderUnits) != 1 || len(res.Reconcile.PlaceholderMethods) != 1 {
		t.Fatalf("reconcile placeholder accounting wrong: %+v", res.Reconcile)
	}
	ctrl := filepath.Join(base, "gets", "controller", "gets.go")
	data, rerr := os.ReadFile(ctrl)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if !strings.Contains(string(data), "func (c *getsController) GetA(") || !strings.Contains(string(data), "R-DET-GATE-FAILED") {
		t.Fatalf("deterministic placeholder missing or unmarked:\n%s", data)
	}
	// AllowIncomplete accepts the gap with exit 0 while keeping accounting.
	opts.AllowIncomplete = true
	res2, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("allow-incomplete should suppress the fail-closed error: %v", err)
	}
	if res2 == nil || res2.PlaceholderControllers != 1 {
		t.Fatalf("accounting still required under allow-incomplete: %+v", res2)
	}
}

func TestConvertLLMFailureEmitsPlaceholderAndFailsClosed(t *testing.T) {
	m := &plan.Mapping{Service: "gate", Module: "app/gate",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "GateA", Route: "/gate/a"}}}
	opts, led, base := p0RunFixture(t, detGateUnrenderableSrc, m)
	fake := llm.NewFakeServer(llm.FakeResponse{Content: "this is not go code"})
	defer fake.Close()
	client := llm.New(llm.Endpoint{ProfileName: "fake", Model: "fake", APIBase: fake.URL, Timeout: 5 * time.Second})
	opts.Client = client
	res, err := Run(context.Background(), opts)
	if err == nil {
		t.Fatal("expected fail-closed incomplete error when LLM unit fails")
	}
	if res == nil {
		t.Fatal("expected non-nil result alongside incomplete error")
	}
	if len(res.Failed) == 0 || res.Failed[0] != "GateA" {
		t.Fatalf("expected failed unit GateA, got %v", res.Failed)
	}
	if res.PlaceholderControllers != 1 {
		t.Fatalf("expected 1 placeholder controller, got %d", res.PlaceholderControllers)
	}
	if len(res.Placeholders) == 0 {
		t.Fatalf("expected placeholder entry")
	}
	if len(res.MissingUnits) != 0 {
		t.Fatalf("placeholder method satisfies the interface; missing=%v", res.MissingUnits)
	}
	if got := led.Units[unitIDOf(opts.Plan, plan.KindControllerMethod)]; got == nil || got.Status != ledger.StatusFailed || !got.Placeholder || got.Error == "" || len(got.Targets) == 0 {
		t.Fatalf("expected ledger failed+placeholder entry with error+target, got %+v", got)
	}
	if _, failed, _, _, placeholders, _ := led.Counts(); failed != 1 || placeholders != 1 {
		t.Fatalf("failed+placeholder ledger must count both: failed=%d placeholders=%d", failed, placeholders)
	}
	if res.Reconcile == nil || len(res.Reconcile.FailedUnits) != 1 || len(res.Reconcile.PlaceholderUnits) != 1 || len(res.Reconcile.PlaceholderMethods) != 1 {
		t.Fatalf("reconcile failed/placeholder accounting wrong: %+v", res.Reconcile)
	}
	// Placeholder method must be live and compile.
	ctrl := filepath.Join(base, "gate", "controller", "gate.go")
	data, rerr := os.ReadFile(ctrl)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if !strings.Contains(string(data), "func (c *gateController) GateA(") {
		t.Fatalf("placeholder method missing:\n%s", data)
	}
}

func unitIDOf(p *plan.Plan, k plan.Kind) string {
	for _, u := range p.Units {
		if u.Kind == k {
			return u.ID
		}
	}
	return ""
}

const p0SelectSrc = `void SVC_GET(TPSVCINFO *rqst) {
	char c_id[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MATCH_ACCNT, 0, c_id, 0);
	if (c_id[0] != '\0') {
		EXEC SQL SELECT NAME INTO :sql_name FROM T_ITEM WHERE ID = :c_id;
		Fadd32(ptr_fml_Obuffer, FML_NAME, &sql_name, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestCompileErrorsFeedSeamRetry(t *testing.T) {
	m := &plan.Mapping{Service: "gets", Module: "app/gets",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "GetA", Route: "/gets/a"}}}
	opts, _, _ := p0RunFixture(t, p0SelectSrc, m)
	svc, err := gen.NewService(gen.Options{Plan: opts.Plan, Main: opts.Main, Source: opts.Source})
	if err != nil {
		t.Fatal(err)
	}
	good, derr := deterministicController(context.Background(), opts, svc, "GetA")
	if derr != nil {
		t.Fatalf("fixture deterministic body failed: %v", derr)
	}
	// Inject a type error that passes the structural gates but fails the
	// per-body compile gate.
	bad := "var _tuxconv_bad string = 123\n_ = _tuxconv_bad\n" + good
	fake := llm.NewFakeServer(
		llm.FakeResponse{Content: bad},
		llm.FakeResponse{Content: good},
	)
	defer fake.Close()
	client := llm.New(llm.Endpoint{ProfileName: "fake", Model: "fake", APIBase: fake.URL, Timeout: 10 * time.Second})
	opts.Client = client
	opts.MaxRetries = 1
	res, err := Run(context.Background(), opts)
	if err != nil {
		if res != nil && res.TierB != nil {
			t.Logf("tierB errors: %v", res.TierB.Errors)
		}
		data, _ := os.ReadFile(filepath.Join(opts.BaseDir, "gets", "controller", "gets.go"))
		t.Logf("staged controller:\n%s", data)
		t.Fatalf("retry after compile error should succeed, got err=%v res=%+v", err, res)
	}
	if fake.RequestCount() != 2 {
		t.Fatalf("expected 2 LLM attempts (bad then good), got %d", fake.RequestCount())
	}
	raw, _ := json.Marshal(fake.Requests[1])
	if !strings.Contains(string(raw), "compile:") && !strings.Contains(string(raw), "cannot use 123") {
		t.Fatalf("retry feedback did not carry compile error: %s", raw)
	}
	if len(res.Failed) != 0 {
		t.Fatalf("expected accepted body after retry, failed=%v", res.Failed)
	}
	if res.LLMCalls != 2 {
		t.Fatalf("expected 2 llm calls, got %d", res.LLMCalls)
	}
}

func TestEmptyRejectedStillEmitsControllerAndHelperPlaceholders(t *testing.T) {
	m := &plan.Mapping{Service: "gate", Module: "app/gate",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "GateA", Route: "/gate/a"}}}
	opts, _, base := p0RunFixture(t, detGateUnrenderableSrc, m)
	svc, err := gen.NewService(gen.Options{Plan: opts.Plan, Main: opts.Main, Source: opts.Source})
	if err != nil {
		t.Fatal(err)
	}
	ctrlPath := filepath.Join(base, "gate", "controller", "gate.go")
	res := &Result{}
	u := opts.Plan.Units[0]
	for _, uu := range opts.Plan.Units {
		if uu.Kind == plan.KindControllerMethod {
			u = uu
		}
	}
	if wrote := appendRejectedController(context.Background(), opts, res, svc, u, ctrlPath, "", errors.New("pre-LLM prompt failure")); !wrote {
		t.Fatal("appendRejectedController no-op on empty rejected payload")
	}
	data, err := os.ReadFile(ctrlPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "func (c *gateController) GateA(") {
		t.Fatalf("controller placeholder missing:\n%s", data)
	}
	if res.PlaceholderControllers != 1 || len(res.Placeholders) == 0 {
		t.Fatalf("placeholder accounting wrong: %+v", res)
	}

	// Fn helper placeholder (non-fixed fn-lib shape) must also be emitted.
	opts.Plan.FnHelpers = append(opts.Plan.FnHelpers, plan.FnHelper{
		Name: "fn_dummy", GoName: "FnDummy", Params: []plan.FnParam{{Name: "c_id", Type: "string"}}, Return: "int",
	})
	fnPath := filepath.Join(base, "gate", "controller", "fns.go")
	fu := plan.Unit{ID: "u99", Kind: plan.KindFnHelper, Name: "FnDummy"}
	if wrote := appendRejectedFnHelper(context.Background(), opts, res, svc, fu, fnPath, "", errors.New("pre-LLM helper failure")); !wrote {
		t.Fatal("appendRejectedFnHelper no-op on empty rejected payload")
	}
	fnData, err := os.ReadFile(fnPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(fnData), "func (c *gateController) FnDummy(ctx context.Context, c_id string) int") {
		t.Fatalf("helper placeholder missing or wrong signature:\n%s", fnData)
	}
	if res.PlaceholderHelpers != 1 {
		t.Fatalf("expected 1 helper placeholder, got %d", res.PlaceholderHelpers)
	}
}

func TestAllowIncompleteSuppressesFailClosedButKeepsAccounting(t *testing.T) {
	m := &plan.Mapping{Service: "gate", Module: "app/gate",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "GateA", Route: "/gate/a"}}}
	opts, led, _ := p0RunFixture(t, detGateUnrenderableSrc, m)
	fake := llm.NewFakeServer(llm.FakeResponse{Content: "not go"})
	defer fake.Close()
	opts.Client = llm.New(llm.Endpoint{ProfileName: "fake", Model: "fake", APIBase: fake.URL, Timeout: 5 * time.Second})
	opts.AllowIncomplete = true
	res, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("allow-incomplete should suppress the fail-closed error: %v", err)
	}
	if res == nil || len(res.Failed) != 1 || res.PlaceholderControllers != 1 {
		t.Fatalf("accounting still required under allow-incomplete: %+v", res)
	}
	if e := led.Units[unitIDOf(opts.Plan, plan.KindControllerMethod)]; e == nil || e.Status != ledger.StatusFailed || !e.Placeholder {
		t.Fatalf("ledger status should stay failed+placeholder: %+v", e)
	}
}

func TestMissingUnitsAndOrphanQueriesDetected(t *testing.T) {
	m := &plan.Mapping{Service: "gate", Module: "app/gate",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "GateA", Route: "/gate/a"}}}
	opts, _, base := p0RunFixture(t, detGateUnrenderableSrc, m)
	opts.SkipLLM = true
	if _, err := Run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	// Remove the emitted controller method -> missing planned method.
	ctrlPath := filepath.Join(base, "gate", "controller", "gate.go")
	data, err := os.ReadFile(ctrlPath)
	if err != nil {
		t.Fatal(err)
	}
	stripped, ok := stripMethodByName(string(data), "GateA")
	if !ok {
		t.Fatal("could not strip GateA for test")
	}
	if err := os.WriteFile(ctrlPath, []byte(stripped), 0o644); err != nil {
		t.Fatal(err)
	}
	svc, err := gen.NewService(gen.Options{Plan: opts.Plan, Main: opts.Main, Source: opts.Source})
	if err != nil {
		t.Fatal(err)
	}
	missing := missingPlannedUnits(opts, svc, ctrlPath, "", filepath.Join(base, "gate", "db", "gate.go"))
	found := false
	for _, x := range missing {
		if x == "controller:GateA" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected missing controller:GateA, got %v", missing)
	}
	// Orphan query: mapping pins a query no plan unit owns.
	opts.Plan.Mapping.DBMethods = map[string]plan.MethodPin{"q_orphan": {Name: "Orphan"}}
	orphans := orphanQueries(opts)
	if len(orphans) != 1 || orphans[0] != "q_orphan" {
		t.Fatalf("expected q_orphan orphan, got %v", orphans)
	}
}

func TestAlwaysCompileDegradeFailsClosed(t *testing.T) {
	m := &plan.Mapping{Service: "gets", Module: "app/gets",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "GetA", Route: "/gets/a"}}}
	opts, _, _ := p0RunFixture(t, p0SelectSrc, m)
	opts.SkipLLM = true
	opts.Validator = validate.New(validate.Options{Compile: "always"})
	t.Setenv("PATH", "")
	res, err := Run(context.Background(), opts)
	if err == nil {
		t.Fatalf("compile: always degradation must fail closed: %+v", res)
	}
	if !strings.Contains(err.Error(), "compile") && !strings.Contains(err.Error(), "toolchain") && !strings.Contains(err.Error(), "always") {
		t.Fatalf("unexpected error: %v", err)
	}
	if res == nil || res.TierB == nil || res.TierB.OK || res.TierB.DegradeReason == "" {
		t.Fatalf("expected degraded non-OK tier B result: %+v", res)
	}
}
