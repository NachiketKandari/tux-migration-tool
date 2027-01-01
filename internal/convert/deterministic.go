package convert

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strings"

	"tux-migration-tool/internal/budget"
	"tux-migration-tool/internal/common"
	"tux-migration-tool/internal/gen"
	"tux-migration-tool/internal/goast"
	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/plan"
	"tux-migration-tool/internal/telemetry"
	"tux-migration-tool/internal/validate"
)

// Deterministic no-llm bodies (gen.DeterministicControllerBody /
// DeterministicFnHelperBody) land through the same append/validate/ledger
// path as LLM output, minus the seam: the body is synthesized, gated with
// the parse-level subset of the seam gates, and recorded as skipped (an
// LLM-enabled resume upgrades exactly these marker-carrying methods).

// detBodyError is a typed gate failure for a deterministic body so the
// placeholder path can assign the right reason code (R-DET-GATE-FAILED rather
// than R-NO-STORE-CALLS).
type detBodyError struct {
	Unit   string
	Helper bool
	Errors []string
}

func (e *detBodyError) Error() string {
	if e.Helper {
		return fmt.Sprintf("convert: deterministic helper %s failed its gates: %s", e.Unit, strings.Join(e.Errors, "; "))
	}
	return fmt.Sprintf("convert: deterministic body for %s failed its gates: %s", e.Unit, strings.Join(e.Errors, "; "))
}

// detNoStoreError marks a genuinely empty helper body (kept for the
// R-NO-STORE-CALLS placeholder reason).
type detNoStoreError struct{ Unit string }

func (e *detNoStoreError) Error() string {
	return fmt.Sprintf("convert: deterministic helper %s rendered no store calls", e.Unit)
}

// deterministicController renders and gates one endpoint's deterministic
// body. Any error yields a deterministic placeholder gap; the pipeline
// accounts it (ledger placeholder status + GateFailures) and fails closed
// unless the operator opted into --allow-incomplete.
func deterministicController(ctx context.Context, opts Options, svc *gen.Service, unitName string) (string, error) {
	res, err := svc.DeterministicControllerRender(unitName, opts.Plan)
	if err != nil {
		return "", err
	}
	c := svc.ConditionOf(unitName)
	if c == nil {
		return "", fmt.Errorf("convert: no condition for endpoint %s", unitName)
	}
	_, calls, err := svc.BranchCalls(c, opts.Plan)
	if err != nil {
		return "", err
	}
	if errs := detControllerGates(opts, res, c, calls); len(errs) > 0 {
		telemetry.Log(ctx).Warn("deterministic controller failed its gates — emitting placeholder",
			"unit", unitName, "errors", strings.Join(errs, "; "))
		return "", &detBodyError{Unit: unitName, Errors: errs}
	}
	return res.Body, nil
}

// detControllerGates runs the parse-level subset of the seam gates over a
// deterministic body: parse/shape, emitted call/helper contract, omitted-call
// accounting, partition cross-check, tuxedo, emitted-only tx contract, and the
// empty-if transparency gate. The LLM seam gates remain untouched.
func detControllerGates(opts Options, res *gen.DeterministicRender, c *ir.Condition, calls map[string]budget.DBCall) []string {
	var errs []string
	body := ""
	if res != nil {
		body = res.Body
	}
	errs = append(errs, validateBody(opts, body)...)
	if res == nil {
		return append(errs, "accounting contract: deterministic render returned no contract")
	}
	receiver := receiverOf(opts)
	errs = append(errs, detEmittedContractErrs(body, res, receiver)...)
	errs = append(errs, detOmittedAccountingErrs(body, res.OmittedCalls, res.OmittedHelpers)...)
	errs = append(errs, detPartitionErrs(res, calls)...)
	errs = append(errs, controllerTuxedoErrs(body)...)
	emittedCalls := detEmittedCallsMap(calls, res.EmittedCalls)
	errs = append(errs, txGateErrs(body, emittedCalls)...)
	errs = append(errs, txCallsInsideExecTransaction(body, res.EmittedCalls, receiver)...)
	errs = append(errs, emptyIfErrs(body)...)
	return errs
}

