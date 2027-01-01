package gen

import (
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
}

type detValKind int

const (
	detValUnknown detValKind = iota
	detValString
	detValNumber
	detValBool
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
			return detVal{expr: "request." + f, kind: detValString}, true
		}
		if loc, ok := ctx.locals[host]; ok && loc.goName != "" {
			kind := detValString
			if t := strings.TrimSpace(loc.typ); t != "" && t != "string" {
				kind = detValNumber
			}
			return detVal{expr: loc.goName, kind: kind}, true
		}
		if prd, ok := ctx.producers[host]; ok && prd.capture != "" && prd.field != "" {
			return detVal{expr: prd.capture + "." + prd.field + ".String", kind: detValString}, true
		}
	}
	if f := ctx.byName[strings.ToLower(name)]; f != "" {
		return detVal{expr: "request." + f, kind: detValString}, true
	}
	for _, pr := range ctx.declared {
		if pr.Name == name || normHost(pr.Name) == host {
			kind := detValString
			t := strings.TrimSpace(strings.TrimPrefix(pr.Type, "*"))
			if t == "int" || t == "int32" || t == "int64" || t == "float32" || t == "float64" || t == "bool" {
				if t == "bool" {
					kind = detValBool
				} else {
					kind = detValNumber
				}
			}
			return detVal{expr: pr.Name, kind: kind}, true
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
	default:
		return detVal{}, false
	}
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
	if isDetNumber(num) {
		return detVal{expr: num, kind: detValNumber}, true
	}
	return detVal{}, false
}

func detStrcmpCmp(e *pred.Expr, ctx detCondCtx) (string, bool) {
	if e == nil || e.Kind != pred.KindCmp || (e.Op != "==" && e.Op != "!=") {
		return "", false
	}
	if e.R == nil || e.R.Kind != pred.KindLit || strings.TrimSpace(e.R.Text) != "0" {
		return "", false
	}
	if e.L == nil || e.L.Kind != pred.KindCall || (e.L.Name != "strcmp" && e.L.Name != "strncmp") || len(e.L.Args) != 2 {
		return "", false
	}
	if e.L.Name == "strncmp" {
		// flow refuses strncmp for code: it is a length-bounded test, not
		// string equality. Keep the same refusal here.
		return "", false
	}
	a, ok := detStrcmpOperand(e.L.Args[0], ctx)
	if !ok {
		return "", false
	}
	b, ok := detStrcmpOperand(e.L.Args[1], ctx)
	if !ok {
		return "", false
	}
	return a + " " + e.Op + " " + b, true
}

func parseDetCond(text string) pred.Expr {
	return pred.Parse(text)
}

func detStrcmpEquality(call *pred.Expr, op string, ctx detCondCtx) (string, bool) {
	if call == nil || call.Kind != pred.KindCall || call.Name != "strcmp" || len(call.Args) != 2 {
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
	v, ok := ctx.identValue(parts.root)
	if !ok || v.kind != detValString {
		return "", false
	}
	return v.expr, true
}
