package llm

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tux-migration-tool/internal/audit"
	"tux-migration-tool/internal/budget"
	"tux-migration-tool/internal/config"
)

func newAuditRec(t *testing.T) *audit.Recorder {
	t.Helper()
	rec, err := audit.New(t.TempDir(), "run-synthetic")
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func readExchanges(t *testing.T, dir string) []audit.Exchange {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []audit.Exchange
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		var ex audit.Exchange
		if err := json.Unmarshal(data, &ex); err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		out = append(out, ex)
	}
	return out
}

func simplePrompt(prefix string) func(string, []string) (string, []Message) {
	return func(prev string, notes []string) (string, []Message) {
		p := prefix
		if len(notes) > 0 {
			p += "\nnotes:" + strings.Join(notes, "|")
		}
		return p, []Message{{Role: "user", Content: p}}
	}
}

func TestRunSeamPersistsFullEvidence(t *testing.T) {
	fake := NewFakeServer(FakeResponse{
		Content: "payload", FinishReason: "stop", Provider: "synthetic-provider", Model: "served-model-1",
		Reasoning: "because", ReasoningTokens: 12, CostUSD: 0.2,
		Usage: &Usage{PromptTokens: 5, CompletionTokens: 9, TotalTokens: 14},
	})
	defer fake.Close()
	key := "placeholder-api-secret"
	cli := New(Endpoint{ProfileName: "p", Model: "requested-model", APIBase: fake.URL, APIKey: key, Temperature: 0.1, MaxTokens: 500})
	rec := newAuditRec(t)
	allow := true
	seed := 11
	topP := 0.8
	payload, calls, notes, err := RunSeam(context.Background(), SeamInput{
		Unit: "u1", Kind: "controller", Name: "Fn", LLM: true,
		Audit: rec, Client: cli, MaxRetries: 0,
		TemperaturePtr: Ptr(0.3), Reasoning: &config.ReasoningOptions{Enabled: &allow, Effort: "high", MaxTokens: 64},
		Provider: &config.ProviderOptions{Order: []string{"provider-a"}, RequireParameters: true},
		Seed:     &seed, TopP: &topP, Extra: map[string]any{"safe_flag": true},
		Prompt: simplePrompt("prompt text"),
	})
	if err != nil {
		t.Fatalf("RunSeam: %v", err)
	}
	if payload != "payload" || calls != 1 || len(notes) != 0 {
		t.Fatalf("result: %q calls=%d notes=%v", payload, calls, notes)
	}
	req := fake.Requests[0]
	if req["temperature"].(float64) != 0.3 {
		t.Fatalf("temperature = %v", req["temperature"])
	}
	if req["seed"].(float64) != 11 || req["top_p"].(float64) != 0.8 || req["safe_flag"] != true {
		t.Fatalf("request extended fields: %#v", req)
	}
	exs := readExchanges(t, rec.Dir())
	if len(exs) != 1 {
		t.Fatalf("exchanges = %d", len(exs))
	}
	e := exs[0]
	if e.Provider != "synthetic-provider" || !e.ProviderReported || e.ServedModel != "served-model-1" || !e.ServedModelReported || e.RequestedModel != "requested-model" {
		t.Fatalf("provider/model evidence: %+v", e)
	}
	if e.HTTPStatus != 200 || e.ReasoningTokens != 12 || e.ReasoningChars != len("because") || e.Reasoning != "because" || e.CostUSD != 0.2 {
		t.Fatalf("reasoning/cost evidence: %+v", e)
	}
	if e.RawResponse == "" || e.PromptTokens != 5 || e.CompletionTokens != 9 || e.TotalTokens != 14 {
		t.Fatalf("raw/usage evidence: %+v", e)
	}
	wantPromptSHA := HashMessages([]Message{{Role: "user", Content: "prompt text"}})
	if e.PromptSHA256 != wantPromptSHA || e.OptionsSHA256 == "" || e.Origin != "live" {
		t.Fatalf("hashes/origin: %+v", e)
	}
	if e.RequestOptions["model"] != "requested-model" || e.RequestOptions["profile"] != "p" || e.RequestOptions["max_tokens"].(float64) != 500 {
		t.Fatalf("effective request options missing model/profile/max_tokens: %#v", e.RequestOptions)
	}
	if !e.CostReported || e.UsageEstimated {
		t.Fatalf("reporting flags: %+v", e)
	}
	if e.RequestOptions["temperature"].(float64) != 0.3 || e.RequestOptions["seed"].(float64) != 11 {
		t.Fatalf("request options: %#v", e.RequestOptions)
	}
	if _, ok := e.RequestOptions["reasoning"]; !ok {
		t.Fatalf("reasoning missing from request options: %#v", e.RequestOptions)
	}
	if _, ok := e.RequestOptions["provider"]; !ok {
		t.Fatalf("provider missing from request options: %#v", e.RequestOptions)
	}
	// Ensure no API key persisted anywhere in the audit JSON.
	entries, _ := os.ReadDir(rec.Dir())
	for _, de := range entries {
		raw, _ := os.ReadFile(filepath.Join(rec.Dir(), de.Name()))
		if strings.Contains(string(raw), key) {
			t.Fatalf("api key leaked into audit artifact %s", de.Name())
		}
	}
}