// detEmittedContractErrs requires every emitted store call and helper to
// appear in the rendered body.
func detEmittedContractErrs(body string, res *gen.DeterministicRender, receiver string) []string {
	var errs []string
	for _, r := range res.EmittedCalls {
		spell := detCallSpelling(r, receiver)
		if !strings.Contains(body, spell+"(") {
			errs = append(errs, "orchestration contract: "+spell+" missing from the deterministic body")
		}
	}
	for _, h := range res.EmittedHelpers {
		want := common.GoCtrlRecv + "." + h.GoName
		if !strings.Contains(body, want+"(") {
			errs = append(errs, "orchestration contract: "+want+" missing from the deterministic body")
		}
	}
	return errs
}

func detCallSpelling(r gen.DetCallRef, receiver string) string {
	recv := r.Receiver
	if recv == "" {
		recv = strings.TrimSuffix(receiver, ".")
	}
	if recv == "" {
		return r.Name
	}
	return recv + "." + r.Name
}

// detOmittedAccountingErrs requires a reason-coded TODO naming every omitted
// planned call/helper.
func detOmittedAccountingErrs(body string, omittedCalls, omittedHelpers []gen.DetOmitted) []string {
	var errs []string
	all := make([]gen.DetOmitted, 0, len(omittedCalls)+len(omittedHelpers))
	all = append(all, omittedCalls...)
	all = append(all, omittedHelpers...)
	for _, o := range all {
		if detOmittedAccounted(body, o) {
			continue
		}
		errs = append(errs, "orchestration contract: "+o.Name+" was planned but omitted without a reason-coded TODO")
	}
	return errs
}

func detOmittedAccounted(body string, o gen.DetOmitted) bool {
	for _, line := range strings.Split(body, "\n") {
		if !strings.Contains(line, "tuxconv:TODO") || !strings.Contains(line, gen.CallNotRenderedMark) {
			continue
		}
		if o.Kind == "helper" {
			if strings.Contains(line, "helper "+o.Name+" at line") {
				return true
			}
			continue
		}
		if strings.Contains(line, "store call "+o.Name+" at line") {
			return true
		}
	}
	return false
}

// detPartitionErrs proves the renderer accounted for every planned store call
// and helper exactly once across emitted+omitted.
func detPartitionErrs(res *gen.DeterministicRender, calls map[string]budget.DBCall) []string {
	var errs []string
	planned := map[string]bool{}
	for qid := range calls {
		planned[qid] = true
	}
	covered := map[string]int{}
	for _, r := range res.EmittedCalls {
		covered[r.QueryID]++
	}
	for _, o := range res.OmittedCalls {
		covered[o.QueryID]++
	}
	if len(covered) != len(planned) {
		errs = append(errs, fmt.Sprintf("accounting contract: deterministic render covered %d store calls but the branch plans %d", len(covered), len(planned)))
	}
	for qid := range planned {
		if covered[qid] != 1 {
			errs = append(errs, fmt.Sprintf("accounting contract: planned store call %q appears %d times across emitted+omitted (want exactly 1)", qid, covered[qid]))
		}
	}
	for qid := range covered {
		if !planned[qid] {
			errs = append(errs, fmt.Sprintf("accounting contract: rendered store call %q is not in the planned branch calls", qid))
		}
	}
	if len(res.EmittedCalls)+len(res.OmittedCalls) != len(res.PlannedCalls) {
		errs = append(errs, fmt.Sprintf("accounting contract: emitted(%d)+omitted(%d) != planned(%d) store calls", len(res.EmittedCalls), len(res.OmittedCalls), len(res.PlannedCalls)))
	}
	plannedH := map[string]int{}
	for _, h := range res.PlannedHelpers {
		plannedH[h.GoName]++
	}
	coveredH := map[string]int{}
	for _, h := range res.EmittedHelpers {
		coveredH[h.GoName]++
	}
	for _, h := range res.OmittedHelpers {
		coveredH[h.Name]++
	}
	if len(res.EmittedHelpers)+len(res.OmittedHelpers) != len(res.PlannedHelpers) {
		errs = append(errs, fmt.Sprintf("accounting contract: emitted(%d)+omitted(%d) != planned(%d) helpers", len(res.EmittedHelpers), len(res.OmittedHelpers), len(res.PlannedHelpers)))
	}
	for name, want := range plannedH {
		if coveredH[name] != want {
			errs = append(errs, fmt.Sprintf("accounting contract: planned helper %q accounted %d times (want %d)", name, coveredH[name], want))
		}
	}
	for name := range coveredH {
		if plannedH[name] == 0 {
			errs = append(errs, fmt.Sprintf("accounting contract: rendered helper %q is not in the planned helpers", name))
		}
	}
	return errs
}

