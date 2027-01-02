package gen

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tux-migration-tool/internal/budget"
	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/plan"
	"tux-migration-tool/internal/walkreport"
)

func synDetService(t *testing.T, src string, m *plan.Mapping) (*Service, *plan.Plan) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "SVC_SYN.pc")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := ir.ExtractFileOpts(path, ir.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if m == nil {
		m = &plan.Mapping{Service: "syn", Module: "app/syn"}
	}
	p, err := plan.Build(plan.Options{Main: f, Source: src, Mapping: m, Budget: budget.New(12000, 4000, 4)})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(Options{Plan: p, Main: f, Source: src})
	if err != nil {
		t.Fatal(err)
	}
	return svc, p
}

func synParseFnHelper(body string) error {
	_, err := parser.ParseFile(token.NewFileSet(), "helper.go", "package controller\n\n"+body, 0)
	return err
}

// SYN_GATE_UNRENDERABLE: one projectable read and one unrenderable loop
// carrying a planned read.
const synGateUnrenderableSrc = `void SVC_GATE(TPSVCINFO *rqst) {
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

// SYN_TUXEDO_COMMENT: an unrenderable branch whose legacy condition text
// contains tpcall(, so the flow gap TODO echoes it in a comment.
const synTuxedoCommentSrc = `void SVC_TUX(TPSVCINFO *rqst) {
	char c_mode;
	char c_flag;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	Fget32(ptr_fml_Ibuffer, FML_FLAG_FLG, 0, &c_flag, 0);
	if (c_mode == 'A') {
		if (tpcall(c_flag) == 0) {
			EXEC SQL SELECT A INTO :sql_a FROM T_A WHERE X = 1;
			Fadd32(ptr_fml_Obuffer, FML_PRODUCT_A, &sql_a, 0);
		}
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

// SYN_HELPER_LEAK: a helper with an out-param inside an unrenderable loop;
// the response writes the out-param host.
const synHelperLeakSrc = `void SVC_LEAK(TPSVCINFO *rqst) {
	char c_mode;
	char c_acc[12];
	long l_qty;
	long i;
	long l_count;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_MODE_FLG, 0, &c_mode, 0);
	Fget32(ptr_fml_Ibuffer, FML_ACCT_REF, 0, c_acc, 0);
	if (c_mode == 'A') {
		for (i = 0; i < l_count; i++) {
			i_ret = fn_fill(c_ServiceName, c_acc, &l_qty, c_errmsg);
		}
		Fadd32(ptr_fml_Obuffer, FML_QTY, &l_qty, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}

int fn_fill(char *c_ServiceName, char *c_acc, long *l_qty, char *c_errmsg)
{
	*l_qty = 1;
	return 0;
}
`

// SYN_SCENARIO_PREAMBLE: shared preamble read consumed by body and shaping.
const synScenarioPreambleSrc = `void SVC_SCEN(TPSVCINFO *rqst) {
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

// SYN_FN_HELPER_SCOPE: fn helper with nested branch capture, error call in a
// branch and a later error call.
const synFnHelperScopeSrc = `void SVC_SCOPE(TPSVCINFO *rqst) {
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

// SYN_FN_HELPER_DROPPED: an unrenderable branch inside a fn helper; its call
// is omitted with a TODO and never reported as an unconditional guard leak.
const synFnHelperDroppedSrc = `void SVC_FND(TPSVCINFO *rqst) {
	char c_id[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ACCT_REF, 0, c_id, 0);
	i_ret = fn_drop(c_service, c_id);
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}

int fn_drop(char *c_id)
{
	char c_flag;
	EXEC SQL SELECT A INTO :sql_a FROM T_A WHERE ID = :c_id;
	if (c_flag == 'A') {
		EXEC SQL UPDATE T_A SET V = :sql_a WHERE ID = :c_id;
	}
	return 0;
}
`

// SYN_TX_DROPPED: a DML call only inside an unrenderable loop.
const synTxDroppedSrc = `void SVC_TX(TPSVCINFO *rqst) {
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

// SYN_NO_STORE: helper with FML/tpcall only, no SQL.
const synNoStoreSrc = `void SVC_NS(TPSVCINFO *rqst) {
	char c_id[12];
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_ACCT_REF, 0, c_id, 0);
	i_ret = fn_nostore(c_service, c_id);
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}

int fn_nostore(char *c_id)
{
	return 0;
}
`

func TestTPCallPlaceholderDocCommentNoCensusFalsePositive(t *testing.T) {
	p := &plan.Plan{Units: []plan.Unit{
		{
			ID: "u01", Kind: plan.KindTPCall, Name: "TPCallWidget",
			SourceFile: "widget_source.pc", SourceLines: "10-12",
			TP: &ir.TPCall{Service: "SVC_WIDGET", StartLine: 10, EndLine: 12},
		},
		{
			ID: "u02", Kind: plan.KindTPCall, Name: "TPCallOther",
			SourceFile: "other_source.pc", SourceLines: "20-22",
			TP: &ir.TPCall{Service: "SVC_OTHER", StartLine: 20, EndLine: 22},
		},
	}}
	svc := &Service{}
	out, err := svc.PlaceholderFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "gap-inventory marker (PF-4.5)") {
		t.Errorf("doc comment not reworded:\n%s", out)
	}
	if strings.Contains(out, "`tuxconv:TODO` greps") {
		t.Errorf("generated doc comment still carries a literal marker token:\n%s", out)
	}
	if got := strings.Count(out, walkreport.TODOPrefix); got != 2 {
		t.Errorf("expected exactly 2 real tpcall markers, got %d:\n%s", got, out)
	}
	gaps := walkreport.CensusFile("controller/tpcall_placeholders.go", []byte(out))
	if len(gaps) != 2 {
		t.Fatalf("expected 2 census gaps, got %d: %+v", len(gaps), gaps)
	}
	c := walkreport.Census{}
	for _, g := range gaps {
		if g.Reason != walkreport.ReasonTPCallNotRendered {
			t.Errorf("placeholder marker %q classified %s, want %s",
				g.Message, g.Reason, walkreport.ReasonTPCallNotRendered)
		}
		c.Add(g)
	}
	report := &walkreport.WalkReport{Target: "synthetic", Census: &c}
	if findings := report.Tidy(); len(findings) != 0 {
		t.Fatalf("tpcall placeholder census has Tidy findings: %v", findings)
	}
	if c.ByCode[walkreport.ReasonTPCallNotRendered] != 2 || c.ByCode[walkreport.ReasonUnclassified] != 0 {
		t.Fatalf("tpcall placeholder code counts wrong: %v", c.ByCode)
	}
}

func TestSynGateUnrenderableEmitsCallAndOmittedTodo(t *testing.T) {
	m := &plan.Mapping{Service: "gate", Module: "app/gate",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "GateA", Route: "/gate/a"}}}
	svc, p := synDetService(t, synGateUnrenderableSrc, m)
	res, err := svc.DeterministicControllerRender("GateA", p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Body, "c.store.GetTB(ctx)") {
		t.Errorf("emitted call missing:\n%s", res.Body)
	}
	if len(res.EmittedCalls) != 1 || len(res.OmittedCalls) != 1 {
		t.Errorf("emitted=%d omitted=%d, want 1/1:\n%s", len(res.EmittedCalls), len(res.OmittedCalls), res.Body)
	}
	if !strings.Contains(res.Body, "tuxconv:TODO "+CallNotRenderedMark+": store call c.store.GetTA at line") {
		t.Errorf("missing omitted call TODO:\n%s", res.Body)
	}
	for _, line := range strings.Split(res.Body, "\n") {
		if i := strings.Index(line, "tuxconv:TODO"); i >= 0 {
			if code := walkreport.Classify(strings.TrimSpace(line[i+len("tuxconv:TODO"):])); code == walkreport.ReasonUnclassified {
				t.Errorf("unclassified TODO: %s", line)
			}
		}
	}
	// Rerun byte-identical.
	again, err := svc.DeterministicControllerRender("GateA", p)
	if err != nil {
		t.Fatal(err)
	}
	if again.Body != res.Body {
		t.Errorf("rerun not byte-identical")
	}
}

func TestSynTuxedoCommentGapIsSafeForGate(t *testing.T) {
	m := &plan.Mapping{Service: "tux", Module: "app/tux",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "TuxA", Route: "/tux/a"}}}
	svc, p := synDetService(t, synTuxedoCommentSrc, m)
	body, err := svc.DeterministicControllerBody("TuxA", p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "tpcall(") {
		t.Fatalf("fixture gap did not echo tpcall( into a comment:\n%s", body)
	}
	if !strings.Contains(body, CallNotRenderedMark) {
		t.Errorf("omitted call not accounted:\n%s", body)
	}
}

func TestSynHelperLeakOmitsLocalAndAccountsHelper(t *testing.T) {
	m := &plan.Mapping{Service: "leak", Module: "app/leak",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "LeakA", Route: "/leak/a"}}}
	svc, p := synDetService(t, synHelperLeakSrc, m)
	res, err := svc.DeterministicControllerRender("LeakA", p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Body, "l_qty") {
		t.Errorf("omitted helper local leaked into body:\n%s", res.Body)
	}
	if len(res.EmittedHelpers) != 0 || len(res.OmittedHelpers) != 1 {
		t.Errorf("helpers emitted=%d omitted=%d, want 0/1:\n%s", len(res.EmittedHelpers), len(res.OmittedHelpers), res.Body)
	}
	if !strings.Contains(res.Body, CallNotRenderedMark+": helper FnFill at line") {
		t.Errorf("omitted helper not accounted:\n%s", res.Body)
	}
}

func TestSynScenarioPreambleKeepsReadAtRootAndOnce(t *testing.T) {
	m := &plan.Mapping{Service: "scen", Module: "app/scen",
		Endpoints: []plan.Endpoint{{ScenarioFilter: "c_flag == 'A'", Name: "ScenA", Route: "/scen/a"}}}
	svc, p := synDetService(t, synScenarioPreambleSrc, m)
	body, err := svc.DeterministicControllerBody("ScenA", p)
	if err != nil {
		t.Fatal(err)
	}
	call := "c.store.GetTTa(ctx)"
	if strings.Count(body, call) != 1 {
		t.Errorf("preamble read emitted %d times, want 1:\n%s", strings.Count(body, call), body)
	}
	ta := strings.Index(body, call)
	tb := strings.Index(body, "c.store.GetTB(ctx")
	if ta < 0 || (tb >= 0 && ta > tb) {
		t.Errorf("preamble read not ordered before body (ta=%d tb=%d):\n%s", ta, tb, body)
	}
	if strings.Contains(body, "undefined") {
		t.Errorf("body mentions undefined:\n%s", body)
	}
}

func TestSynFnHelperScopeDeclaresErr(t *testing.T) {
	svc, p := synDetService(t, synFnHelperScopeSrc, &plan.Mapping{Service: "scope", Module: "app/scope"})
	var h *plan.FnHelper
	for i := range p.FnHelpers {
		if p.FnHelpers[i].Name == "fn_scope" {
			h = &p.FnHelpers[i]
		}
	}
	if h == nil {
		t.Fatal("fn_scope not in plan helpers")
	}
	res, err := svc.DeterministicFnHelperRender(h.GoName, p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Body, "var err error") {
		t.Errorf("fn helper body lacks method-scope err:\n%s", res.Body)
	}
	if err := synParseFnHelper(res.Body); err != nil {
		t.Errorf("fn helper body does not parse: %v\n%s", err, res.Body)
	}
	if len(res.OmittedCalls)+len(res.EmittedCalls) != len(res.PlannedCalls) {
		t.Errorf("calls not partitioned:\n%s", res.Body)
	}
	if strings.Contains(res.Body, CallOutsideItsGuard) {
		t.Errorf("omitted/guarded call reported as an unconditional guard leak:\n%s", res.Body)
	}
	if !res.TxWrapped {
		t.Errorf("expected tx-wrapped helper fixture:\n%s", res.Body)
	}
}

func TestSynFnHelperDroppedCallNotGuardLeak(t *testing.T) {
	svc, p := synDetService(t, synFnHelperDroppedSrc, &plan.Mapping{Service: "fnd", Module: "app/fnd"})
	var h *plan.FnHelper
	for i := range p.FnHelpers {
		if p.FnHelpers[i].Name == "fn_drop" {
			h = &p.FnHelpers[i]
		}
	}
	if h == nil {
		t.Skip("fixture did not expose fn_drop")
	}
	res, err := svc.DeterministicFnHelperRender(h.GoName, p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Body, CallNotRenderedMark) {
		t.Errorf("omitted branch call not accounted:\n%s", res.Body)
	}
	if strings.Contains(res.Body, CallOutsideItsGuard) {
		t.Errorf("omitted call reported as unconditional guard leak:\n%s", res.Body)
	}
}

func TestSynTxDroppedHasNoEmptyClosure(t *testing.T) {
	m := &plan.Mapping{Service: "txdrop", Module: "app/txdrop",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "TxA", Route: "/tx/a"}}}
	svc, p := synDetService(t, synTxDroppedSrc, m)
	res, err := svc.DeterministicControllerRender("TxA", p)
	if err != nil {
		t.Fatal(err)
	}
	if res.TxWrapped || strings.Contains(res.Body, "ExecTransaction") {
		t.Errorf("dropped tx call forced an empty tx closure:\n%s", res.Body)
	}
	if !strings.Contains(res.Body, CallNotRenderedMark) {
		t.Errorf("dropped tx call not accounted:\n%s", res.Body)
	}
}

func TestSynNoStoreKeepsNoStoreMarker(t *testing.T) {
	svc, p := synDetService(t, synNoStoreSrc, &plan.Mapping{Service: "nostore", Module: "app/nostore"})
	var h *plan.FnHelper
	for i := range p.FnHelpers {
		if p.FnHelpers[i].Name == "fn_nostore" {
			h = &p.FnHelpers[i]
		}
	}
	if h == nil {
		t.Skip("fixture did not expose fn_nostore as a fn helper")
	}
	body, err := svc.DeterministicFnHelperBody(h.GoName, p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, NoStoreCallsMark) {
		t.Errorf("empty helper lacks %s:\n%s", NoStoreCallsMark, body)
	}
}
