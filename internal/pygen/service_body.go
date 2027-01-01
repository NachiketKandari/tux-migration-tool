package pygen

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"tux-migration-tool/internal/batchflow"
	"tux-migration-tool/internal/pred"
	"tux-migration-tool/internal/pyplan"
	"tux-migration-tool/internal/pystmt"
)

// The two body markers classify the translated result for pygentest. A body
// with any remaining reason-coded TODO is PARTIAL: it must not be executed as
// a finished service. A body with none is TRANSLATED and the lifecycle tier
// may run it.
const (
	partialMarker    = "tuxconv:PARTIAL service body"
	translatedMarker = "tuxconv:TRANSLATED service body"
)

// serviceBody renders the entry function's statement tree as Python. It is
// the P3 emitter: SQLRef sites keep their source order, and if/else, loops,
// transaction blocks, SQLCODE guards and the expression subset the corpus
// uses are translated rather than guessed.
//
// It returns false when the plan has no statement unit or no entry function,
// so the caller can keep the existing placeholder/LLM path.
func translatedBody(p *pyplan.Plan) (string, bool) {
	if p == nil || p.Unit == nil {
		return "", false
	}
	fn := entryFunc(p)
	if fn == nil {
		return "", false
	}
	e := &svcEmitter{
		p:             p,
		methods:       map[string]pyplan.RepoMethod{},
		byQuery:       map[string]pyplan.RepoMethod{},
		guards:        map[int]batchflow.GuardView{},
		dateMath:      map[string]pyplan.DateMathStmt{},
		sprintfFormat: map[string]string{},
		sprintfArgs:   map[string][]string{},
		constStrings:  map[string]string{},
	}
	for _, m := range p.Repo {
		e.methods[m.Name] = m
	}
	for _, d := range p.DateMath {
		if d.QueryID != "" {
			e.dateMath[d.QueryID] = d
		}
	}
	if p.Flow != nil {
		for _, v := range p.Flow.Guards.Views {
			e.guards[v.Line] = v
		}
		for _, q := range p.Flow.Queries {
			name := p.CallName(q.ID)
			if m, ok := e.methods[name]; ok {
				e.byQuery[q.ID] = m
			}
		}
	}

	var code strings.Builder
	e.indent = 2
	e.line(&code, "_rowcount = 0")
	e.line(&code, "_sqlcode = 0")
	if usesIdent(fn.Stmts, "argv") || usesIdent(fn.Stmts, "argc") {
		// The legacy entry read positional argv. The converted entry point is
		// keyword-driven, so expose the one invocation-level argument as a
		// one-element argv instead of leaving an undefined Python name.
		e.line(&code, "argv = [None, process_date]  # legacy positional arguments")
		e.line(&code, "argc = len(argv)")
	}
	e.emitList(&code, fn.Stmts)
	if e.endsWithReturn(&code) {
		// The source's own exit(0)/return already produced the method's
		// result; nothing to append.
	} else {
		e.line(&code, "return self._result(\"SUCCESS\")")
	}

	var b strings.Builder
	fmt.Fprintf(&b, "    def %s(self", p.Entrypoint)
	for _, prm := range fn.Params {
		switch strings.ToLower(prm.Name) {
		case "argc", "argv":
			continue
		}
		fmt.Fprintf(&b, ", %s: Any = None", pystmt.PyName(prm.Name))
	}
	b.WriteString(", process_date: Any = None, workers: int = 1) -> BatchResult:\n")
	b.WriteString("        \"\"\"Deterministic service body translated from the source (P3).\n\n")
	b.WriteString("        Statements keep their source order. Every repository call is placed\n")
	b.WriteString("        at its own source site; conditions, loops and transaction blocks are\n")
	b.WriteString("        translated from the statement IR. Any construct the translator does\n")
	b.WriteString("        not recognise is visible as a tuxconv:TODO marker, never dropped.\n")
	b.WriteString("        \"\"\"\n")
	if e.todos == 0 {
		fmt.Fprintf(&b, "        # %s — %d statement(s), no open translation gaps\n",
			translatedMarker, e.statements)
	} else {
		fmt.Fprintf(&b, "        # %s — %d statement(s), %d translation gap(s)\n",
			partialMarker, e.statements, e.todos)
	}
	b.WriteString(code.String())
	return b.String(), true
}

func entryFunc(p *pyplan.Plan) *pystmt.Func {
	if p.Unit == nil {
		return nil
	}
	entry := ""
	if p.Flow != nil {
		entry = p.Flow.Entry
	}
	for i := range p.Unit.Funcs {
		if strings.EqualFold(p.Unit.Funcs[i].Name, entry) {
			return &p.Unit.Funcs[i]
		}
	}
	if entry == "" && len(p.Unit.Funcs) > 0 {
		return &p.Unit.Funcs[0]
	}
	return nil
}

// svcEmitter walks one function's statement tree. It keeps only the state a
// translation needs to stay syntactically and semantically honest: nesting,
// loop/switch context (for break/continue), the last SQL result (for guard
// arms), and the TODO count.
type svcEmitter struct {
	p        *pyplan.Plan
	methods  map[string]pyplan.RepoMethod
	byQuery  map[string]pyplan.RepoMethod
	guards   map[int]batchflow.GuardView
	dateMath map[string]pyplan.DateMathStmt

	// sprintfFormat/sprintfArgs remember the shell command a later
	// `system(var)` executes, so a `nohup bat_*` hand-off becomes a
	// call_batch(detached) instead of an anonymous run_script.
	sprintfFormat map[string]string
	sprintfArgs   map[string][]string
	// constStrings remembers simple string constants (`c_flag = 'U'`) so a
	// later seam call can branch on the actual value instead of a default.
	constStrings map[string]string

	indent     int
	statements int
	todos      int
	seams      int

	loopDepth       int
	switchDepth     int
	switchLoopDepth int
	lastRow         bool
	lastSQL         *sqlContext
}

// sqlContext is the most recent repository call. Guards are not always
// adjacent to their query (the corpus logs the row count before testing
// SQLCODE), so the emitter remembers the call and consumes the next guard
// view as its contract instead of re-deriving ownership from adjacency.
type sqlContext struct {
	line    int
	method  pyplan.RepoMethod
	queryID string
	row     bool
	policy  string
	guarded bool
}

func (e *svcEmitter) line(b *strings.Builder, format string, args ...any) {
	b.WriteString(strings.Repeat("    ", e.indent))
	fmt.Fprintf(b, format, args...)
	b.WriteByte('\n')
}

func (e *svcEmitter) comment(b *strings.Builder, format string, args ...any) {
	e.line(b, "# "+format, args...)
}

// todoAt emits one loud, reason-coded gap and counts it. Every caller that
// cannot translate a construct must route through here; that is what keeps
// the PARTIAL marker truthful.
func (e *svcEmitter) todoAt(b *strings.Builder, reason, text string, line int) {
	e.todos++
	e.line(b, "# tuxconv:TODO[%s]: source %d — %s", reason, line, text)
}

