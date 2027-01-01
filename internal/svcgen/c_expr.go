package svcgen

import (
	"regexp"
	"strconv"
	"strings"

	"tux-migration-tool/internal/pred"
	"tux-migration-tool/internal/pystmt"
)

type exprCtx struct {
	macros      map[string]string
	localFuncs  map[string]string
	buffers     map[string]bool
	globals     map[string]bool
	serviceName string
}

const maxMacroDepth = 16

const noDataFoundIdent = "NO" + "_DATA" + "_FOUND"

var (
	arrMemberText = regexp.MustCompile("([A-Za-z_][A-Za-z0-9_.]*(?:\\[[^\\]]*\\])*)\\.arr\\b")
	lenMemberText = regexp.MustCompile("([A-Za-z_][A-Za-z0-9_.]*(?:\\[[^\\]]*\\])*)\\.len\\b")
	rqstNameText  = regexp.MustCompile("\\brqst\\s*->\\s*name\\b")
	rqstDataText  = regexp.MustCompile("\\brqst\\s*->\\s*data\\b")
	sqlcaCodeText = regexp.MustCompile("\\bsqlca\\s*(?:\\.|->)\\s*sqlcode\\b")
)

func (c *exprCtx) renderExpr(e *pystmt.Expr) string {
	return c.renderExprDepth(e, 0)
}

func (c *exprCtx) renderExprDepth(e *pystmt.Expr, depth int) string {
	if e == nil {
		return "None"
	}
	switch e.Kind {
	case pystmt.ExprIdent:
		return c.renderIdent(e.Name, depth)
	case pystmt.ExprLit:
		return normalizeCLit(e.Text)
	case pystmt.ExprIndex:
		// sqlca.sqlerrd[2] is the row count of the statement just executed;
		// the generated body keeps it in _rowcount (see pystmt/render.go).
		if e.L != nil && e.L.Kind == pystmt.ExprMember && e.L.L != nil &&
			e.L.L.Kind == pystmt.ExprIdent && strings.EqualFold(e.L.L.Name, "sqlca") &&
			strings.EqualFold(e.L.Name, "sqlerrd") && len(e.Args) > 0 {
			idxExpr := &e.Args[0]
			if idxExpr.Kind == pystmt.ExprLit && strings.TrimSpace(idxExpr.Text) == "2" {
				return "_rowcount"
			}
			if idxExpr.Kind == pystmt.ExprLit && strings.TrimSpace(idxExpr.Text) == "5" {
				return "SQLCODE"
			}
		}
		base := c.renderExprDepth(e.L, depth)
		idx := "0"
		if len(e.Args) > 0 {
			idx = c.renderExprDepth(&e.Args[0], depth)
		}
		return base + "[" + idx + "]"
	case pystmt.ExprMember:
		return c.renderMember(e, depth)
	case pystmt.ExprCall:
		return c.renderCall(e.Name, e.Args, depth)
	case pystmt.ExprCast:
		return c.renderCast(e, depth)
	case pystmt.ExprUnary:
		return c.renderUnary(e, depth)
	case pystmt.ExprBinary:
		l := c.renderExprDepth(e.L, depth)
		r := c.renderExprDepth(e.R, depth)
		op := e.Op
		switch op {
		case "&&":
			op = "and"
		case "||":
			op = "or"
		}
		return "(" + l + " " + op + " " + r + ")"
	case pystmt.ExprAssign:
		l := c.renderExprDepth(e.L, depth)
		r := c.renderExprDepth(e.R, depth)
		return l + " " + e.Op + " " + r
	case pystmt.ExprTernary:
		cond := c.renderExprDepth(e.L, depth)
		then := "None"
		els := "None"
		if len(e.Args) > 0 {
			then = c.renderExprDepth(&e.Args[0], depth)
		}
		if len(e.Args) > 1 {
			els = c.renderExprDepth(&e.Args[1], depth)
		}
		return "(" + then + " if " + cond + " else " + els + ")"
	default:
		return c.renderRawText(e.Text, depth)
	}
}

