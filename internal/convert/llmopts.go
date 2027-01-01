package convert

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strings"
	"time"

	"tux-migration-tool/internal/budget"
	"tux-migration-tool/internal/common"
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

// selectorHostMap maps legacy host variables read by an endpoint's condition
// to their Go request fields (`c_mode` → `request.Mode`) using the same FML
// derivation the request struct uses.
func selectorHostMap(svc *gen.Service, endpoint string, c *ir.Condition) map[string]string {
	out := map[string]string{}
	if svc == nil || c == nil {
		return out
	}
	fml := svc.FMLRequestMap(endpoint, c)
	for _, op := range c.FmlOps {
		if op.Kind != ir.FmlGet || op.Dropped || op.Error || op.Target == "" {
			continue
		}
		goField := fml[op.Field]
		if goField == "" {
			continue
		}
		target := normalizeSeamTarget(op.Target)
		if target != "" {
			out[target] = "request." + goField
		}
	}
	return out
}

// normalizeCursorGuard translates a C branch guard into the Go request
// predicate the controller body must honor. It stores the raw spelling
// separately; an `else`/`default` arm is returned as defaultArm=true. ok is
// false when an identifier cannot be mapped to a request field (the gate then
// fails explicitly instead of silently dropping the guard).
func normalizeCursorGuard(raw string, hostMap map[string]string) (goGuard, selector string, defaultArm bool, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", false, false
	}
	switch strings.ToLower(raw) {
	case "else", "default":
		return "", "", true, true
	}
	// Rewrite C char literals ('A') to Go string literals ("A") outside
	// quoted strings, and substitute mapped host identifiers.
	var b strings.Builder
	for i := 0; i < len(raw); {
		ch := raw[i]
		switch {
		case ch == '"':
			j := i + 1
			for j < len(raw) {
				if raw[j] == '\\' && j+1 < len(raw) {
					j += 2
					continue
				}
				if raw[j] == '"' {
					j++
					break
				}
				j++
			}
			b.WriteString(raw[i:j])
			i = j
		case ch == '\'':
			j := i + 1
			val := ""
			for j < len(raw) && raw[j] != '\'' {
				if raw[j] == '\\' && j+1 < len(raw) {
					// Keep simple escapes as Go string escapes.
					val += raw[j : j+2]
					j += 2
					continue
				}
				val += string(raw[j])
				j++
			}
			if j >= len(raw) {
				return "", "", false, false
			}
			b.WriteString("\"" + val + "\"")
			i = j + 1
		case isGoIdentStart(ch):
			j := i + 1
			for j < len(raw) && isGoIdentPart(raw[j]) {
				j++
			}
			tok := raw[i:j]
			if mapped, exists := hostMap[tok]; exists {
				b.WriteString(mapped)
			} else {
				switch tok {
				case "true", "false", "nil", "len", "request":
					b.WriteString(tok)
				default:
					return "", "", false, false
				}
			}
			i = j
		default:
			b.WriteByte(ch)
			i++
		}
	}
	substituted := strings.TrimSpace(b.String())
	expr, err := parser.ParseExpr(substituted)
	if err != nil {
		return "", "", false, false
	}
	norm := strings.Join(strings.Fields(exprText(token.NewFileSet(), expr)), " ")
	return norm, selectorFromGuardExpr(expr), false, true
}

// selectorFromGuardExpr returns the unique Go request selector compared by a
// guard expression (empty when compound/mixed).
func selectorFromGuardExpr(e ast.Expr) string {
	sel := ""
	unique := true
	ast.Inspect(e, func(n ast.Node) bool {
		be, ok := n.(*ast.BinaryExpr)
		if !ok {
			return true
		}
		switch be.Op {
		case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
			cand := guardComparisonSubject(be.X, be.Y)
			if cand == "" {
				return true
			}
			if sel == "" {
				sel = cand
			} else if sel != cand {
				unique = false
			}
		}
		return true
	})
	if !unique {
		return ""
	}
	return sel
}

func guardComparisonSubject(a, b ast.Expr) string {
	isSelector := func(e ast.Expr) bool {
		switch e.(type) {
		case *ast.SelectorExpr, *ast.Ident:
			return true
		}
		return false
	}
	if isSelector(a) && !isSelector(b) {
		s := canonExpr(a, nil)
		if strings.HasPrefix(s, "request.") {
			return s
		}
	}
	if isSelector(b) && !isSelector(a) {
		s := canonExpr(b, nil)
		if strings.HasPrefix(s, "request.") {
			return s
		}
	}
	return ""
}

// selectorsForController builds the dynamic-cursor selector contract the
// prompt and selector gate consume from the scenario's flow metadata and the
// plan's method names (raw SQL never enters the prompt).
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
	return buildSelectorContracts(opts, svc, endpoint, calls, variants)
}

