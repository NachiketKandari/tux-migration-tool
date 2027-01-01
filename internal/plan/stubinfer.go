// Typed stub signature inference (P1 typed seams): unresolved external fns
// are represented as typed package-level seams, never variadic `...any`
// panic placeholders. The signature comes from a readable prototype in the
// source when one exists, otherwise from the call-site argument shapes plus
// the IR's host-variable declarations. Inference is deliberately best-effort
// and deterministic: unknown types default to string (the corpus's char*
// convention), unknown return types default to the legacy int status, and
// zero-argument call sites produce a zero-argument typed seam.
package plan

import (
	"regexp"
	"strings"

	"tux-migration-tool/internal/common"
	"tux-migration-tool/internal/ir"
)

// stubEndpoints lists the endpoints whose condition span contains one of
// fn's call sites (the Stub.Endpoints attribution Build has always carried).
func stubEndpoints(fn ir.ExternalFn, endpoints []Endpoint, cond func(Endpoint) (*ir.Condition, error)) []string {
	var out []string
	for _, e := range endpoints {
		if c, err := cond(e); err == nil && callsiteIn(fn.Callsites, c) {
			out = append(out, e.Name)
		}
	}
	return out
}

// InferStub fills a Stub's typed seam fields from a readable prototype in
// src, else from the call-site lines' argument shapes and the IR's host
// declarations. It is the single deterministic inference shared by Build and
// BuildFnLib; stubsynth reads the same fields instead of re-inferring a
// possibly different signature.
func InferStub(st *Stub, src string, main *ir.File, callsites []int) {
	if st == nil {
		return
	}
	lines := strings.Split(src, "\n")
	hostIdx := hostVarIndex(main)
	params, ret, fromProto := prototypeSignature(src, lines, st.Fn)
	if !fromProto {
		params = inferStubParamsFromCalls(lines, callsites, st.Fn, hostIdx)
		ret = "int"
		if raw := strings.TrimSpace(protoReturnRaw(src, lines, st.Fn)); raw != "" && strings.Contains(raw, "void") {
			ret = ""
		}
	}
	if fromProto && ret == "" && !strings.Contains(protoReturnRaw(src, lines, st.Fn), "void") {
		// A prototype whose return failed to map keeps the legacy status
		// contract when it was not explicitly void.
		ret = "int"
	}
	st.GoName = common.CamelLowerGo(st.Fn)
	st.Params = params
	st.Return = ret
	st.Signature = FormatStubSignature(st.GoName, params, ret)
	st.Typed = true
	st.Kind = classifyStubKind(st.Fn, src, callsites)
}

// FormatStubSignature renders the canonical typed declaration used in
// prompts and template comments.
func FormatStubSignature(goName string, params []FnParam, ret string) string {
	parts := make([]string, 0, len(params))
	for _, p := range params {
		parts = append(parts, p.Name+" "+p.Type)
	}
	sig := "func " + goName + "(" + strings.Join(parts, ", ") + ")"
	if ret != "" {
		sig += " " + ret
	}
	return sig
}

// prototypeSignature scans src for a C prototype of fn (`ret fn(args);`) and
// maps it through the same C→Go type mapper the same-file helper signatures
// use. fromProto=false means no prototype could be read confidently.
func prototypeSignature(src string, lines []string, fn string) ([]FnParam, string, bool) {
	pat := regexp.MustCompile(`(?m)(?:^|[;{}])\s*((?:extern\s+|static\s+|inline\s+)*[A-Za-z_][A-Za-z0-9_\s\*]*?)\s+` + regexp.QuoteMeta(fn) + `\s*\(([^;{}]*)\)\s*;`)
	m := pat.FindStringSubmatch(src)
	if m == nil {
		return nil, "", false
	}
	rawRet := strings.TrimSpace(m[1])
	for _, kw := range []string{"extern ", "static ", "inline "} {
		rawRet = strings.TrimSpace(strings.TrimPrefix(rawRet, kw))
	}
	if rawRet == "" {
		return nil, "", false
	}
	ret, ok := helperGoType(rawRet)
	if !ok {
		return nil, "", false
	}
	if ret != "" && strings.HasPrefix(ret, "models.") {
		ret = "*" + ret
	}
	params, ok := parseProtoParams(m[2])
	if !ok {
		return nil, "", false
	}
	return params, ret, true
}