func (c *exprCtx) renderIdent(name string, depth int) string {
	n := strings.TrimSpace(name)
	switch strings.ToUpper(n) {
	case "NULL":
		return "None"
	case "TRUE":
		return "True"
	case "FALSE":
		return "False"
	}
	switch n {
	case "SQLCODE", "Ferror32", "TPCODE", "tpurcode", "TPMSG", "SQLMSG", "LIBMSG", "TPSUCCESS", "TPFAIL", "TPESVCERR":
		return n
	case "FNOTPRES":
		// Pro*C/Tuxedo FNOTPRES is the absent-field Ferror32 value.
		return "FNOTPRESENT"
	case "SQLFULLMSG":
		// fn_eba_gen_lib.h expands SQLFULLMSG to the SQL error message.
		return "SQLMSG"
	case "FMLMSG":
		// FML error message text from the current Ferror32 value.
		return "_fstrerror32(Ferror32)"
	case "DEFMSG":
		return "DEFMSG"
	}
	if strings.EqualFold(n, noDataFoundIdent) {
		return "1403"
	}
	if pystmt.IsDebugCond(n) {
		return "logger.isEnabledFor(logging.DEBUG)"
	}
	if strings.HasPrefix(n, "FML_") {
		return strconv.Quote(n)
	}
	if c != nil && c.macros != nil {
		if val, ok := c.macros[n]; ok {
			return c.renderMacro(val, depth)
		}
	}
	if isAllCapsMacroLike(n) {
		return "0"
	}
	py := pystmt.PyName(n)
	if c != nil && c.globals != nil && c.globals[py] {
		return "self." + py
	}
	return py
}

func (c *exprCtx) renderMacro(raw string, depth int) string {
	if depth >= maxMacroDepth {
		return "0"
	}
	val := cleanMacroValue(raw)
	if val == "" {
		return "0"
	}
	if num, ok := normalizeNumberValue(val); ok {
		return num
	}
	if isSingleQuotedLiteral(val) {
		return val
	}
	parsed := pystmt.ParseExpr(val)
	if parsed.Kind != pystmt.ExprRaw {
		return c.renderExprDepth(&parsed, depth+1)
	}
	return c.renderRawText(val, depth+1)
}

func (c *exprCtx) renderMember(e *pystmt.Expr, depth int) string {
	base := c.renderExprDepth(e.L, depth)
	name := e.Name
	if strings.EqualFold(name, "arr") {
		return base
	}
	if strings.EqualFold(name, "len") {
		return "len(_text(" + base + "))"
	}
	if e.L != nil && e.L.Kind == pystmt.ExprIdent && strings.EqualFold(e.L.Name, "sqlca") && strings.EqualFold(name, "sqlcode") {
		return "SQLCODE"
	}
	if e.L != nil && e.L.Kind == pystmt.ExprIdent && strings.EqualFold(e.L.Name, "rqst") {
		switch {
		case strings.EqualFold(name, "name"):
			service := ""
			if c != nil {
				service = c.serviceName
			}
			return strconv.Quote(service)
		case strings.EqualFold(name, "data"):
			return "None"
		}
	}
	return base + "." + pystmt.PyName(name)
}

func (c *exprCtx) renderCast(e *pystmt.Expr, depth int) string {
	inner := c.renderExprDepth(e.L, depth)
	cleaned := strings.ReplaceAll(e.Name, "*", " ")
	fields := strings.Fields(strings.ToLower(cleaned))
	isChar := false
	isFloat := false
	isInt := false
	for _, f := range fields {
		switch f {
		case "char", "varchar", "text":
			isChar = true
		case "double", "float":
			isFloat = true
		case "int", "long", "short", "unsigned", "signed", "size_t":
			isInt = true
		}
	}
	if isChar {
		return "_text(" + inner + ")"
	}
	if isFloat {
		return "float(" + inner + ")"
	}
	if isInt {
		return "int(" + inner + ")"
	}
	return inner
}

