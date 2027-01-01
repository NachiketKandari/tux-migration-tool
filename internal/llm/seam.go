package llm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"tux-migration-tool/internal/audit"
	"tux-migration-tool/internal/budget"
	"tux-migration-tool/internal/config"
	"tux-migration-tool/internal/telemetry"
)

const (
	maxArchivedReasoning = 32 << 10
	maxArchivedRaw       = 64 << 10
	continuationPrompt   = "Continue exactly where the previous response stopped. Output only the remaining text with no repetition, preamble, or markdown fencing restart."
)

// SeamInput describes one bounded-retry LLM seam call. RunSeam owns the
// skeleton every LLM seam shares (attempt clamping, budget ceilings, the
// chat call, exchange archiving, gate-feedback accumulation, the retry
// loop); the caller owns its per-seam policy: message assembly, payload
// extraction, gates, and the error posture (AbortOnChatError).
type SeamInput struct {
	// Unit, Kind, Name identify the call in the audit trail; Template and
	// LLM are optional plan-backed extras. Attempt, Prompt, Response,
	// Errors, and Outcome are owned by the runner.
	Unit     string
	Kind     string
	Name     string
	Template string
	LLM      bool

	// File overrides the audit artifact name per attempt; nil keeps the
	// default "<kind>-<name>-attempt<n>.json" convention.
	File func(attempt int) string

	// Audit archives every attempt when set; nil skips archiving.
	Audit *audit.Recorder

	Client      Client
	Budget      budget.Budget
	MaxRetries  int     // additional attempts beyond the first
	Temperature float64 // legacy pass-through; 0 inherits the endpoint default

	// TemperaturePtr expresses an explicit temperature including 0. When
	// non-nil it wins over Temperature and marks TemperatureSet on the
	// request.
	TemperaturePtr *float64

	// Extended per-request options (additive; nil preserves legacy shape).
	Reasoning         *config.ReasoningOptions
	ReasoningFallback *config.ReasoningOptions
	Provider          *config.ProviderOptions
	Seed              *int
	TopP              *float64
	Extra             map[string]any

	// MaxAttemptDuration bounds each individual chat call when > 0.
	MaxAttemptDuration time.Duration

	// Bounded continuation: when a length-truncated response has non-empty
	// content, issue up to MaxContinuations continuation turns and merge the
	// exact remainder with duplicate-tail trimming. Disabled by default.
	AllowContinuation bool
	MaxContinuations  int

	// Replay mode: when Replay (or ReplayDir) is set, calls are served from
	// recorded audit exchanges keyed by prompt/options hashes instead of the
	// live client. Strict default: a miss is an explicit error. Set
	// AllowReplayMiss to permit falling back to Client.
	Replay          *ReplayStore
	ReplayDir       string
	ReplayStrict    bool
	AllowReplayMiss bool

	// RunLimits enforces aggregate token/cost caps; exceeding returns an
	// explicit error immediately (no retry).
	RunLimits *RunLimits

	// MaxTokens overrides the endpoint's per-request output cap when > 0
	// (0 = endpoint default). Thinking-mode models spend part of the cap on
	// reasoning that never reaches content, so seams that need code room
	// raise it; the Budget.CheckOutput ceiling on the extracted content is
	// unaffected.
	MaxTokens int

	// Prompt builds this attempt's messages. prev is the prior attempt's
	// gated payload ("" on the first attempt, and after chat/over-cap
	// failures where there is nothing to patch); repair-mode callers send
	// it back as an assistant turn. notes carries the accumulated
	// rejection notes from earlier attempts (empty on the first). The
	// first return value is the prompt text archived in the audit trail.
	Prompt func(prev string, notes []string) (archived string, messages []Message)

	// Repair records the caller's retry methodology in the audit trail:
	// true = rejected attempts ride back as an assistant turn and the
	// model patches its own output; false = the model regenerates from
	// the original prompt. RunSeam does not enforce the strategy (Prompt
	// owns message assembly) — the flag exists so tuxconv retrystats can
	// compare A/B audit folders.
	Repair bool

	// Extract turns the raw response content into the seam payload (fence
	// stripping, JSON selection); nil = identity.
	Extract func(content string) string

	// Gate validates the extracted payload; the returned strings are the
	// rejection reasons archived and accumulated into notes for the next
	// attempt. nil = any in-budget response is accepted.
	Gate func(payload string) []string

	// Rejected, when set, receives the extracted payload of every gated
	// attempt. Callers use it as a visible fallback artifact when all
	// attempts fail (a rejected body kept in comments beats an empty
	// method); on success the last call is moot. Never called for chat
	// errors or over-cap responses (no payload exists).
	Rejected func(payload string)

	// AbortOnChatError returns the chat error immediately (after archiving)
	// instead of feeding it back and retrying. Transport failures usually
	// mean the endpoint is down, so seams that cannot make progress abort;
	// advisory seams (convert controllers, discover naming) retry.
	AbortOnChatError bool
}