// protoReturnRaw recovers the raw prototype return type when the mapped
// return is ambiguous (void vs unreadable) — used only to keep the legacy
// int status default off explicit void declarations.
func protoReturnRaw(src string, lines []string, fn string) string {
	pat := regexp.MustCompile(`(?m)(?:^|[;{}])\s*((?:extern\s+|static\s+|inline\s+)*[A-Za-z_][A-Za-z0-9_\s\*]*?)\s+` + regexp.QuoteMeta(fn) + `\s*\(([^;{}]*)\)\s*;`)
	m := pat.FindStringSubmatch(src)
	if m == nil {
		return ""
	}
	return strings.TrimSpace(m[1])
}

// parseProtoParams parses a prototype parameter list, accepting both named
// declarations (`char *c_name`) and type-only ones (`char *` → p0).
func parseProtoParams(content string) ([]FnParam, bool) {
	var params []FnParam
	used := map[string]bool{}
	origIdx := 0
	for _, raw := range fnSplitTopCommas(content) {
		p := strings.TrimSpace(raw)
		if p == "" || strings.EqualFold(p, "void") {
			continue
		}
		p = strings.TrimSpace(strings.TrimPrefix(p, "const "))
		arrayDims := 0
		for {
			t := strings.TrimSpace(p)
			if !strings.HasSuffix(t, "]") {
				break
			}
			lb := strings.LastIndex(t, "[")
			if lb < 0 {
				return nil, false
			}
			p = strings.TrimSpace(t[:lb])
			arrayDims++
		}
		name, typ := "", ""
		// Named form: a trailing identifier that is not itself a type word.
		last := fnLastIdent(p)
		if last != "" && last != p && !isCTypeWord(last) {
			if idx := strings.LastIndex(p, last); idx > 0 {
				if gt, ok := helperGoType(strings.TrimSpace(p[:idx])); ok && gt != "" {
					name, typ = last, gt
				}
			}
		}
		// Type-only form (unnamed prototype parameter).
		if typ == "" {
			if gt, ok := helperGoType(p); ok && gt != "" {
				name, typ = "p"+itoa(origIdx), gt
			}
		}
		if helperDropParams[name] {
			origIdx++
			continue
		}
		if typ == "" {
			// A parameter type we cannot map makes the whole prototype
			// unreadable: falling back to call-site inference is safer than
			// silently dropping the parameter and returning a wrong arity.
			return nil, false
		}
		if arrayDims > 0 && typ != "string" {
			typ = strings.Repeat("[]", arrayDims) + typ
		}
		if used[name] || !validGoIdent(name) {
			name = "p" + itoa(origIdx)
		}
		used[name] = true
		params = append(params, FnParam{Name: name, Type: typ})
		origIdx++
	}
	return params, true
}

func isCTypeWord(s string) bool {
	switch s {
	case "void", "char", "int", "long", "short", "double", "float", "unsigned", "signed", "const", "struct", "union", "bool", "varchar", "time_t":
		return true
	}
	return false
}

func validGoIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isFnIdentByte(s[i]) {
			return false
		}
	}
	return true
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// inferStubParamsFromCalls derives parameters from the call site with the
// most arguments (overloads do not exist in the corpus). No arguments means
// a zero-argument seam.
func inferStubParamsFromCalls(lines []string, callsites []int, fn string, hostIdx map[string]ir.HostVar) []FnParam {
	var best []string
	for _, ln := range callsites {
		if ln < 1 || ln > len(lines) {
			continue
		}
		args := extractPlanCallArgs(lines[ln-1], fn)
		if len(args) > len(best) {
			best = args
		}
	}
	if len(best) == 0 {
		return nil
	}
	var params []FnParam
	used := map[string]bool{}
	for i, raw := range best {
		if stubDropArgs[planNormalizeArg(raw)] {
			continue
		}
		name, typ := inferPlanParam(raw, i, hostIdx)
		if used[name] || !validGoIdent(name) {
			name = "p" + itoa(i)
		}
		used[name] = true
		params = append(params, FnParam{Name: name, Type: typ})
	}
	return params
}

// stubDropArgs mirrors convert's sessionArgNames: the middleware-owned
// identifiers the view's stripSessionArgs pass removes from unresolved-fn
// call sites. The typed stub signature must omit the same arguments so the
// rewritten call site and the seam agree on arity.
var stubDropArgs = map[string]bool{
	"c_ServiceName": true, "c_errmsg": true, "c_err_msg": true,
	"errmsg": true, "err_msg": true,
	"li_session_id": true, "l_sssn_id": true, "DEF_USR": true, "DEF_SSSN": true,
}

// planNormalizeArg mirrors convert.normalizeSeamTarget for the session-arg
// filter: strip a C cast, address-of, trailing comment, .arr and [index].
func planNormalizeArg(arg string) string {
	s := strings.TrimSpace(arg)
	if j := strings.Index(s, "/*"); j >= 0 {
		if k := strings.Index(s[j:], "*/"); k >= 0 {
			s = s[:j] + s[j+k+2:]
		}
	}
	s = strings.TrimSpace(s)
	for strings.HasPrefix(s, "(") {
		if end := strings.IndexByte(s, ')'); end > 0 {
			tail := strings.TrimSpace(s[end+1:])
			if strings.HasPrefix(tail, "&") || strings.HasPrefix(tail, "(") || tail != "" {
				s = tail
				continue
			}
		}
		break
	}
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "&")
	if j := strings.LastIndex(s, "."); j >= 0 && strings.HasSuffix(s, ".arr") {
		s = s[:j]
	}
	if j := strings.Index(s, "["); j >= 0 {
		s = s[:j]
	}
	// Keep the leading identifier only.
	s = strings.TrimSpace(s)
	end := 0
	for end < len(s) && isFnIdentByte(s[end]) {
		end++
	}
	return s[:end]
}

func inferPlanParam(raw string, i int, hostIdx map[string]ir.HostVar) (string, string) {
	t := strings.TrimSpace(raw)
	out := strings.HasPrefix(t, "&")
	base := planBaseIdent(t)
	name := "p" + itoa(i)
	if base != "" {
		name = common.CamelLowerGo(strings.ToLower(base))
	}
	typ := ""
	if h, ok := hostIdx[strings.ToLower(base)]; ok {
		typ = stubHostGoType(h)
	}
	if typ == "" {
		typ = guessPlanType(base, t)
	}
	if typ == "" {
		typ = "string"
	}
	if out && !strings.HasPrefix(typ, "*") && !strings.HasPrefix(typ, "[]") {
		typ = "*" + typ
	}
	return name, typ
}

func hostVarIndex(main *ir.File) map[string]ir.HostVar {
	idx := map[string]ir.HostVar{}
	if main == nil {
		return idx
	}
	for _, h := range main.HostVars {
		idx[strings.ToLower(h.Name)] = h
	}
	return idx
}

func stubHostGoType(h ir.HostVar) string {
	if h.GoHint != "" {
		switch h.GoHint {
		case "string", "int", "int64", "float64", "bool":
			if h.Array {
				return "[]" + h.GoHint
			}
			return h.GoHint
		}
	}
	ct := strings.TrimSpace(h.CType)
	if h.Array && !strings.Contains(ct, "[") {
		ct += "[]"
	}
	if gt, ok := helperGoType(ct); ok && gt != "" {
		return gt
	}
	return ""
}

