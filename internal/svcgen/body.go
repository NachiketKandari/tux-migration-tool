package svcgen

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/pred"
	"tux-migration-tool/internal/pystmt"
)

// RenderServiceBody translates the entry function and every sibling helper
// function in the parsed statement tree into Python class methods. It reuses
// the shared statement IR (pystmt) and condition IR (pred) rather than
// re-parsing the source. Returned methods are indented for placement inside
// the service class.
func RenderServiceBody(p *Plan, src string) (methods string, extras string, ok bool) {
	if p == nil || p.IR == nil || p.Facts == nil || strings.TrimSpace(src) == "" {
		return "", "", false
	}
	refs := serviceQueryRefs(p)
	unit := pystmt.Build(pystmt.Input{Facts: p.Facts, Src: src, SQL: refs, Limit: len(strings.Split(src, "\n"))})
	if len(unit.Funcs) == 0 {
		return "", "", false
	}
	e := newBodyEmitter(p, &unit)
	e.src = src
	e.computeSharedGlobals()
	entry := e.findEntry()
	if entry == nil {
		return "", "", false
	}
	for i := range unit.Funcs {
		fn := &unit.Funcs[i]
		if fn == entry {
			continue
		}
		e.localFuncs[strings.ToLower(fn.Name)] = "_" + pystmt.PyName(fn.Name)
	}
	for _, cname := range externalHelperNames(p) {
		lower := strings.ToLower(cname)
		if _, exists := e.localFuncs[lower]; !exists {
			e.localFuncs[lower] = "_" + externalHelperPyName(cname)
		}
	}
	e.exprCtx.localFuncs = e.localFuncs

	var out strings.Builder
	e.reset()
	e.renderEntryMethod(entry)
	out.WriteString(e.b.String())
	for i := range unit.Funcs {
		fn := &unit.Funcs[i]
		if fn == entry {
			continue
		}
		e.reset()
		e.renderHelperMethod(fn)
		out.WriteString("\n")
		out.WriteString(e.b.String())
	}
	return out.String(), "", true
}

type bodyEmitter struct {
	p       *Plan
	unit    *pystmt.Unit
	src     string
	exprCtx *exprCtx

	funcs       map[string]*pystmt.Func
	localFuncs  map[string]string
	stmtByQuery map[string]int
	stmtByStart map[int]int
	bufRoles    map[string]ir.FmlBufferRole

	localTypes map[string]string // Python local name -> C base type
	hostTypes  map[string]string // host variable -> C type from IR
	allTypes   map[string]string

	b               strings.Builder
	indent          int
	loopDepth       int
	switchDepth     int
	loopSwitchDepth int
	tempSeq         int
	seam            string
	errMsgVar       string
	paramSet        map[string]bool
	assignedNames   map[string]bool

	sharedGlobals  map[string]bool
	globalDefaults map[string]string
	globals        map[string]bool
	structVars     map[string]bool
	initialized    map[string]bool
}

func newBodyEmitter(p *Plan, unit *pystmt.Unit) *bodyEmitter {
	e := &bodyEmitter{
		p: p, unit: unit,
		funcs: map[string]*pystmt.Func{}, localFuncs: map[string]string{},
		stmtByQuery: map[string]int{}, stmtByStart: map[int]int{},
		bufRoles:   map[string]ir.FmlBufferRole{},
		localTypes: map[string]string{}, hostTypes: map[string]string{},
		allTypes: map[string]string{}, structVars: map[string]bool{},
		initialized: map[string]bool{},
	}
	for i := range unit.Funcs {
		fn := &unit.Funcs[i]
		e.funcs[strings.ToLower(fn.Name)] = fn
	}
	for i := range p.Statements {
		st := &p.Statements[i]
		if st.QueryID != "" {
			e.stmtByQuery[st.QueryID] = i
		}
		e.stmtByStart[st.StartLine] = i
	}
	if p.IR != nil {
		for _, b := range p.IR.Buffers {
			e.bufRoles[b.Name] = b.Role
		}
		for _, h := range p.IR.HostVars {
			name := pystmt.PyName(normalizeHostName(h.Name))
			e.hostTypes[name] = h.CType
			if _, exists := e.allTypes[name]; !exists {
				e.allTypes[name] = h.CType
			}
		}
	}
	macros := map[string]string{}
	if p.IR != nil {
		for _, d := range p.IR.Defines {
			if v := cleanDefineValue(d.Value); v != "" {
				macros[d.Name] = pyLiteralText(v)
			}
		}
	}
	seam := "svc_call"
	if raw := strings.ToLower(strings.TrimSpace(p.TPCallService)); raw != "" {
		seam = pyIdent(raw)
	}
	e.seam = seam
	e.exprCtx = &exprCtx{macros: macros, localFuncs: e.localFuncs, buffers: map[string]bool{}, serviceName: p.Service}
	for name := range e.bufRoles {
		e.exprCtx.buffers[name] = true
	}
	return e
}

// computeSharedGlobals identifies file-scope/header host variables that are
// shared across functions. In C they are globals (one per process); keeping
// them as per-method locals silently breaks every helper that reads state
// established by the entry. They become service instance attributes instead.
func (e *bodyEmitter) computeSharedGlobals() {
	e.sharedGlobals = map[string]bool{}
	e.globalDefaults = map[string]string{}
	if e.p == nil || e.p.Facts == nil {
		return
	}
	for _, v := range e.p.Facts.VarDecls {
		if v.Func != "" {
			continue
		}
		if py := pystmt.PyName(normalizeHostName(v.Name)); py != "_" && !isRuntimeGlobal(py) {
			if _, ok := e.allTypes[py]; !ok && v.Type != "" {
				e.allTypes[py] = v.Type
			}
		}
	}
	// File-scope struct hosts (e.g. `struct foo st_var;`) have fields assigned
	// in the entry/helpers. Model MEMSET/declaration as SimpleNamespace so
	// member writes work; the header field layout is not in the recovered .pc.
	for _, line := range strings.Split(e.src, "\n") {
		if m := regexp.MustCompile(`^\s*struct\s+[A-Za-z_][A-Za-z0-9_]*\s+([A-Za-z_][A-Za-z0-9_]*)`).FindStringSubmatch(line); m != nil {
			if py := pystmt.PyName(normalizeHostName(m[1])); py != "_" {
				e.structVars[py] = true
				e.sharedGlobals[py] = true
			}
		}
	}
	e.sharedGlobals = collectSharedGlobals(e.p, e.src, e.allTypes)
	// collectSharedGlobals resets sharedGlobals; merge detected structs back.
	for py := range e.structVars {
		e.sharedGlobals[py] = true
	}
	// FML buffer pointers (FBFR32 *) are file-scope Tuxedo globals. The C
	// declaration includes a typedef pointer that Facts.VarDecls can omit, so
	// detect them directly from file-scope declarations; otherwise helper
	// functions reference a bare name that only exists in the entry local.
	for _, line := range strings.Split(e.src, "\n") {
		if m := regexp.MustCompile(`^\s*FBFR32\s*\*\s*([A-Za-z_][A-Za-z0-9_]*)`).FindStringSubmatch(line); m != nil {
			if py := pystmt.PyName(normalizeHostName(m[1])); py != "_" && !isRuntimeGlobal(py) {
				e.sharedGlobals[py] = true
			}
		}
	}
	for py := range e.sharedGlobals {
		e.globalDefaults[py] = e.defaultForPyName(py)
	}
}

// collectSharedGlobals identifies file-scope/header host variables that are
// shared across functions. In C they are globals (one per process); keeping
// them as per-method locals silently breaks every helper that reads state
// established by the entry. They become service instance attributes instead.
func collectSharedGlobals(p *Plan, src string, allTypes map[string]string) map[string]bool {
	shared := map[string]bool{}
	if p == nil || p.Facts == nil {
		return shared
	}
	for _, v := range p.Facts.VarDecls {
		if v.Func != "" {
			continue
		}
		py := pystmt.PyName(normalizeHostName(v.Name))
		if py == "_" || isRuntimeGlobal(py) {
			continue
		}
		shared[py] = true
	}
	candidates := map[string]bool{}
	addCandidate := func(n string) {
		n = normalizeHostName(n)
		if n == "" {
			return
		}
		if py := pystmt.PyName(n); py != "_" && !isRuntimeGlobal(py) {
			candidates[py] = true
		}
	}
	if p.IR != nil {
		for _, h := range p.IR.HostVars {
			addCandidate(h.Name)
		}
		for _, q := range p.IR.Queries {
			for _, col := range q.RowShape {
				addCandidate(col)
			}
			for _, b := range q.Binds {
				addCandidate(strings.TrimPrefix(b, ":"))
			}
		}
		for _, op := range p.IR.FmlOps {
			addCandidate(op.Target)
		}
	}
	lines := strings.Split(src, "\n")
	for py := range candidates {
		if shared[py] {
			continue
		}
		count := 0
		for _, fn := range p.Facts.Functions {
			start, end := fn.BodyStartLine, fn.BodyEndLine
			if start <= 0 || end > len(lines) {
				continue
			}
			re := regexp.MustCompile(`\b` + regexp.QuoteMeta(py) + `\b`)
			for l := start; l <= end; l++ {
				if re.MatchString(lines[l-1]) {
					count++
					break
				}
			}
		}
		if count >= 2 {
			shared[py] = true
		}
	}
	return shared
}

// SharedGlobalDefaults returns the initial value map for the service
// instance's legacy file-scope host variables.
func SharedGlobalDefaults(p *Plan, src string) map[string]string {
	out := map[string]string{}
	if p == nil {
		return out
	}
	types := map[string]string{}
	if p.IR != nil {
		for _, h := range p.IR.HostVars {
			py := pystmt.PyName(normalizeHostName(h.Name))
			if _, ok := types[py]; !ok {
				types[py] = h.CType
			}
		}
	}
	if p.Facts != nil {
		for _, v := range p.Facts.VarDecls {
			py := pystmt.PyName(normalizeHostName(v.Name))
			if _, ok := types[py]; !ok && v.Type != "" {
				types[py] = v.Type
			}
		}
	}
	tmp := &bodyEmitter{allTypes: types}
	for py := range collectSharedGlobals(p, src, types) {
		out[py] = tmp.defaultForName(py)
	}
	return out
}

