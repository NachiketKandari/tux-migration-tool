// Deterministic no-llm controller and fn-helper synthesis.
//
// When the run is deterministic-only (--no-llm / run.llm: false), the
// pipeline used to skip every controller and fn-helper unit: no file was
// written and a later LLM-enabled resume filled the gap. That left --no-llm
// trees without compilable controllers at all.
//
// This file closes that gap with a best-effort deterministic synthesizer:
// every endpoint renders a Tier-A-clean method body from facts the plan and
// IR already carry — store calls in legacy order with captured results and
// error checks, row→response shaping from the FML contract, and the
// ExecTransaction wrapper when the unit's calls take tx. Anything the facts
// cannot name (unmapped bind args, unresolved helpers, tpcall sites, scalar
// placement) rides an explicit `tuxconv:TODO` comment — never a guess.
//
// The bodies carry a `tuxconv:deterministic-*` marker comment so an
// LLM-enabled resume can tell best-effort methods apart from accepted LLM
// output and upgrade exactly those. Synthesis is pure: identical inputs
// produce byte-identical bodies.
package gen

import (
	"fmt"
	"sort"
	"strings"

	"tux-migration-tool/internal/budget"
	"tux-migration-tool/internal/common"
	"tux-migration-tool/internal/flow"
	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/plan"
	"tux-migration-tool/internal/templates"
	"tux-migration-tool/internal/walk"
)

// Deterministic markers. The endpoint/Go name rides the marker line so the
// resume probe is exact (a prefix match on "Item" must not fire on "ItemList"
// — callers match with a trailing space).
const (
	DeterministicControllerMark = "tuxconv:deterministic-controller"
	DeterministicFnHelperMark   = "tuxconv:deterministic-fnhelper"

	// NoStoreCallsMark is the reason code for a fn helper whose body
	// rendered empty. It is spelled as a reason code rather than prose
	// because internal/walkreport censuses these markers and the code is
	// what P2 will watch fall to zero as helper bodies start rendering.
	// Keep it in step with walkreport.ReasonNoStoreCalls.
	NoStoreCallsMark = "R-NO-STORE-CALLS"

	// ResponseReadKeptMark is the reason code for a read the walk keeps that
	// no response field is attributed to and that cannot source any of the
	// endpoint's unsourced fields. It is finished work, not a gap: the read
	// exists for its error check or to feed a later call's argument.
	//
	// It is a code rather than prose so the census can hold it apart from
	// R-RESPONSE-FIELD-UNRESOLVED, which is what P3C is for.
	// Keep it in step with walkreport.ReasonResponseReadKept.
	ResponseReadKeptMark = "R-RESPONSE-READ-KEPT"

	// CallNotRenderedMark accounts for a planned store call or same-file
	// helper the deterministic walk did not emit (for example because it
	// sits inside an unrenderable branch/loop). Every omitted planned item
	// carries one TODO naming it; nothing is silently dropped or hoisted.
	// Keep it in step with walkreport.ReasonCallNotRendered.
	CallNotRenderedMark = "R-CALL-NOT-RENDERED"

	// DetGateFailedMark marks a deterministic placeholder emitted because the
	// synthesized body failed its gates. R-NO-STORE-CALLS stays reserved for
	// a genuinely empty helper body.
	// Keep it in step with walkreport.ReasonDetGateFailed.
	DetGateFailedMark = "R-DET-GATE-FAILED"
)

// IsDeterministicControllerMethod reports whether src carries a
// deterministic no-llm body for endpoint name.
func IsDeterministicControllerMethod(src, name string) bool {
	return strings.Contains(src, "// "+DeterministicControllerMark+" "+name+" ")
}

// IsDeterministicFnHelper reports whether src carries a deterministic
// no-llm method for the fn helper's Go name.
func IsDeterministicFnHelper(src, goName string) bool {
	return strings.Contains(src, "// "+DeterministicFnHelperMark+" "+goName+" ")
}

// detCall is one ordered store call with its resolved query view: the canon
// query (duplicate-resolved), the call expression, the store signature
// params, and the capture contract the body emits.
type detCall struct {
	queryID   string // orig ID — the calls-map key
	canonKey  string // duplicate-resolved ID for pins/rows
	line      int    // absolute source line (legacy order)
	query     *ir.Query
	call      budget.DBCall
	params    []templates.ParamSpec
	method    string
	tx        bool
	shape     string // "error" | "single" | "scalar" | "rows"
	capture   string
	rowName   string            // models row type (reads only)
	rowByHost map[string]string // normalized host → row Go field
	rowFields []templates.FieldSpec
	// hostTypes carries the canonical Go scalar type of each row host from
	// its source declaration (long → int64, double → float64, char → string)
	// so predicate typing can compare numeric row fields numerically while
	// the row expression itself stays the generated .String field.
	hostTypes map[string]string
	// pre holds deterministic local declarations the call references (derived
	// legacy locals resolved from source), emitted immediately before it.
	pre []string
	// outputs / outputByHost carry a RETURNING DML method's OUT results.
	outputs      []templates.ParamSpec
	outputByHost map[string]string
}

// detHelper is one same-file helper call the body needs.
type detHelper struct {
	line   int // absolute source line of first occurrence (legacy order)
	goName string
	args   []string
	pre    []string // local declarations required by out-params before the call
	retInt bool
	cap    string
}

// detFieldMap is one response-field assignment from a row field.
type detFieldMap struct {
	Resp     string // response Go field
	Row      string // row Go field (when sourced from a read)
	Expr     string // direct Go expression (when sourced from a local/argument)
	Repeated bool   // response field is a repeated []string DTO field
}

// detProducer is one earlier read/returning call a later call's string arg,
// predicate or response field can reference.
type detProducer struct {
	capture string // getItemHistoryRows
	field   string // SampleItemCd (sql.NullString — read via .String)
	expr    string // direct expression (RETURNING OUT local, already string)
	slice   bool   // capture is a row slice; outside an explicit range use [0]
	// typ is the Go type of detProducerExpr (normally "string"; a scalar
	// capture's expression is int64).
	typ string
	// condKind/numericType project the legacy declared scalar for branch
	// predicates. A sql.NullString row field keeps its .String expression for
	// args/shaping; predicate comparison converts it only at the comparison.
	condKind    detValKind
	numericType string
}

// DeterministicControllerBody synthesizes one endpoint's controller body
// (bare statements for the controller-method template) with zero LLM calls.
func (s *Service) DeterministicControllerBody(endpoint string, p *plan.Plan) (string, error) {
	res, err := s.DeterministicControllerRender(endpoint, p)
	if err != nil {
		return "", err
	}
	return res.Body, nil
}

// DeterministicControllerRender is DeterministicControllerBody plus the
// emitted/omitted/planned call inventory the gates consume.
func (s *Service) DeterministicControllerRender(endpoint string, p *plan.Plan) (*DeterministicRender, error) {
	e := s.endpointOf(endpoint)
	if e == nil {
		return nil, fmt.Errorf("gen: no endpoint %s", endpoint)
	}
	c := s.conditionOf(*e)
	if c == nil {
		return nil, fmt.Errorf("gen: no condition for endpoint %s", endpoint)
	}
	queries, calls, err := s.BranchCalls(c, p)
	if err != nil {
		return nil, err
	}
	s.propagateCallTx(queries, calls, p)
	ordered, err := s.detOrderedCalls(queries, calls)
	if err != nil {
		return nil, err
	}
	reqFields := s.requestFields(*e, c)
	reqTypes := map[string]string{}
	for _, rf := range reqFields {
		reqTypes[strings.ToLower(rf.Name)] = rf.Type
	}
	respFields := s.contractFieldsFor(c.FmlOps, ir.FmlAdd)
	adds := detAdds(c)
	respType := s.responseType(endpoint)
	byName := detFieldSet(reqFields)
	reqMap := detFilterReqMap(detRequestMap(s, c), byName)
	branchSrc := s.branchSource(c.StartLine, c.EndLine)
	stubTODOs := detStubTODOs(p, branchSrc)
	tpTODOs := detTpTODOs(p, c)

	tree := s.treeFor()
	var condReads map[string][]detOccRead
	var condCtrl *detControlIndex
	if tree != nil {
		condReads = detOccurrenceReads(s)
		condCtrl = buildDetControlIndex(tree, len(s.sourceLines())+2)
	}
	var sc *flow.Scenario
	if e.ScenarioRef != "" || e.ScenarioFilter != "" {
		sc = s.scenarioOf(*e)
	}
	cursorGroups := s.detCursorDispatchGroups(sc, tree, ordered)
	lo, hi := 0, 1<<30
	if tree != nil {
		lo, hi = c.StartLine, c.EndLine
	}

	allowedCalls := map[*detCall]bool{}
	for _, dc := range ordered {
		allowedCalls[dc] = true
	}
	var allowedHelpers map[string]bool // nil = all
	forceOmit := map[*detCall]bool{}

	var (
		argTODOs       map[string][]string
		producers      map[string]detProducer
		helperRes      *detResolver
		helpers        []detHelper
		filteredLocals map[string]detLocal
		condCtx        detCondCtx
		flowR          *detFlowRenderer
		flowBody       string
		flowTODOs      []string
		helperPre      []string
	)

	configure := func(fr *detFlowRenderer) {
		if tree != nil {
			if e.ScenarioRef != "" || e.ScenarioFilter != "" {
				elide, residual := detScenarioFoldScopes(sc, tree)
				fr.setScenarioFold(elide, residual)
			} else if scope := detConditionScopeNode(*e, c, tree); scope != nil {
				fr.setScopeRoot(scope)
			}
		}
		if sc != nil {
			fr.setPreambleSpans(sc.Preamble)
		}
		fr.setSkipCalls(forceOmit)
	}

	var prevLocals map[string]detLocal
	derivedLocalsPassed := false
	for iter := 0; iter < 6; iter++ {
		argTODOs = map[string][]string{}
		producers = map[string]detProducer{}
		derived := newDetDerivedCtx(s, reqMap, byName, producers)
		derived.tree = tree
		derived.scalarCaps = buildDetScalarCaptures(ordered)
		derived.locals = prevLocals
		derived.reqTypes = reqTypes
		for _, dc := range ordered {
			dc.pre = nil
			dc.call.Args = detCallArgs(dc, reqMap, byName, producers, argTODOs, derived, reqTypes)
			if allowedCalls == nil || allowedCalls[dc] {
				detRegisterProducer(producers, dc)
			}
		}
		helperRes = newDetResolver(reqMap, byName, producers, nil)
		helperRes.allowedHelpers = allowedHelpers
		helpers = detHelperCallsFrom(p, branchSrc, c.StartLine, helperRes, argTODOs)
		filteredLocals = detFilterLocals(helperRes.locals, helperRes.localOwners, allowedHelpers)
		prevLocals = filteredLocals
		condCtx = detCondCtx{
			reqByHost: detFilterReqMap(detCondRequestMap(s, c, reqMap), byName),
			byName:    byName,
			reqTypes:  reqTypes,
			producers: producers,
			locals:    filteredLocals,
			derived:   derived,
			occReads:  condReads,
			ctrl:      condCtrl,
		}
		flowR = newDetFlowRenderer(s, detFlowController, tree, condCtx, ordered, helpers, endpoint, cursorGroups)
		configure(flowR)
		flowBody, flowTODOs, helperPre = flowR.render(lo, hi)

		emitted := map[*detCall]bool{}
		for _, dc := range ordered {
			if flowR.emittedCalls[dc] {
				emitted[dc] = true
			}
		}
		emittedHelpers := detEmittedHelperNames(helpers, flowR.emittedHelpers)

		// A nested capture with no renderable Go type cannot be declared;
		// omit the call rather than emit an undeclared identifier.
		changed := false
		for _, dc := range ordered {
			if emitted[dc] && flowR.emittedDepth[dc] > 0 && (dc.shape == "single" || dc.shape == "rows" || dc.shape == "scalar") && detCaptureType(dc) == "" {
				if !forceOmit[dc] {
					forceOmit[dc] = true
					delete(emitted, dc)
					changed = true
				}
			}
		}
		if changed {
			allowedCalls = emitted
			allowedHelpers = emittedHelpers
			continue
		}

		wantHelpers := allowedHelpers
		if wantHelpers == nil {
			wantHelpers = detHelperNameSet(helpers)
		}
		helpersStable := detSameHelperNameSet(emittedHelpers, wantHelpers)
		callsStable := detSameCallSet(emitted, ordered, allowedCalls)
		if callsStable && helpersStable {
			if !derivedLocalsPassed && len(filteredLocals) > 0 {
				derivedLocalsPassed = true
				allowedCalls = emitted
				allowedHelpers = emittedHelpers
				continue
			}
			break
		}
		allowedCalls = emitted
		allowedHelpers = emittedHelpers
	}

	// Compute method-scope capture predeclarations from the final emitted
	// placement (nested or otherwise needing outer scope).
	predecl := map[*detCall]bool{}
	var captureVars []string
	declaredVars := map[string]bool{}
	for _, dc := range ordered {
		if !flowR.emittedCalls[dc] {
			continue
		}
		if flowR.emittedDepth[dc] <= 0 {
			continue
		}
		if dc.shape == "returning" {
			predecl[dc] = true
			for _, o := range dc.outputs {
				if declaredVars[o.Name] {
					continue
				}
				declaredVars[o.Name] = true
				typ := o.Type
				if typ == "" {
					typ = "string"
				}
				captureVars = append(captureVars, "var "+o.Name+" "+typ)
			}
			continue
		}
		typ := detCaptureType(dc)
		if typ == "" {
			continue
		}
		predecl[dc] = true
		captureVars = append(captureVars, "var "+dc.capture+" "+typ)
	}
	if len(predecl) > 0 {
		flowR2 := newDetFlowRenderer(s, detFlowController, tree, condCtx, ordered, helpers, endpoint, cursorGroups)
		configure(flowR2)
		flowR2.predecl = predecl
		flowBody, flowTODOs, helperPre = flowR2.render(lo, hi)
		flowR = flowR2
	}

	emittedOrdered := detEmittedOrdered(ordered, flowR.emittedCalls)
	blockedLocals := map[string]bool{}
	for host := range helperRes.locals {
		if _, ok := filteredLocals[host]; !ok {
			blockedLocals[host] = true
		}
	}
	shapeCtx := &detShapeCtx{
		reqMap:        reqMap,
		producers:     producers,
		locals:        filteredLocals,
		blockedLocals: blockedLocals,
		source:        s.source,
		fn:            s.Main.Entry,
		main:          s.Main,
		tree:          tree,
		reqFields:     detFieldByFML(reqFields),
	}
	inner := &strings.Builder{}
	inner.WriteString(flowBody)
	detEmitShapingTree(inner, emittedOrdered, adds, respFields, respType, detScope(emittedOrdered), tree, filteredLocals, shapeCtx)

	omittedItems, omittedCalls, omittedHelpers := detCollectOmitted(flowR, ordered, helpers)
	omittedItems = sortedOmittedItems(omittedItems)

	var sb strings.Builder
	fmt.Fprintf(&sb, "// %s %s — no-llm best-effort body (store calls + row→response mapping); an LLM-enabled resume upgrades it\n",
		DeterministicControllerMark, endpoint)
	fmt.Fprintf(&sb, "data = make([]*models.%s, 0)\n", respType)
	if len(ordered) == 0 {
		sb.WriteString("// tuxconv:TODO no store calls resolved — legacy logic needs the LLM seam\n")
	}
	for _, t := range stubTODOs {
		sb.WriteString(t + "\n")
	}
	for _, t := range tpTODOs {
		sb.WriteString(t + "\n")
	}
	for _, dc := range ordered {
		for _, t := range argTODOs[dc.method] {
			sb.WriteString(t + "\n")
		}
	}
	for _, h := range helpers {
		for _, t := range argTODOs["helper:"+h.goName] {
			sb.WriteString(t + "\n")
		}
	}
	for _, t := range flowTODOs {
		sb.WriteString(t + "\n")
	}
	for _, o := range omittedItems {
		sb.WriteString(detOmittedTodo(o.kind, o.name, o.line, o.detail) + "\n")
	}
	for _, v := range captureVars {
		sb.WriteString(v + "\n")
	}
	for _, v := range helperPre {
		sb.WriteString(v + "\n")
	}

	tx := detHasTx(emittedOrdered)
	var body string
	if !tx {
		sb.WriteString(strings.TrimRight(inner.String(), "\n") + "\n")
		sb.WriteString("return data, nil")
		body = sb.String()
	} else {
		sb.WriteString("err = utils.ExecTransaction(" + common.GoCtx + ", " + common.GoStoreCallPrefix() + "GetDB(), func(" + common.GoTx + " *sqlx.Tx) error {\n")
		for _, line := range strings.Split(strings.TrimRight(inner.String(), "\n"), "\n") {
			sb.WriteString(detClosureLine(line) + "\n")
		}
		sb.WriteString("return nil\n})")
		sb.WriteString("\nif err != nil {\n\treturn nil, err\n}\nreturn data, nil")
		body = sb.String()
	}

	res := &DeterministicRender{
		Body:           body,
		OmittedCalls:   omittedCalls,
		OmittedHelpers: omittedHelpers,
		TxWrapped:      tx,
	}
	for _, dc := range ordered {
		res.PlannedCalls = append(res.PlannedCalls, detCallRef(dc))
	}
	for _, dc := range emittedOrdered {
		res.EmittedCalls = append(res.EmittedCalls, detCallRef(dc))
	}
	for _, h := range helpers {
		res.PlannedHelpers = append(res.PlannedHelpers, detHelperRef(h))
	}
	for i := range helpers {
		if flowR.emittedHelpers[&helpers[i]] {
			res.EmittedHelpers = append(res.EmittedHelpers, detHelperRef(helpers[i]))
		}
	}
	res.DeclaredNames = append(res.DeclaredNames, detDeclaredNames(captureVars)...)
	res.DeclaredNames = append(res.DeclaredNames, detDeclaredNames(helperPre)...)
	return res, nil
}

