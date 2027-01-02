package walkreport

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tux-migration-tool/internal/ledger"
	"tux-migration-tool/internal/plan"
)

func TestCensusFindsTrailingBlockEmbeddedAndMalformedTODOs(t *testing.T) {
	src := `package controller

func (c *ctl) A() {
	x := 1 // tuxconv:TODO FnCall(arg): no request-field provenance — trailing comment
	_ = x
	/* tuxconv:TODO R-CALL-NOT-RENDERED: store call c.store.X at line 4 — block comment */
	// note tuxconv:TODO R-TPCALL: tpcall calls "SVC" at legacy line 9
	// tuxconv:TODO ??? malformed unknown shape
}
`
	gaps := CensusFile("controller/ctl.go", []byte(src))
	if len(gaps) != 4 {
		t.Fatalf("expected 4 TODOs (trailing/block/embedded/malformed), got %d: %+v", len(gaps), gaps)
	}
	wantCodes := []string{
		ReasonHelperArgUnresolved,
		ReasonCallNotRendered,
		ReasonTPCallNotRendered,
		ReasonUnclassified,
	}
	for i, want := range wantCodes {
		if gaps[i].Reason != want {
			t.Errorf("gap %d (%q) reason=%s want %s", i, gaps[i].Message, gaps[i].Reason, want)
		}
	}
	for _, g := range gaps {
		if g.Method != "A" {
			t.Errorf("gap at line %d not attributed to method A: %q", g.Line, g.Method)
		}
	}
}

func writeFile(t *testing.T, base, rel, content string) {
	t.Helper()
	p := filepath.Join(base, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func reconcileFixture(t *testing.T, complete bool) (string, *plan.Plan, *ledger.Ledger) {
	t.Helper()
	root := t.TempDir()
	m := &plan.Mapping{
		Service: "svc", Module: "app/svc",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "GetA", Route: "/svc/a"}},
		DBMethods: map[string]plan.MethodPin{},
	}
	p := &plan.Plan{
		Service: "svc", Module: "app/svc", Mapping: m,
		Units: []plan.Unit{
			{ID: "u01", Kind: plan.KindControllerMethod, Name: "GetA", TargetPath: "app/svc/controller/svc.go"},
			{ID: "u02", Kind: plan.KindFnHelper, Name: "FnH", TargetPath: "app/svc/controller/fns.go"},
			{ID: "u03", Kind: plan.KindDBMethod, Name: "GetOne", TargetPath: "app/svc/db/svc.go"},
			{ID: "u04", Kind: plan.KindHandlerMethod, Name: "GetA", TargetPath: "app/svc/handler/svc.go"},
		},
		Stubs: []plan.Stub{{Fn: "fn_missing", Endpoints: []string{"GetA"}}},
	}
	led := &ledger.Ledger{Service: "svc", Units: map[string]*ledger.Entry{
		"u01": {ID: "u01", Kind: string(plan.KindControllerMethod), Name: "GetA", Status: ledger.StatusAppended},
		"u02": {ID: "u02", Kind: string(plan.KindFnHelper), Name: "FnH", Status: ledger.StatusAppended},
		"u03": {ID: "u03", Kind: string(plan.KindDBMethod), Name: "GetOne", Status: ledger.StatusAppended},
		"u04": {ID: "u04", Kind: string(plan.KindHandlerMethod), Name: "GetA", Status: ledger.StatusAppended},
	}}
	writeFile(t, root, "svc/controller/interface.go", `package controller
import "context"
type SvcController interface {
	GetA(ctx context.Context) error
}
`)
	writeFile(t, root, "svc/db/interface.go", `package db
type SvcStore interface {
	GetOne() error
}
`)
	writeFile(t, root, "svc/db/svc.go", `package db
func (s *store) GetOne() error { return nil }
`)
	writeFile(t, root, "svc/handler/interface.go", `package handler
type SvcHandler interface {
	GetA()
}
`)
	writeFile(t, root, "svc/handler/svc.go", `package handler
func (h *svcHandler) GetA() {}
`)
	if complete {
		writeFile(t, root, "svc/controller/svc.go", `package controller
import "context"
func (c *svcController) GetA(ctx context.Context) error { return nil }
`)
		writeFile(t, root, "svc/controller/fns.go", `package controller
func (c *svcController) FnH() int { return 0 }
`)
		writeFile(t, root, "svc/controller/fnstubs.go", `package controller
func fnMissing() int { return 0 }
`)
	} else {
		// Missing controller method GetA? Keep GetA but omit helper; also
		// panic stub and missing interface method.
		writeFile(t, root, "svc/controller/svc.go", `package controller
import "context"
func (c *svcController) GetA(ctx context.Context) error { return nil }
`)
		// Controller interface declares Extra without implementation.
		writeFile(t, root, "svc/controller/interface.go", `package controller
import "context"
type SvcController interface {
	GetA(ctx context.Context) error
	Extra(ctx context.Context) error
}
`)
		writeFile(t, root, "svc/controller/fnstubs.go", "package controller\nfunc FnMissing() int { panic(\"todo\") }\n")
		m.DBMethods["q9"] = plan.MethodPin{Name: "GetOrphan"}
	}
	return root, p, led
}