func (e *bodyEmitter) defaultForPyName(py string) string {
	// defaultForName works from the C spelling; PyName is idempotent for the
	// host-variable shapes here.
	return e.defaultForName(py)
}

func (e *bodyEmitter) refPy(py string) string {
	if e.globals != nil && e.globals[py] {
		return "self." + py
	}
	return py
}

func (e *bodyEmitter) refName(cname string) string {
	return e.refPy(pystmt.PyName(normalizeHostName(cname)))
}

func (e *bodyEmitter) setMethodGlobals(fn *pystmt.Func, params map[string]bool) {
	locals := map[string]bool{}
	for _, s := range allStmts(fn.Stmts) {
		if s.Kind == pystmt.Decl {
			for _, n := range e.declNames(s) {
				locals[pystmt.PyName(n)] = true
			}
		}
		// A recognised counted-for loop binds a Python loop variable locally;
		// its body must reference that local, not a same-named C global.
		if s.Kind == pystmt.For && s.Init != nil && s.Init.Kind == pystmt.ExprAssign &&
			s.Init.L != nil && s.Init.L.Kind == pystmt.ExprIdent {
			locals[pystmt.PyName(s.Init.L.Name)] = true
		}
	}
	e.globals = map[string]bool{}
	for py := range e.sharedGlobals {
		if locals[py] || params[py] {
			continue
		}
		e.globals[py] = true
	}
	e.exprCtx.globals = e.globals
}

func (e *bodyEmitter) findEntry() *pystmt.Func {
	want := strings.ToLower(strings.TrimSpace(e.p.Service))
	for i := range e.unit.Funcs {
		if strings.ToLower(e.unit.Funcs[i].Name) == want {
			return &e.unit.Funcs[i]
		}
	}
	if len(e.unit.Funcs) > 0 {
		return &e.unit.Funcs[0]
	}
	return nil
}

func (e *bodyEmitter) reset() {
	e.b.Reset()
	e.indent = 2
	e.loopDepth = 0
	e.switchDepth = 0
	e.loopSwitchDepth = 0
	e.errMsgVar = ""
	e.initialized = map[string]bool{}
}

func (e *bodyEmitter) line(format string, args ...any) {
	e.b.WriteString(strings.Repeat("    ", e.indent))
	fmt.Fprintf(&e.b, format, args...)
	e.b.WriteByte('\n')
}

func (e *bodyEmitter) comment(format string, args ...any) { e.line("# "+format, args...) }

func (e *bodyEmitter) nextTemp(prefix string) string {
	e.tempSeq++
	return fmt.Sprintf("_%s_%d", prefix, e.tempSeq)
}

// serviceQueryRefs binds each statement-IR SQL site to its IR query. Inline
// statements bind at their start line; a flattened cursor binds at each FETCH
// site; a dynamic statement binds at each recorded site.
func serviceQueryRefs(p *Plan) []pystmt.QueryRef {
	var refs []pystmt.QueryRef
	seen := map[int]bool{}
	add := func(line int, q *ir.Query, kind string) {
		if line <= 0 || q == nil || seen[line] {
			return
		}
		seen[line] = true
		refs = append(refs, pystmt.QueryRef{StartLine: line, ID: q.ID, Kind: kind})
	}
	for _, q := range p.IR.Queries {
		switch {
		case q.Dynamic:
			for _, line := range q.Sites {
				add(line, q, string(q.Type))
			}
		case q.CursorFlattened:
			if len(q.FetchSites) == 0 {
				add(q.StartLine, q, "FETCH")
				continue
			}
			for _, site := range q.FetchSites {
				add(site.Line, q, "FETCH")
			}
		default:
			add(q.StartLine, q, string(q.Type))
		}
	}
	sort.SliceStable(refs, func(i, j int) bool { return refs[i].StartLine < refs[j].StartLine })
	return refs
}

func normalizeHostName(name string) string {
	name = strings.TrimSpace(name)
	name = strings.TrimPrefix(name, ":")
	for _, suf := range []string{".arr", ".len"} {
		name = strings.TrimSuffix(name, suf)
	}
	return name
}

func (e *bodyEmitter) collectTypes(stmts []pystmt.Stmt) {
	var walk func([]pystmt.Stmt)
	walk = func(list []pystmt.Stmt) {
		for i := range list {
			s := &list[i]
			if s.Kind == pystmt.Decl {
				base := strings.ToLower(strings.TrimSpace(s.Name))
				for _, n := range e.declNames(s) {
					py := pystmt.PyName(n)
					e.localTypes[py] = base
					e.allTypes[py] = base
				}
			}
			walk(s.Body)
			walk(s.Else)
			for _, a := range s.Arms {
				walk(a.Body)
			}
		}
	}
	walk(stmts)
}

// declNames returns the declarator names of a Decl statement, handling the
// pointer declaration shape whose type word is not in the scanner's base
// declaration vocabulary.
func (e *bodyEmitter) declNames(s *pystmt.Stmt) []string {
	if s == nil {
		return nil
	}
	if len(s.Names) > 0 {
		return s.Names
	}
	text := strings.TrimSuffix(strings.TrimSpace(s.Text), ";")
	if idx := strings.IndexByte(text, '*'); idx >= 0 {
		rest := strings.TrimSpace(text[idx+1:])
		var b strings.Builder
		for _, r := range rest {
			if r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
				b.WriteRune(r)
			} else {
				break
			}
		}
		if b.Len() > 0 {
			return []string{b.String()}
		}
	}
	if s.Name != "" && !strings.ContainsAny(s.Name, " \t*[]") {
		return []string{s.Name}
	}
	return nil
}

func (e *bodyEmitter) varType(name string) string {
	return strings.ToLower(strings.TrimSpace(e.allTypes[pystmt.PyName(normalizeHostName(name))]))
}

func (e *bodyEmitter) isNumericType(t string) bool {
	t = strings.ToLower(t)
	return strings.Contains(t, "int") || strings.Contains(t, "long") ||
		strings.Contains(t, "short") || strings.Contains(t, "double") ||
		strings.Contains(t, "float") || strings.Contains(t, "size_t")
}

func (e *bodyEmitter) isStringType(t string) bool {
	t = strings.ToLower(t)
	return strings.Contains(t, "char") || strings.Contains(t, "varchar") || strings.Contains(t, "text")
}

func (e *bodyEmitter) defaultForName(name string) string {
	py := pystmt.PyName(name)
	if e.structVars[py] {
		return "SimpleNamespace()"
	}
	t := strings.ToLower(strings.TrimSpace(e.allTypes[py]))
	switch {
	case strings.Contains(t, "*"):
		return "None"
	case e.isStringType(t):
		return `""`
	case strings.Contains(t, "double") || strings.Contains(t, "float"):
		return "0.0"
	case e.isNumericType(t):
		return "0"
	}
	switch {
	case strings.HasPrefix(py, "c_"), strings.HasPrefix(py, "sql_"), strings.HasPrefix(py, "v_"):
		return `""`
	case strings.HasPrefix(py, "d_"):
		return "0.0"
	case strings.HasPrefix(py, "i_"), strings.HasPrefix(py, "l_"):
		return "0"
	}
	return `""`
}

func (e *bodyEmitter) renderEntryMethod(fn *pystmt.Func) {
	e.collectTypes(fn.Stmts)
	params := serviceParams(e.p)
	// Entry params mirror the legacy file-scope host variables read from the
	// FML buffer. Those that are shared globals are stored on self so helper
	// methods observe the same state as in the C process.
	e.setMethodGlobals(fn, map[string]bool{})
	e.paramSet = map[string]bool{}
	e.assignedNames = map[string]bool{}
	for _, prm := range params {
		e.paramSet[prm] = true
		e.assignedNames[prm] = true
	}
	e.collectAssigned(fn.Stmts)
	decls := make([]string, len(params))
	for i, n := range params {
		decls[i] = n + ": Any = None"
	}
	sig := "self"
	if len(decls) > 0 {
		sig += ", " + strings.Join(decls, ", ")
	}
	e.indent = 1
	e.line("def process_request(%s) -> Dict[str, Any]:", sig)
	e.indent = 2
	e.line("\"\"\"Translated body of %s (source order preserved).\"\"\"", docSafe(e.p.Service))
	if len(params) > 0 {
		// Capture the caller's arguments before the prologue resets local host
		// variables (C MEMSET) that share their names; the FML request buffer
		// seed below must see the incoming values, not the reset locals.
		e.line("_entry_inputs = {")
		e.indent++
		for _, prm := range params {
			e.line("%s: %s,", pyStr(prm), prm)
		}
		e.indent--
		e.line("}")
	}
	e.emitPrologue(fn, params, true)
	e.emitStmts(fn.Stmts)
	if !endsWithReturn(e.b.String()) {
		e.line("return _svc_result(TPSUCCESS, self.ptr_fml_Ibuffer)")
	}
}

func (e *bodyEmitter) renderHelperMethod(fn *pystmt.Func) {
	e.collectTypes(fn.Stmts)
	paramNames := make([]string, 0, len(fn.Params))
	paramByC := map[string]string{}
	paramSet := map[string]bool{}
	e.paramSet = map[string]bool{}
	for _, prm := range fn.Params {
		py := pystmt.PyName(prm.Name)
		paramNames = append(paramNames, py)
		e.paramSet[py] = true
		paramSet[py] = true
		e.assignedNames[py] = true
		paramByC[prm.Name] = py
	}
	e.setMethodGlobals(fn, paramSet)
	e.collectAssigned(fn.Stmts)
	decls := make([]string, len(paramNames))
	for i, n := range paramNames {
		decls[i] = n + ": Any = None"
	}
	sig := "self"
	if len(decls) > 0 {
		sig += ", " + strings.Join(decls, ", ")
	}
	e.indent = 1
	e.line("def %s(%s) -> Any:", e.localFuncs[strings.ToLower(fn.Name)], sig)
	e.indent = 2
	e.line("\"\"\"Translated legacy helper %s.\"\"\"", docSafe(fn.Name))
	e.emitPrologue(fn, paramNames, false)
	e.emitStmts(fn.Stmts)
	if !endsWithReturn(e.b.String()) && !isVoidReturn(fn.ReturnType) {
		e.line("return None")
	}
}

