// Same-file helper signatures (user directive 2026-09-17): a fn_* function
// defined in the main file itself is a helper, not session plumbing — it
// converts as a KindFnHelper unit (controller/fns.go), and its caller calls
// the generated method. Two independent LLM seams must agree on the method
// signature, so the signature is derived deterministically here and
// prescribed verbatim to both seams: the legacy parameter list in order,
// middleware-owned session params dropped, C types mapped to Go.
package plan

import (
	"strings"

	"tux-migration-tool/internal/common"
	scanner "tux-migration-tool/internal/tsscan"
)

// FnParam is one deterministic Go parameter of a converted helper. Name
// stays the legacy spelling so the helper body (whose view carries the
// legacy locals verbatim) reads naturally.
type FnParam struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// localHelper is one same-file helper discovered by Build: its span, the
// deterministic signature, and the canonical query IDs its body owns.
type localHelper struct {
	name     string
	goName   string
	start    int
	end      int
	params   []FnParam
	paramIdx []int // kept params' original C declaration positions
	ret      string
	qids     []string
}

// helperDropParams are the middleware-owned identifiers a helper signature
// never carries: the Go middleware owns the service name, the session id,
// and the shared error buffers. Unlike the stub-arg scrub, the user id
// stays — it is a real input the helper may bind into SQL.
var helperDropParams = map[string]bool{
	"c_ServiceName": true, "c_errmsg": true, "c_err_msg": true,
	"errmsg": true, "err_msg": true,
	"li_session_id": true, "l_sssn_id": true, "DEF_USR": true, "DEF_SSSN": true,
}

// helperSignature derives a legacy helper's Go parameter list and return
// type from its declaration text: params in legacy order, session params
// dropped, C scalar/pointer types mapped (char*→string, long→int64,
// int→int, double→float64, pointers preserved). ok=false when the
// declaration cannot be read confidently — the caller keeps the fn's
// legacy drop/stub handling instead of guessing a signature.
func helperSignature(def scanner.FunctionDef, src string) ([]FnParam, string, bool) {
	params, _, ret, ok := helperSignatureDetailed(def, src)
	return params, ret, ok
}

// helperSignatureDetailed is helperSignature plus each kept parameter's
// original C declaration position. Callers bind a legacy call site's kept
// arguments positionally; keeping the positions means a signature that drops
// middleware arguments can still align its remaining parameters exactly.
func helperSignatureDetailed(def scanner.FunctionDef, src string) ([]FnParam, []int, string, bool) {
	lines := strings.Split(src, "\n")
	if def.StartLine < 1 || def.BodyStartLine <= def.StartLine || def.BodyStartLine > len(lines) {
		return nil, nil, "", false
	}
	decl := strings.Join(lines[def.StartLine-1:def.BodyStartLine-1], "\n")
	nameIdx := strings.Index(decl, def.Name)
	if nameIdx < 0 {
		return nil, nil, "", false
	}
	open := strings.Index(decl[nameIdx+len(def.Name):], "(")
	if open < 0 {
		return nil, nil, "", false
	}
	open += nameIdx + len(def.Name)
	content, _, ok := fnBalancedParens(decl, open)
	if !ok {
		return nil, nil, "", false
	}
	ret, ok := helperGoType(def.ReturnType)
	if !ok {
		return nil, nil, "", false
	}
	// A C struct returned by value has no Go value model in the legacy
	// corpus; the typed seam represents it as a pointer to the generated
	// models type. An explicit struct pointer keeps its single pointer.
	if strings.HasPrefix(ret, "models.") {
		ret = "*" + ret
	}
	var params []FnParam
	var indexes []int
	origIdx := 0
	for _, raw := range fnSplitTopCommas(content) {
		p := strings.TrimSpace(raw)
		if p == "" || strings.EqualFold(p, "void") {
			continue
		}
		p = strings.TrimSpace(strings.TrimPrefix(p, "const "))
		// Array declarations put the brackets after the parameter name
		// (`char c_id[19]`, `double d_val[4]`). Peel them before finding the
		// name — otherwise the trailing bound digits look like an ident.
		arrayDims := 0
		for {
			t := strings.TrimSpace(p)
			if !strings.HasSuffix(t, "]") {
				break
			}
			lb := strings.LastIndex(t, "[")
			if lb < 0 {
				return nil, nil, "", false
			}
			p = strings.TrimSpace(t[:lb])
			arrayDims++
		}
		name := fnLastIdent(p)
		if name == "" || name == p {
			return nil, nil, "", false // unnamed or malformed parameter
		}
		typ := strings.TrimSpace(p[:strings.LastIndex(p, name)])
		if typ == "" {
			return nil, nil, "", false
		}
		if helperDropParams[name] {
			origIdx++
			continue
		}
		gt, ok := helperGoType(typ)
		if !ok {
			return nil, nil, "", false
		}
		if gt == "" {
			return nil, nil, "", false // a void parameter is never a value
		}
		if arrayDims > 0 && gt != "string" {
			gt = strings.Repeat("[]", arrayDims) + gt
		}
		params = append(params, FnParam{Name: name, Type: gt})
		indexes = append(indexes, origIdx)
		origIdx++
	}
	return params, indexes, ret, true
}