func TestReconcileDetectsMissingAndPassesComplete(t *testing.T) {
	// Incomplete tree: missing helper method, missing interface method,
	// panic stub, orphan query (mapping pin q9 not planned).
	root, p, led := reconcileFixture(t, false)
	rec, err := Reconcile(ReconcileInput{Plan: p, Mapping: p.Mapping, Ledger: led, Tree: root, Queries: []string{"q1"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.MissingHelpers) == 0 || rec.MissingHelpers[0] != "FnH" {
		t.Errorf("expected missing helper FnH, got %v", rec.MissingHelpers)
	}
	if len(rec.MissingDBMethods) != 0 {
		t.Errorf("expected db method present, missing=%v", rec.MissingDBMethods)
	}
	if len(rec.InterfaceMissing) == 0 || !strings.Contains(strings.Join(rec.InterfaceMissing, ","), "controller.Extra") {
		t.Errorf("expected missing interface method controller.Extra, got %v", rec.InterfaceMissing)
	}
	if rec.Stubs == nil || rec.Stubs.Panic != 1 || len(rec.Stubs.PanicNames) != 1 || rec.Stubs.PanicNames[0] != "FnMissing" {
		t.Errorf("expected one panic stub FnMissing, got %+v", rec.Stubs)
	}
	if len(rec.OrphanQueries) == 0 || !contains(rec.OrphanQueries, "q9") || !contains(rec.OrphanQueries, "q1") {
		t.Errorf("expected orphan queries q1/q9, got %v", rec.OrphanQueries)
	}
	findings := rec.Findings(nil)
	if len(findings) == 0 {
		t.Fatalf("expected strict findings for incomplete tree")
	}
	// Waiver passes the flagged category.
	if len(rec.Findings([]string{"panic-stub", "missing-helper", "missing-interface", "orphan-query", "missing-file"})) != 0 {
		t.Errorf("waivers did not suppress findings: %v", rec.Findings([]string{"panic-stub", "missing-helper", "missing-interface", "orphan-query", "missing-file"}))
	}

	// Complete fixture: no findings; a non-panic synthesized stub counts as
	// synthesized (not declined/panic).
	root2, p2, led2 := reconcileFixture(t, true)
	p2.Mapping.DBMethods = map[string]plan.MethodPin{}
	rec2, err := Reconcile(ReconcileInput{Plan: p2, Mapping: p2.Mapping, Ledger: led2, Tree: root2})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec2.MissingHelpers) != 0 || len(rec2.InterfaceMissing) != 0 || len(rec2.OrphanQueries) != 0 {
		t.Errorf("complete fixture should have no gaps: %+v", rec2)
	}
	if rec2.Stubs == nil || rec2.Stubs.Panic != 0 || rec2.Stubs.Synthesized != 1 || rec2.Stubs.Declined != 0 {
		t.Errorf("complete stub inventory wrong: %+v", rec2.Stubs)
	}
	if f := rec2.Findings(nil); len(f) != 0 {
		t.Errorf("complete fixture should pass strict findings, got %v", f)
	}
}

func TestReconcileDetectsMissingControllerFile(t *testing.T) {
	root, p, led := reconcileFixture(t, true)
	if err := os.Remove(filepath.Join(root, "svc", "controller", "svc.go")); err != nil {
		t.Fatal(err)
	}
	rec, err := Reconcile(ReconcileInput{Plan: p, Mapping: p.Mapping, Ledger: led, Tree: root})
	if err != nil {
		t.Fatal(err)
	}
	if !contains(rec.MissingControllers, "GetA") {
		t.Errorf("expected missing controller GetA, got %v", rec.MissingControllers)
	}
	if !contains(rec.MissingFiles, "controller/svc.go") {
		t.Errorf("expected missing controller file, got %v", rec.MissingFiles)
	}
	if !contains(rec.InterfaceMissing, "controller.GetA") && !contains(rec.InterfaceMissing, "controller.Extra") {
		// interface may still be satisfied by no methods? controller/interface
		// has GetA and no implementation; must report interface missing too.
		t.Errorf("expected interface missing entries, got %v", rec.InterfaceMissing)
	}
}

func contains(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

func TestClassifyPinnedShapes(t *testing.T) {
	cases := []struct {
		name string
		msg  string
		want string
	}{
		// Existing pinned corpus shapes — each must keep its reason code.
		{
			name: "helper-arg-request-field",
			msg:  `FnSaveWidget(c_widget_id): no request-field provenance — zero value passed; LLM maps it`,
			want: ReasonHelperArgUnresolved,
		},
		{
			name: "store-arg-request-field",
			msg:  `WidgetRecord.dWidgetField: no request-field provenance for "d_widget_field" — zero value passed; LLM maps it`,
			want: ReasonStoreArgUnresolved,
		},
		{
			name: "store-arg-request-field-derived-detail",
			msg:  `WidgetRecord.dWidgetField: no request-field provenance for "d_widget_field" (assignment at line 42 has no resolvable expression) — zero value passed; LLM maps it`,
			want: ReasonStoreArgUnresolved,
		},
		{
			name: "response-fields-without-row-source",
			msg:  `response fields without row source (zero values): WidgetId, WidgetName`,
			want: ReasonResponseFieldUnresolved,
		},
		{
			name: "no-row-source-readless",
			msg:  `no row source — response fields are zero values; LLM shapes them`,
			want: ReasonResponseFieldUnresolved,
		},
		{
			name: "response-field-no-match",
			msg:  `getWidget (WidgetRow) has no response-field match — kept for its error check; LLM may map it`,
			want: ReasonResponseFieldUnresolved,
		},
		{
			name: "no-store-calls-helper",
			msg:  `R-NO-STORE-CALLS: FnFindWidget — the helper body rendered empty; its statements are not represented in this method`,
			want: ReasonNoStoreCalls,
		},
		{
			name: "no-store-calls-controller",
			msg:  `no store calls resolved — legacy logic needs the LLM seam`,
			want: ReasonNoStoreCalls,
		},
		{
			name: "nested-helper-arg",
			msg:  `FnInsertWidget(c_widget_id): no helper-param provenance — zero value passed; LLM maps it`,
			want: ReasonNestedHelperArgUnresolved,
		},
		{
			name: "control-flow-summary",
			msg:  `R-CONTROL-FLOW-NOT-RENDERED: FnSaveWidget — 3 of 5 branch/loop constructs in the legacy body are not rendered as Go control flow; the statements below are this method's whole walk, so every construct listed here is work this method does not do`,
			want: ReasonControlFlowNotRendered,
		},
		{
			name: "control-flow-cursor-dispatch",
			msg:  `R-CONTROL-FLOW-NOT-RENDERED: cursor dispatch widget — 2 variant guard(s) cannot be mapped to Go; no variant is selected here (legacy guards: x)`,
			want: ReasonControlFlowNotRendered,
		},
		{
			name: "call-outside-guard",
			msg:  `R-CALL-OUTSIDE-ITS-GUARD: FnSaveWidget at line 4707 is emitted unconditionally, but the legacy source guards it with the branch at line 4704 (widget_flag == 'A') — the call runs on paths where the C does not`,
			want: ReasonCallOutsideItsGuard,
		},
		{
			name: "tpcall-helper-site",
			msg:  `R-TPCALL: tpcall calls "SVC_WIDGET" at legacy line 4393 — a call into another service is not rendered; FnX returns the failure status so its caller's check fires rather than continuing without the reply`,
			want: ReasonTPCallNotRendered,
		},
		{
			name: "tpcall-controller-site",
			msg:  `tpcall SVC_WIDGET site omitted — placeholder in tpcall_placeholders.go`,
			want: ReasonTPCallNotRendered,
		},
		{
			name: "response-read-kept",
			msg:  `R-RESPONSE-READ-KEPT: getWidget (WidgetRow) feeds no response field — the walk keeps it for its own sake; LLM need not map it`,
			want: ReasonResponseReadKept,
		},
		{
			name: "call-not-rendered-store",
			msg:  `R-CALL-NOT-RENDERED: store call c.store.GetWidget at line 42 — outside an unrenderable branch`,
			want: ReasonCallNotRendered,
		},
		{
			name: "call-not-rendered-helper",
			msg:  `R-CALL-NOT-RENDERED: helper FnFillWidget at line 51 — outside an unrenderable loop`,
			want: ReasonCallNotRendered,
		},
		{
			name: "det-gate-failed",
			msg:  `R-DET-GATE-FAILED: GetWidget — deterministic body failed its gates`,
			want: ReasonDetGateFailed,
		},
		{
			name: "llm-failed",
			msg:  `R-LLM-FAILED: GetWidget — the LLM seam failed validation for this unit`,
			want: ReasonLLMFailed,
		},
		{
			name: "error-policy-unclassified",
			msg:  `R-ERROR-POLICY-UNCLASSIFIED: line 77 guard "sqlcode OR widget_flag" — default policy kept`,
			want: ReasonErrorPolicyUnclassified,
		},
		{
			name: "no-rows-polarity-mismatch",
			msg:  `R-NO-ROWS-POLARITY-MISMATCH: GetWidget declared strict, emitted tolerant`,
			want: ReasonNoRowsPolarityMismatch,
		},
		{
			name: "unclassified-malformed",
			msg:  `??? malformed shape`,
			want: ReasonUnclassified,
		},

		// Previously unclassified shapes from the audit (synthetic names).
		{
			name: "unresolved-helper-omitted",
			msg:  `unresolved helper fn_widget_stub call omitted — LLM maps it to the package stub`,
			want: ReasonCallNotRendered,
		},
		{
			name: "scalar-unused-in-shaping",
			msg:  `scalar getWidget unused in shaping — LLM maps its branch role`,
			want: ReasonResponseFieldUnresolved,
		},
		{
			name: "scalar-mapped-by-position",
			msg:  `scalar getWidget mapped to WidgetName by position — verify`,
			want: ReasonResponseFieldUnresolved,
		},
		{
			name: "tpcall-placeholder-marker",
			msg:  `tp:SVC_WIDGET — widget_source.pc:10-12`,
			want: ReasonTPCallNotRendered,
		},
		{
			name: "fn-helper-store-arg-wording",
			msg:  `FnSaveWidget.c_widget_id: no helper-param provenance for "c_widget_id" (assignment at line 42 has no resolvable expression) — zero value passed; LLM maps it`,
			want: ReasonStoreArgUnresolved,
		},
		{
			name: "fn-helper-store-arg-plain",
			msg:  `FnSaveWidget.c_widget_id: no helper-param provenance for "c_widget_id" — zero value passed; LLM maps it`,
			want: ReasonStoreArgUnresolved,
		},
		{
			name: "repeated-response-field",
			msg:  `repeated response field widget_tag: occurrence loop values unresolved — LLM maps them`,
			want: ReasonResponseFieldUnresolved,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(tc.msg); got != tc.want {
				t.Errorf("Classify(%q) = %s, want %s", tc.msg, got, tc.want)
			}
		})
	}
}

func TestCensusOccurrenceAndNormalizedShapeReporting(t *testing.T) {
	src := `package controller

func (c *ctl) GetA() {
	// tuxconv:TODO FnOne(alpha): no request-field provenance for "alpha_id" — zero value passed; LLM maps it
	// tuxconv:TODO FnTwo(beta): no request-field provenance for "beta_id" — zero value passed; LLM maps it
	// tuxconv:TODO FnThree(gamma): no request-field provenance for "gamma_id" (assignment at line 12 has no resolvable expression) — zero value passed; LLM maps it
	// tuxconv:TODO R-CALL-NOT-RENDERED: store call c.store.GetAlpha at line 10 — not rendered
	// tuxconv:TODO R-CALL-NOT-RENDERED: store call c.store.GetBeta at line 20 — not rendered
	// tuxconv:TODO R-CALL-NOT-RENDERED: store call c.store.GetAlpha at line 10 — not rendered
	// tuxconv:TODO R-CALL-NOT-RENDERED: helper FnFillThing at line 30 — not rendered
	// tuxconv:TODO R-TPCALL: tpcall calls "SVC_ALPHA" at legacy line 99 — call not rendered
	// tuxconv:TODO tp:SVC_BETA — beta_source.pc:10-12
}
`
	gaps := CensusFile("controller/ctl.go", []byte(src))
	if len(gaps) != 9 {
		t.Fatalf("expected 9 occurrences, got %d", len(gaps))
	}
	var c Census
	for _, g := range gaps {
		if g.Reason == ReasonUnclassified {
			t.Fatalf("unexpected unclassified gap: %q", g.Message)
		}
		c.Add(g)
	}

	// Occurrence totals/ByCode stay raw and intact (5 helper-arg + 2 tpcall;
	// 3 store calls + 1 helper call = 4 call-not-rendered).
	if c.Total != 9 {
		t.Errorf("Total = %d, want 9", c.Total)
	}
	if c.ByCode[ReasonHelperArgUnresolved] != 3 ||
		c.ByCode[ReasonCallNotRendered] != 4 ||
		c.ByCode[ReasonTPCallNotRendered] != 2 {
		t.Errorf("ByCode changed occurrence semantics: %v", c.ByCode)
	}
	// Exact duplicates: only the repeated store-call line.
	if c.UniqueMessages != 8 || c.ExactRepeatOccurrences != 1 {
		t.Errorf("UniqueMessages=%d ExactRepeat=%d, want 8/1", c.UniqueMessages, c.ExactRepeatOccurrences)
	}
	// Normalized shapes: (1) helper-arg plain, (2) helper-arg with reason,
	// (3) store call, (4) helper call, (5) R-TPCALL marker, (6) tp: marker.
	if c.UniqueShapes != 6 {
		t.Errorf("UniqueShapes=%d, want 6; by shape: %v", c.UniqueShapes, c.ByShape)
	}
	if c.RepeatOccurrences != 3 {
		t.Errorf("RepeatOccurrences=%d, want 3", c.RepeatOccurrences)
	}
	if len(c.ByShape) != c.UniqueShapes {
		t.Errorf("ByShape len=%d != UniqueShapes=%d", len(c.ByShape), c.UniqueShapes)
	}
	sum := 0
	for _, n := range c.ByShape {
		sum += n
	}
	if sum != c.Total {
		t.Errorf("ByShape sums to %d, want Total %d", sum, c.Total)
	}
	if c.ByShape[`<ident>(<ident>): no request-field provenance for <str> — zero value passed; LLM maps it`] != 2 {
		t.Errorf("expected two plain helper-arg occurrences to collapse into one shape: %v", c.ByShape)
	}
	if c.ByShape[`<ident>(<ident>): no request-field provenance for <str> (assignment at line <num> has no resolvable expression) — zero value passed; LLM maps it`] != 1 {
		// The derived-detail reason text keeps this shape distinct from the
		// plain helper-arg shape.
		t.Errorf("derived-detail helper-arg shape did not remain distinct: %v", c.ByShape)
	}
	if c.ByShape[`R-CALL-NOT-RENDERED: store call <ident> at line <num> — not rendered`] != 3 {
		t.Errorf("store-call shape count wrong: %v", c.ByShape)
	}
	if c.ByShape[`R-CALL-NOT-RENDERED: helper <ident> at line <num> — not rendered`] != 1 {
		t.Errorf("helper-call shape did not remain distinct from store-call shape: %v", c.ByShape)
	}

	report := &WalkReport{Target: "synthetic", Census: &c}
	if findings := report.Tidy(); len(findings) != 0 {
		t.Fatalf("Tidy reported findings for classified census: %v", findings)
	}

	jsonData, err := MarshalJSON(report)
	if err != nil {
		t.Fatal(err)
	}
	jsonText := string(jsonData)
	for _, want := range []string{
		`"total": 9`,
		`"unique_messages": 8`,
		`"exact_repeat_occurrences": 1`,
		`"unique_shapes": 6`,
		`"repeat_occurrences": 3`,
		`"by_shape"`,
	} {
		if !strings.Contains(jsonText, want) {
			t.Errorf("JSON missing %s:\n%s", want, jsonText)
		}
	}

	var sb strings.Builder
	report.Render(&sb)
	text := sb.String()
	for _, want := range []string{
		"gap census: 9 TODO(s)",
		"occurrences: 9; unique exact messages: 8 (1 exact repeat(s)); unique message shapes: 6 (3 repeat(s) by normalized shape",
		"by message shape (normalized; not semantic root causes)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("text report missing %q:\n%s", want, text)
		}
	}
	var sb2 strings.Builder
	report.Render(&sb2)
	if sb.String() != sb2.String() {
		t.Errorf("text render is not deterministic")
	}
}