func isVoidReturn(rt string) bool {
	rt = strings.ToLower(strings.TrimSpace(rt))
	return rt == "" || rt == "void"
}

func endsWithReturn(body string) bool {
	lines := strings.Split(strings.TrimRight(body, "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		t := strings.TrimSpace(lines[i])
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		return strings.HasPrefix(t, "return ") || strings.HasPrefix(t, "raise ")
	}
	return false
}

func (e *bodyEmitter) markAssignedName(expr *pystmt.Expr) {
	if expr == nil {
		return
	}
	cur := unwrapCasts(expr)
	for cur != nil && cur.Kind == pystmt.ExprUnary && (cur.Op == "&" || cur.Op == "*") && cur.L != nil {
		cur = cur.L
	}
	if cur == nil {
		return
	}
	if cur.Kind == pystmt.ExprMember && cur.L != nil {
		e.markAssignedName(cur.L)
		return
	}
	if cur.Kind == pystmt.ExprIndex && cur.L != nil {
		e.markAssignedName(cur.L)
		return
	}
	if cur.Kind == pystmt.ExprIdent {
		e.assignedNames[pystmt.PyName(cur.Name)] = true
	}
}

func (e *bodyEmitter) isFmlReadCall(name string, args []pystmt.Expr) bool {
	if len(args) < 4 {
		return false
	}
	switch strings.ToLower(name) {
	case "fget32":
		return true
	case "fchg32":
		buf := e.bufferRef(&args[0])
		role := e.bufRoles[buf]
		return role == ir.BufferInput || role == ir.BufferRecv
	}
	return false
}

func (e *bodyEmitter) collectAssigned(stmts []pystmt.Stmt) {
	for i := range stmts {
		s := &stmts[i]
		switch s.Kind {
		case pystmt.Decl:
			if s.Initializer != nil {
				for _, n := range e.declNames(s) {
					e.assignedNames[pystmt.PyName(n)] = true
				}
			}
			e.collectAssigned(s.Body)
			e.collectAssigned(s.Else)
			continue
		case pystmt.Assign:
			e.markAssignedName(s.LHS)
		case pystmt.Call:
			lower := strings.ToLower(strings.TrimSpace(s.Name))
			switch lower {
			case "strcpy", "strncpy", "strcat", "sprintf", "snprintf", "memset":
				if len(s.Args) > 0 {
					e.markAssignedName(&s.Args[0])
				}
			case "errlog":
				if len(s.Args) > 5 {
					e.markAssignedName(&s.Args[5])
				}
			case "fget32", "fchg32":
				if e.isFmlReadCall(lower, s.Args) {
					e.markAssignedName(&s.Args[3])
				}
			case "fn_get_err_msg":
				if len(s.Args) > 2 {
					e.markAssignedName(&s.Args[2])
				}
			}
		}
		if rhs := unwrapCasts(s.RHS); rhs != nil && rhs.Kind == pystmt.ExprCall {
			lower := strings.ToLower(rhs.Name)
			if (lower == "fget32" || lower == "fchg32") && e.isFmlReadCall(lower, rhs.Args) {
				e.markAssignedName(&rhs.Args[3])
			}
		}
		if s.Kind == pystmt.SQLRef {
			if idx, st := e.findStatement(s); st != nil && idx >= 0 {
				for _, col := range st.RowShape {
					e.assignedNames[pystmt.PyName(normalizeHostName(col))] = true
				}
			}
		}
		e.collectAssigned(s.Body)
		e.collectAssigned(s.Else)
		for _, a := range s.Arms {
			e.collectAssigned(a.Body)
		}
	}
}

func (e *bodyEmitter) unassignedLocalValue(expr *pystmt.Expr) (string, bool) {
	cur := unwrapCasts(expr)
	for cur != nil && cur.Kind == pystmt.ExprUnary && (cur.Op == "&" || cur.Op == "*") && cur.L != nil {
		cur = cur.L
	}
	if cur == nil {
		return "", false
	}
	if cur.Kind == pystmt.ExprMember && strings.EqualFold(cur.Name, "arr") && cur.L != nil {
		cur = cur.L
	}
	if cur.Kind != pystmt.ExprIdent {
		return "", false
	}
	py := pystmt.PyName(cur.Name)
	if e.localTypes[py] == "" || e.paramSet[py] || e.assignedNames[py] {
		return "", false
	}
	return cur.Name, true
}

func (e *bodyEmitter) emitPrologue(fn *pystmt.Func, params []string, isEntry bool) {
	paramSet := map[string]bool{}
	for _, p := range params {
		paramSet[p] = true
	}
	localSet := map[string]bool{}
	for _, s := range allStmts(fn.Stmts) {
		if s.Kind == pystmt.Decl {
			for _, n := range e.declNames(s) {
				localSet[pystmt.PyName(n)] = true
			}
		}
	}
	// Tuxedo and SQL status globals are locals in the translated method.
	e.line("SQLCODE = 0")
	e.line("Ferror32 = 0")
	e.line("TPCODE = 0")
	e.line("tpurcode = 0")
	e.line(`TPMSG = ""`)
	e.line(`SQLMSG = ""`)
	e.line(`LIBMSG = ""`)
	e.line("_rowcount = 0")
	if isEntry {
		for _, prm := range params {
			if e.globals[prm] {
				e.line("self.%s = %s  # legacy file-scope host variable", prm, prm)
				e.initialized["self."+prm] = true
			}
		}
	}
	for i, st := range e.p.Statements {
		if st.Kind == ir.QuerySelectMulti {
			e.line("_cursor_%d = None", i+1)
		}
	}

	// Host variables declared by the included Pro*C headers do not appear as
	// local declarations in the file; initialise them at their zero value so
	// expressions and binds are always bound.
	emitted := map[string]bool{}
	emitVar := func(cname string) {
		if cname == "" {
			return
		}
		py := pystmt.PyName(normalizeHostName(cname))
		if py == "_" || paramSet[py] || localSet[py] || emitted[py] {
			return
		}
		if isRuntimeGlobal(py) || e.globals[py] {
			// Shared globals live on self and are initialised once in __init__.
			return
		}
		emitted[py] = true
		e.line("%s = %s", py, e.defaultForName(cname))
		e.initialized[py] = true
	}
	if e.p.IR != nil {
		for _, h := range e.p.IR.HostVars {
			emitVar(h.Name)
		}
		for _, q := range e.p.IR.Queries {
			for _, col := range q.RowShape {
				emitVar(col)
			}
			for _, bind := range q.Binds {
				emitVar(bind)
			}
		}
		for _, op := range e.p.IR.FmlOps {
			if op.Target != "" && !op.Composite {
				emitVar(op.Target)
			}
		}
	}
	// Also cover host-variable names that only appear inside logs or
	// expressions (IR host-var collection is query/FML driven), so a debug
	// log naming a host variable cannot raise NameError.
	startLine, endLine := 1, len(strings.Split(e.src, "\n"))
	if fn.Body.StartLine > 0 {
		startLine = fn.Body.StartLine
	}
	if fn.Body.EndLine > 0 {
		endLine = fn.Body.EndLine
	}
	lines := strings.Split(e.src, "\n")
	for l := startLine; l <= endLine && l <= len(lines); l++ {
		for _, m := range hostVarNameRE.FindAllString(lines[l-1], -1) {
			emitVar(m)
		}
	}
	_ = isEntry
}

func isRuntimeGlobal(name string) bool {
	switch name {
	case "SQLCODE", "Ferror32", "TPCODE", "tpurcode", "TPMSG", "SQLMSG", "LIBMSG", "_rowcount":
		return true
	}
	return false
}

func allStmts(stmts []pystmt.Stmt) []*pystmt.Stmt {
	var out []*pystmt.Stmt
	pystmt.Walk(stmts, func(s *pystmt.Stmt) { out = append(out, s) })
	return out
}

// ---------------------------------------------------------------------------
// Statement stream
// ---------------------------------------------------------------------------

type txKind int

const (
	txNone txKind = iota
	txBegin
	txEnd
	txAbort
)

func (e *bodyEmitter) emitStmts(stmts []pystmt.Stmt) {
	for i := 0; i < len(stmts); i++ {
		s := &stmts[i]
		if kind, ok := e.txMarker(s); ok {
			switch kind {
			case txBegin:
				end := e.findTxEnd(stmts, i+1)
				if end < 0 {
					e.comment("source %d: legacy transaction begin without matching commit", s.Span.StartLine)
					if lhs := e.assignmentLHS(s); lhs != "" {
						e.line("%s = 0", lhs)
					}
					continue
				}
				e.comment("legacy transaction opens at source %d", s.Span.StartLine)
				e.line("with self.repo.transaction():")
				e.indent++
				if lhs := e.assignmentLHS(s); lhs != "" {
					e.line("%s = 0", lhs)
				}
				if s.Kind == pystmt.If {
					e.comment("legacy begin-failure arm at source %d is owned by the repository exception path", s.Span.StartLine)
					e.line("if False:  # legacy begin-failure arm")
					e.emitBlock(s.Body)
				}
				e.emitStmts(stmts[i+1 : end])
				e.indent--
				e.comment("legacy transaction closes at source %d", stmts[end].Span.StartLine)
				if lhs := e.assignmentLHS(&stmts[end]); lhs != "" {
					e.line("%s = 0  # legacy commit succeeded", lhs)
				} else if stmts[end].Kind == pystmt.If {
					e.comment("legacy commit-failure arm at source %d is owned by the repository exception path", stmts[end].Span.StartLine)
					e.line("if False:  # legacy commit-failure arm")
					e.emitBlock(stmts[end].Body)
				}
				i = end
				continue
			case txEnd:
				if lhs := e.assignmentLHS(s); lhs != "" {
					e.line("%s = 0  # legacy transaction commit", lhs)
				} else if s.Kind == pystmt.If {
					e.comment("legacy commit-failure arm at source %d is owned by the repository exception path", s.Span.StartLine)
					e.line("if False:  # legacy commit-failure arm")
					e.emitBlock(s.Body)
				} else {
					e.comment("source %d: legacy transaction commit marker", s.Span.StartLine)
				}
				continue
			case txAbort:
				e.emitTxAbort(s)
				continue
			}
		}
		e.emitStmt(s)
	}
}

func callNameOfExpr(expr *pystmt.Expr) string {
	if expr == nil {
		return ""
	}
	cur := unwrapCasts(expr)
	if cur != nil && cur.Kind == pystmt.ExprCall {
		return strings.ToLower(strings.TrimSpace(cur.Name))
	}
	return ""
}

func unwrapCasts(e *pystmt.Expr) *pystmt.Expr {
	for e != nil && e.Kind == pystmt.ExprCast {
		e = e.L
	}
	return e
}

func (e *bodyEmitter) txMarker(s *pystmt.Stmt) (txKind, bool) {
	if s == nil {
		return txNone, false
	}
	checkName := func(name string) (txKind, bool) {
		lower := strings.ToLower(strings.TrimSpace(name))
		switch {
		case strings.Contains(lower, "begintran"), lower == "tpbegin":
			return txBegin, true
		case strings.Contains(lower, "committran"), lower == "tpcommit":
			return txEnd, true
		case strings.Contains(lower, "aborttran"), lower == "tpabort":
			return txAbort, true
		}
		return txNone, false
	}
	switch s.Kind {
	case pystmt.Assign:
		if name := callNameOfExpr(s.RHS); name != "" {
			return checkName(name)
		}
	case pystmt.Call:
		return checkName(s.Name)
	case pystmt.If:
		lower := strings.ToLower(s.CondText)
		for _, n := range []string{"tpbegin", "begintran", "tpcommit", "committran", "tpabort", "aborttran"} {
			if strings.Contains(lower, n) {
				return checkName(n)
			}
		}
	}
	if s.Kind == pystmt.SQLRef {
		lower := strings.ToLower(s.Text)
		if strings.Contains(lower, "exec sql commit") || strings.Contains(lower, "exec sql rollback") {
			return txEnd, true
		}
	}
	return txNone, false
}

func (e *bodyEmitter) findTxEnd(stmts []pystmt.Stmt, from int) int {
	depth := 1
	abort := -1
	for i := from; i < len(stmts); i++ {
		kind, ok := e.txMarker(&stmts[i])
		if !ok {
			continue
		}
		switch kind {
		case txBegin:
			depth++
		case txEnd:
			depth--
			if depth == 0 {
				return i
			}
		case txAbort:
			if depth == 1 && abort < 0 {
				abort = i
			}
		}
	}
	return abort
}

func (e *bodyEmitter) assignmentLHS(s *pystmt.Stmt) string {
	if s == nil || s.Kind != pystmt.Assign || s.LHS == nil {
		return ""
	}
	// Transaction markers assign a bare identifier that may be a shared C
	// global (e.g. i_returncode); resolve it through refPy so writes and
	// later reads use the same self. attribute.
	if s.LHS.Kind == pystmt.ExprIdent {
		return e.refPy(pystmt.PyName(s.LHS.Name))
	}
	return ""
}

func (e *bodyEmitter) emitTxAbort(s *pystmt.Stmt) {
	e.line("if hasattr(self.repo, \"rollback_only\"):  # legacy transaction abort at source %d", s.Span.StartLine)
	e.indent++
	e.line("self.repo.rollback_only()")
	e.indent--
	if lhs := e.assignmentLHS(s); lhs != "" {
		e.line("%s = -1", lhs)
	}
}

func (e *bodyEmitter) emitStmt(s *pystmt.Stmt) {
	switch s.Kind {
	case pystmt.SQLRef:
		e.emitSQL(s)
	case pystmt.Decl:
		e.emitDecl(s)
	case pystmt.Assign:
		e.emitAssign(s)
	case pystmt.Call:
		e.emitCall(s)
	case pystmt.If:
		e.emitIf(s)
	case pystmt.While:
		e.emitWhile(s)
	case pystmt.For:
		e.emitFor(s)
	case pystmt.DoWhile:
		e.emitDoWhile(s)
	case pystmt.Switch:
		e.emitSwitch(s)
	case pystmt.Break:
		if e.loopDepth > 0 && (e.switchDepth == 0 || e.loopDepth > e.loopSwitchDepth) {
			e.line("break")
		} else if e.switchDepth > 0 {
			e.comment("source %d: legacy break leaves the switch, not a loop", s.Span.StartLine)
		} else {
			e.comment("tuxconv:TODO[svcgen]: break outside loop at source %d", s.Span.StartLine)
		}
	case pystmt.Continue:
		if e.loopDepth > 0 {
			e.line("continue")
		} else {
			e.comment("tuxconv:TODO[svcgen]: continue outside loop at source %d", s.Span.StartLine)
		}
	case pystmt.Return:
		e.emitReturn(s)
	case pystmt.KindExpr:
		text := strings.TrimSpace(s.Text)
		if text != "" && text != ";" {
			e.comment("source %d: legacy expression %s", s.Span.StartLine, oneLine(text))
		}
	default:
		e.comment("tuxconv:TODO[svcgen]: statement kind %s at source %d: %s", s.Kind, s.Span.StartLine, oneLine(s.Text))
	}
}

func (e *bodyEmitter) emitDecl(s *pystmt.Stmt) {
	names := e.declNames(s)
	if len(names) == 0 {
		e.comment("source %d: declaration with no local name: %s", s.Span.StartLine, oneLine(s.Text))
		return
	}
	base := strings.ToLower(strings.TrimSpace(s.Name))
	text := s.Text
	t := strings.ToLower(text)
	isPtr := base == "fbfr32" || strings.Contains(t, "*")
	for _, name := range names {
		py := pystmt.PyName(name)
		if e.paramSet[py] {
			// C declarations have no runtime initialisation; emitting an
			// assignment here would clobber the entry parameter the input
			// buffer was seeded from.
			e.comment("source %d: legacy declaration of entry parameter %s", s.Span.StartLine, py)
			continue
		}
		init := "None"
		switch {
		case s.Initializer != nil:
			init = e.exprCtx.renderExpr(s.Initializer)
		case isPtr:
			init = "None"
		case e.isStringType(base) || e.isStringType(t):
			init = `""`
		default:
			if idx := strings.Index(text, "["); idx >= 0 {
				if j := strings.Index(text[idx:], "]"); j > 0 {
					inner := strings.TrimSpace(text[idx+1 : idx+j])
					if inner != "" {
						n := e.exprCtx.renderExpr(parseExprPtr(inner))
						if strings.Contains(base, "double") || strings.Contains(base, "float") {
							init = fmt.Sprintf("[0.0] * (%s)", n)
						} else {
							init = fmt.Sprintf("[0] * (%s)", n)
						}
					}
				}
			}
			if init == "None" {
				if strings.HasPrefix(base, "double") || strings.HasPrefix(base, "float") {
					init = "0.0"
				} else if e.isNumericType(base) {
					init = "0"
				}
			}
		}
		e.line("%s = %s", py, init)
	}
}

func (e *bodyEmitter) emitAssign(s *pystmt.Stmt) {
	if s.LHS == nil {
		e.comment("tuxconv:TODO[svcgen]: assignment without a target at source %d: %s", s.Span.StartLine, oneLine(s.Text))
		return
	}
	lhs := e.lvalue(s.LHS)
	if s.Op == "++" {
		e.line("%s += 1", lhs)
		e.initialized[lhs] = true
		return
	}
	if s.Op == "--" {
		e.line("%s -= 1", lhs)
		e.initialized[lhs] = true
		return
	}
	rhsAst := unwrapCasts(s.RHS)
	if rhsAst != nil && rhsAst.Kind == pystmt.ExprCall {
		name := strings.ToLower(rhsAst.Name)
		switch name {
		case "fchg32", "fget32", "fadd32", "fdel32", "finit32":
			e.emitFmlAssign(s, name, rhsAst.Args, lhs)
			return
		case "tpalloc":
			e.line("%s = _FmlBuffer()  # legacy tpalloc at source %d", lhs, s.Span.StartLine)
			return
		case "fn_equ_begintran", "fn_equ_committran", "tpbegin", "tpcommit":
			e.line("%s = 0  # legacy transaction marker at source %d", lhs, s.Span.StartLine)
			return
		case "fn_equ_aborttran", "tpabort":
			e.emitTxAbort(s)
			return
		}
	}
	// ptr_fml_Ibuffer = (FBFR32 *)rqst->data -> seed the request buffer from
	// the JSON entry inputs, keyed by the FML field each input read expects.
	if isRqstData(s.RHS) {
		e.emitSeedInputBuffer(lhs)
		return
	}
	// Character-array element write, e.g. c_sip_id[0] = '0'. Python str is
	// immutable; rebuild the value at the character offset instead. This
	// runs after Fget/Fadd/Fchg so indexed status writes are not caught.
	if cur := unwrapCasts(s.LHS); cur != nil && cur.Kind == pystmt.ExprIndex && cur.L != nil && len(cur.Args) > 0 {
		if e.targetIsString(cur.L) {
			base := e.lvalue(cur.L)
			pos := e.exprCtx.renderExpr(&cur.Args[0])
			rhs := e.exprCtx.renderExpr(s.RHS)
			e.line("%s = %s + _text(%s)[(%s) + 1:]  # legacy char-array element assignment at source %d", base, rhs, base, pos, s.Span.StartLine)
			e.initialized[base] = true
			return
		}
	}
	op := s.Op
	if op == "" {
		op = "="
	}
	rhs := e.exprCtx.renderExpr(s.RHS)
	e.line("%s %s %s  # source %d", lhs, op, rhs, s.Span.StartLine)
	e.initialized[lhs] = true
}

func isRqstData(expr *pystmt.Expr) bool {
	cur := unwrapCasts(expr)
	if cur == nil || cur.Kind != pystmt.ExprMember {
		return false
	}
	if !strings.EqualFold(cur.Name, "data") {
		return false
	}
	return cur.L != nil && cur.L.Kind == pystmt.ExprIdent && strings.EqualFold(cur.L.Name, "rqst")
}

func (e *bodyEmitter) emitSeedInputBuffer(lhs string) {
	if len(e.p.Inputs) == 0 {
		e.line("%s = _FmlBuffer()", lhs)
		return
	}
	params := serviceParams(e.p)
	e.line("%s = _FmlBuffer({", lhs)
	e.indent++
	e.line("field: value for field, value in {")
	e.indent++
	for i, f := range e.p.Inputs {
		// Read the captured entry argument (the caller's input buffer), not
		// the local/instance variable: the translated body resets some hosts
		// from MEMSET before this seeding statement runs.
		param := pyIdent(strings.TrimSpace(f.Source))
		if i < len(params) {
			param = params[i]
		}
		e.line("%s: _entry_inputs[%s],", pyStr(f.FML), pyStr(param))
	}
	e.indent--
	e.line("}.items() if value is not None")
	e.indent--
	e.line("})  # legacy ptr_fml_Ibuffer = rqst->data")
}

// ---------------------------------------------------------------------------
// Calls
// ---------------------------------------------------------------------------

func (e *bodyEmitter) renderArgs(args []pystmt.Expr, from int) []string {
	out := make([]string, 0, len(args))
	for i := from; i < len(args); i++ {
		out = append(out, e.exprCtx.renderExpr(&args[i]))
	}
	return out
}

func (e *bodyEmitter) emitCall(s *pystmt.Stmt) {
	name := strings.ToLower(strings.TrimSpace(s.Name))
	args := s.Args
	line := s.Span.StartLine
	if method, ok := e.localFuncs[name]; ok && method == "_"+pystmt.PyName(s.Name) {
		var callArgs []string
		for i := range args {
			callArgs = append(callArgs, e.exprCtx.renderExpr(&args[i]))
		}
		e.line("self.%s(%s)  # legacy local helper call at source %d", method, strings.Join(callArgs, ", "), line)
		return
	}
	switch name {
	case "userlog", "printf":
		e.emitLog("info", args, 0, line)
	case "fprintf":
		if len(args) >= 2 {
			e.emitLog("info", args[1:], 0, line)
		}
	case "errlog":
		e.emitErrlog(args, line)
	case "strcpy":
		if len(args) >= 2 {
			e.line("%s = _text(%s)  # legacy strcpy at source %d", e.lvalue(&args[0]), e.exprCtx.renderExpr(&args[1]), line)
			return
		}
		e.todoCall(s)
	case "strncpy":
		if len(args) >= 2 {
			if len(args) >= 3 {
				e.line("%s = _text(%s)[:%s]  # legacy strncpy at source %d", e.lvalue(&args[0]), e.exprCtx.renderExpr(&args[1]), e.exprCtx.renderExpr(&args[2]), line)
			} else {
				e.line("%s = _text(%s)  # legacy strncpy at source %d", e.lvalue(&args[0]), e.exprCtx.renderExpr(&args[1]), line)
			}
			return
		}
		e.todoCall(s)
	case "strcat":
		if len(args) >= 2 {
			dst := e.lvalue(&args[0])
			e.line("%s = _text(%s) + _text(%s)  # legacy strcat at source %d", dst, dst, e.exprCtx.renderExpr(&args[1]), line)
			return
		}
		e.todoCall(s)
	case "rtrim":
		if len(args) >= 1 {
			dst := e.lvalue(&args[0])
			e.line("%s = _text(%s).rstrip()  # legacy rtrim at source %d", dst, dst, line)
			return
		}
		e.todoCall(s)
	case "initdbglvl":
		e.comment("source %d: legacy INITDBGLVL — debug level is owned by the module logger", line)
	case "sprintf", "snprintf":
		e.emitSprintf(args, line)
	case "memset":
		if len(args) >= 1 {
			target := e.lvalue(&args[0])
			e.line("%s = %s  # legacy memset at source %d", target, e.defaultForLValue(&args[0]), line)
			return
		}
		e.comment("source %d: legacy memset ignored", line)
	case "setlen":
		e.comment("source %d: legacy SETLEN is length bookkeeping; Python strings carry length", line)
	case "setnull":
		e.comment("source %d: legacy SETNULL keeps the host-value bytes; null flag not modelled", line)
	case "init":
		if len(args) >= 2 {
			arr := e.lvalue(&args[0])
			n := e.exprCtx.renderExpr(&args[1])
			e.line("%s[:%s] = [0] * %s  # legacy INIT at source %d", arr, n, n, line)
			return
		}
		e.todoCall(s)
	case "initloggl":
		e.comment("source %d: legacy INITLOGGL — logging uses the module logger", line)
	case "finit32":
		if len(args) >= 1 {
			buf := e.bufferRef(&args[0])
			e.line("if %s is not None: %s.clear()  # legacy Finit32 at source %d", buf, buf, line)
			return
		}
		e.todoCall(s)
	case "fadd32", "fchg32", "fget32", "fdel32":
		e.emitFmlCall(s, name, args)
	case "tpalloc", "tpfree":
		e.comment("source %d: legacy %s — buffers are _FmlBuffer objects", line, s.Name)
	case "tpretur", "tpreturn":
		e.emitTpReturn(args, line)
	case "tpcall", "tpacall":
		_ = e.emitTpcallPrelude(args, line)
	case "tpbegin", "tpcommit", "tpabort":
		e.comment("source %d: legacy %s handled at its transaction boundary", line, s.Name)
	case "fn_equ_begintran", "fn_equ_committran":
		e.comment("source %d: legacy %s transaction marker", line, s.Name)
	case "fn_equ_aborttran":
		e.emitTxAbort(s)
	case "fn_bat_pst_msg":
		if len(args) >= 2 {
			e.line("logger.info(\"%%s\", %s)  # legacy fn_bat_pst_msg at source %d", e.exprCtx.renderExpr(&args[1]), line)
		} else if len(args) == 1 {
			e.line("logger.info(\"%%s\", %s)  # legacy fn_bat_pst_msg at source %d", e.exprCtx.renderExpr(&args[0]), line)
		}
	case "fn_get_err_msg":
		if len(args) >= 4 {
			code := e.exprCtx.renderExpr(&args[1])
			out := e.lvalue(&args[2])
			e.line("%s = _text(self._get_err_msg(%s))  # legacy fn_get_err_msg at source %d", out, code, line)
			return
		}
		e.todoCall(s)
	case "exit":
		if len(args) > 0 {
			code := e.exprCtx.renderExpr(&args[0])
			e.line("return _svc_result(TPSUCCESS if %s == 0 else TPFAIL, ptr_fml_Ibuffer)  # legacy exit(%s)", code, code)
		} else {
			e.line("return _svc_result(TPSUCCESS, ptr_fml_Ibuffer)  # legacy exit()")
		}
	case "fclose", "fopen":
		e.comment("source %d: legacy cursor call %s consumed by the repository", line, s.Name)
	default:
		lower := strings.ToLower(strings.TrimSpace(s.Name))
		if method, ok := e.localFuncs[lower]; ok {
			var callArgs []string
			for i := range args {
				callArgs = append(callArgs, e.exprCtx.renderExpr(&args[i]))
			}
			e.line("self.%s(%s)  # legacy helper call at source %d", method, strings.Join(callArgs, ", "), line)
			return
		}
		e.todoCall(s)
	}
}

func (e *bodyEmitter) todoCall(s *pystmt.Stmt) {
	e.comment("tuxconv:TODO[svcgen]: call at source %d: %s", s.Span.StartLine, oneLine(s.Text))
}

func (e *bodyEmitter) emitLog(level string, args []pystmt.Expr, skip, line int) {
	if len(args) <= skip {
		e.comment("tuxconv:TODO[svcgen]: log call with no message at source %d", line)
		return
	}
	if lit, ok := pystmt.LiteralString(&args[skip]); ok {
		msg := pyStr(pystmt.Format(lit))
		rest := e.renderArgs(args, skip+1)
		if len(rest) == 0 {
			e.line("logger.%s(%s)  # source %d", level, msg, line)
		} else {
			e.line("logger.%s(%s, %s)  # source %d", level, msg, strings.Join(rest, ", "), line)
		}
		return
	}
	e.line("logger.%s(\"%%s\", %s)  # source %d", level, e.exprCtx.renderExpr(&args[skip]), line)
}

func (e *bodyEmitter) emitErrlog(args []pystmt.Expr, line int) {
	if len(args) >= 6 {
		service := e.exprCtx.renderExpr(&args[0])
		code := e.exprCtx.renderExpr(&args[1])
		msg := e.exprCtx.renderExpr(&args[2])
		target := e.lvalue(&args[5])
		if isSimplePyIdent(target) {
			e.errMsgVar = target
		}
		e.line("%s = _errlog_text(%s, %s, %s)  # legacy errlog at source %d", target, service, code, msg, line)
		e.line("logger.error(\"%%s\", %s)", target)
		return
	}
	if len(args) >= 3 {
		e.line("logger.error(\"%%s\", %s)  # legacy errlog at source %d", e.exprCtx.renderExpr(&args[2]), line)
		return
	}
	e.comment("tuxconv:TODO[svcgen]: errlog with unexpected arity at source %d", line)
}

func (e *bodyEmitter) emitSprintf(args []pystmt.Expr, line int) {
	if len(args) < 2 {
		e.comment("tuxconv:TODO[svcgen]: sprintf with unexpected arity at source %d", line)
		return
	}
	dst := e.lvalue(&args[0])
	if lit, ok := pystmt.LiteralString(&args[1]); ok {
		msg := pyStr(pystmt.Format(lit))
		rest := e.renderArgs(args, 2)
		if len(rest) == 0 {
			e.line("%s = %s  # legacy sprintf at source %d", dst, msg, line)
		} else {
			e.line("%s = _cformat(%s, %s)  # legacy sprintf at source %d", dst, msg, strings.Join(rest, ", "), line)
		}
		return
	}
	rest := e.renderArgs(args, 2)
	e.line("%s = _cformat(%s, %s)  # legacy sprintf at source %d", dst, e.exprCtx.renderExpr(&args[1]), strings.Join(rest, ", "), line)
}

// ---------------------------------------------------------------------------
// FML buffer operations
// ---------------------------------------------------------------------------

func (e *bodyEmitter) bufferRef(expr *pystmt.Expr) string {
	cur := unwrapCasts(expr)
	if cur == nil {
		return "None"
	}
	for cur.Kind == pystmt.ExprUnary && (cur.Op == "&" || cur.Op == "*") && cur.L != nil {
		cur = cur.L
	}
	if cur.Kind == pystmt.ExprIdent {
		return e.refPy(pystmt.PyName(cur.Name))
	}
	return e.exprCtx.renderExpr(cur)
}

// lvalue renders an assignment target: casts and address-of disappear, `.arr`
// collapses to the host-variable local, and nothing is wrapped in _text.
func (e *bodyEmitter) lvalue(expr *pystmt.Expr) string {
	cur := unwrapCasts(expr)
	for cur != nil && cur.Kind == pystmt.ExprUnary && (cur.Op == "&" || cur.Op == "*") && cur.L != nil {
		cur = cur.L
	}
	if cur == nil {
		return "_"
	}
	if cur.Kind == pystmt.ExprMember && strings.EqualFold(cur.Name, "arr") && cur.L != nil {
		return e.lvalue(cur.L)
	}
	if cur.Kind == pystmt.ExprMember && strings.EqualFold(cur.Name, "len") && cur.L != nil {
		return e.lvalue(cur.L) + "_len"
	}
	return e.exprCtx.renderExpr(cur)
}

func (e *bodyEmitter) defaultForLValue(expr *pystmt.Expr) string {
	cur := unwrapCasts(expr)
	if cur != nil && cur.Kind == pystmt.ExprUnary && cur.Op == "&" && cur.L != nil {
		cur = cur.L
	}
	if cur != nil && cur.Kind == pystmt.ExprMember && strings.EqualFold(cur.Name, "arr") && cur.L != nil {
		cur = cur.L
	}
	if cur != nil && cur.Kind == pystmt.ExprIdent {
		return e.defaultForName(cur.Name)
	}
	return `""`
}

func (e *bodyEmitter) targetIsString(expr *pystmt.Expr) bool {
	cur := unwrapCasts(expr)
	if cur == nil {
		return true
	}
	if cur.Kind == pystmt.ExprUnary && cur.Op == "&" {
		// `(char *)&single_char_var` is still a string target; only numeric
		// host variables use _number/float conversion.
		if cur.L != nil {
			return e.targetIsString(cur.L)
		}
		return false
	}
	if cur.Kind == pystmt.ExprMember && strings.EqualFold(cur.Name, "arr") {
		return true
	}
	if cur.Kind == pystmt.ExprIdent {
		py := pystmt.PyName(cur.Name)
		t := strings.ToLower(strings.TrimSpace(e.allTypes[py]))
		if t != "" {
			if e.isStringType(t) {
				return true
			}
			if e.isNumericType(t) {
				return false
			}
		}
		if strings.HasPrefix(py, "i_") || strings.HasPrefix(py, "l_") || strings.HasPrefix(py, "d_") {
			return false
		}
	}
	return true
}

func (e *bodyEmitter) targetNumericType(expr *pystmt.Expr) string {
	cur := unwrapCasts(expr)
	if cur != nil {
		if cur.Kind == pystmt.ExprUnary && cur.Op == "&" && cur.L != nil {
			cur = cur.L
		}
		if cur.Kind == pystmt.ExprMember && strings.EqualFold(cur.Name, "arr") && cur.L != nil {
			cur = cur.L
		}
		if cur.Kind == pystmt.ExprIdent {
			return e.varType(cur.Name)
		}
	}
	return ""
}

func (e *bodyEmitter) renderFmlValue(expr *pystmt.Expr) string {
	cur := unwrapCasts(expr)
	if cur == nil {
		return "None"
	}
	// A char* cast is how Pro*C writes both string buffers (.arr) and
	// addresses of numeric host variables (&amount). Keep numbers numeric.
	if isCharCast(expr) {
		inner := cur
		if inner.Kind == pystmt.ExprUnary && inner.Op == "&" && inner.L != nil {
			return e.exprCtx.renderExpr(inner.L)
		}
		if inner.Kind == pystmt.ExprMember && strings.EqualFold(inner.Name, "arr") && inner.L != nil {
			return "_text(" + e.exprCtx.renderExpr(inner.L) + ")"
		}
		if inner.Kind == pystmt.ExprIdent {
			if e.targetIsString(inner) {
				return "_text(" + e.exprCtx.renderExpr(inner) + ")"
			}
			return e.exprCtx.renderExpr(inner)
		}
		return "_text(" + e.exprCtx.renderExpr(inner) + ")"
	}
	if cur.Kind == pystmt.ExprMember && strings.EqualFold(cur.Name, "arr") && cur.L != nil {
		return "_text(" + e.exprCtx.renderExpr(cur.L) + ")"
	}
	return e.exprCtx.renderExpr(cur)
}

func isCharCast(expr *pystmt.Expr) bool {
	if expr == nil || expr.Kind != pystmt.ExprCast {
		return false
	}
	name := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(expr.Name), " ", ""))
	return strings.HasPrefix(name, "CHAR") || strings.HasPrefix(name, "VARCHAR")
}

