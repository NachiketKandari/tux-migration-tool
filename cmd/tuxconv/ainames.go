package main

import (
	"context"
	"encoding/json"
	"fmt"
	"go/token"
	"log/slog"
	"sort"
	"strconv"
	"strings"

	"tux-migration-tool/internal/audit"
	"tux-migration-tool/internal/budget"
	"tux-migration-tool/internal/common"
	"tux-migration-tool/internal/flow"
	"tux-migration-tool/internal/gen"
	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/llm"
	"tux-migration-tool/internal/plan"
)

// aiSuggestion is the per-candidate naming proposal (PRD-2026-09-10
// endpoint discovery, user directive: AI-decided draft defaults with a
// deterministic fallback). The draft stays the user's decision — every
// value is advisory and editable. Deterministic marks the no-model
// fallback: names picked from the strongest semantic token source
// available (cursor name → response fields → condition index).
type aiSuggestion struct {
	Name          string
	Route         string
	Methods       map[string]methodPinSuggestion // query ID → pin proposal
	Deterministic bool
}

// methodPinSuggestion proposes a store method name (+ row struct for
// selects). Params are never proposed — the IR derives them from the query
// binds deterministically.
type methodPinSuggestion struct {
	Name          string
	Row           string
	Deterministic bool
}

// maxQueriesPerBatch bounds one naming prompt's dbMethods entry count. Every
// query an endpoint (or the global dbMethods pass) touches is covered across
// batches — there is no global query cap.
const maxQueriesPerBatch = 20

// globalDBMethodSuggestionKey carries the synthetic suggestion for the
// extra db-method naming pass. Endpoint suggestion keys are reference-shaped
// ("condition:1", "scenarioRef:x=A"), so this sentinel can never collide
// with a mapping block.
const globalDBMethodSuggestionKey = "__dbmethods__"

// nameOptions tunes a naming pass. Row pins are OFF by default: model row
// proposals are ignored unless explicitly opted in, so differently-shaped
// queries never collide. Mapping gives the row-shape validator the exact
// service identity the generator uses.
type nameOptions struct {
	rowPins bool
	mapping *plan.Mapping
	llm     *llmRunConfig
}

const aiNameSystem = `You name API endpoints and database store methods when converting legacy Tuxedo Pro*C services to idiomatic Go.
Respond ONLY with one JSON object — no prose, no markdown fences:
{"name":"<exported Go method name>","route":"/kebab-or-legacy-route","dbMethods":[{"id":"<query id>","name":"<exported Go method name>","row":"<optional exported row struct name>"}]}
Rules:
- Name the union of everything the endpoint does across every branch and scenario slice; never name it after one narrow query, operation, or axis arm.
- Do not append raw dispatch-axis variable names or literal values to endpoint names or routes; describe the caller-visible behavior instead.
- All names are concise CamelCase Go identifiers (no underscores, no abbreviations you cannot justify from the code) and must start with an uppercase letter.
- Routes start with '/' and contain no whitespace or control characters.
- Every query id in THIS batch must appear in dbMethods exactly once with the same id; never omit, duplicate, or invent ids.
- row is optional; when present it must be an exported Go identifier.`

// aiNameEndpoints proposes draft names for every candidate. With a client:
// one batched naming pass per candidate endpoint carrying the branch source,
// its FML reads/writes, and the involved query SQL — each attempt (prompt +
// raw response + parse outcome) lands in the run's audit trail when rec is
// set. Without a client (or per-candidate on failure): the deterministic
// picker. The census and draft emission never depend on the LLM.
func aiNameEndpoints(ctx context.Context, log *slog.Logger, client llm.Client, b budget.Budget, f *ir.File, tree *flow.Tree, candidates []flow.Candidate, src []byte, rec *audit.Recorder) map[string]aiSuggestion {
	return aiNameEndpointsWithOptions(ctx, log, client, b, f, tree, candidates, src, rec, nameOptions{})
}

func aiNameEndpointsWithOptions(ctx context.Context, log *slog.Logger, client llm.Client, b budget.Budget, f *ir.File, tree *flow.Tree, candidates []flow.Candidate, src []byte, rec *audit.Recorder, opts nameOptions) map[string]aiSuggestion {
	out := make(map[string]aiSuggestion, len(candidates))
	queriesByID := make(map[string]*ir.Query, len(f.Queries))
	for _, q := range f.Queries {
		queriesByID[q.ID] = q
	}
	// The distinguishing token is the condition's inventory index: stable
	// across runs and natural as a name suffix.
	keys := make([]string, 0, len(candidates))
	tokens := make(map[string]string, len(candidates))
	for _, c := range candidates {
		keys = append(keys, c.Key)
		tokens[c.Key] = strings.SplitN(strings.TrimPrefix(c.Key, "c"), ".", 2)[0]
	}
	if client == nil {
		for _, c := range candidates {
			out[c.Key] = deterministicSuggestion(c.QueryIDs, c.Adds, c.Gets, "Endpoint"+tokens[c.Key])
		}
	} else {
		lines := strings.Split(string(src), "\n")
		for _, c := range candidates {
			cond, err := flow.ConditionFor(tree, f.Conditions, c.Key)
			if err != nil {
				out[c.Key] = deterministicSuggestion(c.QueryIDs, c.Adds, c.Gets, "Endpoint"+tokens[c.Key])
				continue
			}
			sug, err := aiNameOneWithOptions(ctx, log, client, b, f, cond, queriesByID, lines, rec, opts)
			if err != nil {
				log.Warn("ai naming failed — deterministic names used", "candidate", c.Key, "error", err)
				out[c.Key] = deterministicSuggestion(c.QueryIDs, c.Adds, c.Gets, "Endpoint"+tokens[c.Key])
				continue
			}
			out[c.Key] = sug
		}
	}
	// Loader-legal defaults: mapping names must be unique (plan.Validate
	// rejects duplicates), so a repeated proposal — identical census shapes
	// often are — gains the condition index, then a numeric suffix.
	// Advisory still, always editable.
	dedupeEndpointNames(out, keys, func(key string) string { return tokens[key] }, log)
	dedupeRoutes(out, keys, func(key string) string { return tokens[key] }, log)
	resolveSharedMethodPins(out, keys, log)
	if opts.rowPins {
		dedupeRowNamesWith(opts.mapping, out, queriesByID, log)
	}
	return out
}