func (c *exprCtx) renderUnary(e *pystmt.Expr, depth int) string {
	inner := c.renderExprDepth(e.L, depth)
	switch e.Op {
	case "!":
		return "not (" + inner + ")"
	case "&":
		// &char_array[i] is the address of element i; in string contexts
		// that is the suffix starting at i, not the single character.
		if l := unwrapCasts(e.L); l != nil && l.Kind == pystmt.ExprIndex {
			base := c.renderExprDepth(l.L, depth)
			idx := "0"
			if len(l.Args) > 0 {
				idx = c.renderExprDepth(&l.Args[0], depth)
			}
			return "_text(" + base + ")[" + idx + ":]"
		}
		return inner
	case "*", "++", "--":
		return inner
	default:
		return "(" + e.Op + inner + ")"
	}
}

func (c *exprCtx) renderExprs(args []pystmt.Expr, depth int) []string {
	out := make([]string, len(args))
	for i := range args {
		out[i] = c.renderExprDepth(&args[i], depth)
	}
	return out
}

func (c *exprCtx) renderStrSide(e *pystmt.Expr, rendered string, depth int) string {
	if e != nil && e.Kind == pystmt.ExprLit && isSingleQuotedLiteral(e.Text) {
		return rendered
	}
	if isSingleQuotedLiteral(rendered) {
		return rendered
	}
	return "_text(" + rendered + ")"
}

func (c *exprCtx) renderCall(name string, args []pystmt.Expr, depth int) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	rendered := c.renderExprs(args, depth)
	switch lower {
	case "strlen":
		if len(args) == 1 {
			return "len(_text(" + rendered[0] + "))"
		}
	case "strcmp":
		if len(args) == 2 {
			a := c.renderStrSide(&args[0], rendered[0], depth)
			b := c.renderStrSide(&args[1], rendered[1], depth)
			return "(0 if " + a + " == " + b + " else 1)"
		}
	case "strncmp":
		if len(args) == 3 {
			a := c.renderStrSide(&args[0], rendered[0], depth)
			b := c.renderStrSide(&args[1], rendered[1], depth)
			n := rendered[2]
			return "(0 if " + a + "[:" + n + "] == " + b + "[:" + n + "] else 1)"
		}
	case "atoi", "atol":
		if len(args) == 1 {
			return "_number(" + rendered[0] + ")"
		}
	case "atof":
		if len(args) == 1 {
			return "float(_number(" + rendered[0] + "))"
		}
	case "strstr":
		if len(args) == 2 {
			h := rendered[0]
			n := rendered[1]
			return "(_text(" + h + ")[_text(" + h + ").find(_text(" + n + ")):] if _text(" + h + ").find(_text(" + n + ")) >= 0 else \"\")"
		}
	case "rtrim":
		if len(args) == 1 {
			return "_text(" + rendered[0] + ").rstrip()"
		}
	case "toupper":
		if len(args) == 1 {
			return "_text(" + rendered[0] + ").upper()"
		}
	case "tolower":
		if len(args) == 1 {
			return "_text(" + rendered[0] + ").lower()"
		}
	case "abs":
		if len(args) == 1 {
			return "abs(" + rendered[0] + ")"
		}
	case "fstrerror32":
		if len(args) >= 1 {
			return "_fstrerror32(" + rendered[0] + ")"
		}
	case "fpresent", "fpresent32":
		if len(args) >= 2 {
			return "_present(" + rendered[0] + ", " + rendered[1] + ")"
		}
	case "tpalloc":
		return "_FmlBuffer()"
	case "tpfree":
		return "None"
	case "tpbegin", "tpcommit", "tpabort", "tpinit", "tpopen", "tpclose", "tpterm":
		return "0"
	case "fsizeof32", "sizeof":
		return "0"
	}
	if c != nil && c.localFuncs != nil {
		if mapped, ok := c.localFuncs[lower]; ok {
			return "self." + mapped + "(" + strings.Join(rendered, ", ") + ")"
		}
	}
	if strings.HasPrefix(lower, "fn_") {
		return "self._" + pystmt.PyName(strings.TrimSpace(name)) + "(" + strings.Join(rendered, ", ") + ")"
	}
	return pystmt.PyName(strings.TrimSpace(name)) + "(" + strings.Join(rendered, ", ") + ")"
}

