package gen

import (
	"fmt"
	"go/token"
	"sort"
	"strconv"
	"strings"

	"tux-migration-tool/internal/flow"
	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/plan"
)

// detFlowMode selects the call-emission contract the flow walker renders.
type detFlowMode int

const (
	detFlowController detFlowMode = iota
	detFlowFnHelper
)

// detEvent is one store/helper call event placed in a flow node.
type detEvent struct {
	line  int
	kind  int // 0 = store, 1 = helper, 2 = multi-variant cursor dispatch
	dc    *detCall
	h     *detHelper
	group *detCursorGroup
}

// detCursorGroup is a multi-variant dynamic cursor family owned by one
// endpoint: the variants must be selected by their legacy guards, never
// called sequentially.
type detCursorGroup struct {
	name     string
	line     int
	variants []detCursorVariant
}

type detCursorVariant struct {
	dc    *detCall
	guard string
}

// detItem is a flow-tree node (or a bare event leaf) used by the renderer.
type detItem struct {
	node     *flow.Node
	events   []*detEvent
	children []*detItem
	line     int
}

// detFlowGap records one branch/loop the renderer could not project.
type detFlowGap struct {
	kind string
	line int
	cond string
}

// detFlowRenderer walks an endpoint or helper flow tree and emits store/helper
// calls inside their enclosing transliterable branches and loops. Constructs a
// named flow rule elides (request guards, debug branches, cursor plumbing,
// SQLCODE error checks, Fadd result loops) are skipped without a gap; anything
// else that carries or guards a planned call is dropped with a stable
// R-CONTROL-FLOW-NOT-RENDERED gap rather than hoisted out of its guard.
type detFlowRenderer struct {
	s    *Service
	mode detFlowMode
	tree *flow.Tree

	cond  detCondCtx
	hints map[int]flow.HintKind

	sqlCovered   map[*flow.Node]bool
	allEvents    []*detEvent
	captureByQID map[string]string
	softRoot     *flow.Node

	// scopeRoot is the condition arm this controller method already
	// represents (condition / conditionRef endpoints). Its own guard is
	// endpoint selection, not body logic, so render only its children.
	scopeRoot *flow.Node
	// scenarioElide marks dispatch-arm branches the scenario fold proved
	// true under the scenario assumption. Their guards are also endpoint
	// selection; their children render in place, without the predicate.
	scenarioElide map[*flow.Node]bool
	// scenarioResidual replaces a mixed folded branch predicate with the
	// business residual (axis terms removed) rather than the full legacy
	// condition, so a real inner check survives while the dispatch predicate
	// stays out of the rendered controller.
	scenarioResidual map[*flow.Node]string

	methodName string
	outs       []plan.FnParam
	voidRet    bool
	fnReturn   string // full Go return type for fn-helper failure/success tails
	inClosure  bool
	errDecl    bool

	// predecl marks controller reads whose capture is declared at method
	// scope because the call itself sits inside a branch/loop.
	predecl map[*detCall]bool

	preDecls []string
	preSeen  map[string]bool

	total    int
	rendered int
	elided   int
	missing  int
	gaps     []detFlowGap

	renderedLines  map[int]bool
	emittedCalls   map[*detCall]bool
	emittedHelpers map[*detHelper]bool
	renderedBodies int

	// emittedDepth records the flow nesting depth at which each emitted call
	// or helper landed (0 = method/closure root, >0 = inside a branch/loop).
	emittedDepth       map[*detCall]int
	emittedHelperDepth map[*detHelper]int

	// preambleSpans are source [start,end] pairs from the scenario slice's
	// shared preamble. Events on those lines are root-level method-scope
	// events; they are never relocated into a later arm.
	preambleSpans [][2]int

	// droppedEvents are events that could not be attached to any kept flow
	// node or preamble span. They stay omitted (accounted in the omitted
	// inventory) rather than being hoisted unguarded.
	droppedEvents map[*detEvent]bool

	// skipCalls are planned calls force-omitted because they cannot be
	// safely declared (e.g. a nested read with no capture type).
	skipCalls map[*detCall]bool

	// cursorGroups are multi-variant dynamic cursor families rendered as one
	// guarded dispatch instead of unconditional sequential calls.
	cursorGroups []*detCursorGroup
	dispatchCall map[*detCall]bool
}

func newDetFlowRenderer(s *Service, mode detFlowMode, tree *flow.Tree, ctx detCondCtx, ordered []*detCall, helpers []detHelper, methodName string, cursorGroups ...[]*detCursorGroup) *detFlowRenderer {
	r := &detFlowRenderer{
		s:                  s,
		mode:               mode,
		tree:               tree,
		cond:               ctx,
		hints:              map[int]flow.HintKind{},
		sqlCovered:         map[*flow.Node]bool{},
		captureByQID:       map[string]string{},
		methodName:         methodName,
		predecl:            map[*detCall]bool{},
		preSeen:            map[string]bool{},
		renderedLines:      map[int]bool{},
		emittedCalls:       map[*detCall]bool{},
		emittedHelpers:     map[*detHelper]bool{},
		emittedDepth:       map[*detCall]int{},
		emittedHelperDepth: map[*detHelper]int{},
		droppedEvents:      map[*detEvent]bool{},
		skipCalls:          map[*detCall]bool{},
		dispatchCall:       map[*detCall]bool{},
	}
	if tree != nil {
		for _, h := range flow.Match(tree) {
			if _, seen := r.hints[h.Line]; !seen {
				r.hints[h.Line] = h.Kind
			}
		}
	}
	for _, dc := range ordered {
		if dc == nil {
			continue
		}
		if dc.queryID != "" {
			r.captureByQID[dc.queryID] = dc.capture
		}
		if dc.canonKey != "" {
			if _, ok := r.captureByQID[dc.canonKey]; !ok {
				r.captureByQID[dc.canonKey] = dc.capture
			}
		}
	}
	if len(cursorGroups) > 0 && len(cursorGroups[0]) > 0 {
		r.cursorGroups = cursorGroups[0]
		for _, g := range r.cursorGroups {
			if g == nil {
				continue
			}
			for _, v := range g.variants {
				if v.dc != nil {
					r.dispatchCall[v.dc] = true
				}
			}
		}
	}
	var evs []*detEvent
	for _, dc := range ordered {
		if r.dispatchCall[dc] {
			continue
		}
		evs = append(evs, &detEvent{line: dc.line, kind: 0, dc: dc})
	}
	for _, g := range r.cursorGroups {
		if g != nil && len(g.variants) > 0 {
			evs = append(evs, &detEvent{line: g.line, kind: 2, group: g})
		}
	}
	for i := range helpers {
		evs = append(evs, &detEvent{line: helpers[i].line, kind: 1, h: &helpers[i]})
	}
	sort.SliceStable(evs, func(i, j int) bool {
		if evs[i].line != evs[j].line {
			return evs[i].line < evs[j].line
		}
		return evs[i].kind < evs[j].kind
	})
	r.allEvents = evs
	if tree != nil {
		callLines := map[int]bool{}
		for _, dc := range ordered {
			if dc != nil {
				callLines[dc.line] = true
			}
		}
		r.markSQLCodeCovered(tree.Root, callLines)
	}
	return r
}