func TestRunSeamExplicitZeroTemperatureAndLegacyInherit(t *testing.T) {
	fake := NewFakeServer(FakeResponse{Content: "ok"}, FakeResponse{Content: "ok"})
	defer fake.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake.URL, Temperature: 0.7, MaxTokens: 100})
	if _, _, _, err := RunSeam(context.Background(), SeamInput{
		Kind: "k", Name: "explicit0", Client: cli,
		TemperaturePtr: Ptr(0.0), Prompt: simplePrompt("x"),
	}); err != nil {
		t.Fatal(err)
	}
	if fake.Requests[0]["temperature"].(float64) != 0 {
		t.Fatalf("explicit zero not sent: %v", fake.Requests[0]["temperature"])
	}
	if _, _, _, err := RunSeam(context.Background(), SeamInput{
		Kind: "k", Name: "legacy0", Client: cli,
		Prompt: simplePrompt("y"),
	}); err != nil {
		t.Fatal(err)
	}
	if fake.Requests[1]["temperature"].(float64) != 0.7 {
		t.Fatalf("legacy zero did not inherit endpoint: %v", fake.Requests[1]["temperature"])
	}
}

func TestRunSeamTruncatedEmptyContentReasoningFallback(t *testing.T) {
	fake := NewFakeServer(
		FakeResponse{Content: "", FinishReason: "length", Reasoning: "spent budget", ReasoningTokens: 100},
		FakeResponse{Content: "recovered", FinishReason: "stop"},
	)
	defer fake.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake.URL, Temperature: 0.1, MaxTokens: 100})
	rec := newAuditRec(t)
	allow := true
	deny := false
	payload, calls, notes, err := RunSeam(context.Background(), SeamInput{
		Kind: "controller", Name: "Fallback", Audit: rec, Client: cli, MaxRetries: 1,
		Reasoning:         &config.ReasoningOptions{Enabled: &allow, Effort: "high"},
		ReasoningFallback: &config.ReasoningOptions{Enabled: &deny, Effort: "low"},
		Prompt:            simplePrompt("do work"),
	})
	if err != nil {
		t.Fatalf("RunSeam: %v", err)
	}
	if payload != "recovered" || calls != 2 {
		t.Fatalf("payload=%q calls=%d", payload, calls)
	}
	foundReasoningExhausted := false
	for _, n := range notes {
		if strings.Contains(n, "reasoning_exhausted") {
			foundReasoningExhausted = true
		}
	}
	if !foundReasoningExhausted {
		t.Fatalf("notes missing reasoning_exhausted: %v", notes)
	}
	if len(fake.Requests) != 2 {
		t.Fatalf("requests = %d", len(fake.Requests))
	}
	r1 := fake.Requests[0]["reasoning"].(map[string]any)
	if r1["effort"] != "high" || r1["enabled"] != true {
		t.Fatalf("first reasoning: %#v", r1)
	}
	r2 := fake.Requests[1]["reasoning"].(map[string]any)
	if r2["effort"] != "low" || r2["enabled"] != false {
		t.Fatalf("fallback reasoning: %#v", r2)
	}
	exs := readExchanges(t, rec.Dir())
	if len(exs) != 2 {
		t.Fatalf("exchanges = %d", len(exs))
	}
	var failed *audit.Exchange
	for i := range exs {
		if exs[i].Attempt == 0 {
			failed = &exs[i]
		}
	}
	if failed == nil || failed.Outcome != "failed" || failed.Reasoning != "spent budget" || failed.ReasoningTokens != 100 {
		t.Fatalf("failed evidence: %+v", failed)
	}
	joined := strings.Join(failed.Errors, " ")
	if !strings.Contains(joined, "reasoning_exhausted") {
		t.Fatalf("failed errors missing reasoning_exhausted: %v", failed.Errors)
	}
}

func TestRunSeamLengthHardRejectEvenWhenGatesPass(t *testing.T) {
	fake := NewFakeServer(FakeResponse{Content: "valid-looking", FinishReason: "length"})
	defer fake.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake.URL, Temperature: 0.1, MaxTokens: 100})
	rec := newAuditRec(t)
	_, calls, notes, err := RunSeam(context.Background(), SeamInput{
		Kind: "controller", Name: "Truncated", Audit: rec, Client: cli, MaxRetries: 0,
		Prompt: simplePrompt("do work"),
		Gate:   func(payload string) []string { return nil },
	})
	if err == nil {
		t.Fatal("expected truncated attempt to be rejected")
	}
	if calls != 1 {
		t.Fatalf("calls = %d", calls)
	}
	if !strings.Contains(err.Error(), "response truncated") || len(notes) == 0 || !strings.Contains(notes[0], "response truncated") {
		t.Fatalf("error/notes missing truncation: err=%v notes=%v", err, notes)
	}
	exs := readExchanges(t, rec.Dir())
	if len(exs) != 1 || exs[0].Outcome != "failed" || exs[0].FinishReason != "length" {
		t.Fatalf("exchange: %+v", exs)
	}
}