// detConditionScopeNode resolves the condition/conditionRef arm a controller
// endpoint already represents. Starting the renderer inside that arm is what
// keeps the dispatch predicate from wrapping the method body; whole-body
// endpoints have no selected arm and keep their top-level guards.
func detConditionScopeNode(e plan.Endpoint, c *ir.Condition, tree *flow.Tree) *flow.Node {
	if tree == nil || c == nil {
		return nil
	}
	if e.ConditionRef == flow.WholeBodyRef {
		return nil
	}
	if e.Condition <= 0 && e.ConditionRef == "" {
		return nil
	}
	var exact, lineOnly *flow.Node
	var walk func(nodes []*flow.Node)
	walk = func(nodes []*flow.Node) {
		for _, n := range nodes {
			if n.Kind == flow.KindBranch {
				if n.Line == c.StartLine && n.EndLine == c.EndLine && exact == nil {
					exact = n
				}
				if n.Line == c.StartLine && lineOnly == nil {
					lineOnly = n
				}
			}
			walk(n.Children)
		}
	}
	walk(tree.Root)
	if exact != nil {
		return exact
	}
	return lineOnly
}

// detScenarioFoldScopes maps the scenario fold's decisions back onto the
// entry flow tree: satisfied dispatch predicates are endpoint selection and
// get elided, mixed predicates keep only their business residual, and a
// default scenario's else arm is inlined as the selected body.
func detScenarioFoldScopes(sc *flow.Scenario, tree *flow.Tree) (map[*flow.Node]bool, map[*flow.Node]string) {
	if sc == nil || tree == nil {
		return nil, nil
	}
	elide := map[*flow.Node]bool{}
	residual := map[*flow.Node]string{}
	find := func(line, end int) *flow.Node {
		var out *flow.Node
		var walk func(nodes []*flow.Node)
		walk = func(nodes []*flow.Node) {
			for _, n := range nodes {
				if out != nil {
					return
				}
				if n.Kind == flow.KindBranch && n.Line == line && n.EndLine == end {
					out = n
					return
				}
				walk(n.Children)
			}
		}
		walk(tree.Root)
		return out
	}
	var walk func(nodes []*flow.SliceNode, root bool)
	walk = func(nodes []*flow.SliceNode, root bool) {
		for _, sn := range nodes {
			if sn.Kind == flow.KindBranch {
				switch sn.Fold {
				case flow.FoldSatisfied:
					if n := find(sn.Line, sn.EndLine); n != nil {
						elide[n] = true
					}
				case flow.FoldKept:
					if root && sc.Default && sn.Sub == "else" {
						if n := find(sn.Line, sn.EndLine); n != nil {
							elide[n] = true
						}
					}
				case flow.FoldMixed:
					if strings.TrimSpace(sn.FoldedCond) != "" {
						if n := find(sn.Line, sn.EndLine); n != nil {
							residual[n] = sn.FoldedCond
						}
					}
				}
			}
			walk(sn.Children, false)
		}
	}
	walk(sc.Body, true)
	return elide, residual
}

// DeterministicFnHelperBody synthesizes one fn helper's complete Go method
// (declaration + body) with zero LLM calls. The signature matches the
// prescribed helper contract so callers generated against it keep compiling.
func (s *Service) DeterministicFnHelperBody(goName string, p *plan.Plan) (string, error) {
	res, err := s.DeterministicFnHelperRender(goName, p)
	if err != nil {
		return "", err
	}
	return res.Body, nil
}