// Ptr returns a pointer to v (helper for explicit zero temperature / top_p).
func Ptr[T any](v T) *T { return &v }

type seamCall struct {
	resp     Response
	prompt   string
	req      ChatRequest
	archived string // text used for PromptSHA256
	elapsed  time.Duration
	origin   string
}

// RunSeam executes one bounded-retry LLM seam call. It returns the accepted
// payload (Extract applied to the raw response), the number of chat calls
// made, the accumulated rejection notes, and the failure error when every
// attempt was rejected or a caller-policy abort fired.
func RunSeam(ctx context.Context, in SeamInput) (payload string, calls int, notes []string, err error) {
	maxAttempts := in.MaxRetries + 1
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	extract := in.Extract
	if extract == nil {
		extract = func(content string) string { return content }
	}
	replay := in.Replay
	if replay == nil && in.ReplayDir != "" {
		var lerr error
		replay, lerr = LoadReplayDir(in.ReplayDir)
		if lerr != nil {
			return "", 0, nil, lerr
		}
	}

	makeReq := func(messages []Message, maxTokens int, reasoning *config.ReasoningOptions) ChatRequest {
		req := ChatRequest{
			Model:     "",
			Messages:  messages,
			MaxTokens: maxTokens,
			Reasoning: reasoning,
			Provider:  in.Provider,
			Seed:      in.Seed,
			TopP:      in.TopP,
			Extra:     in.Extra,
		}
		if in.TemperaturePtr != nil {
			t := *in.TemperaturePtr
			req.Temperature = t
			req.TemperaturePtr = &t
			req.TemperatureSet = true
		} else if in.Temperature != 0 {
			req.Temperature = in.Temperature
			req.TemperatureSet = true
		}
		return req
	}

	recordCall := func(attempt int, c seamCall, errs []string, continuation bool, contIndex int) {
		if in.Audit == nil {
			return
		}
		resp := c.resp
		e := audit.Exchange{
			Unit: in.Unit, Kind: in.Kind, Name: in.Name, Attempt: attempt,
			Template: in.Template, LLM: in.LLM, RetryRepair: in.Repair,
			Prompt: c.prompt, Response: resp.Content, Errors: errs, Outcome: "ok",
			FinishReason:    resp.FinishReason,
			Provider:        resp.Provider,
			RequestedModel:  c.req.Model,
			ServedModel:     resp.Model,
			RequestOptions:  RequestOptionsMap(c.req),
			HTTPStatus:      resp.HTTPStatus,
			ReasoningTokens: resp.Usage.ReasoningTokens,
			ReasoningChars:  utf8.RuneCountInString(resp.Reasoning),
			PromptSHA256:    HashPrompt(c.archived),
			OptionsSHA256:   HashOptions(RequestOptionsMap(c.req)),
			Continuation:    continuation,
			Origin:          c.origin,
		}
		if e.Origin == "" {
			e.Origin = "live"
		}
		if resp.Reasoning != "" {
			r := resp.Reasoning
			if len(r) > maxArchivedReasoning {
				r = truncateUTF8(r, maxArchivedReasoning)
			}
			e.Reasoning = r
		}
		if resp.RawResponse != "" {
			r := resp.RawResponse
			truncated := resp.RawResponseTruncated
			if len(r) > maxArchivedRaw {
				r = truncateUTF8(r, maxArchivedRaw)
				truncated = true
			}
			e.RawResponse = r
			e.RawResponseTruncated = truncated
		}
		cost := resp.CostUSD
		if cost == 0 {
			cost = resp.Usage.CostUSD
		}
		e.CostUSD = cost
		elapsed := resp.Elapsed
		if elapsed <= 0 {
			elapsed = c.elapsed
		}
		e.ElapsedMS = elapsed.Milliseconds()
		if resp.Usage.TotalTokens > 0 || resp.Usage.PromptTokens > 0 || resp.Usage.CompletionTokens > 0 || resp.Usage.ReasoningTokens > 0 {
			e.PromptTokens = resp.Usage.PromptTokens
			e.CompletionTokens = resp.Usage.CompletionTokens
			e.TotalTokens = resp.Usage.TotalTokens
			e.UsageEstimated = resp.Usage.Estimated
		}
		if len(errs) > 0 {
			e.Outcome = "failed"
		}
		e.File = seamFileName(in, attempt, continuation, contIndex)
		if _, werr := in.Audit.WriteExchange(e); werr != nil {
			telemetry.Log(ctx).Warn("audit exchange failed", "kind", in.Kind, "name", in.Name, "error", werr)
		}
	}

	// doCall executes one chat call, honoring replay and run limits.
	doCall := func(callCtx context.Context, req ChatRequest, archivedForHash string) (Response, error, bool, time.Duration) {
		start := time.Now()
		optsMap := RequestOptionsMap(req)
		promptSHA := HashPrompt(archivedForHash)
		optSHA := HashOptions(optsMap)
		if replay != nil {
			if resp, _, ok := replay.Lookup(promptSHA, optSHA); ok {
				calls++
				telemetry.Log(ctx).Info("llm replay hit",
					"kind", in.Kind, "name", in.Name, "prompt_sha256", promptSHA)
				return resp, nil, true, time.Since(start)
			}
			if !in.AllowReplayMiss {
				return Response{}, fmt.Errorf("%w: prompt=%s options=%s", ErrReplayMiss, promptSHA, optSHA), true, time.Since(start)
			}
		}
		if in.Client == nil {
			return Response{}, fmt.Errorf("llm: no client configured for seam %s/%s", in.Kind, in.Name), false, time.Since(start)
		}
		if lerr := in.RunLimits.Check(); lerr != nil {
			return Response{}, lerr, false, time.Since(start)
		}
		ctxAttempt := callCtx
		var cancel context.CancelFunc
		if in.MaxAttemptDuration > 0 {
			ctxAttempt, cancel = context.WithTimeout(callCtx, in.MaxAttemptDuration)
		}
		resp, cerr := in.Client.Chat(ctxAttempt, req)
		if cancel != nil {
			cancel()
		}
		calls++
		elapsed := time.Since(start)
		if cerr != nil {
			return resp, cerr, false, elapsed
		}
		if lerr := in.RunLimits.Add(resp.Usage, 1); lerr != nil {
			return resp, lerr, false, elapsed
		}
		return resp, nil, false, elapsed
	}

	var lastErr error
	// prev is the payload the previous attempt was gated on — the repair
	// context callers may send back as an assistant turn. Cleared on
	// failures that produced no usable payload (chat error, over-cap).
	var prev string
	currentReasoning := in.Reasoning
	for attempt := 0; attempt < maxAttempts; attempt++ {
		archived, messages := in.Prompt(prev, notes)
		// The archived prompt is the base prompt; retry turns (the feedback
		// notes, and the prior payload in repair mode) are real input too —
		// count them so the ceiling reflects what the model actually sees.
		counted := archived
		if len(messages) > 2 {
			for _, m := range messages[2:] {
				counted += "\n" + m.Content
			}
		}
		inputTokens := in.Budget.Count(counted)
		telemetry.Log(ctx).Info("llm attempt",
			"name", in.Name, "attempt", attempt+1, "max", maxAttempts, "prompt_tokens_est", inputTokens)
		if in.Budget.MaxPromptTokens > 0 {
			if berr := in.Budget.CheckInput(counted); berr != nil {
				return "", calls, notes, berr
			}
		}
		// The output ceiling for this attempt: the dynamic policy derives it
		// from the model context minus the measured input (clamped by the
		// provider's completion cap); the static policy returns
		// MaxOutputTokens (0 = no ceiling). A room the reserve collapsed to
		// near zero means the prompt over-consumed the context — loud, not
		// a one-token generation.
		cap := in.Budget.OutputCeiling(inputTokens)
		if in.Budget.Dynamic() && cap < 256 {
			return "", calls, notes, fmt.Errorf("budget: prompt of ~%d tokens leaves only %d tokens of output room against the %d-token context — shrink the prompt, raise the context, or lower the reserve",
				inputTokens, cap, in.Budget.ModelContextTokens)
		}
		maxTokens := in.MaxTokens // the seam's explicit override wins (thinking-mode room)
		if maxTokens == 0 && in.Budget.Dynamic() {
			maxTokens = cap
		}
		req := makeReq(messages, maxTokens, currentReasoning)
		resp, cerr, replayHit, callElapsed := doCall(ctx, req, archived)
		origin := "live"
		if replayHit {
			origin = "replay"
		}
		if cerr != nil {
			status := resp.HTTPStatus
			if status == 0 {
				status = HTTPStatusOf(cerr)
			}
			resp.HTTPStatus = status
			c := seamCall{resp: resp, prompt: archived, req: req, archived: archived, elapsed: callElapsed, origin: origin}
			recordCall(attempt, c, []string{cerr.Error()}, false, 0)
			if errors.Is(cerr, ErrReplayMiss) || errors.Is(cerr, ErrLimitExceeded) {
				return "", calls, notes, cerr
			}
			lastErr = cerr
			telemetry.Log(ctx).Warn("llm call failed",
				"name", in.Name, "attempt", attempt+1, "max", maxAttempts, "error", cerr.Error())
			prev = "" // no payload to patch
			if in.AbortOnChatError {
				return "", calls, notes, fmt.Errorf("llm chat: %w", cerr)
			}
			notes = append(notes, cerr.Error())
			continue
		}

		// Truncation handling: finish_reason "length" is a hard rejection
		// unless a bounded continuation recovers a complete response.
		if resp.FinishReason == "length" {
			baseCall := seamCall{resp: resp, prompt: archived, req: req, archived: archived, elapsed: callElapsed, origin: origin}
			if strings.TrimSpace(resp.Content) == "" {
				note := "response truncated (finish_reason length) — reasoning_exhausted: the token budget was consumed before any content was emitted"
				if in.ReasoningFallback != nil {
					currentReasoning = in.ReasoningFallback
					note += "; retrying with fallback reasoning options"
				}
				lastErr = errors.New(note)
				telemetry.Log(ctx).Warn("llm response truncated with empty content",
					"kind", in.Kind, "name", in.Name, "finish_reason", resp.FinishReason,
					"reasoning_tokens", resp.Usage.ReasoningTokens)
				recordCall(attempt, baseCall, []string{note}, false, 0)
				prev = ""
				notes = append(notes, note)
				continue
			}
			if in.AllowContinuation && in.MaxContinuations > 0 {
				merged := resp.Content
				finalResp := resp
				var conts []seamCall
				contIndex := 0
				var contErr error
				for finalResp.FinishReason == "length" && contIndex < in.MaxContinuations {
					contIndex++
					contMsgs := make([]Message, 0, len(messages)+2)
					contMsgs = append(contMsgs, messages...)
					contMsgs = append(contMsgs,
						Message{Role: "assistant", Content: merged},
						Message{Role: "user", Content: continuationPrompt},
					)
					contArchived := archived + fmt.Sprintf("\n\n[continuation %d] %s", contIndex, continuationPrompt)
					contReq := makeReq(contMsgs, maxTokens, currentReasoning)
					contResp, cerr2, replayHit2, contElapsed := doCall(ctx, contReq, contArchived)
					contOrigin := "live"
					if replayHit2 {
						contOrigin = "replay"
					}
					cc := seamCall{resp: contResp, prompt: contArchived, req: contReq, archived: contArchived, elapsed: contElapsed, origin: contOrigin}
					if cerr2 != nil {
						status := contResp.HTTPStatus
						if status == 0 {
							status = HTTPStatusOf(cerr2)
						}
						contResp.HTTPStatus = status
						cc.resp = contResp
						cc.resp.FinishReason = "error"
						conts = append(conts, cc)
						contErr = cerr2
						finalResp = contResp
						finalResp.FinishReason = "error"
						break
					}
					merged = mergeContinuation(merged, contResp.Content)
					finalResp = contResp
					conts = append(conts, cc)
				}
				if contErr != nil {
					errs := []string{contErr.Error()}
					recordCall(attempt, baseCall, errs, false, 0)
					for i, cc := range conts {
						recordCall(attempt, cc, errs, true, i+1)
					}
					if errors.Is(contErr, ErrReplayMiss) || errors.Is(contErr, ErrLimitExceeded) {
						return "", calls, notes, contErr
					}
					lastErr = contErr
					prev = ""
					notes = append(notes, contErr.Error())
					if in.AbortOnChatError {
						return "", calls, notes, fmt.Errorf("llm chat: %w", contErr)
					}
					continue
				}
				if finalResp.FinishReason == "length" {
					note := "response truncated (finish_reason length) — continuation cap reached without a complete response"
					lastErr = errors.New(note)
					recordCall(attempt, baseCall, []string{note}, false, 0)
					for i, cc := range conts {
						recordCall(attempt, cc, nil, true, i+1)
					}
					prev = ""
					notes = append(notes, note)
					continue
				}
				// Merge usage/cost/reasoning into the accepted response.
				accepted := resp
				accepted.Content = merged
				accepted.FinishReason = finalResp.FinishReason
				accepted.Provider = firstNonEmpty(finalResp.Provider, resp.Provider)
				accepted.Model = firstNonEmpty(finalResp.Model, resp.Model)
				accepted.Reasoning = resp.Reasoning
				accepted.CostUSD = resp.CostUSD
				if len(conts) > 0 {
					accepted.Reasoning += finalResp.Reasoning
					accepted.CostUSD += finalResp.CostUSD
				}
				if cap > 0 {
					if berr := in.Budget.CheckOutputCap(merged, cap); berr != nil {
						lastErr = berr
						telemetry.Log(ctx).Warn("llm output over cap",
							"name", in.Name, "attempt", attempt+1, "max", maxAttempts, "error", berr.Error())
						recordCall(attempt, baseCall, []string{berr.Error()}, false, 0)
						for i, cc := range conts {
							recordCall(attempt, cc, nil, true, i+1)
						}
						prev = ""
						notes = append(notes, "output over budget: "+berr.Error())
						continue
					}
				}
				payload = extract(merged)
				var gateErrs []string
				if in.Gate != nil {
					gateErrs = in.Gate(payload)
				}
				if len(gateErrs) > 0 {
					if in.Rejected != nil {
						in.Rejected(payload)
					}
					lastErr = errors.New(strings.Join(gateErrs, "; "))
					telemetry.Log(ctx).Warn("llm attempt rejected — retrying",
						"name", in.Name, "attempt", attempt+1, "max", maxAttempts,
						"errors", len(gateErrs), "first", firstErrSummary(gateErrs))
					recordCall(attempt, baseCall, gateErrs, false, 0)
					for i, cc := range conts {
						recordCall(attempt, cc, nil, true, i+1)
					}
					prev = payload
					notes = append(notes, gateErrs...)
					continue
				}
				baseCall.resp = accepted
				recordCall(attempt, baseCall, nil, false, 0)
				for i, cc := range conts {
					recordCall(attempt, cc, nil, true, i+1)
				}
				return payload, calls, notes, nil
			}
			note := "response truncated (finish_reason length) — the payload may be incomplete"
			lastErr = errors.New(note)
			telemetry.Log(ctx).Warn("llm response truncated", "kind", in.Kind, "name", in.Name,
				"finish_reason", resp.FinishReason, "total_tokens", resp.Usage.TotalTokens)
			recordCall(attempt, baseCall, []string{note}, false, 0)
			prev = ""
			notes = append(notes, note)
			continue
		}
		// Truncation signal for non-length finish reasons: keep the legacy
		// advisory note (the archived Exchange carries finish_reason).
		if resp.FinishReason != "" && resp.FinishReason != "stop" {
			telemetry.Log(ctx).Warn("llm response truncated", "kind", in.Kind, "name", in.Name,
				"finish_reason", resp.FinishReason, "total_tokens", resp.Usage.TotalTokens)
			notes = append(notes, "response truncated (finish_reason "+resp.FinishReason+") — the payload may be incomplete")
		}
		baseCall := seamCall{resp: resp, prompt: archived, req: req, archived: archived, elapsed: callElapsed, origin: origin}
		if cap > 0 {
			if berr := in.Budget.CheckOutputCap(resp.Content, cap); berr != nil {
				lastErr = berr
				telemetry.Log(ctx).Warn("llm output over cap",
					"name", in.Name, "attempt", attempt+1, "max", maxAttempts, "error", berr.Error())
				recordCall(attempt, baseCall, []string{berr.Error()}, false, 0)
				prev = "" // over-cap content is not a repair base
				notes = append(notes, "output over budget: "+berr.Error())
				continue
			}
		}
		payload = extract(resp.Content)
		var gateErrs []string
		if in.Gate != nil {
			gateErrs = in.Gate(payload)
		}
		if len(gateErrs) > 0 {
			if in.Rejected != nil {
				in.Rejected(payload)
			}
			lastErr = errors.New(strings.Join(gateErrs, "; "))
			telemetry.Log(ctx).Warn("llm attempt rejected — retrying",
				"name", in.Name, "attempt", attempt+1, "max", maxAttempts,
				"errors", len(gateErrs), "first", firstErrSummary(gateErrs))
			recordCall(attempt, baseCall, gateErrs, false, 0)
			prev = payload // the repair base for the next attempt
			notes = append(notes, gateErrs...)
			continue
		}
		recordCall(attempt, baseCall, nil, false, 0)
		return payload, calls, notes, nil
	}
	if lastErr == nil {
		lastErr = errors.New("all attempts rejected")
	}
	return "", calls, notes, lastErr
}