// aiNameScenarios proposes draft names for the entry's scenario slices
// (SCEN-5): with a client, a batched call per scenario carrying its census,
// the involved query SQL, and the unique-block excerpt (the per-transaction
// logic — the distinguishing naming signal); deterministic otherwise. The
// census and draft emission never depend on the LLM.
func aiNameScenarios(ctx context.Context, log *slog.Logger, client llm.Client, b budget.Budget, f *ir.File, scens []*flow.Scenario, diff *flow.ScenarioDiff, src []byte, rec *audit.Recorder) map[string]aiSuggestion {
	return aiNameScenariosWithOptions(ctx, log, client, b, f, scens, diff, src, rec, nameOptions{})
}

func aiNameScenariosWithOptions(ctx context.Context, log *slog.Logger, client llm.Client, b budget.Budget, f *ir.File, scens []*flow.Scenario, diff *flow.ScenarioDiff, src []byte, rec *audit.Recorder, opts nameOptions) map[string]aiSuggestion {
	out := make(map[string]aiSuggestion, len(scens))
	queriesByID := make(map[string]*ir.Query, len(f.Queries))
	for _, q := range f.Queries {
		queriesByID[q.ID] = q
	}
	lines := strings.Split(string(src), "\n")
	for _, sc := range scens {
		out[sc.Key] = deterministicSuggestion(scenarioQueryIDs(sc), sc.Adds, sc.Gets, "Endpoint"+common.CamelGo(sc.Value))
	}
	if client != nil {
		for _, sc := range scens {
			sug, err := aiNameScenarioOneWithOptions(ctx, log, client, b, f, sc, queriesByID, lines, diff, rec, opts)
			if err != nil {
				log.Warn("ai scenario naming failed — deterministic names used", "scenario", sc.Key, "error", err)
				continue
			}
			out[sc.Key] = sug
		}
	}
	// Loader-legal defaults: mapping names must be unique, so a repeated
	// proposal (identical census shapes often are) gains the axis value,
	// then a numeric suffix — advisory still, always editable.
	keys := make([]string, 0, len(scens))
	tokens := make(map[string]string, len(scens))
	for _, sc := range scens {
		keys = append(keys, sc.Key)
		tokens[sc.Key] = common.CamelGo(sc.Value)
	}
	dedupeEndpointNames(out, keys, func(key string) string { return tokens[key] }, log)
	dedupeRoutes(out, keys, func(key string) string { return tokens[key] }, log)
	resolveSharedMethodPins(out, keys, log)
	// Dedupe across ALL merged suggestions after the cross-endpoint merge.
	if opts.rowPins {
		dedupeRowNamesWith(opts.mapping, out, queriesByID, log)
	}
	return out
}

// aiNameDBMethods names mapping dbMethods entries not covered by any endpoint
// suggestion batch (helper-owned / shared queries). Batches follow the same
// count/budget policy and strict coverage gate as endpoint naming.
func aiNameDBMethods(ctx context.Context, log *slog.Logger, client llm.Client, b budget.Budget, f *ir.File, queryIDs []string, queriesByID map[string]*ir.Query, rec *audit.Recorder) (aiSuggestion, error) {
	return aiNameDBMethodsWithOptions(ctx, log, client, b, f, queryIDs, queriesByID, rec, nameOptions{})
}

func aiNameDBMethodsWithOptions(ctx context.Context, log *slog.Logger, client llm.Client, b budget.Budget, f *ir.File, queryIDs []string, queriesByID map[string]*ir.Query, rec *audit.Recorder, opts nameOptions) (aiSuggestion, error) {
	ids := dedupeQueryIDs(queryIDs)
	sort.Strings(ids)
	prefix := fmt.Sprintf("Shared database store method naming for entry %s.\n"+
		"These queries are pinned under dbMethods but were not covered by an endpoint naming batch (for example helper-owned or shared queries).\n"+
		"Name every query id in THIS batch exactly once with a caller-neutral, behavior-describing store method name; keep the union of reads and writes each query performs.\n\n", f.Entry)
	sug, err := runNameBatches(ctx, log, client, b, f, rec, nameBatchSpec{
		baseName:        "dbmethods",
		allIDs:          ids,
		queriesByID:     queriesByID,
		promptPrefix:    prefix,
		requireEndpoint: false,
		opts:            opts,
	})
	if err != nil {
		return aiSuggestion{}, err
	}
	if !opts.rowPins {
		clearRowPins(&sug)
	}
	return sug, nil
}

