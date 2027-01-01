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

	// Model, Profile and the Endpoint* defaults carry the resolved profile
	// request defaults into the seam. They populate requested_model/options
	// provenance and keep replay keys stable even when replay serves a call
	// offline with no live Client configured.
	Model               string
	Profile             string
	EndpointMaxTokens   int
	EndpointTemperature *float64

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
	resp    Response
	prompt  string
	req     ChatRequest
	elapsed time.Duration
	origin  string
}

type endpointInfoProvider interface {
	EndpointInfo() Endpoint
}

func endpointOf(c Client) (Endpoint, bool) {
	if c == nil {
		return Endpoint{}, false
	}
	if p, ok := c.(endpointInfoProvider); ok {
		return p.EndpointInfo(), true
	}
	return Endpoint{}, false
}

// normalizeResponseUsage keeps the cost/reporting flags consistent across
// clients (including test doubles) before limits/audit/replay see a response.
func normalizeResponseUsage(resp Response) Response {
	if resp.Usage.CostUSD == 0 && resp.CostUSD > 0 {
		resp.Usage.CostUSD = resp.CostUSD
	}
	if resp.CostUSD == 0 && resp.Usage.CostUSD > 0 {
		resp.CostUSD = resp.Usage.CostUSD
	}
	if resp.CostReported || resp.Usage.CostReported || resp.CostUSD > 0 || resp.Usage.CostUSD > 0 {
		resp.CostReported = true
		resp.Usage.CostReported = true
	}
	if resp.Usage.Provider == "" {
		resp.Usage.Provider = resp.Provider
	}
	if resp.ProviderReported {
		resp.Usage.ProviderReported = true
	}
	if resp.Usage.ServedModel == "" {
		resp.Usage.ServedModel = resp.Model
	}
	if resp.ModelReported {
		resp.Usage.ServedModelReported = true
	}
	if resp.Usage.TotalTokens == 0 && (resp.Usage.PromptTokens > 0 || resp.Usage.CompletionTokens > 0) {
		resp.Usage.TotalTokens = resp.Usage.PromptTokens + resp.Usage.CompletionTokens
	}
	return resp
}

func responseCost(r Response) float64 {
	if r.CostUSD != 0 {
		return r.CostUSD
	}
	return r.Usage.CostUSD
}

func responseTotalTokens(r Response) int {
	if r.Usage.TotalTokens > 0 {
		return r.Usage.TotalTokens
	}
	return r.Usage.PromptTokens + r.Usage.CompletionTokens
}

