package gen

import (
	"strconv"
	"strings"

	"tux-migration-tool/internal/common"
	"tux-migration-tool/internal/plan"
	"tux-migration-tool/internal/pred"
)

// detCondCtx is the provenance a legacy branch predicate is transliterated
// against. It mirrors the call-argument resolver: a legacy host variable is
// mapped to its Go spelling (request field, helper parameter, row field, or
// helper out-param local) before any predicate is emitted.
type detCondCtx struct {
	reqByHost map[string]string
	byName    map[string]string
	producers map[string]detProducer
	declared  []plan.FnParam
	locals    map[string]detLocal
	// derived supplies control-flow/dominance-aware assignment chains,
	// declaration initializers, scalar captures and helper locals at the
	// predicate's source line. line is the line the predicate is evaluated at.
	derived *detDerivedCtx
	line    int
	// reqTypes maps lowercased request Go field names to their contract type
	// (for example "[]string" for a repeated field). A repeated field is not
	// a string scalar; predicates that would have to compare the slice stay
	// explicit refusals instead of emitting uncompilable Go.
	reqTypes map[string]string
	// loops is the active stack of rendered counted loops whose bound was
	// proven from a repeated request field. Only a loop in this stack whose
	// field matches the predicate's repeated request field, and whose
	// variable matches the legacy host's Fget32 occurrence index, authorizes
	// slice indexing.
	loops []detLoopScope
	// occReads maps normalized legacy hosts to their Fget32 field/index
	// provenance in source. It proves the host actually holds the element at
	// the active loop's index rather than a fixed occurrence or another field.
	occReads map[string][]detOccRead
	// ctrl is the flow-tree control index used to verify an occurrence read
	// dominates the predicate use. Nil means no tree is available.
	ctrl *detControlIndex
}

// detLoopScope records one rendered counted loop whose bound was proven from a
// repeated request field.
type detLoopScope struct {
	loopVar string
	goField string
	line    int
	endLine int
}

// detOccRead records one Fget32 binding of a legacy scalar host to a request
// field at an occurrence index expression.
type detOccRead struct {
	field string
	index string
	line  int
}

// at returns a copy of ctx bound to a source line for derived provenance.
func (ctx detCondCtx) at(line int) detCondCtx {
	ctx.line = line
	return ctx
}

// withLoop returns a copy of ctx with one rendered loop scope pushed. The copy
// keeps sibling/nested renders isolated: popping the scope restores the outer
// context without mutating shared slices.
func (ctx detCondCtx) withLoop(sc detLoopScope) detCondCtx {
	loops := make([]detLoopScope, len(ctx.loops), len(ctx.loops)+1)
	copy(loops, ctx.loops)
	ctx.loops = append(loops, sc)
	return ctx
}

func detKindForType(typ string) detValKind {
	t := strings.TrimSpace(typ)
	t = strings.TrimPrefix(t, "*")
	t = strings.TrimSpace(t)
	switch t {
	case "":
		return detValString
	case "bool":
		return detValBool
	case "int", "int8", "int16", "int32", "int64",
		"uint", "uint8", "uint16", "uint32", "uint64",
		"float32", "float64", "byte", "rune":
		return detValNumber
	}
	if strings.HasPrefix(t, "[]") {
		return detValSlice
	}
	return detValString
}

// requestFieldVal renders one request contract field as a predicate value with
// its contract type. []string fields stay detValSlice so comparisons refuse,
// except when an active proven loop over that same field and the host's
// Fget32 index evidence both agree on the loop variable: then the scalar host
// is the current element request.<Field>[<loopVar>].
func (ctx detCondCtx) requestFieldVal(field, host string) detVal {
	kind := detValString
	if ctx.reqTypes != nil {
		if typ, ok := ctx.reqTypes[strings.ToLower(field)]; ok && typ != "" {
			kind = detKindForType(typ)
		}
	}
	if kind == detValSlice {
		if expr, ok := ctx.indexedRequestField(field, host); ok {
			return detVal{expr: expr, kind: detValString}
		}
	}
	return detVal{expr: "request." + field, kind: kind}
}