// DeterministicFnHelperRender is DeterministicFnHelperBody plus the
// emitted/omitted/planned inventory the gates consume.
func (s *Service) DeterministicFnHelperRender(goName string, p *plan.Plan) (*DeterministicRender, error) {
	var h *plan.FnHelper
	for i := range p.FnHelpers {
		if p.FnHelpers[i].GoName == goName {
			h = &p.FnHelpers[i]
			break
		}
	}
	if h == nil {
		return nil, fmt.Errorf("gen: no fn helper %s", goName)
	}
	structName := common.LowerFirst(s.Mapping.Service) + "Controller"
	ids := helperQueryIDs(p, goName)
	calls, err := s.StoreCallsFor(ids, p)
	if err != nil {
		return nil, err
	}
	s.propagateCallTxIDs(ids, calls, p)
	ordered, err := s.detFnCalls(ids, calls)
	if err != nil {
		return nil, err
	}
	fnSrc := s.branchSource(h.StartLine, h.EndLine)
	stubTODOs := detStubTODOs(p, fnSrc)

	decl := "func (" + common.GoCtrlRecv + " *" + structName + ") " + h.GoName + "(" + common.GoCtx + " context.Context"
	for _, pr := range h.Params {
		decl += ", " + pr.Name + " " + pr.Type
	}
	decl += ")"
	if h.Return != "" {
		decl += " " + h.Return
	}
	outs := outParams(h.Params)

	var declared []string
	for _, pr := range h.Params {
		declared = append(declared, pr.Name)
	}
	tree := s.helperFlowTree(h.Name)
	var condReads map[string][]detOccRead
	var condCtrl *detControlIndex
	if tree != nil {
		condReads = detOccurrenceReads(s)
		condCtrl = buildDetControlIndex(tree, len(s.sourceLines())+2)
	}
	lo, hi := 0, 1<<30
	if tree != nil {
		lo, hi = h.StartLine, h.EndLine
	}

	allowedCalls := map[*detCall]bool{}
	for _, dc := range ordered {
		allowedCalls[dc] = true
	}
	var allowedHelpers map[string]bool // nil = all
	forceOmit := map[*detCall]bool{}

	var (
		argTODOs       map[string][]string
		producers      map[string]detProducer
		nestedRes      *detResolver
		nested         []detHelper
		filteredLocals map[string]detLocal
		condCtx        detCondCtx
		flowR          *detFlowRenderer
		flowBody       string
		helperPre      []string
	)

	var prevFnLocals map[string]detLocal
	derivedLocalsPassed := false
	for iter := 0; iter < 6; iter++ {
		argTODOs = map[string][]string{}
		producers = map[string]detProducer{}
		fnDerived := newDetDerivedCtx(s, nil, nil, producers)
		fnDerived.tree = tree
		fnDerived.scalarCaps = buildDetScalarCaptures(ordered)
		fnDerived.declared = map[string]string{}
		for _, pr := range h.Params {
			fnDerived.declared[pr.Name] = pr.Type
		}
		fnDerived.locals = prevFnLocals
		for _, dc := range ordered {
			dc.pre = nil
			dc.call.Args = detFnCallArgs(dc, h.Params, producers, argTODOs, fnDerived)
			if allowedCalls == nil || allowedCalls[dc] {
				detRegisterProducer(producers, dc)
			}
		}
		nestedRes = newDetResolver(nil, nil, producers, declared)
		nestedRes.todoKind = "param"
		nestedRes.allowedHelpers = allowedHelpers
		nested = detNestedHelperCallsFrom(p, fnSrc, h, nestedRes, argTODOs)
		filteredLocals = detFilterLocals(nestedRes.locals, nestedRes.localOwners, allowedHelpers)
		prevFnLocals = filteredLocals
		condCtx = detCondCtx{
			producers: producers,
			declared:  h.Params,
			locals:    filteredLocals,
			derived:   fnDerived,
			occReads:  condReads,
			ctrl:      condCtrl,
		}
		flowR = newDetFlowRenderer(s, detFlowFnHelper, tree, condCtx, ordered, nested, goName)
		flowR.setFnHelperReturn(outs, h.Return, false)
		flowR.errDecl = true
		flowR.setSkipCalls(forceOmit)
		flowBody, _, helperPre = flowR.render(lo, hi)

		emitted := map[*detCall]bool{}
		for _, dc := range ordered {
			if flowR.emittedCalls[dc] {
				emitted[dc] = true
			}
		}
		emittedHelpers := detEmittedHelperNames(nested, flowR.emittedHelpers)
		changed := false
		for _, dc := range ordered {
			if emitted[dc] && flowR.emittedDepth[dc] > 0 && (dc.shape == "single" || dc.shape == "rows" || dc.shape == "scalar") && detCaptureType(dc) == "" {
				if !forceOmit[dc] {
					forceOmit[dc] = true
					delete(emitted, dc)
					changed = true
				}
			}
		}
		if changed {
			allowedCalls = emitted
			allowedHelpers = emittedHelpers
			continue
		}
		wantHelpers := allowedHelpers
		if wantHelpers == nil {
			wantHelpers = detHelperNameSet(nested)
		}
		helpersStable := detSameHelperNameSet(emittedHelpers, wantHelpers)
		callsStable := detSameCallSet(emitted, ordered, allowedCalls)
		if callsStable && helpersStable {
			if !derivedLocalsPassed && len(filteredLocals) > 0 {
				derivedLocalsPassed = true
				allowedCalls = emitted
				allowedHelpers = emittedHelpers
				continue
			}
			break
		}
		allowedCalls = emitted
		allowedHelpers = emittedHelpers
	}

	emittedOrdered := detEmittedOrdered(ordered, flowR.emittedCalls)
	emittedNested := detEmittedHelpersList(nested, flowR.emittedHelpers)
	tx := detHasTx(emittedOrdered)

	predecl := map[*detCall]bool{}
	var captureVars []string
	for _, dc := range emittedOrdered {
		if flowR.emittedDepth[dc] <= 0 {
			continue
		}
		typ := detCaptureType(dc)
		if typ == "" {
			continue
		}
		predecl[dc] = true
		captureVars = append(captureVars, "var "+dc.capture+" "+typ)
	}

	// Final render with the concrete closure/err scope and capture
	// predeclarations. Emission decisions do not depend on these flags, so
	// the emitted set is identical to the discovery pass.
	flowR2 := newDetFlowRenderer(s, detFlowFnHelper, tree, condCtx, ordered, nested, goName)
	flowR2.setFnHelperReturn(outs, h.Return, tx)
	flowR2.errDecl = true
	flowR2.setSkipCalls(forceOmit)
	flowR2.predecl = predecl
	flowBody, _, helperPre = flowR2.render(lo, hi)
	flowR = flowR2
	emittedOrdered = detEmittedOrdered(ordered, flowR.emittedCalls)
	emittedNested = detEmittedHelpersList(nested, flowR.emittedHelpers)
	tx = detHasTx(emittedOrdered)

	omittedItems, omittedCalls, omittedHelpers := detCollectOmitted(flowR, ordered, nested)
	omittedItems = sortedOmittedItems(omittedItems)
	cfTODOs := s.detFnControlFlowRendered(h, ordered, nested, flowR.renderedLines, emittedOrdered, emittedNested).TODOs(goName)

	var sb strings.Builder
	sb.WriteString(decl + " {\n")
	fmt.Fprintf(&sb, "// %s %s — no-llm best-effort body; an LLM-enabled resume upgrades it\n",
		DeterministicFnHelperMark, goName)
	for _, t := range stubTODOs {
		sb.WriteString(t + "\n")
	}
	for _, dc := range ordered {
		for _, t := range argTODOs[dc.method] {
			sb.WriteString(t + "\n")
		}
	}
	for _, nh := range nested {
		for _, t := range argTODOs["helper:"+nh.goName] {
			sb.WriteString(t + "\n")
		}
	}
	for _, t := range cfTODOs {
		sb.WriteString(t + "\n")
	}
	tps := s.tpcallsFor(h.Name)
	for _, t := range detFnTPCallTODOs(goName, tps) {
		sb.WriteString(t + "\n")
	}
	for _, o := range omittedItems {
		sb.WriteString(detOmittedTodo(o.kind, o.name, o.line, o.detail) + "\n")
	}
	if !tx && len(emittedOrdered) > 0 {
		sb.WriteString("var err error\n")
	}
	for _, v := range captureVars {
		sb.WriteString(v + "\n")
	}
	for _, v := range helperPre {
		sb.WriteString(v + "\n")
	}

	body := strings.TrimRight(flowBody, "\n")
	if body == "" && len(stubTODOs) == 0 && len(argTODOs) == 0 && len(omittedItems) == 0 {
		fmt.Fprintf(&sb, "// tuxconv:TODO %s: %s — the helper body rendered empty; "+
			"its statements are not represented in this method\n",
			NoStoreCallsMark, goName)
	}

	tail := detFnTail(fnSrc, h)
	if len(tps) > 0 {
		tail = detFnTPCallTail(h)
	}

	var out string
	if !tx {
		sb.WriteString(body + "\n")
		sb.WriteString(tail + "\n}")
		out = sb.String()
	} else {
		sb.WriteString("err := utils.ExecTransaction(" + common.GoCtx + ", " + common.GoStoreCallPrefix() + "GetDB(), func(" + common.GoTx + " *sqlx.Tx) error {\n")
		sb.WriteString("var err error\n")
		for _, line := range strings.Split(strings.TrimRight(flowBody, "\n"), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			sb.WriteString(detClosureLineFn(line) + "\n")
		}
		sb.WriteString("return nil\n})")
		sb.WriteString("\nif err != nil {\n")
		sb.WriteString(detFnErrTail(h))
		sb.WriteString("\n}\n" + tail + "\n}")
		out = sb.String()
	}

	res := &DeterministicRender{
		Body:           out,
		OmittedCalls:   omittedCalls,
		OmittedHelpers: omittedHelpers,
		TxWrapped:      tx,
	}
	for _, dc := range ordered {
		res.PlannedCalls = append(res.PlannedCalls, detCallRef(dc))
	}
	for _, dc := range emittedOrdered {
		res.EmittedCalls = append(res.EmittedCalls, detCallRef(dc))
	}
	for _, nh := range nested {
		res.PlannedHelpers = append(res.PlannedHelpers, detHelperRef(nh))
	}
	for _, nh := range emittedNested {
		res.EmittedHelpers = append(res.EmittedHelpers, detHelperRef(nh))
	}
	res.DeclaredNames = append(res.DeclaredNames, detDeclaredNames(captureVars)...)
	res.DeclaredNames = append(res.DeclaredNames, detDeclaredNames(helperPre)...)
	return res, nil
}

// helperQueryIDs returns the plan unit's query IDs for a fn helper Go name.
func helperQueryIDs(p *plan.Plan, goName string) []string {
	for _, u := range p.Units {
		if u.Kind == plan.KindFnHelper && u.Name == goName {
			return u.QueryIDs
		}
	}
	return nil
}

// detCursorDispatchGroups groups the endpoint's multi-variant dynamic cursor
// calls by cursor family and attaches each variant's flow guard. A family
// with two or more variants owned by this endpoint is rendered as one guarded
// dispatch instead of hoisting every variant as an unconditional call.
func (s *Service) detCursorDispatchGroups(sc *flow.Scenario, tree *flow.Tree, ordered []*detCall) []*detCursorGroup {
	if s == nil || s.Main == nil || tree == nil || len(ordered) == 0 {
		return nil
	}
	vars := flow.CursorVariants(sc, tree, s.Main)
	if len(vars) == 0 {
		return nil
	}
	guardByID := map[string]string{}
	for _, v := range vars {
		if v.QueryID != "" {
			guardByID[v.QueryID] = v.Guard
		}
	}
	byGroup := map[string]*detCursorGroup{}
	var order []string
	for _, dc := range ordered {
		if dc == nil || dc.query == nil || dc.query.CursorGroup == "" || dc.query.CursorVariant == 0 {
			continue
		}
		key := dc.query.CursorGroup
		g := byGroup[key]
		if g == nil {
			g = &detCursorGroup{name: key, line: dc.line}
			byGroup[key] = g
			order = append(order, key)
		}
		guard := guardByID[dc.queryID]
		if guard == "" {
			guard = guardByID[dc.canonKey]
		}
		if guard == "" {
			guard = guardByID[dc.query.ID]
		}
		g.variants = append(g.variants, detCursorVariant{dc: dc, guard: guard})
		if dc.line > 0 && (g.line == 0 || dc.line < g.line) {
			g.line = dc.line
		}
	}
	var out []*detCursorGroup
	for _, key := range order {
		g := byGroup[key]
		if len(g.variants) < 2 {
			continue
		}
		out = append(out, g)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].line != out[j].line {
			return out[i].line < out[j].line
		}
		return out[i].name < out[j].name
	})
	return out
}

// detOrderedCalls resolves every branch query into legacy-ordered detCalls
// with capture names assigned.// detOrderedCalls resolves every branch query into legacy-ordered detCalls
// with capture names assigned.
func (s *Service) detOrderedCalls(queries []*ir.Query, calls map[string]budget.DBCall) ([]*detCall, error) {
	var out []*detCall
	for _, q := range queries {
		call, ok := calls[q.ID]
		if !ok {
			continue
		}
		dc, err := s.detResolveCall(q.ID, call)
		if err != nil {
			return nil, err
		}
		out = append(out, dc)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].line < out[j].line })
	used := map[string]int{}
	for _, dc := range out {
		dc.capture = detCaptureName(dc.method, dc.shape, used)
	}
	return out, nil
}

// detFnCalls resolves a fn helper's query IDs into legacy-ordered detCalls.
func (s *Service) detFnCalls(ids []string, calls map[string]budget.DBCall) ([]*detCall, error) {
	var out []*detCall
	for _, id := range ids {
		call, ok := calls[id]
		if !ok {
			continue
		}
		dc, err := s.detResolveCall(id, call)
		if err != nil {
			return nil, err
		}
		out = append(out, dc)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].line < out[j].line })
	used := map[string]int{}
	for _, dc := range out {
		dc.capture = detCaptureName(dc.method, dc.shape, used)
	}
	return out, nil
}

// detResolveCall builds one detCall: canon query, store params, result
// shape, and row contract for reads.
func (s *Service) detResolveCall(origID string, call budget.DBCall) (*detCall, error) {
	orig := s.Query(origID)
	canon, canonKey := orig, origID
	if orig != nil && orig.DuplicateOf != "" {
		if alias := canonicalAliasID(origID, orig); s.Query(alias) != nil {
			canon, canonKey = s.Query(alias), alias
		} else if cq := s.Query(orig.DuplicateOf); cq != nil {
			canon, canonKey = cq, orig.DuplicateOf
		}
	}
	method := call.Name
	dc := &detCall{queryID: origID, canonKey: canonKey, query: canon, call: call, method: method, tx: call.Tx != ""}
	if abs := s.Query(origID); abs != nil {
		dc.line = abs.StartLine
	}
	if canon == nil {
		// No IR record (should not happen — the caller resolved it):
		// keep the call error-only so the body still checks it.
		dc.shape = "error"
		return dc, nil
	}
	pin, _ := s.Pin(canonKey)
	params, err := s.dbParams(canon, pin)
	if err != nil {
		return nil, err
	}
	dc.params = params
	switch {
	case canon.Type.IsDML():
		dc.shape = "error"
		if outs := returningOutNames(canon); len(outs) > 0 {
			dc.shape = "returning"
			usedOut := map[string]bool{common.GoCtx: true, common.GoStoreRecv: true, common.GoTx: true}
			for _, pp := range params {
				usedOut[pp.Name] = true
			}
			dc.outputs = s.dbOutputs(canon, usedOut)
			dc.outputByHost = map[string]string{}
			for i, raw := range outs {
				if i >= len(dc.outputs) {
					break
				}
				name := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), ":"))
				if name != "" {
					dc.outputByHost[normHost(name)] = dc.outputs[i].Name
				}
			}
		}
	case canon.Type == ir.QuerySelectSingle && isCountQuery(canon):
		dc.shape = "scalar"
	case canon.Type == ir.QuerySelectSingle:
		dc.shape = "single"
	default:
		dc.shape = "rows"
	}
	if dc.shape == "rows" || dc.shape == "single" {
		dc.rowName = s.RowName(canonKey, method)
		if fields, ferr := s.rowFields(canonKey, canon); ferr == nil {
			dc.rowFields = fields
			byHost := map[string]string{}
			for i, hv := range canon.RowShape {
				if i < len(fields) {
					byHost[normHost(hv)] = fields[i].Name
				}
			}
			dc.rowByHost = byHost
			dc.hostTypes = map[string]string{}
			for _, hv := range canon.RowShape {
				h := normHost(hv)
				if h == "" {
					continue
				}
				if _, ok := dc.hostTypes[h]; !ok {
					dc.hostTypes[h] = s.detHostGoType(h)
				}
			}
		}
	}
	return dc, nil
}

