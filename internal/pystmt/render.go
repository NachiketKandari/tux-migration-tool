package pystmt

import (
	"regexp"
	"strconv"
	"strings"

	"tux-migration-tool/internal/common"
	"tux-migration-tool/internal/pred"
)

// Rendered is a Python fragment plus every construct in it that could not be
// translated. An empty TODOs slice means the fragment is complete; a caller
// must never treat a non-empty slice as anything but a visible gap.
//
// The renderer is deliberately narrow. It translates the shapes the batch
// corpus actually uses (strcmp/strlen, C arithmetic, casts, ternaries,
// sqlca.sqlerrd, host-variable struct fields) and degrades everything else to
// its source spelling with a reason. Silence is the one outcome it cannot
// produce.
type Rendered struct {
	Text  string
	TODOs []string
}

// OK reports whether the fragment is fully translated.
func (r Rendered) OK() bool { return len(r.TODOs) == 0 }

func (r *Rendered) todo(reason string) {
	if reason != "" {
		r.TODOs = append(r.TODOs, reason)
	}
}

func (r *Rendered) add(other Rendered) {
	r.TODOs = append(r.TODOs, other.TODOs...)
}

// PyName makes a C host name usable as a Python local. It never trims `_`:
// `_rowcount` and `__x` are names the emitter itself may introduce, and
// trimming them can silently collide two different host variables.
func PyName(name string) string {
	name = strings.TrimPrefix(strings.TrimSpace(name), ":")
	name = common.PyIdent(name)
	if name == "" {
		return "_"
	}
	if name[0] >= '0' && name[0] <= '9' {
		name = "_" + name
	}
	switch name {
	case "class", "def", "for", "if", "else", "elif", "while", "return",
		"import", "from", "as", "in", "is", "not", "and", "or", "None",
		"True", "False", "pass", "break", "continue", "try", "except",
		"finally", "with", "lambda", "global", "nonlocal", "yield", "raise",
		"del", "assert", "async", "await":
		name += "_"
	}
	return name
}

// RenderExprText parses C expression text and renders it.
func RenderExprText(text string) Rendered {
	e := ParseExpr(text)
	return RenderExpr(&e)
}

// RenderCondText parses and renders a C condition.
func RenderCondText(text string) Rendered {
	e := pred.Parse(text)
	return RenderCond(&e)
}

// RenderCond renders a parsed boolean condition as Python.
func RenderCond(e *pred.Expr) Rendered {
	if e == nil {
		return Rendered{Text: "True"}
	}
	if e.Kind == pred.KindIdent && IsDebugCond(e.Name) {
		return Rendered{Text: "logger.isEnabledFor(logging.DEBUG)"}
	}
	switch e.Kind {
	case pred.KindOr, pred.KindAnd:
		join := " or "
		if e.Kind == pred.KindAnd {
			join = " and "
		}
		parts := make([]string, 0, len(e.Items))
		var out Rendered
		for i := range e.Items {
			item := RenderCond(&e.Items[i])
			out.add(item)
			parts = append(parts, "("+item.Text+")")
		}
		out.Text = strings.Join(parts, join)
		return out
	case pred.KindNot:
		inner := RenderCond(e.Inner)
		inner.Text = "not (" + inner.Text + ")"
		return inner
	case pred.KindCmp:
		return renderCmp(e)
	case pred.KindCall:
		return renderPredCall(e.Name, e.Args)
	case pred.KindLit:
		return Rendered{Text: normalizeLit(e.Text)}
	case pred.KindIdent:
		return renderIdent(e.Name)
	default:
		// Raw conditions are often rich C expressions pred cannot parse
		// (`strlen(x.arr) > 8`, a macro, a bit test). The expression parser
		// understands more, so try it before declaring the condition opaque.
		r := RenderExprText(e.Text)
		if r.OK() {
			return r
		}
		r.Text = "False"
		r.todo("condition: " + e.Text)
		return r
	}
}

// ClassifySQLCode recognises the guard conditions the service emitter must
// translate as contract, not as an ordinary predicate.
type SQLCodeKind int

