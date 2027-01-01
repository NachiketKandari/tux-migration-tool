package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"tux-migration-tool/internal/audit"
	"tux-migration-tool/internal/convert"
	"tux-migration-tool/internal/ledger"
	"tux-migration-tool/internal/validate"
	"tux-migration-tool/internal/walkreport"
)

// ServiceSummary is the structured per-service convert summary: the same
// numbers printServiceSummary renders, plus the machine fields (counters,
// statuses, placeholders, stubs, compile gate, orphan queries) so the JSON
// summary, ledger and walkreport reconciliation can be compared directly.
type ServiceSummary struct {
	Service                string                      `json:"service"`
	Base                   string                      `json:"base"`
	Degrade                string                      `json:"degrade,omitempty"`
	Files                  int                         `json:"files"`
	GoFiles                int                         `json:"go_files"`
	FilePaths              []string                    `json:"file_paths,omitempty"`
	LLMCalls               int                         `json:"llm_calls"`
	Units                  UnitCounts                  `json:"units"`
	Failed                 []string                    `json:"failed,omitempty"`
	Skipped                []string                    `json:"skipped,omitempty"`
	Placeholders           []string                    `json:"placeholders,omitempty"`
	Warnings               []string                    `json:"warnings,omitempty"`
	SQLDeviations          []string                    `json:"sql_deviations,omitempty"`
	ConditionGaps          []string                    `json:"condition_gaps,omitempty"`
	Stubs                  []string                    `json:"stubs,omitempty"`
	StubCount              int                         `json:"stub_count"`
	SynthesizedStubs       int                         `json:"synthesized_stubs"`
	DeclinedStubs          int                         `json:"declined_stubs"`
	TypedStubs             int                         `json:"typed_stubs"`
	PanicStubs             int                         `json:"panic_stubs"`
	PlaceholderControllers int                         `json:"placeholder_controllers"`
	PlaceholderHelpers     int                         `json:"placeholder_helpers"`
	PreLLMFailures         int                         `json:"pre_llm_failures"`
	GateFailures           int                         `json:"gate_failures"`
	CompileOK              bool                        `json:"compile_ok"`
	CompileRan             bool                        `json:"compile_ran"`
	CompileTier            string                      `json:"compile_tier,omitempty"`
	CompileSummary         string                      `json:"compile_summary,omitempty"`
	CompileDegrade         string                      `json:"compile_degrade,omitempty"`
	CompileErrors          []string                    `json:"compile_errors,omitempty"`
	TierB                  *validate.Result            `json:"tier_b,omitempty"`
	MissingUnits           []string                    `json:"missing_units,omitempty"`
	OrphanQueries          []string                    `json:"orphan_queries,omitempty"`
	Reconcile              *walkreport.ReconcileReport `json:"reconcile,omitempty"`
	AliasedColumns         int                         `json:"aliased_columns"`
}

// UnitCounts mirrors ledger.Counts plus the total planned unit count.
type UnitCounts struct {
	Total        int `json:"total"`
	Appended     int `json:"appended"`
	Failed       int `json:"failed"`
	Blocked      int `json:"blocked"`
	Skipped      int `json:"skipped"`
	Placeholders int `json:"placeholders"`
	Deviated     int `json:"deviated"`
}