// detHostGoType returns the canonical Go scalar type for one normalized host
// declared in the service source, or "" when the declaration is absent.
// Pro*C host variables declared in an included table header have no type in
// the scanned source; for those only, numeric evidence from the SQL select
// expression that populates the host (for example NVL(col, 0)) or from an
// arithmetic assignment in the body supplies the scalar kind.
func (s *Service) detHostGoType(norm string) string {
	if s == nil || s.Main == nil || norm == "" {
		return ""
	}
	for _, hv := range s.Main.HostVars {
		if normHost(hv.Name) == norm {
			if t := GoTypeFor(hv); t != "" {
				return t
			}
			break
		}
	}
	return s.detInferHostNumericType(norm)
}

// detInferHostNumericType returns "int64"/"float64" only when source facts
// prove the selected host is numeric: its SELECT expression has a numeric SQL
// function/default, or the body assigns it an arithmetic expression with a
// numeric literal. Everything else stays unknown (empty) rather than guessed.
func (s *Service) detInferHostNumericType(norm string) string {
	if s == nil || s.Main == nil || norm == "" {
		return ""
	}
	for _, q := range s.Main.Queries {
		if q == nil || len(q.RowShape) == 0 {
			continue
		}
		exprs := detSelectExpressions(q.SQL)
		for i, hv := range q.RowShape {
			if normHost(hv) != norm || i >= len(exprs) {
				continue
			}
			if typ := detSQLExprNumericType(exprs[i]); typ != "" {
				return typ
			}
		}
	}
	for _, raw := range s.sourceLines() {
		lhs, rhs, ok := detParseAssignment(strings.TrimSpace(raw))
		if !ok || normHost(lhs) != norm {
			continue
		}
		if typ := detArithmeticExprNumericType(rhs); typ != "" {
			return typ
		}
	}
	return ""
}