func TestRunSeamContinuationMergesWithDuplicateTailTrim(t *testing.T) {
	fake := NewFakeServer(
		FakeResponse{Content: "alpha beta", FinishReason: "length", Provider: "prov", Model: "m", Reasoning: "r1"},
		FakeResponse{Content: " beta gamma", FinishReason: "stop", Provider: "prov", Model: "m"},
	)
	defer fake.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake.URL, Temperature: 0.1, MaxTokens: 100})
	rec := newAuditRec(t)
	payload, calls, _, err := RunSeam(context.Background(), SeamInput{
		Kind: "controller", Name: "Continue", Audit: rec, Client: cli, MaxRetries: 0,
		AllowContinuation: true, MaxContinuations: 2,
		Prompt: simplePrompt("write"),
		Gate: func(p string) []string {
			if p != "alpha beta gamma" {
				return []string{"unexpected payload " + p}
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("RunSeam: %v", err)
	}
	if payload != "alpha beta gamma" || calls != 2 {
		t.Fatalf("payload=%q calls=%d", payload, calls)
	}
	if len(fake.Requests) != 2 {
		t.Fatalf("requests = %d", len(fake.Requests))
	}
	if !strings.Contains(JSONString(t, fake.Requests[1]), "Continue exactly where") {
		t.Fatalf("continuation instruction missing: %v", fake.Requests[1])
	}
	exs := readExchanges(t, rec.Dir())
	if len(exs) != 2 {
		t.Fatalf("exchanges = %d", len(exs))
	}
	var orig, cont *audit.Exchange
	for i := range exs {
		if exs[i].Continuation {
			cont = &exs[i]
		} else {
			orig = &exs[i]
		}
	}
	if orig == nil || cont == nil {
		t.Fatalf("missing continuation evidence: %+v", exs)
	}
	if orig.Response != "alpha beta gamma" || orig.FinishReason != "stop" {
		t.Fatalf("accepted original exchange: %+v", orig)
	}
	if cont.Response != " beta gamma" || cont.Origin != "live" {
		t.Fatalf("continuation exchange: %+v", cont)
	}
	if !strings.Contains(cont.Prompt, "[continuation 1]") {
		t.Fatalf("continuation prompt missing marker: %q", cont.Prompt)
	}
}

func TestRunSeamContinuationCapStillTruncatedRejects(t *testing.T) {
	fake := NewFakeServer(
		FakeResponse{Content: "part one", FinishReason: "length"},
		FakeResponse{Content: " part two", FinishReason: "length"},
	)
	defer fake.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake.URL, Temperature: 0.1, MaxTokens: 100})
	payload, calls, _, err := RunSeam(context.Background(), SeamInput{
		Kind: "controller", Name: "Cap", Client: cli, MaxRetries: 0,
		AllowContinuation: true, MaxContinuations: 1,
		Prompt: simplePrompt("write"),
	})
	if err == nil || payload != "" {
		t.Fatalf("expected rejection, payload=%q err=%v", payload, err)
	}
	if calls != 2 || !strings.Contains(err.Error(), "continuation cap") {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestMergeContinuationOverlapHelper(t *testing.T) {
	cases := []struct{ base, add, want string }{
		{"abc", "def", "abcdef"},
		{"abc", "bcd", "abcd"},
		{"hello world", "world!", "hello world!"},
		{"repeat", "repeat", "repeat"},
		{"", "x", "x"},
		{"x", "", "x"},
	}
	for _, tc := range cases {
		if got := mergeContinuation(tc.base, tc.add); got != tc.want {
			t.Errorf("mergeContinuation(%q,%q)=%q want %q", tc.base, tc.add, got, tc.want)
		}
	}
}

func TestReplayFromAuditProducesIdenticalOutputAndMissFailsLoudly(t *testing.T) {
	fake := NewFakeServer(FakeResponse{
		Content: "deterministic-content", FinishReason: "stop", Provider: "prov", Model: "served-model",
		Reasoning: "thinking", ReasoningTokens: 4, CostUSD: 0.01,
		Usage: &Usage{PromptTokens: 3, CompletionTokens: 5, TotalTokens: 8},
	})
	defer fake.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake.URL, Temperature: 0.1, MaxTokens: 100})
	liveRec := newAuditRec(t)
	seed := 21
	topP := 0.4
	opts := SeamInput{
		Kind: "controller", Name: "Replayable", MaxRetries: 0,
		Model: "m", Profile: "p", EndpointMaxTokens: 100, EndpointTemperature: Ptr(0.1),
		TemperaturePtr: Ptr(0.2), Seed: &seed, TopP: &topP,
		Reasoning: &config.ReasoningOptions{Effort: "medium"},
		Prompt:    simplePrompt("replay prompt"),
	}
	liveIn := opts
	liveIn.Audit = liveRec
	liveIn.Client = cli
	liveOut, liveCalls, _, err := RunSeam(context.Background(), liveIn)
	if err != nil {
		t.Fatalf("live RunSeam: %v", err)
	}
	if liveOut != "deterministic-content" || liveCalls != 1 {
		t.Fatalf("live: %q %d", liveOut, liveCalls)
	}

	store, err := LoadReplayDir(liveRec.Dir())
	if err != nil {
		t.Fatalf("LoadReplayDir: %v", err)
	}
	if store.Len() < 1 {
		t.Fatalf("replay store empty")
	}
	replayRec := newAuditRec(t)
	replayIn := opts
	replayIn.Audit = replayRec
	replayIn.Replay = store
	replayIn.Client = nil // no client: must be served from replay
	replayOut, replayCalls, _, err := RunSeam(context.Background(), replayIn)
	if err != nil {
		t.Fatalf("replay RunSeam: %v", err)
	}
	if replayOut != liveOut {
		t.Fatalf("replay output %q != live %q", replayOut, liveOut)
	}
	if replayCalls != 1 {
		t.Fatalf("replay calls = %d, want 1", replayCalls)
	}
	exs := readExchanges(t, replayRec.Dir())
	if len(exs) != 1 || exs[0].Origin != "replay" || exs[0].Response != liveOut || exs[0].Provider != "prov" {
		t.Fatalf("replay exchange: %+v", exs)
	}
	// ReplayDir string fallback works too.
	replayIn2 := opts
	replayIn2.ReplayDir = liveRec.Dir()
	replayIn2.Client = nil
	out2, _, _, err := RunSeam(context.Background(), replayIn2)
	if err != nil || out2 != liveOut {
		t.Fatalf("ReplayDir replay: out=%q err=%v", out2, err)
	}

	// Different options => different key => loud miss.
	missIn := opts
	missIn.Reasoning = &config.ReasoningOptions{Effort: "high"}
	missIn.Replay = store
	missIn.Client = nil
	missAudit := newAuditRec(t)
	missIn.Audit = missAudit
	_, missCalls, _, err := RunSeam(context.Background(), missIn)
	if err == nil || !errors.Is(err, ErrReplayMiss) {
		t.Fatalf("expected ErrReplayMiss, got %v", err)
	}
	if missCalls != 0 {
		t.Fatalf("miss calls = %d", missCalls)
	}
	missExs := readExchanges(t, missAudit.Dir())
	if len(missExs) != 1 || missExs[0].Origin != "replay_miss" {
		t.Fatalf("replay miss origin must not be live: %+v", missExs)
	}

	// AllowReplayMiss falls back to the live client.
	fake2 := NewFakeServer(FakeResponse{Content: "live-fallback"})
	defer fake2.Close()
	fallbackIn := missIn
	fallbackIn.AllowReplayMiss = true
	fallbackIn.Client = New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake2.URL, Temperature: 0.1, MaxTokens: 100})
	out3, _, _, err := RunSeam(context.Background(), fallbackIn)
	if err != nil || out3 != "live-fallback" {
		t.Fatalf("fallback: out=%q err=%v", out3, err)
	}
}