func (e *svcEmitter) emitList(b *strings.Builder, stmts []pystmt.Stmt) {
	for i := 0; i < len(stmts); i++ {
		s := &stmts[i]
		e.statements++
		if kind, ok := transactionMarker(s); ok {
			switch kind {
			case txBegin:
				end := findTransactionEnd(stmts, i+1)
				if end < 0 {
					e.todoAt(b, "transaction", "begin without a matching commit in this block: "+oneLine(s.Text), s.Span.StartLine)
					continue
				}
				e.comment(b, "legacy transaction opens at source %d", s.Span.StartLine)
				e.line(b, "with self.repo.transaction():")
				e.indent++
				e.emitList(b, stmts[i+1:end])
				e.indent--
				e.comment(b, "legacy transaction closes at source %d", stmts[end].Span.StartLine)
				i = end
				continue
			case txEnd:
				e.comment(b, "legacy transaction marker at source %d — the repository context owns commit/rollback", s.Span.StartLine)
				continue
			}
		}
		if s.Kind == pystmt.SQLRef && s.QueryID != "" {
			if i+1 < len(stmts) && e.guardAt(&stmts[i+1]) {
				e.emitGuardedSQL(b, s, &stmts[i+1])
				i++
				continue
			}
			e.emitSQL(b, s)
			continue
		}
		// A guard view can sit after logging/assignment statements. The
		// nearest repository call owns it; dropping the dead error arm is the
		// same contract the adjacent path applies.
		if s.Kind == pystmt.If && e.guardAt(s) && e.lastSQL != nil &&
			!e.lastSQL.guarded && !e.lastSQL.row && e.lastSQL.line < s.Span.StartLine {
			e.guardComment(b, s, "the repository raises on a driver failure")
			e.lastSQL.guarded = true
			continue
		}
		e.emitStmt(b, s)
	}
}

// ---------------------------------------------------------------------------
// Transactions
// ---------------------------------------------------------------------------

type txKind int

const (
	txNone txKind = iota
	txBegin
	txEnd
)

// transactionMarker recognises the legacy transaction calls, both as bare
// statements and as the `if (tpbegin(…) == -1)` error-handling shape. The
// `if` body is the legacy error path; the repository raises on failure, so
// the block boundary is the meaningful part and the body is not emitted.
func transactionMarker(s *pystmt.Stmt) (txKind, bool) {
	raw := strings.ToLower(strings.Join(strings.Fields(s.CondText+" "+s.Text), " "))
	// C allows a space between a callee and its `(` — `tpbegin (…)` is the
	// spelling in two of the reference batches.
	squash := strings.ReplaceAll(raw, " ", "")
	switch {
	case strings.Contains(squash, "fn_equ_begintran"):
		return txBegin, true
	case strings.Contains(squash, "fn_equ_committran"), strings.Contains(squash, "fn_equ_aborttran"):
		return txEnd, true
	}
	if s.Kind == pystmt.SQLRef {
		if strings.Contains(raw, "exec sql commit") || strings.Contains(raw, "exec sql rollback") {
			return txEnd, true
		}
		return txNone, false
	}
	switch {
	case strings.Contains(squash, "tpbegin("):
		return txBegin, true
	case strings.Contains(squash, "tpcommit("), strings.Contains(squash, "tpabort("):
		return txEnd, true
	}
	return txNone, false
}

// findTransactionEnd returns the index of the marker that closes a block
// opened before `from`. A commit is preferred over an abort so an error-path
// `tpabort` inside the block cannot truncate it; nested begins are balanced.
func findTransactionEnd(stmts []pystmt.Stmt, from int) int {
	depth := 1
	abort := -1
	for i := from; i < len(stmts); i++ {
		kind, ok := transactionMarker(&stmts[i])
		if !ok {
			continue
		}
		switch kind {
		case txBegin:
			depth++
		case txEnd:
			depth--
			if depth != 0 {
				continue
			}
			text := strings.ToLower(stmts[i].Text + " " + stmts[i].CondText)
			if strings.Contains(text, "commit") || strings.Contains(text, "committran") {
				return i
			}
			if abort < 0 {
				abort = i
			}
		}
	}
	return abort
}

// ---------------------------------------------------------------------------
// SQL sites and guards
// ---------------------------------------------------------------------------

func (e *svcEmitter) guardAt(s *pystmt.Stmt) bool {
	if s == nil || s.Kind != pystmt.If {
		return false
	}
	if _, ok := e.guards[s.Span.StartLine]; ok {
		return true
	}
	// The guard census is query-oriented and misses a FETCH guard inside a
	// cursor's span (fn_helper.pc:138). The statement itself is still an
	// unambiguous SQLCODE test, so pair it by polarity rather than leaving
	// the cursor's break arm dead under `if False`.
	return pystmt.ClassifySQLCode(s.CondText) != pystmt.NotSQLCode
}

func (e *svcEmitter) methodFor(s *pystmt.Stmt) (pyplan.RepoMethod, bool) {
	if m, ok := e.byQuery[s.QueryID]; ok {
		return m, true
	}
	name := e.p.CallName(s.QueryID)
	m, ok := e.methods[name]
	return m, ok
}

func (e *svcEmitter) policy(queryID string) string {
	if e.p.Flow == nil {
		return ""
	}
	return string(e.p.Flow.Guards.ByQuery[queryID])
}

func (e *svcEmitter) emitSQL(b *strings.Builder, s *pystmt.Stmt) {
	if s.QueryID == "" {
		e.lastSQL = nil
		e.emitChoreography(b, s)
		return
	}
	m, ok := e.methodFor(s)
	if !ok {
		e.lastSQL = nil
		if d, ok := e.dateMath[s.QueryID]; ok {
			e.emitDateMath(b, s, d)
			return
		}
		e.todoAt(b, "sql-unmapped", oneLine(s.Text), s.Span.StartLine)
		return
	}
	e.emitSQLCall(b, s, m)
	if e.rowMethod(m) {
		// A row read that is not paired with a recognised SQLCODE guard still
		// has to move the fetched columns into their host variables; the
		// guard may be emitted as a separate statement below.
		e.emitRowFields(b, m)
	}
	e.lastSQL = &sqlContext{
		line: s.Span.StartLine, method: m, queryID: s.QueryID,
		row: e.rowMethod(m), policy: e.policy(s.QueryID),
	}
	e.lastRow = e.rowMethod(m)
}

// emitGuardedSQL translates the legacy `SQLCODE` contract at the call site.
// The repository already enforces the policy (raise or return None); this
// emitter supplies the arm the source executed on `NO_DATA_FOUND` and records
// the dropped cleanup arm rather than inventing it.
func (e *svcEmitter) emitGuardedSQL(b *strings.Builder, sql, guard *pystmt.Stmt) {
	m, ok := e.methodFor(sql)
	if !ok {
		e.emitSQL(b, sql)
		e.emitStmt(b, guard)
		return
	}
	policy := e.policy(sql.QueryID)
	kind := pystmt.ClassifySQLCode(guard.CondText)
	if policy == "" {
		// The census did not pair this site (a FETCH inside a cursor span).
		// The guard's polarity still states the contract: `!= 0` treats an
		// empty result as failure (the repo raises, the no-data arm breaks);
		// `!= NO_DATA_FOUND` treats it as success.
		switch kind {
		case pystmt.SQLCodeZero:
			policy = "strict"
		case pystmt.SQLCodeTolerant, pystmt.SQLCodeNoData:
			policy = "tolerant_no_rows"
		}
	}
	row := e.rowMethod(m)
	e.lastSQL = &sqlContext{
		line: sql.Span.StartLine, method: m, queryID: sql.QueryID,
		row: row, policy: policy, guarded: true,
	}
	if !row {
		e.emitSQLCall(b, sql, m)
		e.lastRow = false
		e.guardComment(b, guard, "the repository raises on a driver failure")
		return
	}

	if kind == pystmt.SQLCodeNoData {
		if policy == "strict" {
			e.line(b, "row = None")
			e.line(b, "try:")
			e.indent++
			e.emitSQLCall(b, sql, m)
			e.indent--
			e.line(b, "except NoRowsError:")
			e.indent++
			if len(guard.Body) == 0 {
				e.line(b, "pass")
			} else {
				e.emitList(b, guard.Body)
			}
			e.indent--
		} else {
			e.emitSQLCall(b, sql, m)
			e.line(b, "if row is None:")
			e.indent++
			if len(guard.Body) == 0 {
				e.line(b, "pass")
			} else {
				e.emitList(b, guard.Body)
			}
			e.indent--
		}
		e.emitRowFields(b, m)
		e.line(b, "_rowcount = 1 if row is not None else 0")
		e.lastRow = true
		return
	}

	if policy == "strict" {
		e.line(b, "row = None")
		e.line(b, "try:")
		e.indent++
		e.emitSQLCall(b, sql, m)
		e.indent--
		e.line(b, "except NoRowsError:")
		e.indent++
		arm := noDataArm(guard)
		if arm != nil && len(arm.Body) > 0 {
			e.emitList(b, arm.Body)
		} else {
			e.line(b, "raise")
		}
		e.indent--
	} else {
		e.emitSQLCall(b, sql, m)
	}
	e.emitRowFields(b, m)
	e.line(b, "_rowcount = 1 if row is not None else 0")
	e.lastRow = true
	if policy != "strict" {
		e.guardComment(b, guard, "tolerant guard: an empty result is not an error")
	}
}

