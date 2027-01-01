package gen

import (
	"strconv"
	"strings"

	"tux-migration-tool/internal/flow"
	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/pred"
	"tux-migration-tool/internal/templates"
)

// detShapeCtx carries the endpoint-wide provenance a response add target can
// resolve against beyond the row helpers: request fields, helper out-param
// locals, earlier read captures, source assignments, and C constants.
type detShapeCtx struct {
	reqMap    map[string]string
	producers map[string]detProducer
	locals    map[string]detLocal
	// blockedLocals are host names owned by omitted helpers; they must not
	// be resolved via the source-assignment fallback either.
	blockedLocals map[string]bool
	source        string
	fn            string
	main          *ir.File

	assignBuilt bool
	assigns     map[string][]detAssign
	// reqFields indexes the endpoint's request contract by FML field name so
	// repeated response fields can iterate the matching request slice.
	reqFields  map[string]templates.FieldSpec
	tree       *flow.Tree
	derivedRes *detDerivedCtx
}

type detAssign struct {
	line int
	rhs  string
}

// detDirectPairs sources response fields that are not owned by a read row but
// have an explicit provenance: request copies, simple constants/literals,
// helper out-param locals, earlier row producers, or a simple assignment
// chain ending in one of those. Anything still unresolved is left for the
// caller's single TODO summary.
func detDirectPairs(adds []ir.FmlOp, respFields []templates.FieldSpec, owned map[string]int, localPairs []detFieldMap, ctx *detShapeCtx) []detFieldMap {
	if ctx == nil {
		return nil
	}
	have := map[string]bool{}
	for _, p := range localPairs {
		have[p.Resp] = true
	}
	// First add wins per response field, matching detRowPairs/detLocalPairs.
	firstAdd := map[string]ir.FmlOp{}
	for _, op := range adds {
		name := fieldFromFML(op.Field)
		if name == "" {
			continue
		}
		if _, ok := firstAdd[name]; !ok {
			firstAdd[name] = op
		}
	}
	var out []detFieldMap
	for _, rf := range respFields {
		if _, isRow := owned[rf.Name]; isRow || have[rf.Name] {
			continue
		}
		op, ok := firstAdd[rf.Name]
		if !ok {
			continue
		}
		raw := ctx.rawAddTarget(op.Line, op.Target)
		expr, ok := ctx.resolveValue(raw, op.Line, 0, map[string]bool{})
		if !ok || expr == "" {
			continue
		}
		out = append(out, detFieldMap{Resp: rf.Name, Expr: expr, Repeated: rf.Repeated || strings.HasPrefix(rf.Type, "[]")})
	}
	return out
}

func (c *detShapeCtx) rawAddTarget(line int, fallback string) string {
	if c == nil || c.source == "" || line < 1 {
		return fallback
	}
	lines := strings.Split(c.source, "\n")
	if line > len(lines) {
		return fallback
	}
	var b strings.Builder
	for l := line - 1; l < len(lines) && l < line+8; l++ {
		b.WriteString(lines[l])
		b.WriteString("\n")
		s := b.String()
		idx := strings.Index(s, "Fadd32")
		if idx < 0 {
			if strings.Contains(s, ";") {
				break
			}
			continue
		}
		k := idx + len("Fadd32")
		for k < len(s) && (s[k] == ' ' || s[k] == '\t' || s[k] == '\n' || s[k] == '\r') {
			k++
		}
		if k >= len(s) || s[k] != '(' {
			break
		}
		content, _, ok := detBalancedParens(s, k)
		if !ok {
			continue
		}
		args := detSplitTopArgs(content)
		if len(args) >= 3 {
			if a := strings.TrimSpace(args[2]); a != "" {
				return a
			}
		}
		break
	}
	return fallback
}