const (
	// NotSQLCode is an ordinary condition.
	NotSQLCode SQLCodeKind = iota
	// SQLCodeZero is `SQLCODE != 0` or the bare `SQLCODE`: an empty result
	// (or any failure) is an error.
	SQLCodeZero
	// SQLCodeZeroInverted is `SQLCODE == 0`: success.
	SQLCodeZeroInverted
	// SQLCodeNoData is `SQLCODE == NO_DATA_FOUND`: the empty-result arm.
	SQLCodeNoData
	// SQLCodeNotNoData is `SQLCODE != NO_DATA_FOUND`: a real failure arm.
	SQLCodeNotNoData
	// SQLCodeTolerant is `SQLCODE != 0 && SQLCODE != NO_DATA_FOUND`: a real
	// failure is an error, an empty result is a success.
	SQLCodeTolerant
)

// ClassifySQLCode reads a guard's polarity from its normalized text. It is
// textual on purpose: guards are short, their spelling in the corpus is
// stable, and a pred tree would make `&&`/`||` grouping easy to misread as
// the contract.
func ClassifySQLCode(text string) SQLCodeKind {
	n := strings.ToUpper(strings.Join(strings.Fields(text), ""))
	n = strings.ReplaceAll(n, "(", "")
	n = strings.ReplaceAll(n, ")", "")
	// TOO_MANY_ROWS_FETCHED is a tolerance term, not a second contract: drop
	// it and classify the remaining predicate. Without this the common
	// `!= 0 && != NO_DATA_FOUND && != TOO_MANY_ROWS_FETCHED` guard falls back
	// to NotSQLCode and is emitted as a live predicate the repository never
	// feeds.
	if n != "" {
		parts := strings.Split(n, "&&")
		kept := parts[:0]
		for _, part := range parts {
			switch part {
			case "SQLCODE!=TOO_MANY_ROWS_FETCHED", "SQLCODE!=-2112", "SQLCODE!=2112":
				continue
			}
			kept = append(kept, part)
		}
		n = strings.Join(kept, "&&")
	}
	switch n {
	case "SQLCODE!=0", "SQLCODE":
		return SQLCodeZero
	case "SQLCODE==0":
		return SQLCodeZeroInverted
	case "SQLCODE==NO_DATA_FOUND", "SQLCODE==1403":
		return SQLCodeNoData
	case "SQLCODE!=NO_DATA_FOUND", "SQLCODE!=1403":
		return SQLCodeNotNoData
	case "SQLCODE!=0&&SQLCODE!=NO_DATA_FOUND",
		"SQLCODE!=NO_DATA_FOUND&&SQLCODE!=0",
		"SQLCODE!=0&&SQLCODE!=1403",
		"SQLCODE!=1403&&SQLCODE!=0":
		return SQLCodeTolerant
	}
	return NotSQLCode
}