// setFnHelper configures the fn-helper emission contract (legacy bool form).
func (r *detFlowRenderer) setFnHelper(outs []plan.FnParam, voidRet, inClosure bool) {
	ret := "int"
	if voidRet {
		ret = ""
	}
	r.setFnHelperReturn(outs, ret, inClosure)
}

// setFnHelperReturn configures the fn-helper emission contract with the
// helper's exact Go return type (int legacy status, pointer/struct, scalar,
// or void).
func (r *detFlowRenderer) setFnHelperReturn(outs []plan.FnParam, returnType string, inClosure bool) {
	r.outs = outs
	r.voidRet = returnType == ""
	r.fnReturn = returnType
	r.inClosure = inClosure
}

func (r *detFlowRenderer) markSQLCodeCovered(nodes []*flow.Node, callLines map[int]bool) {
	for i, n := range nodes {
		if n.Kind == flow.KindBranch && detStatusPolicyArm(n.Cond) {
			if i > 0 {
				prev := nodes[i-1]
				covered := prev.Kind == flow.KindSQL || r.sqlCovered[prev]
				if prev.Kind == flow.KindStmt || prev.Kind == flow.KindUnknown {
					for l := prev.Line; l <= prev.EndLine; l++ {
						if callLines[l] {
							covered = true
							break
						}
					}
				}
				if callLines[prev.Line] {
					covered = true
				}
				if covered {
					r.sqlCovered[n] = true
				}
			}
		}
		r.markSQLCodeCovered(n.Children, callLines)
	}
}

// detStatusPolicyArm reports whether a branch condition is a pure SQL status
// policy arm owned by the error-policy layer: a strict/tolerant guard
// (`SQLCODE != 0`, `SQLCODE != 0 && SQLCODE != NO_DATA_FOUND`) or the benign
// success arm (`SQLCODE == NO_DATA_FOUND`). Mixed business predicates are not
// policy arms and stay gated by normal predicate translation.
func detStatusPolicyArm(cond string) bool {
	if strings.TrimSpace(cond) == "" {
		return false
	}
	return flow.ParseGuardPolicy(cond).IsSet() || flow.IsBenignStatusCond(cond)
}

// setScopeRoot configures a controller endpoint already selected to one
// condition/conditionRef arm: only that arm's inner body is rendered, never
// its own dispatch guard.
func (r *detFlowRenderer) setScopeRoot(n *flow.Node) {
	r.scopeRoot = n
}

// setScenarioFold configures scenario-satisfied branch guards to elide and
// mixed folded predicates to replace with their business residual.
func (r *detFlowRenderer) setScenarioFold(elide map[*flow.Node]bool, residual map[*flow.Node]string) {
	r.scenarioElide = elide
	r.scenarioResidual = residual
}

// setPreambleSpans records the scenario slice's shared preamble line spans
// (flattened [start,end] pairs). Events on these lines render at method scope
// before the body, in source order.
func (r *detFlowRenderer) setPreambleSpans(spans []int) {
	for i := 0; i+1 < len(spans); i += 2 {
		r.preambleSpans = append(r.preambleSpans, [2]int{spans[i], spans[i+1]})
	}
}

// setSkipCalls marks planned calls the renderer must not emit.
func (r *detFlowRenderer) setSkipCalls(skip map[*detCall]bool) {
	if skip == nil {
		return
	}
	for dc := range skip {
		r.skipCalls[dc] = true
	}
}

func (r *detFlowRenderer) inPreamble(line int) bool {
	for _, sp := range r.preambleSpans {
		if line >= sp[0] && line <= sp[1] {
			return true
		}
	}
	return false
}

// omittedDetail renders the stable detail clause for one omitted call/helper,
// citing the nearest unrenderable flow gap when one exists.
func (r *detFlowRenderer) omittedDetail(line int) string {
	var best *detFlowGap
	bestLine := -1
	for i := range r.gaps {
		g := &r.gaps[i]
		if g.line <= line && g.line > bestLine {
			best, bestLine = g, g.line
		}
	}
	if best == nil {
		// Fall back to the closest gap after the call, if any.
		bestDist := 1 << 30
		for i := range r.gaps {
			g := &r.gaps[i]
			d := g.line - line
			if d < 0 {
				d = -d
			}
			if d < bestDist {
				best, bestDist = g, d
			}
		}
	}
	if best != nil {
		return fmt.Sprintf("guarded by an unrendered branch/loop at line %d; call not emitted (not hoisted)", best.line)
	}
	return "not projected by the deterministic walk; call not emitted (not hoisted)"
}

// render produces the structured body for the span [lo, hi] and returns the
// rendered text plus the flow-gap TODOs and hoisted pre declarations.
func (r *detFlowRenderer) render(lo, hi int) (body string, todos []string, pre []string) {
	if r.mode == detFlowController && r.tree != nil && r.scopeRoot == nil && r.softRoot == nil {
		for _, n := range r.tree.Root {
			if n.Kind == flow.KindBranch && n.Line == lo && n.EndLine == hi {
				r.softRoot = n
				break
			}
		}
	}
	r.relocateEvents(lo, hi)
	var sb strings.Builder
	if r.tree == nil {
		items := r.buildItems(nil, r.allEvents, lo, hi)
		sb.WriteString(r.renderItems(items, ""))
	} else if r.scopeRoot != nil {
		// The selected arm's header is the endpoint selection, not body
		// logic: start inside it so no ancestor/sibling guard re-emits.
		items := r.buildItems(r.scopeRoot.Children, r.allEvents, r.scopeRoot.Line, r.scopeRoot.EndLine)
		sb.WriteString(r.renderItems(items, ""))
	} else {
		items := r.buildItems(r.tree.Root, r.allEvents, lo, hi)
		sb.WriteString(r.renderItems(items, ""))
	}
	body = sb.String()
	return body, r.flowTODOs(), r.preDecls
}

func (r *detFlowRenderer) buildItems(nodes []*flow.Node, evs []*detEvent, lo, hi int) []*detItem {
	var included []*flow.Node
	for _, n := range nodes {
		if n.EndLine < lo || n.Line > hi {
			continue
		}
		included = append(included, n)
	}
	assigned := map[*flow.Node][]*detEvent{}
	var eventOnly []*detEvent
	for _, ev := range evs {
		if r.droppedEvents[ev] {
			continue
		}
		if ev.kind == 2 {
			// Multi-variant cursor dispatch is emitted once at the method
			// root; it must not be nested inside one variant's own branch.
			eventOnly = append(eventOnly, ev)
			continue
		}
		if ev.line < lo || ev.line > hi || r.inPreamble(ev.line) {
			eventOnly = append(eventOnly, ev)
			continue
		}
		var best *flow.Node
		for _, n := range included {
			if ev.line < n.Line || ev.line > n.EndLine {
				continue
			}
			if best == nil || (n.EndLine-n.Line) < (best.EndLine-best.Line) {
				best = n
			}
		}
		if best == nil {
			eventOnly = append(eventOnly, ev)
			continue
		}
		assigned[best] = append(assigned[best], ev)
	}
	var items []*detItem
	for _, n := range included {
		it := &detItem{node: n, line: n.Line}
		if n.Kind == flow.KindBranch || n.Kind == flow.KindLoop {
			it.children = r.buildItems(n.Children, assigned[n], lo, hi)
		} else {
			it.events = assigned[n]
		}
		items = append(items, it)
	}
	for _, ev := range eventOnly {
		items = append(items, &detItem{line: ev.line, events: []*detEvent{ev}})
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].line < items[j].line })
	return items
}