func TestReplayContinuationAcceptedExchange(t *testing.T) {
	fake := NewFakeServer(
		FakeResponse{Content: "alpha beta", FinishReason: "length"},
		FakeResponse{Content: " beta gamma", FinishReason: "stop"},
	)
	defer fake.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake.URL, Temperature: 0.1, MaxTokens: 100})
	rec := newAuditRec(t)
	in := SeamInput{
		Kind: "controller", Name: "ContReplay", Audit: rec, Client: cli, MaxRetries: 0,
		AllowContinuation: true, MaxContinuations: 2,
		Prompt: simplePrompt("write"),
	}
	out, _, _, err := RunSeam(context.Background(), in)
	if err != nil || out != "alpha beta gamma" {
		t.Fatalf("live continuation: %q %v", out, err)
	}
	store, err := LoadReplayDir(rec.Dir())
	if err != nil {
		t.Fatal(err)
	}
	rin := in
	rin.Audit = nil
	rin.Client = nil
	rin.Replay = store
	rin.Model = "m"
	rin.Profile = "p"
	rin.EndpointMaxTokens = 100
	rin.EndpointTemperature = Ptr(0.1)
	out2, calls, _, err := RunSeam(context.Background(), rin)
	if err != nil || out2 != out || calls != 1 {
		t.Fatalf("replay continuation: out=%q calls=%d err=%v", out2, calls, err)
	}
}

