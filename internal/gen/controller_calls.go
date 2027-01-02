package gen

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"tux-migration-tool/internal/plan"
)

// detLocal is a Go local established by the deterministic controller body,
// most often the addressable variable behind a legacy pointer out-argument.
type detLocal struct {
	goName   string
	typ      string
	declared bool
}

// detResolver carries the provenance available at one point in a legacy body.
// It extends name-based request matching with call-site positional binding,
// row producers, helper parameters, literals, and C noise stripping.
type detResolver struct {
	reqByHost map[string]string
	byName    map[string]string
	producers map[string]detProducer
	declared  []string
	locals    map[string]detLocal
	// localOwners records which helper(s) declared each local host var, so
	// an omitted helper's out-param local is never reused or referenced by
	// an emitted helper/shaping/condition path.
	localOwners map[string]map[string]bool
	// allowedHelpers, when non-nil, restricts reuse of pre-existing locals
	// to helpers that are emitted (plus the current helper). nil = all.
	allowedHelpers map[string]bool
	// keepNames are the helper's kept legacy parameter names, so a
	// middleware-looking call argument is only dropped when the helper
	// signature actually did not keep it.
	keepNames map[string]bool
	// todoKind selects the stable walkreport message shape:
	// "request" → caller-side helper arg, "param" → nested helper arg.
	todoKind string
	goName   string
}

func newDetResolver(reqMap, byName map[string]string, producers map[string]detProducer, declared []string) *detResolver {
	return &detResolver{
		reqByHost:   reqMap,
		byName:      byName,
		producers:   producers,
		declared:    declared,
		locals:      map[string]detLocal{},
		localOwners: map[string]map[string]bool{},
	}
}

// ownerAllowed reports whether an existing local may be reused in this
// resolver pass: either it belongs to the current helper or its owners
// include an emitted helper.
func (r *detResolver) ownerAllowed(host string) bool {
	if r.allowedHelpers == nil {
		return true
	}
	owners := r.localOwners[host]
	if len(owners) == 0 {
		return true
	}
	if r.goName != "" && owners[r.goName] {
		return true
	}
	for owner := range owners {
		if r.allowedHelpers[owner] {
			return true
		}
	}
	return false
}

func (r *detResolver) setLocal(host, name, typ, owner string) {
	r.locals[host] = detLocal{goName: name, typ: typ, declared: true}
	if r.localOwners[host] == nil {
		r.localOwners[host] = map[string]bool{}
	}
	if owner != "" {
		r.localOwners[host][owner] = true
	}
}

func (r *detResolver) dropLocal(host string) {
	delete(r.locals, host)
	delete(r.localOwners, host)
}

// detMiddlewareArgNames mirrors the convert package's session-argument scrub.
// Kept parameter names win over this list, so c_user_id survives when a
// helper actually carries it (plan/helperDropParams preserves it).
var detMiddlewareArgNames = map[string]bool{
	"c_ServiceName": true, "c_errmsg": true, "c_err_msg": true,
	"errmsg": true, "err_msg": true, "c_user_id": true, "c_userid": true,
	"li_session_id": true, "l_sssn_id": true, "DEF_USR": true, "DEF_SSSN": true,
}

type detArgParts struct {
	addr    bool
	root    string
	literal string // non-empty when the whole argument is a literal
}

// parseCallSites finds every call to name in src (starting at baseLine),
// skipping comments and string/char literals, and returns the raw top-level
// argument text plus the call's absolute source line.
type detCallSite struct {
	line int
	args []string
}

func findDetCallSites(src string, baseLine int, name string) []detCallSite {
	if src == "" || name == "" {
		return nil
	}
	var out []detCallSite
	line := baseLine
	for i := 0; i < len(src); {
		c := src[i]
		if c == '\n' {
			line++
			i++
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '/' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '*' {
			i += 2
			for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
				if src[i] == '\n' {
					line++
				}
				i++
			}
			if i+1 < len(src) {
				i += 2
			}
			continue
		}
		if c == '"' || c == '\'' {
			q := c
			i++
			for i < len(src) {
				if src[i] == '\\' && i+1 < len(src) {
					i += 2
					continue
				}
				if src[i] == '\n' {
					line++
				}
				if src[i] == q {
					i++
					break
				}
				i++
			}
			continue
		}
		if c == '_' || unicode.IsLetter(rune(c)) {
			j := i
			for j < len(src) && (src[j] == '_' || unicode.IsLetter(rune(src[j])) || unicode.IsDigit(rune(src[j]))) {
				j++
			}
			if src[i:j] == name {
				k := j
				for k < len(src) && (src[k] == ' ' || src[k] == '\t' || src[k] == '\n') {
					k++
				}
				if k < len(src) && src[k] == '(' {
					content, closeIdx, ok := detBalancedParens(src, k)
					if ok {
						out = append(out, detCallSite{line: line, args: detSplitTopArgs(content)})
						// Preserve line count while skipping the body.
						line += strings.Count(src[k:closeIdx+1], "\n")
						i = closeIdx + 1
						continue
					}
				}
			}
			i = j
			continue
		}
		i++
	}
	return out
}