// IsDebugCond reports the legacy debug-level gate (`DEBUG_MSG_LVL_3`,
// `DEBUG_MSG_LVL_5`, ...), which becomes the Python logger's own level test.
// The number is a corpus-local verbosity level, so every form maps to the
// same DEBUG check rather than leaking an undefined Python identifier.
func IsDebugCond(text string) bool {
	n := strings.ToUpper(strings.Join(strings.Fields(text), ""))
	n = strings.ReplaceAll(n, "(", "")
	n = strings.ReplaceAll(n, ")", "")
	if i := strings.Index(n, "!="); i >= 0 {
		n = n[:i]
	}
	const prefix = "DEBUG_MSG_LVL_"
	if !strings.HasPrefix(n, prefix) {
		return false
	}
	suffix := strings.TrimPrefix(n, prefix)
	if suffix == "" {
		return false
	}
	for _, r := range suffix {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// renderCmp renders a comparison, including the string idioms.
func renderCmp(e *pred.Expr) Rendered {
	// strcmp(a, b) == 0 / != 0 → a == b / a != b on _text values. This is
	// the corpus's dominant string test; rendering it as an integer compare
	// would be wrong in Python (where strcmp does not exist).
	if e.L != nil && e.L.Kind == pred.KindCall && strings.EqualFold(e.L.Name, "strcmp") &&
		e.R != nil && e.R.Kind == pred.KindLit && strings.TrimSpace(e.R.Text) == "0" &&
		(e.Op == "==" || e.Op == "!=") {
		out := Rendered{}
		var parts [2]string
		if len(e.L.Args) == 2 {
			a := renderStrcmpSide(e.L.Args[0])
			b := renderStrcmpSide(e.L.Args[1])
			out.add(a)
			out.add(b)
			parts[0], parts[1] = a.Text, b.Text
			out.Text = parts[0] + " " + e.Op + " " + parts[1]
			return out
		}
	}
	l := renderOperand(e.L)
	r := renderOperand(e.R)
	var out Rendered
	out.add(l)
	out.add(r)
	switch {
	case e.Op == "==" && r.Text == "None":
		out.Text = l.Text + " is None"
	case e.Op == "!=" && r.Text == "None":
		out.Text = l.Text + " is not None"
	default:
		out.Text = l.Text + " " + e.Op + " " + r.Text
	}
	return out
}

func renderPair(args []string) ([]string, Rendered) {
	var out Rendered
	parts := make([]string, 0, len(args))
	for _, a := range args {
		r := RenderExprText(a)
		out.add(r)
		parts = append(parts, r.Text)
	}
	return parts, out
}

// renderStrcmpSide renders one strcmp operand. A string/char literal is
// already a Python str and must not be wrapped in _text: `_text("*")` is
// valid but reads as if the literal could be None.
func renderStrcmpSide(text string) Rendered {
	e := ParseExpr(text)
	r := RenderExpr(&e)
	if e.Kind == ExprLit {
		return r
	}
	r.Text = "_text(" + r.Text + ")"
	return r
}

// renderOperand renders one side of a comparison.
func renderOperand(e *pred.Expr) Rendered {
	if e == nil {
		return Rendered{Text: "None"}
	}
	switch e.Kind {
	case pred.KindIdent:
		return renderIdent(e.Name)
	case pred.KindLit:
		return Rendered{Text: normalizeLit(e.Text)}
	case pred.KindCall:
		return renderPredCall(e.Name, e.Args)
	case pred.KindRaw:
		return RenderExprText(e.Text)
	default:
		return RenderCond(e)
	}
}

// RenderCondOperand renders one side of a comparison. It is exported for the
// service emitter's loop recogniser, which reads the condition tree directly.
func RenderCondOperand(e *pred.Expr) Rendered { return renderOperand(e) }

func renderIdent(name string) Rendered {
	switch strings.ToUpper(name) {
	case "NULL":
		return Rendered{Text: "None"}
	case "TRUE":
		return Rendered{Text: "True"}
	case "FALSE":
		return Rendered{Text: "False"}
	case "SQLCODE":
		// The service keeps the success-path value (0) so log arguments that
		// report SQLCODE stay numeric. Guard conditions are intercepted by
		// the emitter before this renderer sees them.
		return Rendered{Text: "_sqlcode"}
	}
	return Rendered{Text: PyName(name)}
}

func normalizeLit(text string) string {
	if strings.EqualFold(strings.TrimSpace(text), "NULL") {
		return "None"
	}
	return strings.TrimSpace(text)
}

func renderPredCall(name string, args []string) Rendered {
	switch strings.ToLower(name) {
	case "tpinit", "tpopen", "tpclose", "tpterm", "tpbegin", "tpcommit", "tpabort":
		return Rendered{Text: "0"}
	case "tuxgetenv":
		parts, out := renderPair(args)
		if len(parts) == 1 {
			out.Text = "os.environ.get(" + parts[0] + ")"
		}
		return out
	case "strcmp":
		if len(args) == 2 {
			a := renderStrcmpSide(args[0])
			b := renderStrcmpSide(args[1])
			var out Rendered
			out.add(a)
			out.add(b)
			out.Text = a.Text + " != " + b.Text
			return out
		}
	case "strlen":
		parts, out := renderPair(args)
		if len(parts) == 1 {
			out.Text = "len(_text(" + parts[0] + "))"
		}
		return out
	}
	parts, out := renderPair(args)
	out.Text = PyName(name) + "(" + strings.Join(parts, ", ") + ")"
	out.todo("call in condition: " + name)
	return out
}

// RenderExpr renders an expression tree. Nested binary expressions are
// parenthesised: C and Python agree on the operators' relative precedence,
// but not on every operand's integer division / comparison behaviour, and a
// changed grouping is a changed program.
func RenderExpr(e *Expr) Rendered {
	if e == nil {
		return Rendered{Text: "None"}
	}
	switch e.Kind {
	case ExprIdent:
		return renderIdent(e.Name)
	case ExprLit:
		return Rendered{Text: normalizeLit(e.Text)}
	case ExprIndex:
		// sqlca.sqlerrd[2] is the row count of the statement just executed.
		// The repository returns that count; the service keeps it in
		// _rowcount, so the legacy spelling maps to a real value. Detect it
		// before rendering the base, or the base's struct-member degrade
		// leaves a false TODO on a value that is fully translated.
		if e.L != nil && e.L.Kind == ExprMember && e.L.L != nil &&
			e.L.L.Kind == ExprIdent && strings.EqualFold(e.L.L.Name, "sqlca") &&
			strings.EqualFold(e.L.Name, "sqlerrd") && len(e.Args) > 0 {
			idx := RenderExpr(&e.Args[0])
			if idx.OK() && idx.Text == "2" {
				return Rendered{Text: "_rowcount"}
			}
			if idx.OK() && idx.Text == "5" {
				return Rendered{Text: "_sqlcode"}
			}
		}
		base := RenderExpr(e.L)
		var out Rendered
		out.add(base)
		idx := "0"
		if len(e.Args) > 0 {
			r := RenderExpr(&e.Args[0])
			out.add(r)
			idx = r.Text
		}
		out.Text = base.Text + "[" + idx + "]"
		return out
	case ExprMember:
		base := RenderExpr(e.L)
		var out Rendered
		out.add(base)
		// Pro*C varchar/array fields are scalar strings in Python. Dropping
		// `.arr` is what makes `sql_mf_unb_folio.arr` the same local the row
		// unpack assigned, instead of an attribute on a string.
		switch strings.ToLower(e.Name) {
		case "arr":
			out.Text = base.Text
		case "len":
			out.Text = "len(_text(" + base.Text + "))"
		default:
			if e.L != nil && e.L.Kind == ExprIdent && strings.EqualFold(e.L.Name, "sqlca") &&
				strings.EqualFold(e.Name, "sqlcode") {
				out.Text = "_sqlcode"
				return out
			}
			out.Text = base.Text + "." + PyName(e.Name)
			out.todo("struct member: " + e.Name)
		}
		return out
	case ExprCall:
		return renderCallExpr(e)
	case ExprCast:
		inner := RenderExpr(e.L)
		typename := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(e.Name), "*", ""))
		switch strings.TrimSpace(typename) {
		case "CHAR", "VARCHAR", "TEXT":
			out := inner
			out.Text = "_text(" + inner.Text + ")"
			return out
		case "INT", "LONG", "SHORT", "UNSIGNED", "SIZE_T":
			out := inner
			out.Text = "int(" + inner.Text + ")"
			return out
		case "DOUBLE", "FLOAT":
			out := inner
			out.Text = "float(" + inner.Text + ")"
			return out
		}
		// Other casts (a Tuxedo struct pointer, a driver handle) carry no
		// Python meaning; the value flows through unchanged.
		return inner
	case ExprUnary:
		inner := RenderExpr(e.L)
		switch e.Op {
		case "!":
			inner.Text = "not (" + inner.Text + ")"
		case "&", "*":
			// Address-of and dereference have no Python meaning: the Pro*C
			// host variable is already the value. Dropping the operator is
			// the faithful projection; keeping it emits `&(x)`, which is not
			// Python. The enclosing call is still a seam/TODO, so this does
			// not hide the construct.
			return inner
		case "++", "--":
			inner.todo("prefix " + e.Op)
		default:
			inner.Text = e.Op + "(" + inner.Text + ")"
		}
		return inner
	case ExprBinary:
		l := RenderExpr(e.L)
		r := RenderExpr(e.R)
		var out Rendered
		out.add(l)
		out.add(r)
		op := e.Op
		switch op {
		case "&&":
			op = "and"
		case "||":
			op = "or"
		}
		out.Text = "(" + l.Text + " " + op + " " + r.Text + ")"
		return out
	case ExprAssign:
		l := RenderExpr(e.L)
		r := RenderExpr(e.R)
		var out Rendered
		out.add(l)
		out.add(r)
		out.Text = l.Text + " " + e.Op + " " + r.Text
		return out
	case ExprTernary:
		cond := RenderExpr(e.L)
		var out Rendered
		out.add(cond)
		then := "None"
		unless := "None"
		if len(e.Args) > 0 {
			r := RenderExpr(&e.Args[0])
			out.add(r)
			then = r.Text
		}
		if len(e.Args) > 1 {
			r := RenderExpr(&e.Args[1])
			out.add(r)
			unless = r.Text
		}
		out.Text = "(" + then + " if " + cond.Text + " else " + unless + ")"
		return out
	default: // ExprRaw
		// The expression parser already failed, so there is no tree to
		// render. Keep the source spelling but mark it opaque.
		return Rendered{Text: "None", TODOs: []string{"expression: " + e.Text}}
	}
}