// relocateEvents re-anchors call events whose source line falls outside the
// span (a helper query can inherit its line from a duplicate main-file query)
// onto the helper tree's SQL nodes, keeping the call under its real branch.
func (r *detFlowRenderer) relocateEvents(lo, hi int) {
	if r.tree == nil {
		return
	}
	var sqlNodes []*flow.Node
	var walk func(ns []*flow.Node)
	walk = func(ns []*flow.Node) {
		for _, n := range ns {
			if n.Kind == flow.KindSQL && n.Line >= lo && n.Line <= hi {
				sqlNodes = append(sqlNodes, n)
			}
			walk(n.Children)
		}
	}
	walk(r.tree.Root)
	if len(sqlNodes) == 0 {
		return
	}
	used := map[*flow.Node]bool{}
	for _, ev := range r.allEvents {
		if ev.line < lo || ev.line > hi {
			continue
		}
		for _, n := range sqlNodes {
			if ev.line >= n.Line && ev.line <= n.EndLine {
				used[n] = true
			}
		}
	}
	for _, ev := range r.allEvents {
		if ev.line >= lo && ev.line <= hi {
			continue
		}
		// Scenario preamble events stay at root, ordered by their original
		// source line; they are never relocated into a later arm.
		if r.inPreamble(ev.line) {
			continue
		}
		if ev.kind == 2 || ev.group != nil {
			continue
		}
		if ev.dc == nil {
			// A helper event outside the retained span with no preamble home
			// cannot be placed without hoisting it out of its guard.
			r.droppedEvents[ev] = true
			continue
		}
		matched := false
		for _, n := range sqlNodes {
			if used[n] {
				continue
			}
			for _, q := range n.QueryIDs {
				if q == ev.dc.queryID || q == ev.dc.canonKey {
					ev.line = n.Line
					used[n] = true
					matched = true
					break
				}
			}
			if matched {
				break
			}
		}
		if !matched {
			// No kept node to attach to: account it as omitted rather than
			// guessing an arbitrary arm (which may be unreachable under the
			// scenario assumption).
			r.droppedEvents[ev] = true
		}
	}
}

func (r *detFlowRenderer) renderItems(items []*detItem, indent string) string {
	var sb strings.Builder
	for i := 0; i < len(items); {
		it := items[i]
		if it.node != nil && it.node.Kind == flow.KindBranch && it.node.Sub == "if" {
			j := i + 1
			for j < len(items) {
				n := items[j].node
				if n != nil && n.Kind == flow.KindBranch && (n.Sub == "elseif" || n.Sub == "else") {
					j++
					continue
				}
				break
			}
			sb.WriteString(r.renderBranchChain(items[i:j], indent))
			i = j
			continue
		}
		sb.WriteString(r.renderItem(it, indent))
		i++
	}
	return sb.String()
}

func (r *detFlowRenderer) renderItem(it *detItem, indent string) string {
	if it.node == nil {
		var sb strings.Builder
		for _, ev := range it.events {
			r.emitEvent(&sb, ev, indent)
		}
		return sb.String()
	}
	switch it.node.Kind {
	case flow.KindBranch:
		return r.renderBranchChain([]*detItem{it}, indent)
	case flow.KindLoop:
		return r.renderLoop(it, indent)
	case flow.KindSQL:
		var sb strings.Builder
		for _, ev := range it.events {
			r.emitEvent(&sb, ev, indent)
		}
		return sb.String()
	default:
		var sb strings.Builder
		for _, ev := range it.events {
			r.emitEvent(&sb, ev, indent)
		}
		return sb.String()
	}
}

func (r *detFlowRenderer) branchCond(n *flow.Node, chainRoot bool) (string, bool) {
	if n == nil {
		return "", false
	}
	if residual, ok := r.scenarioResidual[n]; ok && strings.TrimSpace(residual) != "" {
		e := parseDetCond(residual)
		return detGoCond(&e, r.cond.at(n.Line))
	}
	if n.Sub == "else" {
		if !chainRoot {
			return "", true
		}
		return r.deriveElseCond(n)
	}
	if n.Predicate != nil {
		return detGoCond(n.Predicate, r.cond.at(n.Line))
	}
	if strings.TrimSpace(n.Cond) == "" {
		return "", false
	}
	e := parseDetCond(n.Cond)
	return detGoCond(&e, r.cond.at(n.Line))
}

func (r *detFlowRenderer) deriveElseCond(n *flow.Node) (string, bool) {
	if r.tree == nil {
		return "", false
	}
	prev, ok := findPrevChainBranches(r.tree.Root, n)
	if !ok || len(prev) == 0 {
		return "", false
	}
	var parts []string
	for _, b := range prev {
		if b.Predicate == nil {
			return "", false
		}
		cond, ok := detGoCond(b.Predicate, r.cond.at(n.Line))
		if !ok {
			return "", false
		}
		parts = append(parts, "!("+cond+")")
	}
	return strings.Join(parts, " && "), true
}

func findPrevChainBranches(nodes []*flow.Node, target *flow.Node) ([]*flow.Node, bool) {
	for i, n := range nodes {
		if n == target {
			// Walk back only through this else arm's own if/elseif chain.
			// A preceding standalone `if` is not part of the chain, so stop
			// once the chain's opening `if` is included; continuing across
			// it would fold an unrelated SQLCODE guard into the else
			// condition and make the arm unrenderable.
			start := i
			for start > 0 {
				p := nodes[start-1]
				if p.Kind != flow.KindBranch || (p.Sub != "if" && p.Sub != "elseif") {
					break
				}
				start--
				if p.Sub == "if" {
					break
				}
			}
			if start == i {
				return nil, false
			}
			var prev []*flow.Node
			for j := start; j < i; j++ {
				p := nodes[j]
				if p.Kind != flow.KindBranch || (p.Sub != "if" && p.Sub != "elseif") {
					return nil, false
				}
				prev = append(prev, p)
			}
			return prev, true
		}
		if found, ok := findPrevChainBranches(n.Children, target); ok {
			return found, true
		}
	}
	return nil, false
}