func fieldLiteral(expr *pystmt.Expr) string {
	cur := unwrapCasts(expr)
	if cur != nil && cur.Kind == pystmt.ExprIdent && strings.HasPrefix(cur.Name, "FML_") {
		return pyStr(cur.Name)
	}
	return ""
}

func (e *bodyEmitter) emitFmlAssign(s *pystmt.Stmt, name string, args []pystmt.Expr, lhs string) {
	e.emitFml(s, name, args, lhs, s.Span.StartLine)
}

func (e *bodyEmitter) emitFmlCall(s *pystmt.Stmt, name string, args []pystmt.Expr) {
	e.emitFml(s, name, args, "", s.Span.StartLine)
}

func (e *bodyEmitter) emitFml(s *pystmt.Stmt, name string, args []pystmt.Expr, statusLHS string, line int) {
	if len(args) < 2 {
		e.comment("tuxconv:TODO[svcgen]: %s with unexpected arity at source %d", name, line)
		return
	}
	buf := e.bufferRef(&args[0])
	field := fieldLiteral(&args[1])
	if field == "" {
		field = e.exprCtx.renderExpr(&args[1])
	}
	role := e.bufRoles[buf]
	lower := strings.ToLower(name)
	// Direction: input/recv buffer Fget/Fchg read a host variable; send/output
	// and Fadd always write the field. This mirrors the Pro*C corpus, where
	// the input read is spelled Fchg32 on the request buffer.
	write := lower == "fadd32" || lower == "fdel32" ||
		((lower == "fchg32") && role != ir.BufferInput && role != ir.BufferRecv)
	if lower == "fget32" {
		write = false
	}
	if lower == "fdel32" {
		e.line("%s.delete(%s)  # legacy Fdel32 at source %d", buf, field, line)
		if statusLHS != "" {
			e.line("%s = 0", statusLHS)
		}
		e.line("Ferror32 = 0")
		return
	}
	if write {
		valIdx := 2
		if lower == "fchg32" {
			valIdx = 3
		}
		if valIdx >= len(args) {
			e.comment("tuxconv:TODO[svcgen]: %s missing value at source %d", name, line)
			return
		}
		if local, ok := e.unassignedLocalValue(&args[valIdx]); ok {
			e.comment("source %d: legacy uninitialised local %s; field left absent", line, local)
			if statusLHS != "" {
				e.line("%s = 0", statusLHS)
			}
			e.line("Ferror32 = 0")
			return
		}
		val := e.renderFmlValue(&args[valIdx])
		e.line("%s.put(%s, %s)  # legacy %s at source %d", buf, field, val, name, line)
		if statusLHS != "" {
			e.line("%s = 0", statusLHS)
		}
		e.line("Ferror32 = 0")
		return
	}
	// Read from input/recv buffer into target variable.
	targetIdx := 3
	if targetIdx >= len(args) {
		e.comment("tuxconv:TODO[svcgen]: %s missing target at source %d", name, line)
		return
	}
	targetAst := &args[targetIdx]
	target := e.lvalue(targetAst)
	isString := e.targetIsString(targetAst)
	conv := func(v string) string {
		if isString {
			return "_text(" + v + ")"
		}
		t := e.targetNumericType(targetAst)
		if strings.Contains(t, "double") || strings.Contains(t, "float") {
			return "float(" + v + ")"
		}
		return "_number(" + v + ")"
	}
	fallback := e.defaultForLValue(targetAst)
	e.line("if %s.has(%s):  # legacy %s read at source %d", buf, field, name, line)
	e.indent++
	e.line("%s = %s", target, conv(fmt.Sprintf("%s.get(%s)", buf, field)))
	e.initialized[target] = true
	if statusLHS != "" {
		e.line("%s = 0", statusLHS)
	}
	e.line("Ferror32 = 0")
	e.indent--
	e.line("else:")
	e.indent++
	// Tuxedo Fget32 leaves the destination untouched when the field is
	// absent (FNOTPRES). Only assign a fallback when the target was never
	// initialised earlier in the method.
	if !e.initialized[target] {
		e.line("%s = %s", target, fallback)
		e.initialized[target] = true
	}
	if statusLHS != "" {
		e.line("%s = -1", statusLHS)
	}
	e.line("Ferror32 = FNOTPRESENT")
	e.indent--
}