// buildSelectorContracts is the production selector-contract builder: it
// groups flow cursor variants, maps each guard to a Go request predicate,
// derives the selector and per-variant row fields, and keeps unresolved
// method variants explicit so the gate cannot silently drop them.
func buildSelectorContracts(opts Options, svc *gen.Service, endpoint string, calls map[string]budget.DBCall, variants []flow.CursorVariant) ([]gen.DynamicSelectorFact, *SelectorContract) {
	if len(variants) == 0 {
		return nil, nil
	}
	c := svc.ConditionOf(endpoint)
	hostMap := selectorHostMap(svc, endpoint, c)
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
	gateSelector := ""
	selectorMixed := false
	for _, g := range groups {
		fact := gen.DynamicSelectorFact{RequireLoop: true}
		groupSelector := ""
		for _, v := range g.variants {
			method := methodFor(v.QueryID)
			rawGuard := strings.TrimSpace(v.Guard)
			normGuard, sel, defaultArm, ok := normalizeCursorGuard(rawGuard, hostMap)
			if !ok && !defaultArm {
				normGuard, sel = "", ""
			}
			if sel != "" {
				if groupSelector == "" {
					groupSelector = sel
				} else if groupSelector != sel {
					groupSelector = ""
				}
			}
			fields := svc.RowFieldNames(v.QueryID)
			fact.Variants = append(fact.Variants, gen.DynamicSelectorVariantFact{
				Name:     v.QueryID,
				Guard:    normGuard,
				RawGuard: rawGuard,
				Default:  defaultArm,
				Method:   method,
				Fields:   fields,
			})
			gv := SelectorVariantContract{
				Name:       v.QueryID,
				Guard:      normGuard,
				RawGuard:   rawGuard,
				Method:     method,
				Fields:     fields,
				MultiRow:   true,
				Default:    defaultArm,
				Unresolved: method == "",
			}
			gateVariants = append(gateVariants, gv)
		}
		fact.Selector = groupSelector
		if fact.Selector == "" {
			// No guard could be normalized; keep a readable provenance name
			// while the gate reports the unresolved guards explicitly.
			fact.Selector = g.name
		}
		if groupSelector != "" {
			if gateSelector == "" && !selectorMixed {
				gateSelector = groupSelector
			} else if gateSelector != groupSelector {
				selectorMixed = true
				gateSelector = ""
			}
		}
		facts = append(facts, fact)
	}
	var gate *SelectorContract
	if len(gateVariants) > 0 {
		if selectorMixed {
			gateSelector = ""
		}
		gate = &SelectorContract{Selector: gateSelector, Variants: gateVariants, RequireLoop: true}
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

// validationGuardsFromFacts derives the Go request-field guards the body must
// keep live from ControllerContractFacts.Validation (required-field and
// FNOTPRES-default facts) and, when facts are unavailable, from the
// condition's FmlGet ops. Guards absent from facts are never required.
func validationGuardsFromFacts(facts *gen.ControllerContractFacts, c *ir.Condition) []string {
	seen := map[string]bool{}
	var out []string
	add := func(g string) {
		g = strings.TrimSpace(g)
		if g != "" && !seen[g] {
			seen[g] = true
			out = append(out, g)
		}
	}
	extractField := func(line, prefix string) string {
		if !strings.HasPrefix(line, prefix) {
			return ""
		}
		rest := strings.TrimPrefix(line, prefix)
		end := len(rest)
		for i := 0; i < len(rest); i++ {
			ch := rest[i]
			if !(ch == '_' || (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')) {
				end = i
				break
			}
		}
		if end <= 0 {
			return ""
		}
		return "request." + rest[:end]
	}
	if facts != nil {
		for _, line := range facts.Validation {
			line = strings.TrimSpace(line)
			if g := extractField(line, "required field/guard: request."); g != "" {
				add(g)
			}
			if g := extractField(line, "FNOTPRES default: request."); g != "" {
				add(g)
			}
		}
	}
	if len(out) == 0 && c != nil {
		for _, op := range c.FmlOps {
			if op.Kind != ir.FmlGet || op.Dropped || op.Error {
				continue
			}
			if f := common.FieldFromFML(op.Field); f != "" {
				add("request." + f)
			}
		}
	}
	return out
}

// validateControllerContract runs the contract-complete gates over one body.
func validateControllerContract(opts Options, view string, c *ir.Condition, facts *gen.ControllerContractFacts, sel *SelectorContract, calls map[string]budget.DBCall, body string) []string {
	gateOpts := controllerGateOptions(opts, calls, sel)
	guards := validationGuardsFromFacts(facts, c)
	var errs []string
	errs = append(errs, placeholderMarkerErrs(body)...)
	errs = append(errs, panicErrs(body)...)
	errs = append(errs, swallowedErrorErrs(body, gateOpts.StoreReceiver)...)
	errs = append(errs, emptyBranchErrs(body)...)
	errs = append(errs, controllerSQLErrs(body)...)
	errs = append(errs, contractParityErrs(view, body, fnErrorCodes(view), guards, responseFieldsFromFacts(facts), gateOpts)...)
	return dedupeErrs(errs)
}

// llmMetricsPath is the audit artifact name for the run's LLM accounting.
func llmMetricsPath(opts Options) string {
	if opts.Audit == nil || opts.Plan == nil {
		return ""
	}
	return fmt.Sprintf("%s_llm_metrics.json", opts.Plan.Service)
}