// indexedRequestField resolves a repeated request field to request.<Field>[v]
// only when the latest Fget32 read of the legacy host before this predicate
// (a) reads this same request field, (b) uses exactly the active rendered
// loop's variable as its occurrence index, (c) sits inside that rendered loop,
// and (d) dominates the predicate use. Anything less exact stays refused.
func (ctx detCondCtx) indexedRequestField(field, host string) (string, bool) {
	if host == "" || len(ctx.loops) == 0 || len(ctx.occReads) == 0 {
		return "", false
	}
	var latest *detOccRead
	for i := range ctx.occReads[host] {
		rd := &ctx.occReads[host][i]
		if ctx.line > 0 && rd.line >= ctx.line {
			continue
		}
		if latest == nil || rd.line > latest.line {
			latest = rd
		}
	}
	if latest == nil || latest.index == "" {
		return "", false
	}
	if !strings.EqualFold(latest.field, field) {
		return "", false
	}
	if ctx.ctrl != nil && ctx.line > 0 && !ctx.ctrl.dominates(latest.line, ctx.ctrl.ancestryOf(ctx.line)) {
		return "", false
	}
	for i := len(ctx.loops) - 1; i >= 0; i-- {
		sc := ctx.loops[i]
		if sc.loopVar == "" || !strings.EqualFold(sc.goField, field) {
			continue
		}
		if latest.index != sc.loopVar {
			continue
		}
		if latest.line < sc.line || (sc.endLine > 0 && latest.line > sc.endLine) {
			continue
		}
		return "request." + field + "[" + sc.loopVar + "]", true
	}
	return "", false
}

// detProducerCondVal renders a producer into a predicate value with its
// declared scalar kind. A numeric row producer is a sql.NullString .String in
// generated Go, so comparison converts it only here (arguments and response
// shaping keep the raw .String expression).
func detProducerCondVal(prd detProducer) (detVal, bool) {
	expr := detProducerExpr(prd)
	if expr == "" {
		return detVal{}, false
	}
	kind := prd.condKind
	if kind == detValUnknown {
		kind = detValString
	}
	switch kind {
	case detValString:
		return detVal{expr: expr, kind: detValString}, true
	case detValBool:
		if detProducerArgType(prd) != "bool" {
			return detVal{}, false
		}
		return detVal{expr: expr, kind: detValBool}, true
	case detValNumber:
		typ := prd.numericType
		if typ == "" {
			typ = "int64"
		}
		if detProducerArgType(prd) == "string" || strings.HasSuffix(expr, ".String") {
			if typ == "float64" {
				return detVal{
					expr: "func() float64 { v, _ := strconv.ParseFloat(" + expr + ", 64); return v }()",
					kind: detValNumber,
				}, true
			}
			return detVal{
				expr: "func() int64 { v, _ := strconv.ParseInt(" + expr + ", 10, 64); return v }()",
				kind: detValNumber,
			}, true
		}
		return detVal{expr: expr, kind: detValNumber}, true
	default:
		return detVal{}, false
	}
}

type detValKind int

const (
	detValUnknown detValKind = iota
	detValString
	detValNumber
	detValBool
	detValSlice
)

type detVal struct {
	expr string
	kind detValKind
}