// ---------------------------------------------------------------------------
// Outbound call and return
// ---------------------------------------------------------------------------

// emitTpcallPrelude emits a tpcall into a temporary result and returns the
// Python expression naming that result. The legacy `if (tpcall(...) == -1)`
// condition is rewritten by the caller to compare the temp.
func (e *bodyEmitter) emitTpcallPrelude(args []pystmt.Expr, line int) string {
	rc := e.nextTemp("tpcall_rc")
	reply := e.nextTemp("tpcall_reply")
	service := `"SVC_UNKNOWN"`
	seam := e.seam
	if len(args) > 0 {
		if lit, ok := pystmt.LiteralString(&args[0]); ok {
			service = pyStr(lit)
			if e.p.TPCallService == "" || !strings.EqualFold(lit, e.p.TPCallService) {
				seam = pyIdent(strings.ToLower(lit))
			}
		} else {
			service = e.exprCtx.renderExpr(&args[0])
		}
	}
	sendBuf := "_FmlBuffer()"
	if len(args) > 1 {
		sendBuf = e.bufferRef(&args[1])
	}
	recvBuf := "_FmlBuffer()"
	if len(args) > 3 {
		recvBuf = e.bufferRef(&args[3])
	}
	e.line("try:  # legacy tpcall(%s) at source %d", service, line)
	e.indent++
	e.line("%s = self._%s(_request_from_buffer(%s))", reply, seam, sendBuf)
	e.line("%s = 0", rc)
	e.line("TPCODE = 0")
	e.line("tpurcode = _number(%s.get(\"tpurcode\", 0)) if isinstance(%s, dict) else _number(getattr(%s, \"tpurcode\", 0))", reply, reply, reply)
	e.line("TPMSG = \"\"")
	e.line("if isinstance(%s, dict):", reply)
	e.indent++
	e.line("%s.fields.update(%s)", recvBuf, reply)
	e.indent--
	e.indent--
	e.line("except Exception as _etpcall:")
	e.indent++
	e.line("%s = -1", rc)
	e.line("TPCODE = getattr(_etpcall, \"tpcode\", TPESVCERR)")
	e.line("tpurcode = getattr(_etpcall, \"tpurcode\", 0)")
	e.line("TPMSG = _text(getattr(_etpcall, \"message\", str(_etpcall)))")
	e.indent--
	return rc
}