// helperGoType maps a C declaration type to its Go spelling. Pointer depth
// is preserved for scalars; char pointers/arrays and varchar collapse to
// string (the value model the helper seam consumes); void maps to "".
func helperGoType(ctype string) (string, bool) {
	t := strings.TrimSpace(ctype)
	t = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(strings.TrimPrefix(t, "const ")), "const"))
	t = strings.TrimSpace(strings.TrimPrefix(t, "volatile "))
	t = strings.TrimSpace(strings.TrimSuffix(t, "const"))
	if i := strings.Index(t, "["); i >= 0 {
		t = strings.TrimSpace(t[:i])
	}
	ptr := 0
	for strings.HasSuffix(t, "*") {
		ptr++
		t = strings.TrimSpace(strings.TrimSuffix(t, "*"))
	}
	// Collapse C qualifier spacing so `struct   st_x` and `unsigned  long`
	// read the same as their single-space spellings.
	t = strings.Join(strings.Fields(t), " ")
	var base string
	if name, ok := cStructTypeName(t); ok {
		base = "models." + common.CamelGo(name)
		return strings.Repeat("*", ptr) + base, true
	}
	switch t {
	case "void":
		if ptr > 0 {
			return "", false
		}
		return "", true
	case "char", "varchar", "unsigned char", "signed char":
		base = "string"
	case "int", "short", "signed int", "signed short", "unsigned int", "unsigned short", "unsigned":
		base = "int"
	case "long", "long long", "signed long", "unsigned long", "unsigned long long":
		base = "int64"
	case "double":
		base = "float64"
	case "float":
		base = "float32"
	case "bool", "_Bool":
		base = "bool"
	case "time_t":
		base = "int64"
	default:
		return "", false
	}
	if base == "string" {
		return "string", true
	}
	return strings.Repeat("*", ptr) + base, true
}

// cStructTypeName extracts the tag from a C struct/union return or
// parameter type (`struct st_metric_row` → `st_metric_row`). The tag is
// lowercased to a single ident; anything with declarator punctuation is
// rejected so an unreadable declaration still takes the orphan path.
func cStructTypeName(t string) (string, bool) {
	for _, kw := range []string{"struct ", "union "} {
		if strings.HasPrefix(t, kw) {
			name := strings.TrimSpace(strings.TrimPrefix(t, kw))
			if name == "" || strings.ContainsAny(name, " *()[]{};,") {
				return "", false
			}
			for i := 0; i < len(name); i++ {
				if !isFnIdentByte(name[i]) {
					return "", false
				}
			}
			return name, true
		}
	}
	return "", false
}

// fnLastIdent returns the trailing Go-safe identifier of a declaration
// fragment ("" when it does not end in one).
func fnLastIdent(s string) string {
	s = strings.TrimSpace(s)
	end := len(s)
	for end > 0 && !isFnIdentByte(s[end-1]) {
		end--
	}
	start := end
	for start > 0 && isFnIdentByte(s[start-1]) {
		start--
	}
	return s[start:end]
}

func isFnIdentByte(b byte) bool {
	return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// fnBalancedParens returns the content between the paren at start and its
// matching close, honoring string/char literals.
func fnBalancedParens(s string, start int) (string, int, bool) {
	depth := 0
	inStr, inChar, esc := false, false, false
	for i := start; i < len(s); i++ {
		ch := s[i]
		switch {
		case esc:
			esc = false
		case inStr:
			if ch == '\\' {
				esc = true
			} else if ch == '"' {
				inStr = false
			}
		case inChar:
			if ch == '\\' {
				esc = true
			} else if ch == '\'' {
				inChar = false
			}
		case ch == '"':
			inStr = true
		case ch == '\'':
			inChar = true
		case ch == '(' || ch == '[' || ch == '{':
			depth++
		case ch == ')' || ch == ']' || ch == '}':
			depth--
			if depth == 0 {
				return s[start+1 : i], i, true
			}
		}
	}
	return "", 0, false
}

// fnSplitTopCommas splits on commas at bracket depth zero, honoring
// literals.
func fnSplitTopCommas(s string) []string {
	var parts []string
	depth := 0
	inStr, inChar, esc := false, false, false
	last := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case esc:
			esc = false
		case inStr:
			if ch == '\\' {
				esc = true
			} else if ch == '"' {
				inStr = false
			}
		case inChar:
			if ch == '\\' {
				esc = true
			} else if ch == '\'' {
				inChar = false
			}
		case ch == '"':
			inStr = true
		case ch == '\'':
			inChar = true
		case ch == '(' || ch == '[' || ch == '{':
			depth++
		case ch == ')' || ch == ']' || ch == '}':
			depth--
		case ch == ',' && depth == 0:
			parts = append(parts, s[last:i])
			last = i + 1
		}
	}
	return append(parts, s[last:])
}
