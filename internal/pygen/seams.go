package pygen

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"tux-migration-tool/internal/pred"
	"tux-migration-tool/internal/pystmt"
)

// seamKind is the generated call's target class. It mirrors
// services/_standard/externals.py: the three calls have different
// signatures, so the emitter must not collapse them into one generic
// `invoke(kind, ...)`.
type seamKind string

const (
	seamService      seamKind = "service"
	seamBatch        seamKind = "batch"
	seamScript       seamKind = "script"
	seamRegistration seamKind = "registration"
	seamClose        seamKind = "close"
	seamStatus       seamKind = "status"
	seamHook         seamKind = "hook"
)

// classifySeam maps a legacy call name to a standardized seam. Unknown
// fn_* helpers deliberately stay TODO[seam]: a helper is not a batch and
// pretending it is would dispatch the wrong thing.
func classifySeam(name string) (seamKind, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "tpcall", "tpacall":
		return seamService, true
	case "system":
		return seamScript, true
	case "fn_rgstr_bat":
		return seamRegistration, true
	case "fn_close_bat":
		return seamClose, true
	case "fn_bat_pst_msg":
		return seamStatus, true
	case "fn_pre_prcs_varg":
		return seamHook, true
	}
	return "", false
}

// seamExpr renders the right-hand side of a standardized seam call. The
// legacy return value is an ATMI/shell status; callers that branch on it get
// `.ok` (see seamCondition), callers that assign it get 0/-1 so the existing
// comparison shape still means something.
//
// required is false for the generated batch: the source decides what a
// failure means. A failed optional call is logged and audited, never raised
// behind a branch that legacy treated as recoverable.
func (e *svcEmitter) seamExpr(kind seamKind, name string, args []pystmt.Expr, text string, required bool) string {
	switch kind {
	case seamService:
		target := `"SVC_UNKNOWN"`
		if len(args) > 0 {
			if lit, ok := pystmt.LiteralString(&args[0]); ok {
				target = strconv.Quote(lit)
			} else if args[0].Kind == pystmt.ExprIdent {
				target = "_text(" + e.arg(&args[0]) + ")"
			}
		}
		async := strings.EqualFold(strings.TrimSpace(name), "tpacall")
		noTran := strings.Contains(strings.ToUpper(oneLine(text)), "TPNOTRAN")
		return fmt.Sprintf(
			"self.externals.call_service(%s, payload=NO_INPUTS, async_=%s, no_tran=%s, required=%s)",
			target, pyBool(async), pyBool(noTran), pyBool(required))

	case seamScript:
		// A `sprintf` + `system(var)` pair often builds a batch hand-off
		// (`nohup bat_* <date> &`). When the format is known, emit the
		// semantically correct call_batch(detached) instead of an anonymous
		// script.
		if len(args) > 0 && args[0].Kind == pystmt.ExprIdent {
			if format, ok := e.sprintfFormat[args[0].Name]; ok {
				if batch, ok := batchFromCommand(format); ok {
					inputs := "NO_INPUTS"
					if values := e.sprintfArgs[args[0].Name]; len(values) > 0 {
						inputs = fmt.Sprintf(`{"process_date": %s}`, values[0])
					}
					return fmt.Sprintf(
						"self.externals.call_batch(%q, inputs=%s, mode=\"detached\", required=False)",
						batch, inputs)
				}
			}
		}
		target := `"legacy-script"`
		if len(args) > 0 {
			if lit, ok := pystmt.LiteralString(&args[0]); ok {
				target = strconv.Quote(lit)
			} else {
				target = "_text(" + e.arg(&args[0]) + ")"
			}
		}
		return fmt.Sprintf("self.externals.run_script(%s, required=False)", target)

	case seamRegistration:
		service := strconv.Quote(e.p.ServiceName)
		flag := ""
		if len(args) > 0 {
			if lit, ok := pystmt.LiteralText(&args[0]); ok {
				flag = lit
			} else if args[0].Kind == pystmt.ExprIdent {
				flag = e.constStrings[args[0].Name]
			}
		}
		if strings.EqualFold(flag, "U") {
			return fmt.Sprintf("self.externals.release(%s)", service)
		}
		return fmt.Sprintf("self.externals.claim(%s)", service)

	case seamClose:
		service := strconv.Quote(e.p.ServiceName)
		if len(args) > 0 {
			if lit, ok := pystmt.LiteralString(&args[0]); ok {
				service = strconv.Quote(lit)
			} else {
				service = "_text(" + e.arg(&args[0]) + ")"
			}
		}
		return fmt.Sprintf("self.externals.release(%s)", service)

	case seamStatus:
		// fn_bat_pst_msg(service, event, tag, ...): the second argument is the
		// human message. Keep a literal as-is; render an identifier so the
		// generated call carries the variable the source built, not a
		// placeholder string.
		message := `"legacy status"`
		if len(args) > 1 {
			if lit, ok := pystmt.LiteralString(&args[1]); ok {
				message = strconv.Quote(lit)
			} else {
				message = "_text(" + e.arg(&args[1]) + ")"
			}
		} else if len(args) > 0 {
			if lit, ok := pystmt.LiteralString(&args[0]); ok {
				message = strconv.Quote(lit)
			} else {
				message = "_text(" + e.arg(&args[0]) + ")"
			}
		}
		return fmt.Sprintf("self.externals.publish_status(%s)", message)

	case seamHook:
		stage := "0"
		// fn_pre_prcs_varg(service, group, errmsg, tag, stage, ...)
		if len(args) > 4 {
			stage = e.arg(&args[4])
		}
		return fmt.Sprintf("self.externals.pre_post_hook(%s)", stage)
	}
	return ""
}