// detBalancedParens returns the content between the '(' at start and its
// matching ')', honoring literals and nested parens, plus the close index.
func detBalancedParens(s string, start int) (string, int, bool) {
	depth := 0
	inStr, inChar, esc := false, false, false
	for i := start; i < len(s); i++ {
		c := s[i]
		switch {
		case esc:
			esc = false
		case inStr:
			if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
		case inChar:
			if c == '\\' {
				esc = true
			} else if c == '\'' {
				inChar = false
			}
		case c == '"':
			inStr = true
		case c == '\'':
			inChar = true
		case c == '(':
			depth++
		case c == ')':
			depth--
			if depth == 0 {
				return s[start+1 : i], i, true
			}
		}
	}
	return "", 0, false
}

// detSplitTopArgs splits top-level call arguments on commas, respecting
// nesting and literals.
func detSplitTopArgs(s string) []string {
	var parts []string
	depth := 0
	inStr, inChar, esc := false, false, false
	last := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case esc:
			esc = false
		case inStr:
			if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
		case inChar:
			if c == '\\' {
				esc = true
			} else if c == '\'' {
				inChar = false
			}
		case c == '"':
			inStr = true
		case c == '\'':
			inChar = true
		case c == '(' || c == '[' || c == '{':
			depth++
		case c == ')' || c == ']' || c == '}':
			depth--
		case c == ',' && depth == 0:
			parts = append(parts, strings.TrimSpace(s[last:i]))
			last = i + 1
		}
	}
	if tail := strings.TrimSpace(s[last:]); tail != "" || len(parts) > 0 {
		parts = append(parts, tail)
	}
	return parts
}

// parseDetArg strips casts, address-of, .arr and subscripts from one C
// argument and classifies the remainder.
func parseDetArg(arg string) detArgParts {
	a := strings.TrimSpace(arg)
	// Strip block comments embedded in the argument.
	for {
		i := strings.Index(a, "/*")
		if i < 0 {
			break
		}
		j := strings.Index(a[i+2:], "*/")
		if j < 0 {
			break
		}
		a = strings.TrimSpace(a[:i] + " " + a[i+2+j+2:])
	}
	addr := false
	// Strip address-of operators and leading C casts in either order:
	// both `&(char *)` and `(char *)&x` occur in Pro*C call sites.
	for changed := true; changed; {
		changed = false
		a = strings.TrimSpace(a)
		if strings.HasPrefix(a, "&") {
			addr = true
			a = strings.TrimSpace(a[1:])
			changed = true
			continue
		}
		if strings.HasPrefix(a, "(") {
			closeIdx := -1
			depth := 0
			for i := 0; i < len(a); i++ {
				switch a[i] {
				case '(':
					depth++
				case ')':
					depth--
					if depth == 0 {
						closeIdx = i
					}
				}
				if closeIdx >= 0 {
					break
				}
			}
			if closeIdx >= 0 {
				inner := strings.TrimSpace(a[1:closeIdx])
				if looksLikeCast(inner) {
					a = strings.TrimSpace(a[closeIdx+1:])
					changed = true
				}
			}
		}
	}
	a = strings.TrimSpace(a)
	if a == "" {
		return detArgParts{addr: addr}
	}
	// Literal argument.
	if (strings.HasPrefix(a, "\"") && strings.HasSuffix(a, "\"")) ||
		(strings.HasPrefix(a, "'") && strings.HasSuffix(a, "'")) {
		if strings.HasPrefix(a, "'") {
			if goLit, ok := charLitToGoDet(a); ok {
				return detArgParts{addr: addr, literal: goLit}
			}
		}
		return detArgParts{addr: addr, literal: a}
	}
	if isDetNumber(a) {
		return detArgParts{addr: addr, literal: a}
	}
	// Strip .arr/.len and subscripts/member tails. `.arr` is Tuxedo's
	// varchar buffer; a struct member keeps its leading identifier only
	// because the generated models have no C struct layout.
	if j := strings.IndexAny(a, ".["); j > 0 {
		head := a[:j]
		tail := a[j:]
		if strings.HasPrefix(tail, ".arr") || strings.HasPrefix(tail, "[") || strings.HasPrefix(tail, ".") {
			a = head
		}
	}
	a = strings.TrimSpace(a)
	return detArgParts{addr: addr, root: a}
}