// detSelectExpressions splits the top-level SELECT list of one SQL string.
func detSelectExpressions(sql string) []string {
	up := strings.ToUpper(sql)
	start := strings.Index(up, "SELECT")
	if start < 0 {
		return nil
	}
	start += len("SELECT")
	end := len(sql)
	depth := 0
	quote := byte(0)
	for i := start; i < len(sql); i++ {
		c := sql[i]
		if quote != 0 {
			if c == '\'' {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'':
			quote = c
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		default:
			if depth != 0 || (c != ' ' && c != '\t' && c != '\n' && c != '\r') {
				continue
			}
			rest := strings.TrimLeft(sql[i:], " \t\n\r")
			upRest := strings.ToUpper(rest)
			for _, kw := range []string{"FROM", "INTO"} {
				if strings.HasPrefix(upRest, kw) {
					if len(upRest) == len(kw) || upRest[len(kw)] == ' ' || upRest[len(kw)] == '\t' || upRest[len(kw)] == '\n' || upRest[len(kw)] == '\r' {
						end = i
						i = len(sql)
						break
					}
				}
			}
		}
	}
	list := strings.TrimSpace(sql[start:end])
	if list == "" {
		return nil
	}
	return detSplitTopLevel(list, ',')
}

// detSQLExprNumericType classifies a SQL select expression as numeric only
// from an explicit numeric SQL construct or a numeric default argument. It
// never infers from column names.
func detSQLExprNumericType(expr string) string {
	u := detStripSQLStrings(expr)
	up := strings.ToUpper(u)
	if strings.Contains(up, "SUM(") || strings.Contains(up, "COUNT(") || strings.Contains(up, "AVG(") || strings.Contains(up, "ROUND(") {
		if strings.Contains(u, ".") {
			return "float64"
		}
		return "int64"
	}
	for _, fn := range []string{"NVL(", "COALESCE("} {
		for pos := 0; ; {
			idx := strings.Index(up[pos:], fn)
			if idx < 0 {
				break
			}
			open := pos + idx + len(fn) - 1
			close := detMatchingParen(u, open)
			if close < 0 {
				break
			}
			args := detSplitTopLevel(u[open+1:close], ',')
			for _, arg := range args[1:] {
				if typ := detNumericLiteralType(arg); typ != "" {
					return typ
				}
			}
			pos = close + 1
		}
	}
	return ""
}

func detMatchingParen(s string, open int) int {
	if open < 0 || open >= len(s) || s[open] != '(' {
		return -1
	}
	depth := 0
	quote := byte(0)
	for i := open; i < len(s); i++ {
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
		case '\'', '"':
			quote = c
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func detStripSQLStrings(s string) string {
	var b strings.Builder
	quote := byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func detNumericLiteralType(raw string) string {
	t := strings.TrimSpace(raw)
	if t == "" {
		return ""
	}
	if t[0] == '+' || t[0] == '-' {
		t = strings.TrimSpace(t[1:])
	}
	if t == "" {
		return ""
	}
	hasDigit, hasDot := false, false
	for i := 0; i < len(t); i++ {
		c := t[i]
		if c >= '0' && c <= '9' {
			hasDigit = true
			continue
		}
		if c == '.' && !hasDot {
			hasDot = true
			continue
		}
		return ""
	}
	if !hasDigit {
		return ""
	}
	if hasDot {
		return "float64"
	}
	return "int64"
}

// detArithmeticExprNumericType recognizes a simple arithmetic assignment RHS
// with a numeric literal (for example `counter + 1`) and returns its numeric
// kind. A bare literal without an arithmetic operator is intentionally not
// evidence here: it may seed a string or handle flag.
func detArithmeticExprNumericType(rhs string) string {
	r := strings.TrimSpace(rhs)
	if r == "" {
		return ""
	}
	// Ignore quoted content and reject calls/field syntax that could be a
	// pointer or composite expression.
	clean := detStripSQLStrings(r)
	if strings.ContainsAny(clean, "[]()") || strings.Contains(clean, "->") {
		return ""
	}
	hasOp := strings.ContainsAny(clean, "+-*/%")
	if !hasOp {
		return ""
	}
	// Find the first numeric literal token.
	for i := 0; i < len(clean); i++ {
		c := clean[i]
		if c < '0' || c > '9' {
			continue
		}
		if i > 0 && ((clean[i-1] >= 'A' && clean[i-1] <= 'Z') || (clean[i-1] >= 'a' && clean[i-1] <= 'z') || clean[i-1] == '_') {
			continue
		}
		j := i
		hasDot := false
		for j < len(clean) && ((clean[j] >= '0' && clean[j] <= '9') || (clean[j] == '.' && !hasDot)) {
			if clean[j] == '.' {
				hasDot = true
			}
			j++
		}
		if hasDot {
			return "float64"
		}
		return "int64"
	}
	return ""
}

// detProducerScalarType reduces a canonical Go type to the producer's
// predicate kind and numeric parse type.
func detProducerScalarType(goType string) (kind detValKind, numericType string) {
	switch strings.TrimSpace(goType) {
	case "bool":
		return detValBool, ""
	case "int", "int32", "int64":
		return detValNumber, "int64"
	case "float32", "float64":
		return detValNumber, "float64"
	}
	return detValString, ""
}

// detScope builds the endpoint-wide provenance index over the body's reads
// (plan P3A).
//
// Shaping is handed one read at a time, but a response field is a write to one
// host variable, and that host is produced by exactly one read. Without the
// index, every read is asked about every response field, so a field belonging
// to read A is reported unmapped by reads B, C and D as well — the same gap
// counted once per read in the endpoint. The index answers the question the
// renderer actually has: which read produces this host?
//
// Reads are indexed in walk order, which is what makes the first-wins owner
// rule deterministic. Reads with no row shape still take a slot so the index
// of every other read keeps matching the call order.
func detScope(ordered []*detCall) *walk.Scope {
	reads := make([]walk.Read, 0, len(ordered))
	for _, dc := range ordered {
		r := walk.Read{
			QueryID: dc.queryID,
			Capture: dc.capture,
			RowType: dc.rowName,
		}
		if dc.query != nil {
			r.Hosts = dc.query.RowShape
		}
		for _, f := range dc.rowFields {
			r.Fields = append(r.Fields, f.Name)
		}
		reads = append(reads, r)
	}
	return walk.Index(reads)
}

// detCaptureName assigns the deterministic per-body capture variable:
// lowerFirst(method)[+Rows], numeric suffix on repeats (mirrors the seam's
// capture contract the gates already pin).
func detCaptureName(method, shape string, used map[string]int) string {
	base := common.LowerFirst(method)
	if shape == "rows" {
		base += "Rows"
	}
	if n := used[base]; n > 0 {
		used[base]++
		return fmt.Sprintf("%s%d", base, n+1)
	}
	used[base]++
	return base
}

// detAdds returns the condition's contract FML adds (response drivers).
//
// Output-buffer only. A response field is a write to the endpoint's Obuffer;
// an Fadd32 against the Ibuffer writes the *request* buffer, which is a read
// guard or a default, never the response value. Admitting Ibuffer adds here
// is what let the shared preamble's `Fadd32(ptr_fml_Ibuffer, FML_X,
// &sql_sample_id)` shadow the real per-branch
// `Fadd32(ptr_fml_Obuffer, FML_X, &sql_sample_id)` and leave
// SampleField unmapped on every endpoint (P3B). flow.resolveResponses already
// draws the same line (SCEN-D9); this makes the shaping path agree with it.
func detAdds(c *ir.Condition) []ir.FmlOp {
	var out []ir.FmlOp
	for _, op := range c.FmlOps {
		if op.Kind == ir.FmlAdd && !op.Dropped && !op.Error && strings.HasSuffix(op.Buffer, "Obuffer") {
			out = append(out, op)
		}
	}
	return out
}

// detFieldSet indexes request Go names (lowercased) for the name-fallback
// arg match.
func detFieldSet(fields []templates.FieldSpec) map[string]string {
	out := map[string]string{}
	for _, f := range fields {
		out[strings.ToLower(f.Name)] = f.Name
	}
	return out
}

// detRequestMap builds the normalized-host → request-field map from the
// same FmlGet derivation the request struct uses (branch gets plus consumed
// preamble gets — mirrors the prompt's provenance).
func detRequestMap(s *Service, c *ir.Condition) map[string]string {
	out := map[string]string{}
	branchSrc := ""
	if s.source != "" && c.EndLine > c.StartLine {
		if lines := s.sourceLines(); c.EndLine <= len(lines) && c.StartLine >= 1 {
			branchSrc = strings.Join(lines[c.StartLine-1:c.EndLine], "\n")
		}
	}
	for _, op := range c.FmlOps {
		if op.Kind == ir.FmlGet && !op.Dropped && !op.Error && op.Target != "" {
			out[normHost(op.Target)] = fieldFromFML(op.Field)
		}
	}
	if s.Main == nil || branchSrc == "" {
		return out
	}
	for _, op := range s.Main.FmlOps {
		if op.Kind != ir.FmlGet || op.Dropped || op.Target == "" || !strings.Contains(branchSrc, op.Target) {
			continue
		}
		if _, ok := out[normHost(op.Target)]; !ok {
			out[normHost(op.Target)] = fieldFromFML(op.Field)
		}
	}
	return out
}

// branchSource slices absolute [from, to] lines out of the entry source. It
// reads the memoized split (sourceLines) rather than re-splitting the whole
// .pc per call — both callers are per-endpoint, so the old body re-split
// once per endpoint and per fn helper.
func (s *Service) branchSource(from, to int) string {
	lines := s.sourceLines()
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

// detRegisterProducer indexes one read's row fields (normalized host →
// capture/field) for later string args. First producer wins — deterministic.
func detRegisterProducer(producers map[string]detProducer, dc *detCall) {
	if dc.shape == "returning" {
		outTypes := map[string]string{}
		for _, o := range dc.outputs {
			t := strings.TrimSpace(o.Type)
			if t == "" {
				t = "string"
			}
			outTypes[o.Name] = t
		}
		for norm, expr := range dc.outputByHost {
			if norm == "" || expr == "" {
				continue
			}
			if _, ok := producers[norm]; !ok {
				typ := outTypes[expr]
				if typ == "" {
					typ = "string"
				}
				kind, num := detProducerScalarType(typ)
				producers[norm] = detProducer{expr: expr, typ: typ, condKind: kind, numericType: num}
			}
		}
		return
	}
	if dc.shape != "rows" && dc.shape != "single" {
		return
	}
	for norm, field := range dc.rowByHost {
		if norm == "" || field == "" {
			continue
		}
		if _, ok := producers[norm]; !ok {
			// The Go row field is always sql.NullString, so the expression
			// stays .String for args/shaping; condKind carries the source
			// scalar type for predicate comparisons.
			kind, num := detProducerScalarType(dc.hostTypes[norm])
			producers[norm] = detProducer{
				capture: dc.capture, field: field, slice: dc.shape == "rows",
				typ: "string", condKind: kind, numericType: num,
			}
		}
	}
}

// detProducerExpr renders one producer reference as a Go expression.
func detProducerExpr(prd detProducer) string {
	if prd.expr != "" {
		return prd.expr
	}
	if prd.capture != "" && prd.field != "" {
		if prd.slice {
			return prd.capture + "[0]." + prd.field + ".String"
		}
		return prd.capture + "." + prd.field + ".String"
	}
	return ""
}

// detProducerArgType reports the Go type of detProducerExpr for parameter
// adaptation. Unknown types default to string, the historical producer shape.
func detProducerArgType(prd detProducer) string {
	if t := strings.TrimSpace(prd.typ); t != "" {
		return t
	}
	return "string"
}

// detCallArgs resolves one store call's argument expressions: request
// fields by host provenance, then by param-name match, then an earlier
// read's row field for string params, else the type's zero literal with a
// TODO trail for the LLM upgrade.
func detCallArgs(dc *detCall, reqMap, byName map[string]string, producers map[string]detProducer, todos map[string][]string, derived *detDerivedCtx, reqTypes ...map[string]string) []string {
	binds := []string{}
	if dc.query != nil {
		binds = dc.query.Binds
	}
	var types map[string]string
	if len(reqTypes) > 0 {
		types = reqTypes[0]
	}
	reqAdapt := func(field, target string) string {
		typ := ""
		if types != nil {
			typ = types[strings.ToLower(field)]
		}
		return adaptDetValueToParam("request."+field, typ, target)
	}
	out := make([]string, 0, len(dc.params))
	for i, pr := range dc.params {
		var bind string
		if i < len(binds) {
			bind = binds[i]
		}
		if bind != "" {
			if f, ok := reqMap[normHost(bind)]; ok && f != "" {
				out = append(out, reqAdapt(f, pr.Type))
				continue
			}
		}
		if f, ok := byName[strings.ToLower(pr.Name)]; ok {
			out = append(out, reqAdapt(f, pr.Type))
			continue
		}
		derivedReason := ""
		if bind != "" && derived != nil {
			expr, typ, reason, ok := derived.resolveBindStatus(bind, dc.line)
			if ok && expr != "" {
				name := derived.newLocal(bind)
				dc.pre = append(dc.pre, name+" := "+expr)
				out = append(out, adaptDetValueToParam(name, typ, pr.Type))
				continue
			}
			derivedReason = reason
		}
		if pr.Type == "string" && bind != "" {
			if prd, ok := producers[normHost(bind)]; ok {
				if expr := detProducerExpr(prd); expr != "" {
					out = append(out, adaptDetValueToParam(expr, detProducerArgType(prd), pr.Type))
					continue
				}
			}
		}
		out = append(out, detZero(pr.Type))
		if derivedReason != "" {
			todos[dc.method] = append(todos[dc.method], fmt.Sprintf(
				"// tuxconv:TODO %s.%s: no request-field provenance for %q (%s) — zero value passed; LLM maps it",
				dc.method, pr.Name, bind, derivedReason))
		} else {
			todos[dc.method] = append(todos[dc.method], fmt.Sprintf(
				"// tuxconv:TODO %s.%s: no request-field provenance for %q — zero value passed; LLM maps it",
				dc.method, pr.Name, bind))
		}
	}
	return out
}

// detFnCallArgs resolves one store call's args against a fn helper's own
// params (bare identifiers — no request struct here), then earlier reads
// for string params, else zero literals with a TODO trail.
func detFnCallArgs(dc *detCall, params []plan.FnParam, producers map[string]detProducer, todos map[string][]string, derived *detDerivedCtx) []string {
	binds := []string{}
	if dc.query != nil {
		binds = dc.query.Binds
	}
	var declared []string
	paramTypes := map[string]string{}
	for _, pr := range params {
		declared = append(declared, pr.Name)
		paramTypes[pr.Name] = pr.Type
	}
	out := make([]string, 0, len(dc.params))
	for i, pr := range dc.params {
		if name := detMatchIdent(pr.Name, declared); name != "" {
			out = append(out, adaptDetValueToParam(name, paramTypes[name], pr.Type))
			continue
		}
		var bind string
		if i < len(binds) {
			bind = binds[i]
		}
		if name := detMatchIdent(bind, declared); name != "" {
			out = append(out, adaptDetValueToParam(name, paramTypes[name], pr.Type))
			continue
		}
		derivedReason := ""
		if bind != "" && derived != nil {
			expr, typ, reason, ok := derived.resolveBindStatus(bind, dc.line)
			if ok && expr != "" {
				name := derived.newLocal(bind)
				dc.pre = append(dc.pre, name+" := "+expr)
				out = append(out, adaptDetValueToParam(name, typ, pr.Type))
				continue
			}
			derivedReason = reason
		}
		if pr.Type == "string" && bind != "" {
			if prd, ok := producers[normHost(bind)]; ok {
				if expr := detProducerExpr(prd); expr != "" {
					out = append(out, adaptDetValueToParam(expr, detProducerArgType(prd), pr.Type))
					continue
				}
			}
		}
		out = append(out, detZero(pr.Type))
		if derivedReason != "" {
			todos[dc.method] = append(todos[dc.method], fmt.Sprintf(
				"// tuxconv:TODO %s.%s: no helper-param provenance for %q (%s) — zero value passed; LLM maps it",
				dc.method, pr.Name, bind, derivedReason))
		} else {
			todos[dc.method] = append(todos[dc.method], fmt.Sprintf(
				"// tuxconv:TODO %s.%s: no helper-param provenance for %q — zero value passed; LLM maps it",
				dc.method, pr.Name, bind))
		}
	}
	return out
}

// adaptDetValueToParam converts one resolved Go expression to the target
// parameter type when the deterministic provenance carries a different Go
// type (repeated request field, numeric derived local, helper int64 param).
// It only emits conversions that compile with the controller import set.
func adaptDetValueToParam(expr, fromType, toType string) string {
	from := strings.TrimSpace(fromType)
	to := strings.TrimSpace(toType)
	if expr == "" || to == "" || from == to || to == "interface{}" || to == "any" {
		return expr
	}
	if to == "string" {
		switch {
		case from == "[]string":
			return "strings.Join(" + expr + ", \",\")"
		case from == "int", from == "int64", from == "int32", from == "float64", from == "float32", from == "bool":
			return "fmt.Sprintf(\"%v\", " + expr + ")"
		}
	}
	if to == "int64" || to == "int" {
		switch from {
		case "int64", "int", "int32":
			return expr
		}
	}
	if strings.HasPrefix(to, "*") {
		if from == to {
			return expr
		}
	}
	return expr
}

// detMatchIdent matches a db param (or bind host) to a declared identifier:
// normalized-host equality first, then lowercased-name equality.
func detMatchIdent(want string, declared []string) string {
	if want == "" {
		return ""
	}
	if nw := normHost(want); nw != "" {
		for _, d := range declared {
			if normHost(d) == nw {
				return d
			}
		}
	}
	lw := strings.ToLower(want)
	for _, d := range declared {
		if strings.ToLower(d) == lw {
			return d
		}
	}
	return ""
}

// detZero renders the Go zero literal for a store/param type. time.Time{}
// needs only the content-gated time import.
func detZero(typ string) string {
	switch strings.TrimSpace(typ) {
	case "string":
		return `""`
	case "int", "int64", "int32", "float64", "float32":
		return "0"
	case "bool":
		return "false"
	case "time.Time":
		return "time.Time{}"
	default:
		if t := strings.TrimSpace(typ); strings.HasPrefix(t, "*") || strings.HasPrefix(t, "[]") {
			return "nil"
		}
		return `""`
	}
}

// detHelperCalls finds the same-file helper calls a branch body needs: plan
// helpers whose legacy name appears as a call in the branch source, ordered
// by first occurrence.
//
// Args resolve against reqMap, the same normalized-host → request-field map
// the store calls use. That matters more than it looks: a helper parameter
// keeps its LEGACY C spelling (plan/helperSignature preserves it so the
// helper body reads naturally), so FnFindSampleItem's parameter is
// `c_user_id`, not `UsrId`. Matching that against the request struct's Go
// field names — which is what this did before — never matches anything,
// because `c_user_id` and `UsrId` have nothing in common but their meaning.
// The provenance map is keyed on the same legacy spelling the FML_GET target
// uses, so the two sides line up.
//
// byName stays as a second attempt for the legacy shapes where a parameter
// really is named after a Go request field. reqMap is tried first because it
// is provenance-backed and byName is a coincidence of naming.
func detHelperCalls(p *plan.Plan, branchSrc string, baseLine int, reqMap, byName map[string]string, todos map[string][]string) []detHelper {
	res := newDetResolver(reqMap, byName, nil, nil)
	return detHelperCallsFrom(p, branchSrc, baseLine, res, todos)
}

// detHelperCallsFrom is detHelperCalls with a shared provenance resolver. It
// binds kept call-site arguments positionally (call-site provenance first),
// declares locals for pointer out-params, and keeps the legacy parameter-name
// fallback only for parameters a short/manual call site left unbound.
func detHelperCallsFrom(p *plan.Plan, branchSrc string, baseLine int, res *detResolver, todos map[string][]string) []detHelper {
	if p == nil || branchSrc == "" {
		return nil
	}
	var out []detHelper
	used := map[string]int{}
	for _, h := range p.FnHelpers {
		sites := findDetCallSites(branchSrc, baseLine, h.Name)
		if len(sites) == 0 {
			continue
		}
		site := sites[0]
		bound := bindKeptCallArgs(h, site.args)
		res.goName = h.GoName
		res.todoKind = "request"
		res.keepNames = keepNamesMap(h)
		dh := detHelper{line: site.line, goName: h.GoName, retInt: h.Return == "int"}
		for i, pr := range h.Params {
			raw := ""
			if i < len(bound) {
				raw = bound[i]
			}
			if raw != "" {
				dh.args = append(dh.args, res.arg(raw, pr, &dh.pre, todos))
				continue
			}
			// No positional argument (short call or hand-built plan):
			// preserve the legacy provenance/name fallback.
			if f, ok := res.reqByHost[normHost(pr.Name)]; ok && f != "" {
				dh.args = append(dh.args, "request."+f)
				continue
			}
			if f, ok := res.byName[strings.ToLower(pr.Name)]; ok {
				dh.args = append(dh.args, "request."+f)
				continue
			}
			dh.args = append(dh.args, res.unresolved(pr, pr.Name, todos))
		}
		cap := common.LowerFirst(h.GoName) + "St"
		if n := used[cap]; n > 0 {
			cap = fmt.Sprintf("%s%d", cap, n+1)
		}
		used[cap]++
		dh.cap = cap
		out = append(out, dh)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].line < out[j].line })
	return out
}

// detNestedHelperCalls finds same-file helper calls inside a fn helper's
// own source (args resolve against the helper's params).
func detNestedHelperCalls(p *plan.Plan, fnSrc string, h *plan.FnHelper, todos map[string][]string) []detHelper {
	var declared []string
	for _, pr := range h.Params {
		declared = append(declared, pr.Name)
	}
	res := newDetResolver(nil, nil, nil, declared)
	res.todoKind = "param"
	return detNestedHelperCallsFrom(p, fnSrc, h, res, todos)
}

// detNestedHelperCallsFrom is the nested-helper counterpart of
// detHelperCallsFrom: positional call-site binding against the enclosing
// helper's params/locals, with the declaration-name fallback for short calls.
func detNestedHelperCallsFrom(p *plan.Plan, fnSrc string, h *plan.FnHelper, res *detResolver, todos map[string][]string) []detHelper {
	if p == nil || fnSrc == "" {
		return nil
	}
	var out []detHelper
	used := map[string]int{}
	for _, nh := range p.FnHelpers {
		if nh.GoName == h.GoName {
			continue
		}
		sites := findDetCallSites(fnSrc, h.StartLine, nh.Name)
		if len(sites) == 0 {
			continue
		}
		site := sites[0]
		bound := bindKeptCallArgs(nh, site.args)
		res.goName = nh.GoName
		res.todoKind = "param"
		res.keepNames = keepNamesMap(nh)
		dh := detHelper{line: site.line, goName: nh.GoName, retInt: nh.Return == "int"}
		for i, pr := range nh.Params {
			raw := ""
			if i < len(bound) {
				raw = bound[i]
			}
			if raw != "" {
				dh.args = append(dh.args, res.arg(raw, pr, &dh.pre, todos))
				continue
			}
			if name := detMatchIdent(pr.Name, res.declared); name != "" {
				dh.args = append(dh.args, name)
				continue
			}
			dh.args = append(dh.args, res.unresolved(pr, pr.Name, todos))
		}
		cap := common.LowerFirst(nh.GoName) + "St"
		if n := used[cap]; n > 0 {
			cap = fmt.Sprintf("%s%d", cap, n+1)
		}
		used[cap]++
		dh.cap = cap
		out = append(out, dh)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].line < out[j].line })
	return out
}

// detStubTODOs lists the unresolved-helper TODOs for stubs the source
// references: omitted from the deterministic body by design (the package
// stub's out-pointer contract needs the LLM), visible for the upgrade.
func detStubTODOs(p *plan.Plan, src string) []string {
	if p == nil || len(p.Stubs) == 0 || src == "" {
		return nil
	}
	var out []string
	for _, st := range p.Stubs {
		if strings.Contains(src, st.Fn) {
			out = append(out, "// tuxconv:TODO unresolved helper "+st.Fn+" call omitted — LLM maps it to the package stub")
		}
	}
	sort.Strings(out)
	return out
}

// detTpTODOs lists the tpcall-site TODOs for placeholders owned by the
// tpcall units inside the condition span.
func detTpTODOs(p *plan.Plan, c *ir.Condition) []string {
	if p == nil || c == nil {
		return nil
	}
	var out []string
	for _, u := range p.Units {
		if u.Kind != plan.KindTPCall || u.TP == nil {
			continue
		}
		if u.TP.StartLine >= c.StartLine && u.TP.EndLine <= c.EndLine {
			svc := u.TP.Service
			if svc == "" {
				svc = u.Name
			}
			out = append(out, "// tuxconv:TODO tpcall "+svc+" site omitted — placeholder in tpcall_placeholders.go")
		}
	}
	sort.Strings(out)
	return out
}

// detHasTx reports whether any call takes the tx handle.
func detHasTx(ordered []*detCall) bool {
	for _, dc := range ordered {
		if dc.tx {
			return true
		}
	}
	return false
}

// detCallLine renders one store invocation (capture assignment excluded).
func detCallLine(dc *detCall) string {
	var sb strings.Builder
	sb.WriteString(dc.call.Receiver + "." + dc.call.Name + "(" + dc.call.CtxName)
	if dc.call.Tx != "" {
		sb.WriteString(", " + dc.call.Tx)
	}
	for _, a := range dc.call.Args {
		sb.WriteString(", " + a)
	}
	sb.WriteString(")")
	return sb.String()
}

// detEmitControllerEvents renders the interleaved helper + store calls in
// legacy order plus the response shaping. outerErr reports whether an err
// variable is already in scope (the controller's named return): without
// one, the first error-only call declares it; reads always capture with :=.
func detEmitControllerEvents(sb *strings.Builder, s *Service, ordered []*detCall, helpers []detHelper, adds []ir.FmlOp, respFields []templates.FieldSpec, respType string, scope *walk.Scope, tree *flow.Tree, locals map[string]detLocal) {
	type event struct {
		line int
		kind int // 0 = store, 1 = helper
		dc   *detCall
		h    *detHelper
	}
	var evs []event
	for _, dc := range ordered {
		evs = append(evs, event{line: dc.line, kind: 0, dc: dc})
	}
	for i := range helpers {
		evs = append(evs, event{line: helpers[i].line, kind: 1, h: &helpers[i]})
	}
	sort.SliceStable(evs, func(i, j int) bool {
		if evs[i].line != evs[j].line {
			return evs[i].line < evs[j].line
		}
		return evs[i].kind < evs[j].kind
	})
	errDecl := false
	for _, ev := range evs {
		if ev.kind == 1 {
			detEmitHelper(sb, ev.h)
			continue
		}
		detEmitStoreCall(sb, ev.dc, &errDecl, true)
	}
	detEmitShapingTree(sb, ordered, adds, respFields, respType, scope, tree, locals)
}

// detEmitStoreCall renders one checked store call: error-only assigns err,
// reads capture with := (reused err after the first capture).
func detEmitStoreCall(sb *strings.Builder, dc *detCall, errDecl *bool, outerErr bool) {
	call := detCallLine(dc)
	if dc.shape == "error" {
		if outerErr || *errDecl {
			sb.WriteString("err = " + call + "\n")
		} else {
			sb.WriteString("err := " + call + "\n")
			*errDecl = true
		}
		sb.WriteString("if err != nil {\n\treturn nil, err\n}\n")
		return
	}
	sb.WriteString(dc.capture + ", err := " + call + "\n")
	*errDecl = true
	sb.WriteString("if err != nil {\n\treturn nil, err\n}\n")
}

// detEmitHelper renders one same-file helper call: int-status helpers check
// -1 with a named error, void helpers are fire-and-forget.
func detEmitHelper(sb *strings.Builder, h *detHelper) {
	for _, pre := range h.pre {
		sb.WriteString(pre + "\n")
	}
	call := common.GoCtrlRecv + "." + h.goName + "(" + common.GoCtx
	for _, a := range h.args {
		call += ", " + a
	}
	call += ")"
	if !h.retInt {
		sb.WriteString(call + "\n")
		return
	}
	sb.WriteString(h.cap + " := " + call + "\n")
	sb.WriteString("if " + h.cap + " == -1 {\n\treturn nil, errors.New(\"" + h.goName + " failed\")\n}\n")
}

// detRowSources assigns each response field to the row that actually produces
// its value, once for the whole endpoint (plan P3A).
//
// The question "which read sources this field?" has exactly one answer, and it
// is not read-local. A field's FML write names a host variable, and the
// provenance index says which read produces that host. The old code asked
// every read about every field, so a field owned by read A was reported
// unmapped by reads B, C and D too — one gap per read in the endpoint, and the
// same list of names repeated under each.
//
// The returned map is field name → the read index that owns it. A field absent
// from the map is one no read in the endpoint produces: a real gap, reported
// once.
func detRowSources(adds []ir.FmlOp, respFields []templates.FieldSpec, scope *walk.Scope) map[string]int {
	owned := map[string]int{}
	if scope == nil {
		return owned
	}
	// First add wins per response name, matching the target rule the rest of
	// shaping uses.
	seen := map[string]bool{}
	for _, op := range adds {
		name := fieldFromFML(op.Field)
		if seen[name] || op.Target == "" {
			continue
		}
		seen[name] = true
		if o, ok := scope.OwnerFor(op.Target); ok {
			owned[name] = o.Read
		}
	}
	return owned
}

// detLocalPairs resolves response fields whose FML-add target is a local
// established by a helper's out-parameter (for example a helper that wrote
// sql_out_qty and the response adds FML_QTY from it).
func detLocalPairs(adds []ir.FmlOp, respFields []templates.FieldSpec, locals map[string]detLocal, owned map[string]int) []detFieldMap {
	if len(locals) == 0 {
		return nil
	}
	targetOf := map[string]string{}
	for _, op := range adds {
		name := fieldFromFML(op.Field)
		if _, seen := targetOf[name]; !seen && op.Target != "" {
			targetOf[name] = op.Target
		}
	}
	var out []detFieldMap
	for _, rf := range respFields {
		if _, hasRow := owned[rf.Name]; hasRow {
			continue
		}
		host := normHost(targetOf[rf.Name])
		loc, ok := locals[host]
		if !ok || loc.goName == "" {
			continue
		}
		expr := loc.goName
		if loc.typ != "" && loc.typ != "string" {
			expr = "fmt.Sprintf(\"%v\", " + loc.goName + ")"
		}
		out = append(out, detFieldMap{Resp: rf.Name, Expr: expr, Repeated: rf.Repeated || strings.HasPrefix(rf.Type, "[]")})
	}
	return out
}

// detUnsourcedExcept returns response fields neither a read nor a local (or
// another direct provenance pair) sources.
func detUnsourcedExcept(owned map[string]int, localPairs []detFieldMap, respFields []templates.FieldSpec, extra ...[]detFieldMap) []string {
	have := map[string]bool{}
	for _, p := range localPairs {
		have[p.Resp] = true
	}
	for _, list := range extra {
		for _, p := range list {
			have[p.Resp] = true
		}
	}
	var out []string
	for _, rf := range respFields {
		if _, ok := owned[rf.Name]; ok {
			continue
		}
		if have[rf.Name] {
			continue
		}
		out = append(out, rf.Name)
	}
	return out
}

// detMergePairs concatenates pair lists into one fresh slice (never mutating
// a caller's backing array).
func detMergePairs(lists ...[]detFieldMap) []detFieldMap {
	var out []detFieldMap
	for _, l := range lists {
		out = append(out, l...)
	}
	return out
}

// detUnsourced returns the response fields no read in the endpoint produces,
// in response order and deduplicated. These are the endpoint's genuine shaping
// gaps — a field whose value is written from a host that no read yields, so
// the renderer has nothing to emit and says so once rather than once per read.
func detUnsourced(owned map[string]int, respFields []templates.FieldSpec) []string {
	var out []string
	for _, rf := range respFields {
		if _, ok := owned[rf.Name]; !ok {
			out = append(out, rf.Name)
		}
	}
	return out
}

// detReadFeedsResponse reports whether any response field is attributed to
// this read. It is the honest form of "this read shapes something": a read
// whose only apparent pairs came from fields another read owns feeds nothing,
// and saying it "has no response-field match" is then true rather than a
// side effect of losing a cross-read guess.
func detReadFeedsResponse(dc *detCall, owned map[string]int, scope *walk.Scope) bool {
	if dc == nil {
		return false
	}
	idx, ok := scope.ReadFor(dc.capture)
	if !ok {
		return false
	}
	for _, owner := range owned {
		if owner == idx {
			return true
		}
	}
	return false
}

// detReadCouldSourceUnsourced reports whether this read's row shape carries
// the host variable of any response field the endpoint could not source.
//
// It splits the reads that feed no response field into the two cases that used
// to share one message and are not the same thing:
//
//   - FALSE — the read's row cannot produce any missing value, so keeping it
//     is the whole job. getUacUsrAccnts is the corpus instance: 22 endpoints
//     read it and every one passes getUacUsrAccnts.UrfUsrId.String into a
//     later call, so it is finished work, reported as R-RESPONSE-READ-KEPT.
//
//   - TRUE — the read's row DOES carry the host an unsourced response write
//     names, so the value exists and shaping failed to place it. That is a
//     genuine R-RESPONSE-FIELD-UNRESOLVED and must stay in the LLM seam's
//     queue.
//
// Splitting them is what makes the remaining R-RESPONSE-FIELD-UNRESOLVED count
// mean "a response value the walk could not place" rather than "a read we
// chose not to use".
func detReadCouldSourceUnsourced(dc *detCall, adds []ir.FmlOp, unsourced []string) bool {
	if dc == nil || dc.query == nil {
		return false
	}
	shape := map[string]bool{}
	for _, hv := range dc.query.RowShape {
		shape[normHost(hv)] = true
	}
	if len(shape) == 0 {
		return false
	}
	want := map[string]bool{}
	for _, name := range unsourced {
		want[name] = true
	}
	// First add wins per response name, the same rule attribution uses.
	seen := map[string]bool{}
	for _, op := range adds {
		name := fieldFromFML(op.Field)
		if seen[name] || op.Target == "" || !want[name] {
			continue
		}
		seen[name] = true
		if shape[normHost(op.Target)] {
			return true
		}
	}
	return false
}

// detEmitShaping renders the data appends: one range loop per multi-row
// read, one nil-guarded append per single-row read, the scalar guess, or
// the read-less empty append. A response field no read can source rides a
// single TODO for the endpoint.
func detEmitShaping(sb *strings.Builder, ordered []*detCall, adds []ir.FmlOp, respFields []templates.FieldSpec, respType string, scope *walk.Scope) {
	detEmitShapingTree(sb, ordered, adds, respFields, respType, scope, nil, nil)
}

// detEmitShapingTree is detEmitShaping with the entry flow tree available.
// When every read feeding the response is a co-active single-row read (the
// common multi-lookup endpoint shape), the fields are aggregated into ONE
// response object instead of one array element per read. Reads in mutually
// exclusive branches are never merged; that would fabricate a record from two
// arms that cannot co-execute.
func detEmitShapingTree(sb *strings.Builder, ordered []*detCall, adds []ir.FmlOp, respFields []templates.FieldSpec, respType string, scope *walk.Scope, tree *flow.Tree, locals map[string]detLocal, extra ...*detShapeCtx) {
	var ctx *detShapeCtx
	if len(extra) > 0 && extra[0] != nil {
		ctx = extra[0]
	}
	if ctx == nil {
		ctx = &detShapeCtx{}
	}
	if ctx.locals == nil {
		ctx.locals = locals
	}
	var rows, singles []*detCall
	var scalars []*detCall
	for _, dc := range ordered {
		switch dc.shape {
		case "rows":
			rows = append(rows, dc)
		case "single":
			singles = append(singles, dc)
		case "scalar":
			scalars = append(scalars, dc)
		}
	}
	// Endpoint-wide attribution, computed once.
	owned := detRowSources(adds, respFields, scope)
	localPairs := detLocalPairs(adds, respFields, locals, owned)
	directPairs := detDirectPairs(adds, respFields, owned, localPairs, ctx)
	allDirect := detMergePairs(localPairs, directPairs)
	unsourced := detUnsourcedExcept(owned, localPairs, respFields, directPairs)
	if len(rows) == 0 && len(singles) == 0 && len(scalars) == 0 {
		if detEmitRepeatedShaping(sb, respFields, respType, ctx, localPairs, directPairs, unsourced) {
			return
		}
		if len(allDirect) > 0 {
			sb.WriteString("data = append(data, " + detLiteral(respType, allDirect, "") + ")\n")
			if len(unsourced) > 0 {
				sb.WriteString("// tuxconv:TODO response fields without row source (zero values): " + strings.Join(unsourced, ", ") + "\n")
			}
			return
		}
		detEmitReadless(sb, ordered, respFields, respType)
		return
	}

	// Co-active single-row reads that together feed one response are
	// aggregated into one object. Only when there are no multi-row/scalar
	// reads (those keep their own loop/positional shape) and the flow tree
	// proves every pair co-active.
	if len(rows) == 0 && len(scalars) == 0 && len(singles) > 1 && tree != nil {
		if groups := detCoActiveSingleGroups(singles, owned, scope, tree); len(groups) > 0 && detGroupsCanAggregate(groups, scope) {
			detEmitAggregatedSingles(sb, groups, adds, respFields, respType, scope, owned, unsourced, ordered, localPairs, directPairs)
			return
		}
	}

	emittedAny := false
	for _, dc := range rows {
		pairs := detMergePairs(detRowPairs(dc, adds, respFields, scope, owned), localPairs, directPairs)
		detEmitRows(sb, dc.capture, respType, pairs, "row")
		emittedAny = true
	}
	for _, dc := range singles {
		pairs := detMergePairs(detRowPairs(dc, adds, respFields, scope, owned), localPairs, directPairs)
		if !detReadFeedsResponse(dc, owned, scope) {
			// No response field is attributed to this read. Two very
			// different situations wear this shape, and P3C splits them:
			// a read whose row could have carried a missing value is a
			// real gap; a read that could not is finished work.
			//
			// The test is ATTRIBUTION, not "did any pair come out". Those
			// differ exactly when a read's only pairs came from fields
			// another read owns — the cross-read reading P3A exists to
			// stop. Testing pairs would let P3A turn a silently-wrong
			// mapping into a spurious note, and it did: this is the one
			// gap the ownership rule added before the test was made
			// attribution-aware.
			if detReadCouldSourceUnsourced(dc, adds, unsourced) {
				sb.WriteString("// tuxconv:TODO response fields without row source (zero values): " +
					strings.Join(unsourced, ", ") + " — " + dc.capture + " (" + dc.rowName +
					") carries the value but shaping did not place it\n")
				sb.WriteString("_ = " + dc.capture + "\n")
				continue
			}
			sb.WriteString("// tuxconv:TODO " + ResponseReadKeptMark + ": " + dc.capture + " (" + dc.rowName +
				") feeds no response field — the walk keeps it for its own sake; LLM need not map it\n")
			sb.WriteString("_ = " + dc.capture + "\n")
			continue
		}
		if len(pairs) == 0 {
			// Attributed a field, but nothing renderable came out — this
			// read's row shape has no host column for it. The endpoint
			// unsourced note names the field; keep the capture used.
			sb.WriteString("_ = " + dc.capture + "\n")
			continue
		}
		sb.WriteString("if " + dc.capture + " != nil {\n")
		sb.WriteString("\tdata = append(data, " + detLiteral(respType, pairs, dc.capture) + ")\n")
		sb.WriteString("}\n")
		emittedAny = true
	}
	for i, dc := range scalars {
		if i == 0 && len(rows) == 0 && len(singles) == 0 && len(respFields) > 0 {
			sb.WriteString("// tuxconv:TODO scalar " + dc.capture + " mapped to " + respFields[0].Name + " by position — verify\n")
			var sp []detFieldMap
			sp = append(sp, detFieldMap{Resp: respFields[0].Name, Expr: "fmt.Sprintf(\"%d\", " + dc.capture + ")"})
			for _, pr := range directPairs {
				if pr.Resp != respFields[0].Name {
					sp = append(sp, pr)
				}
			}
			sb.WriteString("data = append(data, " + detLiteral(respType, sp, "") + ")\n")
			emittedAny = true
			continue
		}
		// Every capture must be used: a merged/multi-count slice reaches
		// several scalars, and only the first can ride the by-position
		// guess — the rest stay kept for their error checks.
		sb.WriteString("// tuxconv:TODO scalar " + dc.capture + " unused in shaping — LLM maps its branch role\n")
		sb.WriteString("_ = " + dc.capture + "\n")
	}
	if !emittedAny && len(directPairs) > 0 {
		sb.WriteString("data = append(data, " + detLiteral(respType, directPairs, "") + ")\n")
	}
	// One gap for the endpoint, naming the fields nothing in the walk
	// produces. Emitted after the appends so it reads as the summary it is.
	if len(unsourced) > 0 {
		sb.WriteString("// tuxconv:TODO response fields without row source (zero values): " + strings.Join(unsourced, ", ") + "\n")
	}
}

// detCoActiveSingleGroups partitions single-row reads into groups whose
// members are not in mutually exclusive branches. First-fit keeps the
// deterministic order (ordered/singles are already legacy order).
func detCoActiveSingleGroups(singles []*detCall, owned map[string]int, scope *walk.Scope, tree *flow.Tree) [][]*detCall {
	var groups [][]*detCall
	for _, dc := range singles {
		if !detReadFeedsResponse(dc, owned, scope) {
			continue
		}
		placed := false
		for gi := range groups {
			compatible := true
			for _, other := range groups[gi] {
				if flow.ExclusiveBranch(tree, dc.line, other.line) {
					compatible = false
					break
				}
			}
			if compatible {
				groups[gi] = append(groups[gi], dc)
				placed = true
				break
			}
		}
		if !placed {
			groups = append(groups, []*detCall{dc})
		}
	}
	return groups
}

// detGroupsCanAggregate is true when there is at least one multi-read group;
// a set of singleton groups is the old per-read emission and should stay on
// that path byte-for-byte.
func detGroupsCanAggregate(groups [][]*detCall, scope *walk.Scope) bool {
	_ = scope
	for _, g := range groups {
		if len(g) > 1 {
			return true
		}
	}
	return false
}

// detEmitAggregatedSingles emits one response object per co-active group.
// Reads that feed no response field still visit the existing kept/gap path
// before the group appends so their side-effect accounting is not lost.
func detEmitAggregatedSingles(sb *strings.Builder, groups [][]*detCall, adds []ir.FmlOp, respFields []templates.FieldSpec, respType string, scope *walk.Scope, owned map[string]int, unsourced []string, ordered []*detCall, localPairs []detFieldMap, extraDirect ...[]detFieldMap) {
	directPairs := detMergePairs(extraDirect...)
	// Non-feeding single reads keep their P3C accounting.
	for _, dc := range ordered {
		if dc.shape != "single" || detReadFeedsResponse(dc, owned, scope) {
			continue
		}
		if detReadCouldSourceUnsourced(dc, adds, unsourced) {
			sb.WriteString("// tuxconv:TODO response fields without row source (zero values): " +
				strings.Join(unsourced, ", ") + " — " + dc.capture + " (" + dc.rowName +
				") carries the value but shaping did not place it\n")
			sb.WriteString("_ = " + dc.capture + "\n")
			continue
		}
		sb.WriteString("// tuxconv:TODO " + ResponseReadKeptMark + ": " + dc.capture + " (" + dc.rowName +
			") feeds no response field — the walk keeps it for its own sake; LLM need not map it\n")
		sb.WriteString("_ = " + dc.capture + "\n")
	}
	respIdx := 0
	for _, group := range groups {
		if len(group) == 0 {
			continue
		}
		if len(group) == 1 {
			dc := group[0]
			pairs := detMergePairs(detRowPairs(dc, adds, respFields, scope, owned), localPairs, directPairs)
			if len(pairs) == 0 {
				sb.WriteString("_ = " + dc.capture + "\n")
				continue
			}
			sb.WriteString("if " + dc.capture + " != nil {\n")
			sb.WriteString("\tdata = append(data, " + detLiteral(respType, pairs, dc.capture) + ")\n")
			sb.WriteString("}\n")
			continue
		}
		respIdx++
		name := "resp"
		if respIdx > 1 {
			name = fmt.Sprintf("resp%d", respIdx)
		}
		sb.WriteString(name + " := &models." + respType + "{}\n")
		for _, pr := range detMergePairs(localPairs, directPairs) {
			sb.WriteString(name + "." + pr.Resp + " = " + pr.Expr + "\n")
		}
		for _, dc := range group {
			pairs := detRowPairs(dc, adds, respFields, scope, owned)
			if len(pairs) == 0 {
				sb.WriteString("_ = " + dc.capture + "\n")
				continue
			}
			sb.WriteString("if " + dc.capture + " != nil {\n")
			for _, pr := range pairs {
				sb.WriteString("\t" + name + "." + pr.Resp + " = " + dc.capture + "." + pr.Row + ".String\n")
			}
			sb.WriteString("}\n")
		}
		sb.WriteString("data = append(data, " + name + ")\n")
	}
	if len(unsourced) > 0 {
		sb.WriteString("// tuxconv:TODO response fields without row source (zero values): " + strings.Join(unsourced, ", ") + "\n")
	}
}

// detRowPairs maps the response fields THIS read sources onto its row fields:
// FML-add target → row field via the provenance index, substring fallback,
// deterministic response order.
//
// It returns only pairs this read can actually render — a field owned by
// another read is not this read's to emit, and is not this read's gap either.
// The endpoint-level gap is detUnsourced's, reported once by the caller.
func detRowPairs(dc *detCall, adds []ir.FmlOp, respFields []templates.FieldSpec, scope *walk.Scope, owned map[string]int) []detFieldMap {
	byHost := map[string]string{}
	if dc != nil {
		byHost = dc.rowByHost
	}
	idx, _ := scope.ReadFor(dc.capture)
	targetOf := map[string]string{} // response Go name → FML-add target
	for _, op := range adds {
		name := fieldFromFML(op.Field)
		if _, ok := targetOf[name]; !ok && op.Target != "" {
			targetOf[name] = op.Target
		}
	}
	var pairs []detFieldMap
	for _, rf := range respFields {
		// Attributed elsewhere: not this read's field.
		if owner, ok := owned[rf.Name]; ok && owner != idx {
			continue
		}
		rowField := ""
		if t, ok := targetOf[rf.Name]; ok {
			rowField = byHost[normHost(t)]
		}
		if rowField == "" && dc != nil {
			// No authoritative host match. The substring fallback is the
			// only signal left, and it is a guess — but it is the same
			// guess the renderer always made, and removing it here would
			// turn working field maps into gaps. What P3A removes is the
			// fallback's reach ACROSS reads: a field already attributed to
			// another read never reaches this line.
			rowField = detFuzzyRowField(dc.rowFields, rf.Name)
		}
		if rowField == "" {
			continue
		}
		pairs = append(pairs, detFieldMap{Resp: rf.Name, Row: rowField, Repeated: rf.Repeated || strings.HasPrefix(rf.Type, "[]")})
	}
	return pairs
}

// detLiteral renders one `&models.Resp{...}` literal: mapped row fields
// read through .String, the receiver selecting row vs single captures.
// detEmitRows renders one multi-row read's range clause and its per-row
// append. `recv` names the loop variable (always "row" at the call site).
//
// The variable is bound only when something reads it. detLiteral emits
// `recv.Field.String` once per pair and, with no pairs, nothing at all — so
// binding `row` unconditionally rendered
//
//	for _, row := range rows {
//		data = append(data, &models.XResponse{})
//	}
//
// and Go rejected it: "declared and not used: row". An unused import or
// parameter is legal; an unused local is not, so the whole controller file
// failed to compile on any multi-row read whose response fields could not be
// attributed to it.
//
// With no pairs the range carries nothing this body needs, so it drops the
// variables entirely rather than substituting `_`. `for _, _ :=` is not the
// escape: a short variable declaration needs at least one new non-blank name,
// so that form is itself a compile error.
func detEmitRows(sb *strings.Builder, capture, respType string, pairs []detFieldMap, recv string) {
	usesRow := false
	for _, pr := range pairs {
		if pr.Expr == "" || (recv != "" && strings.Contains(pr.Expr, recv+".")) || strings.Contains(pr.Expr, "row.") {
			usesRow = true
			break
		}
	}
	clause := "for range " + capture
	if usesRow && recv != "_" {
		clause = "for _, " + recv + " := range " + capture
	}
	sb.WriteString(clause + " {\n")
	sb.WriteString("\tdata = append(data, " + detLiteral(respType, pairs, recv) + ")\n")
	sb.WriteString("}\n")
}

func detLiteral(respType string, pairs []detFieldMap, recv string) string {
	var sb strings.Builder
	sb.WriteString("&models." + respType + "{")
	for i, pr := range pairs {
		if i > 0 {
			sb.WriteString(", ")
		}
		val := pr.Expr
		if val == "" {
			val = recv + "." + pr.Row + ".String"
		}
		if pr.Repeated {
			val = "[]string{" + val + "}"
		}
		sb.WriteString(pr.Resp + ": " + val)
	}
	sb.WriteString("}")
	return sb.String()
}

// detEmitReadless renders the read-less append: every response field is a
// zero value with a TODO (no row source exists to map from).
func detEmitReadless(sb *strings.Builder, ordered []*detCall, respFields []templates.FieldSpec, respType string) {
	_ = ordered
	if len(respFields) == 0 {
		return
	}
	sb.WriteString("// tuxconv:TODO no row source — response fields are zero values; LLM shapes them\n")
	sb.WriteString("data = append(data, &models." + respType + "{})\n")
}

// detClosureLine maps one method-body line into the tx-closure form:
// method two-value returns collapse to the error (data rides the outer
// named return), bare returns carry err.
func detClosureLine(line string) string {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "return") {
		return line
	}
	indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
	rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "return"))
	if rest == "" {
		return indent + "return err"
	}
	if i := strings.LastIndex(rest, ","); i >= 0 {
		return indent + "return " + strings.TrimSpace(rest[i+1:])
	}
	return line
}