// emitSeamCall handles a bare seam statement. It returns false when the name
// is not a recognized seam, so the ordinary call switch keeps its behaviour.
func (e *svcEmitter) emitSeamCall(b *strings.Builder, s *pystmt.Stmt) bool {
	kind, ok := classifySeam(s.Name)
	if !ok {
		return false
	}
	expr := e.seamExpr(kind, s.Name, s.Args, s.Text, false)
	if expr == "" {
		return false
	}
	marker := kind
	if kind == seamScript && strings.Contains(expr, ".call_batch(") {
		marker = seamBatch
	}
	e.line(b, "%s  # tuxconv:SEAM[%s] source %d", expr, marker, s.Span.StartLine)
	e.seams++
	return true
}

// seamAssign handles `lhs = tpacall(...)` / `lhs = system(...)`.
func (e *svcEmitter) seamAssign(b *strings.Builder, lhs string, s *pystmt.Stmt) bool {
	if s.RHS == nil || s.RHS.Kind != pystmt.ExprCall {
		return false
	}
	kind, ok := classifySeam(s.RHS.Name)
	if !ok {
		return false
	}
	expr := e.seamExpr(kind, s.RHS.Name, s.RHS.Args, s.Text, false)
	if expr == "" {
		return false
	}
	op := s.Op
	if op == "" {
		op = "="
	}
	// ATMI/shell return -1 on failure and the legacy code compares to -1.
	// fn_rgstr_bat is the exception: it returns 1 on success, so a caller that
	// branches on `!= 1` must get the success sentinel, not 0.
	marker := kind
	if kind == seamScript && strings.Contains(expr, ".call_batch(") {
		marker = seamBatch
	}
	success := 0
	if kind == seamRegistration {
		success = 1
	}
	e.line(b, "%s %s (%d if (%s).ok else -1)  # tuxconv:SEAM[%s] source %d",
		lhs, op, success, expr, marker, s.Span.StartLine)
	e.seams++
	return true
}

// seamCondition rewrites `tpacall(...) == -1` / `system(...) != 0` into the
// CallResult's `.ok`. It deliberately handles only a call compared to a
// failure sentinel; anything else stays an ordinary (and possibly TODO)
// condition.
func (e *svcEmitter) seamCondition(s *pystmt.Stmt) (string, bool) {
	if s.Cond == nil || s.Cond.Kind != pred.KindCmp ||
		s.Cond.L == nil || s.Cond.L.Kind != pred.KindCall ||
		s.Cond.R == nil || s.Cond.R.Kind != pred.KindLit {
		return "", false
	}
	kind, ok := classifySeam(s.Cond.L.Name)
	if !ok {
		return "", false
	}
	args := make([]pystmt.Expr, 0, len(s.Cond.L.Args))
	for _, text := range s.Cond.L.Args {
		args = append(args, pystmt.ParseExpr(text))
	}
	expr := e.seamExpr(kind, s.Cond.L.Name, args, s.CondText, false)
	if expr == "" {
		return "", false
	}
	value := strings.TrimSpace(s.Cond.R.Text)
	failure := value == "-1" || value == "0" || value == "(-1)" || value == "(0)"
	success := value == "0" || value == "1" // system() returns 0 on success
	compareOK := (s.Cond.Op == "==" && failure) || (s.Cond.Op == "!=" && success)
	if compareOK {
		return fmt.Sprintf("not (%s).ok", expr), true
	}
	return fmt.Sprintf("(%s).ok", expr), true
}

var batchNameRE = regexp.MustCompile(`\bbat_[A-Za-z0-9_]+`)

// batchFromCommand recognizes the legacy detached hand-off
// (`nohup bat_mf_x <date> &`) in a sprintf format string.
func batchFromCommand(format string) (string, bool) {
	lower := strings.ToLower(format)
	if !strings.Contains(lower, "nohup") || !strings.Contains(lower, "bat_") {
		return "", false
	}
	name := batchNameRE.FindString(format)
	if name == "" {
		return "", false
	}
	return name, true
}

// isSimpleLocal reports whether a rendered expression is a bare local name,
// the only shape the sprintf->system map can key on safely.
func isSimpleLocal(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r == '_', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		case i > 0 && r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return true
}

// pyBool renders a Go bool as a Python literal. Go's %t writes `true`/`false`,
// which is a NameError in the generated module; the target language spelling
// belongs in the emitter, not in the template or the caller.
func pyBool(v bool) string {
	if v {
		return "True"
	}
	return "False"
}