// detGoCond renders a flow predicate as a Go boolean expression. It returns
// false for anything whose truth value cannot be stated in Go without
// guessing: unknown identifiers, calls other than strcmp/strncmp, type-
// mismatched comparisons, or raw degraded predicates.
func detGoCond(e *pred.Expr, ctx detCondCtx) (string, bool) {
	if e == nil {
		return "", false
	}
	if field, present, ok := pred.PresenceOf(e); ok {
		goField := common.FieldFromFML(field)
		if goField == "" {
			return "", false
		}
		typ := ""
		if ctx.reqTypes != nil {
			typ = strings.TrimSpace(ctx.reqTypes[strings.ToLower(goField)])
		}
		if strings.HasPrefix(typ, "[]") {
			if present {
				return "len(request." + goField + ") != 0", true
			}
			return "len(request." + goField + ") == 0", true
		}
		if present {
			return "request." + goField + ` != ""`, true
		}
		return "request." + goField + ` == ""`, true
	}
	if ident, present, ok := pred.GoPresenceOf(e); ok {
		v, ok := ctx.identValue(ident)
		if !ok || v.kind != detValString {
			return "", false
		}
		if present {
			return v.expr + ` != ""`, true
		}
		return v.expr + ` == ""`, true
	}
	v, ok := ctx.exprValue(e, 2)
	if !ok {
		return "", false
	}
	// A bare boolean expression is legal; a string/number is not a Go
	// condition without a comparison.
	if v.kind != detValBool {
		return "", false
	}
	return v.expr, true
}

func (ctx detCondCtx) identValue(name string) (detVal, bool) {
	if name == "" {
		return detVal{}, false
	}
	host := normHost(name)
	if host != "" {
		if f := ctx.reqByHost[host]; f != "" {
			return ctx.requestFieldVal(f, host), true
		}
		if loc, ok := ctx.locals[host]; ok && loc.goName != "" {
			return detVal{expr: loc.goName, kind: detKindForType(loc.typ)}, true
		}
	}
	// Derived resolution is assignment-aware: a dominating arithmetic
	// assignment over a fetched host (counter = counter + 1) must win over
	// the raw read producer, while merge-less producers still resolve
	// through detDerivedCtx.resolveIdent's producer fallback.
	if ctx.derived != nil {
		if expr, typ, ok := ctx.derived.resolveIdent(name, ctx.line, 1, map[string]bool{}); ok && expr != "" {
			if host != "" && ctx.producers != nil {
				if prd, ok := ctx.producers[host]; ok && expr == detProducerExpr(prd) {
					if v, ok := detProducerCondVal(prd); ok {
						return v, true
					}
				}
			}
			return detVal{expr: expr, kind: detKindForType(typ)}, true
		}
	}
	if host != "" {
		if prd, ok := ctx.producers[host]; ok {
			if v, ok := detProducerCondVal(prd); ok {
				return v, true
			}
		}
	}
	if f := ctx.byName[strings.ToLower(name)]; f != "" {
		h := normHost(name)
		if h == "" {
			h = strings.ToLower(name)
		}
		return ctx.requestFieldVal(f, h), true
	}
	for _, pr := range ctx.declared {
		if pr.Name == name || normHost(pr.Name) == host {
			return detVal{expr: pr.Name, kind: detKindForType(pr.Type)}, true
		}
	}
	return detVal{}, false
}