// aggregateContinuationUsage folds every continuation call's usage,
// cost and reasoning into the base response exactly once so the accepted
// exchange (and audit stats) report the whole logical response without
// double counting the per-call continuation artifacts.
func aggregateContinuationUsage(base Response, conts []seamCall) Response {
	if len(conts) == 0 {
		return base
	}
	out := base
	u := base.Usage
	prompt := u.PromptTokens
	completion := u.CompletionTokens
	total := responseTotalTokens(base)
	reasoningTokens := u.ReasoningTokens
	cost := responseCost(base)
	costReported := base.CostReported || base.Usage.CostReported || cost > 0
	estimated := base.Usage.Estimated
	reasoning := base.Reasoning
	for _, cc := range conts {
		r := cc.resp
		prompt += r.Usage.PromptTokens
		completion += r.Usage.CompletionTokens
		total += responseTotalTokens(r)
		reasoningTokens += r.Usage.ReasoningTokens
		estimated = estimated || r.Usage.Estimated
		c := responseCost(r)
		cost += c
		if r.CostReported || r.Usage.CostReported || c > 0 {
			costReported = true
		}
		reasoning += r.Reasoning
	}
	u.PromptTokens = prompt
	u.CompletionTokens = completion
	u.TotalTokens = total
	u.ReasoningTokens = reasoningTokens
	u.CostUSD = cost
	u.CostReported = costReported
	u.Estimated = estimated
	out.Usage = u
	out.CostUSD = cost
	out.CostReported = costReported
	out.Reasoning = reasoning
	return out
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
	ep, hasEp := endpointOf(in.Client)

	makeReq := func(messages []Message, maxTokens int, reasoning *config.ReasoningOptions) ChatRequest {
		model := in.Model
		if model == "" {
			model = ep.Model
		}
		profile := in.Profile
		if profile == "" {
			profile = ep.ProfileName
		}
		req := ChatRequest{
			Model:     model,
			Profile:   profile,
			Messages:  messages,
			MaxTokens: maxTokens,
			Reasoning: reasoning,
			Provider:  in.Provider,
			Seed:      in.Seed,
			TopP:      in.TopP,
			Extra:     in.Extra,
		}
		var temp float64
		switch {
		case in.TemperaturePtr != nil:
			temp = *in.TemperaturePtr
		case in.Temperature != 0:
			temp = in.Temperature
		case in.EndpointTemperature != nil:
			temp = *in.EndpointTemperature
		case hasEp:
			temp = ep.Temperature
		}
		t := temp
		req.Temperature = t
		req.TemperaturePtr = &t
		req.TemperatureSet = true
		if req.MaxTokens == 0 {
			switch {
			case in.EndpointMaxTokens > 0:
				req.MaxTokens = in.EndpointMaxTokens
			case hasEp && ep.MaxTokens > 0:
				req.MaxTokens = ep.MaxTokens
			}
		}
		if req.Reasoning == nil && hasEp {
			req.Reasoning = ep.Reasoning
		}
		if req.Provider == nil && hasEp {
			req.Provider = ep.Provider
		}
		if req.Seed == nil && hasEp {
			req.Seed = ep.Seed
		}
		if req.TopP == nil && hasEp {
			req.TopP = ep.TopP
		}
		if len(req.Extra) == 0 && hasEp {
			req.Extra = ep.Extra
		}
		return req
	}

	recordCall := func(attempt int, c seamCall, errs []string, continuation bool, contIndex int) {
		if in.Audit == nil {
			return
		}
		resp := c.resp
		optsMap := RequestOptionsMap(c.req)
		cost := resp.CostUSD
		if cost == 0 {
			cost = resp.Usage.CostUSD
		}
		costReported := resp.CostReported || resp.Usage.CostReported || cost > 0
		e := audit.Exchange{
			Unit: in.Unit, Kind: in.Kind, Name: in.Name, Attempt: attempt,
			Template: in.Template, LLM: in.LLM, RetryRepair: in.Repair,
			Prompt: c.prompt, Response: resp.Content, Errors: errs, Outcome: "ok",
			FinishReason:        resp.FinishReason,
			Provider:            resp.Provider,
			ProviderReported:    resp.ProviderReported,
			RequestedModel:      c.req.Model,
			ServedModel:         resp.Model,
			ServedModelReported: resp.ModelReported,
			RequestOptions:      optsMap,
			HTTPStatus:          resp.HTTPStatus,
			ReasoningTokens:     resp.Usage.ReasoningTokens,
			ReasoningChars:      utf8.RuneCountInString(resp.Reasoning),
			PromptSHA256:        HashMessages(c.req.Messages),
			OptionsSHA256:       HashOptions(optsMap),
			Continuation:        continuation,
			Origin:              c.origin,
		}
		if e.Origin == "" {
			e.Origin = "none"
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
		e.CostUSD = cost
		e.CostReported = costReported
		elapsed := resp.Elapsed
		if elapsed <= 0 {
			elapsed = c.elapsed
		}
		e.ElapsedMS = elapsed.Milliseconds()
		if resp.Usage.TotalTokens > 0 || resp.Usage.PromptTokens > 0 || resp.Usage.CompletionTokens > 0 || resp.Usage.ReasoningTokens > 0 || resp.Usage.Estimated {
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

	replaySeq := map[string]int{}
	// doCall executes one chat call, honoring replay and run limits. The
	// returned origin is honest: live only after an actual Client.Chat call,
	// replay on a store hit, replay_miss on a strict miss, none when no call
	// was made (missing client / pre-exceeded limit).
	doCall := func(callCtx context.Context, req ChatRequest) (Response, error, string, time.Duration) {
		start := time.Now()
		optsMap := RequestOptionsMap(req)
		promptSHA := HashMessages(req.Messages)
		optSHA := HashOptions(optsMap)
		if replay != nil {
			key := ReplayKey(promptSHA, optSHA)
			seq := replaySeq[key]
			if resp, _, ok := replay.LookupAt(promptSHA, optSHA, seq); ok {
				replaySeq[key] = seq + 1
				calls++
				resp = normalizeResponseUsage(resp)
				if lerr := in.RunLimits.AddReplay(resp.Usage, 1); lerr != nil {
					return resp, lerr, "replay", time.Since(start)
				}
				telemetry.Log(ctx).Info("llm replay hit",
					"kind", in.Kind, "name", in.Name, "prompt_sha256", promptSHA, "options_sha256", optSHA)
				return resp, nil, "replay", time.Since(start)
			}
			if !in.AllowReplayMiss {
				return Response{}, fmt.Errorf("%w: prompt=%s options=%s", ErrReplayMiss, promptSHA, optSHA), "replay_miss", time.Since(start)
			}
		}
		if in.Client == nil {
			return Response{}, fmt.Errorf("llm: no client configured for seam %s/%s", in.Kind, in.Name), "none", time.Since(start)
		}
		if lerr := in.RunLimits.Check(); lerr != nil {
			return Response{}, lerr, "none", time.Since(start)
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
			return resp, cerr, "live", elapsed
		}
		resp = normalizeResponseUsage(resp)
		if in.RunLimits != nil && in.RunLimits.CostCapConfigured() && !resp.Usage.CostReported && resp.CostUSD == 0 {
			if in.RunLimits.NoteCostUnreported() {
				telemetry.Log(ctx).Warn("llm: maxRunCostUSD configured but provider reported no cost — the cost cap cannot trigger",
					"kind", in.Kind, "name", in.Name)
			}
		}
		if lerr := in.RunLimits.Add(resp.Usage, 1); lerr != nil {
			return resp, lerr, "live", elapsed
		}
		return resp, nil, "live", elapsed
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
		resp, cerr, origin, callElapsed := doCall(ctx, req)
		if cerr != nil {
			status := resp.HTTPStatus
			if status == 0 {
				status = HTTPStatusOf(cerr)
			}
			resp.HTTPStatus = status
			c := seamCall{resp: resp, prompt: archived, req: req, elapsed: callElapsed, origin: origin}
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
			baseCall := seamCall{resp: resp, prompt: archived, req: req, elapsed: callElapsed, origin: origin}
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
					contResp, cerr2, contOrigin, contElapsed := doCall(ctx, contReq)
					cc := seamCall{resp: contResp, prompt: contArchived, req: contReq, elapsed: contElapsed, origin: contOrigin}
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
					baseCall.resp = aggregateContinuationUsage(baseCall.resp, conts)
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
					baseCall.resp = aggregateContinuationUsage(baseCall.resp, conts)
					recordCall(attempt, baseCall, []string{note}, false, 0)
					for i, cc := range conts {
						recordCall(attempt, cc, nil, true, i+1)
					}
					prev = ""
					notes = append(notes, note)
					continue
				}
				// Merge content/usage/cost/reasoning from the base and every
				// continuation call into the accepted response exactly once.
				accepted := aggregateContinuationUsage(resp, conts)
				accepted.Content = merged
				accepted.FinishReason = finalResp.FinishReason
				if finalResp.Provider != "" {
					accepted.Provider = finalResp.Provider
					accepted.ProviderReported = finalResp.ProviderReported || resp.ProviderReported
				} else {
					accepted.Provider = resp.Provider
					accepted.ProviderReported = resp.ProviderReported
				}
				if finalResp.Model != "" {
					accepted.Model = finalResp.Model
					accepted.ModelReported = finalResp.ModelReported || resp.ModelReported
				} else {
					accepted.Model = resp.Model
					accepted.ModelReported = resp.ModelReported
				}
				accepted.Usage.Provider = accepted.Provider
				accepted.Usage.ProviderReported = accepted.ProviderReported
				accepted.Usage.ServedModel = accepted.Model
				accepted.Usage.ServedModelReported = accepted.ModelReported
				if cap > 0 {
					if berr := in.Budget.CheckOutputCap(merged, cap); berr != nil {
						lastErr = berr
						telemetry.Log(ctx).Warn("llm output over cap",
							"name", in.Name, "attempt", attempt+1, "max", maxAttempts, "error", berr.Error())
						baseCall.resp = aggregateContinuationUsage(baseCall.resp, conts)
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
					baseCall.resp = aggregateContinuationUsage(baseCall.resp, conts)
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
		baseCall := seamCall{resp: resp, prompt: archived, req: req, elapsed: callElapsed, origin: origin}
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