func (c *exprCtx) renderStrArgText(text string) string {
	pe := pystmt.ParseExpr(text)
	rendered := c.renderExprDepth(&pe, 0)
	return c.renderStrSide(&pe, rendered, 0)
}

func (c *exprCtx) renderCond(e *pred.Expr, condText string) string {
	if e == nil {
		return "True"
	}
	switch e.Kind {
	case pred.KindOr, pred.KindAnd:
		join := " or "
		if e.Kind == pred.KindAnd {
			join = " and "
		}
		parts := make([]string, 0, len(e.Items))
		for i := range e.Items {
			parts = append(parts, "("+c.renderCond(&e.Items[i], "")+")")
		}
		if len(parts) == 0 {
			return "True"
		}
		return strings.Join(parts, join)
	case pred.KindNot:
		if e.Inner == nil {
			return "not (True)"
		}
		return "not (" + c.renderCond(e.Inner, "") + ")"
	case pred.KindCmp:
		return c.renderCmp(e)
	case pred.KindCall:
		args := make([]pystmt.Expr, 0, len(e.Args))
		for _, a := range e.Args {
			args = append(args, pystmt.ParseExpr(a))
		}
		return c.renderCall(e.Name, args, 0)
	case pred.KindLit:
		return normalizeCLit(e.Text)
	case pred.KindIdent:
		if pystmt.IsDebugCond(e.Name) {
			return "logger.isEnabledFor(logging.DEBUG)"
		}
		return c.renderIdent(e.Name, 0)
	case pred.KindRaw:
		text := strings.TrimSpace(e.Text)
		if text == "" {
			text = strings.TrimSpace(condText)
		}
		if text == "" {
			return "True"
		}
		return c.renderRawText(text, 0)
	}
	return "True"
}

func (c *exprCtx) renderCmp(e *pred.Expr) string {
	if e.L != nil && e.L.Kind == pred.KindCall && strings.EqualFold(e.L.Name, "strcmp") &&
		e.R != nil && e.R.Kind == pred.KindLit && strings.TrimSpace(e.R.Text) == "0" &&
		(e.Op == "==" || e.Op == "!=") && len(e.L.Args) == 2 {
		a := c.renderStrArgText(e.L.Args[0])
		b := c.renderStrArgText(e.L.Args[1])
		return a + " " + e.Op + " " + b
	}
	if e.R != nil && e.R.Kind == pred.KindCall && strings.EqualFold(e.R.Name, "strcmp") &&
		e.L != nil && e.L.Kind == pred.KindLit && strings.TrimSpace(e.L.Text) == "0" &&
		(e.Op == "==" || e.Op == "!=") && len(e.R.Args) == 2 {
		a := c.renderStrArgText(e.R.Args[0])
		b := c.renderStrArgText(e.R.Args[1])
		return a + " " + e.Op + " " + b
	}
	l := c.renderOperand(e.L)
	r := c.renderOperand(e.R)
	switch {
	case e.Op == "==" && r == "None":
		return l + " is None"
	case e.Op == "!=" && r == "None":
		return l + " is not None"
	default:
		return l + " " + e.Op + " " + r
	}
}

func (c *exprCtx) renderOperand(e *pred.Expr) string {
	if e == nil {
		return "None"
	}
	switch e.Kind {
	case pred.KindIdent:
		return c.renderIdent(e.Name, 0)
	case pred.KindLit:
		return normalizeCLit(e.Text)
	case pred.KindCall:
		args := make([]pystmt.Expr, 0, len(e.Args))
		for _, a := range e.Args {
			args = append(args, pystmt.ParseExpr(a))
		}
		return c.renderCall(e.Name, args, 0)
	case pred.KindRaw:
		return c.renderRawText(e.Text, 0)
	default:
		return c.renderCond(e, "")
	}
}