// exprPrec: 1 = ||, 2 = &&, 3 = !/compare, 4 = atom.
func (ctx detCondCtx) exprValue(e *pred.Expr, parentPrec int) (detVal, bool) {
	if e == nil {
		return detVal{}, false
	}
	switch e.Kind {
	case pred.KindOr, pred.KindAnd:
		prec := 1
		sep := " || "
		if e.Kind == pred.KindAnd {
			prec, sep = 2, " && "
		} else if detCondOrTautology(ctx, e) {
			// A disjunction such as `x != "A" || x != "B"` (including a bare
			// strcmp truthy term, which is `x != "B"`) is true for every
			// value. Emitting the expanded Go condition is both noisy and a
			// go-vet suspect-or error; the exact equivalent is `true`.
			return detVal{expr: "true", kind: detValBool}, true
		}
		parts := make([]string, 0, len(e.Items))
		for i := range e.Items {
			v, ok := ctx.exprValue(&e.Items[i], prec)
			if !ok || v.kind != detValBool {
				return detVal{}, false
			}
			parts = append(parts, v.expr)
		}
		out := strings.Join(parts, sep)
		if parentPrec > prec {
			out = "(" + out + ")"
		}
		return detVal{expr: out, kind: detValBool}, true
	case pred.KindNot:
		if e.Inner == nil {
			return detVal{}, false
		}
		// !strcmp(a, b) is the equals test, not a comparison against a
		// boolean call result (Go has no int-truthiness).
		if eq, ok := detStrcmpEquality(e.Inner, "==", ctx); ok {
			return detVal{expr: eq, kind: detValBool}, true
		}
		v, ok := ctx.exprValue(e.Inner, 3)
		if !ok || v.kind != detValBool {
			return detVal{}, false
		}
		out := "!" + v.expr
		if e.Inner.Kind == pred.KindCmp || e.Inner.Kind == pred.KindAnd || e.Inner.Kind == pred.KindOr {
			out = "!(" + v.expr + ")"
		}
		return detVal{expr: out, kind: detValBool}, true
	case pred.KindCmp:
		if s, ok := detStrcmpCmp(e, ctx); ok {
			return detVal{expr: s, kind: detValBool}, true
		}
		l, ok := ctx.exprValue(e.L, 4)
		if !ok {
			return detVal{}, false
		}
		r, ok := ctx.exprValue(e.R, 4)
		if !ok {
			return detVal{}, false
		}
		op := e.Op
		switch {
		case l.kind == detValString && r.kind == detValString:
			if op != "==" && op != "!=" {
				return detVal{}, false
			}
		case l.kind == detValNumber && r.kind == detValNumber:
		default:
			return detVal{}, false
		}
		return detVal{expr: l.expr + " " + op + " " + r.expr, kind: detValBool}, true
	case pred.KindIdent:
		if e.Name == "NULL" {
			return detVal{}, false
		}
		return ctx.identValue(e.Name)
	case pred.KindLit:
		return detLiteralVal(e.Text)
	case pred.KindCall:
		if s, ok := detStrcmpCmp(&pred.Expr{Kind: pred.KindCmp, L: e, Op: "!=", R: &pred.Expr{Kind: pred.KindLit, Text: "0"}}, ctx); ok {
			return detVal{expr: s, kind: detValBool}, true
		}
		return detVal{}, false
	case pred.KindRaw:
		// A degraded predicate (for example one containing a C ternary) can
		// still be rendered when the derived resolver understands every token
		// as a boolean expression; anything else stays unresolved.
		if ctx.derived != nil {
			visited := map[string]bool{}
			if expr, typ, ok := ctx.derived.resolveExpr(e.Text, ctx.line, 1, visited); ok && expr != "" && strings.TrimSpace(typ) == "bool" {
				return detVal{expr: expr, kind: detValBool}, true
			}
		}
		return detVal{}, false
	default:
		return detVal{}, false
	}
}

type detCondConstraint struct {
	key string
	op  string
	lit string
}

// detCondOrTautology reports a provable disjunction tautology: two terms over
// the same value, either opposite equality/inequality operators against the
// same literal, or inequalities against two distinct literals. It handles
// bare strcmp(...) terms as the inequality they denote in C (nonzero means
// not equal). Terms it cannot resolve are simply ignored; a pair that proves
// the whole OR true is enough regardless of the other disjuncts.
func detCondOrTautology(ctx detCondCtx, e *pred.Expr) bool {
	if e == nil || e.Kind != pred.KindOr {
		return false
	}
	cs := make([]detCondConstraint, 0, len(e.Items))
	for i := range e.Items {
		if c, ok := detCondConstraintOf(ctx, &e.Items[i]); ok {
			cs = append(cs, c)
		}
	}
	for i := 0; i < len(cs); i++ {
		for j := i + 1; j < len(cs); j++ {
			if cs[i].key == "" || cs[i].key != cs[j].key {
				continue
			}
			if cs[i].op == "!=" && cs[j].op == "!=" && cs[i].lit != cs[j].lit {
				return true
			}
			if cs[i].op != cs[j].op && cs[i].lit == cs[j].lit {
				return true
			}
		}
	}
	return false
}