// outParams lists the pointer (out) params of a fn helper.
func outParams(params []plan.FnParam) []plan.FnParam {
	var out []plan.FnParam
	for _, pr := range params {
		if strings.HasPrefix(strings.TrimSpace(pr.Type), "*") {
			out = append(out, pr)
		}
	}
	return out
}

// detEmitFnEvents renders a fn helper's store + nested-helper calls with
// the legacy int-status contract: store errors zero the out-params and
// return -1, row results stay visible via the blank identifier. Inside a tx
// closure (inClosure) failure returns carry err (the closure returns error
// only); tails are mapped by detClosureLineFn.
func detEmitFnEvents(sb *strings.Builder, ordered []*detCall, nested []detHelper, outs []plan.FnParam, voidRet, inClosure bool) {
	type event struct {
		line int
		kind int
		dc   *detCall
		h    *detHelper
	}
	var evs []event
	for _, dc := range ordered {
		evs = append(evs, event{line: dc.line, kind: 0, dc: dc})
	}
	for i := range nested {
		evs = append(evs, event{line: nested[i].line, kind: 1, h: &nested[i]})
	}
	sort.SliceStable(evs, func(i, j int) bool {
		if evs[i].line != evs[j].line {
			return evs[i].line < evs[j].line
		}
		return evs[i].kind < evs[j].kind
	})
	errDecl := false
	for _, ev := range evs {
		if ev.kind == 1 {
			detEmitFnHelper(sb, ev.h, outs, voidRet, inClosure)
			continue
		}
		detEmitFnStoreCall(sb, ev.dc, outs, voidRet, inClosure, &errDecl, false)
	}
}

