package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"tux-migration-tool/internal/config"
)

func boolPtr(b bool) *bool { return &b }

func TestPayloadPassthroughAndZeroTemperature(t *testing.T) {
	fake := NewFakeServer(FakeResponse{Content: "ok"})
	defer fake.Close()
	key := "placeholder-secret-key"
	cli := New(Endpoint{
		ProfileName: "synthetic", Model: "default-model", APIBase: fake.URL,
		APIKey: key, Temperature: 0.7, MaxTokens: 55,
	})
	req := ChatRequest{
		Messages:       []Message{{Role: "user", Content: "hello"}},
		TemperaturePtr: Ptr(0.0),
		TemperatureSet: true,
		MaxTokens:      12,
		Reasoning:      &config.ReasoningOptions{Enabled: boolPtr(false), Effort: "medium", MaxTokens: 33, Exclude: true},
		Provider:       &config.ProviderOptions{Order: []string{"provider-a"}, AllowFallbacks: boolPtr(false), RequireParameters: true, Quantizations: []string{"fp8"}},
		Seed:           Ptr(0),
		TopP:           Ptr(0.0),
		Extra:          map[string]any{"safe_flag": true, "api_key": "must-not-send", "mode": "fast"},
	}
	resp, err := cli.Chat(context.Background(), req)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != "ok" || resp.Provider != "synthetic" || resp.Model != "default-model" || resp.HTTPStatus != 200 {
		t.Fatalf("resp: %+v", resp)
	}
	if len(fake.Requests) != 1 {
		t.Fatalf("requests = %d", len(fake.Requests))
	}
	body := fake.Requests[0]
	if body["temperature"].(float64) != 0 {
		t.Fatalf("temperature = %v, want 0", body["temperature"])
	}
	if body["seed"].(float64) != 0 {
		t.Fatalf("seed = %v", body["seed"])
	}
	if body["top_p"].(float64) != 0 {
		t.Fatalf("top_p = %v", body["top_p"])
	}
	if body["model"] != "default-model" {
		t.Fatalf("model = %v", body["model"])
	}
	if body["max_tokens"].(float64) != 12 {
		t.Fatalf("max_tokens = %v", body["max_tokens"])
	}
	re := body["reasoning"].(map[string]any)
	if re["enabled"] != false || re["effort"] != "medium" || re["max_tokens"].(float64) != 33 || re["exclude"] != true {
		t.Fatalf("reasoning payload: %#v", re)
	}
	pr := body["provider"].(map[string]any)
	if pr["order"].([]any)[0] != "provider-a" || pr["allow_fallbacks"] != false || pr["require_parameters"] != true || pr["quantizations"].([]any)[0] != "fp8" {
		t.Fatalf("provider payload: %#v", pr)
	}
	if body["safe_flag"] != true || body["mode"] != "fast" {
		t.Fatalf("extra passthrough missing: %#v", body)
	}
	if _, ok := body["api_key"]; ok {
		t.Fatalf("forbidden extra key was sent")
	}
	raw, _ := json.Marshal(body)
	if strings.Contains(string(raw), key) || strings.Contains(string(raw), "must-not-send") {
		t.Fatalf("secret leaked into payload: %s", raw)
	}
	if fake.Headers[0].Get("Authorization") != "Bearer "+key {
		t.Fatalf("missing auth header")
	}
}

func TestPayloadInheritsEndpointDefaultsAndExplicitZeroViaSet(t *testing.T) {
	fake := NewFakeServer(FakeResponse{Content: "ok"}, FakeResponse{Content: "ok"})
	defer fake.Close()
	cli := New(Endpoint{
		ProfileName: "synthetic", Model: "m", APIBase: fake.URL,
		Temperature: 0.7, MaxTokens: 55,
		Reasoning: &config.ReasoningOptions{Effort: "low"},
		Provider:  &config.ProviderOptions{Order: []string{"provider-a"}},
		Seed:      Ptr(9),
		TopP:      Ptr(0.8),
	})
	// Legacy zero (not set) inherits endpoint.
	if _, err := cli.Chat(context.Background(), ChatRequest{Messages: []Message{{Role: "user", Content: "x"}}}); err != nil {
		t.Fatal(err)
	}
	body := fake.Requests[0]
	if body["temperature"].(float64) != 0.7 || body["max_tokens"].(float64) != 55 {
		t.Fatalf("inherit failed: %#v", body)
	}
	if body["reasoning"].(map[string]any)["effort"] != "low" || body["seed"].(float64) != 9 || body["top_p"].(float64) != 0.8 {
		t.Fatalf("endpoint extended defaults missing: %#v", body)
	}
	// Explicit zero through TemperatureSet.
	if _, err := cli.Chat(context.Background(), ChatRequest{Messages: []Message{{Role: "user", Content: "x"}}, Temperature: 0, TemperatureSet: true}); err != nil {
		t.Fatal(err)
	}
	if fake.Requests[1]["temperature"].(float64) != 0 {
		t.Fatalf("explicit zero not sent: %v", fake.Requests[1]["temperature"])
	}
}