func (e *bodyEmitter) emitTpReturn(args []pystmt.Expr, line int) {
	status := "TPSUCCESS"
	if len(args) > 0 {
		status = e.exprCtx.renderExpr(&args[0])
	}
	buf := "None"
	if len(args) > 2 {
		buf = e.bufferRef(&args[2])
	}
	extra := ""
	if strings.Contains(status, "TPFAIL") && e.errMsgVar != "" {
		extra = ", " + e.errMsgVar
	}
	e.line("return _svc_result(%s, %s%s)  # legacy tpretur at source %d", status, buf, extra, line)
}

// ---------------------------------------------------------------------------
// SQL sites
// ---------------------------------------------------------------------------

func (e *bodyEmitter) findStatement(s *pystmt.Stmt) (int, *Statement) {
	if s.QueryID != "" {
		if idx, ok := e.stmtByQuery[s.QueryID]; ok && idx < len(e.p.Statements) {
			return idx, &e.p.Statements[idx]
		}
	}
	if idx, ok := e.stmtByStart[s.Span.StartLine]; ok && idx < len(e.p.Statements) {
		return idx, &e.p.Statements[idx]
	}
	return -1, nil
}

func (e *bodyEmitter) renderBinds(st *Statement) string {
	if len(st.Binds) == 0 {
		return "{}"
	}
	parts := make([]string, 0, len(st.Binds))
	for _, b := range st.Binds {
		name := normalizeHostName(strings.TrimPrefix(b, ":"))
		parts = append(parts, fmt.Sprintf("%s: %s", pyStr(b), e.refPy(pystmt.PyName(name))))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

func (e *bodyEmitter) emitSQL(s *pystmt.Stmt) {
	if s.QueryID == "" {
		e.comment("source %d: legacy SQL region consumed at analysis: %s", s.Span.StartLine, oneLine(s.Text))
		return
	}
	idx, st := e.findStatement(s)
	if st == nil {
		e.comment("tuxconv:TODO[svcgen]: SQL region at source %d has no statement unit", s.Span.StartLine)
		return
	}
	method := repoMethodName(idx, st.Kind)
	binds := e.renderBinds(st)
	e.comment("source %s: %s", spanLines(s.Span), st.Name)
	switch st.Kind {
	case ir.QuerySelectSingle, ir.QuerySelectMulti:
		e.line("try:")
		e.indent++
		if st.Kind == ir.QuerySelectMulti {
			cur := fmt.Sprintf("_cursor_%d", idx+1)
			e.line("if %s is None:", cur)
			e.indent++
			e.line("%s = iter(self.repo.%s(%s))", cur, method, binds)
			e.indent--
			e.line("_row = next(%s, None)", cur)
			e.line("_rowcount = 1 if _row is not None else 0")
		} else {
			e.line("_row = self.repo.%s(%s)", method, binds)
			e.line("_rowcount = 1 if _row is not None else 0")
		}
		e.line("if _row is None:")
		e.indent++
		e.line("SQLCODE = 1403")
		e.indent--
		e.line("else:")
		e.indent++
		e.line("SQLCODE = 0")
		if len(st.RowShape) == 0 && st.ArityErr != "" {
			e.comment("tuxconv:TODO[svcgen]: arity refusal leaves the row map unavailable: %s", oneLine(st.ArityErr))
		}
		for _, col := range st.RowShape {
			target := e.refPy(pystmt.PyName(normalizeHostName(col)))
			e.line("%s = _row.get(%s)", target, pyStr(col))
		}
		e.indent--
		e.indent--
		e.line("except Exception as _ex:")
		e.indent++
		e.line("SQLCODE = int(getattr(_ex, \"sqlcode\", -1))")
		e.line("SQLMSG = _text(_ex)")
		e.indent--
	default:
		e.line("try:")
		e.indent++
		e.line("_rowcount = self.repo.%s(%s)", method, binds)
		e.line("SQLCODE = 0")
		e.indent--
		e.line("except Exception as _ex:")
		e.indent++
		e.line("SQLCODE = int(getattr(_ex, \"sqlcode\", -1))")
		e.line("SQLMSG = _text(_ex)")
		e.indent--
	}
}

func spanLines(sp pystmt.Span) string {
	if sp.StartLine == sp.EndLine {
		return strconv.Itoa(sp.StartLine)
	}
	return fmt.Sprintf("%d-%d", sp.StartLine, sp.EndLine)
}

// ---------------------------------------------------------------------------
// Control flow
// ---------------------------------------------------------------------------

func (e *bodyEmitter) emitIf(s *pystmt.Stmt) {
	switch s.Chain {
	case pystmt.ChainElse:
		e.line("else:")
		e.emitBlock(s.Body)
		e.emitElseTail(s.Else)
		return
	case pystmt.ChainElseIf:
		// handled from emitElseTail normally; a malformed standalone arm is
		// still rendered as its own branch.
	}
	condText := e.hoistConditionPrelude(s)
	e.line("if %s:", condText)
	e.emitBlock(s.Body)
	e.emitElseTail(s.Else)
}

func (e *bodyEmitter) emitElseTail(list []pystmt.Stmt) {
	if len(list) == 0 {
		return
	}
	if len(list) == 1 && list[0].Kind == pystmt.If && list[0].Chain == pystmt.ChainElseIf {
		arm := &list[0]
		condText := e.hoistConditionPrelude(arm)
		e.line("elif %s:", condText)
		e.emitBlock(arm.Body)
		e.emitElseTail(arm.Else)
		return
	}
	if len(list) == 1 && list[0].Kind == pystmt.If && list[0].Chain == pystmt.ChainElse {
		e.line("else:")
		e.emitBlock(list[0].Body)
		e.emitElseTail(list[0].Else)
		return
	}
	e.line("else:")
	e.emitBlock(list)
}

func (e *bodyEmitter) emitBlock(stmts []pystmt.Stmt) {
	e.indent++
	if len(stmts) == 0 {
		e.line("pass")
	} else {
		e.emitStmts(stmts)
	}
	e.indent--
}

func (e *bodyEmitter) hoistConditionPrelude(s *pystmt.Stmt) string {
	text := strings.TrimSpace(s.CondText)
	if text == "" && s.Cond != nil {
		text = s.Cond.Text
	}
	// C assignment-inside-condition: hoist a simple `(x = rhs)` group.
	if lhs, rhs, cond, ok := splitAssignInCond(text); ok {
		r := e.exprCtx.renderExpr(parseExprPtr(rhs))
		e.line("%s = %s  # legacy assignment inside condition", e.refPy(pystmt.PyName(lhs)), r)
		text = cond
	}
	// tpcall/tpacall inside a condition: call it before the branch and compare
	// the temporary result, so the legacy `if (tpcall(...) == -1)` shape stays
	// intact while TPCODE/tpurcode/TPMSG are updated at the call site.
	for {
		start, end, name, inner, ok := findCallText(text, "tpcall")
		if !ok {
			start, end, name, inner, ok = findCallText(text, "tpacall")
		}
		if !ok {
			break
		}
		args := pystmt.ParseArgs(inner)
		tmp := e.emitTpcallPrelude(args, s.Span.StartLine)
		text = strings.TrimSpace(text[:start] + tmp + text[end:])
		_ = name
	}
	// FML calls embedded in a condition (for example `if (Fget32(...) == -1)`)
	// are executed before the branch; their status replaces the call so the
	// legacy comparison still means what it says.
	for _, fn := range []string{"fget32", "fchg32", "fadd32", "fdel32"} {
		for {
			start, end, _, inner, ok := findCallText(text, fn)
			if !ok {
				break
			}
			args := pystmt.ParseArgs(inner)
			tmp := e.nextTemp("fml_rc")
			e.emitFml(s, fn, args, tmp, s.Span.StartLine)
			text = strings.TrimSpace(text[:start] + tmp + text[end:])
		}
	}
	// Tuxedo lifecycle/transaction calls in conditions evaluate to success.
	for _, dead := range []string{"tpbegin", "tpcommit", "tpabort", "tpinit", "tpopen", "tpclose", "tpterm"} {
		for {
			start, end, _, _, ok := findCallText(text, dead)
			if !ok {
				break
			}
			text = strings.TrimSpace(text[:start] + "0" + text[end:])
		}
	}
	return e.exprCtx.renderCondText(text)
}

func splitAssignInCond(text string) (lhs, rhs, cond string, ok bool) {
	for i := 0; i < len(text); i++ {
		if text[i] != '(' {
			continue
		}
		j := i + 1
		for j < len(text) && (text[j] == ' ' || text[j] == '\t') {
			j++
		}
		k := j
		for k < len(text) && isIdentChar(text[k]) {
			k++
		}
		if k == j {
			continue
		}
		name := text[j:k]
		for k < len(text) && (text[k] == ' ' || text[k] == '\t') {
			k++
		}
		if k >= len(text) || text[k] != '=' || (k+1 < len(text) && text[k+1] == '=') {
			continue
		}
		depth, quote := 1, byte(0)
		close := -1
		for p := i + 1; p < len(text); p++ {
			c := text[p]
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
					close = p
				}
			}
			if close >= 0 {
				break
			}
		}
		if close < 0 {
			continue
		}
		inner := text[i+1 : close]
		eq := strings.IndexByte(inner, '=')
		if eq < 0 {
			continue
		}
		rhsText := strings.TrimSpace(inner[eq+1:])
		if rhsText == "" {
			continue
		}
		return name, rhsText, strings.TrimSpace(text[:i] + name + text[close+1:]), true
	}
	return "", "", "", false
}