// detEmitFnStoreCall renders one checked store call under the int-status
// contract (no named err in scope — the first error-only call declares it).
func detEmitFnStoreCall(sb *strings.Builder, dc *detCall, outs []plan.FnParam, voidRet, inClosure bool, errDecl *bool, capturePredeclared bool) {
	ret := "int"
	if voidRet {
		ret = ""
	}
	detEmitFnStoreCallRet(sb, dc, outs, ret, inClosure, errDecl, capturePredeclared)
}

func detEmitFnStoreCallRet(sb *strings.Builder, dc *detCall, outs []plan.FnParam, returnType string, inClosure bool, errDecl *bool, capturePredeclared bool) {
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
		*errDecl = true
		sb.WriteString("if err != nil {\n")
		sb.WriteString(detZeroOuts(outs, "\t"))
		sb.WriteString(detFnErrReturnRet(returnType, inClosure, "\t") + "\n}")
		return
	}
	if dc.shape == "error" {
		if *errDecl {
			sb.WriteString("err = " + call + "\n")
		} else {
			sb.WriteString("err := " + call + "\n")
			*errDecl = true
		}
		sb.WriteString("if err != nil {\n")
		sb.WriteString(detZeroOuts(outs, "\t"))
		sb.WriteString(detFnErrReturnRet(returnType, inClosure, "\t") + "\n}")
		return
	}
	if capturePredeclared {
		sb.WriteString(dc.capture + ", err = " + call + "\n")
	} else {
		sb.WriteString(dc.capture + ", err := " + call + "\n")
	}
	*errDecl = true
	sb.WriteString("if err != nil {\n")
	sb.WriteString(detZeroOuts(outs, "\t"))
	sb.WriteString(detFnErrReturnRet(returnType, inClosure, "\t") + "\n}")
	if dc.shape == "rows" || dc.shape == "single" || dc.shape == "scalar" {
		// Both newlines. The leading one separates this from the error
		// check above; the trailing one is what keeps the NEXT statement
		// off this line. Without it a store call followed by anything else
		// fused into `_ = capcapturename := ...`, which does not parse —
		// and because a rejected helper is dropped rather than emitted,
		// that surfaced as the whole method missing from fns.go while the
		// caller still called it. It only ever bit when the store call was
		// NOT the last statement, which is why a single-call helper looked
		// fine.
		sb.WriteString("\n_ = " + dc.capture + "\n")
	}
}