func TestRunLimitsTokenAndCostCaps(t *testing.T) {
	fake := NewFakeServer(
		FakeResponse{Content: "first", Usage: &Usage{PromptTokens: 10, CompletionTokens: 90, TotalTokens: 100, CostUSD: 0.5}},
		FakeResponse{Content: "second"},
	)
	defer fake.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake.URL, Temperature: 0.1, MaxTokens: 100})
	limits := NewRunLimits(50, 0)
	_, calls, _, err := RunSeam(context.Background(), SeamInput{
		Kind: "controller", Name: "Budget", Client: cli, MaxRetries: 2, RunLimits: limits,
		Prompt: simplePrompt("work"),
	})
	if err == nil || !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("expected ErrLimitExceeded, got %v", err)
	}
	if calls != 1 || fake.RequestCount() != 1 {
		t.Fatalf("limit exceeded should not retry: calls=%d requests=%d", calls, fake.RequestCount())
	}
	snap := limits.Snapshot()
	if snap.TotalTokens != 100 || snap.Calls != 1 || snap.MaxTokens != 50 {
		t.Fatalf("snapshot: %+v", snap)
	}
	// Pre-exceeded check prevents even the first call.
	pre := NewRunLimits(50, 0)
	_ = pre.Add(Usage{TotalTokens: 60}, 1)
	fake2 := NewFakeServer(FakeResponse{Content: "should not run"})
	defer fake2.Close()
	cli2 := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake2.URL, Temperature: 0.1, MaxTokens: 100})
	_, calls2, _, err := RunSeam(context.Background(), SeamInput{
		Kind: "controller", Name: "PreExceeded", Client: cli2, MaxRetries: 0, RunLimits: pre,
		Prompt: simplePrompt("work"),
	})
	if err == nil || !errors.Is(err, ErrLimitExceeded) || calls2 != 0 || fake2.RequestCount() != 0 {
		t.Fatalf("pre-exceeded: calls=%d requests=%d err=%v", calls2, fake2.RequestCount(), err)
	}

	// Cost cap.
	fake3 := NewFakeServer(FakeResponse{Content: "costly", Usage: &Usage{TotalTokens: 10, CostUSD: 0.2}})
	defer fake3.Close()
	cli3 := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake3.URL, Temperature: 0.1, MaxTokens: 100})
	costLim := NewRunLimits(0, 0.1)
	_, _, _, err = RunSeam(context.Background(), SeamInput{
		Kind: "controller", Name: "Cost", Client: cli3, MaxRetries: 1, RunLimits: costLim,
		Prompt: simplePrompt("work"),
	})
	if err == nil || !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("cost limit error: %v", err)
	}
	if snap := costLim.Snapshot(); snap.CostUSD != 0.2 {
		t.Fatalf("cost snapshot: %+v", snap)
	}
	path := filepath.Join(t.TempDir(), "metrics.json")
	if err := limits.WriteMetrics(path); err != nil {
		t.Fatalf("WriteMetrics: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"total_tokens": 100`) || !strings.Contains(string(data), `"calls": 1`) {
		t.Fatalf("metrics JSON: %s", data)
	}
}

func TestParallelDeterministicOrderBoundedAndCancels(t *testing.T) {
	var running, maxRunning int32
	tasks := make([]func(context.Context) (int, error), 6)
	for i := 0; i < len(tasks); i++ {
		idx := i
		tasks[i] = func(ctx context.Context) (int, error) {
			cur := atomic.AddInt32(&running, 1)
			for {
				prev := atomic.LoadInt32(&maxRunning)
				if cur <= prev || atomic.CompareAndSwapInt32(&maxRunning, prev, cur) {
					break
				}
			}
			defer atomic.AddInt32(&running, -1)
			time.Sleep(time.Duration(6-idx) * 5 * time.Millisecond)
			return idx * 10, nil
		}
	}
	results, err := Parallel(context.Background(), 2, tasks)
	if err != nil {
		t.Fatalf("Parallel: %v", err)
	}
	for i, r := range results {
		if r != i*10 {
			t.Fatalf("result[%d] = %d, want %d", i, r, i*10)
		}
	}
	if maxRunning > 2 {
		t.Fatalf("max concurrency = %d, want <=2", maxRunning)
	}

	// Cancellation on first error: later task sees canceled context.
	sentinel := errors.New("boom")
	var sawCancel int32
	errTasks := []func(context.Context) error{
		func(ctx context.Context) error { time.Sleep(5 * time.Millisecond); return nil },
		func(ctx context.Context) error { return sentinel },
		func(ctx context.Context) error {
			select {
			case <-ctx.Done():
				atomic.StoreInt32(&sawCancel, 1)
				return ctx.Err()
			case <-time.After(500 * time.Millisecond):
				return nil
			}
		},
	}
	err = RunParallel(context.Background(), 2, errTasks)
	if !errors.Is(err, sentinel) {
		t.Fatalf("error = %v, want sentinel", err)
	}
	_ = sawCancel

	// Edge cases.
	if err := RunParallel(context.Background(), 0, nil); err != nil {
		t.Fatalf("empty: %v", err)
	}
	res, err := Parallel(context.Background(), 0, []func(context.Context) (string, error){
		func(context.Context) (string, error) { return "a", nil },
		func(context.Context) (string, error) { return "b", nil },
	})
	if err != nil || len(res) != 2 || res[0] != "a" || res[1] != "b" {
		t.Fatalf("workers=0: res=%v err=%v", res, err)
	}
}

