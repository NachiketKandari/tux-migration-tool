package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
)

// ErrLimitExceeded is the sentinel wrapped by LimitExceededError; use
// errors.Is(err, llm.ErrLimitExceeded).
var ErrLimitExceeded = errors.New("llm: run limit exceeded")

// LimitExceededError reports which run budget was crossed.
type LimitExceededError struct {
	Kind     string
	Limit    float64
	Observed float64
}

func (e *LimitExceededError) Error() string {
	if e.Kind == "tokens" {
		return fmt.Sprintf("llm: run token limit exceeded: %d > %d", int64(e.Observed), int64(e.Limit))
	}
	return fmt.Sprintf("llm: run cost limit exceeded: $%.6f > $%.6f", e.Observed, e.Limit)
}

func (e *LimitExceededError) Unwrap() error { return ErrLimitExceeded }

// RunLimitSnapshot is a point-in-time view of accumulated run usage and
// configured limits (also the JSON shape written by WriteMetrics).
type RunLimitSnapshot struct {
	MaxTokens        int     `json:"max_tokens,omitempty"`
	MaxCostUSD       float64 `json:"max_cost_usd,omitempty"`
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	TotalTokens      int     `json:"total_tokens"`
	ReasoningTokens  int     `json:"reasoning_tokens"`
	CostUSD          float64 `json:"cost_usd"`
	Calls            int     `json:"calls"`
}

// RunLimits is a thread-safe aggregate tracker for run-wide token/cost
// budgets across LLM calls (including concurrent workers).
type RunLimits struct {
	mu         sync.Mutex
	maxTokens  int
	maxCostUSD float64
	prompt     int
	completion int
	total      int
	reasoning  int
	cost       float64
	calls      int
}

// NewRunLimits creates a tracker. Zero/negative limits are unlimited.
func NewRunLimits(maxTokens int, maxCostUSD float64) *RunLimits {
	return &RunLimits{maxTokens: maxTokens, maxCostUSD: maxCostUSD}
}

// Check returns an explicit limit error when the accumulated usage has
// already reached/exceeded a configured cap (call before starting an LLM
// call). It never mutates state.
func (l *RunLimits) Check() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.maxTokens > 0 && l.total >= l.maxTokens {
		return &LimitExceededError{Kind: "tokens", Limit: float64(l.maxTokens), Observed: float64(l.total)}
	}
	if l.maxCostUSD > 0 && l.cost >= l.maxCostUSD {
		return &LimitExceededError{Kind: "cost", Limit: l.maxCostUSD, Observed: l.cost}
	}
	return nil
}

// Add records one call's usage; calls adds the number of chat calls (default
// 1 when <=0). It returns a typed limit error if the cap is now exceeded.
func (l *RunLimits) Add(u Usage, calls int) error {
	if l == nil {
		return nil
	}
	if calls <= 0 {
		calls = 1
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prompt += u.PromptTokens
	l.completion += u.CompletionTokens
	total := u.TotalTokens
	if total == 0 {
		total = u.PromptTokens + u.CompletionTokens
	}
	l.total += total
	l.reasoning += u.ReasoningTokens
	cost := u.CostUSD
	if cost > 0 {
		l.cost += cost
	}
	l.calls += calls
	if l.maxTokens > 0 && l.total > l.maxTokens {
		return &LimitExceededError{Kind: "tokens", Limit: float64(l.maxTokens), Observed: float64(l.total)}
	}
	if l.maxCostUSD > 0 && l.cost > l.maxCostUSD {
		return &LimitExceededError{Kind: "cost", Limit: l.maxCostUSD, Observed: l.cost}
	}
	return nil
}

// Snapshot returns the current accumulated usage and limits.
func (l *RunLimits) Snapshot() RunLimitSnapshot {
	if l == nil {
		return RunLimitSnapshot{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return RunLimitSnapshot{
		MaxTokens:        l.maxTokens,
		MaxCostUSD:       l.maxCostUSD,
		PromptTokens:     l.prompt,
		CompletionTokens: l.completion,
		TotalTokens:      l.total,
		ReasoningTokens:  l.reasoning,
		CostUSD:          l.cost,
		Calls:            l.calls,
	}
}

// Metrics is an alias of Snapshot for integration metric exports.
func (l *RunLimits) Metrics() RunLimitSnapshot { return l.Snapshot() }

// WriteMetrics writes the snapshot JSON to path (created/truncated atomically
// enough for a metrics artifact).
func (l *RunLimits) WriteMetrics(path string) error {
	snap := l.Snapshot()
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o644)
}