// dedupeRowNames clears a suggested row name that another query already
// claimed with a different shape — two generated structs under one name do
// not compile. The cleared pin falls back to the deterministic profile row
// name (derived from the unique method name); identical shapes may share the
// name (gen emits one struct). Sorted iteration keeps the outcome
// deterministic.
func dedupeRowNames(sugs map[string]aiSuggestion, queriesByID map[string]*ir.Query, log *slog.Logger) {
	dedupeRowNamesWith(nil, sugs, queriesByID, log)
}

func dedupeRowNamesWith(mapping *plan.Mapping, sugs map[string]aiSuggestion, queriesByID map[string]*ir.Query, log *slog.Logger) {
	shape := map[string]string{} // row name → generator shape signature
	owner := map[string]string{} // row name → first query id
	keys := make([]string, 0, len(sugs))
	for k := range sugs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		sug := sugs[k]
		ids := make([]string, 0, len(sug.Methods))
		for id := range sug.Methods {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			pin := sug.Methods[id]
			if pin.Row == "" {
				continue
			}
			q := queriesByID[id]
			if q == nil {
				continue
			}
			// Use the generator's exact shape signature (rowFields +
			// rowShapeSig, computed aliases/db tags included) instead of
			// joining RowShape: same host vars with different aliases are
			// different structs.
			fp, err := gen.RowShapeSignatureFor(mapping, id, q)
			if err != nil {
				log.Warn("row pin dropped — generator row shape unavailable",
					"row", pin.Row, "query", id, "error", err)
				pin.Row = ""
				sug.Methods[id] = pin
				continue
			}
			if prev, ok := shape[pin.Row]; ok {
				if prev != fp {
					log.Warn("row name collision — deterministic row name used",
						"row", pin.Row, "query", id, "claimed_by", owner[pin.Row])
					pin.Row = ""
					sug.Methods[id] = pin
				}
				continue
			}
			shape[pin.Row] = fp
			owner[pin.Row] = id
		}
		sugs[k] = sug
	}
}

