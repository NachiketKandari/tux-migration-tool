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
	"tux-migration-tool/internal/validate"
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
		"2 stubbed fns (1 synthesized, 1 declined)",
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
	if goFiles != len(seen) {
		t.Fatalf("summary go file count %d != staged go files %d (%v)", goFiles, len(seen), seen)
	}
}