func TestResponseParsingReasoningOnlyAndUsage(t *testing.T) {
	fake := NewFakeServer(FakeResponse{
		Content: "", Reasoning: "internal thoughts", FinishReason: "length",
		Provider: "synthetic-provider", Model: "served-model", CostUSD: 0.0123, ReasoningTokens: 42,
		Usage: &Usage{PromptTokens: 10, CompletionTokens: 20, TotalTokens: 30},
	})
	defer fake.Close()
	cli := New(Endpoint{ProfileName: "profile-x", Model: "requested-model", APIBase: fake.URL, Temperature: 0.1, MaxTokens: 100, APIKey: "placeholder-key"})
	resp, err := cli.Chat(context.Background(), ChatRequest{Messages: []Message{{Role: "user", Content: "hi"}}})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != "" || resp.Reasoning != "internal thoughts" {
		t.Fatalf("reasoning-only content lost: %+v", resp)
	}
	if resp.FinishReason != "length" {
		t.Fatalf("finish = %q", resp.FinishReason)
	}
	if resp.Provider != "synthetic-provider" || resp.Model != "served-model" {
		t.Fatalf("provider/model = %q/%q", resp.Provider, resp.Model)
	}
	if resp.CostUSD != 0.0123 || resp.Usage.CostUSD != 0.0123 || resp.Usage.ReasoningTokens != 42 {
		t.Fatalf("cost/reasoning usage: %+v resp cost %v", resp.Usage, resp.CostUSD)
	}
	if resp.Usage.PromptTokens != 10 || resp.Usage.CompletionTokens != 20 || resp.Usage.TotalTokens != 30 {
		t.Fatalf("usage: %+v", resp.Usage)
	}
	if resp.HTTPStatus != 200 || resp.RawResponse == "" || resp.Elapsed <= 0 {
		t.Fatalf("http/raw/elapsed: %d %q %v", resp.HTTPStatus, resp.RawResponse, resp.Elapsed)
	}
	if strings.Contains(resp.RawResponse, "placeholder-key") {
		t.Fatal("api key leaked in raw response")
	}
}