func (e *svcEmitter) guardComment(b *strings.Builder, guard *pystmt.Stmt, why string) {
	v := e.guards[guard.Span.StartLine]
	policy := string(v.Policy)
	if policy == "" {
		policy = "unclassified"
	}
	e.comment(b, "tuxconv:GUARD[%s] source %d-%d — %s", policy, v.Line, v.EndLine, why)
	if len(guard.Body) > 0 {
		e.comment(b, "  legacy error arm at source %d-%d is not emitted (the repository exception path owns it)",
			guard.Body[0].Span.StartLine, guard.Body[len(guard.Body)-1].Span.EndLine)
	}
}

func noDataArm(guard *pystmt.Stmt) *pystmt.Stmt {
	if guard == nil {
		return nil
	}
	if pystmt.ClassifySQLCode(guard.CondText) == pystmt.SQLCodeNoData {
		return guard
	}
	for i := range guard.Body {
		if pystmt.ClassifySQLCode(guard.Body[i].CondText) == pystmt.SQLCodeNoData {
			return &guard.Body[i]
		}
	}
	return nil
}

func (e *svcEmitter) rowMethod(m pyplan.RepoMethod) bool {
	return m.Kind == "fetch" || len(m.RowShape) > 0
}

// emitSQLCall renders the repository call. A row read is `row = …`; a DML
// with an OUT bind assigns the bind; a count-returning DML assigns
// `_rowcount`, which is what `sqlca.sqlerrd[2]` becomes.
func (e *svcEmitter) emitSQLCall(b *strings.Builder, s *pystmt.Stmt, m pyplan.RepoMethod) {
	call := "self.repo." + m.Name + "(" + bindArgs(m.Binds) + ")"
	switch {
	case e.rowMethod(m):
		e.line(b, "row = %s  # source %s", call, spanText(s.Span))
		e.line(b, "_sqlcode = 0 if row is not None else 100")
	case len(m.OutBinds) > 0:
		e.line(b, "%s = %s  # source %s", pystmt.PyName(m.OutBinds[0]), call, spanText(s.Span))
		e.line(b, "_rowcount = 1  # RETURNING OUT bind: the repository returns the value, not a count")
		e.line(b, "_sqlcode = 0")
	default:
		e.line(b, "_rowcount = %s  # source %s", call, spanText(s.Span))
		e.line(b, "_sqlcode = 0")
	}
}

// emitDateMath renders a `FROM DUAL` scalar the repository does not own.
// Only the corpus's scalar shape is translated (ROUND/NVL/arithmetic over
// binds); calendar functions and anything else stay a reason-coded TODO.
func (e *svcEmitter) emitDateMath(b *strings.Builder, s *pystmt.Stmt, d pyplan.DateMathStmt) {
	if len(d.Binds) == 0 {
		e.todoAt(b, "date-math", "no bind to receive the value: "+oneLine(d.SQL), s.Span.StartLine)
		return
	}
	exprs, ok := dateMathExprs(d.SQL)
	if !ok || len(exprs) != len(d.Binds) {
		e.todoAt(b, "date-math", fmt.Sprintf("%d target(s) / %d translated expression(s): %s",
			len(d.Binds), len(exprs), oneLine(d.SQL)), s.Span.StartLine)
		return
	}
	if len(exprs) == 1 {
		e.line(b, "%s = %s  # source %s — %s",
			pystmt.PyName(d.Binds[0]), exprs[0], spanText(s.Span), d.Op)
	} else {
		targets := make([]string, len(d.Binds))
		for i, name := range d.Binds {
			targets[i] = pystmt.PyName(name)
		}
		e.line(b, "(%s) = (%s)  # source %s — %s",
			strings.Join(targets, ", "), strings.Join(exprs, ", "), spanText(s.Span), d.Op)
	}
	e.line(b, "_rowcount = 1")
	e.lastRow = false
}

var (
	dualSelect = regexp.MustCompile(`(?is)\bselect\s+(.*?)\s+from\s+dual\b`)
	bindRef    = regexp.MustCompile(`:([A-Za-z_][A-Za-z0-9_]*)`)
	dateTodo   = regexp.MustCompile(`(?i)\b(sysdate|to_date|to_char|last_day|next_day|add_months|decode|trunc|sign)\s*\(`)
)

// dateMathExpr is the single-value form of dateMathExprs, kept for callers
// that only ever see a one-column DUAL select.
func dateMathExpr(sql string) (string, bool) {
	exprs, ok := dateMathExprs(sql)
	if !ok || len(exprs) != 1 {
		return "", false
	}
	return exprs[0], true
}

// dateMathExprs translates each top-level select item of a FROM DUAL scalar.
// The corpus has one-bind (ROUND only) and many-bind (NVL(ROUND(...),0))
// forms; each expression must have its own target.
func dateMathExprs(sql string) ([]string, bool) {
	m := dualSelect.FindStringSubmatch(sql)
	if len(m) != 2 {
		return nil, false
	}
	items := splitTopLevel(m[1], ',')
	if len(items) == 0 {
		return nil, false
	}
	exprs := make([]string, 0, len(items))
	for _, item := range items {
		expr := strings.TrimSpace(item)
		expr = bindRef.ReplaceAllStringFunc(expr, func(ref string) string {
			return pystmt.PyName(ref[1:])
		})
		if dateTodo.MatchString(expr) {
			return nil, false
		}
		expr = roundFold.ReplaceAllString(expr, "round(")
		expr = nvlFold.ReplaceAllString(expr, "_nvl(")
		for _, call := range funcCall.FindAllStringSubmatch(expr, -1) {
			switch strings.ToLower(call[1]) {
			case "round", "abs", "_nvl":
			default:
				return nil, false
			}
		}
		exprs = append(exprs, strings.Join(strings.Fields(expr), " "))
	}
	return exprs, true
}

// splitTopLevel splits on a separator outside parentheses, so `round(a,2)`
// stays one item in a seven-column select list.
func splitTopLevel(s string, sep rune) []string {
	var out []string
	depth, start := 0, 0
	for i, r := range s {
		if r == sep && depth == 0 {
			out = append(out, strings.TrimSpace(s[start:i]))
			start = i + 1
			continue
		}
		switch r {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		}
	}
	out = append(out, strings.TrimSpace(s[start:]))
	return out
}