func (r *detFlowRenderer) renderBranchChain(chain []*detItem, indent string) string {
	var sb strings.Builder
	open := false
	taken := false
	for _, it := range chain {
		n := it.node
		r.total++
		if taken {
			// A satisfied scenario arm makes every later sibling in the
			// chain unreachable under the scenario assumption.
			r.rendered++
			r.renderedLines[n.Line] = true
			continue
		}
		if r.scenarioElide[n] {
			taken = true
			body := r.renderItems(it.children, indent)
			if body != "" {
				if open {
					sb.WriteString(indent + "} else {\n")
				}
				sb.WriteString(body)
			}
			r.rendered++
			r.renderedLines[n.Line] = true
			if strings.TrimSpace(body) != "" {
				r.renderedBodies++
			}
			continue
		}
		if r.hints[n.Line] != "" && elidableHints[r.hints[n.Line]] && !r.shouldRecordGap(it) {
			r.elided++
			continue
		}
		if r.sqlCovered[n] && !r.shouldRecordGap(it) {
			r.rendered++
			r.renderedLines[n.Line] = true
			continue
		}
		cond, ok := r.branchCond(n, !open)
		if !ok {
			// The condition span's own root arm is the condition the method
			// already represents; when its predicate cannot be expressed
			// against this endpoint's request contract, project its body
			// rather than wrapping or dropping it.
			if n == r.softRoot && !open {
				body := r.renderItems(it.children, indent)
				if body != "" {
					sb.WriteString(body)
					r.rendered++
					r.renderedLines[n.Line] = true
					r.renderedBodies++
				}
				continue
			}
			if r.shouldRecordGap(it) {
				r.recordGap(n, "branch")
			}
			continue
		}
		body := r.renderItems(it.children, indent+"\t")
		if body == "" {
			// Transliterable branch with no planned work: emit no empty if.
			r.rendered++
			r.renderedLines[n.Line] = true
			continue
		}
		switch {
		case !open:
			sb.WriteString(indent + "if " + cond + " {\n")
		case n.Sub == "else":
			sb.WriteString(indent + "} else {\n")
		default:
			sb.WriteString(indent + "} else if " + cond + " {\n")
		}
		sb.WriteString(body)
		open = true
		r.rendered++
		r.renderedLines[n.Line] = true
		r.renderedBodies++
	}
	if open {
		sb.WriteString(indent + "}\n")
	}
	return sb.String()
}

func (r *detFlowRenderer) renderLoop(it *detItem, indent string) string {
	n := it.node
	r.total++
	if r.hints[n.Line] != "" && elidableHints[r.hints[n.Line]] && !r.shouldRecordGap(it) {
		r.elided++
		return ""
	}
	if r.isFetchLoop(n) {
		capture := r.fetchCapture(n)
		if capture == "" {
			// The fetch query's store call may already have been emitted at
			// the wrapper/root scope (multi-variant cursor dispatch). When no
			// planned work remains inside the loop, the loop is accounted for
			// without inventing a range variable or reporting a false gap.
			if r.shouldRecordGap(it) {
				r.recordGap(n, "loop")
				return ""
			}
			r.rendered++
			r.renderedLines[n.Line] = true
			return ""
		}
		snap := r.snapshotState()
		body := r.renderItems(it.children, indent+"\t")
		captured := false
		for dc := range r.emittedCalls {
			if dc != nil && dc.capture == capture && capture != "" {
				captured = true
				break
			}
		}
		if !captured {
			// The read that would declare the capture was omitted/not
			// emitted. Never leave its loop body hoisted without the range:
			// roll back any speculative emissions, then record the loop gap
			// (or count it rendered when no planned work remains inside).
			r.restoreState(snap)
			if r.shouldRecordGap(it) {
				r.recordGap(n, "loop")
				return ""
			}
			r.rendered++
			r.renderedLines[n.Line] = true
			return ""
		}
		r.rendered++
		r.renderedLines[n.Line] = true
		if body == "" {
			// The store read's capture + shaping range owns the iteration.
			return ""
		}
		usesRow := strings.Contains(body, "row.")
		// A producer resolved inside the loop names the row slice capture
		// (`rows.Field`); rewrite it to the range row variable so the body
		// indexes the row, not the slice.
		if strings.Contains(body, capture+".") {
			body = strings.ReplaceAll(body, capture+".", "row.")
			usesRow = true
		}
		clause := "for range " + capture + " {"
		if usesRow {
			clause = "for _, row := range " + capture + " {"
		}
		r.renderedBodies++
		return indent + clause + "\n" + body + indent + "}\n"
	}
	switch n.Sub {
	case "while":
		cond := ""
		tr := strings.TrimSpace(n.Cond)
		if tr != "1" {
			if n.Predicate == nil {
				r.recordGap(n, "loop")
				return ""
			}
			goCond, ok := detGoCond(n.Predicate, r.cond.at(n.Line))
			if !ok {
				r.recordGap(n, "loop")
				return ""
			}
			cond = goCond
		}
		body := r.renderItems(it.children, indent+"\t")
		if body == "" {
			r.recordGap(n, "loop")
			return ""
		}
		r.rendered++
		r.renderedLines[n.Line] = true
		r.renderedBodies++
		if cond == "" {
			return indent + "for {\n" + body + indent + "}\n"
		}
		return indent + "for " + cond + " {\n" + body + indent + "}\n"
	case "for":
		return r.renderForLoop(n, it, indent)
	}
	r.recordGap(n, "loop")
	return ""
}

// detForHeader is a parsed C for-loop header in the conservative subset the
// deterministic renderer can project to Go without guessing.
type detForHeader struct {
	infinite bool
	initVar  string
	start    string
	cmpOp    string
	bound    string // raw right-hand bound token, resolved against facts below
}

// renderForLoop renders C counted and empty-header for loops. Anything
// outside the recognized subset records an R-CONTROL-FLOW-NOT-RENDERED gap
// instead of guessing a bound or step; calls inside an unrenderable loop stay
// omitted (never hoisted).
func (r *detFlowRenderer) renderForLoop(n *flow.Node, it *detItem, indent string) string {
	hdr, ok := parseDetForHeader(n.Cond)
	if !ok {
		r.recordGap(n, "loop")
		return ""
	}
	if hdr.infinite {
		body := r.renderItems(it.children, indent+"\t")
		if body == "" {
			r.rendered++
			r.renderedLines[n.Line] = true
			return ""
		}
		r.rendered++
		r.renderedLines[n.Line] = true
		r.renderedBodies++
		return indent + "for {\n" + body + indent + "}\n"
	}
	bound, ok := r.resolveForBound(hdr.bound, n)
	if !ok {
		r.recordGap(n, "loop")
		return ""
	}
	// Only a strict `<` len(request.<Field>) bound proves every executed loop
	// iteration indexes a valid element. Other rendered counted loops still
	// render, but do not authorize slice indexing for scalar hosts.
	savedCond := r.cond
	if bound.goField != "" && hdr.cmpOp == "<" {
		r.cond = r.cond.withLoop(detLoopScope{
			loopVar: hdr.initVar,
			goField: bound.goField,
			line:    n.Line,
			endLine: n.EndLine,
		})
	}
	body := r.renderItems(it.children, indent+"\t")
	r.cond = savedCond
	if body == "" {
		// Transliterable loop with no planned work: emit no empty for.
		r.rendered++
		r.renderedLines[n.Line] = true
		return ""
	}
	r.rendered++
	r.renderedLines[n.Line] = true
	r.renderedBodies++
	return indent + "for " + hdr.initVar + " := " + hdr.start + "; " +
		hdr.initVar + " " + hdr.cmpOp + " " + bound.expr + "; " + hdr.initVar + "++ {\n" +
		body + indent + "}\n"
}

