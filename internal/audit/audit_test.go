package audit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestWriteExchangeExtendedFieldsAndConcurrency(t *testing.T) {
	rec, err := New(t.TempDir(), "run-1")
	if err != nil {
		t.Fatal(err)
	}
	const n = 12
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			e := Exchange{
				Kind: "controller", Name: "Synthetic", Attempt: i, Outcome: "ok",
				Prompt: "prompt", Response: "response",
				Provider: "prov-a", RequestedModel: "req-model", ServedModel: "served-model",
				RequestOptions: map[string]any{"temperature": 0.1, "max_tokens": 100},
				HTTPStatus:     200, ElapsedMS: 42,
				ReasoningTokens: 9, ReasoningChars: 15, Reasoning: "hidden reasoning",
				CostUSD: 0.125, RawResponse: `{"choices":[]}`, RawResponseTruncated: true,
				PromptSHA256: "abc", OptionsSHA256: "def", Continuation: i%2 == 0, Origin: "live",
			}
			if _, werr := rec.WriteExchange(e); werr != nil {
				errs <- werr
			}
		}()
	}
	wg.Wait()
	close(errs)
	for werr := range errs {
		t.Fatalf("WriteExchange: %v", werr)
	}
	entries, err := os.ReadDir(rec.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != n {
		t.Fatalf("artifacts = %d, want %d", len(entries), n)
	}
	data, err := os.ReadFile(filepath.Join(rec.Dir(), entries[0].Name()))
	if err != nil {
		t.Fatal(err)
	}
	var got Exchange
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Provider != "prov-a" || got.ServedModel != "served-model" || got.ReasoningTokens != 9 || got.CostUSD != 0.125 || got.HTTPStatus != 200 || got.RawResponseTruncated != true || got.PromptSHA256 != "abc" || got.OptionsSHA256 != "def" {
		t.Fatalf("roundtrip fields: %+v", got)
	}
	if string(data) == "" || !strings.Contains(string(data), `"request_options"`) {
		t.Fatalf("missing request_options JSON: %s", data)
	}
}

func TestRunStatsAccountsReasoningCostProviderAndReplay(t *testing.T) {
	rec, err := New(t.TempDir(), "run-stats")
	if err != nil {
		t.Fatal(err)
	}
	exchanges := []Exchange{
		{Kind: "controller", Name: "A", Attempt: 0, Outcome: "failed", Origin: "live", Provider: "prov-1",
			PromptTokens: 4, CompletionTokens: 6, TotalTokens: 10, ReasoningTokens: 5, CostUSD: 0.10, Errors: []string{"bad"}},
		// The accepted exchange carries base+continuation usage aggregated
		// (9/15/24, reasoning 10, cost .23); the continuation artifact below
		// repeats the per-call numbers and must NOT be summed again.
		{Kind: "controller", Name: "A", Attempt: 1, Outcome: "ok", Origin: "live", Provider: "prov-1",
			PromptTokens: 9, CompletionTokens: 15, TotalTokens: 24, ReasoningTokens: 10, CostUSD: 0.23},
		{Kind: "controller", Name: "B", Attempt: 0, Outcome: "ok", Origin: "replay", Provider: "prov-2",
			PromptTokens: 2, CompletionTokens: 3, TotalTokens: 5, ReasoningTokens: 2, CostUSD: 0.05},
		{Kind: "controller", Name: "A", Attempt: 1, Outcome: "ok", Origin: "live", Provider: "prov-1",
			Continuation: true, PromptTokens: 1, CompletionTokens: 3, TotalTokens: 4, ReasoningTokens: 3, CostUSD: 0.03,
			File: "controller-A-attempt1-cont1.json"},
	}
	for _, e := range exchanges {
		if _, err := rec.WriteExchange(e); err != nil {
			t.Fatal(err)
		}
	}
	// Non-Exchange JSON artifact should be ignored by CollectRun.
	if err := os.WriteFile(filepath.Join(rec.Dir(), "report-attempt0.json"), []byte(`{"foo":"bar"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	stats, err := CollectRun(rec.Dir())
	if err != nil {
		t.Fatalf("CollectRun: %v", err)
	}
	sum := stats.Summary()
	if sum.Units != 2 || sum.Accepted != 2 || sum.Failed != 0 || sum.FirstTry != 1 || sum.Attempts != 3 {
		t.Fatalf("summary units/attempts: %+v", sum)
	}
	if sum.PromptTokens != 15 || sum.CompletionTokens != 24 || sum.TotalTokens != 39 {
		t.Fatalf("summary tokens: %+v", sum)
	}
	if sum.ReasoningTokens != 17 {
		t.Fatalf("reasoning tokens = %d, want 17", sum.ReasoningTokens)
	}
	if sum.CostUSD < 0.379 || sum.CostUSD > 0.381 {
		t.Fatalf("cost = %v, want .38", sum.CostUSD)
	}
	if sum.Replay != 1 || sum.Live != 3 || stats.Replay != 1 || stats.Live != 3 {
		t.Fatalf("replay/live: summary=%+v stats=%+v", sum, stats)
	}
	if sum.Providers["prov-1"] != 3 || sum.Providers["prov-2"] != 1 {
		t.Fatalf("providers: %+v", sum.Providers)
	}
	ua := stats.Units["controller/A"]
	if ua == nil {
		t.Fatalf("missing unit A: %+v", stats.Units)
	}
	if ua.Attempts != 2 || ua.ReasoningTokens != 15 || ua.TotalTokens != 34 {
		t.Fatalf("unit A: %+v", ua)
	}
	if ua.CostUSD < 0.329 || ua.CostUSD > 0.331 {
		t.Fatalf("unit A cost: %v", ua.CostUSD)
	}
	if len(stats.UnitKeys()) != 2 || stats.UnitKeys()[0] != "controller/A" {
		t.Fatalf("unit keys: %v", stats.UnitKeys())
	}
}