// buildServiceSummary assembles one service's summary from Result + ledger.
func buildServiceSummary(service, base, degrade string, res *convert.Result, led *ledger.Ledger) ServiceSummary {
	s := ServiceSummary{Service: service, Base: base, Degrade: degrade}
	if res != nil {
		s.Files = len(res.Files)
		s.FilePaths = append([]string(nil), res.Files...)
		for _, f := range res.Files {
			if strings.HasSuffix(f, ".go") {
				s.GoFiles++
			}
		}
		s.LLMCalls = res.LLMCalls
		s.Failed = append([]string(nil), res.Failed...)
		s.Skipped = append([]string(nil), res.Skipped...)
		s.Placeholders = append([]string(nil), res.Placeholders...)
		s.Warnings = append([]string(nil), res.Warnings...)
		s.SQLDeviations = append([]string(nil), res.SQLDeviations...)
		s.ConditionGaps = append([]string(nil), res.ConditionGaps...)
		s.Stubs = append([]string(nil), res.Stubs...)
		s.StubCount = len(res.Stubs)
		s.SynthesizedStubs = res.SynthesizedStubs
		s.DeclinedStubs = res.DeclinedStubs
		s.TypedStubs = res.TypedStubs
		s.PanicStubs = res.PanicStubs
		s.PlaceholderControllers = res.PlaceholderControllers
		s.PlaceholderHelpers = res.PlaceholderHelpers
		s.PreLLMFailures = res.PreLLMFailures
		s.GateFailures = res.GateFailures
		s.CompileOK = res.CompileOK
		s.MissingUnits = append([]string(nil), res.MissingUnits...)
		s.OrphanQueries = append([]string(nil), res.OrphanQueries...)
		s.Reconcile = res.Reconcile
		if res.Reconcile != nil {
			// Keep the top-level arrays consistent with the embedded
			// reconcile view when both are present.
			s.Failed = append([]string(nil), res.Reconcile.FailedUnits...)
			s.Placeholders = append([]string(nil), res.Reconcile.PlaceholderUnits...)
		}
		if res.Reconcile != nil && res.Reconcile.Stubs != nil {
			st := res.Reconcile.Stubs
			s.StubCount = st.Planned
			s.SynthesizedStubs = st.Synthesized
			s.DeclinedStubs = st.Declined
			s.TypedStubs = st.Typed
			s.PanicStubs = st.Panic
		}
		s.AliasedColumns = res.AliasedColumns
		if res.TierB != nil {
			tb := *res.TierB
			s.TierB = &tb
			s.CompileRan = tb.Tier == "compile" && tb.DegradeReason == ""
			s.CompileTier = tb.Tier
			s.CompileSummary = tb.Summary
			s.CompileDegrade = tb.DegradeReason
			s.CompileErrors = append([]string(nil), tb.Errors...)
		}
	}
	if led != nil {
		appended, failed, blocked, skipped, placeholders, deviated := led.Counts()
		s.Units = UnitCounts{
			Total:        len(led.Units),
			Appended:     appended,
			Failed:       failed,
			Blocked:      blocked,
			Skipped:      skipped,
			Placeholders: placeholders,
			Deviated:     deviated,
		}
	}
	return s
}

// marshalSummary renders one summary as indented JSON.
func marshalSummary(s any) ([]byte, error) {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("convert summary: marshal: %w", err)
	}
	return append(data, '\n'), nil
}

// writeConvertSummary archives the per-service summary in the run audit
// folder (when an audit recorder exists) and writes -summary-json when set.
func writeConvertSummary(rec *audit.Recorder, summary ServiceSummary, path string) error {
	if rec != nil {
		if _, err := rec.WriteJSON(summary.Service+"_convert_summary.json", summary); err != nil {
			return fmt.Errorf("convert summary: audit write: %w", err)
		}
	}
	if path == "" {
		return nil
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("convert summary: create %s: %w", dir, err)
		}
	}
	data, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return fmt.Errorf("convert summary: marshal: %w", err)
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("convert summary: write %s: %w", path, err)
	}
	return nil
}

// writeSummaryToWriter prints the machine summary to w (used by tests).
func writeSummaryToWriter(w io.Writer, s ServiceSummary) error {
	data, err := marshalSummary(s)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

// writeFanoutSummaries writes per-service summary JSON for dir fan-out. A
// directory path (existing dir or trailing separator) gets one
// <service>.convert_summary.json per service; a file path gets the services
// array.
func writeFanoutSummaries(path string, summaries []ServiceSummary) error {
	if fi, err := os.Stat(path); err == nil && fi.IsDir() {
		for _, s := range summaries {
			sub := filepath.Join(path, s.Service+".convert_summary.json")
			if err := writeConvertSummary(nil, s, sub); err != nil {
				return err
			}
		}
		return nil
	}
	if hasTrailingSeparator(path) {
		if err := os.MkdirAll(path, 0o755); err != nil {
			return err
		}
		for _, s := range summaries {
			sub := filepath.Join(path, s.Service+".convert_summary.json")
			if err := writeConvertSummary(nil, s, sub); err != nil {
				return err
			}
		}
		return nil
	}
	payload := struct {
		Services []ServiceSummary `json:"services"`
	}{Services: summaries}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(path, data, 0o644)
}

func hasTrailingSeparator(p string) bool {
	if p == "" {
		return false
	}
	last := p[len(p)-1]
	return last == '/' || last == filepath.Separator
}
