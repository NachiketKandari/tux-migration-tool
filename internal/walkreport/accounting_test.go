package walkreport

import (
	"strings"
	"testing"

	"tux-migration-tool/internal/ledger"
	"tux-migration-tool/internal/plan"
)

func TestReconcileFindingsFailOnFailedAndPlaceholderOutcomes(t *testing.T) {
	root := t.TempDir()
	m := &plan.Mapping{Service: "svc", Module: "app/svc",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "GetA", Route: "/svc/a"}}}
	p := &plan.Plan{Service: "svc", Module: "app/svc", Mapping: m,
		Units: []plan.Unit{{ID: "u01", Kind: plan.KindControllerMethod, Name: "GetA", TargetPath: "app/svc/controller/svc.go"}}}
	led := &ledger.Ledger{Service: "svc", Units: map[string]*ledger.Entry{
		"u01": {ID: "u01", Kind: string(plan.KindControllerMethod), Name: "GetA", Status: ledger.StatusFailed, Placeholder: true},
	}}
	writeFile(t, root, "svc/controller/interface.go", `package controller
import "context"
type SvcController interface { GetA(ctx context.Context) error }
`)
	writeFile(t, root, "svc/controller/svc.go", `package controller
import (
	"context"
	"errors"
)
// tuxconv:TODO R-LLM-FAILED: GetA — failed validation
func (c *svcController) GetA(ctx context.Context) error { return errors.New("rejected") }
`)
	rec, err := Reconcile(ReconcileInput{Plan: p, Mapping: m, Ledger: led, Tree: root})
	if err != nil {
		t.Fatal(err)
	}
	if !contains(rec.FailedUnits, "GetA") || !contains(rec.PlaceholderUnits, "GetA") {
		t.Fatalf("failed+placeholder ledger entry must count in both: failed=%v placeholders=%v", rec.FailedUnits, rec.PlaceholderUnits)
	}
	if !contains(rec.PlaceholderMethods, "GetA") {
		t.Fatalf("placeholder method not detected: %v", rec.PlaceholderMethods)
	}
	findings := rec.Findings(nil)
	joined := strings.Join(findings, "\n")
	for _, want := range []string{"failed-unit:GetA", "placeholder-unit:GetA", "placeholder-method:GetA"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing strict finding %q in:\n%s", want, joined)
		}
	}
	if waived := rec.Findings([]string{"failed-unit", "placeholder-unit", "placeholder-method"}); len(waived) != 0 {
		t.Errorf("category waivers should suppress all findings, got %v", waived)
	}
}

func TestReconcileMocksDoNotMaskMissingInterfaceMethods(t *testing.T) {
	root := t.TempDir()
	m := &plan.Mapping{Service: "svc", Module: "app/svc",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "GetA", Route: "/svc/a"}}}
	p := &plan.Plan{Service: "svc", Module: "app/svc", Mapping: m,
		Units: []plan.Unit{
			{ID: "u01", Kind: plan.KindControllerMethod, Name: "GetA", TargetPath: "app/svc/controller/svc.go"},
			{ID: "u02", Kind: plan.KindDBMethod, Name: "GetOne", TargetPath: "app/svc/db/svc.go"},
		}}
	led := &ledger.Ledger{Service: "svc", Units: map[string]*ledger.Entry{
		"u01": {ID: "u01", Kind: string(plan.KindControllerMethod), Name: "GetA", Status: ledger.StatusAppended},
		"u02": {ID: "u02", Kind: string(plan.KindDBMethod), Name: "GetOne", Status: ledger.StatusAppended},
	}}
	writeFile(t, root, "svc/controller/interface.go", `package controller
import "context"
type SvcController interface {
	GetA(ctx context.Context) error
	Extra(ctx context.Context) error
}
`)
	// Only GetA exists on the real receiver. The mock implements both.
	writeFile(t, root, "svc/controller/svc.go", `package controller
func (c *svcController) Other() {}
`)
	writeFile(t, root, "svc/controller/mock_controller.go", `package controller
import "context"
func (m *MockSvcController) GetA(ctx context.Context) error { return nil }
func (m *MockSvcController) Extra(ctx context.Context) error { return nil }
`)
	writeFile(t, root, "svc/db/interface.go", `package db
type SvcStore interface { GetOne() error }
`)
	// Real store has no GetOne; mock_store.go defines it.
	writeFile(t, root, "svc/db/mock_store.go", `package db
func (m *MockSvcStore) GetOne() error { return nil }
`)
	rec, err := Reconcile(ReconcileInput{Plan: p, Mapping: m, Ledger: led, Tree: root})
	if err != nil {
		t.Fatal(err)
	}
	if !contains(rec.MissingControllers, "GetA") {
		t.Errorf("mock receiver masked missing controller method; missing=%v", rec.MissingControllers)
	}
	if !contains(rec.MissingDBMethods, "GetOne") {
		t.Errorf("mock receiver masked missing db method; missing=%v", rec.MissingDBMethods)
	}
	if !contains(rec.InterfaceMissing, "controller.Extra") || !contains(rec.InterfaceMissing, "controller.GetA") || !contains(rec.InterfaceMissing, "db.GetOne") {
		t.Errorf("mock file masked interface satisfaction; missing=%v", rec.InterfaceMissing)
	}
	if contains(rec.EmittedControllers, "Extra") {
		t.Errorf("mock-only method leaked into emitted controllers: %v", rec.EmittedControllers)
	}
}

