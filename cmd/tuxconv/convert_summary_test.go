package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tux-migration-tool/internal/convert"
	"tux-migration-tool/internal/ledger"
	"tux-migration-tool/internal/plan"
	"tux-migration-tool/internal/validate"
	"tux-migration-tool/internal/walkreport"
)

func TestServiceSummaryMatchesLedgerAndStagedTree(t *testing.T) {
	base := t.TempDir()
	stagedFiles := []string{
		filepath.Join(base, "controller", "svc.go"),
		filepath.Join(base, "handler", "svc.go"),
	}
	for _, f := range stagedFiles {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("package x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	res := &convert.Result{
		Files:                  stagedFiles,
		LLMCalls:               4,
		Failed:                 []string{"FailA"},
		Skipped:                []string{"SkipA"},
		Placeholders:           []string{"PlaceA"},
		Stubs:                  []string{"fn_a → A (synthesized)", "fn_b → B (stubbed: LLM declined)"},
		SynthesizedStubs:       1,
		DeclinedStubs:          1,
		PlaceholderControllers: 1,
		PlaceholderHelpers:     0,
		GateFailures:           1,
		CompileOK:              true,
		MissingUnits:           []string{"controller:Missing"},
		OrphanQueries:          []string{"q9"},
		TierB:                  &validate.Result{Tier: "compile", OK: true, CompileOK: true, Summary: "generated build/vet ok"},
	}
	led := &ledger.Ledger{Service: "svc", Units: map[string]*ledger.Entry{
		"u01": {ID: "u01", Kind: "controller_method", Name: "FailA", Status: ledger.StatusFailed},
		"u02": {ID: "u02", Kind: "controller_method", Name: "PlaceA", Status: ledger.StatusPlaceholder},
		"u03": {ID: "u03", Kind: "controller_method", Name: "SkipA", Status: ledger.StatusSkipped},
		"u04": {ID: "u04", Kind: "db_method", Name: "GetOne", Status: ledger.StatusAppended},
	}}
	summary := buildServiceSummary("svc", base, "", res, led)
	if summary.Files != len(stagedFiles) || summary.Files != 2 {
		t.Fatalf("summary files=%d want 2", summary.Files)
	}
	if summary.Units.Total != 4 || summary.Units.Failed != 1 || summary.Units.Placeholders != 1 || summary.Units.Skipped != 1 || summary.Units.Appended != 1 {
		t.Fatalf("summary unit counts mismatch ledger: %+v", summary.Units)
	}
	if summary.SynthesizedStubs != 1 || summary.DeclinedStubs != 1 || summary.StubCount != 2 {
		t.Fatalf("stub counts wrong: %+v", summary)
	}
	if !summary.CompileOK || !summary.CompileRan || summary.CompileTier != "compile" {
		t.Fatalf("compile fields wrong: %+v", summary)
	}
	if len(summary.MissingUnits) != 1 || summary.MissingUnits[0] != "controller:Missing" || len(summary.OrphanQueries) != 1 {
		t.Fatalf("missing/orphan fields wrong: %+v", summary)
	}

	path := filepath.Join(t.TempDir(), "summary.json")
	if err := writeConvertSummary(nil, summary, path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["service"] != "svc" || m["files"].(float64) != 2 || m["compile_ok"] != true {
		t.Fatalf("summary JSON fields wrong: %s", raw)
	}
	units := m["units"].(map[string]any)
	if units["failed"].(float64) != 1 || units["placeholders"].(float64) != 1 || units["total"].(float64) != 4 {
		t.Fatalf("summary JSON units wrong: %s", raw)
	}
	if float64(len(m["failed"].([]any))) != 1 || float64(len(m["orphan_queries"].([]any))) != 1 {
		t.Fatalf("summary JSON failed/orphan wrong: %s", raw)
	}

	var buf bytes.Buffer
	printServiceSummary(&buf, "svc", res, led, base, "degrade-note")
	out := buf.String()
	for _, want := range []string{
		"svc: 2 files written",
		"1 failed",
		"1 skipped",
		"1 placeholders",
		"2 stubbed fns (1 synthesized, 1 declined, 0 typed seams)",
		"1 controller(s), 0 helper(s)",
		"missing units:",
		"controller:Missing",
		"orphan queries: q9",
		"tier B: generated build/vet ok",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("summary output missing %q:\n%s", want, out)
		}
	}
}

const cliSummarySource = `void SVC_GET(TPSVCINFO *rqst) {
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

func TestConvertCLINoLLMSummaryJSON(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile(filepath.Join(dir, "src.pc"), []byte(cliSummarySource), 0o644); err != nil {
		t.Fatal(err)
	}
	mapping := `service: gets
module: app/gets
endpoints:
  - condition: 1
    name: GetA
    route: /gets/a
`
	if err := os.WriteFile(filepath.Join(dir, "mapping.yaml"), []byte(mapping), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, ".tuxconv.yaml")
	cfg := "paths:\n  staged: " + filepath.Join(dir, "stage") + "\n  ledger: " + filepath.Join(dir, "ledger") + "\nvalidate:\n  compile: auto\n"
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(dir, "out")
	summaryPath := filepath.Join(dir, "summary.json")
	err := runConvert(context.Background(), []string{
		filepath.Join(dir, "src.pc"), "-mapping", filepath.Join(dir, "mapping.yaml"),
		"-config", cfgPath, "-no-llm", "-base", base, "-summary-json", summaryPath,
	})
	if err != nil {
		t.Fatalf("convertgo -no-llm failed: %v", err)
	}
	raw, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatal(err)
	}
	var s ServiceSummary
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if s.Service != "gets" || s.Files == 0 {
		t.Fatalf("summary json wrong: %s", raw)
	}
	if s.Units.Total == 0 || s.Units.Skipped == 0 {
		t.Fatalf("expected deterministic skipped unit in summary: %s", raw)
	}
	if !s.CompileRan || !s.CompileOK {
		t.Fatalf("expected generated compile gate green: %s", raw)
	}
	if len(s.MissingUnits) != 0 || len(s.Failed) != 0 {
		t.Fatalf("unexpected missing/failed: %s", raw)
	}
	// The staged tree contains exactly the unique files the summary counts.
	seen := map[string]bool{}
	_ = filepath.WalkDir(base, func(p string, d os.DirEntry, werr error) error {
		if werr == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".go") {
			seen[p] = true
		}
		return nil
	})
	goFiles := 0
	for _, f := range s.FilePaths {
		if strings.HasSuffix(f, ".go") {
			goFiles++
		}
	}
	// Mock generation is best-effort and depends on whether mockgen is
	// available; whatever actually landed in the staged tree must match the
	// summary's file lists/counters (mocks are generated before the summary
	// and recorded when they exist).
	if goFiles != len(seen) || s.GoFiles != len(seen) || s.Files != len(s.FilePaths) {
		t.Fatalf("summary go file count %d/%d != staged go files %d (%v)", goFiles, s.GoFiles, len(seen), seen)
	}
}

func TestSummaryFailedWithPlaceholderAgreesAcrossLedgerReconcileAndJSON(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "controller"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "controller", "svc.go"), []byte(`package controller
import (
	"context"
	"errors"
)
// tuxconv:TODO R-LLM-FAILED: FailA — failed validation
func (c *svcController) FailA(ctx context.Context) error { return errors.New("rejected") }
`), 0o644); err != nil {
		t.Fatal(err)
	}
	m := &plan.Mapping{Service: "svc", Module: "app/svc",
		Endpoints: []plan.Endpoint{{Condition: 1, Name: "FailA", Route: "/svc/a"}}}
	p := &plan.Plan{Service: "svc", Module: "app/svc", Mapping: m,
		Units: []plan.Unit{{ID: "u01", Kind: plan.KindControllerMethod, Name: "FailA", TargetPath: "app/svc/controller/svc.go"}}}
	led := &ledger.Ledger{Service: "svc", Units: map[string]*ledger.Entry{
		"u01": {ID: "u01", Kind: string(plan.KindControllerMethod), Name: "FailA", Status: ledger.StatusFailed, Placeholder: true},
	}}
	res := &convert.Result{
		Failed:                 []string{"FailA"},
		Placeholders:           []string{"FailA"},
		PlaceholderControllers: 1,
		GateFailures:           1,
	}
	rec, err := walkreport.Reconcile(walkreport.ReconcileInput{Plan: p, Mapping: m, Ledger: led, Tree: base})
	if err != nil {
		t.Fatal(err)
	}
	res.Reconcile = rec
	summary := buildServiceSummary("svc", base, "", res, led)
	if summary.Units.Failed != 1 || summary.Units.Placeholders != 1 {
		t.Fatalf("failed+placeholder unit counts wrong: %+v", summary.Units)
	}
	if len(summary.Failed) != 1 || len(summary.Placeholders) != 1 {
		t.Fatalf("failed/placeholder arrays wrong: %+v", summary)
	}
	if rec.Stubs == nil || summary.StubCount != 0 {
		t.Fatalf("unexpected stubs in fixture: %+v", summary)
	}
	if len(rec.FailedUnits) != 1 || len(rec.PlaceholderUnits) != 1 || len(rec.PlaceholderMethods) != 1 {
		t.Fatalf("reconcile failed/placeholder lists wrong: %+v", rec)
	}
	raw, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	var back ServiceSummary
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Units.Failed != 1 || back.Units.Placeholders != 1 ||
		back.Reconcile == nil || len(back.Reconcile.PlaceholderUnits) != 1 || back.Reconcile.Stubs == nil {
		t.Fatalf("summary JSON round-trip lost accounting: %s", raw)
	}
	var buf bytes.Buffer
	printServiceSummary(&buf, "svc", res, led, base, "")
	out := buf.String()
	for _, want := range []string{"1 failed", "1 placeholders", "placeholder: FailA"} {
		if !strings.Contains(out, want) {
			t.Errorf("console summary missing %q:\n%s", want, out)
		}
	}
}

func TestSummaryTypedSeamsAgreeAcrossReconcileAndConsole(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "controller"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "controller", "fnstubs.go"), []byte(`package controller

// fnA is a tuxconv-synthesized helper: fn_a is undefined in the source corpus.
func fnA(x int) int {
	return x + 1
}

// fnB is a tuxconv-generated typed seam: fn_b is undefined in the source corpus.
// TODO: implement fn_b before relying on callers; until then this seam fails explicitly.
func fnB(x int) int {
	return -1
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	m := &plan.Mapping{Service: "svc", Module: "app/svc"}
	p := &plan.Plan{Service: "svc", Module: "app/svc", Mapping: m,
		Stubs: []plan.Stub{
			{Fn: "fn_a", GoName: "fnA", Typed: true, Signature: "func fnA(x int) int"},
			{Fn: "fn_b", GoName: "fnB", Typed: true, Signature: "func fnB(x int) int"},
		}}
	led := &ledger.Ledger{Service: "svc", Units: map[string]*ledger.Entry{}}
	res := &convert.Result{
		Stubs:            []string{"fn_a → A (synthesized)", "fn_b → B (stubbed: LLM declined)"},
		Reconcile:        nil,
		TypedStubs:       0,
		SynthesizedStubs: 1,
		DeclinedStubs:    1,
	}
	rec, err := walkreport.Reconcile(walkreport.ReconcileInput{Plan: p, Mapping: m, Ledger: led, Tree: base})
	if err != nil {
		t.Fatal(err)
	}
	res.Reconcile = rec
	summary := buildServiceSummary("svc", base, "", res, led)
	if summary.StubCount != 2 || summary.SynthesizedStubs != 1 || summary.DeclinedStubs != 1 || summary.TypedStubs != 1 {
		t.Fatalf("summary stub counters wrong: %+v (rec=%+v)", summary, rec.Stubs)
	}
	if summary.Reconcile.Stubs.Synthesized != summary.SynthesizedStubs ||
		summary.Reconcile.Stubs.Declined != summary.DeclinedStubs ||
		summary.Reconcile.Stubs.Typed != summary.TypedStubs {
		t.Fatalf("summary top-level and embedded reconcile disagree: summary=%+v rec=%+v", summary, summary.Reconcile.Stubs)
	}
	var buf bytes.Buffer
	printServiceSummary(&buf, "svc", res, led, base, "")
	out := buf.String()
	if !strings.Contains(out, "2 stubbed fns (1 synthesized, 1 declined, 1 typed seams)") {
		t.Errorf("console stub counters wrong:\n%s", out)
	}
	if strings.Contains(out, "panics until implemented") {
		t.Errorf("console still labels typed seams as panics:\n%s", out)
	}
	if !strings.Contains(out, "typed explicit-failure seam until implemented") {
		t.Errorf("console lacks typed-seam wording:\n%s", out)
	}
}

func TestWriteServiceImplSummaryPropagatesWriteError(t *testing.T) {
	dir := t.TempDir()
	w := &convertWiring{summaryPath: dir} // a directory path cannot be written as a file
	if err := writeServiceImplSummary(w, ServiceSummary{Service: "svc"}); err == nil {
		t.Fatal("summary write failure must propagate")
	}
}

func TestConvertMissingLLMKeyFailsClosedAndNoLLMStillWorks(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("VLLM_API_KEY", "")
	if err := os.WriteFile(filepath.Join(dir, "src.pc"), []byte(cliSummarySource), 0o644); err != nil {
		t.Fatal(err)
	}
	mapping := `service: gets
module: app/gets
endpoints:
  - condition: 1
    name: GetA
    route: /gets/a
`
	if err := os.WriteFile(filepath.Join(dir, "mapping.yaml"), []byte(mapping), 0o644); err != nil {
		t.Fatal(err)
	}
	baseCfg := "paths:\n  staged: " + filepath.Join(dir, "stage") + "\n  ledger: " + filepath.Join(dir, "ledger") + "\nvalidate:\n  compile: auto\n"
	cfgPath := filepath.Join(dir, ".tuxconv.yaml")
	if err := os.WriteFile(cfgPath, []byte(baseCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	// run.llm defaults true: missing key must fail closed, not silently
	// convert deterministic skipped units with exit 0.
	err := runConvert(context.Background(), []string{
		filepath.Join(dir, "src.pc"), "-mapping", filepath.Join(dir, "mapping.yaml"),
		"-config", cfgPath, "-base", filepath.Join(dir, "out1"),
	})
	if err == nil {
		t.Fatal("missing LLM key with run.llm true must fail closed")
	}
	if !strings.Contains(err.Error(), "llm client unavailable") && !strings.Contains(err.Error(), "llm") {
		t.Fatalf("unexpected error: %v", err)
	}
	// Intentional run.llm: false preserves deterministic behavior.
	if err := os.WriteFile(cfgPath, []byte(baseCfg+"run:\n  llm: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runConvert(context.Background(), []string{
		filepath.Join(dir, "src.pc"), "-mapping", filepath.Join(dir, "mapping.yaml"),
		"-config", cfgPath, "-base", filepath.Join(dir, "out2"),
	}); err != nil {
		t.Fatalf("explicit run.llm false should run deterministic: %v", err)
	}
}

func TestConvertSummaryIncludesGeneratedMocksWhenMockgenAvailable(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile(filepath.Join(dir, "src.pc"), []byte(cliSummarySource), 0o644); err != nil {
		t.Fatal(err)
	}
	mapping := `service: gets
module: app/gets
endpoints:
  - condition: 1
    name: GetA
    route: /gets/a
`
	if err := os.WriteFile(filepath.Join(dir, "mapping.yaml"), []byte(mapping), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, ".tuxconv.yaml")
	cfg := "paths:\n  staged: " + filepath.Join(dir, "stage") + "\n  ledger: " + filepath.Join(dir, "ledger") + "\nvalidate:\n  compile: auto\n"
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	// Simulate an available mockgen binary that emits a valid mock file at
	// -destination, so the test does not depend on the host toolchain or
	// network for mockgen@v0.6.0.
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ndest=\"\"\nwhile [ $# -gt 0 ]; do\n  if [ \"$1\" = \"-destination\" ]; then dest=\"$2\"; shift 2; continue; fi\n  shift\ndone\nprintf 'package mocks\\n' > \"$dest\"\n"
	if err := os.WriteFile(filepath.Join(bin, "mockgen"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	base := filepath.Join(dir, "out")
	summaryPath := filepath.Join(dir, "summary.json")
	if err := runConvert(context.Background(), []string{
		filepath.Join(dir, "src.pc"), "-mapping", filepath.Join(dir, "mapping.yaml"),
		"-config", cfgPath, "-no-llm", "-base", base, "-summary-json", summaryPath,
	}); err != nil {
		t.Fatalf("convert failed: %v", err)
	}
	raw, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatal(err)
	}
	var s ServiceSummary
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	foundMock := false
	for _, p := range s.FilePaths {
		if strings.HasSuffix(p, "mock_store.go") || strings.HasSuffix(p, "mock_controller.go") {
			foundMock = true
		}
	}
	if !foundMock {
		t.Fatalf("summary file paths must include generated mocks: %s", raw)
	}
	seen := 0
	_ = filepath.WalkDir(base, func(p string, d os.DirEntry, werr error) error {
		if werr == nil && !d.IsDir() && strings.HasSuffix(d.Name(), ".go") {
			seen++
		}
		return nil
	})
	if s.GoFiles != seen || s.Files != len(s.FilePaths) {
		t.Fatalf("summary file count wrong: go_files=%d seen=%d files=%d paths=%d", s.GoFiles, seen, s.Files, len(s.FilePaths))
	}
}
