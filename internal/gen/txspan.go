package gen

import (
	"regexp"
	"strings"

	"tux-migration-tool/internal/budget"
	"tux-migration-tool/internal/common"
	"tux-migration-tool/internal/flow"
	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/plan"
)

// Transaction-span propagation helpers (G-SCEN6 follow-up). The flow scenario
// census marks only DML queries with ScenarioQuery.Tx; a read inside the same
// begin→commit span still executes on the transaction handle. These helpers
// recover span membership from the scenario's TxSpans (and, for condition
// endpoints without a scenario slice, from the source tx call sites), so the
// Go emitter can emit the tx read template and route every call in the span
// through utils.ExecTransaction without editing flow/plan.

var (
	txBeginCallRe  = regexp.MustCompile(`(?i)\b(?:tpbegin|fn_[A-Za-z0-9_]*(?:begintran|begin_tran)[A-Za-z0-9_]*)\s*\(`)
	txCommitCallRe = regexp.MustCompile(`(?i)\b(?:tpcommit|fn_[A-Za-z0-9_]*(?:committran|commit_tran)[A-Za-z0-9_]*)\s*\(`)
)

// queryTx resolves whether a query executes on a transaction handle: a
// plan-voted DML unit keeps its vote, and any query (read or DML) whose site
// lies inside a live begin→commit span is tx-marked.
func (s *Service) queryTx(queryKey string, q *ir.Query, unitTx bool) bool {
	// Plan's unvoted default (dmlTxOf) is true for every unit of a condition
	// endpoint, including reads; it only means "legacy tx default" for DML.
	// Reads are tx only when an actual begin→commit span encloses them.
	if q != nil && q.Type.IsDML() && q.Type != ir.QueryMerge && unitTx {
		return true
	}
	if q == nil {
		return false
	}
	return s.queryInTxSpan(queryKey, q)
}

// queryInTxSpan reports whether the query's site(s) fall inside a live
// begin→commit span of any endpoint owning it.
func (s *Service) queryInTxSpan(queryKey string, q *ir.Query) bool {
	if q == nil {
		return false
	}
	sites := querySiteLines(q)
	for _, e := range s.Mapping.Endpoints {
		if !s.endpointOwnsQuery(e, queryKey, q, sites) {
			continue
		}
		if sc := s.ScenarioOf(e.Name); sc != nil {
			if s.scenarioMarksTx(sc, queryKey, q, sites) {
				return true
			}
		}
		c := s.conditionOf(e)
		if c == nil {
			continue
		}
		if s.sourceTxCovers(c.StartLine, c.EndLine, sites) {
			return true
		}
	}
	return false
}

// scenarioMarksTx checks the scenario's per-query Tx vote against the
// query's identity. Span coverage is intentionally not read from
// sc.TxSpans: flow's linear begin→commit pairing stops at the first commit
// even when a branch has an early commit and another path commits much
// later. The caller unions this vote with the corrected source span model
// (sourceTxCovers), which understands early commits as conservative live
// spans rather than one linear pair.
func (s *Service) scenarioMarksTx(sc *flow.Scenario, queryKey string, q *ir.Query, sites []int) bool {
	if sc == nil {
		return false
	}
	for _, sq := range sc.Queries {
		if !sq.Tx {
			continue
		}
		if queryIDMatches(sq.ID, queryKey, q) {
			return true
		}
	}
	return false
}

func queryIDMatches(scenID, queryKey string, q *ir.Query) bool {
	if scenID == "" {
		return false
	}
	if _, canon := canonicalQueryKey(queryKey, q); scenID == canon {
		return true
	}
	if q != nil {
		if scenID == q.ID {
			return true
		}
		if q.DuplicateOf != "" && scenID == q.DuplicateOf {
			return true
		}
	}
	return false
}

// canonicalQueryKey returns the query's canonical id (duplicate-resolved)
// for matching against scenario entries.
func canonicalQueryKey(queryKey string, q *ir.Query) (string, string) {
	if q == nil {
		return queryKey, queryKey
	}
	if q.DuplicateOf == "" {
		return q.ID, q.ID
	}
	if alias := canonicalAliasID(queryKey, q); alias != "" {
		return q.ID, alias
	}
	return q.ID, q.DuplicateOf
}