// parseDetForHeader parses `init;cond;post` in the recognized subset:
// `i = <non-negative literal>; i < bound; i++` (also ++i and i += 1),
// plus the empty-header infinite loop `for (;;)`.
func parseDetForHeader(cond string) (detForHeader, bool) {
	h := compactDetHeader(cond)
	if h == "" {
		return detForHeader{infinite: true}, true
	}
	parts := detSplitTopLevel(h, ';')
	if len(parts) != 3 {
		return detForHeader{}, false
	}
	if parts[0] == "" && parts[1] == "" && parts[2] == "" {
		return detForHeader{infinite: true}, true
	}
	if parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return detForHeader{}, false
	}
	initVar, start, ok := parseDetForInit(parts[0])
	if !ok {
		return detForHeader{}, false
	}
	cmpOp, bound, ok := parseDetForCond(parts[1], initVar)
	if !ok {
		return detForHeader{}, false
	}
	if !parseDetForPost(parts[2], initVar) {
		return detForHeader{}, false
	}
	return detForHeader{initVar: initVar, start: start, cmpOp: cmpOp, bound: bound}, true
}

func parseDetForInit(clause string) (string, string, bool) {
	eq := -1
	for i := 0; i < len(clause); i++ {
		if clause[i] != '=' {
			continue
		}
		if i > 0 && strings.ContainsRune("=!<>+-*/%&|^", rune(clause[i-1])) {
			continue
		}
		if i+1 < len(clause) && clause[i+1] == '=' {
			continue
		}
		if eq >= 0 {
			return "", "", false
		}
		eq = i
	}
	if eq <= 0 || eq == len(clause)-1 {
		return "", "", false
	}
	name := clause[:eq]
	rhs := clause[eq+1:]
	if !validGoIdent(name) || token.Lookup(name).IsKeyword() {
		return "", "", false
	}
	start, ok := parseDetNonNegIntLiteral(rhs)
	if !ok {
		return "", "", false
	}
	return name, start, true
}

func parseDetForCond(clause, loopVar string) (string, string, bool) {
	if !strings.HasPrefix(clause, loopVar) {
		return "", "", false
	}
	rest := clause[len(loopVar):]
	var op string
	switch {
	case strings.HasPrefix(rest, "<="):
		op, rest = "<=", rest[2:]
	case strings.HasPrefix(rest, "<"):
		op, rest = "<", rest[1:]
	default:
		return "", "", false
	}
	if rest == "" || strings.ContainsAny(rest, "<>=!&|;") {
		return "", "", false
	}
	return op, rest, true
}

func parseDetForPost(clause, loopVar string) bool {
	switch clause {
	case loopVar + "++", "++" + loopVar, loopVar + "+=1", loopVar + "=" + loopVar + "+1":
		return true
	}
	return false
}

// detForBound is the resolved Go bound expression for a C counted loop plus,
// when the bound was proven from a repeated request field, the actual Go
// request field owning that slice.
type detForBound struct {
	expr    string
	goField string
}

// resolveForBound resolves a for-loop bound only from facts: a non-negative
// integer literal, a known Foccur count variable mapped to the endpoint's
// repeated request slice length, or a direct Foccur/Foccur32 field count whose
// request field is a repeated slice in this endpoint's request contract.
func (r *detFlowRenderer) resolveForBound(raw string, n *flow.Node) (detForBound, bool) {
	b := compactDetHeader(raw)
	if lit, ok := parseDetNonNegIntLiteral(b); ok {
		return detForBound{expr: lit}, true
	}
	if validGoIdent(b) {
		if lit, ok := r.defineIntBound(b, n); ok {
			return detForBound{expr: lit}, true
		}
		return r.occurrenceCountVarBound(b, n)
	}
	if field, ok := parseDetFoccurField(b); ok {
		return r.repeatedRequestLenBound(field)
	}
	return detForBound{}, false
}

// defineIntBound resolves a loop bound named by a #define constant (and
// bare-identifier define chains) to its non-negative integer literal. It
// never invents a value: unresolved/compound/macro defines are declined.
func (r *detFlowRenderer) defineIntBound(name string, n *flow.Node) (string, bool) {
	if r == nil || r.s == nil || r.s.Main == nil || n == nil {
		return "", false
	}
	fn := r.s.Main.Entry
	if r.tree != nil && r.tree.Function != "" {
		fn = r.tree.Function
	}
	seen := map[string]bool{}
	cur := name
	for {
		if seen[cur] {
			return "", false
		}
		seen[cur] = true
		d, ok := r.s.Main.DefineAt(fn, n.Line, cur)
		if !ok {
			return "", false
		}
		v := strings.TrimSpace(d.Value)
		for len(v) >= 2 && v[0] == '(' && v[len(v)-1] == ')' {
			inner := strings.TrimSpace(v[1 : len(v)-1])
			if inner == "" {
				break
			}
			v = inner
		}
		if lit, ok := parseDetNonNegIntLiteral(v); ok {
			return lit, true
		}
		if !validGoIdent(v) || token.Lookup(v).IsKeyword() {
			return "", false
		}
		cur = v
	}
}

func (r *detFlowRenderer) occurrenceCountVarBound(countVar string, n *flow.Node) (detForBound, bool) {
	if r == nil || r.s == nil || r.s.Main == nil {
		return detForBound{}, false
	}
	occ := r.s.occurrences()
	type cand struct {
		field string
		o     ir.Occurrence
	}
	var matches []cand
	for field, o := range occ {
		if o.CountVar == countVar {
			matches = append(matches, cand{field: field, o: o})
		}
	}
	if len(matches) == 0 {
		return detForBound{}, false
	}
	sort.Slice(matches, func(i, j int) bool { return matches[i].field < matches[j].field })
	if len(matches) > 1 && n != nil {
		var exact []cand
		for _, c := range matches {
			if c.o.LoopLine == n.Line && c.o.LoopEnd == n.EndLine {
				exact = append(exact, c)
			}
		}
		if len(exact) > 0 {
			matches = exact
		}
	}
	if len(matches) != 1 {
		return detForBound{}, false
	}
	if !detRequestSideRepeated(matches[0].o) {
		return detForBound{}, false
	}
	return r.repeatedRequestLenBound(matches[0].field)
}

func detRequestSideRepeated(o ir.Occurrence) bool {
	return o.GetRepeated || (o.Repeated && !o.AddRepeated && !o.GetRepeated)
}