func TestMessageShapeDistinctVsDuplicate(t *testing.T) {
	same := [][2]string{
		{
			`FnSaveWidget(c_widget_id): no request-field provenance for "c_widget_id" — zero value passed; LLM maps it`,
			`FnLoadWidget(c_other_id): no request-field provenance for "c_other_id" — zero value passed; LLM maps it`,
		},
		{
			`R-CALL-NOT-RENDERED: store call c.store.GetWidget at line 42 — not rendered`,
			`R-CALL-NOT-RENDERED: store call c.store.PutWidget at line 500 — not rendered`,
		},
		{
			`scalar getWidget unused in shaping — LLM maps its branch role`,
			`scalar listWidgetRows unused in shaping — LLM maps its branch role`,
		},
		{
			`tp:SVC_WIDGET — widget_source.pc:10-12`,
			`tp:SVC_OTHER — other_source.pc:200`,
		},
	}
	for _, pair := range same {
		if a, b := MessageShape(pair[0]), MessageShape(pair[1]); a != b {
			t.Errorf("expected same shape:\n  %q -> %q\n  %q -> %q", pair[0], a, pair[1], b)
		}
	}
	distinct := [][2]string{
		{
			`R-CALL-NOT-RENDERED: store call c.store.GetWidget at line 42 — not rendered`,
			`R-CALL-NOT-RENDERED: helper FnFillWidget at line 42 — not rendered`,
		},
		{
			`FnSaveWidget(c_widget_id): no request-field provenance — zero value passed`,
			`FnSaveWidget(c_widget_id): no helper-param provenance — zero value passed`,
		},
		{
			`scalar getWidget unused in shaping — LLM maps its branch role`,
			`scalar getWidget mapped to WidgetName by position — verify`,
		},
		{
			`R-TPCALL: tpcall calls "SVC_WIDGET" at legacy line 7 — call not rendered`,
			`tp:SVC_WIDGET — widget_source.pc:7`,
		},
	}
	for _, pair := range distinct {
		if a, b := MessageShape(pair[0]), MessageShape(pair[1]); a == b {
			t.Errorf("distinct messages collapsed to %q:\n  %q\n  %q", a, pair[0], pair[1])
		}
	}
}