func TestStubInventoryClassifiesSynthesizedTypedAndTPCallSeams(t *testing.T) {
	root := t.TempDir()
	m := &plan.Mapping{Service: "svc", Module: "app/svc"}
	p := &plan.Plan{Service: "svc", Module: "app/svc", Mapping: m,
		Stubs: []plan.Stub{
			{Fn: "fn_a", GoName: "fnA", Typed: true, Signature: "func fnA(x int) int"},
			{Fn: "fn_b", GoName: "fnB", Typed: true, Signature: "func fnB(x int) int"},
		}}
	writeFile(t, root, "svc/controller/fnstubs.go", `package controller

// fnA is a tuxconv-synthesized helper: fn_a is undefined in the source corpus.
func fnA(x int) int {
	return x + 1
}

// fnB is a tuxconv-generated typed seam: fn_b is undefined in the source
// corpus, so conversion emitted a typed explicit-failure seam.
// Signature: func fnB(x int) int
// TODO: implement fn_b before relying on callers; until then this seam fails explicitly.
func fnB(x int) int {
	return -1
}
`)
	writeFile(t, root, "svc/controller/tpcall_placeholders.go", `package controller

// tuxconv:TODO tp:SVC_X — sample.pc:1
func TPCallSvcX(send map[string]string) (recv map[string]string, err error) {
	return nil, nil
}
`)
	rec, err := Reconcile(ReconcileInput{Plan: p, Mapping: m, Tree: root})
	if err != nil {
		t.Fatal(err)
	}
	st := rec.Stubs
	if st == nil {
		t.Fatal("nil stub inventory")
	}
	if st.Planned != 2 || st.Synthesized != 1 || st.Typed != 1 || st.Declined != 1 || st.Panic != 0 {
		t.Fatalf("stub inventory wrong: %+v", st)
	}
	if len(st.TypedNames) != 1 || st.TypedNames[0] != "fnB" {
		t.Fatalf("typed seam names wrong: %v", st.TypedNames)
	}
	if st.TPCallTyped != 1 || len(st.TPCallNames) != 1 || st.TPCallNames[0] != "TPCallSvcX" {
		t.Fatalf("tpcall seam inventory wrong: %+v", st)
	}
	if f := rec.Findings(nil); len(f) != 0 {
		t.Fatalf("declared typed seams should not be strict failures, got %v", f)
	}
}

func TestReconcileWithoutTreeDoesNotInspectCwd(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	writeFile(t, dir, "controller/svc.go", `package controller
func (c *svcController) GetA() {}
`)
	m := &plan.Mapping{Service: "svc", Module: "app/svc",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "GetA", Route: "/svc/a"}}}
	p := &plan.Plan{Service: "svc", Module: "app/svc", Mapping: m,
		Units: []plan.Unit{{ID: "u01", Kind: plan.KindControllerMethod, Name: "GetA", TargetPath: "app/svc/controller/svc.go"}}}
	led := &ledger.Ledger{Service: "svc", Units: map[string]*ledger.Entry{
		"u01": {ID: "u01", Kind: string(plan.KindControllerMethod), Name: "GetA", Status: ledger.StatusAppended},
	}}
	rec, err := Reconcile(ReconcileInput{Plan: p, Mapping: m, Ledger: led, Tree: ""})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.EmittedControllers) != 0 {
		t.Fatalf("empty Tree reconciled against cwd: %v", rec.EmittedControllers)
	}
	if len(rec.MissingControllers) == 0 {
		t.Fatalf("missing controller should be reported when no tree exists")
	}
}