func (r *detFlowRenderer) repeatedRequestLenBound(field string) (detForBound, bool) {
	if r == nil || r.s == nil || r.s.Main == nil {
		return detForBound{}, false
	}
	o, ok := r.s.occurrences()[field]
	if !ok || !detRequestSideRepeated(o) {
		return detForBound{}, false
	}
	goField := fieldFromFML(field)
	if goField == "" {
		return detForBound{}, false
	}
	if len(r.cond.byName) == 0 {
		return detForBound{}, false
	}
	actual, ok := r.cond.byName[strings.ToLower(goField)]
	if !ok || actual == "" {
		return detForBound{}, false
	}
	return detForBound{expr: "len(request." + actual + ")", goField: actual}, true
}

func parseDetFoccurField(raw string) (string, bool) {
	s := compactDetHeader(raw)
	low := strings.ToLower(s)
	var rest string
	switch {
	case strings.HasPrefix(low, "foccur32("):
		rest = s[len("foccur32("):]
	case strings.HasPrefix(low, "foccur("):
		rest = s[len("foccur("):]
	default:
		return "", false
	}
	if len(rest) == 0 || rest[len(rest)-1] != ')' {
		return "", false
	}
	inner := rest[:len(rest)-1]
	depth := 0
	for i := 0; i < len(inner); i++ {
		switch inner[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return "", false
			}
		}
	}
	if depth != 0 {
		return "", false
	}
	args := detSplitTopLevel(inner, ',')
	if len(args) < 2 {
		return "", false
	}
	field := strings.TrimSpace(args[1])
	for len(field) >= 2 && field[0] == '(' && field[len(field)-1] == ')' {
		field = strings.TrimSpace(field[1 : len(field)-1])
	}
	if !validGoIdent(field) || token.Lookup(field).IsKeyword() {
		return "", false
	}
	return field, true
}