func seamFileName(in SeamInput, attempt int, continuation bool, contIndex int) string {
	if in.File != nil {
		name := in.File(attempt)
		if continuation {
			base := strings.TrimSuffix(name, ".json")
			name = fmt.Sprintf("%s-cont%d.json", base, contIndex)
		}
		return sanitizeName(name)
	}
	if continuation {
		return sanitizeName(fmt.Sprintf("%s-%s-attempt%d-cont%d.json", in.Kind, in.Name, attempt, contIndex))
	}
	return ""
}

func sanitizeName(name string) string {
	return strings.NewReplacer("/", "_", "\\", "_", " ", "_").Replace(name)
}

func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return strings.ToValidUTF8(s[:max], "")
}

// mergeContinuation concatenates addition onto base, trimming any exact
// duplicate overlap between the base suffix and addition prefix.
func mergeContinuation(base, addition string) string {
	if addition == "" {
		return base
	}
	if base == "" {
		return addition
	}
	overlap := suffixPrefixOverlap(base, addition)
	return base + addition[overlap:]
}

// suffixPrefixOverlap returns the largest k such that base ends with
// addition[:k] (k <= min(len(base), len(addition))), via KMP in O(n).
func suffixPrefixOverlap(base, addition string) int {
	maxK := len(base)
	if len(addition) < maxK {
		maxK = len(addition)
	}
	if maxK == 0 {
		return 0
	}
	// Prefix function for addition.
	pi := make([]int, len(addition))
	for i := 1; i < len(addition); i++ {
		j := pi[i-1]
		for j > 0 && addition[i] != addition[j] {
			j = pi[j-1]
		}
		if addition[i] == addition[j] {
			j++
		}
		pi[i] = j
	}
	q := 0
	tail := base[len(base)-maxK:]
	for i := 0; i < len(tail); i++ {
		for q > 0 && addition[q] != tail[i] {
			q = pi[q-1]
		}
		if addition[q] == tail[i] {
			q++
		}
		if q == len(addition) {
			// Full pattern matched; reset only if more text follows.
			if i < len(tail)-1 {
				q = pi[q-1]
			}
		}
	}
	if q > maxK {
		q = maxK
	}
	return q
}

// firstErrSummary keeps the rejection log line readable: the first gate
// error, truncated — the full list lives in the audit exchange and the
// next attempt's notes.
func firstErrSummary(errs []string) string {
	s := strings.Join(errs, "; ")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}