var funcCall = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_]*)\s*\(`)

var roundFold = regexp.MustCompile(`(?i)\bround\s*\(`)

var nvlFold = regexp.MustCompile(`(?i)\bnvl\s*\(`)

func (e *svcEmitter) emitRowFields(b *strings.Builder, m pyplan.RepoMethod) {
	if len(m.RowShape) == 0 {
		return
	}
	// Pro*C leaves INTO/FETCH host variables unchanged when no row arrives.
	// Assign only inside the not-None arm so a tolerant query keeps the
	// default the source set immediately before it (e.g. the source's item_status = 'N').
	e.line(b, "if row is not None:")
	e.indent++
	for i, name := range m.RowShape {
		e.line(b, "%s = row[%d] if len(row) > %d else None", pystmt.PyName(name), i, i)
	}
	e.indent--
}

func (e *svcEmitter) emitChoreography(b *strings.Builder, s *pystmt.Stmt) {
	text := strings.ToLower(s.Text)
	switch {
	case strings.Contains(text, "truncate"):
		// A truncate without a query id is the first half of a rebuild pair.
		// The repository method performs both halves at the INSERT site, so a
		// second call here would truncate twice.
		e.comment(b, "source %d: TRUNCATE folded into the rebuild call at its INSERT site", s.Span.StartLine)
	case strings.Contains(text, "include"):
		e.comment(b, "source %d: schema declaration consumed at analysis", s.Span.StartLine)
	case strings.Contains(text, "exec sql prepare"), strings.Contains(text, "exec sql deallocate"):
		// Dynamic SQL's PREPARE half: the statement text is the repository
		// constant, and the EXECUTE site is the mapped call below it.
		e.comment(b, "source %d: dynamic SQL preparation is owned by the repository method", s.Span.StartLine)
	case strings.Contains(text, "exec sql commit"), strings.Contains(text, "exec sql rollback"):
		e.comment(b, "source %d: the repository context owns commit/rollback", s.Span.StartLine)
	case strings.Contains(text, "declare "), strings.Contains(text, "exec sql open"),
		strings.Contains(text, "exec sql close"):
		// Never echo the statement text: a cursor DECLARE embeds the SELECT
		// and its table names, and the constant is the only place SQL lives.
		e.comment(b, "source %d: cursor choreography — the repository method owns the cursor", s.Span.StartLine)
	default:
		e.todoAt(b, "sql", oneLine(s.Text), s.Span.StartLine)
	}
}

// ---------------------------------------------------------------------------
// Statements
// ---------------------------------------------------------------------------

func (e *svcEmitter) emitStmt(b *strings.Builder, s *pystmt.Stmt) {
	switch s.Kind {
	case pystmt.SQLRef:
		e.emitSQL(b, s)
	case pystmt.Decl:
		e.emitDecl(b, s)
	case pystmt.Assign:
		e.emitAssign(b, s)
	case pystmt.Call:
		e.emitCall(b, s)
	case pystmt.If:
		e.emitIf(b, s)
	case pystmt.While:
		e.emitWhile(b, s)
	case pystmt.For:
		e.emitFor(b, s)
	case pystmt.DoWhile:
		e.emitDoWhile(b, s)
	case pystmt.Switch:
		e.emitSwitch(b, s)
	case pystmt.Break:
		e.emitBreak(b, s)
	case pystmt.Continue:
		if e.loopDepth > 0 {
			e.line(b, "continue")
		} else {
			e.todoAt(b, "continue", "no enclosing Python loop", s.Span.StartLine)
		}
	case pystmt.Return:
		e.emitReturn(b, s)
	case pystmt.KindExpr:
		r := pystmt.RenderExpr(s.RHS)
		if r.OK() {
			e.line(b, "%s", r.Text)
			return
		}
		e.todoAt(b, "expr", strings.Join(r.TODOs, "; ")+" — "+oneLine(s.Text), s.Span.StartLine)
	default:
		e.todoAt(b, "stmt", oneLine(s.Text), s.Span.StartLine)
	}
}

func (e *svcEmitter) emitDecl(b *strings.Builder, s *pystmt.Stmt) {
	names := s.Names
	if len(names) == 0 && s.Name != "" {
		names = []string{s.Name}
	}
	if len(names) == 0 {
		e.todoAt(b, "decl", oneLine(s.Text), s.Span.StartLine)
		return
	}
	init := e.declInit(s)
	for _, name := range names {
		id := pystmt.PyName(name)
		if id == "_" {
			e.todoAt(b, "decl", oneLine(s.Text), s.Span.StartLine)
			continue
		}
		e.line(b, "%s = %s", id, init)
	}
}

// declInit gives a local a safe, typed starting value. C locals are
// technically indeterminate, but the corpus assigns before use on every
// converted path; a typed zero keeps the generated body executable without
// pretending an expression exists where the source has none.
func (e *svcEmitter) declInit(s *pystmt.Stmt) string {
	if s.Initializer != nil {
		r := pystmt.RenderExpr(s.Initializer)
		if r.OK() {
			return r.Text
		}
	}
	t := strings.ToLower(s.Name)
	if strings.Contains(s.Text, "*") {
		return "None"
	}
	// A C array is not a scalar: indexing it is the whole point. Emit a list
	// of the declared length (numeric) or an empty list, so `x[i] = …` is
	// valid Python instead of an int-subscript TypeError.
	if isCharArray(t) {
		return `""`
	}
	if n, ok := arrayCount(s.Text); ok {
		if isNumericType(t) {
			return "[0] * " + strconv.Itoa(n)
		}
		return "[]"
	}
	if strings.Contains(s.Text, "[") {
		return "[]"
	}
	switch {
	case isCharArray(t):
		return `""`
	case strings.Contains(t, "double"), strings.Contains(t, "float"):
		return "0.0"
	case isNumericType(t):
		return "0"
	default:
		return "None"
	}
}

func isCharArray(t string) bool {
	return strings.Contains(t, "char") || strings.Contains(t, "varchar")
}

func isNumericType(t string) bool {
	return strings.Contains(t, "int") || strings.Contains(t, "long") ||
		strings.Contains(t, "short") || strings.Contains(t, "size_t") ||
		strings.Contains(t, "unsigned")
}

var arrayDeclRE = regexp.MustCompile(`\[\s*(\d+)\s*\]`)

func arrayCount(text string) (int, bool) {
	m := arrayDeclRE.FindStringSubmatch(text)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n <= 0 || n > 100000 {
		return 0, false
	}
	return n, true
}

func (e *svcEmitter) emitAssign(b *strings.Builder, s *pystmt.Stmt) {
	if s.LHS == nil {
		e.todoAt(b, "assign", oneLine(s.Text), s.Span.StartLine)
		return
	}
	lhs := pystmt.RenderExpr(s.LHS)
	if !lhs.OK() {
		e.todoAt(b, "assign-lhs", strings.Join(lhs.TODOs, "; ")+" — "+oneLine(s.Text), s.Span.StartLine)
		return
	}
	if e.seamAssign(b, lhs.Text, s) {
		return
	}
	switch s.Op {
	case "++":
		e.line(b, "%s += 1", lhs.Text)
		return
	case "--":
		e.line(b, "%s -= 1", lhs.Text)
		return
	}
	rhs := pystmt.RenderExpr(s.RHS)
	if !rhs.OK() {
		e.todoAt(b, "assign", strings.Join(rhs.TODOs, "; ")+" — "+oneLine(s.Text), s.Span.StartLine)
		return
	}
	if s.LHS.Kind == pystmt.ExprIdent && s.RHS.Kind == pystmt.ExprLit {
		if lit, ok := pystmt.LiteralText(s.RHS); ok {
			e.constStrings[s.LHS.Name] = lit
		}
	}
	op := s.Op
	if op == "" {
		op = "="
	}
	e.line(b, "%s %s %s", lhs.Text, op, rhs.Text)
}

func (e *svcEmitter) emitIf(b *strings.Builder, s *pystmt.Stmt) {
	s = e.hoistConditionAssign(b, s)
	e.line(b, "if %s:", e.cond(b, s))
	e.indent++
	if len(s.Body) == 0 {
		e.line(b, "pass")
	} else {
		e.emitList(b, s.Body)
	}
	e.indent--
	e.emitElse(b, s.Else)
}

func (e *svcEmitter) emitElse(b *strings.Builder, list []pystmt.Stmt) {
	if len(list) == 0 {
		return
	}
	if len(list) == 1 && list[0].Kind == pystmt.If && list[0].Chain == pystmt.ChainElseIf {
		arm := e.hoistConditionAssign(b, &list[0])
		e.line(b, "elif %s:", e.cond(b, arm))
		e.indent++
		if len(list[0].Body) == 0 {
			e.line(b, "pass")
		} else {
			e.emitList(b, list[0].Body)
		}
		e.indent--
		e.emitElse(b, list[0].Else)
		return
	}
	if len(list) == 1 && list[0].Kind == pystmt.If && list[0].Chain == pystmt.ChainElse {
		// A plain `else` is carried as an If with an empty condition; its
		// Body is the else block, not another nested branch.
		e.line(b, "else:")
		e.indent++
		if len(list[0].Body) == 0 {
			e.line(b, "pass")
		} else {
			e.emitList(b, list[0].Body)
		}
		e.indent--
		e.emitElse(b, list[0].Else)
		return
	}
	e.line(b, "else:")
	e.indent++
	e.emitList(b, list)
	e.indent--
}

// cond renders a branch condition. SQLCODE guards that reached here without
// a paired query are converted to their Python meaning where that meaning is
// known, and marked otherwise.
func (e *svcEmitter) cond(b *strings.Builder, s *pystmt.Stmt) string {
	if pystmt.IsDebugCond(s.CondText) {
		return "logger.isEnabledFor(logging.DEBUG)"
	}
	if expr, ok := lifecycleCondition(s.CondText); ok {
		e.comment(b, "tuxconv:SEAM[lifecycle] source %d — the Tuxedo runtime's own init/term is not available in-process", s.Span.StartLine)
		return expr
	}
	if expr, ok := e.seamCondition(s); ok {
		e.comment(b, "tuxconv:SEAM[external] source %d — external call in condition", s.Span.StartLine)
		return expr
	}
	if s.Cond == nil || s.Cond.Kind == pred.KindRaw {
		// The condition parser keeps a call-with-arguments opaque in some
		// corpus shapes. Try the parsed text before declaring the seam
		// unknown, so `tpacall(...) == -1` still becomes `.ok`.
		parsed := pred.Parse(s.CondText)
		probe := *s
		probe.Cond = &parsed
		if expr, ok := e.seamCondition(&probe); ok {
			e.comment(b, "tuxconv:SEAM[external] source %d — external call in condition", s.Span.StartLine)
			return expr
		}
	}
	switch pystmt.ClassifySQLCode(s.CondText) {
	case pystmt.SQLCodeNoData:
		if e.lastRow {
			return "row is None"
		}
		e.todoAt(b, "guard", "NO_DATA_FOUND arm without a row read: "+s.CondText, s.Span.StartLine)
		return "False"
	case pystmt.SQLCodeZero:
		// A real driver failure raises from the repository; an empty result
		// is handled by the row contract. The legacy arm is already covered.
		e.comment(b, "tuxconv:GUARD source %d — %s is enforced by the repository", s.Span.StartLine, s.CondText)
		return "False"
	case pystmt.SQLCodeTolerant, pystmt.SQLCodeNotNoData:
		e.comment(b, "tuxconv:GUARD source %d — %s is enforced by the repository", s.Span.StartLine, s.CondText)
		return "False"
	case pystmt.SQLCodeZeroInverted:
		return "True"
	}
	if s.Cond != nil {
		r := pystmt.RenderCond(s.Cond)
		if !r.OK() {
			e.todoAt(b, "cond", strings.Join(r.TODOs, "; ")+" — "+s.CondText, s.Span.StartLine)
			return "False"
		}
		return r.Text
	}
	r := pystmt.RenderCondText(s.CondText)
	if !r.OK() {
		e.todoAt(b, "cond", strings.Join(r.TODOs, "; ")+" — "+s.CondText, s.Span.StartLine)
		return "False"
	}
	return r.Text
}

// hoistConditionAssign rewrites C's assignment-inside-condition
// (`if ((p = alloc()) == NULL)`) into an assignment statement followed by a
// condition on the assigned name. Python has no assignment expression with
// this shape, so emitting the C tree verbatim is a syntax error.
func (e *svcEmitter) hoistConditionAssign(b *strings.Builder, s *pystmt.Stmt) *pystmt.Stmt {
	lhs, rhs, cond, ok := splitConditionAssign(s.CondText)
	if !ok {
		return s
	}
	r := pystmt.RenderExprText(rhs)
	if !r.OK() {
		e.todoAt(b, "assign-in-cond", strings.Join(r.TODOs, "; ")+" — "+oneLine(s.CondText), s.Span.StartLine)
		return s
	}
	e.line(b, "%s = %s  # legacy assignment inside a condition", lhs, r.Text)
	parsed := pred.Parse(cond)
	s2 := *s
	s2.CondText = cond
	s2.Cond = &parsed
	return &s2
}

var condAssignRE = regexp.MustCompile(`\(\s*([A-Za-z_][A-Za-z0-9_]*)\s*=`)

// splitConditionAssign finds the first `(<ident> = <rhs>)` group and returns
// the name, the right-hand side, and the condition with the group replaced by
// the name. It deliberately handles only a simple identifier on the left; a
// compound target stays untouched.
func splitConditionAssign(text string) (lhs, rhs, cond string, ok bool) {
	loc := condAssignRE.FindStringSubmatchIndex(text)
	if loc == nil {
		return "", "", "", false
	}
	open := loc[0]
	lhs = text[loc[2]:loc[3]]
	// The regexp matches `=` too; reject `==`.
	eq := loc[1] - 1
	if eq+1 < len(text) && text[eq+1] == '=' {
		return "", "", "", false
	}
	depth, quote := 0, byte(0)
	close := -1
	for i := open; i < len(text); i++ {
		c := text[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				close = i
			}
		}
		if close >= 0 {
			break
		}
	}
	if close < 0 {
		return "", "", "", false
	}
	inner := text[open+1 : close]
	eq = strings.Index(inner, "=")
	if eq < 0 {
		return "", "", "", false
	}
	rhs = strings.TrimSpace(inner[eq+1:])
	if rhs == "" {
		return "", "", "", false
	}
	cond = text[:open] + lhs + text[close+1:]
	return lhs, rhs, cond, true
}

func (e *svcEmitter) emitWhile(b *strings.Builder, s *pystmt.Stmt) {
	if m, idx, ok := e.iteratorLoop(s); ok {
		e.emitIteratorLoop(b, s, m, idx)
		return
	}
	if isUnbounded(s.CondText) {
		e.comment(b, "tuxconv:CAP[source %d]: the legacy loop has no bound; it exits via its own break", s.Span.StartLine)
		e.line(b, "_iterations = 0")
		e.line(b, "while True:")
		e.indent++
		e.line(b, "_iterations += 1")
		e.line(b, "if _iterations > 1_000_000:")
		e.indent++
		e.line(b, `raise RuntimeError("tuxconv: legacy unbounded loop exceeded 1_000_000 iterations at source %d")`, s.Span.StartLine)
		e.indent--
	} else {
		e.line(b, "while %s:", e.cond(b, s))
		e.indent++
	}
	e.loopDepth++
	if len(s.Body) == 0 {
		e.line(b, "pass")
	} else {
		e.emitList(b, s.Body)
	}
	e.loopDepth--
	e.indent--
}

// iteratorLoop recognizes the corpus cursor shape: an unbounded `while(1)`
// whose first SQL statement is a SELECT_MULTI repository fetch. That method
// returns an iterator (the repository owns the cursor), so the service must
// iterate it, not call it once per synthetic row. The source's FETCH guard is
// satisfied by the iterator ending, so its no-data arm is not re-emitted.
func (e *svcEmitter) iteratorLoop(s *pystmt.Stmt) (pyplan.RepoMethod, int, bool) {
	if !isUnbounded(s.CondText) {
		return pyplan.RepoMethod{}, 0, false
	}
	for i := range s.Body {
		st := &s.Body[i]
		if st.Kind != pystmt.SQLRef || st.QueryID == "" {
			continue
		}
		m, ok := e.methodFor(st)
		if !ok || m.QueryKind != "SELECT_MULTI" {
			return pyplan.RepoMethod{}, 0, false
		}
		return m, i, true
	}
	return pyplan.RepoMethod{}, 0, false
}

func (e *svcEmitter) emitIteratorLoop(b *strings.Builder, s *pystmt.Stmt, m pyplan.RepoMethod, idx int) {
	sql := &s.Body[idx]
	guardIdx := -1
	if idx+1 < len(s.Body) && e.guardAt(&s.Body[idx+1]) {
		guardIdx = idx + 1
	}
	e.line(b, "for row in self.repo.%s(%s):  # source %s — cursor iterator",
		m.Name, bindArgs(m.Binds), spanText(sql.Span))
	e.indent++
	e.loopDepth++
	// The source clears its host variables before the FETCH. Emit that
	// pre-fetch prologue first, then unpack the row the iterator yielded;
	// doing it in the other order would wipe every fetched value.
	for i := 0; i < idx; i++ {
		e.emitStmt(b, &s.Body[i])
	}
	e.emitRowFields(b, m)
	e.line(b, "_rowcount = 1")
	e.lastRow = true
	var body []pystmt.Stmt
	for i := idx + 1; i < len(s.Body); i++ {
		if i == guardIdx {
			continue
		}
		body = append(body, s.Body[i])
	}
	if len(body) == 0 {
		e.line(b, "pass")
	} else {
		e.emitList(b, body)
	}
	e.loopDepth--
	e.indent--
}

func (e *svcEmitter) emitDoWhile(b *strings.Builder, s *pystmt.Stmt) {
	e.line(b, "while True:")
	e.indent++
	e.loopDepth++
	if len(s.Body) == 0 {
		e.line(b, "pass")
	} else {
		e.emitList(b, s.Body)
	}
	e.loopDepth--
	r := pystmt.RenderCond(s.Cond)
	if !r.OK() {
		e.todoAt(b, "cond", strings.Join(r.TODOs, "; ")+" — "+s.CondText, s.Span.StartLine)
		e.line(b, "break")
	} else {
		e.line(b, "if not (%s):", r.Text)
		e.indent++
		e.line(b, "break")
		e.indent--
	}
	e.indent--
}

// emitFor prefers a real Python range when the C header is the counted shape.
// An unrecognised header is not silently turned into a range: the body is
// emitted once under a TODO so the site stays visible.
func (e *svcEmitter) emitFor(b *strings.Builder, s *pystmt.Stmt) {
	if v, start, stop, ok := countedFor(s); ok {
		e.line(b, "for %s in range(%s, %s):", v, start, stop)
		e.indent++
		e.loopDepth++
		if len(s.Body) == 0 {
			e.line(b, "pass")
		} else {
			e.emitList(b, s.Body)
		}
		e.loopDepth--
		e.indent--
		return
	}
	e.todoAt(b, "for", oneLine(s.Text)+" — loop header not recognised", s.Span.StartLine)
	e.line(b, "for _ in range(1):")
	e.indent++
	e.loopDepth++
	if len(s.Body) == 0 {
		e.line(b, "pass")
	} else {
		e.emitList(b, s.Body)
	}
	e.loopDepth--
	e.indent--
}

func (e *svcEmitter) emitSwitch(b *strings.Builder, s *pystmt.Stmt) {
	cond := pystmt.RenderCond(s.Cond)
	if !cond.OK() {
		e.todoAt(b, "switch", strings.Join(cond.TODOs, "; ")+" — "+oneLine(s.Text), s.Span.StartLine)
	}
	if cond.Text == "" {
		cond.Text = "None"
	}
	// A `default` may appear anywhere in C; Python's else must be last. The
	// reorder is safe only because an arm without break is already marked as
	// a fallthrough gap and not translated.
	arms := append([]pystmt.Arm(nil), s.Arms...)
	var def *pystmt.Arm
	for i := range arms {
		if arms[i].IsDefault {
			def = &arms[i]
			arms = append(arms[:i], arms[i+1:]...)
			break
		}
	}
	first := true
	emitArm := func(arm *pystmt.Arm, header string) {
		e.line(b, "%s", header)
		e.indent++
		e.switchDepth++
		saved := e.switchLoopDepth
		e.switchLoopDepth = e.loopDepth
		body := arm.Body
		if n := len(body); n > 0 && body[n-1].Kind == pystmt.Break {
			body = body[:n-1]
		} else if n > 0 {
			e.todoAt(b, "switch-fallthrough", "arm ends without break; Python does not fall through", arm.Span.StartLine)
		}
		if len(body) == 0 {
			e.line(b, "pass")
		} else {
			e.emitList(b, body)
		}
		e.switchLoopDepth = saved
		e.switchDepth--
		e.indent--
	}
	for i := range arms {
		arm := &arms[i]
		label := pystmt.RenderExprText(arm.Label)
		if !label.OK() {
			e.todoAt(b, "case", strings.Join(label.TODOs, "; ")+" — "+arm.Label, arm.Span.StartLine)
		}
		if first {
			emitArm(arm, fmt.Sprintf("if %s == %s:", cond.Text, label.Text))
			first = false
		} else {
			emitArm(arm, fmt.Sprintf("elif %s == %s:", cond.Text, label.Text))
		}
	}
	if def != nil {
		if first {
			emitArm(def, "if True:")
		} else {
			emitArm(def, "else:")
		}
		first = false
	}
	if len(s.Arms) == 0 {
		e.todoAt(b, "switch", "no arms found: "+oneLine(s.Text), s.Span.StartLine)
	}
}

func (e *svcEmitter) emitBreak(b *strings.Builder, s *pystmt.Stmt) {
	if e.switchDepth > 0 && e.loopDepth == e.switchLoopDepth {
		e.comment(b, "source %d: legacy break leaves the switch, not a loop", s.Span.StartLine)
		return
	}
	if e.loopDepth > 0 {
		e.line(b, "break")
		return
	}
	e.todoAt(b, "break", "no enclosing Python loop or translated switch", s.Span.StartLine)
}

func (e *svcEmitter) emitReturn(b *strings.Builder, s *pystmt.Stmt) {
	if s.RHS == nil {
		e.line(b, `return self._result("SUCCESS")`)
		return
	}
	r := pystmt.RenderExpr(s.RHS)
	if !r.OK() {
		e.todoAt(b, "return", strings.Join(r.TODOs, "; ")+" — "+oneLine(s.Text), s.Span.StartLine)
	}
	// A legacy `return 0` / `return -1` is a status code. The service's
	// entrypoint contract is a mapping, so keep the code in the mapping
	// rather than returning a bare int the runner cannot read.
	if n, ok := simpleInt(r.Text); ok {
		if n == 0 {
			e.line(b, `return self._result("SUCCESS")`)
		} else {
			e.line(b, `return self._result("FAILED", error="legacy exit %d")`, n)
		}
		return
	}
	e.line(b, `return self._result("SUCCESS", value=%s)`, r.Text)
}

// simpleInt reads a rendered integer literal, including the renderer's
// parenthesised unary spelling (`-(1)`).
func simpleInt(text string) (int, bool) {
	t := strings.ReplaceAll(text, " ", "")
	t = strings.ReplaceAll(t, "(", "")
	t = strings.ReplaceAll(t, ")", "")
	n, err := strconv.Atoi(t)
	return n, err == nil
}

// endsWithReturn keeps the emitter from appending a synthetic success result
// after a body whose last statement already returns.
func (e *svcEmitter) endsWithReturn(code *strings.Builder) bool {
	lines := strings.Split(strings.TrimRight(code.String(), "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		t := strings.TrimSpace(lines[i])
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		return strings.HasPrefix(t, "return ") || strings.HasPrefix(t, "raise ")
	}
	return false
}

// ---------------------------------------------------------------------------
// Calls
// ---------------------------------------------------------------------------

func (e *svcEmitter) emitCall(b *strings.Builder, s *pystmt.Stmt) {
	if e.emitSeamCall(b, s) {
		return
	}
	name := strings.ToLower(s.Name)
	switch name {
	case "userlog", "printf":
		e.emitLog(b, e.logLevel(s.Span.StartLine), s.Args, 0, s.Span.StartLine)
	case "fprintf":
		if len(s.Args) >= 2 {
			e.emitLog(b, e.logLevel(s.Span.StartLine), s.Args[1:], 0, s.Span.StartLine)
		} else {
			e.todoAt(b, "log", oneLine(s.Text), s.Span.StartLine)
		}
	case "errlog":
		e.emitErrlog(b, s)
	case "memset":
		if len(s.Args) > 0 {
			e.line(b, "%s = \"\"  # legacy MEMSET", e.arg(&s.Args[0]))
			return
		}
		e.todoAt(b, "fml", oneLine(s.Text), s.Span.StartLine)
	case "setnull":
		if len(s.Args) > 0 {
			// SETNULL sets the varchar's null flag; `.arr` keeps its bytes.
			// The generated locals are scalars, so normalize the value and
			// leave the contents in place.
			id := e.arg(&s.Args[0])
			e.line(b, "%s = _text(%s)  # legacy SETNULL (null flag; value retained)", id, id)
			return
		}
		e.todoAt(b, "fml", oneLine(s.Text), s.Span.StartLine)
	case "setlen":
		e.comment(b, "source %d: legacy SETLEN is length bookkeeping; Python strings carry their length", s.Span.StartLine)
	case "strcpy":
		e.emitStrCopy(b, s)
	case "strncpy":
		e.emitStrnCopy(b, s)
	case "strcat":
		if len(s.Args) >= 2 {
			e.line(b, "%s = _text(%s) + _text(%s)", e.arg(&s.Args[0]), e.arg(&s.Args[0]), e.arg(&s.Args[1]))
			return
		}
		e.todoAt(b, "fml", oneLine(s.Text), s.Span.StartLine)
	case "rtrim":
		if len(s.Args) > 0 {
			e.line(b, "%s = _text(%s).rstrip()", e.arg(&s.Args[0]), e.arg(&s.Args[0]))
			return
		}
		e.todoAt(b, "fml", oneLine(s.Text), s.Span.StartLine)
	case "sprintf", "snprintf":
		e.emitSprintf(b, s)
	case "exit":
		code := "0"
		if len(s.Args) > 0 {
			code = e.arg(&s.Args[0])
		}
		if code == "0" {
			e.line(b, `return self._result("SUCCESS")  # legacy exit(0)`)
		} else {
			e.line(b, `raise RuntimeError("legacy exit(%s) at source %d")`, code, s.Span.StartLine)
		}
	case "tpbegin", "tpcommit":
		e.comment(b, "source %d: legacy %s — repository transaction owns the boundary", s.Span.StartLine, s.Name)
	case "tpabort":
		e.line(b, `raise RuntimeError("legacy tpabort at source %d")`, s.Span.StartLine)
	case "tpopen", "tpclose", "tpterm", "tpinit":
		e.comment(b, "source %d: legacy Tuxedo lifecycle call %s", s.Span.StartLine, s.Name)
	case "tpfree":
		e.comment(b, "source %d: legacy tpfree — the Tuxedo buffer is owned by the seam", s.Span.StartLine)
	case "tpalloc":
		if len(s.Args) > 0 {
			// The assignment is handled by emitAssign; a bare tpalloc has no
			// sensible value to keep.
			e.comment(b, "source %d: legacy tpalloc — Tuxedo buffer has no Python equivalent", s.Span.StartLine)
			return
		}
		e.todoAt(b, "tuxedo", oneLine(s.Text), s.Span.StartLine)
	case "initbatdbglvl":
		e.comment(b, "source %d: legacy INITBATDBGLVL — logging is configured by the module logger", s.Span.StartLine)
	case "print_file_log":
		e.todoAt(b, "seam", "legacy print_file_log call: "+oneLine(s.Text), s.Span.StartLine)
	default:
		if strings.HasPrefix(name, "fn_") {
			e.todoAt(b, "seam", "legacy helper call: "+oneLine(s.Text), s.Span.StartLine)
			return
		}
		e.todoAt(b, "call", oneLine(s.Text), s.Span.StartLine)
	}
}

// logLevel honours the legacy DEBUG_MSG_LVL_* gate at the call site: a
// debug-gated userlog logs at DEBUG, everything else at INFO.
func (e *svcEmitter) logLevel(line int) string {
	if e.p != nil && e.p.Flow != nil {
		for i := range e.p.Flow.Logs {
			if e.p.Flow.Logs[i].Line == line && e.p.Flow.Logs[i].DebugGated {
				return "debug"
			}
		}
	}
	return "info"
}

func (e *svcEmitter) emitLog(b *strings.Builder, level string, args []pystmt.Expr, skip, line int) {
	if len(args) <= skip {
		e.todoAt(b, "log", "log call has no message", line)
		return
	}
	fmtExpr, ok := pystmt.LiteralString(&args[skip])
	if !ok {
		e.todoAt(b, "log", "log format is not a literal", line)
		return
	}
	msg := strconv.Quote(pystmt.Format(fmtExpr))
	rest := args[skip+1:]
	if len(rest) == 0 {
		e.line(b, "logger.%s(%s)", level, msg)
		return
	}
	parts := make([]string, 0, len(rest))
	for i := range rest {
		r := pystmt.RenderExpr(&rest[i])
		if !r.OK() {
			e.todoAt(b, "log-arg", strings.Join(r.TODOs, "; ")+" — "+oneLine(rest[i].String()), line)
		}
		parts = append(parts, r.Text)
	}
	e.line(b, "logger.%s(%s, %s)", level, msg, strings.Join(parts, ", "))
}

func (e *svcEmitter) emitErrlog(b *strings.Builder, s *pystmt.Stmt) {
	// errlog(service, code, text, user, session, message)
	// The code (an error code) selects SQLMSG/TPMSG at the legacy site; it is not a
	// severity taxonomy and is not carried into the generated log line.
	if len(s.Args) >= 6 {
		if _, ok := pystmt.LiteralString(&s.Args[1]); ok {
			msg := pystmt.RenderExpr(&s.Args[5])
			if msg.OK() {
				e.line(b, "logger.error(\"%%s\", %s)", msg.Text)
				return
			}
		}
	}
	if len(s.Args) >= 3 {
		msg := pystmt.RenderExpr(&s.Args[2])
		if msg.OK() {
			e.line(b, "logger.error(%s)", msg.Text)
			return
		}
	}
	e.todoAt(b, "errlog", oneLine(s.Text), s.Span.StartLine)
}

func (e *svcEmitter) emitStrCopy(b *strings.Builder, s *pystmt.Stmt) {
	if len(s.Args) >= 2 {
		if base, off, ok := hostString(&s.Args[1]); ok && off > 0 {
			e.line(b, "%s = _text(%s)[%d:]  # legacy strcpy from .arr+%d",
				e.arg(&s.Args[0]), base, off, off)
			return
		}
		e.line(b, "%s = %s  # legacy strcpy", e.arg(&s.Args[0]), e.arg(&s.Args[1]))
		return
	}
	e.todoAt(b, "fml", oneLine(s.Text), s.Span.StartLine)
}

func (e *svcEmitter) emitStrnCopy(b *strings.Builder, s *pystmt.Stmt) {
	if len(s.Args) >= 3 {
		n, nOK := literalInt(&s.Args[2])
		if base, off, ok := hostString(&s.Args[1]); ok && nOK {
			e.line(b, "%s = _text(%s)[%d:%d]  # legacy strncpy from .arr+%d",
				e.arg(&s.Args[0]), base, off, off+n, off)
			return
		}
		e.line(b, "%s = _text(%s)[:%s]  # legacy strncpy", e.arg(&s.Args[0]), e.arg(&s.Args[1]), e.arg(&s.Args[2]))
		return
	}
	if len(s.Args) >= 2 {
		e.line(b, "%s = %s  # legacy strncpy", e.arg(&s.Args[0]), e.arg(&s.Args[1]))
		return
	}
	e.todoAt(b, "fml", oneLine(s.Text), s.Span.StartLine)
}

// hostString recognises a C host string (`x.arr`) and a constant byte offset
// into it (`x.arr+8`). The corpus splits a fixed-width record id with exactly
// this shape; rendering it as `(x + 8)` would add eight to the value.
func hostString(e *pystmt.Expr) (base string, off int, ok bool) {
	if e == nil {
		return "", 0, false
	}
	if e.Kind == pystmt.ExprMember && strings.EqualFold(e.Name, "arr") &&
		e.L != nil && e.L.Kind == pystmt.ExprIdent {
		return pystmt.PyName(e.L.Name), 0, true
	}
	if e.Kind == pystmt.ExprBinary && e.Op == "+" && e.R != nil {
		if n, ok := literalInt(e.R); ok {
			if b, off, ok := hostString(e.L); ok {
				return b, off + n, true
			}
		}
	}
	return "", 0, false
}

func literalInt(e *pystmt.Expr) (int, bool) {
	if e == nil || e.Kind != pystmt.ExprLit {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(e.Text))
	return n, err == nil
}

func (e *svcEmitter) emitSprintf(b *strings.Builder, s *pystmt.Stmt) {
	if len(s.Args) < 2 {
		e.todoAt(b, "fml", oneLine(s.Text), s.Span.StartLine)
		return
	}
	format, ok := pystmt.LiteralString(&s.Args[1])
	if !ok {
		e.todoAt(b, "sprintf", oneLine(s.Text), s.Span.StartLine)
		return
	}
	msg := strconv.Quote(pystmt.Format(format))
	parts := make([]string, 0, len(s.Args)-2)
	for i := 2; i < len(s.Args); i++ {
		parts = append(parts, e.arg(&s.Args[i]))
	}
	lhs := e.arg(&s.Args[0])
	if isSimpleLocal(lhs) {
		e.sprintfFormat[lhs] = format
		e.sprintfArgs[lhs] = append([]string(nil), parts...)
	}
	// A dynamic SQL statement is the repository's constant, not a string the
	// service holds. Emitting it here would put table/column names back into
	// the service body (and the variable is never consumed by a repo call).
	if looksLikeSQL(format) {
		e.comment(b, "source %d: dynamic SQL text is owned by the repository constant", s.Span.StartLine)
		return
	}
	if len(s.Args) == 2 || !strings.Contains(format, "%") {
		e.line(b, "%s = %s  # legacy sprintf", lhs, msg)
		return
	}
	e.line(b, "%s = %s %% (%s,)  # legacy sprintf", lhs, msg, strings.Join(parts, ", "))
}

var sqlTextRE = regexp.MustCompile(`(?i)\b(select|insert|update|delete|merge|truncate)\b`)

func looksLikeSQL(text string) bool {
	return sqlTextRE.MatchString(text)
}

func (e *svcEmitter) arg(a *pystmt.Expr) string {
	r := pystmt.RenderExpr(a)
	return r.Text
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func isUnbounded(cond string) bool {
	n := strings.ToUpper(strings.Join(strings.Fields(cond), ""))
	return n == "1" || n == "TRUE" || n == "1==1"
}

// lifecycleCondition recognises the Tuxedo runtime's own init/term calls.
// The converted program runs in a process that owns its connections, so the
// init is a success; the legacy error arm is dead and must not be emitted as
// `if 0 == -1`.
func lifecycleCondition(cond string) (string, bool) {
	lower := strings.ToLower(cond)
	for _, name := range []string{"tpinit", "tpopen", "tpterm", "tpclose"} {
		if !strings.Contains(lower, name+"(") {
			continue
		}
		if strings.Contains(cond, "!=") || strings.Contains(cond, "== 0") {
			return "True", true
		}
		return "False", true
	}
	return "", false
}

// usesIdent reports whether any statement in the tree mentions name. It is
// deliberately textual: the point is to decide whether the legacy positional
// argv plumbing needs a Python prologue, not to resolve the identifier.
func usesIdent(stmts []pystmt.Stmt, name string) bool {
	for i := range stmts {
		s := &stmts[i]
		if strings.Contains(s.Text, name) || strings.Contains(s.CondText, name) {
			return true
		}
		if usesIdent(s.Body, name) || usesIdent(s.Else, name) {
			return true
		}
		for _, arm := range s.Arms {
			if usesIdent(arm.Body, name) {
				return true
			}
		}
	}
	return false
}

// countedFor recognises `for (i = a; i < b; i++)` and returns the Python
// range pieces. It deliberately handles only the ascending counted shape;
// anything else stays a visible TODO rather than a guessed range.
func countedFor(s *pystmt.Stmt) (v, start, stop string, ok bool) {
	if s.Init == nil || s.Init.Kind != pystmt.ExprAssign || s.Init.Op != "=" ||
		s.Init.L == nil || s.Init.L.Kind != pystmt.ExprIdent || s.Cond == nil {
		return "", "", "", false
	}
	varName := pystmt.PyName(s.Init.L.Name)
	startR := pystmt.RenderExpr(s.Init.R)
	if !startR.OK() {
		return "", "", "", false
	}
	if s.Cond.Kind != pred.KindCmp || s.Cond.L == nil || s.Cond.L.Kind != pred.KindIdent ||
		!strings.EqualFold(s.Cond.L.Name, s.Init.L.Name) {
		return "", "", "", false
	}
	stopR := pystmt.RenderCondOperand(s.Cond.R)
	if !stopR.OK() {
		return "", "", "", false
	}
	stop = stopR.Text
	switch s.Cond.Op {
	case "<":
	case "<=":
		stop = "(" + stop + ") + 1"
	case ">", ">=":
		return "", "", "", false
	default:
		return "", "", "", false
	}
	delta := 0
	stepText := ""
	if s.Step != nil {
		stepText = s.Step.String()
	}
	switch {
	case strings.HasSuffix(stepText, "++"):
		delta = 1
	case strings.HasSuffix(stepText, "--"):
		delta = -1
	case s.Step != nil && s.Step.Kind == pystmt.ExprAssign && s.Step.L != nil &&
		strings.EqualFold(s.Step.L.Name, s.Init.L.Name):
		if n, ok := literalInt(s.Step.R); !ok || n != 1 {
			return "", "", "", false
		}
		if s.Step.Op == "+=" {
			delta = 1
		} else if s.Step.Op == "-=" {
			delta = -1
		}
	}
	if delta == 0 {
		return "", "", "", false
	}
	if delta > 0 {
		return varName, startR.Text, stop, true
	}
	return "", "", "", false
}

func bindArgs(binds []string) string {
	parts := make([]string, 0, len(binds))
	for _, b := range binds {
		id := bindName(b)
		if id == "" {
			continue
		}
		parts = append(parts, id+"="+id)
	}
	return strings.Join(parts, ", ")
}

// bindName maps a host-variable bind (`sql_x.arr`) to the scalar local the
// row unpack assigns (`sql_x`).
func bindName(name string) string {
	name = strings.TrimSpace(name)
	for _, suffix := range []string{".arr", ".len"} {
		name = strings.TrimSuffix(name, suffix)
	}
	return pystmt.PyName(name)
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.Join(strings.Fields(s), " ")
}

func spanText(s pystmt.Span) string {
	if s.StartLine == s.EndLine {
		return strconv.Itoa(s.StartLine)
	}
	return strconv.Itoa(s.StartLine) + "-" + strconv.Itoa(s.EndLine)
}