func compactDetHeader(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\n', '\r', '\v', '\f':
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func detSplitTopLevel(s string, sep byte) []string {
	var out []string
	depth := 0
	quote := byte(0)
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'':
			quote = c
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		default:
			if c == sep && depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

func parseDetNonNegIntLiteral(s string) (string, bool) {
	t := strings.TrimSpace(s)
	if t == "" || t[0] == '+' || t[0] == '-' {
		return "", false
	}
	for len(t) > 0 && strings.ContainsRune("uUlL", rune(t[len(t)-1])) {
		t = t[:len(t)-1]
	}
	if t == "" {
		return "", false
	}
	v, err := strconv.ParseUint(t, 0, 64)
	if err != nil {
		return "", false
	}
	return strconv.FormatUint(v, 10), true
}

func (r *detFlowRenderer) isFetchLoop(n *flow.Node) bool {
	if r.hints[n.Line] == flow.HintFetchIterate {
		return true
	}
	var has func(ns []*flow.Node) bool
	has = func(ns []*flow.Node) bool {
		for _, c := range ns {
			if c.Kind == flow.KindSQL && c.Sub == "FETCH" {
				return true
			}
			if c.Kind == flow.KindLoop {
				continue
			}
			if has(c.Children) {
				return true
			}
		}
		return false
	}
	return has(n.Children)
}

func (r *detFlowRenderer) fetchCapture(n *flow.Node) string {
	if n == nil {
		return ""
	}
	// The loop's QueryIDs include every query whose line span overlaps the
	// loop body, not only the cursor being fetched. Resolve the FETCH
	// statement's own cursor name and use only that cursor's query capture(s).
	if cursor := detFetchCursorName(n); cursor != "" {
		caps := map[string]bool{}
		if r.s != nil && r.s.Main != nil {
			for _, q := range r.s.Main.Queries {
				if q == nil || !strings.EqualFold(q.CursorName, cursor) {
					continue
				}
				if cap := r.captureByQID[q.ID]; cap != "" {
					caps[cap] = true
				}
			}
		}
		if len(caps) == 1 {
			for cap := range caps {
				return cap
			}
		}
		// Multiple variants share/select different captures, or none maps:
		// do not range over an arbitrary store result.
		return ""
	}
	for _, q := range n.QueryIDs {
		if cap := r.captureByQID[q]; cap != "" {
			return cap
		}
	}
	return ""
}

// detFetchCursorName extracts the cursor named by the FETCH SQL statement
// inside n (not crossing into a nested loop, which owns its own fetch).
func detFetchCursorName(n *flow.Node) string {
	if n == nil {
		return ""
	}
	var cursor string
	var walk func(ns []*flow.Node)
	walk = func(ns []*flow.Node) {
		for _, c := range ns {
			if cursor != "" {
				return
			}
			if c.Kind == flow.KindSQL && c.Sub == "FETCH" {
				fields := strings.Fields(strings.TrimSpace(c.Text))
				if len(fields) >= 2 && strings.EqualFold(fields[0], "FETCH") {
					cur := strings.TrimPrefix(fields[1], ":")
					cur = strings.Trim(cur, ",;")
					if cur != "" {
						cursor = cur
						return
					}
				}
			}
			if c.Kind == flow.KindLoop {
				continue
			}
			walk(c.Children)
		}
	}
	walk(n.Children)
	return cursor
}

// detFlowRenderState snapshots the renderer's mutable emission/accounting
// state so a speculative child render can be rolled back when its enclosing
// construct cannot be rendered safely (never leave calls hoisted or marked
// emitted without a body).
type detFlowRenderState struct {
	emittedCalls       map[*detCall]bool
	emittedHelpers     map[*detHelper]bool
	emittedDepth       map[*detCall]int
	emittedHelperDepth map[*detHelper]int
	preDecls           []string
	preSeen            map[string]bool
	total              int
	rendered           int
	elided             int
	missing            int
	renderedBodies     int
	gaps               []detFlowGap
	renderedLines      map[int]bool
	errDecl            bool
}

func cloneBoolMap[K comparable](in map[K]bool) map[K]bool {
	out := make(map[K]bool, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneIntMap[K comparable](in map[K]int) map[K]int {
	out := make(map[K]int, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func (r *detFlowRenderer) snapshotState() detFlowRenderState {
	return detFlowRenderState{
		emittedCalls:       cloneBoolMap(r.emittedCalls),
		emittedHelpers:     cloneBoolMap(r.emittedHelpers),
		emittedDepth:       cloneIntMap(r.emittedDepth),
		emittedHelperDepth: cloneIntMap(r.emittedHelperDepth),
		preDecls:           append([]string(nil), r.preDecls...),
		preSeen:            cloneBoolMap(r.preSeen),
		total:              r.total,
		rendered:           r.rendered,
		elided:             r.elided,
		missing:            r.missing,
		renderedBodies:     r.renderedBodies,
		gaps:               append([]detFlowGap(nil), r.gaps...),
		renderedLines:      cloneBoolMap(r.renderedLines),
		errDecl:            r.errDecl,
	}
}

func (r *detFlowRenderer) restoreState(s detFlowRenderState) {
	r.emittedCalls = s.emittedCalls
	r.emittedHelpers = s.emittedHelpers
	r.emittedDepth = s.emittedDepth
	r.emittedHelperDepth = s.emittedHelperDepth
	r.preDecls = s.preDecls
	r.preSeen = s.preSeen
	r.total = s.total
	r.rendered = s.rendered
	r.elided = s.elided
	r.missing = s.missing
	r.renderedBodies = s.renderedBodies
	r.gaps = s.gaps
	r.renderedLines = s.renderedLines
	r.errDecl = s.errDecl
}

func (r *detFlowRenderer) shouldRecordGap(it *detItem) bool {
	if it == nil {
		return false
	}
	if len(it.events) > 0 {
		return true
	}
	for _, c := range it.children {
		if r.shouldRecordGap(c) {
			return true
		}
	}
	return false
}

func (r *detFlowRenderer) recordGap(n *flow.Node, kind string) {
	r.missing++
	r.gaps = append(r.gaps, detFlowGap{kind: kind, line: n.Line, cond: n.Cond})
}

func (r *detFlowRenderer) flowTODOs() []string {
	if r.missing == 0 {
		return nil
	}
	sort.SliceStable(r.gaps, func(i, j int) bool { return r.gaps[i].line < r.gaps[j].line })
	out := []string{fmt.Sprintf(
		"// tuxconv:TODO %s: %s — %d of %d branch/loop constructs in the legacy "+
			"body are not rendered as Go control flow; the statements below are "+
			"this method's whole walk, so every construct listed here is work "+
			"this method does not do",
		ControlFlowNotRendered, r.methodName, r.missing, r.total)}
	for _, g := range r.gaps {
		out = append(out, fmt.Sprintf("//   legacy %s at line %d: %s — not rendered",
			g.kind, g.line, detCondText(g.cond)))
	}
	return out
}

// emitEvent renders one store or helper call event at the requested indent.
func (r *detFlowRenderer) emitEvent(sb *strings.Builder, ev *detEvent, indent string) {
	if ev == nil {
		return
	}
	depth := strings.Count(indent, "\t")
	if ev.kind == 2 {
		r.emitCursorDispatch(sb, ev.group, indent, depth)
		return
	}
	var b strings.Builder
	if ev.kind == 1 {
		if ev.h == nil {
			return
		}
		r.emittedHelpers[ev.h] = true
		r.emittedHelperDepth[ev.h] = depth
		r.recordPre(ev.h.pre)
		h2 := *ev.h
		h2.pre = nil
		switch r.mode {
		case detFlowController:
			detEmitHelper(&b, &h2)
		default:
			detEmitFnHelperRet(&b, &h2, r.outs, r.fnReturn, r.inClosure)
		}
	} else {
		if ev.dc == nil {
			return
		}
		if r.skipCalls[ev.dc] {
			return
		}
		r.emittedCalls[ev.dc] = true
		r.emittedDepth[ev.dc] = depth
		switch r.mode {
		case detFlowController:
			detEmitControllerStoreCall(&b, ev.dc, r.predecl[ev.dc])
		default:
			detEmitFnStoreCallRet(&b, ev.dc, r.outs, r.fnReturn, r.inClosure, &r.errDecl, r.predecl[ev.dc])
		}
	}
	writeIndented(sb, b.String(), indent)
}

// emitCursorDispatch renders one multi-variant cursor family. When every
// variant guard maps to a Go condition (or an explicit else), it emits one
// if/else chain with exactly one variant call per branch. When any guard
// depends on unresolved legacy state, it emits an explicit TODO if/else
// structure and no unconditional variant calls.
func (r *detFlowRenderer) emitCursorDispatch(sb *strings.Builder, g *detCursorGroup, indent string, depth int) {
	if g == nil || len(g.variants) == 0 {
		return
	}
	type arm struct {
		cond   string
		isElse bool
		mapped bool
		dc     *detCall
		legacy string
		method string
		line   int
	}
	arms := make([]arm, len(g.variants))
	allResolved := true
	seenElse := false
	for i, v := range g.variants {
		a := arm{dc: v.dc, legacy: strings.TrimSpace(v.guard)}
		if v.dc != nil {
			a.method = v.dc.call.Name
			a.line = v.dc.line
		}
		switch {
		case a.legacy == "":
			allResolved = false
		case strings.EqualFold(a.legacy, "else"):
			a.isElse = true
			a.mapped = true
			if seenElse {
				allResolved = false
			}
			seenElse = true
		default:
			e := parseDetCond(a.legacy)
			guardLine := a.line
			if guardLine <= 0 {
				guardLine = g.line
			}
			if cond, ok := detGoCond(&e, r.cond.at(guardLine)); ok && strings.TrimSpace(cond) != "" {
				a.cond = cond
				a.mapped = true
			} else {
				allResolved = false
			}
		}
		arms[i] = a
	}
	if seenElse && !arms[len(arms)-1].isElse {
		allResolved = false
	}
	if !allResolved {
		fmt.Fprintf(sb, "%s// tuxconv:TODO %s: cursor dispatch %s — %d variant guard(s) cannot be mapped to Go; no variant is selected here (legacy guards: %s)\n",
			indent, ControlFlowNotRendered, g.name, len(g.variants), cursorLegacyGuards(g))
		for i, a := range arms {
			if i == 0 {
				fmt.Fprintf(sb, "%sif false {\n", indent)
			} else {
				fmt.Fprintf(sb, "%s} else if false {\n", indent)
			}
			fmt.Fprintf(sb, "%s\t// tuxconv:TODO %s: variant %s at line %d under legacy guard %q — replace false with the mapped Go guard before calling this variant\n",
				indent, ControlFlowNotRendered, a.method, a.line, a.legacy)
			dc := a.dc
			if dc == nil || r.skipCalls[dc] {
				continue
			}
			// Keep the call inside its branch (never unconditional) so the
			// response-shaping contract and row producers stay visible; the
			// branch is guarded by false until the legacy guard is mapped.
			r.emittedCalls[dc] = true
			r.emittedDepth[dc] = depth + 1
			var callSb strings.Builder
			if r.mode == detFlowController {
				detEmitControllerStoreCall(&callSb, dc, r.predecl[dc])
			} else {
				detEmitFnStoreCallRet(&callSb, dc, r.outs, r.fnReturn, r.inClosure, &r.errDecl, r.predecl[dc])
			}
			writeIndented(sb, callSb.String(), indent+"\t")
		}
		fmt.Fprintf(sb, "%s} else {\n%s\t// tuxconv:TODO %s: no cursor variant selected — map the guards above to the Go request contract\n%s}\n",
			indent, indent, ControlFlowNotRendered, indent)
		return
	}
	for i, a := range arms {
		switch {
		case i == 0:
			if a.isElse {
				fmt.Fprintf(sb, "%sif true {\n", indent)
			} else {
				fmt.Fprintf(sb, "%sif %s {\n", indent, a.cond)
			}
		case a.isElse:
			fmt.Fprintf(sb, "%s} else {\n", indent)
		default:
			fmt.Fprintf(sb, "%s} else if %s {\n", indent, a.cond)
		}
		dc := a.dc
		if dc == nil || r.skipCalls[dc] {
			fmt.Fprintf(sb, "%s\t// tuxconv:TODO %s: skipped cursor variant %s at line %d\n",
				indent, CallNotRenderedMark, a.method, a.line)
			continue
		}
		r.emittedCalls[dc] = true
		r.emittedDepth[dc] = depth + 1
		var callSb strings.Builder
		if r.mode == detFlowController {
			detEmitControllerStoreCall(&callSb, dc, r.predecl[dc])
		} else {
			detEmitFnStoreCallRet(&callSb, dc, r.outs, r.fnReturn, r.inClosure, &r.errDecl, r.predecl[dc])
		}
		writeIndented(sb, callSb.String(), indent+"\t")
	}
	fmt.Fprintf(sb, "%s}\n", indent)
}

func cursorLegacyGuards(g *detCursorGroup) string {
	if g == nil {
		return ""
	}
	parts := make([]string, 0, len(g.variants))
	for _, v := range g.variants {
		guard := strings.TrimSpace(v.guard)
		if guard == "" {
			guard = "<none>"
		}
		name := "variant"
		if v.dc != nil {
			name = v.dc.call.Name
		}
		parts = append(parts, name+"="+guard)
	}
	return strings.Join(parts, "; ")
}

func (r *detFlowRenderer) recordPre(lines []string) {
	for _, ln := range lines {
		if ln == "" || r.preSeen[ln] {
			continue
		}
		r.preSeen[ln] = true
		r.preDecls = append(r.preDecls, ln)
	}
}

func writeIndented(sb *strings.Builder, text, indent string) {
	if text == "" {
		return
	}
	for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		sb.WriteString(indent)
		sb.WriteString(line)
		sb.WriteString("\n")
	}
}

// detEmitControllerStoreCall renders one controller store call. When the
// call sits inside a branch/loop, its capture is predeclared at method scope
// so response shaping emitted after the flow tree still sees it.
func detEmitControllerStoreCall(sb *strings.Builder, dc *detCall, capturePredeclared bool) {
	for _, pre := range dc.pre {
		sb.WriteString(pre + "\n")
	}
	call := detCallLine(dc)
	if dc.shape == "returning" {
		names := make([]string, 0, len(dc.outputs))
		for _, o := range dc.outputs {
			names = append(names, o.Name)
		}
		lhs := strings.Join(names, ", ")
		if lhs != "" {
			lhs += ", "
		}
		if capturePredeclared {
			sb.WriteString(lhs + "err = " + call + "\n")
		} else {
			sb.WriteString(lhs + "err := " + call + "\n")
		}
		sb.WriteString("if err != nil {\n\treturn nil, err\n}\n")
		return
	}
	if dc.shape == "error" {
		sb.WriteString("err = " + call + "\n")
		sb.WriteString("if err != nil {\n\treturn nil, err\n}\n")
		return
	}
	if capturePredeclared {
		sb.WriteString(dc.capture + ", err = " + call + "\n")
	} else {
		sb.WriteString(dc.capture + ", err := " + call + "\n")
	}
	sb.WriteString("if err != nil {\n\treturn nil, err\n}\n")
}

// detCondRequestMap widens the branch-scoped request map for predicate
// translation: a chain's else arm (and guards whose condition lives in the
// sibling arm's header) need the request variables read before the chain.
// Every non-dropped Fget in the file's preamble/conditions is eligible, with
// the branch-scoped map winning where both know a host.
func detCondRequestMap(s *Service, c *ir.Condition, base map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range base {
		out[k] = v
	}
	add := func(ops []ir.FmlOp) {
		for _, op := range ops {
			if op.Kind != ir.FmlGet || op.Dropped || op.Error || op.Target == "" {
				continue
			}
			h := normHost(op.Target)
			if h == "" {
				continue
			}
			if _, ok := out[h]; !ok {
				out[h] = fieldFromFML(op.Field)
			}
		}
	}
	if c != nil {
		add(c.FmlOps)
	}
	if s != nil && s.Main != nil {
		add(s.Main.FmlOps)
		for i := range s.Main.Conditions {
			add(s.Main.Conditions[i].FmlOps)
		}
	}
	return out
}

// detFilterReqMap drops provenance entries whose Go request field is not in
// this endpoint's request contract. Binding a condition or store arg to a
// field the generated request struct does not declare would not compile.
func detFilterReqMap(in map[string]string, byName map[string]string) map[string]string {
	out := map[string]string{}
	for host, field := range in {
		if field == "" {
			continue
		}
		if byName != nil {
			if _, ok := byName[strings.ToLower(field)]; !ok {
				continue
			}
		}
		out[host] = field
	}
	return out
}

// detLineNested reports whether line sits inside any branch or loop node.
func detLineNested(tree *flow.Tree, line int) bool {
	if tree == nil {
		return false
	}
	var walk func(ns []*flow.Node) bool
	walk = func(ns []*flow.Node) bool {
		for _, n := range ns {
			if n.Line > line {
				continue
			}
			if n.Line <= line && line <= n.EndLine {
				if n.Kind == flow.KindBranch || n.Kind == flow.KindLoop {
					return true
				}
				if walk(n.Children) {
					return true
				}
				continue
			}
			if walk(n.Children) {
				return true
			}
		}
		return false
	}
	return walk(tree.Root)
}

// detCaptureType renders the Go type of a store call's capture variable.
func detCaptureType(dc *detCall) string {
	switch dc.shape {
	case "single":
		if dc.rowName != "" {
			return "*models." + dc.rowName
		}
	case "rows":
		if dc.rowName != "" {
			return "[]*models." + dc.rowName
		}
	case "scalar":
		return "int64"
	}
	return ""
}

// detFnControlFlowRendered is detFnControlFlow with the renderer's own
// decisions supplied: a construct the structured walker rendered as Go
// control flow is finished work, and skipped events are not guard leaks.
func (s *Service) detFnControlFlowRendered(h *plan.FnHelper, ordered []*detCall, nested []detHelper, rendered map[int]bool, emittedOrdered []*detCall, emittedNested []detHelper) fnControlFlowReport {
	rep := s.detFnControlFlow(h, ordered, nested)
	if len(rendered) > 0 {
		for i := range rep.items {
			if rendered[rep.items[i].line] {
				rep.items[i].verdict = "rendered as Go control flow"
				rep.items[i].rendered = true
			}
		}
		rep.rendered, rep.elided, rep.missing = 0, 0, 0
		for i := range rep.items {
			switch {
			case rep.items[i].rendered:
				rep.rendered++
			case rep.items[i].verdict == verdictNotRendered:
				rep.missing++
			default:
				rep.elided++
			}
		}
	}
	// Leaks are about calls that were actually emitted; an omitted call is
	// accounted by R-CALL-NOT-RENDERED, never as an unconditionally hoisted
	// call.
	rep.leaks = fnFindGuardLeaks(rep.items, emittedOrdered, emittedNested)
	return rep
}
