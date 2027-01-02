package convert

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tux-migration-tool/internal/budget"
	"tux-migration-tool/internal/gen"
	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/plan"
)

func synFixedHelper() plan.FnHelper {
	return plan.FnHelper{
		Name: "fn_save_dummy_profile", GoName: "FnSaveDummyProfile", Fixed: true, Return: "int",
		Params: []plan.FnParam{
			{Name: "c_user_id", Type: "string"},
			{Name: "sql_urf_debt_prsrv_asset_prcnt", Type: "*float64"},
		},
	}
}

func detConvertFixture(t *testing.T, src string, m *plan.Mapping) (Options, *gen.Service, *plan.Plan, *ir.File) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "SVC_DET.pc")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := ir.ExtractFileOpts(path, ir.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if m == nil {
		m = &plan.Mapping{Service: "det", Module: "app/det"}
	}
	p, err := plan.Build(plan.Options{Main: f, Source: src, Mapping: m, Budget: budget.New(12000, 4000, 4)})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := gen.NewService(gen.Options{Plan: p, Main: f, Source: src})
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{Plan: p, Main: f, Source: src, Budget: budget.New(12000, 4000, 4)}
	return opts, svc, p, f
}

const detGateUnrenderableSrc = `void SVC_GATE(TPSVCINFO *rqst) {
	char c_mode;
	long i;
	long l_count;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	if (c_mode == 'A') {
		EXEC SQL SELECT B INTO :sql_b FROM T_B WHERE X = 1;
		for (i = 0; i < l_count; i++) {
			EXEC SQL SELECT A INTO :sql_a FROM T_A WHERE X = 1;
		}
		Fadd32(ptr_fml_Obuffer, FML_PRODUCT_B, &sql_b, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

const detGateTxEmittedSrc = `void SVC_TX(TPSVCINFO *rqst) {
	char c_mode;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	if (c_mode == 'A') {
		EXEC SQL UPDATE T_A SET V = 1 WHERE X = 1;
		Fadd32(ptr_fml_Obuffer, FML_DONE_FLG, 1, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

const detGateTxDroppedSrc = `void SVC_TXD(TPSVCINFO *rqst) {
	char c_mode;
	long i;
	long l_count;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	if (c_mode == 'A') {
		for (i = 0; i < l_count; i++) {
			EXEC SQL UPDATE T_A SET V = 1 WHERE X = 1;
		}
		Fadd32(ptr_fml_Obuffer, FML_DONE_FLG, 1, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestDetControllerGatesAcceptUnrenderableOmittedCall(t *testing.T) {
	m := &plan.Mapping{Service: "gate", Module: "app/gate",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "GateA", Route: "/gate/a"}}}
	opts, svc, p, _ := detConvertFixture(t, detGateUnrenderableSrc, m)
	res, err := svc.DeterministicControllerRender("GateA", p)
	if err != nil {
		t.Fatal(err)
	}
	c := svc.ConditionOf("GateA")
	_, calls, err := svc.BranchCalls(c, p)
	if err != nil {
		t.Fatal(err)
	}
	errs := detControllerGates(opts, res, c, calls)
	if len(errs) > 0 {
		t.Fatalf("unrenderable fixture failed deterministic gates: %v\n%s", errs, res.Body)
	}
	if strings.Contains(res.Body, "orchestration contract") {
		t.Errorf("body carries gate notes:\n%s", res.Body)
	}
}

func TestDetControllerGatesRejectMissingEmittedCallAndOmittedTodo(t *testing.T) {
	m := &plan.Mapping{Service: "gate", Module: "app/gate",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "GateA", Route: "/gate/a"}}}
	opts, svc, p, _ := detConvertFixture(t, detGateUnrenderableSrc, m)
	res, err := svc.DeterministicControllerRender("GateA", p)
	if err != nil {
		t.Fatal(err)
	}
	c := svc.ConditionOf("GateA")
	_, calls, _ := svc.BranchCalls(c, p)

	noCall := *res
	noCall.Body = strings.Replace(res.Body, "c.store.GetTB(", "c.store.GetXX(", 1)
	if errs := detControllerGates(opts, &noCall, c, calls); len(errs) == 0 {
		t.Errorf("gate accepted body missing emitted call")
	}

	noTodo := *res
	var lines []string
	for _, ln := range strings.Split(res.Body, "\n") {
		if strings.Contains(ln, gen.CallNotRenderedMark) {
			continue
		}
		lines = append(lines, ln)
	}
	noTodo.Body = strings.Join(lines, "\n")
	// Omitted contract still points at one omitted call; body no longer names it.
	errs := detControllerGates(opts, &noTodo, c, calls)
	found := false
	for _, e := range errs {
		if strings.Contains(e, "planned but omitted without a reason-coded TODO") {
			found = true
		}
	}
	if !found {
		t.Errorf("gate accepted body without omitted-call TODO: %v", errs)
	}
}

func TestDetControllerGatesTxEmittedInsideClosureAndDropped(t *testing.T) {
	m := &plan.Mapping{Service: "tx", Module: "app/tx",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "TxA", Route: "/tx/a"}}}
	opts, svc, p, _ := detConvertFixture(t, detGateTxEmittedSrc, m)
	res, err := svc.DeterministicControllerRender("TxA", p)
	if err != nil {
		t.Fatal(err)
	}
	if !res.TxWrapped {
		t.Fatalf("emitted tx DML did not wrap in ExecTransaction:\n%s", res.Body)
	}
	c := svc.ConditionOf("TxA")
	_, calls, _ := svc.BranchCalls(c, p)
	if errs := detControllerGates(opts, res, c, calls); len(errs) > 0 {
		t.Fatalf("tx fixture failed gates: %v\n%s", errs, res.Body)
	}
	// Move the tx call outside the closure -> containment gate fails.
	moved := *res
	idx := strings.Index(moved.Body, "err = utils.ExecTransaction")
	callLine := ""
	for _, ln := range strings.Split(moved.Body, "\n") {
		if strings.Contains(ln, "c.store.Update") {
			callLine = strings.TrimSpace(ln)
		}
	}
	if idx < 0 || callLine == "" {
		t.Fatalf("fixture body lacks tx call/wrapper:\n%s", res.Body)
	}
	moved.Body = strings.Replace(moved.Body, strings.TrimSpace(callLine), "", 1)
	moved.Body = strings.Replace(moved.Body, "data = make([]*models.TxAResponse, 0)", "data = make([]*models.TxAResponse, 0)\n"+callLine, 1)
	errs := detControllerGates(opts, &moved, c, calls)
	found := false
	for _, e := range errs {
		if strings.Contains(e, "inside the ExecTransaction closure") {
			found = true
		}
	}
	if !found {
		t.Errorf("gate accepted tx call moved outside closure: %v", errs)
	}

	// Dropped tx call: no closure, no tx error, accounted TODO.
	m2 := &plan.Mapping{Service: "txd", Module: "app/txd",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "TxD", Route: "/txd/a"}}}
	opts2, svc2, p2, _ := detConvertFixture(t, detGateTxDroppedSrc, m2)
	res2, err := svc2.DeterministicControllerRender("TxD", p2)
	if err != nil {
		t.Fatal(err)
	}
	if res2.TxWrapped {
		t.Errorf("dropped tx call wrapped:\n%s", res2.Body)
	}
	c2 := svc2.ConditionOf("TxD")
	_, calls2, _ := svc2.BranchCalls(c2, p2)
	if errs := detControllerGates(opts2, res2, c2, calls2); len(errs) > 0 {
		t.Errorf("dropped tx call fixture failed gates: %v\n%s", errs, res2.Body)
	}
}

func TestDetFnHelperGateAcceptsRenderedScopeAndRejectsMissingCall(t *testing.T) {
	src := `void SVC_SCOPE(TPSVCINFO *rqst) {
	char c_id[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ACCT_REF, 0, c_id, 0);
	i_ret = fn_scope(c_service, c_id);
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}

int fn_scope(char *c_id)
{
	char c_out;
	EXEC SQL SELECT A INTO :sql_a FROM T_A WHERE ID = :c_id;
	if (strcmp(c_id, "A") == 0) {
		EXEC SQL SELECT B INTO :sql_b FROM T_B WHERE ID = :c_id;
		EXEC SQL UPDATE T_A SET V = :sql_b WHERE ID = :c_id;
	}
	EXEC SQL DELETE FROM T_B WHERE ID = :c_id;
	return 0;
}
`
	opts, svc, p, _ := detConvertFixture(t, src, &plan.Mapping{Service: "scope", Module: "app/scope"})
	var h plan.FnHelper
	for _, hh := range p.FnHelpers {
		if hh.Name == "fn_scope" {
			h = hh
		}
	}
	if h.GoName == "" {
		t.Skip("fn_scope not exposed as fn helper")
	}
	res, err := svc.DeterministicFnHelperRender(h.GoName, p)
	if err != nil {
		t.Fatal(err)
	}
	calls, err := svc.StoreCallsFor(detHelperQueryIDs(p, h.GoName), p)
	if err != nil {
		t.Fatal(err)
	}
	structName := "scopeController"
	if errs := detFnHelperGate(res, h, structName, calls, receiverOf(opts), stubNames(opts)); len(errs) > 0 {
		t.Fatalf("rendered fn helper failed gate: %v\n%s", errs, res.Body)
	}
	// Remove an emitted call -> gate fails orchestration contract.
	bad := *res
	for _, r := range res.EmittedCalls {
		bad.Body = strings.Replace(res.Body, r.Name+"(", "NoSuch"+r.Name+"(", 1)
		break
	}
	if errs := detFnHelperGate(&bad, h, structName, calls, receiverOf(opts), stubNames(opts)); len(errs) == 0 {
		t.Errorf("gate accepted fn helper missing emitted call")
	}
}

const detGateScenarioPreambleSrc = `void SVC_SCEN(TPSVCINFO *rqst) {
	char c_flag;
	char c_acc[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_FLAG_FLG, 0, &c_flag, 0);
	Fget32(ptr_fml_Ibuffer, FML_ACCT_REF, 0, c_acc, 0);
	EXEC SQL SELECT TA INTO :sql_ta FROM T_TA WHERE X = 1;
	if (c_flag == 'A') {
		EXEC SQL SELECT B INTO :sql_b FROM T_B WHERE ID = :sql_ta;
		Fadd32(ptr_fml_Obuffer, FML_PRODUCT_B, &sql_b, 0);
		Fadd32(ptr_fml_Obuffer, FML_TA, &sql_ta, 0);
	} else if (c_flag == 'B') {
		EXEC SQL SELECT C INTO :sql_c FROM T_C WHERE ID = :sql_ta;
		Fadd32(ptr_fml_Obuffer, FML_PRODUCT_C, &sql_c, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func TestDetControllerGatesScenarioPreambleScope(t *testing.T) {
	m := &plan.Mapping{Service: "scen", Module: "app/scen",
		Endpoints: []plan.Endpoint{{ScenarioFilter: "c_flag == 'A'", Name: "ScenA", Route: "/scen/a"}}}
	opts, svc, p, _ := detConvertFixture(t, detGateScenarioPreambleSrc, m)
	res, err := svc.DeterministicControllerRender("ScenA", p)
	if err != nil {
		t.Fatal(err)
	}
	c := svc.ConditionOf("ScenA")
	_, calls, _ := svc.BranchCalls(c, p)
	if errs := detControllerGates(opts, res, c, calls); len(errs) > 0 {
		t.Fatalf("scenario preamble fixture failed gates: %v\n%s", errs, res.Body)
	}
}

func TestTuxedoGateIgnoresCommentsAndStrings(t *testing.T) {
	comment := "// TODO tpcall( EXEC SQL SQLCODE errlog(\nvar x = 1\n"
	if errs := controllerTuxedoErrs(comment); len(errs) != 0 {
		t.Errorf("comment tripped tuxedo gate: %v", errs)
	}
	str := "s := \"tpcall( EXEC SQL SQLCODE\"\n_ = s\n"
	if errs := controllerTuxedoErrs(str); len(errs) != 0 {
		t.Errorf("string literal tripped tuxedo gate: %v", errs)
	}
	real := "tpcall(\"SVC\", buf, 0)\n"
	if errs := controllerTuxedoErrs(real); len(errs) == 0 {
		t.Errorf("real tpcall( call passed gate")
	}
}

func TestPlaceholderReasonCodeGateVsNoStore(t *testing.T) {
	ctrl := placeholderControllerBody("ItemHistory", &detBodyError{
		Unit:   "ItemHistory",
		Errors: []string{"orchestration contract: x missing"},
	})
	if !strings.Contains(ctrl, gen.DetGateFailedMark) || strings.Contains(ctrl, gen.NoStoreCallsMark) {
		t.Errorf("controller placeholder reason wrong:\n%s", ctrl)
	}
	fn := placeholderFnHelperMethod(synFixedHelper(), "tuxController", &detBodyError{
		Unit: "FnSaveDummyProfile", Helper: true, Errors: []string{"bad"},
	})
	if !strings.Contains(fn, gen.DetGateFailedMark) || strings.Contains(fn, gen.NoStoreCallsMark) {
		t.Errorf("fn placeholder reason wrong:\n%s", fn)
	}
	ns := placeholderFnHelperMethod(synFixedHelper(), "tuxController", &detNoStoreError{Unit: "FnSaveDummyProfile"})
	if !strings.Contains(ns, gen.NoStoreCallsMark) {
		t.Errorf("no-store placeholder lost R-NO-STORE-CALLS:\n%s", ns)
	}
}
