package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const walkreportSource = `void SVC_SIMPLE(TPSVCINFO *rqst) {
	char c_flag;
	FBFR32 *ptr_fml_Ibuffer;
	FBFR32 *ptr_fml_Obuffer;
	Fget32(ptr_fml_Ibuffer, FML_FLAG_FLG, 0, &c_flag, 0);
	if (c_flag == 'A') {
		Fadd32(ptr_fml_Obuffer, FML_X, 1, 0);
	}
	tpreturn(TPSUCCESS, 0L, ptr_fml_Obuffer, 0L, 0);
}
`

func writeTestFile(t *testing.T, dir, rel, content string) string {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestWalkreportStrictFailsMalformedTODOAndPassesComplete(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	src := writeTestFile(t, dir, "src.pc", walkreportSource)
	tree := filepath.Join(dir, "tree")
	// Malformed/unclassified TODO in a trailing comment -> strict failure.
	writeTestFile(t, tree, "controller/svc.go", `package controller

func (c *svcController) GetA() {
	x := 1 // tuxconv:TODO ??? malformed shape
	_ = x
}
`)
	err := runWalkreport(context.Background(), []string{src, "-controller", tree, "-strict"})
	if err == nil {
		t.Fatal("strict walkreport should fail on unclassified/malformed TODO")
	}
	if !strings.Contains(err.Error(), "matched no registered reason code") {
		t.Fatalf("unexpected strict error: %v", err)
	}
	// Complete fixture (no TODOs, no missing units) passes strict.
	writeTestFile(t, tree, "controller/svc.go", `package controller

func (c *svcController) GetA() error { return nil }
`)
	if err := runWalkreport(context.Background(), []string{src, "-controller", tree, "-strict"}); err != nil {
		t.Fatalf("strict walkreport should pass complete fixture: %v", err)
	}
}

func TestWalkreportStrictReconcilesMissingControllerAndWaiver(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	src := writeTestFile(t, dir, "src.pc", walkreportSource)
	tree := filepath.Join(dir, "tree")
	writeTestFile(t, tree, "controller/svc.go", `package controller

func (c *svcController) Other() error { return nil }
`)
	ledgerPath := writeTestFile(t, dir, "svc.ledger.json", `{
  "service": "svc",
  "units": {
    "u01": {"id": "u01", "kind": "controller_method", "name": "Missing", "status": "appended"}
  },
  "map": []
}`)
	err := runWalkreport(context.Background(), []string{src, "-controller", tree, "-ledger", ledgerPath, "-strict"})
	if err == nil {
		t.Fatal("strict walkreport should fail on missing planned controller")
	}
	if !strings.Contains(err.Error(), "missing-controller:Missing") && !strings.Contains(err.Error(), "Missing") {
		t.Fatalf("unexpected strict error: %v", err)
	}
	// Explicit waiver lets strict pass.
	if err := runWalkreport(context.Background(), []string{src, "-controller", tree, "-ledger", ledgerPath, "-strict", "-waive", "Missing"}); err != nil {
		t.Fatalf("waived strict walkreport should pass: %v", err)
	}
}

func TestWalkreportMappingLedgerReconcileCompleteTree(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	src := writeTestFile(t, dir, "src.pc", cliSummarySource)
	mappingPath := writeTestFile(t, dir, "mapping.yaml", `service: gets
module: app/gets
endpoints:
  - condition: 1
    name: GetA
    route: /gets/a
`)
	cfgPath := writeTestFile(t, dir, ".tuxconv.yaml", "paths:\n  staged: "+filepath.Join(dir, "stage")+"\n  ledger: "+filepath.Join(dir, "ledger")+"\nvalidate:\n  compile: auto\n")
	base := filepath.Join(dir, "out")
	if err := runConvert(context.Background(), []string{
		src, "-mapping", mappingPath, "-config", cfgPath, "-no-llm", "-base", base,
	}); err != nil {
		t.Fatalf("convert failed: %v", err)
	}
	ledgerPath := filepath.Join(dir, "ledger", "gets.ledger.json")
	if err := runWalkreport(context.Background(), []string{
		src, "-controller", base, "-mapping", mappingPath, "-ledger", ledgerPath, "-strict",
	}); err != nil {
		t.Fatalf("strict walkreport reconcile on complete tree should pass: %v", err)
	}
}

func TestWalkreportRejectsNonexistentControllerPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	src := writeTestFile(t, dir, "src.pc", walkreportSource)
	missing := filepath.Join(dir, "does-not-exist")
	err := runWalkreport(context.Background(), []string{src, "-controller", missing})
	if err == nil {
		t.Fatal("explicit nonexistent -controller path must error, not reconcile against cwd")
	}
	if !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestWalkreportStrictFailsFailedPlaceholderUnits(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	src := writeTestFile(t, dir, "src.pc", walkreportSource)
	tree := filepath.Join(dir, "tree")
	writeTestFile(t, tree, "controller/svc.go", `package controller

import (
	"context"
	"errors"
)

// tuxconv:TODO R-LLM-FAILED: GetA — failed validation
func (c *svcController) GetA(ctx context.Context) error { return errors.New("rejected") }

func (c *svcController) Other() {}
`)
	ledgerPath := writeTestFile(t, dir, "svc.ledger.json", `{
  "service": "svc",
  "units": {
    "u01": {"id": "u01", "kind": "controller_method", "name": "GetA", "status": "failed", "placeholder": true}
  },
  "map": []
}`)
	err := runWalkreport(context.Background(), []string{src, "-controller", tree, "-ledger", ledgerPath, "-strict"})
	if err == nil {
		t.Fatal("strict walkreport must fail on failed+placeholder unit/method")
	}
	if !strings.Contains(err.Error(), "failed-unit:GetA") &&
		!strings.Contains(err.Error(), "placeholder-unit:GetA") &&
		!strings.Contains(err.Error(), "placeholder-method:GetA") {
		t.Fatalf("unexpected strict error: %v", err)
	}
	if err := runWalkreport(context.Background(), []string{
		src, "-controller", tree, "-ledger", ledgerPath, "-strict",
		"-waive", "failed-unit,placeholder-unit,placeholder-method",
	}); err != nil {
		t.Fatalf("waivers should suppress failed/placeholder strict findings: %v", err)
	}
}
