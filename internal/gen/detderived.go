package gen

import (
	"strings"
	"unicode"

	"tux-migration-tool/internal/common"
	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/pred"
)

// detDerivedCtx resolves legacy derived locals feeding SQL binds/response
// shaping: simple assignments (including C ternary/boolean/count expressions)
// over request fields, earlier read/scalar captures, helper out-param locals,
// and compile-time defines. It never invents a value: when an identifier has
// no provenance the expression is left unresolved (the caller's TODO stays).
type detDerivedCtx struct {
	s          *Service
	lines      []string
	reqMap     map[string]string
	byName     map[string]string
	producers  map[string]detProducer
	locals     map[string]detLocal
	declared   map[string]string // fn-helper param name → Go type
	scalarCaps map[string]string // normalized host → scalar capture expression
	used       map[string]bool

	assignBuilt bool
	assigns     map[string][]detAssign
}

func newDetDerivedCtx(s *Service, reqMap, byName map[string]string, producers map[string]detProducer) *detDerivedCtx {
	d := &detDerivedCtx{
		s: s, reqMap: reqMap, byName: byName, producers: producers,
		scalarCaps: map[string]string{}, used: map[string]bool{},
	}
	if s != nil && s.source != "" {
		d.lines = s.sourceLines()
	}
	return d
}

func (d *detDerivedCtx) ensureAssignments() {
	if d.assignBuilt {
		return
	}
	d.assignBuilt = true
	d.assigns = map[string][]detAssign{}
	for i, raw := range d.lines {
		l := strings.TrimSpace(raw)
		if l == "" || strings.HasPrefix(l, "//") || strings.HasPrefix(l, "/*") || strings.HasPrefix(l, "*") {
			continue
		}
		ln := strings.ToLower(l)
		if strings.HasPrefix(ln, "select ") || strings.HasPrefix(ln, "insert ") ||
			strings.HasPrefix(ln, "update ") || strings.HasPrefix(ln, "delete ") || strings.HasPrefix(ln, "merge ") {
			continue
		}
		if lhs, rhs, ok := detParseAssignment(l); ok {
			if host := normHost(lhs); host != "" {
				d.assigns[host] = append(d.assigns[host], detAssign{line: i + 1, rhs: rhs})
			}
		}
	}
}

// resolveBind resolves one legacy bind host at beforeLine into a Go
// expression. ok is false when no derived provenance exists.
func (d *detDerivedCtx) resolveBind(bind string, beforeLine int) (expr, typ string, ok bool) {
	if d == nil || strings.TrimSpace(bind) == "" {
		return "", "", false
	}
	host := normHost(bind)
	if host == "" {
		return "", "", false
	}
	d.ensureAssignments()
	a, found := d.assignmentBefore(host, beforeLine)
	if !found {
		return "", "", false
	}
	if expr, typ, ok := d.resolveExpr(a.rhs, a.line, 1, map[string]bool{host: true}); ok {
		return expr, typ, true
	}
	return "", "", false
}

// newLocal allocates a deterministic local name for a derived value.
func (d *detDerivedCtx) newLocal(host string) string {
	if d.used == nil {
		d.used = map[string]bool{}
	}
	base := strings.TrimSpace(host)
	base = strings.TrimPrefix(base, "c_")
	base = strings.TrimPrefix(base, "sql_")
	name := "derived" + common.Export(common.CamelGo(base))
	if name == "derived" {
		name = "derivedVal"
	}
	cand := name
	for i := 2; d.used[cand] || detLocalReserved(cand); i++ {
		cand = name + string(rune('0'+i))
		if i > 9 {
			break
		}
	}
	d.used[cand] = true
	return cand
}

func detLocalReserved(name string) bool {
	switch name {
	case "break", "default", "func", "interface", "select", "case", "defer",
		"go", "map", "struct", "chan", "else", "goto", "package", "switch",
		"const", "fallthrough", "if", "range", "type", "continue", "for",
		"import", "return", "var", "data", "err", "ctx", "request", "tx":
		return true
	}
	return false
}