func detCondConstraintOf(ctx detCondCtx, e *pred.Expr) (detCondConstraint, bool) {
	if e == nil {
		return detCondConstraint{}, false
	}
	switch e.Kind {
	case pred.KindCmp:
		if e.Op != "==" && e.Op != "!=" {
			return detCondConstraint{}, false
		}
		if call, ok := detStrcmpZeroCall(e); ok {
			if c, ok := detStrcmpConstraint(ctx, call, e.Op); ok {
				return c, true
			}
		}
		if c, ok := ctx.detCmpConstraintFromValues(e.L, e.R, e.Op); ok {
			return c, true
		}
	case pred.KindCall:
		if c, ok := detStrcmpConstraint(ctx, e, "!="); ok {
			return c, true
		}
	case pred.KindNot:
		if e.Inner != nil && e.Inner.Kind == pred.KindCall {
			if c, ok := detStrcmpConstraint(ctx, e.Inner, "=="); ok {
				return c, true
			}
		}
	}
	return detCondConstraint{}, false
}

// detStrcmpZeroCall extracts the strcmp call from `strcmp(...) == 0` (or the
// reversed literal-first form).
func detStrcmpZeroCall(e *pred.Expr) (*pred.Expr, bool) {
	if e == nil || e.Kind != pred.KindCmp {
		return nil, false
	}
	isCall := func(x *pred.Expr) bool {
		return x != nil && x.Kind == pred.KindCall && x.Name == "strcmp" && len(x.Args) == 2
	}
	isZero := func(x *pred.Expr) bool {
		return x != nil && x.Kind == pred.KindLit && strings.TrimSpace(x.Text) == "0"
	}
	if isCall(e.L) && isZero(e.R) {
		return e.L, true
	}
	if isCall(e.R) && isZero(e.L) {
		return e.R, true
	}
	return nil, false
}

// detStrcmpConstraint resolves the two strcmp operands and identifies which
// side is the compared value and which is the literal (delivered either as a
// quoted literal or as a compile-time define/macro that resolves to one).
func detStrcmpConstraint(ctx detCondCtx, call *pred.Expr, op string) (detCondConstraint, bool) {
	if call == nil || call.Kind != pred.KindCall || call.Name != "strcmp" || len(call.Args) != 2 {
		return detCondConstraint{}, false
	}
	a, okA := detStrcmpOperand(call.Args[0], ctx)
	b, okB := detStrcmpOperand(call.Args[1], ctx)
	if !okA || !okB || a == "" || b == "" {
		return detCondConstraint{}, false
	}
	aLit, bLit := detIsStringLiteralExpr(a), detIsStringLiteralExpr(b)
	switch {
	case aLit && !bLit:
		return detCondConstraint{key: b, op: op, lit: a}, true
	case bLit && !aLit:
		return detCondConstraint{key: a, op: op, lit: b}, true
	default:
		return detCondConstraint{}, false
	}
}

func detIsStringLiteralExpr(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return false
	}
	_, err := strconv.Unquote(s)
	return err == nil
}

// detCmpConstraintFromValues classifies a direct equality/inequality when
// exactly one side resolves to a literal value and the other to a value.
func (ctx detCondCtx) detCmpConstraintFromValues(lNode, rNode *pred.Expr, op string) (detCondConstraint, bool) {
	if lNode == nil || rNode == nil {
		return detCondConstraint{}, false
	}
	l, okL := ctx.exprValue(lNode, 4)
	r, okR := ctx.exprValue(rNode, 4)
	if !okL || !okR || l.expr == "" || r.expr == "" || l.kind == detValBool || r.kind == detValBool || l.kind == detValSlice || r.kind == detValSlice {
		return detCondConstraint{}, false
	}
	lLit, rLit := detValIsLiteral(l), detValIsLiteral(r)
	switch {
	case lLit && !rLit:
		return detCondConstraint{key: r.expr, op: op, lit: l.expr}, true
	case rLit && !lLit:
		return detCondConstraint{key: l.expr, op: op, lit: r.expr}, true
	default:
		return detCondConstraint{}, false
	}
}

