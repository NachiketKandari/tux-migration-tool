package convert

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"tux-migration-tool/internal/budget"
	"tux-migration-tool/internal/config"
	"tux-migration-tool/internal/flow"
	"tux-migration-tool/internal/gen"
	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/llm"
	"tux-migration-tool/internal/plan"
)

// LLMRunSettings carries the resolved per-run LLM controls the pipeline
// consumes: per-seam request options (temperature pointer incl. 0, reasoning,
// provider, seed, top_p, extra), run-wide token/cost limits, replay store,
// per-attempt timeout, continuation policy, and fallback reasoning effort.
// The CLI resolves these from config.ResolveOptions + config.RunLimits; nil
// keeps the legacy defaults so existing tests and callers stay unchanged.
type LLMRunSettings struct {
	Seams             map[string]config.ResolvedOptions // controller / helper / stub / naming
	Model             string                            // resolved profile model id (provenance/replay)
	Profile           string                            // resolved profile name (provenance/replay)
	ReasoningFallback *config.ReasoningOptions
	AttemptTimeout    time.Duration
	ContinuationLimit int
	Replay            *llm.ReplayStore
	AllowReplayMiss   bool
	RunLimits         *llm.RunLimits
	Workers           int
}

// applySeamLLM copies the resolved LLM controls into one seam input. An empty
// or missing seam map leaves the caller's legacy temperature untouched.
func applySeamLLM(settings *LLMRunSettings, seam string, in *llm.SeamInput) {
	if in == nil {
		return
	}
	if settings != nil {
		if settings.Model != "" {
			in.Model = settings.Model
		}
		if settings.Profile != "" {
			in.Profile = settings.Profile
		}
		if r, ok := settings.Seams[seam]; ok {
			if r.Temperature != nil {
				t := *r.Temperature
				in.TemperaturePtr = &t
				in.Temperature = t
			}
			if r.SeamMaxTokens > 0 {
				in.MaxTokens = r.SeamMaxTokens
			}
			if r.MaxTokens > 0 {
				in.EndpointMaxTokens = r.MaxTokens
			}
			in.Reasoning = r.Reasoning
			in.Provider = r.Provider
			in.Seed = r.Seed
			in.TopP = r.TopP
			in.Extra = r.Extra
		}
		in.ReasoningFallback = settings.ReasoningFallback
		in.MaxAttemptDuration = settings.AttemptTimeout
		in.Replay = settings.Replay
		in.AllowReplayMiss = settings.AllowReplayMiss
		in.RunLimits = settings.RunLimits
		if settings.ContinuationLimit > 0 {
			in.AllowContinuation = true
			in.MaxContinuations = settings.ContinuationLimit
		}
	}
}

// selectorsForController builds the dynamic-cursor selector contract the
// prompt and selector gate consume. It is derived only from the scenario's
// flow metadata and the plan's store method names; raw SQL never enters the
// prompt. The gate requires each variant method to appear and (when the
// cursor is multi-row) a row loop; guards are kept in the prompt facts for
// the model because legacy C spellings do not match the Go request form.
func selectorsForController(opts Options, svc *gen.Service, endpoint string, calls map[string]budget.DBCall, sr *scenRun) ([]gen.DynamicSelectorFact, *SelectorContract) {
	if sr == nil || sr.tree == nil || svc == nil {
		return nil, nil
	}
	sc := svc.ScenarioOf(endpoint)
	if sc == nil {
		return nil, nil
	}
	variants := flow.CursorVariants(sc, sr.tree, opts.Main)
	if len(variants) == 0 {
		return nil, nil
	}
	type group struct {
		name     string
		variants []flow.CursorVariant
	}
	var groups []*group
	byName := map[string]*group{}
	for _, v := range variants {
		name := strings.TrimSpace(v.CursorGroup)
		if name == "" {
			name = strings.TrimSpace(v.QueryID)
		}
		g := byName[name]
		if g == nil {
			g = &group{name: name}
			byName[name] = g
			groups = append(groups, g)
		}
		g.variants = append(g.variants, v)
	}
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].name < groups[j].name })
	methodFor := func(qid string) string {
		if c, ok := calls[qid]; ok && c.Name != "" {
			return c.Name
		}
		if opts.Plan != nil {
			for _, u := range opts.Plan.Units {
				if u.Kind != plan.KindDBMethod {
					continue
				}
				for _, id := range u.QueryIDs {
					if id == qid || strings.HasSuffix(id, ":"+qid) {
						return u.Name
					}
				}
			}
		}
		if q := svc.Query(qid); q != nil && q.DuplicateOf != "" {
			if c, ok := calls[q.DuplicateOf]; ok && c.Name != "" {
				return c.Name
			}
		}
		return ""
	}
	var facts []gen.DynamicSelectorFact
	var gateVariants []SelectorVariantContract
	for _, g := range groups {
		fact := gen.DynamicSelectorFact{Selector: g.name, RequireLoop: true}
		for _, v := range g.variants {
			method := methodFor(v.QueryID)
			fact.Variants = append(fact.Variants, gen.DynamicSelectorVariantFact{
				Name:   v.QueryID,
				Guard:  v.Guard,
				Method: method,
			})
			if method != "" {
				gateVariants = append(gateVariants, SelectorVariantContract{
					Name:     v.QueryID,
					Method:   method,
					MultiRow: true,
				})
			}
		}
		facts = append(facts, fact)
	}
	var gate *SelectorContract
	if len(gateVariants) > 0 {
		gate = &SelectorContract{Variants: gateVariants, RequireLoop: true}
	}
	return facts, gate
}

