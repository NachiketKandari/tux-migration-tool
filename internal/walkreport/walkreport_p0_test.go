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