func renderCallExpr(e *Expr) Rendered {
	args := make([]string, 0, len(e.Args))
	var out Rendered
	for i := range e.Args {
		r := RenderExpr(&e.Args[i])
		out.add(r)
		args = append(args, r.Text)
	}
	name := strings.ToLower(e.Name)
	switch name {
	case "tpalloc":
		// Tuxedo's opaque buffer has no Python equivalent, but the source
		// only tests it for NULL. A fresh object keeps that test meaningful.
		out.Text = "object()"
		return out
	case "tpinit", "tpopen", "tpclose", "tpterm", "tpbegin", "tpcommit", "tpabort":
		// The router owns connection and transaction lifecycle; the legacy
		// ATMI call succeeded on every path the converted service keeps.
		out.Text = "0"
		return out
	case "tpinitneed":
		out.Text = "0"
		return out
	case "tpfree":
		out.Text = "None"
		return out
	case "tuxgetenv":
		if len(args) == 0 {
			out.Text = "None"
			return out
		}
		out.Text = "os.environ.get(" + args[0] + ")"
		return out
	case "strcmp":
		if len(args) == 2 {
			out.Text = "(0 if _text(" + args[0] + ") == _text(" + args[1] + ") else 1)"
			out.todo("strcmp used as an integer")
			return out
		}
	case "strlen":
		if len(args) == 1 {
			out.Text = "len(_text(" + args[0] + "))"
			return out
		}
	case "atoi", "atol":
		if len(args) == 1 {
			out.Text = "_number(" + args[0] + ")"
			return out
		}
	case "atof":
		if len(args) == 1 {
			out.Text = "float(_number(" + args[0] + "))"
			out.todo("atof: fractional text is truncated by _number")
			return out
		}
	case "rtrim":
		if len(args) == 1 {
			out.Text = "_text(" + args[0] + ").rstrip()"
			return out
		}
	case "toupper", "tolower":
		if len(args) == 1 {
			out.Text = "_text(" + args[0] + ")." + name + "()"
			return out
		}
	case "abs":
		if len(args) == 1 {
			out.Text = "abs(" + args[0] + ")"
			return out
		}
	}
	out.Text = PyName(e.Name) + "(" + strings.Join(args, ", ") + ")"
	out.todo("call: " + e.Name)
	return out
}