func querySiteLines(q *ir.Query) []int {
	if q == nil {
		return nil
	}
	seen := map[int]bool{}
	var out []int
	add := func(n int) {
		if n > 0 && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	add(q.StartLine)
	add(q.EndLine)
	for _, l := range q.Sites {
		add(l)
	}
	return out
}

// endpointOwnsQuery mirrors plan's endpoint query resolution: explicit
// condition QueryIDs first, else line overlap; scenario endpoints include
// their scenario query IDs when the condition slice is synthesized.
func (s *Service) endpointOwnsQuery(e plan.Endpoint, queryKey string, q *ir.Query, sites []int) bool {
	c := s.conditionOf(e)
	if c == nil {
		return false
	}
	ids := c.QueryIDs
	if len(ids) == 0 {
		for _, mq := range s.Main.Queries {
			if mq.StartLine >= c.StartLine && mq.StartLine <= c.EndLine {
				ids = append(ids, mq.ID)
			}
		}
	}
	_, canon := canonicalQueryKey(queryKey, q)
	for _, id := range ids {
		if id == q.ID || id == canon || (q.DuplicateOf != "" && id == q.DuplicateOf) {
			return true
		}
	}
	if c.QueryIDs == nil {
		for _, line := range sites {
			if c.StartLine <= line && line <= c.EndLine {
				return true
			}
		}
	}
	// Scenario slices can be synthesized from a whole-body endpoint; defer
	// to the scenario query list as a final ownership signal.
	if sc := s.ScenarioOf(e.Name); sc != nil {
		for _, sq := range sc.Queries {
			if queryIDMatches(sq.ID, queryKey, q) {
				return true
			}
		}
	}
	return false
}

// sourceTxSpans scans source lines for paired tx begin/commit call sites.
//
// Pairing is intentionally conservative about early commits: a transaction
// that has an early commit inside one branch (whose path exits) and another
// commit on the continuing path remains live until the last commit before
// the next begin. The old linear stack pairing closed the span at the first
// commit and emitted every post-early-commit DML/read as autocommit even
// though it was still inside the transaction on the surviving path. Aborts
// never close a span; a begin without any commit opens no span.
//
// [from,to] limits the returned spans to those overlapping the endpoint's
// source range, but pairing itself scans the whole function so a begin in a
// shared preamble before `from` still covers queries inside the range.
func (s *Service) sourceTxSpans(from, to int) [][2]int {
	if strings.TrimSpace(s.source) == "" {
		return nil
	}
	lines := stripCCommentLines(s.sourceLines())
	if from < 1 {
		from = 1
	}
	if to > len(lines) || to <= 0 {
		to = len(lines)
	}
	if from > to {
		return nil
	}
	var begins, commits []int
	for n := 1; n <= len(lines); n++ {
		line := lines[n-1]
		if txBeginCallRe.MatchString(line) {
			begins = append(begins, n)
		}
		if txCommitCallRe.MatchString(line) {
			commits = append(commits, n)
		}
	}
	var spans [][2]int
	for i, b := range begins {
		nextBegin := len(lines) + 1
		if i+1 < len(begins) {
			nextBegin = begins[i+1]
		}
		lastCommit := 0
		for _, c := range commits {
			if c > b && c < nextBegin {
				lastCommit = c
			}
		}
		if lastCommit == 0 {
			continue
		}
		if lastCommit < from || b > to {
			continue
		}
		spans = append(spans, [2]int{b, lastCommit})
	}
	return spans
}

// stripCCommentLines removes // and /* */ comments from all source lines,
// carrying block-comment state across lines. Literals are respected so a
// `//` or `/*` inside a string/char literal does not start a comment.
func stripCCommentLines(lines []string) []string {
	out := make([]string, len(lines))
	inBlock := false
	for i, raw := range lines {
		var b strings.Builder
		inQuote := byte(0)
		for j := 0; j < len(raw); j++ {
			c := raw[j]
			if inBlock {
				if c == '*' && j+1 < len(raw) && raw[j+1] == '/' {
					inBlock = false
					j++
				}
				continue
			}
			if inQuote != 0 {
				b.WriteByte(c)
				if c == '\\' && j+1 < len(raw) {
					j++
					b.WriteByte(raw[j])
					continue
				}
				if c == inQuote {
					inQuote = 0
				}
				continue
			}
			switch {
			case c == '\'' || c == '"':
				inQuote = c
				b.WriteByte(c)
			case c == '/' && j+1 < len(raw) && raw[j+1] == '/':
				j = len(raw)
			case c == '/' && j+1 < len(raw) && raw[j+1] == '*':
				inBlock = true
				j++
			default:
				b.WriteByte(c)
			}
		}
		out[i] = b.String()
	}
	return out
}

func (s *Service) sourceTxCovers(from, to int, sites []int) bool {
	spans := s.sourceTxSpans(from, to)
	for _, sp := range spans {
		for _, line := range sites {
			if sp[0] < line && line < sp[1] {
				return true
			}
		}
	}
	return false
}

// endpointHasTx reports whether any query owned by endpoint runs on a
// transaction handle: an in-span read/DML or the legacy condition-endpoint
// DML default. It is the hook the controller renderer uses to choose
// controller_method_tx.
func (s *Service) endpointHasTx(endpoint string) bool {
	e := s.endpointOf(endpoint)
	if e == nil {
		return false
	}
	c := s.conditionOf(*e)
	if c == nil {
		return false
	}
	ids := c.QueryIDs
	if len(ids) == 0 {
		if sc := s.ScenarioOf(endpoint); sc != nil {
			for _, sq := range sc.Queries {
				ids = append(ids, sq.ID)
			}
		}
	}
	if len(ids) == 0 {
		for _, q := range s.Main.Queries {
			if c.ContainsLine(q.StartLine) {
				ids = append(ids, q.ID)
			}
		}
	}
	isScenario := e.ScenarioRef != "" || e.ScenarioFilter != ""
	for _, id := range ids {
		q := s.Query(id)
		if q == nil {
			q = s.queryByRawID(id)
		}
		if q == nil {
			continue
		}
		if s.queryInTxSpan(id, q) {
			return true
		}
		if !isScenario && q.Type.IsDML() {
			return true
		}
	}
	// A scenario's tx spans may be the only evidence for a synthesized query
	// id list.
	if sc := s.ScenarioOf(endpoint); sc != nil && len(sc.TxSpans) > 0 {
		return true
	}
	if s.sourceTxSpans(c.StartLine, c.EndLine) != nil {
		return true
	}
	return false
}

func (s *Service) queryByRawID(id string) *ir.Query {
	if s.Main == nil {
		return nil
	}
	for _, q := range s.Main.Queries {
		if q.ID == id {
			return q
		}
	}
	return nil
}

// propagateCallTx propagates tx membership onto every planned store call in a
// branch: all reads/DML inside a live begin→commit span carry the tx handle,
// not only the plan-voted DML. The deterministic renderer calls this after
// BranchCalls/StoreCallsFor; StoreCallsFor's prompt path keeps its legacy
// DML-only vote until the prompt owner wires the same helper.
func (s *Service) propagateCallTx(queries []*ir.Query, calls map[string]budget.DBCall, p *plan.Plan) {
	if len(calls) == 0 {
		return
	}
	unitTx := map[string]bool{}
	if p != nil {
		for _, u := range p.Units {
			if u.Kind != plan.KindDBMethod || len(u.QueryIDs) == 0 {
				continue
			}
			unitTx[u.QueryIDs[0]] = u.Tx
		}
	}
	for id, call := range calls {
		// BranchCalls rebases source line numbers to the branch slice; tx
		// span membership must use the original IR query with absolute lines.
		q := s.Query(id)
		if q == nil {
			q = s.queryByRawID(id)
		}
		if q == nil {
			for _, cand := range queries {
				if cand != nil && (cand.ID == id || cand.ID == callIDForQuery(id, cand)) {
					q = cand
					break
				}
			}
		}
		if q == nil {
			continue
		}
		canonKey := id
		if q.DuplicateOf != "" {
			canonKey = canonicalAliasID(id, q)
		}
		tx := unitTx[id] || unitTx[canonKey]
		if s.queryTx(id, q, tx) {
			call.Tx = common.GoTx
			calls[id] = call
		}
	}
}

// propagateCallTxIDs is the query-id-list form used by fn helpers.
func (s *Service) propagateCallTxIDs(ids []string, calls map[string]budget.DBCall, p *plan.Plan) {
	var qs []*ir.Query
	for _, id := range ids {
		if q := s.Query(id); q != nil {
			qs = append(qs, q)
		}
	}
	s.propagateCallTx(qs, calls, p)
}

func callIDForQuery(id string, q *ir.Query) string {
	if q == nil {
		return id
	}
	return q.ID
}

// QueryUsesTx is the exported integration seam for callers outside gen
// (prompt/renderer owners): it answers whether q runs on a tx handle, using
// the plan's DML vote plus scenario/source tx-span membership for every query
// type.
func (s *Service) QueryUsesTx(queryKey string, q *ir.Query, unitTx bool) bool {
	return s.queryTx(queryKey, q, unitTx)
}

// PropagateCallTx is the exported form of the deterministic renderer's tx
// post-pass: mark every store call in the map whose query runs on tx.
func (s *Service) PropagateCallTx(queries []*ir.Query, calls map[string]budget.DBCall, p *plan.Plan) {
	s.propagateCallTx(queries, calls, p)
}