func (d *detDerivedCtx) assignmentBefore(host string, beforeLine int) (detAssign, bool) {
	d.ensureAssignments()
	list := d.assigns[host]
	var best detAssign
	found := false
	for _, a := range list {
		if beforeLine > 0 && a.line >= beforeLine {
			continue
		}
		best, found = a, true
	}
	return best, found
}

// resolveExpr translates a C derived expression into a Go expression. It
// handles literals, identifiers (request/read/scalar/helper-local/define),
// assignment chains, C ternary `?:`, and boolean/count comparison/logical
// operators.
func (d *detDerivedCtx) resolveExpr(raw string, line, depth int, visited map[string]bool) (string, string, bool) {
	if depth > 6 {
		return "", "", false
	}
	raw = strings.TrimSpace(raw)
	raw = strings.TrimSpace(strings.TrimSuffix(raw, ";"))
	for strings.HasPrefix(raw, "(") && strings.HasSuffix(raw, ")") && detOuterParensBalanced(raw) {
		raw = strings.TrimSpace(raw[1 : len(raw)-1])
	}
	if raw == "" {
		return "", "", false
	}
	if cond, a, b, ok := detSplitTernary(raw); ok {
		ce, _, cok := d.resolveExpr(cond, line, depth+1, visited)
		if !cok {
			return "", "", false
		}
		ae, at, aok := d.resolveExpr(a, line, depth+1, cloneVisited(visited))
		be, bt, bok := d.resolveExpr(b, line, depth+1, cloneVisited(visited))
		if !aok || !bok {
			return "", "", false
		}
		typ := at
		if typ == "" {
			typ = bt
		}
		if typ == "" {
			typ = "string"
		}
		_ = bt
		expr := "func() " + typ + " { if " + ce + " { return " + ae + " }; return " + be + " }()"
		return expr, typ, true
	}
	if lit, typ, ok := detDerivedLiteral(raw); ok {
		return lit, typ, true
	}
	if id, ok := detSimpleIdent(raw); ok {
		return d.resolveIdent(id, line, depth, visited)
	}
	return d.resolveOperatorExpr(raw, line, depth, visited)
}