func isIdentChar(b byte) bool {
	return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func findCallText(text, name string) (start, end int, found, inner string, ok bool) {
	lower := strings.ToLower(text)
	needle := strings.ToLower(name)
	for i := 0; i+len(needle) <= len(lower); i++ {
		if lower[i:i+len(needle)] != needle {
			continue
		}
		if i > 0 && isIdentChar(lower[i-1]) {
			continue
		}
		j := i + len(needle)
		for j < len(text) && (text[j] == ' ' || text[j] == '\t') {
			j++
		}
		if j >= len(text) || text[j] != '(' {
			continue
		}
		depth, quote := 0, byte(0)
		for p := j; p < len(text); p++ {
			c := text[p]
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
					return i, p + 1, text[i:j], text[j+1 : p], true
				}
			}
		}
	}
	return 0, 0, "", "", false
}

func isUnboundedCond(text string) bool {
	n := strings.ToUpper(strings.Join(strings.Fields(text), ""))
	return n == "1" || n == "TRUE" || n == "1==1"
}

func (e *bodyEmitter) emitWhile(s *pystmt.Stmt) {
	if isUnboundedCond(s.CondText) {
		e.comment("tuxconv:CAP[source %d]: legacy loop has no bound; it exits via its own break", s.Span.StartLine)
		e.line("_iterations = 0")
		e.line("while True:")
		e.indent++
		e.line("_iterations += 1")
		e.line("if _iterations > 1_000_000:")
		e.indent++
		e.line("raise RuntimeError(\"tuxconv: legacy unbounded loop exceeded 1_000_000 iterations at source %d\")", s.Span.StartLine)
		e.indent--
	} else {
		cond := e.hoistConditionPrelude(s)
		e.line("while %s:", cond)
		e.indent++
	}
	e.loopDepth++
	if len(s.Body) == 0 {
		e.line("pass")
	} else {
		e.emitStmts(s.Body)
	}
	e.loopDepth--
	e.indent--
}