// detEmittedCallsMap filters the branch call map down to calls the renderer
// actually emitted.
func detEmittedCallsMap(calls map[string]budget.DBCall, emitted []gen.DetCallRef) map[string]budget.DBCall {
	out := map[string]budget.DBCall{}
	put := func(qid string, c budget.DBCall, r gen.DetCallRef) {
		// The deterministic renderer resolves tx-span membership for reads
		// too; carry that proof onto the gate's call view so the transaction
		// contract gates see every tx-variant call, not only DML plan votes.
		if r.Tx != "" {
			c.Tx = r.Tx
		}
		out[qid] = c
	}
	for _, r := range emitted {
		if c, ok := calls[r.QueryID]; ok {
			put(r.QueryID, c, r)
			continue
		}
		for qid, c := range calls {
			if c.Name == r.Name {
				put(qid, c, r)
				break
			}
		}
	}
	return out
}

// txCallsInsideExecTransaction verifies each emitted tx-variant call occurs
// inside an ExecTransaction FuncLit (not before/after the closure).
func txCallsInsideExecTransaction(body string, emitted []gen.DetCallRef, receiver string) []string {
	_, block, _, ok := parseBodyWrapped(body)
	if !ok {
		return nil
	}
	var lits []*ast.FuncLit
	ast.Inspect(block, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "ExecTransaction" {
			return true
		}
		for _, a := range call.Args {
			if fl, ok := a.(*ast.FuncLit); ok {
				lits = append(lits, fl)
			}
		}
		return true
	})
	if len(lits) == 0 {
		return nil // txGateErrs reports the missing wrapper
	}
	var errs []string
	for _, r := range emitted {
		if r.Tx == "" {
			continue
		}
		recv := strings.TrimSuffix(r.Receiver, ".")
		if recv == "" {
			recv = strings.TrimSuffix(receiver, ".")
		}
		found := false
		for _, fl := range lits {
			ast.Inspect(fl.Body, func(n ast.Node) bool {
				if found {
					return false
				}
				ce, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := ce.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != r.Name || selectorBase(sel.X) != recv {
					return true
				}
				for _, a := range ce.Args {
					if id, ok := a.(*ast.Ident); ok && id.Name == r.Tx {
						found = true
						return false
					}
				}
				return true
			})
		}
		if !found {
			errs = append(errs, fmt.Sprintf("transaction contract: %s must be called inside the ExecTransaction closure with the tx handle: %s.%s(%s, %s, ...)", r.Name, r.Receiver, r.Name, r.CtxName, r.Tx))
		}
	}
	return errs
}

// deterministicFnHelper renders and gates one fn helper's deterministic
// method. Any error degrades to the legacy skip.
func deterministicFnHelper(ctx context.Context, opts Options, svc *gen.Service, goName string) (string, error) {
	res, err := svc.DeterministicFnHelperRender(goName, opts.Plan)
	if err != nil {
		return "", err
	}
	h, ok := fnHelperOf(opts.Plan, goName)
	if !ok {
		return "", fmt.Errorf("convert: no fn record for helper %s", goName)
	}
	calls, err := svc.StoreCallsFor(detHelperQueryIDs(opts.Plan, goName), opts.Plan)
	if err != nil {
		return "", err
	}
	structName := common.LowerFirst(svc.Mapping.Service) + "Controller"
	if errs := detFnHelperGate(res, h, structName, calls, receiverOf(opts), stubNames(opts)); len(errs) > 0 {
		telemetry.Log(ctx).Warn("deterministic fn helper failed its gates — emitting placeholder",
			"unit", goName, "errors", strings.Join(errs, "; "))
		return "", &detBodyError{Unit: goName, Helper: true, Errors: errs}
	}
	return res.Body, nil
}