func detValIsLiteral(v detVal) bool {
	switch v.kind {
	case detValString:
		return detIsStringLiteralExpr(v.expr)
	case detValNumber:
		return detNumericLiteralType(v.expr) != ""
	case detValBool:
		return v.expr == "true" || v.expr == "false"
	}
	return false
}

func detLiteralVal(text string) (detVal, bool) {
	t := strings.TrimSpace(text)
	if t == "" {
		return detVal{}, false
	}
	if goLit, ok := charLitToGoDet(t); ok {
		return detVal{expr: goLit, kind: detValString}, true
	}
	if strings.HasPrefix(t, `"`) && strings.HasSuffix(t, `"`) && len(t) >= 2 {
		return detVal{expr: t, kind: detValString}, true
	}
	num := strings.TrimRight(t, "LlUu")
	if strings.Contains(num, ".") {
		num = strings.TrimRight(num, "Ff")
	}
	if isDetNumber(num) {
		return detVal{expr: num, kind: detValNumber}, true
	}
	return detVal{}, false
}

func detStrcmpCmp(e *pred.Expr, ctx detCondCtx) (string, bool) {
	if e == nil || e.Kind != pred.KindCmp || (e.Op != "==" && e.Op != "!=") {
		return "", false
	}
	zeroR := e.R != nil && e.R.Kind == pred.KindLit && strings.TrimSpace(e.R.Text) == "0"
	zeroL := e.L != nil && e.L.Kind == pred.KindLit && strings.TrimSpace(e.L.Text) == "0"
	if zeroR && e.L != nil && e.L.Kind == pred.KindCall {
		return detStrcmpCallEquality(e.L, e.Op, ctx)
	}
	if zeroL && e.R != nil && e.R.Kind == pred.KindCall {
		return detStrcmpCallEquality(e.R, e.Op, ctx)
	}
	return "", false
}

// detStrcmpCallEquality renders strcmp equality and the one provably
// equivalent strncmp shape: strncmp(s, "LIT", N) compared to 0 where N equals
// the literal's byte length (and either side carries the literal), which is
// exactly strings.HasPrefix(s, "LIT"). Length-bounded tests with a different N
// stay refused rather than becoming a full equality or a guessed prefix.
func detStrcmpCallEquality(call *pred.Expr, op string, ctx detCondCtx) (string, bool) {
	if call == nil || call.Kind != pred.KindCall {
		return "", false
	}
	switch call.Name {
	case "strcmp":
		if len(call.Args) != 2 || (op != "==" && op != "!=") {
			return "", false
		}
		a, ok := detStrcmpOperand(call.Args[0], ctx)
		if !ok {
			return "", false
		}
		b, ok := detStrcmpOperand(call.Args[1], ctx)
		if !ok {
			return "", false
		}
		return a + " " + op + " " + b, true
	case "strncmp":
		if len(call.Args) != 3 {
			return "", false
		}
		if op != "==" && op != "!=" {
			return "", false
		}
		n, ok := detStrncmpLen(call.Args[2])
		if !ok {
			return "", false
		}
		var litExpr, otherExpr string
		litArg, otherRaw := "", ""
		if isDetStringLiteralArg(call.Args[0]) {
			litArg, otherRaw = call.Args[0], call.Args[1]
		} else if isDetStringLiteralArg(call.Args[1]) {
			litArg, otherRaw = call.Args[1], call.Args[0]
		} else {
			return "", false
		}
		litVal, ok := detStrcmpLiteralOperand(litArg)
		if !ok {
			return "", false
		}
		unq, err := strconv.Unquote(litVal)
		if err != nil || len(unq) != n {
			return "", false
		}
		otherExpr, ok = detStrcmpOperand(otherRaw, ctx)
		if !ok || otherExpr == "" {
			return "", false
		}
		litExpr = litVal
		prefix := "strings.HasPrefix(" + otherExpr + ", " + litExpr + ")"
		if op == "==" {
			return prefix, true
		}
		return "!" + prefix, true
	}
	return "", false
}