// allowedControllerCalls returns the store/helper allow-sets for the
// unexpected-call gate. Unknown store methods and c.<helper> calls are
// rejected while package-level stubs/tpcall placeholders stay outside the
// receiver-based check.
func allowedControllerCalls(opts Options, calls map[string]budget.DBCall) (map[string]bool, map[string]bool) {
	store := map[string]bool{"GetDB": true}
	for _, c := range calls {
		if c.Name != "" {
			store[c.Name] = true
		}
	}
	helpers := map[string]bool{}
	if opts.Plan != nil {
		for _, h := range opts.Plan.FnHelpers {
			if h.GoName != "" {
				helpers[h.GoName] = true
			}
		}
	}
	return store, helpers
}

// responseFieldsFromFacts lists the response contract fields in deterministic
// order for the response-completeness/error-parity gate.
func responseFieldsFromFacts(facts *gen.ControllerContractFacts) []string {
	if facts == nil {
		return nil
	}
	out := make([]string, 0, len(facts.ResponseFields))
	for _, rf := range facts.ResponseFields {
		if rf.Field != "" {
			out = append(out, rf.Field)
		}
	}
	return out
}

// controllerGateOptions assembles the structured body-gate options shared by
// the single-call and chunked controller gates.
func controllerGateOptions(opts Options, calls map[string]budget.DBCall, sel *SelectorContract) BodyGateOptions {
	store, helpers := allowedControllerCalls(opts, calls)
	return BodyGateOptions{
		StoreReceiver:    receiverOf(opts),
		RequireWork:      true,
		DynamicSelector:  sel,
		AllowedStore:     store,
		AllowedHelpers:   helpers,
		RejectUnexpected: true,
	}
}

// controllerContractFacts builds the prompt fact options and structured facts
// once for an endpoint. It returns both the prompt options (for the prompt
// renderer) and the facts (for response-completeness/error-parity gates).
func controllerContractFacts(opts Options, svc *gen.Service, endpoint string, methods []string, selectors []gen.DynamicSelectorFact, scen *scenPrompt) (gen.PromptFactOptions, *gen.ControllerContractFacts) {
	factOpts := gen.PromptFactOptions{
		DynamicSelectors: selectors,
		Stubs:            opts.Plan.Stubs,
	}
	if scen != nil {
		factOpts.TxFacts = append(factOpts.TxFacts, scen.TxNotes...)
	}
	facts, err := svc.ControllerContractFacts(endpoint, opts.Plan, methods, factOpts)
	if err != nil {
		return factOpts, nil
	}
	return factOpts, facts
}

// validateControllerContract runs the contract-complete gates over one body.
func validateControllerContract(opts Options, view string, c *ir.Condition, facts *gen.ControllerContractFacts, sel *SelectorContract, calls map[string]budget.DBCall, body string) []string {
	_ = c
	gateOpts := controllerGateOptions(opts, calls, sel)
	var errs []string
	errs = append(errs, placeholderMarkerErrs(body)...)
	errs = append(errs, panicErrs(body)...)
	errs = append(errs, swallowedErrorErrs(body, gateOpts.StoreReceiver)...)
	errs = append(errs, emptyBranchErrs(body)...)
	errs = append(errs, contractParityErrs(view, body, fnErrorCodes(view), nil, responseFieldsFromFacts(facts), gateOpts)...)
	return dedupeErrs(errs)
}

// ensureLegacyErrorCodes records any legacy error code the accepted body did
// not mention in an explicit provenance comment. The gate still requires
// every code to be present; this preserves traceability for codes whose
// legacy path was simplified into a shared error return without inventing a
// TODO placeholder marker.
func ensureLegacyErrorCodes(body string, codes []string) string {
	if len(codes) == 0 || strings.TrimSpace(body) == "" {
		return body
	}
	var missing []string
	for _, code := range codes {
		code = strings.TrimSpace(code)
		if code != "" && !strings.Contains(body, code) {
			missing = append(missing, code)
		}
	}
	if len(missing) == 0 {
		return body
	}
	return strings.TrimRight(body, "\n") + "\n// legacy error codes not explicitly returned above: " + strings.Join(missing, ", ") + "\n"
}

// llmMetricsPath is the audit artifact name for the run's LLM accounting.
func llmMetricsPath(opts Options) string {
	if opts.Audit == nil || opts.Plan == nil {
		return ""
	}
	return fmt.Sprintf("%s_llm_metrics.json", opts.Plan.Service)
}