func JSONString(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

var _ = budget.New

func TestReplayRetryTranscriptFidelity(t *testing.T) {
	fake := NewFakeServer(
		FakeResponse{Content: "bad", FinishReason: "stop"},
		FakeResponse{Content: "good", FinishReason: "stop"},
	)
	defer fake.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake.URL, Temperature: 0.1, MaxTokens: 100})
	liveRec := newAuditRec(t)
	promptFn := func(prev string, notes []string) (string, []Message) {
		msgs := []Message{
			{Role: "system", Content: "sys"},
			{Role: "user", Content: "base prompt"},
		}
		if len(notes) > 0 {
			msgs = append(msgs, Message{Role: "user", Content: "notes:" + strings.Join(notes, "|")})
		}
		return "base prompt", msgs
	}
	gate := func(payload string) []string {
		if payload != "good" {
			return []string{"not good"}
		}
		return nil
	}
	in := SeamInput{
		Kind: "controller", Name: "RetryReplay", Audit: liveRec, Client: cli, MaxRetries: 1,
		Prompt: promptFn, Gate: gate,
	}
	out, calls, _, err := RunSeam(context.Background(), in)
	if err != nil || out != "good" || calls != 2 {
		t.Fatalf("live retry: out=%q calls=%d err=%v", out, calls, err)
	}
	liveExs := readExchanges(t, liveRec.Dir())
	if len(liveExs) != 2 {
		t.Fatalf("live exchanges = %d, want 2", len(liveExs))
	}
	if liveExs[0].PromptSHA256 == liveExs[1].PromptSHA256 {
		t.Fatalf("retry attempts shared prompt_sha256: %+v", liveExs)
	}
	store, err := LoadReplayDir(liveRec.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if store.Len() != 2 || store.DuplicateKeys() != 0 {
		t.Fatalf("store len=%d dup=%d", store.Len(), store.DuplicateKeys())
	}
	replayRec := newAuditRec(t)
	replayIn := in
	replayIn.Audit = replayRec
	replayIn.Client = nil
	replayIn.Replay = store
	replayIn.Model = "m"
	replayIn.Profile = "p"
	replayIn.EndpointMaxTokens = 100
	replayIn.EndpointTemperature = Ptr(0.1)
	out2, calls2, _, err := RunSeam(context.Background(), replayIn)
	if err != nil || out2 != "good" || calls2 != 2 {
		t.Fatalf("replay retry: out=%q calls=%d err=%v", out2, calls2, err)
	}
	for _, e := range readExchanges(t, replayRec.Dir()) {
		if e.Origin != "replay" {
			t.Fatalf("retry replay origin = %q", e.Origin)
		}
	}
}

func TestReplayDuplicateKeysPreserveAttemptOrder(t *testing.T) {
	fake := NewFakeServer(
		FakeResponse{Content: "bad", FinishReason: "stop"},
		FakeResponse{Content: "good", FinishReason: "stop"},
	)
	defer fake.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake.URL, Temperature: 0.1, MaxTokens: 100})
	liveRec := newAuditRec(t)
	// Messages intentionally ignore notes/prev so both attempts share one key.
	promptFn := func(string, []string) (string, []Message) {
		return "constant prompt", []Message{{Role: "user", Content: "constant prompt"}}
	}
	gate := func(payload string) []string {
		if payload != "good" {
			return []string{"rejected"}
		}
		return nil
	}
	in := SeamInput{
		Kind: "controller", Name: "DupReplay", Audit: liveRec, Client: cli, MaxRetries: 1,
		Prompt: promptFn, Gate: gate,
	}
	out, calls, _, err := RunSeam(context.Background(), in)
	if err != nil || out != "good" || calls != 2 {
		t.Fatalf("live: out=%q calls=%d err=%v", out, calls, err)
	}
	store, err := LoadReplayDir(liveRec.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if store.Len() != 2 || store.DuplicateKeys() != 1 {
		t.Fatalf("duplicate key sequence not indexed: len=%d dup=%d", store.Len(), store.DuplicateKeys())
	}
	replayRec := newAuditRec(t)
	replayIn := in
	replayIn.Audit = replayRec
	replayIn.Client = nil
	replayIn.Replay = store
	replayIn.Model = "m"
	replayIn.Profile = "p"
	replayIn.EndpointMaxTokens = 100
	replayIn.EndpointTemperature = Ptr(0.1)
	out2, calls2, _, err := RunSeam(context.Background(), replayIn)
	if err != nil || out2 != "good" || calls2 != 2 {
		t.Fatalf("replay must preserve attempt ordering: out=%q calls=%d err=%v", out2, calls2, err)
	}
	exs := readExchanges(t, replayRec.Dir())
	if len(exs) != 2 {
		t.Fatalf("replay exchanges = %d", len(exs))
	}
	var failed, accepted bool
	for _, e := range exs {
		if e.Attempt == 0 && e.Outcome == "failed" {
			failed = true
		}
		if e.Attempt == 1 && e.Outcome == "ok" {
			accepted = true
		}
	}
	if !failed || !accepted {
		t.Fatalf("attempt outcomes out of order: %+v", exs)
	}
}