func (c *exprCtx) renderCondText(text string) string {
	text = cleanCondSource(text)
	pe := pred.Parse(text)
	if pe.Kind == pred.KindRaw {
		ee := pystmt.ParseExpr(text)
		if ee.Kind != pystmt.ExprRaw {
			return c.renderExpr(&ee)
		}
	}
	return c.renderCond(&pe, text)
}

// cleanCondSource removes C comments and simple pointer casts from a predicate
// before it reaches the condition parser. The parser has no comment/cast rule,
// so leaving either in place degrades the whole condition to raw C text, which
// then leaks `strcmp` and `/* ... */` into generated Python.
func cleanCondSource(text string) string {
	var b strings.Builder
	quote := byte(0)
	for i := 0; i < len(text); {
		ch := text[i]
		if quote != 0 {
			b.WriteByte(ch)
			if ch == 92 && i+1 < len(text) {
				b.WriteByte(text[i+1])
				i += 2
				continue
			}
			if ch == quote {
				quote = 0
			}
			i++
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			b.WriteByte(ch)
			i++
			continue
		}
		if ch == '/' && i+1 < len(text) && text[i+1] == '*' {
			end := strings.Index(text[i+2:], "*/")
			if end >= 0 {
				i = i + 2 + end + 2
			} else {
				i = len(text)
			}
			b.WriteByte(' ')
			continue
		}
		if ch == '/' && i+1 < len(text) && text[i+1] == '/' {
			for i < len(text) && text[i] != '\n' {
				i++
			}
			b.WriteByte(' ')
			continue
		}
		b.WriteByte(ch)
		i++
	}
	out := strings.TrimSpace(b.String())
	castRE := regexp.MustCompile(`\(\s*(?:const\s+)?(?:unsigned\s+|signed\s+)?(?:char|int|long|short|float|double|void|FBFR32|TPSVCINFO)\s*\*+\s*\)`)
	for {
		next := castRE.ReplaceAllString(out, "")
		if next == out {
			break
		}
		out = next
	}
	return strings.TrimSpace(out)
}

func (c *exprCtx) renderRawText(text string, depth int) string {
	t := strings.TrimSpace(cleanCondSource(text))
	if t == "" {
		return "None"
	}
	parsed := pystmt.ParseExpr(t)
	if parsed.Kind != pystmt.ExprRaw {
		return c.renderExprDepth(&parsed, depth)
	}
	// Translate comparison/string helpers that the expression parser did not
	// recognise (often a long mixed boolean expression). Replace innermost
	// calls first so nested calls render normally.
	for pass := 0; pass < 32; pass++ {
		changed := false
		for _, fn := range []string{"strcmp", "strncmp", "strlen", "atoi", "atol", "atof", "rtrim", "toupper", "tolower"} {
			start, end, _, inner, ok := findCallText(t, fn)
			if !ok {
				continue
			}
			args := pystmt.ParseArgs(inner)
			rendered := c.renderCall(fn, args, depth)
			t = strings.TrimSpace(t[:start] + rendered + t[end:])
			changed = true
			break
		}
		if !changed {
			break
		}
	}
	t = strings.ReplaceAll(t, "&&", " and ")
	t = strings.ReplaceAll(t, "||", " or ")
	t = strings.TrimSpace(t)
	if strings.HasPrefix(t, "!") && !strings.HasPrefix(t, "!=") {
		t = "not " + strings.TrimSpace(t[1:])
	}
	if strings.Contains(t, "->") || strings.Contains(t, ".arr") || strings.Contains(t, ".len") {
		t = c.rewriteMemberText(t)
	}
	return strings.TrimSpace(t)
}

func (c *exprCtx) rewriteMemberText(t string) string {
	t = arrMemberText.ReplaceAllString(t, "$1")
	service := ""
	if c != nil {
		service = c.serviceName
	}
	t = rqstNameText.ReplaceAllStringFunc(t, func(string) string {
		return strconv.Quote(service)
	})
	t = rqstDataText.ReplaceAllString(t, "None")
	t = sqlcaCodeText.ReplaceAllString(t, "SQLCODE")
	t = strings.ReplaceAll(t, "->", ".")
	t = lenMemberText.ReplaceAllString(t, "len(_text($1))")
	return t
}