// detFnHelperGate is the deterministic fn-helper gate: the same signature,
// declaration and parse contract as the LLM seam, emitted-only call contract,
// omitted accounting, partition check, emitted-only tx contract, and
// undeclared/unused identifier checks. fnHelperGate remains the LLM gate.
func detFnHelperGate(res *gen.DeterministicRender, h plan.FnHelper, structName string, calls map[string]budget.DBCall, receiver string, allow map[string]bool) []string {
	var errs []string
	body := ""
	if res != nil {
		body = res.Body
	}
	sig := "func (" + common.GoCtrlRecv + " *" + structName + ") " + h.GoName + "("
	if !strings.Contains(body, sig) {
		errs = append(errs, "the method must be declared with the fixed receiver and name: "+sig+"...) — emit one complete Go method, nothing else")
	} else if want := fnHelperDecl(h, structName); h.Fixed && (len(h.Params) > 0 || h.Return != "") {
		if got, ok := parsedFnSignature(body); ok && got != normalizeSignature(want) {
			errs = append(errs, "signature contract: the method must be declared exactly as "+want+" — callers are generated against this parameter list")
		}
	}
	if _, ferr := goast.Emit("convert: fn helper", "package controller\n\n"+body); ferr != nil {
		errs = append(errs, validate.TrimGoErrors(ferr.Error())...)
	}
	if res == nil {
		return append(errs, "accounting contract: deterministic render returned no contract")
	}
	errs = append(errs, detEmittedContractErrs(body, res, receiver)...)
	errs = append(errs, detOmittedAccountingErrs(body, res.OmittedCalls, res.OmittedHelpers)...)
	errs = append(errs, detPartitionErrs(res, calls)...)
	emittedCalls := detEmittedCallsMap(calls, res.EmittedCalls)
	errs = append(errs, txGateErrs(body, emittedCalls)...)
	errs = append(errs, txCallsInsideExecTransaction(body, res.EmittedCalls, receiver)...)
	errs = append(errs, undeclaredIdentErrsFunc(body, allow)...)
	errs = append(errs, unusedLocalErrsFunc(body)...)
	return errs
}

// detHelperQueryIDs returns the plan unit's query IDs for a fn helper.
func detHelperQueryIDs(p *plan.Plan, goName string) []string {
	for _, u := range p.Units {
		if u.Kind == plan.KindFnHelper && u.Name == goName {
			return u.QueryIDs
		}
	}
	return nil
}

// detControllerState reports whether the controller file carries a live
// method for the unit and whether that method is a deterministic no-llm
// body (the LLM-upgrade signal).
func detControllerState(path, name string) (landed, deterministic bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, false
	}
	src := string(data)
	return hasLiveMethod(src, name), gen.IsDeterministicControllerMethod(src, name)
}

// detControllerLanded reports whether the controller file's live method
// for the unit is deterministic.
func detControllerLanded(path, name string) bool {
	_, det := detControllerState(path, name)
	return det
}

// detFnHelperState is the fn-helper counterpart of detControllerState.
func detFnHelperState(path, name string) (landed, deterministic bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, false
	}
	src := string(data)
	return hasLiveMethod(src, name), gen.IsDeterministicFnHelper(src, name)
}

// detFnHelperLanded reports whether the fn file's live method for the
// helper is deterministic.
func detFnHelperLanded(path, name string) bool {
	_, det := detFnHelperState(path, name)
	return det
}

// stripMethodByName removes the live method named name from a Go source
// file (offsets from the parse tree — no brace counting). It lets an
// LLM-accepted body replace a deterministic placeholder instead of stacking
// a duplicate; formatting is normalized downstream by goast.Emit.
func stripMethodByName(src, name string) (string, bool) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "ctrl.go", src, parser.SkipObjectResolution)
	if err != nil {
		return src, false
	}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Recv == nil || fd.Name.Name != name {
			continue
		}
		start := fset.Position(fd.Pos()).Offset
		end := fset.Position(fd.End()).Offset
		if start < 0 || end > len(src) || start >= end {
			return src, false
		}
		rest := strings.TrimLeft(src[end:], "\n")
		head := strings.TrimRight(src[:start], " \t")
		return head + rest, true
	}
	return src, false
}

// detRequiredStoreCalls lists the `recv.Name(` spellings every store call
// contributes (deterministic order).
func detRequiredStoreCalls(calls map[string]budget.DBCall, receiver string) []string {
	var names []string
	seen := map[string]bool{}
	for _, call := range calls {
		recv := call.Receiver
		if recv == "" {
			recv = strings.TrimSuffix(receiver, ".")
		}
		want := recv + "." + call.Name + "("
		if !seen[want] {
			seen[want] = true
			names = append(names, want)
		}
	}
	sort.Strings(names)
	return names
}