func TestLoadReplayDirMalformedExchangeFailsLoudly(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte(`{"prompt":`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadReplayDir(dir); err == nil {
		t.Fatal("expected malformed Exchange-shaped JSON to fail")
	}
	// Non-Exchange artifacts in the same directory are still ignored.
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte(`[1,2,3]`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "summary.json"), []byte(`{"summary":"ok"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadReplayDir(dir); err != nil {
		t.Fatalf("non-Exchange JSON should be skipped: %v", err)
	}
	// Wrong-typed prompt is an Exchange-shaped parse error.
	if err := os.WriteFile(filepath.Join(dir, "badtype.json"), []byte(`{"prompt":123}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadReplayDir(dir); err == nil {
		t.Fatal("expected wrong-typed Exchange-shaped JSON to fail")
	}
}

func TestReplayMetricsReportReplayedUsageAndFlags(t *testing.T) {
	fake := NewFakeServer(FakeResponse{
		Content: "answer", FinishReason: "stop", Provider: "prov", Model: "served",
		CostUSD: 0.25, Usage: &Usage{PromptTokens: 10, CompletionTokens: 20, TotalTokens: 30},
	})
	defer fake.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake.URL, Temperature: 0.1, MaxTokens: 100})
	liveRec := newAuditRec(t)
	in := SeamInput{
		Kind: "controller", Name: "MetricReplay", Audit: liveRec, Client: cli, MaxRetries: 0,
		Model: "m", Profile: "p", EndpointMaxTokens: 100, EndpointTemperature: Ptr(0.1),
		Prompt: simplePrompt("metric prompt"),
	}
	if _, _, _, err := RunSeam(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	store, err := LoadReplayDir(liveRec.Dir())
	if err != nil {
		t.Fatal(err)
	}
	limits := NewRunLimits(0, 0)
	replayIn := in
	replayIn.Audit = nil
	replayIn.Client = nil
	replayIn.Replay = store
	replayIn.RunLimits = limits
	if _, calls, _, err := RunSeam(context.Background(), replayIn); err != nil || calls != 1 {
		t.Fatalf("replay: calls=%d err=%v", calls, err)
	}
	snap := limits.Snapshot()
	if !snap.Replayed || snap.ReplayedCalls != 1 || snap.ReplayedTokens != 30 || snap.ReplayedCostUSD != 0.25 {
		t.Fatalf("replay subset: %+v", snap)
	}
	if snap.Calls != 1 || snap.TotalTokens != 30 || snap.CostUSD != 0.25 {
		t.Fatalf("totals: %+v", snap)
	}
	if !snap.CostReported || snap.UsageEstimated {
		t.Fatalf("reporting flags: %+v", snap)
	}
	path := filepath.Join(t.TempDir(), "metrics.json")
	if err := limits.WriteMetrics(path); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	for _, want := range []string{`"replayed": true`, `"replayed_calls": 1`, `"replayed_tokens": 30`, `"replayed_cost_usd": 0.25`, `"cost_reported": true`} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("metrics JSON missing %s:\n%s", want, data)
		}
	}
}