func TestTidyHasNoUnclassifiedForRepresentativeShapes(t *testing.T) {
	src := `package controller

func (c *ctl) GetA() {
	// tuxconv:TODO unresolved helper fn_widget_stub call omitted — LLM maps it to the package stub
	// tuxconv:TODO scalar getWidget unused in shaping — LLM maps its branch role
	// tuxconv:TODO scalar getWidget mapped to WidgetName by position — verify
	// tuxconv:TODO tp:SVC_WIDGET — widget_source.pc:10-12
	// tuxconv:TODO FnSaveWidget.c_widget_id: no helper-param provenance for "c_widget_id" (assignment at line 42 has no resolvable expression) — zero value passed; LLM maps it
	// tuxconv:TODO FnSaveWidget(c_widget_id): no request-field provenance — zero value passed; LLM maps it
	// tuxconv:TODO WidgetRecord.dWidgetField: no request-field provenance for "d_widget_field" — zero value passed; LLM maps it
	// tuxconv:TODO response fields without row source (zero values): WidgetId, WidgetName
	// tuxconv:TODO R-NO-STORE-CALLS: FnFindWidget — the helper body rendered empty; its statements are not represented in this method
	// tuxconv:TODO R-CONTROL-FLOW-NOT-RENDERED: FnSaveWidget — 3 of 5 branch/loop constructs in the legacy body are not rendered as Go control flow
	// tuxconv:TODO R-CALL-OUTSIDE-ITS-GUARD: FnSaveWidget at line 10 is emitted unconditionally, but the legacy source guards it with the branch at line 9 (widget_flag == 'A') — the call runs on paths where the C does not
	// tuxconv:TODO R-TPCALL: tpcall calls "SVC_WIDGET" at legacy line 7 — call not rendered
	// tuxconv:TODO R-RESPONSE-READ-KEPT: getWidget (WidgetRow) feeds no response field — the walk keeps it for its own sake; LLM need not map it
	// tuxconv:TODO R-CALL-NOT-RENDERED: store call c.store.GetWidget at line 42 — not rendered
	// tuxconv:TODO R-DET-GATE-FAILED: GetWidget — deterministic body failed its gates
	// tuxconv:TODO R-LLM-FAILED: GetWidget — the LLM seam failed validation for this unit
	// tuxconv:TODO FnInsertWidget(c_widget_id): no helper-param provenance — zero value passed; LLM maps it
}
`
	c := Census{}
	for _, g := range CensusFile("controller/ctl.go", []byte(src)) {
		c.Add(g)
	}
	report := &WalkReport{Target: "synthetic", Census: &c}
	if findings := report.Tidy(); len(findings) != 0 {
		t.Fatalf("representative shapes produced Tidy findings: %v\nby shape: %v", findings, c.ByShape)
	}
	if c.ByCode[ReasonUnclassified] != 0 {
		t.Fatalf("representative shapes still unclassified: %d", c.ByCode[ReasonUnclassified])
	}
}