func looksLikeCast(s string) bool {
	if s == "" {
		return false
	}
	hasType := false
	for _, r := range s {
		switch {
		case unicode.IsLetter(r), r == '_':
			hasType = true
		case unicode.IsSpace(r), r == '*':
		default:
			return false
		}
	}
	return hasType
}

func isDetNumber(s string) bool {
	if s == "" {
		return false
	}
	dot := false
	for i, r := range s {
		if r == '.' && !dot {
			dot = true
			continue
		}
		if r == '-' && i == 0 {
			continue
		}
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func charLitToGoDet(s string) (string, bool) {
	t := strings.TrimSpace(s)
	if len(t) < 3 || t[0] != '\'' || t[len(t)-1] != '\'' {
		return "", false
	}
	body := t[1 : len(t)-1]
	if !strings.Contains(body, `\`) {
		return strconv.Quote(body), true
	}
	var out strings.Builder
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' {
			out.WriteByte(body[i])
			continue
		}
		i++
		if i >= len(body) {
			break
		}
		switch {
		case body[i] >= '0' && body[i] <= '7':
			// C octal escape: up to three octal digits, including the first
			// (\0, \12, \012). The old single-'0' arm left trailing digits
			// as literal text.
			j := i
			for j < len(body) && j < i+3 && body[j] >= '0' && body[j] <= '7' {
				j++
			}
			v, err := strconv.ParseUint(body[i:j], 8, 8)
			if err != nil {
				out.WriteByte(byte(v))
			} else {
				out.WriteByte(byte(v))
			}
			i = j - 1
		case body[i] == 'x':
			// C hex escape consumes all following hex digits (the value is
			// truncated to a byte for a char literal).
			j := i + 1
			for j < len(body) && isHexDigit(body[j]) {
				j++
			}
			if j == i+1 {
				out.WriteByte('x')
				continue
			}
			digits := body[i+1 : j]
			v, err := strconv.ParseUint(digits, 16, 64)
			if err != nil {
				// Very long escape: parse the low-order digits modulo 256.
				var b byte
				for k := 0; k < len(digits); k++ {
					b = b*16 + hexVal(digits[k])
				}
				out.WriteByte(b)
			} else {
				out.WriteByte(byte(v))
			}
			i = j - 1
		default:
			switch body[i] {
			case 'n':
				out.WriteByte('\n')
			case 'r':
				out.WriteByte('\r')
			case 't':
				out.WriteByte('\t')
			case 'b':
				out.WriteByte('\b')
			case 'f':
				out.WriteByte('\f')
			case 'v':
				out.WriteByte('\v')
			case 'a':
				out.WriteByte('\a')
			case '\\':
				out.WriteByte('\\')
			case '\'':
				out.WriteByte('\'')
			case '"':
				out.WriteByte('"')
			default:
				out.WriteByte(body[i])
			}
		}
	}
	return strconv.Quote(out.String()), true
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func hexVal(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10
	}
	return 0
}

// keepNamesMap is the kept-param set used when a hand-built plan carries no
// ParamIndexes (tests and older fixtures).
func keepNamesMap(h plan.FnHelper) map[string]bool {
	m := make(map[string]bool, len(h.Params))
	for _, p := range h.Params {
		m[p.Name] = true
	}
	return m
}

// bindKeptCallArgs returns one raw C argument per kept helper parameter.
// Exact positions are used when the plan carries ParamIndexes; otherwise the
// middleware-owned args are scrubbed and the survivors align positionally.
func bindKeptCallArgs(h plan.FnHelper, callArgs []string) []string {
	out := make([]string, len(h.Params))
	if len(h.ParamIndexes) == len(h.Params) && len(h.Params) > 0 {
		exact := true
		for _, idx := range h.ParamIndexes {
			if idx < 0 || idx >= len(callArgs) {
				exact = false
				break
			}
		}
		if exact {
			for i, idx := range h.ParamIndexes {
				out[i] = callArgs[idx]
			}
			return out
		}
	}
	kept := keepNamesMap(h)
	var survivors []string
	for _, raw := range callArgs {
		parts := parseDetArg(raw)
		if parts.literal == "" && !parts.addr && detMiddlewareArgNames[parts.root] && !kept[parts.root] {
			continue
		}
		survivors = append(survivors, raw)
	}
	for i := range out {
		if i < len(survivors) {
			out[i] = survivors[i]
		}
	}
	return out
}

// arg resolves one C argument to a Go expression for a helper parameter.
// Pointer out-params (&x) get a typed local declaration in pre and return
// &local; plain values resolve through request/row/local/literal provenance.
func (r *detResolver) arg(raw string, pr plan.FnParam, pre *[]string, todos map[string][]string) string {
	parts := parseDetArg(raw)
	if parts.literal != "" {
		return adaptDetArgType(parts.literal, pr.Type)
	}
	if parts.addr && parts.root != "" {
		host := normHost(parts.root)
		if loc, ok := r.locals[host]; ok {
			if r.ownerAllowed(host) {
				return "&" + loc.goName
			}
			// Owned only by a helper that will not be emitted: declare a
			// fresh local for this helper instead of referencing a dead one.
			r.dropLocal(host)
		}
		if strings.HasPrefix(pr.Type, "*") {
			elem := strings.TrimSpace(strings.TrimPrefix(pr.Type, "*"))
			if elem == "" {
				elem = "string"
			}
			name := detSafeLocalName(parts.root, r.locals)
			// Initialize from a known value when the legacy local was
			// seeded from the request/row; otherwise the Go zero value.
			decl := "var " + name + " " + elem
			if elem == "string" {
				if init, ok := r.resolvePlain(parts.root, plan.FnParam{Name: pr.Name, Type: elem}); ok && strings.HasPrefix(init, "request.") {
					decl += " = " + init
				}
			}
			*pre = append(*pre, decl)
			r.setLocal(host, name, elem, r.goName)
			return "&" + name
		}
		// The C declaration was `char*` and the helper signature flattened
		// it to string: pass the current value where one exists. The
		// out-parameter write cannot propagate through a string parameter;
		// that residual is accounted for by the helper-signature phase.
		if expr, ok := r.resolvePlain(parts.root, pr); ok {
			return expr
		}
		return r.unresolved(pr, raw, todos)
	}
	if parts.root != "" {
		if expr, ok := r.resolvePlain(parts.root, pr); ok {
			return expr
		}
		return r.unresolved(pr, raw, todos)
	}
	return r.unresolved(pr, raw, todos)
}

func adaptDetArgType(literal, typ string) string {
	switch strings.TrimSpace(typ) {
	case "string":
		if isDetNumber(literal) {
			return literal
		}
	case "*string":
		return "nil"
	}
	return literal
}

func (r *detResolver) resolvePlain(root string, pr plan.FnParam) (string, bool) {
	host := normHost(root)
	if host == "" {
		return "", false
	}
	if f := r.reqByHost[host]; f != "" {
		return "request." + f, true
	}
	if f := r.byName[strings.ToLower(root)]; f != "" {
		return "request." + f, true
	}
	if loc, ok := r.locals[host]; ok && r.ownerAllowed(host) {
		return loc.goName, true
	}
	if name := detMatchIdent(root, r.declared); name != "" {
		return name, true
	}
	if prd, ok := r.producers[host]; ok {
		if expr := detProducerExpr(prd); expr != "" && (strings.TrimSpace(pr.Type) == "" || strings.TrimSpace(pr.Type) == "string") &&
			detProducerArgType(prd) == "string" {
			return expr, true
		}
		return "", false
	}
	return "", false
}

func (r *detResolver) unresolved(pr plan.FnParam, raw string, todos map[string][]string) string {
	// Preserve the two stable walkreport message shapes exactly.
	if r.todoKind == "param" {
		key := "helper:" + r.goName
		todos[key] = append(todos[key], fmt.Sprintf(
			"// tuxconv:TODO %s(%s): no helper-param provenance — zero value passed; LLM maps it", r.goName, pr.Name))
	} else {
		key := "helper:" + r.goName
		todos[key] = append(todos[key], fmt.Sprintf(
			"// tuxconv:TODO %s(%s): no request-field provenance — zero value passed; LLM maps it", r.goName, pr.Name))
	}
	return detZero(pr.Type)
}

func detSafeLocalName(root string, existing map[string]detLocal) string {
	base := strings.TrimSpace(root)
	if base == "" {
		base = "out"
	}
	var b strings.Builder
	for i, r := range base {
		ok := r == '_' || unicode.IsLetter(r) || (i > 0 && unicode.IsDigit(r))
		if ok {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	name := b.String()
	if name == "" || unicode.IsDigit(rune(name[0])) {
		name = "v_" + name
	}
	switch name {
	case "break", "default", "func", "interface", "select", "case", "defer",
		"go", "map", "struct", "chan", "else", "goto", "package", "switch",
		"const", "fallthrough", "if", "range", "type", "continue", "for",
		"import", "return", "var":
		name += "Val"
	}
	used := func(n string) bool {
		for _, loc := range existing {
			if loc.goName == n {
				return true
			}
		}
		return false
	}
	if !used(name) {
		return name
	}
	for i := 2; ; i++ {
		cand := fmt.Sprintf("%s%d", name, i)
		if !used(cand) {
			return cand
		}
	}
}