func cloneVisited(in map[string]bool) map[string]bool {
	out := make(map[string]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// resolveIdent resolves one C identifier through request provenance, read
// producers, scalar captures, helper locals, fn-helper params, assignment
// chains and compile-time defines.
func (d *detDerivedCtx) resolveIdent(name string, line, depth int, visited map[string]bool) (string, string, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", "", false
	}
	host := normHost(name)
	if d.reqMap != nil {
		if f := d.reqMap[host]; f != "" {
			return "request." + f, fieldTypeFromSpec(f, d.s, true), true
		}
	}
	if host == "" && d.byName != nil {
		if f := d.byName[strings.ToLower(name)]; f != "" {
			return "request." + f, fieldTypeFromSpec(f, d.s, true), true
		}
	}
	if d.locals != nil {
		if loc, ok := d.locals[host]; ok && loc.goName != "" {
			typ := loc.typ
			if typ == "" || strings.HasPrefix(typ, "*") {
				typ = "string"
			}
			return loc.goName, typ, true
		}
	}
	if d.declared != nil {
		if goType, ok := d.declared[name]; ok {
			typ := strings.TrimPrefix(strings.TrimSpace(goType), "*")
			if typ == "" {
				typ = "string"
			}
			return name, typ, true
		}
	}
	if d.scalarCaps != nil {
		if cap, ok := d.scalarCaps[host]; ok && cap != "" {
			return cap, "int64", true
		}
	}
	if d.producers != nil {
		if prd, ok := d.producers[host]; ok {
			if expr := detProducerExpr(prd); expr != "" {
				return expr, "string", true
			}
		}
	}
	if d.s != nil && d.s.Main != nil && d.s.Main.Entry != "" {
		if def, ok := d.s.Main.DefineAt(d.s.Main.Entry, line, name); ok {
			v := strings.TrimSpace(def.Value)
			if pred.IsLitText(v) {
				if lit, typ, ok := detDerivedLiteral(v); ok {
					return lit, typ, true
				}
			}
		}
	}
	if !visited[host] {
		visited[host] = true
		if a, ok := d.assignmentBefore(host, line); ok {
			if expr, typ, ok := d.resolveExpr(a.rhs, a.line, depth+1, visited); ok {
				return expr, typ, true
			}
		}
	}
	return "", "", false
}

// resolveOperatorExpr rewrites a C comparison/logical/arithmetic expression
// token by token, resolving every identifier through resolveIdent.
func (d *detDerivedCtx) resolveOperatorExpr(raw string, line, depth int, visited map[string]bool) (string, string, bool) {
	var sb strings.Builder
	varTypes := []string{}
	isBool := false
	hasOp := false
	hasArith := false
	i := 0
	for i < len(raw) {
		c := raw[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '\'' || c == '"':
			j := i + 1
			for j < len(raw) {
				if raw[j] == '\\' && j+1 < len(raw) {
					j += 2
					continue
				}
				if raw[j] == c {
					break
				}
				j++
			}
			if j >= len(raw) {
				return "", "", false
			}
			litTok := raw[i : j+1]
			if lit, _, ok := detDerivedLiteral(litTok); ok {
				sb.WriteString(" " + lit + " ")
			} else {
				return "", "", false
			}
			varTypes = append(varTypes, "string")
			i = j + 1
		case c == '_' || unicode.IsLetter(rune(c)):
			j := i
			for j < len(raw) && (raw[j] == '_' || unicode.IsLetter(rune(raw[j])) || unicode.IsDigit(rune(raw[j]))) {
				j++
			}
			// Function calls are not translated by the simple resolver.
			k := j
			for k < len(raw) && (raw[k] == ' ' || raw[k] == '\t') {
				k++
			}
			if k < len(raw) && raw[k] == '(' {
				return "", "", false
			}
			name := raw[i:j]
			if name == "true" || name == "false" {
				sb.WriteString(" " + name + " ")
				isBool = true
				varTypes = append(varTypes, "bool")
				i = j
				continue
			}
			expr, typ, ok := d.resolveIdent(name, line, depth+1, visited)
			if !ok {
				return "", "", false
			}
			sb.WriteString(" " + expr + " ")
			varTypes = append(varTypes, typ)
			i = j
		case c >= '0' && c <= '9':
			j := i
			for j < len(raw) && (raw[j] == '.' || (raw[j] >= '0' && raw[j] <= '9')) {
				j++
			}
			sb.WriteString(" " + raw[i:j] + " ")
			varTypes = append(varTypes, "int64")
			i = j
		default:
			two := ""
			if i+1 < len(raw) {
				two = raw[i : i+2]
			}
			switch two {
			case "&&", "||", "==", "!=", "<=", ">=":
				if two == "&&" || two == "||" || two == "==" || two == "!=" {
					isBool = true
				}
				hasOp = true
				sb.WriteString(" " + two + " ")
				i += 2
				continue
			case "<>":
				isBool, hasOp = true, true
				sb.WriteString(" != ")
				i += 2
				continue
			}
			switch c {
			case '<', '>':
				isBool, hasOp = true, true
				sb.WriteString(" " + string(c) + " ")
				i++
			case '!', '+', '-', '*', '/', '%':
				hasOp = true
				if c == '!' {
					isBool = true
				} else {
					hasArith = true
				}
				sb.WriteString(" " + string(c) + " ")
				i++
			case '(', ')':
				hasOp = true
				sb.WriteString(string(c))
				i++
			default:
				return "", "", false
			}
		}
	}
	if !hasOp && len(varTypes) == 0 {
		return "", "", false
	}
	if hasArith {
		for _, vt := range varTypes {
			if strings.TrimSpace(vt) == "string" || strings.HasPrefix(strings.TrimSpace(vt), "[]") || strings.TrimSpace(vt) == "bool" {
				return "", "", false
			}
		}
	}
	expr := strings.Join(strings.Fields(sb.String()), " ")
	// Normalize interior spaces around parentheses introduced by token join.
	expr = normalizeDetDerivedExpr(expr)
	typ := "string"
	if isBool {
		typ = "bool"
	} else if len(varTypes) > 0 {
		typ = varTypes[0]
	}
	return expr, typ, true
}

func normalizeDetDerivedExpr(expr string) string {
	expr = strings.ReplaceAll(expr, "( ", "(")
	expr = strings.ReplaceAll(expr, " )", ")")
	expr = strings.ReplaceAll(expr, "! ", "!")
	return expr
}

func detDerivedLiteral(raw string) (string, string, bool) {
	t := strings.TrimSpace(raw)
	if t == "" {
		return "", "", false
	}
	if goLit, ok := charLitToGoDet(t); ok {
		return goLit, "string", true
	}
	if strings.HasPrefix(t, `"`) && strings.HasSuffix(t, `"`) && len(t) >= 2 {
		return t, "string", true
	}
	if t == "true" || t == "false" {
		return t, "bool", true
	}
	num := strings.TrimRight(t, "LlUu")
	if isDetNumber(num) {
		if strings.Contains(num, ".") {
			return num, "float64", true
		}
		return num, "int64", true
	}
	return "", "", false
}

func detSimpleIdent(raw string) (string, bool) {
	t := strings.TrimSpace(raw)
	if t == "" {
		return "", false
	}
	for i := 0; i < len(t); i++ {
		c := t[i]
		if c == '_' || unicode.IsLetter(rune(c)) || (i > 0 && unicode.IsDigit(rune(c))) {
			continue
		}
		return "", false
	}
	if unicode.IsDigit(rune(t[0])) {
		return "", false
	}
	return t, true
}

func detOuterParensBalanced(s string) bool {
	if len(s) < 2 || s[0] != '(' || s[len(s)-1] != ')' {
		return false
	}
	depth := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'', '"':
			i = detSkipLiteral(s, i)
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 && i != len(s)-1 {
				return false
			}
		}
	}
	return depth == 0
}