func (e *bodyEmitter) emitFor(s *pystmt.Stmt) {
	if v, start, stop, ok := e.countedFor(s); ok {
		e.line("for %s in range(%s, %s):", v, start, stop)
		e.indent++
		e.loopDepth++
		if len(s.Body) == 0 {
			e.line("pass")
		} else {
			e.emitStmts(s.Body)
		}
		e.loopDepth--
		e.indent--
		return
	}
	e.comment("tuxconv:TODO[svcgen]: loop header not recognised at source %d: %s", s.Span.StartLine, oneLine(s.Text))
	e.line("for _ in range(1):")
	e.indent++
	e.loopDepth++
	if len(s.Body) == 0 {
		e.line("pass")
	} else {
		e.emitStmts(s.Body)
	}
	e.loopDepth--
	e.indent--
}

func (e *bodyEmitter) countedFor(s *pystmt.Stmt) (v, start, stop string, ok bool) {
	if s.Init == nil || s.Init.Kind != pystmt.ExprAssign || s.Init.Op != "=" ||
		s.Init.L == nil || s.Init.L.Kind != pystmt.ExprIdent || s.Cond == nil {
		return "", "", "", false
	}
	v = pystmt.PyName(s.Init.L.Name)
	start = e.exprCtx.renderExpr(s.Init.R)
	if s.Cond.Kind != pred.KindCmp || s.Cond.L == nil || s.Cond.L.Kind != pred.KindIdent ||
		!strings.EqualFold(s.Cond.L.Name, s.Init.L.Name) {
		return "", "", "", false
	}
	stop = e.renderCondOperand(s.Cond.R)
	switch s.Cond.Op {
	case "<":
	case "<=":
		stop = "(" + stop + ") + 1"
	default:
		return "", "", "", false
	}
	stepText := ""
	if s.Step != nil {
		stepText = strings.ReplaceAll(s.Step.String(), " ", "")
	}
	delta := 0
	switch {
	case strings.HasSuffix(stepText, "++"):
		delta = 1
	case strings.HasSuffix(stepText, "--"):
		delta = -1
	case s.Step != nil && s.Step.Kind == pystmt.ExprAssign && s.Step.L != nil &&
		strings.EqualFold(s.Step.L.Name, s.Init.L.Name):
		if s.Step.Op == "+=" && s.Step.R != nil && s.Step.R.String() == "1" {
			delta = 1
		} else if s.Step.Op == "-=" && s.Step.R != nil && s.Step.R.String() == "1" {
			delta = -1
		}
	}
	if delta <= 0 {
		return "", "", "", false
	}
	return v, start, stop, true
}

func (e *bodyEmitter) renderCondOperand(p *pred.Expr) string {
	if p == nil {
		return "None"
	}
	switch p.Kind {
	case pred.KindIdent:
		return e.exprCtx.renderExpr(parseExprPtr(p.Name))
	case pred.KindLit:
		return e.exprCtx.renderExpr(parseExprPtr(p.Text))
	case pred.KindCall:
		args := strings.Join(p.Args, ", ")
		return e.exprCtx.renderExpr(parseExprPtr(p.Name + "(" + args + ")"))
	default:
		return e.exprCtx.renderCond(p, p.Text)
	}
}

func (e *bodyEmitter) emitDoWhile(s *pystmt.Stmt) {
	e.line("while True:")
	e.indent++
	e.loopDepth++
	if len(s.Body) == 0 {
		e.line("pass")
	} else {
		e.emitStmts(s.Body)
	}
	e.loopDepth--
	cond := e.exprCtx.renderCond(s.Cond, s.CondText)
	e.line("if not (%s):", cond)
	e.indent++
	e.line("break")
	e.indent--
	e.indent--
}

func (e *bodyEmitter) emitSwitch(s *pystmt.Stmt) {
	cond := e.exprCtx.renderCond(s.Cond, s.CondText)
	first := true
	var def *pystmt.Arm
	for i := range s.Arms {
		arm := &s.Arms[i]
		if arm.IsDefault {
			def = arm
			continue
		}
		label := e.exprCtx.renderExpr(parseExprPtr(arm.Label))
		header := "if"
		if !first {
			header = "elif"
		}
		e.line("%s %s == %s:", header, cond, label)
		e.emitSwitchArm(arm)
		first = false
	}
	if def != nil {
		if first {
			e.line("if True:")
		} else {
			e.line("else:")
		}
		e.emitSwitchArm(def)
	}
}

func (e *bodyEmitter) emitSwitchArm(arm *pystmt.Arm) {
	body := arm.Body
	if n := len(body); n > 0 && body[n-1].Kind == pystmt.Break {
		body = body[:n-1]
	} else if n > 0 {
		e.comment("tuxconv:TODO[svcgen]: switch arm at source %d ends without break", arm.Span.StartLine)
	}
	e.indent++
	e.switchDepth++
	saved := e.loopSwitchDepth
	e.loopSwitchDepth = e.loopDepth
	if len(body) == 0 {
		e.line("pass")
	} else {
		e.emitStmts(body)
	}
	e.loopSwitchDepth = saved
	e.switchDepth--
	e.indent--
}

func (e *bodyEmitter) emitReturn(s *pystmt.Stmt) {
	if s.RHS == nil {
		e.line("return None")
		return
	}
	e.line("return %s", e.exprCtx.renderExpr(s.RHS))
}

func parseExprPtr(text string) *pystmt.Expr {
	e := pystmt.ParseExpr(text)
	return &e
}

func isSimplePyIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (i > 0 && c >= '0' && c <= '9')
		if !ok {
			return false
		}
	}
	return true
}

var hostVarNameRE = regexp.MustCompile(`\b(?:sql|c|d|i|l|v)_[A-Za-z0-9_]+\b`)