// CFmt converts a C printf format to the subset Python's logging/`%`
// understands: length modifiers disappear, everything else is preserved.
var cFmt = regexp.MustCompile(`%([-+ 0#]*[0-9]*(?:\.[0-9]+)?)(?:hh|h|ll|l|L|z|j|t)?([diouxXeEfFgGcs])`)

// Format converts a C format string to Python's `%` spelling.
func Format(s string) string {
	return cFmt.ReplaceAllString(s, "%$1$2")
}

// FormatArgs renders call arguments to Python text, keeping format strings
// as PyString literals.
func FormatArgs(args []*Expr) (string, []string) {
	parts := make([]string, 0, len(args))
	var todos []string
	for _, a := range args {
		r := RenderExpr(a)
		todos = append(todos, r.TODOs...)
		parts = append(parts, r.Text)
	}
	return strings.Join(parts, ", "), todos
}

// LiteralString returns the Go string value of a C string literal, or false
// when the expression is not a plain double-quoted literal.
func LiteralString(e *Expr) (string, bool) {
	if e == nil || e.Kind != ExprLit {
		return "", false
	}
	t := strings.TrimSpace(e.Text)
	if len(t) < 2 || t[0] != '"' || t[len(t)-1] != '"' {
		return "", false
	}
	if v, err := strconv.Unquote(t); err == nil {
		return v, true
	}
	return t[1 : len(t)-1], true
}

// LiteralText accepts both C string literals and char literals. A one-letter
// `'U'` is the shape a legacy flag constant takes; treat its content as the
// value so a seam can branch on it.
func LiteralText(e *Expr) (string, bool) {
	if v, ok := LiteralString(e); ok {
		return v, true
	}
	if e == nil || e.Kind != ExprLit {
		return "", false
	}
	t := strings.TrimSpace(e.Text)
	if len(t) >= 2 && t[0] == '\'' && t[len(t)-1] == '\'' {
		return t[1 : len(t)-1], true
	}
	return "", false
}