// detRequiredHelpers lists the `s.GoName(` spellings the branch's
// same-file helper calls contribute: plan helpers whose legacy name the
// branch source calls.
func detRequiredHelpers(opts Options, c *ir.Condition) []string {
	if opts.Plan == nil || c == nil {
		return nil
	}
	src := branchSource(opts.Source, c.StartLine, c.EndLine)
	var out []string
	seen := map[string]bool{}
	for _, h := range opts.Plan.FnHelpers {
		if !strings.Contains(src, h.Name+"(") {
			continue
		}
		want := common.GoCtrlRecv + "." + h.GoName + "("
		if !seen[want] {
			seen[want] = true
			out = append(out, want)
		}
	}
	sort.Strings(out)
	return out
}

// detSynthView renders the synthetic view the fn-helper required-call gate
// consumes: one call line per resolved store call (the gate extracts the
// same required set the synthesizer emitted).
func detSynthView(calls map[string]budget.DBCall) string {
	lines := make([]string, 0, len(calls))
	for _, call := range calls {
		lines = append(lines, call.Line())
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// detMethodSource extracts the live method named name from a gofmt-emitted
// Go source file ("" when absent). Line-anchored like hasLiveMethod —
// commented rejected placeholders never match — and it degrades to "" on
// hand-edited (non-gofmt) files rather than guessing boundaries.
func detMethodSource(src, name string) string {
	lines := strings.Split(src, "\n")
	start := -1
	for i, ln := range lines {
		if !strings.HasPrefix(ln, "func (") {
			continue
		}
		if !strings.Contains(ln, ") "+name+"(") {
			continue
		}
		start = i
		break
	}
	if start < 0 {
		return ""
	}
	end := -1
	for i := start + 1; i < len(lines); i++ {
		if lines[i] == "}" {
			end = i
			break
		}
	}
	if end < 0 {
		return ""
	}
	return strings.Join(lines[start:end+1], "\n")
}

// detSkeletonBody reduces a landed deterministic method to the bare
// statements the seam OUTPUT rule demands: the fixed signature line and
// the closing brace go (the signature is already declared — re-emitting
// the wrapper teaches the model the wrong output shape and the gates
// reject it). The marker + TODO comments stay as the edit map.
func detSkeletonBody(method string) string {
	lines := strings.Split(strings.TrimRight(method, "\n"), "\n")
	if len(lines) >= 2 && strings.HasPrefix(lines[0], "func (") {
		lines = lines[1:]
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > 0 && lines[len(lines)-1] == "}" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

// detSkeletonSection renders the deterministic-baseline prompt section for
// one upgrade unit: the landed deterministic body plus the edit contract
// (improve, don't rebuild; the blank-identifier TODO idiom is the legal
// residue for unmappable results). Empty input renders nothing — the prompt
// stays exactly as before.
func detSkeletonSection(method string) string {
	body := detSkeletonBody(method)
	if strings.TrimSpace(body) == "" {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\nDeterministic baseline (compiles; satisfies every REQUIRED CALL) — improve these bare statements, do not rebuild them:\n```go\n")
	sb.WriteString(body)
	sb.WriteString("\n```\nThe method signature is fixed and already declared — emit bare statements only, no func wrapper. Replace each // tuxconv:TODO residue with the real legacy mapping or branch logic. Keep every store call with exact params/order and every capture name. A store result whose branch role you cannot map stays kept as _ = name // tuxconv:TODO <role> — never dropped, never left unused.\n")
	return sb.String()
}

// detSkeletonFor attaches the landed deterministic method for name (when
// any) to the upgrade prompt — budget-gated: the section rides only when
// prompt+section still fits MaxPromptTokens (0 = unbounded), so a huge
// endpoint degrades to the view-only prompt instead of tripping the
// oversized-endpoint wiring. isDet is detControllerLanded/detFnHelperLanded.
func detSkeletonFor(ctx context.Context, opts Options, prompt, path, name string, isDet func(string, string) bool) string {
	if path == "" || !isDet(path, name) {
		return prompt
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return prompt
	}
	section := detSkeletonSection(detMethodSource(string(raw), name))
	if section == "" {
		return prompt
	}
	if max := opts.Budget.MaxPromptTokens; max > 0 && opts.Budget.Count(prompt+section) > max {
		telemetry.Log(ctx).Info("deterministic baseline omitted from upgrade prompt — over budget",
			"unit", name, "prompt_tokens", opts.Budget.Count(prompt),
			"section_tokens", opts.Budget.Count(section), "max", max)
		return prompt
	}
	telemetry.Log(ctx).Info("deterministic baseline attached to upgrade prompt", "unit", name)
	return prompt + section
}