// detEmitFnHelper renders one nested helper call under the int-status
// contract.
func detEmitFnHelper(sb *strings.Builder, h *detHelper, outs []plan.FnParam, voidRet, inClosure bool) {
	ret := "int"
	if voidRet {
		ret = ""
	}
	detEmitFnHelperRet(sb, h, outs, ret, inClosure)
}

func detEmitFnHelperRet(sb *strings.Builder, h *detHelper, outs []plan.FnParam, returnType string, inClosure bool) {
	for _, pre := range h.pre {
		sb.WriteString(pre + "\n")
	}
	call := common.GoCtrlRecv + "." + h.goName + "(" + common.GoCtx
	for _, a := range h.args {
		call += ", " + a
	}
	call += ")"
	if !h.retInt {
		sb.WriteString(call + "\n")
		return
	}
	sb.WriteString(h.cap + " := " + call + "\n")
	sb.WriteString("if " + h.cap + " == -1 {\n")
	sb.WriteString(detZeroOuts(outs, "\t"))
	sb.WriteString(detFnErrReturnRet(returnType, inClosure, "\t") + "\n}")
}

// detZeroOuts renders the out-param zeroing block (nil-guarded).
func detZeroOuts(outs []plan.FnParam, indent string) string {
	var sb strings.Builder
	for _, o := range outs {
		elem := strings.TrimSpace(strings.TrimPrefix(o.Type, "*"))
		sb.WriteString(indent + "if " + o.Name + " != nil {\n")
		sb.WriteString(indent + "\t*" + o.Name + " = " + detZero(elem) + "\n")
		sb.WriteString(indent + "}\n")
	}
	return sb.String()
}

// detFnErrReturn renders the failure return for the int-status contract:
// -1 (bare return for void), or the closure's err inside tx.
func detFnErrReturn(voidRet, inClosure bool, indent string) string {
	ret := ""
	if !voidRet {
		ret = "int"
	}
	return detFnErrReturnRet(ret, inClosure, indent)
}

func detFnErrReturnRet(returnType string, inClosure bool, indent string) string {
	if inClosure {
		return indent + "return err"
	}
	ret := strings.TrimSpace(returnType)
	if ret == "" {
		return indent + "return"
	}
	if ret == "int" {
		return indent + "return -1"
	}
	return indent + "return " + detZero(ret)
}

// detFnTail renders the success tail for the int-status contract: the
// legacy success value read off the fn source (0 when undecidable).
func detFnTail(fnSrc string, h *plan.FnHelper) string {
	ret := strings.TrimSpace(h.Return)
	if ret == "" {
		return "return"
	}
	if ret != "int" {
		return "return " + detZero(ret)
	}
	return "return " + detFnSuccessRet(fnSrc)
}

// detFnSuccessRet reads the legacy success value off the fn source: the
// single distinct non-(-1) integer return literal, else 0. Callers compare
// `== -1` for failure (the corpus convention), so the exact success value
// is advisory — but carrying it keeps status checks byte-faithful.
func detFnSuccessRet(fnSrc string) string {
	seen := map[string]bool{}
	var vals []string
	for _, line := range strings.Split(fnSrc, "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "return") {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(t, "return"))
		rest = strings.TrimSpace(strings.TrimSuffix(rest, ";"))
		// C writes the literal either bare or parenthesised, and this
		// corpus uses both: `return 1;` in fn_sample_helper,
		// `return(1);` in both tpcall helpers. Without this the
		// parenthesised form fails the digit check below, contributes no
		// value, and the function silently falls back to 0 — a status the
		// legacy code never returns.
		rest = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(rest, "("), ")"))
		rest = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(rest, "("), ")"))
		if rest == "" || rest == "-1" {
			continue
		}
		v := strings.TrimSpace(rest)
		if strings.HasPrefix(v, "-") {
			continue // only the -1 failure literal is negative
		}
		ok := v != ""
		for _, r := range v {
			if r < '0' || r > '9' {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		if !seen[v] {
			seen[v] = true
			vals = append(vals, v)
		}
	}
	if len(vals) == 1 {
		return vals[0]
	}
	return "0"
}

// detFnErrTail renders the post-wrapper failure tail.
func detFnErrTail(h *plan.FnHelper) string {
	ret := strings.TrimSpace(h.Return)
	if ret == "" {
		return "\treturn"
	}
	fail := "return -1"
	if ret != "int" {
		fail = "return " + detZero(ret)
	}
	if outs := detZeroOuts(outParams(h.Params), "\t"); outs != "" {
		return outs + "\t" + fail
	}
	return "\t" + fail
}

// detClosureLineFn maps one fn-helper body line into the tx-closure form
// (the closure returns error only): failure returns carry err, every other
// single-value return is success (nil), bare void returns are nil.
func detClosureLineFn(line string) string {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "return") {
		return line
	}
	indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
	rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "return"))
	switch rest {
	case "", "0":
		return indent + "return nil"
	case "-1":
		return indent + "return err"
	case "err", "nil":
		return line
	}
	if i := strings.LastIndex(rest, ","); i >= 0 {
		return indent + "return " + strings.TrimSpace(rest[i+1:])
	}
	// Any other single value (e.g. the legacy success literal) is the
	// success path inside the closure.
	return indent + "return nil"
}

// detFuzzyRowField falls back to a substring match between response and row
// names (alias-shaped rows where the host var left no trace) — mirrors the
// prompt's responseShaping fallback.
func detFuzzyRowField(fields []templates.FieldSpec, resp string) string {
	rl := strings.ToLower(resp)
	for _, f := range fields {
		fl := strings.ToLower(f.Name)
		if strings.Contains(fl, rl) || strings.Contains(rl, fl) {
			return f.Name
		}
	}
	return ""
}

// detFieldByFML indexes DTO fields by their raw FML JSON tag.
func detFieldByFML(fields []templates.FieldSpec) map[string]templates.FieldSpec {
	out := map[string]templates.FieldSpec{}
	for _, f := range fields {
		if f.JSONTag != "" {
			out[f.JSONTag] = f
		}
	}
	return out
}

// detEmitRepeatedShaping emits a deterministic loop-based shaping path for a
// repeated FML response field: a matching repeated request field is copied in
// an explicit loop (for _, v := range request.Field), and an unmatched
// repeated field still gets the occurrence iteration scaffold with a TODO so
// the upgrade seam sees where values come from.
func detEmitRepeatedShaping(sb *strings.Builder, respFields []templates.FieldSpec, respType string, ctx *detShapeCtx, localPairs, directPairs []detFieldMap, unsourced []string) bool {
	var repeated []templates.FieldSpec
	for _, rf := range respFields {
		if rf.Repeated || strings.HasPrefix(rf.Type, "[]string") {
			repeated = append(repeated, rf)
		}
	}
	if len(repeated) == 0 {
		return false
	}
	sb.WriteString("resp := &models." + respType + "{}\n")
	for _, pr := range detMergePairs(localPairs, directPairs) {
		if pr.Expr != "" {
			sb.WriteString("resp." + pr.Resp + " = " + pr.Expr + "\n")
		}
	}
	for _, rf := range repeated {
		var req *templates.FieldSpec
		if ctx != nil {
			if r, ok := ctx.reqFields[rf.JSONTag]; ok && (r.Repeated || strings.HasPrefix(r.Type, "[]string")) {
				req = &r
			}
		}
		if req != nil {
			sb.WriteString("for _, v := range request." + req.Name + " {\n")
			sb.WriteString("\tresp." + rf.Name + " = append(resp." + rf.Name + ", v)\n")
			sb.WriteString("}\n")
			continue
		}
		// Never guess an unrelated repeated request field by sorted order:
		// an unmatched repeated response field is an explicit gap.
		sb.WriteString("// tuxconv:TODO repeated response field " + rf.JSONTag + ": occurrence loop values unresolved — LLM maps them\n")
	}
	sb.WriteString("data = append(data, resp)\n")
	if len(unsourced) > 0 {
		sb.WriteString("// tuxconv:TODO response fields without row source (zero values): " + strings.Join(unsourced, ", ") + "\n")
	}
	return true
}