// detSplitTernary splits a C ternary expression `cond ? a : b` at top level.
// Nested ternaries in either arm are preserved for recursive resolution.
func detSplitTernary(s string) (cond, a, b string, ok bool) {
	depth := 0
	q := 0 // ternary depth
	qIdx, colonIdx := -1, -1
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\'', '"':
			i = detSkipLiteral(s, i)
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		case '?':
			if depth == 0 {
				if q == 0 && qIdx < 0 {
					qIdx = i
				}
				q++
			}
		case ':':
			if depth == 0 && qIdx >= 0 {
				q--
				if q == 0 && colonIdx < 0 {
					colonIdx = i
				}
			}
		}
	}
	if qIdx < 0 || colonIdx < 0 || colonIdx <= qIdx {
		return "", "", "", false
	}
	return strings.TrimSpace(s[:qIdx]), strings.TrimSpace(s[qIdx+1 : colonIdx]), strings.TrimSpace(s[colonIdx+1:]), true
}

func fieldTypeFromSpec(goField string, s *Service, request bool) string {
	if s == nil {
		return "string"
	}
	// Map Go field name back to its FML field via request/response contract
	// is context-dependent; default string unless an occurrence slice is
	// known from source. A repeated request field used in a scalar comparison
	// is not a valid direct operand anyway, so string is the honest default.
	_ = request
	_ = goField
	return "string"
}

// buildDetScalarCaptures indexes scalar (COUNT) query row hosts to the
// deterministic capture variable so derived locals can reference counts.
func buildDetScalarCaptures(ordered []*detCall) map[string]string {
	out := map[string]string{}
	for _, dc := range ordered {
		if dc.shape != "scalar" || dc.query == nil {
			continue
		}
		for _, hv := range dc.query.RowShape {
			if h := normHost(hv); h != "" {
				out[h] = dc.capture
			}
		}
		for _, b := range dc.query.Binds {
			if h := normHost(b); h != "" {
				if _, ok := out[h]; !ok {
					out[h] = dc.capture
				}
			}
		}
	}
	return out
}

// irOccurrenceRepeated reports whether any occurrence metadata marks field
// repeated.
func irOccurrenceRepeated(m map[string]ir.Occurrence, field string) bool {
	o, ok := m[field]
	return ok && o.Repeated
}

func detSkipLiteral(s string, i int) int {
	q := s[i]
	for j := i + 1; j < len(s); j++ {
		if s[j] == '\\' && j+1 < len(s) {
			j++
			continue
		}
		if s[j] == q {
			return j
		}
	}
	return len(s) - 1
}