// resolveSharedMethodPins makes shared query pins deterministic: the first
// suggestion in stable caller order owns the query id, later conflicting
// proposals are logged and replaced with the winner so patch/map iteration
// can never pick a different value run to run.
func resolveSharedMethodPins(sugs map[string]aiSuggestion, order []string, log *slog.Logger) {
	owner := map[string]string{}
	seenKey := map[string]bool{}
	keys := make([]string, 0, len(sugs))
	for _, k := range order {
		if _, ok := sugs[k]; ok && !seenKey[k] {
			seenKey[k] = true
			keys = append(keys, k)
		}
	}
	var rest []string
	for k := range sugs {
		if !seenKey[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	keys = append(keys, rest...)
	for _, k := range keys {
		sug := sugs[k]
		ids := make([]string, 0, len(sug.Methods))
		for id := range sug.Methods {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			pin := sug.Methods[id]
			if pin.Name == "" && pin.Row == "" {
				delete(sug.Methods, id)
				continue
			}
			if prevKey, ok := owner[id]; ok {
				prev := sugs[prevKey].Methods[id]
				if prev != pin {
					log.Warn("shared query pin conflict — keeping first deterministic suggestion",
						"query", id, "kept_from", prevKey, "kept_name", prev.Name, "kept_row", prev.Row,
						"ignored_from", k, "ignored_name", pin.Name, "ignored_row", pin.Row)
				}
				sug.Methods[id] = prev
			} else {
				owner[id] = k
			}
		}
		sugs[k] = sug
	}
}

// collectMethodPins merges suggestions' method pins deterministically:
// suggestion keys are sorted and the first non-empty proposal for a query id
// wins (after resolveSharedMethodPins that is the same stable owner).
func collectMethodPins(sugs map[string]aiSuggestion) map[string]methodPinSuggestion {
	keys := make([]string, 0, len(sugs))
	for k := range sugs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pins := map[string]methodPinSuggestion{}
	for _, k := range keys {
		sug := sugs[k]
		ids := make([]string, 0, len(sug.Methods))
		for id := range sug.Methods {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			if _, dup := pins[id]; dup {
				continue
			}
			pins[id] = sug.Methods[id]
		}
	}
	return pins
}

// uniqueEndpointName returns a name unique within taken: base when free,
// else base+token (the distinguishing scenario value / condition index),
// else the first free numeric suffix. Every returned name is registered in
// taken, so a collision rename can never collide with a later entry — the
// cascade the first cut missed. The empty name is the draft's TODO
// placeholder, not a proposal: it stays empty and unregistered.
func uniqueEndpointName(base, token string, taken map[string]bool) string {
	if base == "" {
		return ""
	}
	if !taken[base] {
		taken[base] = true
		return base
	}
	if token != "" && !taken[base+token] {
		taken[base+token] = true
		return base + token
	}
	for i := 2; ; i++ {
		cand := base + strconv.Itoa(i)
		if !taken[cand] {
			taken[cand] = true
			return cand
		}
	}
}

// uniqueEndpointRoute returns a route unique within taken: base when free,
// else base + "-" + sanitized token (the distinguishing scenario/condition
// token), else base + "-2"/"-3"/... Every returned route is registered in
// taken. Empty stays empty (the TODO placeholder).
func uniqueEndpointRoute(base, token string, taken map[string]bool) string {
	base = strings.TrimSpace(base)
	if base == "" {
		return ""
	}
	if !taken[base] {
		taken[base] = true
		return base
	}
	trimmed := strings.TrimRight(base, "/")
	if tok := routeToken(token); tok != "" {
		// Never produce "//" when base was just "/".
		if trimmed == "" {
			trimmed = ""
		}
		cand := trimmed + "-" + tok
		if !taken[cand] {
			taken[cand] = true
			return cand
		}
	}
	for i := 2; ; i++ {
		cand := trimmed + "-" + strconv.Itoa(i)
		if !taken[cand] {
			taken[cand] = true
			return cand
		}
	}
}

// routeToken sanitizes a distinguishing token for a route suffix: lowercase
// kebab, non-alphanumeric runs folded to a single '-', trimmed.
func routeToken(s string) string {
	var sb strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			sb.WriteRune(r)
			lastDash = false
		default:
			if sb.Len() > 0 && !lastDash {
				sb.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(sb.String(), "-")
}

// dedupeEndpointNames makes every suggestion's name unique over order —
// plan.Validate rejects duplicates ("endpoint name %q used twice"), and the
// name is the generated Go method. token returns the entry's distinguishing
// suffix; the map is walked in order so the first proposal keeps its name
// and later collisions gain the suffix, then a number. Empty names (the
// TODO placeholder) pass through untouched, untouched suggestions are not
// rewritten.
func dedupeEndpointNames(out map[string]aiSuggestion, order []string, token func(string) string, log *slog.Logger) {
	taken := map[string]bool{}
	for _, key := range order {
		sug := out[key]
		name := uniqueEndpointName(sug.Name, token(key), taken)
		if name == sug.Name {
			continue
		}
		log.Debug("endpoint name collision — distinguishing suffix added",
			"key", key, "name", sug.Name, "kept", name)
		sug.Name = name
		out[key] = sug
	}
}

// dedupeRoutes makes every suggestion's route unique over order; the first
// proposal keeps its route, collisions gain the distinguishing token then a
// numeric suffix. plan.Validate rejects duplicate routes.
func dedupeRoutes(out map[string]aiSuggestion, order []string, token func(string) string, log *slog.Logger) {
	taken := map[string]bool{}
	for _, key := range order {
		sug := out[key]
		if sug.Route == "" {
			continue
		}
		route := uniqueEndpointRoute(sug.Route, token(key), taken)
		if route == sug.Route {
			continue
		}
		log.Debug("endpoint route collision — distinguishing suffix added",
			"key", key, "route", sug.Route, "kept", route)
		sug.Route = route
		out[key] = sug
	}
}

// scenarioQueryIDs lists the scenario's census query ids.
func scenarioQueryIDs(sc *flow.Scenario) []string {
	out := make([]string, 0, len(sc.Queries))
	for _, q := range sc.Queries {
		out = append(out, q.ID)
	}
	return out
}

// aiNameScenarioOne is the per-scenario naming call: census + query SQL +
// the scenario's unique blocks (clipped — the per-transaction logic is the
// naming signal; shared init is identical across scenarios and carries
// none). Advisory seam: bounded retries, audit-traced, deterministic fallback.
func aiNameScenarioOne(ctx context.Context, log *slog.Logger, client llm.Client, b budget.Budget, f *ir.File, sc *flow.Scenario, queriesByID map[string]*ir.Query, lines []string, diff *flow.ScenarioDiff, rec *audit.Recorder) (aiSuggestion, error) {
	return aiNameScenarioOneWithOptions(ctx, log, client, b, f, sc, queriesByID, lines, diff, rec, nameOptions{})
}

func aiNameScenarioOneWithOptions(ctx context.Context, log *slog.Logger, client llm.Client, b budget.Budget, f *ir.File, sc *flow.Scenario, queriesByID map[string]*ir.Query, lines []string, diff *flow.ScenarioDiff, rec *audit.Recorder, opts nameOptions) (aiSuggestion, error) {
	prefix := scenarioNamePromptPrefix(f, sc, queriesByID, lines, diff)
	sug, err := runNameBatches(ctx, log, client, b, f, rec, nameBatchSpec{
		baseName:        strings.ReplaceAll(sc.Key, "=", "_"),
		allIDs:          scenarioQueryIDs(sc),
		queriesByID:     queriesByID,
		promptPrefix:    prefix,
		requireEndpoint: true,
		opts:            opts,
	})
	if err != nil {
		return aiSuggestion{}, err
	}
	log.Debug("ai scenario naming proposal", "scenario", sc.Key, "name", sug.Name)
	return sug, nil
}

func scenarioNamePromptPrefix(f *ir.File, sc *flow.Scenario, queriesByID map[string]*ir.Query, lines []string, diff *flow.ScenarioDiff) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Scenario %s of the %s dispatch axis (the legacy entry folds into one slice per dispatch value; contradicted branches are already removed).\n", sc.Key, sc.Var)
	fmt.Fprintf(&sb, "Dispatch axis variable: %s; scenario value: %s; default arm: %t\n", sc.Var, sc.Value, sc.Default)
	if sc.Default {
		sb.WriteString("This slice is the dispatch chain's DEFAULT arm — the legacy else: it runs when the dispatch value matches none of the other slices' values.\n")
	}
	if sc.Filter != "" {
		fmt.Fprintf(&sb, "Merged scenarioFilter: %s\n", sc.Filter)
		fmt.Fprintf(&sb, "Filter matched assignments: %s\n", listOrNone(sc.FilterMatched))
		fmt.Fprintf(&sb, "Filter pruned assignments: %s\n", listOrNone(sc.FilterPruned))
	}
	sb.WriteString("\n")
	fmt.Fprintf(&sb, "Request fields read (all): %s\n", listOrNone(sc.Gets))
	fmt.Fprintf(&sb, "Response fields written (all): %s\n", listOrNone(sc.Adds))
	if len(sc.ErrorAdds) > 0 {
		fmt.Fprintf(&sb, "Error response writes: %s\n", listOrNone(sc.ErrorAdds))
	}
	if len(sc.Codes) > 0 {
		fmt.Fprintf(&sb, "Legacy error codes: %s\n", listOrNone(sc.Codes))
	}
	branches := sliceBranchLines(sc.Body)
	if len(branches) > 0 {
		sb.WriteString("\nBranch conditions inside slice:\n")
		for _, line := range branches {
			sb.WriteString(line)
			sb.WriteString("\n")
		}
	} else {
		sb.WriteString("\nBranch conditions inside slice: none (linear slice)\n")
	}
	var txq []string
	for _, q := range sc.Queries {
		if q.DML && q.Tx {
			txq = append(txq, q.ID)
		}
	}
	fmt.Fprintf(&sb, "\nTransactional presence: begin→commit spans=%d; abort/rollback lines=%d; tx DML queries=%s\n",
		len(sc.TxSpans), len(sc.TxAborts), listOrNone(txq))
	if len(sc.Queries) > 0 {
		fmt.Fprintf(&sb, "Query census (all %d queries, compact): %s\n", len(sc.Queries), compactQueryList(scenarioQueryIDs(sc), queriesByID))
	}
	if diff != nil {
		if excerpt, n := uniqueExcerpt(diff.Unique[sc.Key], lines); n > 0 {
			fmt.Fprintf(&sb, "\nThis scenario's unique logic (%d lines of %d total):\n\n%s\n", n, excerptLines(diff.Unique[sc.Key]), excerpt)
		}
	}
	return sb.String()
}

// sliceBranchLines renders every surviving branch/condition node inside a
// scenario slice (including folded residuals) for the naming census.
func sliceBranchLines(nodes []*flow.SliceNode) []string {
	var out []string
	var walk func([]*flow.SliceNode)
	walk = func(ns []*flow.SliceNode) {
		for _, n := range ns {
			if n == nil {
				continue
			}
			if n.Cond != "" || n.FoldedCond != "" {
				desc := strings.TrimSpace(n.Cond)
				if desc == "" {
					desc = "(folded predicate)"
				}
				extra := ""
				if n.FoldedCond != "" && n.FoldedCond != n.Cond {
					extra = "; residual=" + oneLine(n.FoldedCond)
				}
				out = append(out, fmt.Sprintf("- line %d %s%s%s: %s (fold=%s)", n.Line, n.Kind, nodeSubSuffix(n), extra, oneLine(desc), n.Fold))
			}
			walk(n.Children)
		}
	}
	walk(nodes)
	return out
}

func nodeSubSuffix(n *flow.SliceNode) string {
	if n.Sub == "" {
		return ""
	}
	return "[" + n.Sub + "]"
}

// uniqueExcerpt renders the source lines of a scenario's unique blocks,
// clipped to the naming prompt's budget (150 lines — advisory naming needs
// the distinguishing logic, not the whole slice). Returns the excerpt and
// the line count it carries.
func uniqueExcerpt(blocks []flow.LineBlock, lines []string) (string, int) {
	const maxLines = 150
	var sb strings.Builder
	n := 0
	for _, blk := range blocks {
		if n >= maxLines {
			break
		}
		for l := blk.Start; l <= blk.End && n < maxLines; l++ {
			if l < 1 || l > len(lines) {
				continue
			}
			sb.WriteString(lines[l-1])
			sb.WriteString("\n")
			n++
		}
	}
	return sb.String(), n
}

// excerptLines totals the line count of a block list.
func excerptLines(blocks []flow.LineBlock) int {
	n := 0
	for _, b := range blocks {
		n += b.End - b.Start + 1
	}
	return n
}

// deterministicSuggestion picks draft defaults without any model: the best
// semantic token source wins — a cursor query's name (cur_sample_item_hist →
// GetSampleItemHist), then the first response field (FML_SAMPLE_ITEM_DATE →
// GetSampleItemDate), then the first read, then the fallback key. The one home
// for census-shaped naming: candidates and scenario slices feed it alike.
func deterministicSuggestion(queryIDs, adds, gets []string, fallback string) aiSuggestion {
	name := ""
	for _, id := range queryIDs {
		if len(id) > 4 && strings.EqualFold(id[:4], "cur_") {
			name = "Get" + common.CamelGo(id[4:])
			break
		}
	}
	if name == "" {
		for _, src := range [][]string{adds, gets} {
			for _, fld := range src {
				fld = strings.ToUpper(fld)
				fld = strings.TrimPrefix(fld, "FML_")
				if camel := common.CamelGo(fld); camel != "" {
					name = "Get" + camel
					break
				}
			}
			if name != "" {
				break
			}
		}
	}
	if name == "" {
		name = fallback
	}
	sug := aiSuggestion{Name: name, Route: "/" + kebabName(name), Deterministic: true}
	sug.Methods = map[string]methodPinSuggestion{}
	return sug
}

// kebabName renders a Go name as a route segment ("GetSampleItemHist" →
// "sample-item-hist").
func kebabName(name string) string {
	var sb strings.Builder
	for i, r := range name {
		if 'A' <= r && r <= 'Z' {
			if i > 0 {
				sb.WriteByte('-')
			}
			sb.WriteRune(r - 'A' + 'a')
			continue
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

func aiNameOne(ctx context.Context, log *slog.Logger, client llm.Client, b budget.Budget, f *ir.File, cond *ir.Condition, queriesByID map[string]*ir.Query, lines []string, rec *audit.Recorder) (aiSuggestion, error) {
	return aiNameOneWithOptions(ctx, log, client, b, f, cond, queriesByID, lines, rec, nameOptions{})
}

func aiNameOneWithOptions(ctx context.Context, log *slog.Logger, client llm.Client, b budget.Budget, f *ir.File, cond *ir.Condition, queriesByID map[string]*ir.Query, lines []string, rec *audit.Recorder, opts nameOptions) (aiSuggestion, error) {
	prefix := conditionNamePromptPrefix(f, cond, queriesByID, lines)
	sug, err := runNameBatches(ctx, log, client, b, f, rec, nameBatchSpec{
		baseName:        fmt.Sprintf("c%d", cond.Index),
		allIDs:          cond.QueryIDs,
		queriesByID:     queriesByID,
		promptPrefix:    prefix,
		requireEndpoint: true,
		opts:            opts,
	})
	if err != nil {
		return aiSuggestion{}, err
	}
	log.Debug("ai naming proposal", "condition", cond.Index, "name", sug.Name)
	return sug, nil
}

func conditionNamePromptPrefix(f *ir.File, cond *ir.Condition, queriesByID map[string]*ir.Query, lines []string) string {
	var sb strings.Builder
	sb.WriteString("Endpoint branch (legacy C):\n\n")
	sb.WriteString(branchSlice(lines, cond.StartLine, cond.EndLine) + "\n\n")
	if strings.TrimSpace(cond.Expr) != "" {
		fmt.Fprintf(&sb, "Branch condition: %s (kind=%s, lines %d-%d)\n", oneLine(cond.Expr), cond.Kind, cond.StartLine, cond.EndLine)
	}
	if len(cond.FlagVars) > 0 {
		fmt.Fprintf(&sb, "Flag variables in predicate: %s\n", strings.Join(cond.FlagVars, ", "))
	}
	gets, adds, errs := flow.Census(cond)
	fmt.Fprintf(&sb, "Branch conditions inside slice: top-level predicate %q; nested branches/conditions preserved in the legacy source excerpt above\n", oneLine(cond.Expr))
	fmt.Fprintf(&sb, "Request fields read (all): %s\n", listOrNone(gets))
	fmt.Fprintf(&sb, "Response fields written (all): %s\n", listOrNone(adds))
	if len(errs) > 0 {
		fmt.Fprintf(&sb, "Error response writes: %s\n", listOrNone(errs))
	}
	var dml []string
	for _, id := range cond.QueryIDs {
		if q := queriesByID[id]; q != nil && q.Type != ir.QuerySelectSingle && q.Type != ir.QuerySelectMulti {
			dml = append(dml, id)
		}
	}
	if len(cond.QueryIDs) > 0 {
		fmt.Fprintf(&sb, "Query census (all %d queries, compact): %s\n", len(cond.QueryIDs), compactQueryList(cond.QueryIDs, queriesByID))
	}
	fmt.Fprintf(&sb, "Transactional presence: DML queries=%s\n", listOrNone(dml))
	return sb.String()
}

func listOrNone(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}

// querySignature renders a compact metadata signature for a query (kind,
// tables, row shape, binds) — the model sees this alongside SQL.
func querySignature(q *ir.Query) string {
	if q == nil {
		return "unknown"
	}
	var parts []string
	if q.Type != "" {
		parts = append(parts, "type="+string(q.Type))
	}
	if len(q.Tables) > 0 {
		parts = append(parts, "tables="+strings.Join(q.Tables, ","))
	}
	if len(q.RowShape) > 0 {
		parts = append(parts, "row=["+strings.Join(q.RowShape, ",")+"]")
	}
	if len(q.Binds) > 0 {
		parts = append(parts, "binds="+strings.Join(q.Binds, ","))
	}
	if q.CursorName != "" {
		parts = append(parts, "cursor="+q.CursorName)
	}
	if q.Type.IsDML() {
		parts = append(parts, "dml=true")
	}
	return strings.Join(parts, " ")
}

// compactQueryList renders ids with compact metadata (no SQL).
func compactQueryList(ids []string, queriesByID map[string]*ir.Query) string {
	if len(ids) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		q := queriesByID[id]
		if q == nil {
			parts = append(parts, id+"[unknown]")
			continue
		}
		kind := string(q.Type)
		if kind == "" {
			kind = "?"
		}
		parts = append(parts, id+"["+kind+"; "+querySignature(q)+"]")
	}
	return strings.Join(parts, "; ")
}

func dedupeQueryIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// partitionQueryBatches splits ids deterministically into batches of at most
// maxQueriesPerBatch, also respecting the prompt budget when configured
// (large SQL never pushes a batch past the ceiling if one-query batches are
// still viable).
func partitionQueryBatches(ids []string, queriesByID map[string]*ir.Query, b budget.Budget) [][]string {
	ids = dedupeQueryIDs(ids)
	if len(ids) == 0 {
		return nil
	}
	maxTokens := 0
	if b.MaxPromptTokens > 0 {
		maxTokens = b.MaxPromptTokens - 1500
		if maxTokens < 256 {
			maxTokens = 256
		}
	}
	var batches [][]string
	var cur []string
	curTokens := 0
	flush := func() {
		if len(cur) > 0 {
			batches = append(batches, cur)
			cur = nil
			curTokens = 0
		}
	}
	for _, id := range ids {
		cost := 20
		if q := queriesByID[id]; q != nil {
			cost += b.Count(oneLine(q.SQL)) + b.Count(querySignature(q))
		}
		if len(cur) > 0 && (len(cur) >= maxQueriesPerBatch || (maxTokens > 0 && curTokens+cost > maxTokens)) {
			flush()
		}
		cur = append(cur, id)
		curTokens += cost
	}
	flush()
	return batches
}

// buildQueryBatchSection renders the current batch (full SQL + signature)
// and compact metadata for all other endpoint queries (so the model sees the
// complete query list without naming ids owned by another batch).
func buildQueryBatchSection(batchIDs, allIDs []string, queriesByID map[string]*ir.Query) string {
	var sb strings.Builder
	if len(batchIDs) == 0 {
		sb.WriteString("\nQueries in THIS batch: none — return an empty dbMethods array and valid endpoint name/route.\n")
		return sb.String()
	}
	sb.WriteString("\nQueries in THIS batch (name EVERY id below exactly once in dbMethods; never omit, duplicate, or invent an id):\n")
	inBatch := map[string]bool{}
	for _, id := range batchIDs {
		inBatch[id] = true
		q := queriesByID[id]
		if q == nil {
			fmt.Fprintf(&sb, "- %s (unknown query — not in IR)\n", id)
			continue
		}
		fmt.Fprintf(&sb, "- %s (%s) signature: %s\n  SQL: %s\n", id, q.Type, querySignature(q), oneLine(q.SQL))
	}
	var rest []string
	for _, id := range allIDs {
		if !inBatch[id] {
			rest = append(rest, id)
		}
	}
	if len(rest) > 0 {
		sb.WriteString("\nOther queries in this endpoint (compact metadata only — do NOT return dbMethods entries for these in this batch; they are named in other batches):\n")
		sb.WriteString(compactQueryList(rest, queriesByID))
		sb.WriteString("\n")
	}
	return sb.String()
}

type nameBatchSpec struct {
	baseName        string
	allIDs          []string
	queriesByID     map[string]*ir.Query
	promptPrefix    string
	requireEndpoint bool
	opts            nameOptions
}

// runNameBatches executes one naming seam call per query batch, applying the
// strict parse/coverage gate to each. A batch response must name every id in
// that batch exactly once with valid identifiers; the merged suggestion
// carries the first batch's endpoint name/route and the union of method pins.
// Any failed batch fails the whole suggestion so callers take their
// deterministic fallback.
func runNameBatches(ctx context.Context, log *slog.Logger, client llm.Client, b budget.Budget, f *ir.File, rec *audit.Recorder, spec nameBatchSpec) (aiSuggestion, error) {
	allIDs := dedupeQueryIDs(spec.allIDs)
	batches := partitionQueryBatches(allIDs, spec.queriesByID, b)
	if len(batches) == 0 {
		batches = [][]string{{}}
	}
	merged := aiSuggestion{Methods: map[string]methodPinSuggestion{}}
	for bi, batch := range batches {
		section := buildQueryBatchSection(batch, allIDs, spec.queriesByID)
		prompt := spec.promptPrefix + section
		callName := spec.baseName
		if len(batches) > 1 {
			callName = fmt.Sprintf("%s_b%d", spec.baseName, bi+1)
		}
		parseFn := parseStoreNameJSON
		if spec.requireEndpoint {
			parseFn = parseNameJSON
		}
		seamIn := llm.SeamInput{
			Unit: f.Entry, Kind: "discover", Name: callName,
			Audit: rec, Client: client, Budget: b,
			MaxRetries:  1,
			Temperature: 0.2,
			Prompt: func(_ string, _ []string) (string, []llm.Message) {
				return prompt, []llm.Message{{Role: "system", Content: aiNameSystem}, {Role: "user", Content: prompt}}
			},
			Gate: func(content string) []string {
				if _, perr := parseFn(content, batch); perr != nil {
					return []string{perr.Error()}
				}
				return nil
			},
		}
		applyNamingLLM(spec.opts.llm, &seamIn)
		content, _, _, err := llm.RunSeam(ctx, seamIn)
		if err != nil {
			return aiSuggestion{}, fmt.Errorf("naming batch %d/%d (%s): %w", bi+1, len(batches), callName, err)
		}
		sug, perr := parseFn(content, batch)
		if perr != nil {
			return aiSuggestion{}, perr // unreachable: the gate validated this content
		}
		if bi == 0 {
			merged.Name = sug.Name
			merged.Route = sug.Route
		} else {
			if merged.Name == "" {
				merged.Name = sug.Name
			} else if sug.Name != "" && sug.Name != merged.Name {
				log.Debug("naming batch proposed a different endpoint name — keeping first batch",
					"unit", spec.baseName, "batch", bi+1, "kept", merged.Name, "ignored", sug.Name)
			}
			if merged.Route == "" {
				merged.Route = sug.Route
			} else if sug.Route != "" && sug.Route != merged.Route {
				log.Debug("naming batch proposed a different route — keeping first batch",
					"unit", spec.baseName, "batch", bi+1, "kept", merged.Route, "ignored", sug.Route)
			}
		}
		for id, pin := range sug.Methods {
			merged.Methods[id] = pin
		}
	}
	if !spec.opts.rowPins {
		clearRowPins(&merged)
	}
	return merged, nil
}

func clearRowPins(sug *aiSuggestion) {
	for id, pin := range sug.Methods {
		if pin.Row != "" {
			pin.Row = ""
			sug.Methods[id] = pin
		}
	}
}

// parseNameJSON extracts the JSON object from the model output (fence- or
// prose-tolerant via llm.JSONObject) and strictly validates it: endpoint
// name/route are valid, every allowed query id appears in dbMethods exactly
// once with a valid exported Go method name (row optional; when present it
// must be a valid exported Go identifier), and unknown/duplicate/invalid ids
// are rejected.
func parseNameJSON(content string, allowedQueryIDs []string) (aiSuggestion, error) {
	return parseNameJSONMode(content, allowedQueryIDs, true)
}

// parseStoreNameJSON is parseNameJSON for the db-method-only pass: endpoint
// name/route may be empty, but every query id still needs strict coverage.
func parseStoreNameJSON(content string, allowedQueryIDs []string) (aiSuggestion, error) {
	return parseNameJSONMode(content, allowedQueryIDs, false)
}

func parseNameJSONMode(content string, allowedQueryIDs []string, requireEndpoint bool) (aiSuggestion, error) {
	obj := llm.JSONObject(content)
	if obj == "" {
		return aiSuggestion{}, fmt.Errorf("no JSON object in the response")
	}
	var raw struct {
		Name      string `json:"name"`
		Route     string `json:"route"`
		DBMethods []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			Row  string `json:"row"`
		} `json:"dbMethods"`
	}
	if err := json.Unmarshal([]byte(obj), &raw); err != nil {
		return aiSuggestion{}, fmt.Errorf("parsing naming JSON: %w", err)
	}
	sug := aiSuggestion{Methods: map[string]methodPinSuggestion{}}
	switch {
	case raw.Name == "":
		if requireEndpoint {
			return aiSuggestion{}, fmt.Errorf("missing endpoint name")
		}
	case !token.IsIdentifier(raw.Name) || !token.IsExported(raw.Name):
		return aiSuggestion{}, fmt.Errorf("endpoint name %q is not a valid exported Go identifier", raw.Name)
	default:
		sug.Name = raw.Name
	}
	switch {
	case raw.Route == "":
		if requireEndpoint {
			return aiSuggestion{}, fmt.Errorf("missing endpoint route")
		}
	case plan.ValidRoute(raw.Route) != nil:
		return aiSuggestion{}, fmt.Errorf("endpoint route %q: %v", raw.Route, plan.ValidRoute(raw.Route))
	default:
		sug.Route = raw.Route
	}

	allowedOrder := dedupeQueryIDs(allowedQueryIDs)
	allowed := make(map[string]bool, len(allowedOrder))
	for _, id := range allowedOrder {
		allowed[id] = true
	}
	seen := map[string]bool{}
	for _, m := range raw.DBMethods {
		if m.ID == "" {
			return aiSuggestion{}, fmt.Errorf("dbMethods entry has an empty id")
		}
		if !allowed[m.ID] {
			return aiSuggestion{}, fmt.Errorf("dbMethods id %q is not referenced by this batch", m.ID)
		}
		if seen[m.ID] {
			return aiSuggestion{}, fmt.Errorf("dbMethods id %q returned more than once", m.ID)
		}
		if !token.IsIdentifier(m.Name) || !token.IsExported(m.Name) {
			return aiSuggestion{}, fmt.Errorf("dbMethods[%q].name %q is not a valid exported Go identifier", m.ID, m.Name)
		}
		pin := methodPinSuggestion{Name: m.Name}
		if m.Row != "" {
			if !token.IsIdentifier(m.Row) || !token.IsExported(m.Row) {
				return aiSuggestion{}, fmt.Errorf("dbMethods[%q].row %q is not a valid exported Go identifier", m.ID, m.Row)
			}
			pin.Row = m.Row
		}
		seen[m.ID] = true
		sug.Methods[m.ID] = pin
	}
	var missing []string
	for _, id := range allowedOrder {
		if !seen[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		return aiSuggestion{}, fmt.Errorf("named %d/%d queries; missing query id(s): %s",
			len(seen), len(allowedOrder), strings.Join(missing, ", "))
	}
	return sug, nil
}

// branchSlice slices the 1-based inclusive line range out of the source.
func branchSlice(lines []string, from, to int) string {
	if from < 1 {
		from = 1
	}
	if to > len(lines) {
		to = len(lines)
	}
	if from > to {
		return ""
	}
	return strings.Join(lines[from-1:to], "\n")
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
