package llm

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
)

// FakeResponse is one scripted completion. Status non-zero simulates an
// error response (retry scripts); Chunks drives SSE mode; Usage is optional
// — when nil the client estimates. The remaining fields are additive and
// script the extended response/reasoning/error surfaces.
type FakeResponse struct {
	Content         string
	Chunks          []string
	Usage           *Usage
	Status          int
	FinishReason    string
	Reasoning       string
	Provider        string
	Model           string
	CostUSD         float64
	ReasoningTokens int
	RetryAfter      string
}

// FakeServer is an in-process OpenAI-compatible endpoint for tests: it
// records every request body and header and plays back the script in order
// (the last entry repeats).
type FakeServer struct {
	URL      string
	Requests []map[string]any
	Headers  []http.Header

	mu     sync.Mutex
	script []FakeResponse
	i      int
	srv    *httptest.Server
}

// NewFakeServer starts the scripted endpoint. Call Close when done.
func NewFakeServer(script ...FakeResponse) *FakeServer {
	s := &FakeServer{script: script}
	if len(s.script) == 0 {
		s.script = []FakeResponse{{Content: "ok"}}
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	s.URL = s.srv.URL
	return s
}

// Close shuts the server down.
func (s *FakeServer) Close() { s.srv.Close() }

// RequestCount returns how many requests the fake has served.
func (s *FakeServer) RequestCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.Requests)
}

// Reset replaces the playback script and rewinds it (request history kept).
func (s *FakeServer) Reset(script ...FakeResponse) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.script = script
	s.i = 0
}

func usagePayload(resp FakeResponse) map[string]any {
	u := resp.Usage
	var prompt, completion, total int
	if u != nil {
		prompt, completion, total = u.PromptTokens, u.CompletionTokens, u.TotalTokens
	}
	if total == 0 {
		total = prompt + completion
	}
	m := map[string]any{
		"prompt_tokens":     prompt,
		"completion_tokens": completion,
		"total_tokens":      total,
	}
	rt := resp.ReasoningTokens
	if u != nil && u.ReasoningTokens > 0 {
		rt = u.ReasoningTokens
	}
	if rt > 0 {
		m["completion_tokens_details"] = map[string]any{"reasoning_tokens": rt}
	}
	cost := resp.CostUSD
	if u != nil && u.CostUSD > 0 {
		cost = u.CostUSD
	}
	if cost > 0 {
		m["cost"] = cost
	}
	return m
}

func (s *FakeServer) handle(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "bad json: "+err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	resp := s.script[min(s.i, len(s.script)-1)]
	s.i++
	s.Requests = append(s.Requests, body)
	s.Headers = append(s.Headers, r.Header.Clone())
	s.mu.Unlock()

	if resp.Status != 0 {
		if resp.RetryAfter != "" {
			w.Header().Set("Retry-After", resp.RetryAfter)
		}
		http.Error(w, "scripted failure", resp.Status)
		return
	}

	finish := resp.FinishReason
	if finish == "" {
		finish = "stop"
	}
	stream, _ := body["stream"].(bool)
	w.Header().Set("Content-Type", "application/json")
	if stream {
		flusher := w.(http.Flusher)
		emit := func(delta map[string]any, finishReason any, usage map[string]any, providerModel bool) {
			chunk := map[string]any{
				"choices": []any{map[string]any{
					"delta":         delta,
					"finish_reason": finishReason,
				}},
			}
			if providerModel {
				if resp.Provider != "" {
					chunk["provider"] = resp.Provider
				}
				if resp.Model != "" {
					chunk["model"] = resp.Model
				}
			}
			if usage != nil {
				chunk["usage"] = usage
			}
			fmt.Fprintf(w, "data: %s\n\n", mustJSON(chunk))
			flusher.Flush()
		}
		if resp.Reasoning != "" {
			emit(map[string]any{"reasoning_content": resp.Reasoning}, nil, nil, true)
		}
		for i, chunk := range resp.Chunks {
			fr := any(nil)
			if i == len(resp.Chunks)-1 {
				fr = finish
			}
			emit(map[string]any{"content": chunk}, fr, nil, i == 0)
		}
		if len(resp.Chunks) == 0 && resp.Content != "" {
			emit(map[string]any{"content": resp.Content}, finish, nil, true)
		} else if len(resp.Chunks) == 0 && resp.Reasoning != "" {
			emit(map[string]any{}, finish, nil, false)
		}
		if resp.Usage != nil || resp.ReasoningTokens > 0 || resp.CostUSD > 0 {
			fmt.Fprintf(w, "data: %s\n\n", mustJSON(map[string]any{
				"choices": []any{},
				"usage":   usagePayload(resp),
			}))
			flusher.Flush()
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
		return
	}

	msg := map[string]any{"role": "assistant", "content": resp.Content}
	if resp.Reasoning != "" {
		msg["reasoning"] = resp.Reasoning
	}
	out := map[string]any{
		"choices": []any{map[string]any{
			"message":       msg,
			"finish_reason": finish,
		}},
	}
	if resp.Provider != "" {
		out["provider"] = resp.Provider
	}
	if resp.Model != "" {
		out["model"] = resp.Model
	}
	if resp.Usage != nil || resp.ReasoningTokens > 0 || resp.CostUSD > 0 {
		out["usage"] = usagePayload(resp)
	}
	_ = json.NewEncoder(w).Encode(out)
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return strings.TrimSpace(string(b))
}