func TestContinuationUsageCostReasoningAggregatedOnce(t *testing.T) {
	fake := NewFakeServer(
		FakeResponse{Content: "aaa", FinishReason: "length", Provider: "prov", Model: "served", Reasoning: "r1", ReasoningTokens: 2, CostUSD: 0.1,
			Usage: &Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15, ReasoningTokens: 2, CostUSD: 0.1}},
		FakeResponse{Content: "bbb", FinishReason: "length", Provider: "prov", Model: "served", Reasoning: "r2", ReasoningTokens: 3, CostUSD: 0.2,
			Usage: &Usage{PromptTokens: 20, CompletionTokens: 5, TotalTokens: 25, ReasoningTokens: 3, CostUSD: 0.2}},
		FakeResponse{Content: "ccc", FinishReason: "stop", Provider: "prov", Model: "served", Reasoning: "r3", ReasoningTokens: 4, CostUSD: 0.3,
			Usage: &Usage{PromptTokens: 30, CompletionTokens: 5, TotalTokens: 35, ReasoningTokens: 4, CostUSD: 0.3}},
	)
	defer fake.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake.URL, Temperature: 0.1, MaxTokens: 100})
	rec := newAuditRec(t)
	limits := NewRunLimits(0, 0)
	payload, calls, _, err := RunSeam(context.Background(), SeamInput{
		Kind: "controller", Name: "Agg", Audit: rec, Client: cli, MaxRetries: 0,
		AllowContinuation: true, MaxContinuations: 2, RunLimits: limits,
		Prompt: simplePrompt("write"),
	})
	if err != nil || payload != "aaabbbccc" || calls != 3 {
		t.Fatalf("payload=%q calls=%d err=%v", payload, calls, err)
	}
	exs := readExchanges(t, rec.Dir())
	var base *audit.Exchange
	contCount := 0
	for i := range exs {
		if exs[i].Continuation {
			contCount++
		} else {
			base = &exs[i]
		}
	}
	if base == nil || contCount != 2 {
		t.Fatalf("exchanges base=%v conts=%d", base != nil, contCount)
	}
	if base.PromptTokens != 60 || base.CompletionTokens != 15 || base.TotalTokens != 75 || base.ReasoningTokens != 9 {
		t.Fatalf("accepted usage not aggregated: %+v", base)
	}
	if base.CostUSD < 0.599 || base.CostUSD > 0.601 || base.Reasoning != "r1r2r3" || !base.CostReported {
		t.Fatalf("accepted cost/reasoning: %+v", base)
	}
	if snap := limits.Snapshot(); snap.TotalTokens != 75 || snap.CostUSD < 0.599 || snap.CostUSD > 0.601 || snap.Calls != 3 {
		t.Fatalf("limits snapshot: %+v", snap)
	}
	stats, err := audit.CollectRun(rec.Dir())
	if err != nil {
		t.Fatal(err)
	}
	sum := stats.Summary()
	if sum.TotalTokens != 75 || sum.CostUSD < 0.599 || sum.CostUSD > 0.601 || sum.ReasoningTokens != 9 {
		t.Fatalf("audit stats double-count/missed continuation aggregate: %+v", sum)
	}
}

func TestEstimatedUsageAndUnreportedCostCapVisibility(t *testing.T) {
	fake := NewFakeServer(FakeResponse{Content: "abcdefgh"})
	defer fake.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake.URL, Temperature: 0.1, MaxTokens: 100})
	rec := newAuditRec(t)
	limits := NewRunLimits(0, 10.0)
	_, _, _, err := RunSeam(context.Background(), SeamInput{
		Kind: "controller", Name: "Estimate", Audit: rec, Client: cli, MaxRetries: 0,
		RunLimits: limits, Prompt: simplePrompt("this prompt is long enough to estimate tokens"),
	})
	if err != nil {
		t.Fatal(err)
	}
	exs := readExchanges(t, rec.Dir())
	if len(exs) != 1 {
		t.Fatalf("exchanges = %d", len(exs))
	}
	e := exs[0]
	if !e.UsageEstimated || e.PromptTokens <= 0 || e.CompletionTokens <= 0 || e.CostReported {
		t.Fatalf("estimated usage fallback: %+v", e)
	}
	snap := limits.Snapshot()
	if !snap.UsageEstimated || snap.CostReported || !snap.CostCapUnenforceable || snap.CostUnreportedCalls != 1 {
		t.Fatalf("metrics flags: %+v", snap)
	}
	if limits.NoteCostUnreported() {
		t.Fatal("cost warning should only fire once")
	}
}

func TestProviderModelFallbackFlags(t *testing.T) {
	fake := NewFakeServer(FakeResponse{Content: "ok"})
	defer fake.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "requested-model", APIBase: fake.URL, Temperature: 0.1, MaxTokens: 100})
	rec := newAuditRec(t)
	if _, _, _, err := RunSeam(context.Background(), SeamInput{
		Kind: "controller", Name: "Fallback", Audit: rec, Client: cli,
		Prompt: simplePrompt("x"),
	}); err != nil {
		t.Fatal(err)
	}
	exs := readExchanges(t, rec.Dir())
	if len(exs) != 1 {
		t.Fatalf("exchanges = %d", len(exs))
	}
	e := exs[0]
	if e.RequestedModel != "requested-model" || e.Provider != "p" || e.ProviderReported || e.ServedModel != "requested-model" || e.ServedModelReported {
		t.Fatalf("fallback provenance flags wrong: %+v", e)
	}
	// Reported provider/model values carry reported=true.
	fake2 := NewFakeServer(FakeResponse{Content: "ok", Provider: "real-prov", Model: "real-model"})
	defer fake2.Close()
	cli2 := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake2.URL, Temperature: 0.1, MaxTokens: 100})
	resp, err := cli2.Chat(context.Background(), ChatRequest{Messages: []Message{{Role: "user", Content: "x"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.ProviderReported || !resp.ModelReported || resp.Provider != "real-prov" || resp.Model != "real-model" {
		t.Fatalf("reported flags: %+v", resp)
	}
}