func TestResponseReasoningContentTotalCostAndRedaction(t *testing.T) {
	key := "placeholder-secret-token"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"resp-1","provider":"prov-custom","model":"served-custom","choices":[{"message":{"role":"assistant","content":"done","reasoning_content":"because ` + key + `"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12,"reasoning_tokens":3,"total_cost":"0.25"}}`))
	}))
	defer srv.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "m", APIBase: srv.URL, APIKey: key, Temperature: 0.1, MaxTokens: 10})
	resp, err := cli.Chat(context.Background(), ChatRequest{Messages: []Message{{Role: "user", Content: "x"}}})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != "done" || !strings.Contains(resp.Reasoning, "because") {
		t.Fatalf("content/reasoning: %+v", resp)
	}
	if resp.Provider != "prov-custom" || resp.Model != "served-custom" {
		t.Fatalf("provider/model: %+v", resp)
	}
	if resp.CostUSD != 0.25 || resp.Usage.CostUSD != 0.25 || resp.Usage.ReasoningTokens != 3 {
		t.Fatalf("cost/reasoning: %+v %v", resp.Usage, resp.CostUSD)
	}
	if strings.Contains(resp.RawResponse, key) || !strings.Contains(resp.RawResponse, "[REDACTED]") {
		t.Fatalf("raw not redacted: %s", resp.RawResponse)
	}
}

func TestStreamParsesReasoningFinishAndUsage(t *testing.T) {
	fake := NewFakeServer(FakeResponse{
		Chunks: []string{"hel", "lo"}, Reasoning: "thinking...", FinishReason: "stop",
		Provider: "prov-stream", Model: "served-stream", ReasoningTokens: 7, CostUSD: 0.5,
		Usage: &Usage{PromptTokens: 4, CompletionTokens: 8, TotalTokens: 12},
	})
	defer fake.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake.URL, Temperature: 0.1, MaxTokens: 100})
	var deltas []string
	resp, err := cli.Stream(context.Background(), ChatRequest{Messages: []Message{{Role: "user", Content: "x"}}}, func(d string) error {
		deltas = append(deltas, d)
		return nil
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if resp.Content != "hello" || strings.Join(deltas, "") != "hello" {
		t.Fatalf("content/deltas: %q %v", resp.Content, deltas)
	}
	if resp.Reasoning != "thinking..." {
		t.Fatalf("reasoning: %q", resp.Reasoning)
	}
	if resp.FinishReason != "stop" {
		t.Fatalf("finish: %q", resp.FinishReason)
	}
	if resp.Provider != "prov-stream" || resp.Model != "served-stream" {
		t.Fatalf("provider/model: %+v", resp)
	}
	if resp.Usage.ReasoningTokens != 7 || resp.CostUSD != 0.5 || resp.Usage.TotalTokens != 12 {
		t.Fatalf("usage: %+v cost %v", resp.Usage, resp.CostUSD)
	}
	if resp.RawResponse == "" || !strings.Contains(resp.RawResponse, "data:") || resp.HTTPStatus != 200 {
		t.Fatalf("raw/status: %d %q", resp.HTTPStatus, resp.RawResponse)
	}
}

func TestRetryAfterHonoredAndTypedHTTPError(t *testing.T) {
	fake := NewFakeServer(
		FakeResponse{Status: http.StatusTooManyRequests, RetryAfter: "0.05"},
		FakeResponse{Content: "recovered"},
	)
	defer fake.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake.URL, Temperature: 0.1, MaxTokens: 10, Retries: 1})
	start := time.Now()
	resp, err := cli.Chat(context.Background(), ChatRequest{Messages: []Message{{Role: "user", Content: "x"}}})
	if err != nil {
		t.Fatalf("Chat after retry: %v", err)
	}
	if resp.Content != "recovered" || fake.RequestCount() != 2 {
		t.Fatalf("resp/count: %+v %d", resp, fake.RequestCount())
	}
	if elapsed := time.Since(start); elapsed < 40*time.Millisecond {
		t.Fatalf("retry-after not honored: elapsed %v", elapsed)
	}

	// Non-retryable status returns typed error with status and parsed Retry-After.
	fake2 := NewFakeServer(FakeResponse{Status: http.StatusBadRequest, RetryAfter: "2"})
	defer fake2.Close()
	cli2 := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake2.URL, Temperature: 0.1, MaxTokens: 10, Retries: 3})
	_, err = cli2.Chat(context.Background(), ChatRequest{Messages: []Message{{Role: "user", Content: "x"}}})
	if err == nil {
		t.Fatal("expected error")
	}
	var he *HTTPError
	if !errors.As(err, &he) {
		t.Fatalf("not HTTPError: %T %v", err, err)
	}
	if he.StatusCode != http.StatusBadRequest || !he.HasRetryAfter || he.RetryAfter != 2*time.Second {
		t.Fatalf("HTTPError: %+v", he)
	}
	if fake2.RequestCount() != 1 {
		t.Fatalf("non-retryable status retried: %d", fake2.RequestCount())
	}
}

func TestAttemptTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(300 * time.Millisecond):
		case <-r.Context().Done():
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"late"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "m", APIBase: srv.URL, Temperature: 0.1, MaxTokens: 10, Retries: 0, AttemptTimeout: 30 * time.Millisecond})
	start := time.Now()
	_, err := cli.Chat(context.Background(), ChatRequest{Messages: []Message{{Role: "user", Content: "x"}}})
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("attempt timeout not enforced: %v", time.Since(start))
	}
}

func TestRawResponseBounded(t *testing.T) {
	big := strings.Repeat("x", 70*1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": big}, "finish_reason": "stop"}},
		})
	}))
	defer srv.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "m", APIBase: srv.URL, Temperature: 0.1, MaxTokens: 10})
	resp, err := cli.Chat(context.Background(), ChatRequest{Messages: []Message{{Role: "user", Content: "x"}}})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if len(resp.Content) != len(big) {
		t.Fatalf("content truncated: %d", len(resp.Content))
	}
	if len(resp.RawResponse) > maxRawResponse || !resp.RawResponseTruncated {
		t.Fatalf("raw not bounded: len=%d truncated=%v", len(resp.RawResponse), resp.RawResponseTruncated)
	}
}

func TestNewFromConfigPopulatesExtendedEndpoint(t *testing.T) {
	fake := NewFakeServer(FakeResponse{Content: "ok"})
	defer fake.Close()
	temp := 0.0
	tp := 0.9
	seed := 4
	fallback := false
	cfg := &config.Config{
		Run: config.Run{Profile: "synthetic", Temperature: 0.3, MaxOutputTokens: 2048},
		Models: []config.Model{{
			Name: "synthetic", Provider: "openai-compatible", Model: "model-x", APIBase: fake.URL,
			APIKey: "placeholder-local-key",
			Options: config.RequestOptions{
				Temperature: &temp, MaxTokens: 1024, Timeout: config.Duration(5 * time.Second), Retries: 2,
				Reasoning: &config.ReasoningOptions{Enabled: boolPtr(true), Effort: "high", MaxTokens: 256},
				Provider:  &config.ProviderOptions{Order: []string{"provider-a"}, AllowFallbacks: &fallback},
				Seed:      &seed, TopP: &tp, Extra: map[string]any{"safe_flag": true},
			},
		}},
		LLM: config.LLMConfig{AttemptTimeout: config.Duration(7 * time.Second)},
	}
	c, err := NewFromConfig(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("NewFromConfig: %v", err)
	}
	oc := c.(*openaiClient)
	ep := oc.endpoint
	if ep.Temperature != 0 || ep.MaxTokens != 1024 || ep.Retries != 2 || ep.Timeout != 5*time.Second {
		t.Fatalf("endpoint base: %+v", ep)
	}
	if ep.Reasoning == nil || ep.Reasoning.Effort != "high" || ep.Provider == nil || ep.Seed == nil || *ep.Seed != 4 || ep.TopP == nil || *ep.TopP != 0.9 {
		t.Fatalf("endpoint extended: %+v", ep)
	}
	if ep.Extra["safe_flag"] != true || ep.AttemptTimeout != 7*time.Second {
		t.Fatalf("endpoint extra/timeout: %+v", ep)
	}
	// Explicit zero temperature from config reaches the wire.
	if _, err := c.Chat(context.Background(), ChatRequest{Messages: []Message{{Role: "user", Content: "x"}}}); err != nil {
		t.Fatal(err)
	}
	if fake.Requests[0]["temperature"].(float64) != 0 {
		t.Fatalf("endpoint zero temp not sent: %v", fake.Requests[0]["temperature"])
	}
}

func TestMissingUsageEstimatesPromptAndFallbackFlags(t *testing.T) {
	fake := NewFakeServer(FakeResponse{Content: "abcdefgh"})
	defer fake.Close()
	cli := New(Endpoint{ProfileName: "p", Model: "m", APIBase: fake.URL, Temperature: 0.1, MaxTokens: 100})
	prompt := "this prompt is long enough to estimate prompt tokens accurately"
	resp, err := cli.Chat(context.Background(), ChatRequest{Messages: []Message{{Role: "system", Content: "sys"}, {Role: "user", Content: prompt}}})
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if !resp.Usage.Estimated || resp.Usage.PromptTokens <= 0 || resp.Usage.CompletionTokens != 2 || resp.Usage.TotalTokens <= 0 {
		t.Fatalf("estimated usage: %+v", resp.Usage)
	}
	if resp.CostReported || resp.Usage.CostReported || resp.CostUSD != 0 {
		t.Fatalf("cost should be unreported: %+v", resp)
	}
	if resp.ProviderReported || resp.ModelReported || resp.Provider != "p" || resp.Model != "m" {
		t.Fatalf("fallback provider/model must not claim reported: %+v", resp)
	}
	if !resp.Usage.ProviderReported && resp.Usage.ServedModelReported {
		t.Fatalf("usage flags inconsistent: %+v", resp.Usage)
	}
}