func normalizeCLit(text string) string {
	t := strings.TrimSpace(text)
	if t == "" {
		return "None"
	}
	if strings.EqualFold(t, "NULL") {
		return "None"
	}
	if isSingleQuotedLiteral(t) {
		return t
	}
	if num, ok := normalizeNumberValue(t); ok {
		return num
	}
	return t
}

func normalizeNumberValue(s string) (string, bool) {
	t := strings.TrimSpace(s)
	if t == "" {
		return "", false
	}
	sign := ""
	if t[0] == '+' || t[0] == '-' {
		sign = string(t[0])
		t = strings.TrimSpace(t[1:])
		if t == "" {
			return "", false
		}
	}
	if len(t) >= 2 && t[0] == '0' && (t[1] == 'x' || t[1] == 'X') {
		i := 2
		for i < len(t) && isHexDigit(t[i]) {
			i++
		}
		if i == 2 {
			return "", false
		}
		if !onlySuffix(t[i:], "uUlL") {
			return "", false
		}
		return sign + t[:i], true
	}
	i := 0
	digits := 0
	for i < len(t) && t[i] >= '0' && t[i] <= '9' {
		i++
		digits++
	}
	if i < len(t) && t[i] == '.' {
		i++
		for i < len(t) && t[i] >= '0' && t[i] <= '9' {
			i++
			digits++
		}
	}
	if digits == 0 {
		return "", false
	}
	if i < len(t) && (t[i] == 'e' || t[i] == 'E') {
		j := i + 1
		if j < len(t) && (t[j] == '+' || t[j] == '-') {
			j++
		}
		k := j
		for j < len(t) && t[j] >= '0' && t[j] <= '9' {
			j++
		}
		if j > k {
			i = j
		}
	}
	if !onlySuffix(t[i:], "uUlLfF") {
		return "", false
	}
	return sign + t[:i], true
}

func onlySuffix(s, allowed string) bool {
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(allowed, s[i]) < 0 {
			return false
		}
	}
	return true
}

func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isSingleQuotedLiteral(s string) bool {
	t := strings.TrimSpace(s)
	if len(t) < 2 {
		return false
	}
	q := t[0]
	if q != byte(39) && q != '"' {
		return false
	}
	for i := 1; i < len(t); i++ {
		if t[i] == 92 {
			i++
			continue
		}
		if t[i] == q {
			return i == len(t)-1
		}
	}
	return false
}

func isAllCapsMacroLike(name string) bool {
	if name == "" {
		return false
	}
	hasLetter := false
	for i := 0; i < len(name); i++ {
		b := name[i]
		switch {
		case b >= 'A' && b <= 'Z':
			hasLetter = true
		case b >= '0' && b <= '9', b == '_':
		default:
			return false
		}
	}
	return hasLetter
}

func cleanMacroValue(raw string) string {
	var b strings.Builder
	inQuote := byte(0)
	for i := 0; i < len(raw); {
		ch := raw[i]
		if inQuote != 0 {
			b.WriteByte(ch)
			if ch == 92 && i+1 < len(raw) {
				b.WriteByte(raw[i+1])
				i += 2
				continue
			}
			if ch == inQuote {
				inQuote = 0
			}
			i++
			continue
		}
		if ch == '"' || ch == byte(39) {
			inQuote = ch
			b.WriteByte(ch)
			i++
			continue
		}
		if ch == '/' && i+1 < len(raw) && raw[i+1] == '*' {
			end := strings.Index(raw[i+2:], "*/")
			if end >= 0 {
				i = i + 2 + end + 2
			} else {
				i = len(raw)
			}
			b.WriteByte(' ')
			continue
		}
		if ch == '/' && i+1 < len(raw) && raw[i+1] == '/' {
			for i < len(raw) && raw[i] != 10 {
				i++
			}
			b.WriteByte(' ')
			continue
		}
		b.WriteByte(ch)
		i++
	}
	return strings.TrimSpace(b.String())
}