func isDetStringLiteralArg(raw string) bool {
	parts := parseDetArg(raw)
	t := strings.TrimSpace(parts.literal)
	if parts.root != "" || len(t) < 2 {
		return false
	}
	return strings.HasPrefix(t, `"`) && strings.HasSuffix(t, `"`)
}

func detStrcmpLiteralOperand(raw string) (string, bool) {
	parts := parseDetArg(raw)
	if parts.literal == "" || parts.root != "" {
		return "", false
	}
	v, ok := detLiteralVal(parts.literal)
	if !ok || v.kind != detValString {
		return "", false
	}
	return v.expr, true
}

func detStrncmpLen(raw string) (int, bool) {
	t := strings.TrimSpace(raw)
	if t == "" {
		return 0, false
	}
	t = strings.TrimRight(t, "LlUu")
	n, err := strconv.Atoi(t)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func parseDetCond(text string) pred.Expr {
	return pred.Parse(text)
}

func detStrcmpEquality(call *pred.Expr, op string, ctx detCondCtx) (string, bool) {
	if call == nil || call.Kind != pred.KindCall {
		return "", false
	}
	return detStrcmpCallEquality(call, op, ctx)
}

func detStrcmpOperand(raw string, ctx detCondCtx) (string, bool) {
	parts := parseDetArg(raw)
	if parts.literal != "" {
		v, ok := detLiteralVal(parts.literal)
		if !ok || v.kind != detValString {
			return "", false
		}
		return v.expr, true
	}
	if parts.root == "" {
		return "", false
	}
	// strcmp(x, NULL) is not a string-presence test: C's strcmp takes two
	// string pointers, so passing NULL is undefined (and in practice a null
	// dereference), not an empty-string or presence comparison. Refuse it
	// explicitly rather than translating to `x != ""`.
	if strings.EqualFold(strings.TrimSpace(parts.root), "NULL") {
		return "", false
	}
	v, ok := ctx.identValue(parts.root)
	if !ok || v.kind != detValString {
		return "", false
	}
	return v.expr, true
}

// detOccurrenceReads collects every non-composite Fget32 host binding in the
// source, keyed by normalized host, with the request field and raw occurrence
// index it was read at. It is evidence only: indexedRequestField requires the
// index to match an active rendered loop variable exactly.
func detOccurrenceReads(s *Service) map[string][]detOccRead {
	out := map[string][]detOccRead{}
	if s == nil {
		return out
	}
	facts := s.guardFacts()
	if facts == nil {
		return out
	}
	for i := range facts.Calls {
		c := &facts.Calls[i]
		if c.Name != "Fget32" {
			continue
		}
		args := detSplitTopArgs(c.Args)
		if len(args) < 4 {
			continue
		}
		argField := strings.TrimSpace(args[1])
		for len(argField) >= 2 && argField[0] == '(' && argField[len(argField)-1] == ')' {
			argField = strings.TrimSpace(argField[1 : len(argField)-1])
		}
		field := fieldFromFML(argField)
		if field == "" {
			continue
		}
		idx := compactDetHeader(args[2])
		if idx == "" {
			continue
		}
		target := parseDetArg(args[3])
		if target.literal != "" || !validGoIdent(target.root) {
			continue
		}
		// Composite targets (subscripted or member access) are not bare
		// scalar hosts and cannot be indexed as request.<Field>[loopVar].
		if strings.ContainsAny(args[3], "[].") {
			continue
		}
		host := normHost(target.root)
		if host == "" {
			continue
		}
		out[host] = append(out[host], detOccRead{field: field, index: idx, line: c.Line})
	}
	return out
}
