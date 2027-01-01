package gen

import (
	"fmt"
	"strings"
	"unicode"

	"tux-migration-tool/internal/common"
	"tux-migration-tool/internal/flow"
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

	// tree enables control-flow/dominance-aware assignment resolution: an
	// assignment guarded by a branch arm or loop does not dominate a use on
	// every path and must never be flattened into an invented constant.
	tree *flow.Tree
	ctrl *detControlIndex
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
	expr, typ, _, ok = d.resolveBindStatus(bind, beforeLine)
	return expr, typ, ok
}

// resolveBindStatus is resolveBind plus a human-readable reason when an
// assignment exists but cannot be resolved safely (for example a
// branch-dependent or loop-carried assignment). The reason lets the caller
// emit an explicit unresolved TODO instead of silently passing a constant
// that only one path sets.
func (d *detDerivedCtx) resolveBindStatus(bind string, beforeLine int) (expr, typ, reason string, ok bool) {
	if d == nil || strings.TrimSpace(bind) == "" {
		return "", "", "", false
	}
	host := normHost(bind)
	if host == "" {
		return "", "", "", false
	}
	d.ensureAssignments()
	return d.resolveAssignedHost(host, beforeLine, 1, map[string]bool{host: true})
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
	if d.tree == nil || d.ctrl == nil {
		// No flow tree: preserve the legacy lexical choice for callers that
		// have no control-flow evidence to consult.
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
	var best detAssign
	found := false
	useAnc := d.ctrl.ancestryOf(beforeLine)
	for _, a := range list {
		if beforeLine > 0 && a.line >= beforeLine {
			continue
		}
		if d.ctrl.inLoop(a.line) || !d.ctrl.dominates(a.line, useAnc) {
			continue
		}
		best, found = a, true
	}
	return best, found
}

// resolveAssignedHost resolves host's value at beforeLine using the flow
// tree: a single dominating assignment, or a complete if/else(if) chain whose
// arms assign constant/derived values. Branch-dependent or loop-carried
// assignments with no complete chain fail loudly via reason rather than
// selecting the lexically last arm.
func (d *detDerivedCtx) resolveAssignedHost(host string, beforeLine, depth int, visited map[string]bool) (expr, typ, reason string, ok bool) {
	if d == nil || host == "" || depth > 6 {
		return "", "", "", false
	}
	d.ensureAssignments()
	if d.ctrl == nil && d.tree != nil {
		d.ctrl = buildDetControlIndex(d.tree, len(d.lines)+2)
	}
	list := d.assigns[host]
	if len(list) == 0 {
		return "", "", "", false
	}
	if d.ctrl == nil {
		// Legacy lexical fallback (no flow tree available).
		var best detAssign
		found := false
		for _, a := range list {
			if beforeLine > 0 && a.line >= beforeLine {
				continue
			}
			best, found = a, true
		}
		if !found {
			return "", "", "", false
		}
		if expr, typ, ok := d.resolveExpr(best.rhs, best.line, depth+1, cloneVisited(visited)); ok {
			return expr, typ, "", true
		}
		return "", "", "assignment at line " + fmt.Sprint(best.line) + " has no resolvable expression", false
	}
	useAnc := d.ctrl.ancestryOf(beforeLine)

	var dom *detAssign
	var overrides []detAssign
	loopAfterDom := false
	// First pass: latest dominating, non-loop assignment.
	for i := range list {
		a := list[i]
		if beforeLine > 0 && a.line >= beforeLine {
			continue
		}
		if d.ctrl.inLoop(a.line) {
			continue
		}
		if d.hostOverwrittenByQuery(host, a.line, beforeLine) {
			continue
		}
		if d.ctrl.dominates(a.line, useAnc) {
			if dom == nil || a.line > dom.line {
				copyA := a
				dom = &copyA
			}
		}
	}
	domLine := 0
	if dom != nil {
		domLine = dom.line
	}
	// Second pass: branch/loop assignments after dom that can reach the use
	// on some path. If any exist, dom alone is not the value on every path.
	for _, a := range list {
		if beforeLine > 0 && a.line >= beforeLine {
			continue
		}
		if d.hostOverwrittenByQuery(host, a.line, beforeLine) {
			continue
		}
		if a.line <= domLine {
			continue
		}
		if d.ctrl.inLoop(a.line) {
			loopAfterDom = true
			continue
		}
		if d.ctrl.dominates(a.line, useAnc) {
			continue // already reflected in dom
		}
		if !d.ctrl.mayReach(a.line, useAnc) {
			continue
		}
		overrides = append(overrides, a)
	}
	if loopAfterDom && len(overrides) == 0 {
		return "", "", "loop-carried assignment never dominates the call site", false
	}
	if len(overrides) == 0 {
		if dom == nil {
			return "", "", "", false
		}
		if expr, typ, ok := d.resolveExpr(dom.rhs, dom.line, depth+1, cloneVisited(visited)); ok {
			return expr, typ, "", true
		}
		return "", "", "assignment at line " + fmt.Sprint(dom.line) + " has no resolvable expression", false
	}
	// Try to combine the overrides as one complete if/else(if) chain.
	chainExpr, chainTyp, chainOK := d.resolveAssignChain(host, overrides, dom, beforeLine, depth, visited)
	if chainOK {
		return chainExpr, chainTyp, "", true
	}
	if loopAfterDom {
		return "", "", "loop-carried assignment never dominates the call site", false
	}
	return "", "", "branch-dependent assignment is not a complete if/else chain (not flattened to a constant)", false
}

// resolveAssignChain attempts to collapse overrides (assignments inside
// mutually exclusive arms of one if/elseif/else chain) into a conditional Go
// expression. dom, when non-nil, supplies the value for paths an arm leaves
// unchanged (a chain without else). Every condition and arm value must resolve
// or the chain stays explicitly unresolved.
func (d *detDerivedCtx) resolveAssignChain(host string, overrides []detAssign, dom *detAssign, beforeLine, depth int, visited map[string]bool) (string, string, bool) {
	if len(overrides) == 0 || d.ctrl == nil {
		return "", "", false
	}
	// All overrides must sit directly in arms of the same chain, under the
	// same parent ancestry.
	var chain []*flow.Node
	var parentAnc []*flow.Node
	armAssign := map[*flow.Node]detAssign{}
	for _, a := range overrides {
		anc := d.ctrl.ancestryOf(a.line)
		if len(anc) == 0 {
			return "", "", false
		}
		arm := anc[len(anc)-1]
		if arm.Kind != flow.KindBranch {
			return "", "", false
		}
		if len(anc) > 0 && anc[len(anc)-1].EndLine >= beforeLine {
			return "", "", false
		}
		ch := d.ctrl.branchChainFor(arm)
		if len(ch) == 0 {
			return "", "", false
		}
		if chain == nil {
			chain = ch
			if len(anc) > 1 {
				parentAnc = anc[:len(anc)-1]
			}
		} else {
			if !sameNodeSlice(chain, ch) {
				return "", "", false
			}
			if !sameNodeSlice(parentAnc, anc[:len(anc)-1]) {
				return "", "", false
			}
		}
		if len(anc) != len(parentAnc)+1 {
			return "", "", false
		}
		if prev, exists := armAssign[arm]; !exists || a.line > prev.line {
			armAssign[arm] = a
		}
	}
	if len(chain) == 0 {
		return "", "", false
	}
	// The chain must be complete (has else) or have a dominating fallback.
	hasElse := chain[len(chain)-1].Sub == "else"
	if !hasElse && dom == nil {
		return "", "", false
	}
	// Every override must be one of the chain arms and dominate its arm's end.
	for arm := range armAssign {
		found := false
		for _, c := range chain {
			if c == arm {
				found = true
				break
			}
		}
		if !found {
			return "", "", false
		}
	}
	var fallbackExpr, fallbackTyp string
	if dom != nil {
		e, t, ok := d.resolveExpr(dom.rhs, dom.line, depth+1, cloneVisited(visited))
		if !ok {
			return "", "", false
		}
		fallbackExpr, fallbackTyp = e, t
	}
	type armVal struct {
		cond string
		expr string
	}
	var arms []armVal
	var elseVal, elseTyp string
	typ := ""
	for _, c := range chain {
		if c.Sub == "else" {
			if a, ok := armAssign[c]; ok {
				e, t, ok := d.resolveExpr(a.rhs, a.line, depth+1, cloneVisited(visited))
				if !ok {
					return "", "", false
				}
				elseVal, elseTyp = e, t
			} else {
				elseVal, elseTyp = fallbackExpr, fallbackTyp
			}
			if elseVal == "" {
				return "", "", false
			}
			if typ == "" {
				typ = elseTyp
			} else if elseTyp != typ {
				return "", "", false
			}
			continue
		}
		condText := strings.TrimSpace(c.Cond)
		if condText == "" {
			return "", "", false
		}
		ce, ct, ok := d.resolveExpr(condText, c.Line, depth+1, cloneVisited(visited))
		if !ok || ct != "bool" || ce == "" {
			return "", "", false
		}
		valExpr, valTyp := fallbackExpr, fallbackTyp
		if a, ok := armAssign[c]; ok {
			e, t, ok := d.resolveExpr(a.rhs, a.line, depth+1, cloneVisited(visited))
			if !ok {
				return "", "", false
			}
			valExpr, valTyp = e, t
		}
		if valExpr == "" {
			return "", "", false
		}
		if typ == "" {
			typ = valTyp
		} else if valTyp != typ {
			return "", "", false
		}
		arms = append(arms, armVal{cond: ce, expr: valExpr})
	}
	if typ == "" {
		typ = "string"
	}
	if elseVal == "" {
		if !hasElse || fallbackExpr == "" {
			return "", "", false
		}
		elseVal = fallbackExpr
	}
	var sb strings.Builder
	sb.WriteString("func() " + typ + " {")
	for _, a := range arms {
		sb.WriteString(" if " + a.cond + " { return " + a.expr + " };")
	}
	sb.WriteString(" return " + elseVal + " }()")
	return sb.String(), typ, true
}

// hostOverwrittenByQuery reports whether a query's INTO/FETCH row shape
// writes host at a source site strictly between afterLine and beforeLine.
// A plain assignment before such a query is only a zero-initializer, not the
// value the call should receive.
func (d *detDerivedCtx) hostOverwrittenByQuery(host string, afterLine, beforeLine int) bool {
	if d == nil || d.s == nil || d.s.Main == nil || host == "" {
		return false
	}
	for _, q := range d.s.Main.Queries {
		if q == nil {
			continue
		}
		writes := false
		for _, hv := range q.RowShape {
			if normHost(hv) == host {
				writes = true
				break
			}
		}
		if !writes {
			continue
		}
		if q.StartLine > afterLine && (beforeLine <= 0 || q.StartLine < beforeLine) {
			return true
		}
		for _, site := range querySiteLines(q) {
			if site > afterLine && (beforeLine <= 0 || site < beforeLine) {
				return true
			}
		}
	}
	return false
}

// detControlIndex maps source lines to their enclosing branch/loop ancestry
// from a flow tree, plus parent/children links for recognizing if/else chains.
type detControlIndex struct {
	ancestry map[int][]*flow.Node
	parent   map[*flow.Node]*flow.Node
	children map[*flow.Node][]*flow.Node
}

func buildDetControlIndex(tree *flow.Tree, numLines int) *detControlIndex {
	idx := &detControlIndex{
		ancestry: map[int][]*flow.Node{},
		parent:   map[*flow.Node]*flow.Node{},
		children: map[*flow.Node][]*flow.Node{},
	}
	if tree == nil {
		return idx
	}
	if numLines < 1 {
		numLines = 1
	}
	var build func(nodes []*flow.Node, path []*flow.Node, parent *flow.Node)
	build = func(nodes []*flow.Node, path []*flow.Node, parent *flow.Node) {
		if parent == nil {
			// Register root children under nil parent explicitly.
			idx.children[nil] = nodes
		} else if _, ok := idx.children[parent]; !ok {
			idx.children[parent] = nodes
		}
		for _, n := range nodes {
			if n == nil {
				continue
			}
			if n.Kind == flow.KindBranch || n.Kind == flow.KindLoop {
				p2 := append(append([]*flow.Node(nil), path...), n)
				idx.parent[n] = parent
				lo, hi := n.Line, n.EndLine
				if lo < 1 {
					lo = 1
				}
				if hi >= numLines {
					hi = numLines - 1
				}
				for l := lo; l <= hi; l++ {
					idx.ancestry[l] = append([]*flow.Node(nil), p2...)
				}
				build(n.Children, p2, n)
			} else {
				build(n.Children, path, parent)
			}
		}
	}
	build(tree.Root, nil, nil)
	return idx
}

func (idx *detControlIndex) ancestryOf(line int) []*flow.Node {
	if idx == nil {
		return nil
	}
	return idx.ancestry[line]
}

func (idx *detControlIndex) inLoop(line int) bool {
	for _, n := range idx.ancestryOf(line) {
		if n.Kind == flow.KindLoop {
			return true
		}
	}
	return false
}

// dominates reports whether an assignment at aLine has an enclosing
// branch/loop ancestry that is a prefix of useAnc (so every path reaching the
// use executes it).
func (idx *detControlIndex) dominates(aLine int, useAnc []*flow.Node) bool {
	if idx == nil {
		return false
	}
	aAnc := idx.ancestryOf(aLine)
	if len(aAnc) > len(useAnc) {
		return false
	}
	for i := range aAnc {
		if aAnc[i] != useAnc[i] {
			return false
		}
	}
	return true
}

// mayReach reports whether an assignment in a branch arm could execute on
// some path reaching the use: mutually exclusive arms of the same if/else
// chain cannot, while an enclosing branch or a chain that falls through can.
func (idx *detControlIndex) mayReach(aLine int, useAnc []*flow.Node) bool {
	if idx == nil {
		return false
	}
	aAnc := idx.ancestryOf(aLine)
	common := 0
	for common < len(aAnc) && common < len(useAnc) && aAnc[common] == useAnc[common] {
		common++
	}
	if common == len(aAnc) || common == len(useAnc) {
		return true
	}
	aNode, uNode := aAnc[common], useAnc[common]
	if aNode.Kind == flow.KindBranch && uNode.Kind == flow.KindBranch {
		ach := idx.branchChainFor(aNode)
		for _, n := range ach {
			if n == uNode {
				return false // mutually exclusive arms of one chain
			}
		}
	}
	return true
}

// branchChainFor returns the if/elseif/else sibling chain containing arm, or
// nil when arm is not part of such a chain.
func (idx *detControlIndex) branchChainFor(arm *flow.Node) []*flow.Node {
	if idx == nil || arm == nil || arm.Kind != flow.KindBranch {
		return nil
	}
	if arm.Sub != "if" && arm.Sub != "elseif" && arm.Sub != "else" {
		return nil
	}
	siblings := idx.children[idx.parent[arm]]
	for i := 0; i < len(siblings); {
		if siblings[i] == nil || siblings[i].Kind != flow.KindBranch || siblings[i].Sub != "if" {
			i++
			continue
		}
		j := i + 1
		for j < len(siblings) && siblings[j] != nil && siblings[j].Kind == flow.KindBranch &&
			(siblings[j].Sub == "elseif" || siblings[j].Sub == "else") {
			j++
			if siblings[j-1].Sub == "else" {
				break
			}
		}
		for k := i; k < j; k++ {
			if siblings[k] == arm {
				return siblings[i:j]
			}
		}
		i = j
	}
	return nil
}

func sameNodeSlice(a, b []*flow.Node) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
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
		if expr, typ, _, ok := d.resolveAssignedHost(host, line, depth+1, visited); ok {
			return expr, typ, true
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
