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
	MaxTokens            int     `json:"max_tokens,omitempty"`
	MaxCostUSD           float64 `json:"max_cost_usd,omitempty"`
	PromptTokens         int     `json:"prompt_tokens"`
	CompletionTokens     int     `json:"completion_tokens"`
	TotalTokens          int     `json:"total_tokens"`
	ReasoningTokens      int     `json:"reasoning_tokens"`
	CostUSD              float64 `json:"cost_usd"`
	Calls                int     `json:"calls"`
	Replayed             bool    `json:"replayed"`
	ReplayedCalls        int     `json:"replayed_calls"`
	ReplayedTokens       int     `json:"replayed_tokens"`
	ReplayedCostUSD      float64 `json:"replayed_cost_usd"`
	UsageEstimated       bool    `json:"usage_estimated"`
	CostReported         bool    `json:"cost_reported"`
	CostUnreportedCalls  int     `json:"cost_unreported_calls,omitempty"`
	CostCapUnenforceable bool    `json:"cost_cap_unenforceable,omitempty"`
}

// RunLimits is a thread-safe aggregate tracker for run-wide token/cost
// budgets across LLM calls (including concurrent workers). Replay-served
// calls are rolled into the totals and also tracked in the Replayed* subset
// so a replay's metrics report usage/cost explicitly instead of looking like
// an empty live run.
type RunLimits struct {
	mu                  sync.Mutex
	maxTokens           int
	maxCostUSD          float64
	prompt              int
	completion          int
	total               int
	reasoning           int
	cost                float64
	calls               int
	replayedCalls       int
	replayedTokens      int
	replayedCost        float64
	usageEstimated      bool
	costReported        bool
	costUnreportedCalls int
	warnedCost          bool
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

// Add records one live call's usage; calls adds the number of chat calls
// (default 1 when <=0). It returns a typed limit error if the cap is now
// exceeded.
func (l *RunLimits) Add(u Usage, calls int) error {
	return l.add(u, calls, false)
}

// AddReplay records one replay-served call's usage. It contributes to the
// aggregate totals (so run limits behave the same during replay) and to the
// Replayed* metrics subset.
func (l *RunLimits) AddReplay(u Usage, calls int) error {
	return l.add(u, calls, true)
}

func (l *RunLimits) add(u Usage, calls int, replayed bool) error {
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
	if cost < 0 {
		cost = 0
	}
	costReported := u.CostReported || cost > 0
	if costReported {
		l.costReported = true
	} else {
		l.costUnreportedCalls += calls
	}
	if cost > 0 {
		l.cost += cost
	}
	if u.Estimated {
		l.usageEstimated = true
	}
	l.calls += calls
	if replayed {
		l.replayedCalls += calls
		l.replayedTokens += total
		l.replayedCost += cost
	}
	if l.maxTokens > 0 && l.total > l.maxTokens {
		return &LimitExceededError{Kind: "tokens", Limit: float64(l.maxTokens), Observed: float64(l.total)}
	}
	if l.maxCostUSD > 0 && l.cost > l.maxCostUSD {
		return &LimitExceededError{Kind: "cost", Limit: l.maxCostUSD, Observed: l.cost}
	}
	return nil
}

// CostCapConfigured reports whether a cost cap is configured on this tracker.
func (l *RunLimits) CostCapConfigured() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.maxCostUSD > 0
}

// NoteCostUnreported marks the first warning about a configured cost cap
// receiving provider responses with no reported cost. Returns true exactly
// once per RunLimits so callers can emit a single visible WARN.
func (l *RunLimits) NoteCostUnreported() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.maxCostUSD <= 0 || l.warnedCost {
		return false
	}
	l.warnedCost = true
	return true
}

// Snapshot returns the current accumulated usage and limits.
func (l *RunLimits) Snapshot() RunLimitSnapshot {
	if l == nil {
		return RunLimitSnapshot{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return RunLimitSnapshot{
		MaxTokens:            l.maxTokens,
		MaxCostUSD:           l.maxCostUSD,
		PromptTokens:         l.prompt,
		CompletionTokens:     l.completion,
		TotalTokens:          l.total,
		ReasoningTokens:      l.reasoning,
		CostUSD:              l.cost,
		Calls:                l.calls,
		Replayed:             l.replayedCalls > 0,
		ReplayedCalls:        l.replayedCalls,
		ReplayedTokens:       l.replayedTokens,
		ReplayedCostUSD:      l.replayedCost,
		UsageEstimated:       l.usageEstimated,
		CostReported:         l.costReported,
		CostUnreportedCalls:  l.costUnreportedCalls,
		CostCapUnenforceable: l.maxCostUSD > 0 && l.calls > 0 && !l.costReported,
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