func (c *detShapeCtx) resolveValue(raw string, line, depth int, visited map[string]bool) (string, bool) {
	if depth > 4 {
		return "", false
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	parts := parseDetArg(raw)
	if parts.literal != "" {
		return detResponseLiteral(parts.literal)
	}
	root := strings.TrimSpace(parts.root)
	if root == "" {
		return "", false
	}
	host := normHost(root)
	if host == "" {
		return "", false
	}
	if c.reqMap != nil {
		if f := c.reqMap[host]; f != "" {
			return "request." + f, true
		}
	}
	if c.blockedLocals != nil && c.blockedLocals[host] {
		return "", false
	}
	if c.locals != nil {
		if loc, ok := c.locals[host]; ok && loc.goName != "" {
			return detLocalExpr(loc), true
		}
	}
	if c.producers != nil {
		if prd, ok := c.producers[host]; ok {
			if expr := detProducerExpr(prd); expr != "" {
				return expr, true
			}
		}
	}
	if c.main != nil && c.fn != "" {
		if d, ok := c.main.DefineAt(c.fn, line, root); ok {
			if v := strings.TrimSpace(d.Value); pred.IsLitText(v) {
				if expr, ok := detResponseLiteral(v); ok {
					return expr, true
				}
			}
		}
	}
	if !visited[host] {
		visited[host] = true
		if a, ok := c.assignmentFor(host, line); ok {
			if expr, ok := c.resolveValue(a.rhs, a.line, depth+1, visited); ok {
				return expr, true
			}
			if d := c.derivedResolver(); d != nil {
				if expr, _, ok := d.resolveExpr(a.rhs, a.line, 1, map[string]bool{host: true}); ok {
					return expr, true
				}
			}
		}
	}
	if d := c.derivedResolver(); d != nil {
		if expr, _, ok := d.resolveExpr(raw, line, 1, map[string]bool{}); ok {
			return expr, true
		}
		if expr, _, ok := d.resolveBind(root, line); ok {
			return expr, true
		}
	}
	return "", false
}

// derivedResolver lazily builds the derived-local resolver for response
// shaping.
func (c *detShapeCtx) derivedResolver() *detDerivedCtx {
	if c == nil || c.source == "" {
		return nil
	}
	if c.derivedRes == nil {
		d := newDetDerivedCtx(nil, c.reqMap, nil, c.producers)
		d.lines = strings.Split(c.source, "\n")
		d.locals = c.locals
		d.tree = c.tree
		d.s = &Service{source: c.source, Main: c.main}
		c.derivedRes = d
	}
	return c.derivedRes
}

func (c *detShapeCtx) assignmentFor(host string, beforeLine int) (detAssign, bool) {
	c.ensureAssignments()
	list := c.assigns[host]
	if d := c.derivedResolver(); d != nil && d.tree != nil {
		d.ensureAssignments()
		if d.ctrl == nil {
			d.ctrl = buildDetControlIndex(d.tree, len(d.lines)+2)
		}
		useAnc := d.ctrl.ancestryOf(beforeLine)
		var best detAssign
		found := false
		for _, a := range d.assigns[host] {
			if beforeLine > 0 && a.line > beforeLine {
				continue
			}
			if d.ctrl.inLoop(a.line) || !d.ctrl.dominates(a.line, useAnc) {
				continue
			}
			if d.hostOverwrittenByQuery(host, a.line, beforeLine) {
				continue
			}
			if !found || a.line > best.line {
				best, found = a, true
			}
		}
		if found {
			overridden := false
			for _, a := range d.assigns[host] {
				if a.line <= best.line || (beforeLine > 0 && a.line > beforeLine) {
					continue
				}
				if d.hostOverwrittenByQuery(host, a.line, beforeLine) {
					continue
				}
				if d.ctrl.inLoop(a.line) || (d.ctrl.mayReach(a.line, useAnc) && !d.ctrl.dominates(a.line, useAnc)) {
					overridden = true
					break
				}
			}
			if !overridden {
				return best, true
			}
		}
		if len(d.assigns[host]) > 0 {
			// Branch/loop-dependent: do not fall back to the lexical last
			// assignment; resolveValue's derived-resolver path can still
			// build a complete if/else chain or leave it unresolved.
			return detAssign{}, false
		}
	}
	var best detAssign
	found := false
	for _, a := range list {
		if a.line > beforeLine {
			continue
		}
		best = a
		found = true
	}
	if found {
		return best, true
	}
	return detAssign{}, false
}

func (c *detShapeCtx) ensureAssignments() {
	if c.assignBuilt {
		return
	}
	c.assignBuilt = true
	c.assigns = map[string][]detAssign{}
	if c.source == "" {
		return
	}
	lines := strings.Split(c.source, "\n")
	for i, raw := range lines {
		l := strings.TrimSpace(raw)
		if l == "" || strings.HasPrefix(l, "//") || strings.HasPrefix(l, "/*") || strings.HasPrefix(l, "*") {
			continue
		}
		if ln := strings.ToLower(l); strings.HasPrefix(ln, "select ") || strings.HasPrefix(ln, "insert ") ||
			strings.HasPrefix(ln, "update ") || strings.HasPrefix(ln, "delete ") || strings.HasPrefix(ln, "merge ") {
			continue
		}
		if lhs, rhs, ok := detParseAssignment(l); ok {
			if host := normHost(lhs); host != "" {
				c.assigns[host] = append(c.assigns[host], detAssign{line: i + 1, rhs: rhs})
			}
		}
	}
}

func detParseAssignment(line string) (lhs, rhs string, ok bool) {
	if strings.HasPrefix(line, "if ") || strings.HasPrefix(line, "if(") ||
		strings.HasPrefix(line, "for ") || strings.HasPrefix(line, "for(") ||
		strings.HasPrefix(line, "while ") || strings.HasPrefix(line, "while(") ||
		strings.HasPrefix(line, "else") || strings.HasPrefix(line, "return") {
		return "", "", false
	}
	if strings.HasPrefix(line, "strcpy(") {
		content, _, ok := detBalancedParens(line, strings.IndexByte(line, '('))
		if !ok {
			return "", "", false
		}
		args := detSplitTopArgs(content)
		if len(args) < 2 {
			return "", "", false
		}
		lhsParts := parseDetArg(args[0])
		if lhsParts.root == "" {
			return "", "", false
		}
		return lhsParts.root, strings.TrimSpace(args[1]), true
	}
	idx := -1
	depth := 0
	quote := byte(0)
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(line) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		case '=':
			if depth != 0 {
				continue
			}
			if i+1 < len(line) && (line[i+1] == '=') {
				continue
			}
			if i > 0 && strings.ContainsRune("=!<>+-*/%&|^", rune(line[i-1])) {
				continue
			}
			idx = i
			i = len(line)
		}
	}
	if idx <= 0 {
		return "", "", false
	}
	lhs = strings.TrimSpace(line[:idx])
	rhs = strings.TrimSpace(line[idx+1:])
	if j := strings.Index(rhs, ";"); j >= 0 {
		rhs = strings.TrimSpace(rhs[:j])
	}
	if rhs == "" {
		return "", "", false
	}
	// Only a plain assignment target (identifier, optional .arr/subscript) is
	// recorded; field writes are not C locals.
	if strings.ContainsAny(lhs, " \t()") {
		return "", "", false
	}
	parts := parseDetArg(lhs)
	if parts.root == "" {
		return "", "", false
	}
	return parts.root, rhs, true
}

// detResponseLiteral renders one C literal as a Go string expression for a
// response field (all response model fields are string).
func detResponseLiteral(raw string) (string, bool) {
	t := strings.TrimSpace(raw)
	if t == "" {
		return "", false
	}
	if goLit, ok := charLitToGoDet(t); ok {
		return goLit, true
	}
	if strings.HasPrefix(t, `"`) && strings.HasSuffix(t, `"`) && len(t) >= 2 {
		return t, true
	}
	num := strings.TrimRight(t, "LlUu")
	if isDetNumber(num) {
		return strconv.Quote(num), true
	}
	return "", false
}

// detLocalExpr renders a helper out-param local for a string response field.
func detLocalExpr(loc detLocal) string {
	if loc.typ != "" && loc.typ != "string" {
		return `fmt.Sprintf("%v", ` + loc.goName + ")"
	}
	return loc.goName
}