func guessPlanType(base, raw string) string {
	t := strings.TrimSpace(raw)
	if len(t) >= 2 && ((t[0] == '"' && t[len(t)-1] == '"') || (t[0] == '\'' && t[len(t)-1] == '\'')) {
		return "string"
	}
	if isPlanNumLit(strings.TrimPrefix(t, "&")) {
		return "int64"
	}
	lb := strings.ToLower(base)
	switch {
	case strings.HasPrefix(lb, "c_"):
		return "string"
	case strings.HasPrefix(lb, "li_"), strings.HasPrefix(lb, "l_"):
		return "int64"
	case strings.HasPrefix(lb, "i_"), strings.HasPrefix(lb, "n_"):
		return "int"
	case strings.HasPrefix(lb, "d_"), strings.HasPrefix(lb, "f_"):
		return "float64"
	}
	return ""
}

func isPlanNumLit(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	s = strings.TrimLeft(s, "+-")
	dots := 0
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] >= '0' && s[i] <= '9':
		case s[i] == '.' && dots == 0:
			dots++
		default:
			return false
		}
	}
	return true
}

func planBaseIdent(arg string) string {
	s := strings.TrimSpace(arg)
	for strings.HasPrefix(s, "(") {
		if end := strings.IndexByte(s, ')'); end > 0 {
			s = strings.TrimSpace(s[end+1:])
		} else {
			break
		}
	}
	s = strings.TrimLeft(s, "& \t")
	end := 0
	for end < len(s) && isFnIdentByte(s[end]) {
		end++
	}
	return s[:end]
}

// extractPlanCallArgs returns the top-level call arguments for fn on line.
func extractPlanCallArgs(line, fn string) []string {
	pos := 0
	for {
		i := strings.Index(line[pos:], fn)
		if i < 0 {
			return nil
		}
		start := pos + i
		beforeOK := start == 0 || !isFnIdentByte(line[start-1])
		after := start + len(fn)
		afterOK := after >= len(line) || !isFnIdentByte(line[after])
		if !beforeOK || !afterOK {
			pos = after
			continue
		}
		open := strings.Index(line[after:], "(")
		if open < 0 {
			return nil
		}
		open += after
		content, _, ok := fnBalancedParens(line, open)
		if !ok {
			return nil
		}
		var out []string
		for _, raw := range fnSplitTopCommas(content) {
			if a := strings.TrimSpace(raw); a != "" {
				out = append(out, a)
			}
		}
		return out
	}
}

// classifyStubKind assigns the deterministic role vocabulary from the symbol
// name (and a light call-site scan): SQL-ish names are db, Tuxedo/I/O-ish
// names external, everything else pure.
func classifyStubKind(fn, src string, callsites []int) string {
	l := strings.ToLower(fn)
	for _, m := range []string{"sql", "select", "insert", "update", "delete", "merge", "query", "fetch", "cursor", "db", "lookup", "save", "store", "commit", "rollback"} {
		if strings.Contains(l, m) {
			return StubKindDB
		}
	}
	for _, m := range []string{"tp_", "_tp", "tpcall", "tuxedo", "fml", "svc", "send", "recv", "socket", "http", "file", "errlog", "userlog", "log"} {
		if strings.Contains(l, m) {
			return StubKindExternal
		}
	}
	lines := strings.Split(src, "\n")
	for _, ln := range callsites {
		if ln < 1 || ln > len(lines) {
			continue
		}
		line := lines[ln-1]
		for _, m := range []string{"tpcall", "tpacall", "Fadd32", "Fget32", "errlog", "userlog"} {
			if strings.Contains(line, m) {
				return StubKindExternal
			}
		}
		if strings.Contains(strings.ToUpper(line), "EXEC SQL") {
			return StubKindDB
		}
	}
	return StubKindPure
}
