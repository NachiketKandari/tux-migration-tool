package convert

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/printer"
	"go/token"
	"go/types"
	"regexp"
	"sort"
	"strings"

	"tux-migration-tool/internal/common"
	"tux-migration-tool/internal/plan"
	"tux-migration-tool/internal/telemetry"
)

// The seam's parse-only body gate (validateBody) let bodies through that
// parse but cannot compile: an unused local, a leaked legacy C identifier,
// a rune literal, or a missing terminal return only surfaces on a wired
// target's Tier B, which the local syntax-only runs skip entirely. The
// checks below close that gap stage-time, over the same synthetic wrap
// validateBody uses, so line numbers come back body-relative.

// parseBodyWrapped parses the wrapped body with object resolution and
// returns the method's block plus the prelude line offset.
func parseBodyWrapped(body string) (*token.FileSet, *ast.BlockStmt, int, bool) {
	wrapped := bodyParseWrap(body)
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "body.go", wrapped, 0)
	if err != nil {
		return nil, nil, 0, false // validateBody owns parse errors
	}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		return fset, fd.Body, wrapPrefixLines(wrapped, body), true
	}
	return nil, nil, 0, false
}

// unusedLocalErrs keeps go/types' declared-and-not-used findings for the
// body. Unresolvable imports (models, the store receiver) produce their own
// errors and are ignored; the compiler's unused rule is independent of
// them.
func unusedLocalErrs(body string) []string {
	wrapped := bodyParseWrap(body)
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "body.go", wrapped, 0)
	if err != nil {
		return nil
	}
	offset := wrapPrefixLines(wrapped, body)
	var errs []string
	conf := types.Config{
		Importer: importer.Default(),
		Error: func(err error) {
			var terr types.Error
			if !errors.As(err, &terr) || !strings.Contains(terr.Msg, "declared and not used") {
				return
			}
			errs = append(errs, fmt.Sprintf("line %d: %s", fset.Position(terr.Pos).Line-offset, terr.Msg))
		},
	}
	_, _ = conf.Check("controller", fset, []*ast.File{f}, nil)
	return errs
}

// repairUnusedLocals inserts the `_ = name` the compiler's declared-and-not-used
// rule demands. A local the model declares and never reads is not a translation
// defect worth a retry note: `_ = name` is already the pipeline's documented
// escape hatch for a value that must be kept, and this is the same go/types
// finding unusedLocalErrs reports — so the pipeline can own the shape instead
// of asking the model to. The statement lands directly after the declaration,
// the name counts as used, the body compiles, and the gate accepts the model's
// code on its first attempt.
//
// Conservative by construction: an insertion only happens at a statement
// boundary (end of line, or before a trailing comment). A `:=` that is an
// if/for/switch init has no legal insertion point of its own — placing one
// there would rewrite the wrapper header — so it is left for the gate, exactly
// as before. Parse failures and unresolved names return the body unchanged, so
// the repair can only ever remove a gate note, never add one. Idempotent: once
// `_ = x` is present, x is used and a second pass finds nothing.
func repairUnusedLocals(body string) string {
	wrapped := bodyParseWrap(body)
	base := strings.Index(wrapped, body)
	if base < 0 {
		return body
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "body.go", wrapped, 0)
	if err != nil {
		return body
	}
	var block *ast.BlockStmt
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
			block = fd.Body
			break
		}
	}
	if block == nil {
		return body
	}

	// Collect the compiler's unused-local findings (the same filter
	// unusedLocalErrs reports); the type checker's own Defs table then names
	// each one, with the message as the fallback.
	type finding struct {
		pos  token.Pos
		name string
	}
	var findings []finding
	info := &types.Info{Defs: map[*ast.Ident]types.Object{}}
	conf := types.Config{
		Importer: importer.Default(),
		Error: func(err error) {
			var terr types.Error
			if !errors.As(err, &terr) || !strings.Contains(terr.Msg, "declared and not used") {
				return
			}
			findings = append(findings, finding{pos: terr.Pos, name: unusedName(terr.Msg)})
		},
	}
	_, _ = conf.Check("controller", fset, []*ast.File{f}, info)
	if len(findings) == 0 {
		return body
	}
	byPos := make(map[token.Pos]string, len(info.Defs))
	for id := range info.Defs {
		byPos[id.Pos()] = id.Name
	}

	insertions := map[int][]string{}
	for _, fd := range findings {
		name := byPos[fd.pos]
		if name == "" {
			name = fd.name
		}
		if name == "" || name == "_" {
			continue
		}
		decl := deepestStmt(block, fd.pos)
		if decl == nil {
			continue
		}
		end := fset.Position(decl.End()).Offset
		if end < base || end > base+len(body) || !stmtBoundary(wrapped, end) {
			continue
		}
		insertions[end-base] = append(insertions[end-base],
			lineIndent(wrapped, fset.Position(decl.Pos()).Offset)+"_ = "+name)
	}
	if len(insertions) == 0 {
		return body
	}
	offsets := make([]int, 0, len(insertions))
	for off := range insertions {
		offsets = append(offsets, off)
	}
	sort.Ints(offsets)
	for i := len(offsets) - 1; i >= 0; i-- { // right-to-left keeps offsets valid
		off := offsets[i]
		body = body[:off] + "\n" + strings.Join(insertions[off], "\n") + body[off:]
	}
	return body
}

// unusedName extracts the identifier from go/types' "declared and not used: x".
func unusedName(msg string) string {
	const prefix = "declared and not used"
	i := strings.Index(msg, prefix)
	if i < 0 {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(msg[i+len(prefix):]), ":"))
}

// deepestStmt returns the innermost statement containing pos — the statement
// that declares the name. Inspect is pre-order, so the last statement whose
// span contains pos is the deepest.
func deepestStmt(root ast.Node, pos token.Pos) ast.Stmt {
	var best ast.Stmt
	ast.Inspect(root, func(n ast.Node) bool {
		if s, ok := n.(ast.Stmt); ok && s.Pos() <= pos && pos < s.End() {
			best = s
		}
		return true
	})
	return best
}

// stmtBoundary reports whether off ends a statement in wrapped: only
// whitespace to the end of the line, or a trailing comment. A `:=` that is an
// if/for/switch init is followed by `; …` and is deliberately not a boundary.
func stmtBoundary(wrapped string, off int) bool {
	i := off
	for i < len(wrapped) && (wrapped[i] == ' ' || wrapped[i] == '\t') {
		i++
	}
	if i >= len(wrapped) {
		return false
	}
	switch wrapped[i] {
	case '\n', '\r':
		return true
	}
	return strings.HasPrefix(wrapped[i:], "//") || strings.HasPrefix(wrapped[i:], "/*")
}

// lineIndent returns the leading whitespace of the line holding off.
func lineIndent(wrapped string, off int) string {
	start := off
	for start > 0 && wrapped[start-1] != '\n' {
		start--
	}
	i := start
	for i < len(wrapped) && (wrapped[i] == ' ' || wrapped[i] == '\t') {
		i++
	}
	return wrapped[start:i]
}

// nonConstFormatErrs rejects fmt.Errorf calls whose format argument is not
// a string literal: go vet (Tier B) fails those, and a variable containing
// format verbs corrupts the error. errors.New is the variable-message home.
func nonConstFormatErrs(body string) []string {
	fset, block, offset, ok := parseBodyWrapped(body)
	if !ok {
		return nil
	}
	var errs []string
	ast.Inspect(block, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Errorf" || len(call.Args) == 0 {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "fmt" {
			return true
		}
		if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
			return true
		}
		errs = append(errs, fmt.Sprintf("line %d: fmt.Errorf uses a non-constant format string — use errors.New(<message>) for a variable message",
			fset.Position(call.Pos()).Line-offset))
		return true
	})
	return errs
}

// runeLiteralErrs rejects rune literals: FML flags and status values are
// strings/ints in Go, and `cFlag == 'Y'` (a rune) never compares against a
// string — the classic transliteration slip.
func runeLiteralErrs(body string) []string {
	fset, block, offset, ok := parseBodyWrapped(body)
	if !ok {
		return nil
	}
	var errs []string
	ast.Inspect(block, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.CHAR {
			return true
		}
		errs = append(errs, fmt.Sprintf("line %d: rune literal %s — use a double-quoted string (\"Y\") or an int", fset.Position(lit.Pos()).Line-offset, lit.Value))
		return true
	})
	return errs
}

// fixRuneLiterals rewrites plain single-letter rune literals to their
// string form ('Y' → "Y") before the gates run: the Pro*C char-flag
// transliteration slip is mechanical, and making the model burn a retry on
// it is waste. Only 3-byte letter literals convert (escapes like '\n' and
// digit/symbol runes may be intentional int math), and never inside an
// arithmetic or index/slice expression — those stay for runeLiteralErrs to
// reject so the model decides string vs int. Parse failures pass through
// untouched (the parse gate owns them).
func fixRuneLiterals(body string) string {
	wrapped := bodyParseWrap(body)
	base := strings.Index(wrapped, body)
	if base < 0 {
		return body
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "body.go", wrapped, 0)
	if err != nil {
		return body
	}
	unsafePos := map[token.Pos]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.BinaryExpr:
			if isArithOp(x.Op) {
				markCharLits(x, unsafePos)
			}
		case *ast.IndexExpr:
			markCharLits(x.Index, unsafePos)
		case *ast.SliceExpr:
			// Missing bounds are legal Go (s[i:], s[:n], s[:]) and their
			// AST fields are nil — Inspect(nil) panics.
			if x.Low != nil {
				markCharLits(x.Low, unsafePos)
			}
			if x.High != nil {
				markCharLits(x.High, unsafePos)
			}
		}
		return true
	})
	type edit struct {
		start, end int
		text       string
	}
	var edits []edit
	ast.Inspect(f, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.CHAR || unsafePos[lit.Pos()] {
			return true
		}
		v := lit.Value
		if len(v) != 3 || !isASCIILetter(v[1]) {
			return true
		}
		off := fset.Position(lit.Pos()).Offset - base
		edits = append(edits, edit{start: off, end: off + len(v), text: `"` + string(v[1]) + `"`})
		return true
	})
	for i := len(edits) - 1; i >= 0; i-- { // right-to-left keeps offsets valid
		e := edits[i]
		if e.start < 0 || e.end > len(body) {
			continue
		}
		body = body[:e.start] + e.text + body[e.end:]
	}
	return body
}

// isArithOp reports whether a binary operator computes a value (any context
// where a letter rune could be intended as an int) rather than compares.
func isArithOp(op token.Token) bool {
	switch op {
	case token.EQL, token.NEQ, token.LSS, token.GTR, token.LEQ, token.GEQ, token.LAND, token.LOR:
		return false
	}
	return true
}

// markCharLits records every rune literal inside n as unsafe to rewrite.
func markCharLits(n ast.Node, mark map[token.Pos]bool) {
	if n == nil {
		return
	}
	ast.Inspect(n, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.CHAR {
			mark[lit.Pos()] = true
		}
		return true
	})
}

// isASCIILetter reports whether b is a plain ASCII letter (the rune literal
// shapes the flag fix targets).
func isASCIILetter(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

// terminatingReturnErr rejects a body whose last statement cannot terminate
// the method: named results do not make falling off the end legal.
func terminatingReturnErr(body string) []string {
	fset, block, offset, ok := parseBodyWrapped(body)
	if !ok || len(block.List) == 0 {
		return nil
	}
	last := block.List[len(block.List)-1]
	if terminates(last) {
		return nil
	}
	return []string{fmt.Sprintf("line %d: the body can fall off the end — end every path with return data, err / return nil, err",
		fset.Position(last.End()).Line-offset)}
}

// terminates reports whether s is a terminating statement (the Go spec's
// conservative subset the controller template produces).
func terminates(s ast.Stmt) bool {
	switch x := s.(type) {
	case *ast.ReturnStmt:
		return true
	case *ast.ExprStmt:
		if call, ok := x.X.(*ast.CallExpr); ok {
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "panic" {
				return true
			}
		}
	case *ast.BlockStmt:
		return len(x.List) > 0 && terminates(x.List[len(x.List)-1])
	case *ast.IfStmt:
		if x.Else == nil || len(x.Body.List) == 0 {
			return false
		}
		return terminates(x.Body.List[len(x.Body.List)-1]) && terminates(x.Else)
	case *ast.ForStmt:
		return x.Cond == nil // for {} never falls through
	case *ast.LabeledStmt:
		return terminates(x.Stmt)
	}
	return false
}

// undeclaredIdentErrs reports identifiers the parser cannot resolve to a
// declaration in the body or the wrap — exactly the leaked legacy C names
// (`c_flag`, `c_errmsg`) and typos. allow carries the package-level seam
// names the generated package declares outside the body (fn stubs).
func undeclaredIdentErrs(body string, allow map[string]bool) []string {
	fset, block, offset, ok := parseBodyWrapped(body)
	if !ok {
		return nil
	}
	// Field/method names, struct-literal keys and labels are not uses.
	skip := map[*ast.Ident]bool{}
	ast.Inspect(block, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			skip[x.Sel] = true
		case *ast.KeyValueExpr:
			if id, ok := x.Key.(*ast.Ident); ok {
				skip[id] = true
			}
		case *ast.LabeledStmt:
			skip[x.Label] = true
		case *ast.BranchStmt:
			if x.Label != nil {
				skip[x.Label] = true
			}
		}
		return true
	})
	var errs []string
	seen := map[string]bool{}
	ast.Inspect(block, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok || id.Obj != nil || skip[id] || id.Name == "_" || seen[id.Name] {
			return true
		}
		seen[id.Name] = true
		if identAllowed(id.Name, allow) {
			return true
		}
		errs = append(errs, fmt.Sprintf("line %d: undefined identifier %q — legacy C names do not exist here; read request.<Field> or declare a local",
			fset.Position(id.Pos()).Line-offset, id.Name))
		return true
	})
	return errs
}

// undeclaredIdentErrsFunc is the complete-method counterpart of
// undeclaredIdentErrs: it parses a full fn-helper method so its parameters
// and receiver are in scope, and reports unresolved identifiers.
func undeclaredIdentErrsFunc(body string, allow map[string]bool) []string {
	src := "package controller\n\n" + body
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "helper.go", src, 0)
	if err != nil {
		return nil
	}
	var block *ast.BlockStmt
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv != nil && fd.Body != nil {
			block = fd.Body
			break
		}
	}
	if block == nil {
		return nil
	}
	skip := map[*ast.Ident]bool{}
	ast.Inspect(block, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			skip[x.Sel] = true
		case *ast.KeyValueExpr:
			if id, ok := x.Key.(*ast.Ident); ok {
				skip[id] = true
			}
		case *ast.LabeledStmt:
			skip[x.Label] = true
		case *ast.BranchStmt:
			if x.Label != nil {
				skip[x.Label] = true
			}
		}
		return true
	})
	const offset = 2 // package clause + blank line
	var errs []string
	seen := map[string]bool{}
	ast.Inspect(block, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok || id.Obj != nil || skip[id] || id.Name == "_" || seen[id.Name] {
			return true
		}
		seen[id.Name] = true
		if identAllowed(id.Name, allow) {
			return true
		}
		errs = append(errs, fmt.Sprintf("line %d: undefined identifier %q — legacy C names do not exist here; read request.<Field> or declare a local",
			fset.Position(id.Pos()).Line-offset, id.Name))
		return true
	})
	return errs
}

// unusedLocalErrsFunc is the complete-method counterpart of unusedLocalErrs.
func unusedLocalErrsFunc(body string) []string {
	src := "package controller\n\n" + body
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "helper.go", src, 0)
	if err != nil {
		return nil
	}
	const offset = 2
	var errs []string
	conf := types.Config{
		Importer: importer.Default(),
		Error: func(err error) {
			var terr types.Error
			if !errors.As(err, &terr) || !strings.Contains(terr.Msg, "declared and not used") {
				return
			}
			line := fset.Position(terr.Pos).Line
			if line > offset {
				line -= offset
			}
			errs = append(errs, fmt.Sprintf("line %d: %s", line, terr.Msg))
		},
	}
	_, _ = conf.Check("controller", fset, []*ast.File{f}, nil)
	return errs
}

// identAllowed is the identifier allowlist for the body wrap: predeclared
// names plus the packages the controller file assembly can import (context,
// models, logger, errors, fmt, time, sqlx, utils) and the receiver.
func identAllowed(name string, allow map[string]bool) bool {
	if types.Universe.Lookup(name) != nil || allow[name] {
		return true
	}
	switch name {
	// the layer-role receivers and the context parameter this build
	// emits — the gate reads back bodies written against them.
	case common.GoStoreRecv, common.GoCtrlRecv, common.GoHandlerRecv, common.GoCtx,
		"context", "models", "logger", "errors", "fmt", "time", "sqlx", "utils", "strings", "strconv":
		return true
	}
	return false
}

// uncapturedStoreErrs rejects store calls whose result is discarded: the
// model's bare-call shape (`s.store.UpdateItem(c, tx, …)`) drops the
// returned error, and the `if err != nil` that follows then checks a stale
// err — a real logic drop Tier A cannot see. Accepted bodies assign or test
// the result (`err = s.store.X(…)`, `rows, err := s.store.X(…)`,
// `if err := s.store.X(…); err != nil`).
func uncapturedStoreErrs(body, receiver string) []string {
	if receiver == "" {
		return nil
	}
	fset, block, offset, ok := parseBodyWrapped(body)
	if !ok {
		return nil
	}
	recv := strings.TrimSuffix(receiver, ".")
	var errs []string
	ast.Inspect(block, func(n ast.Node) bool {
		es, isStmt := n.(*ast.ExprStmt)
		if !isStmt {
			return true
		}
		call, isCall := es.X.(*ast.CallExpr)
		if !isCall {
			return true
		}
		sel, isSel := call.Fun.(*ast.SelectorExpr)
		if !isSel || selectorBase(sel.X) != recv {
			return true
		}
		errs = append(errs, fmt.Sprintf("line %d: store call result discarded — capture it and check the error (rows, err := %s.%s(…) / err = %s.%s(…))",
			fset.Position(es.Pos()).Line-offset, recv, sel.Sel.Name, recv, sel.Sel.Name))
		return true
	})
	return errs
}

// selectorBase renders a selector chain's receiver (`s.store` for
// `s.store.GetDB`); "" for anything else.
func selectorBase(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		if base := selectorBase(x.X); base != "" {
			return base + "." + x.Sel.Name
		}
	}
	return ""
}

// stubNames lists the fn-stub helper functions the generated package
// declares (fnstubs.go): bodies may call them, the wrap cannot resolve them.
func stubNames(opts Options) map[string]bool {
	out := map[string]bool{}
	if opts.Plan == nil {
		return out
	}
	for _, st := range opts.Plan.Stubs {
		out[common.CamelLowerGo(st.Fn)] = true
	}
	for _, u := range opts.Plan.Units {
		if u.Kind == plan.KindTPCall && u.Name != "" {
			out[u.Name] = true
		}
	}
	return out
}

// repairControllerBody is the extract-side deterministic repair for
// controller bodies: cleanBody, the arm-wrapper unwrap, the unused-local
// neutralizer, and the terminal return. The repairs run before the gates so
// the model is not asked to fix shapes the pipeline can own deterministically.
// The rune-literal fix is parse-dependent, so it re-runs after the structural
// strips: a body that re-adds the leading arm header does not parse,
// cleanBody's fix no-ops on it, and without the second pass the gate burns a
// retry on literals the pipeline could have owned.
func repairControllerBody(ctx context.Context, unit, axisVar, content string) string {
	body := cleanBody(content)
	stripped := false
	if fixed, ok := stripLeadingArmChain(body); ok {
		telemetry.Log(ctx).Info("leading arm chain stripped", "unit", unit)
		body = fixed
		stripped = true
	}
	if axisVar != "" {
		if fixed, ok := repairArmWrapper(body, axisVar); ok {
			telemetry.Log(ctx).Info("arm wrapper unwrapped", "unit", unit, "axis", axisVar)
			body = fixed
			stripped = true
		}
	}
	if stripped {
		if fixed := fixRuneLiterals(body); fixed != body {
			telemetry.Log(ctx).Info("rune literals rewritten after strip", "unit", unit)
			body = fixed
		}
	}
	// A local the compiler calls unused is the pipeline's shape to own
	// (`_ = name` is the prompt's own escape hatch), not a retry note.
	if fixed := repairUnusedLocals(body); fixed != body {
		telemetry.Log(ctx).Info("unused locals neutralized", "unit", unit)
		body = fixed
	}
	return ensureTerminalReturn(body)
}

// stripLeadingArmChain removes a leading branch-continuation header the
// model occasionally re-adds around a scenario arm — `else if (…) { … }`,
// `} else if (…) { … }`, `else { … }`, `} else { … }`. A Go body can never
// legally start with `else`, and the method's own condition already
// represents the arm, so the header and its matching closing brace drop;
// the inner text plus anything after the block becomes the body. The piece
// must match exactly (header + one block); anything else is returned
// unchanged for the gate to reject.
func stripLeadingArmChain(body string) (string, bool) {
	t := strings.TrimSpace(body)
	rest := t
	if strings.HasPrefix(rest, "}") {
		rest = strings.TrimSpace(rest[1:])
	}
	if !strings.HasPrefix(rest, "else") {
		return body, false
	}
	rest = strings.TrimSpace(rest[len("else"):])
	if rest == "" {
		return body, false
	}
	if strings.HasPrefix(rest, "if") {
		rest = strings.TrimSpace(rest[len("if"):])
		if rest == "" {
			return body, false
		}
		if rest[0] == '(' {
			_, close, ok := balancedParens(rest, 0)
			if !ok {
				return body, false
			}
			rest = strings.TrimSpace(rest[close+1:])
		} else {
			open := strings.IndexByte(rest, '{')
			if open < 0 {
				return body, false
			}
			rest = rest[open:]
		}
	}
	if rest == "" || rest[0] != '{' {
		return body, false
	}
	inner, next, ok := stringBraceBody(rest, 0)
	if !ok {
		return body, false
	}
	tail := strings.TrimSpace(rest[next:])
	if tail == "" {
		return strings.TrimSpace(inner), true
	}
	return strings.TrimRight(inner, " \t\n") + "\n" + tail, true
}

// ensureTerminalReturn appends the terminal `return data, err` when the
// body's last statement cannot terminate the method: named results do not
// make falling off the end legal, and the return is a no-op on the paths
// that already returned. Idempotent.
func ensureTerminalReturn(body string) string {
	if len(terminatingReturnErr(body)) == 0 {
		return body
	}
	return strings.TrimRight(body, " \t\n") + "\nreturn data, err"
}

// repairArmWrapper removes a leading `if <axisVar> == '<value>' { … }`
// wrapper the model occasionally re-adds around a scenario arm (the method
// already represents that arm) and appends the terminal `return data, err`
// the unwrap exposes. Returns the body unchanged when no wrapper matches.
func repairArmWrapper(body, axisVar string) (string, bool) {
	if axisVar == "" {
		return body, false
	}
	wrapped := bodyParseWrap(body)
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "body.go", wrapped, 0)
	if err != nil {
		return body, false
	}
	var block *ast.BlockStmt
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
			block = fd.Body
			break
		}
	}
	if block == nil || len(block.List) != 1 {
		return body, false
	}
	ifs, ok := block.List[0].(*ast.IfStmt)
	if !ok || ifs.Else != nil || ifs.Init != nil || !condMentions(ifs.Cond, axisVar) {
		return body, false
	}
	start := fset.Position(ifs.Body.Lbrace).Offset + 1
	end := fset.Position(ifs.Body.Rbrace).Offset
	if start < 0 || end > len(wrapped) || start >= end {
		return body, false
	}
	inner := strings.TrimSpace(wrapped[start:end])
	if inner == "" {
		return body, false
	}
	if len(terminatingReturnErr(inner)) > 0 {
		inner += "\nreturn data, err"
	}
	return inner, true
}

// condMentions reports whether the condition references the identifier.
func condMentions(e ast.Expr, name string) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && id.Name == name {
			found = true
		}
		return !found
	})
	return found
}

// wrapPrefixLines counts the wrapper's prelude lines so reported positions
// map back to the body's own line numbers.
func wrapPrefixLines(wrapped, body string) int {
	i := strings.Index(wrapped, body)
	if i < 0 {
		return 0
	}
	return strings.Count(wrapped[:i], "\n")
}

// ---- Contract-complete body gates (P1) ----
//
// Every function below is a pure gate over a body string and returns
// actionable, category-tagged notes ("[placeholder] line 3: ...") so a retry
// prompt can point the model at one concrete defect. The gates are additive:
// callers decide where each applies (stub synthesis, chunk fragments,
// fn-helper seams wired by the pipeline).

// BodyGateOptions carries optional gate inputs shared by the contract gates.
type BodyGateOptions struct {
	StoreReceiver    string
	RequireWork      bool
	IgnoredParams    []plan.FnParam
	OptionalParams   map[string]bool
	DynamicSelector  *SelectorContract
	AllowedStore     map[string]bool
	AllowedHelpers   map[string]bool
	RejectUnexpected bool
	RequireLoop      bool
}

// placeholderMarkerErrs rejects TODO/FIXME/placeholder residue in an
// accepted LLM body. A real implementation must replace markers with logic or
// an explicit error path; marker comments are not accepted output.
var placeholderMarkerRe = regexp.MustCompile(`(?i)tuxconv\s*:\s*todo|tuxconv[\s_-]+placeholder|\bTODO\b|\bFIXME\b`)

func placeholderMarkerErrs(body string) []string {
	var errs []string
	for i, ln := range strings.Split(body, "\n") {
		if loc := placeholderMarkerRe.FindString(ln); loc != "" {
			errs = append(errs, fmt.Sprintf("[placeholder] line %d: placeholder marker %q in accepted body — remove TODO/FIXME markers and implement the legacy logic or return the explicit error", i+1, loc))
		}
	}
	return errs
}

// panicErrs rejects panic calls in accepted output: seams fail through their
// typed return, never by panicking at runtime.
func panicErrs(body string) []string {
	if fset, block, offset, ok := parseAnyBodyBlock(body); ok {
		var errs []string
		ast.Inspect(block, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "panic" {
				errs = append(errs, fmt.Sprintf("[panic] line %d: panic(...) in accepted body — return the typed failure value instead", fset.Position(call.Pos()).Line-offset))
			}
			return true
		})
		return errs
	}
	var errs []string
	for i, ln := range strings.Split(body, "\n") {
		if regexp.MustCompile(`\bpanic\s*\(`).MatchString(ln) {
			errs = append(errs, fmt.Sprintf("[panic] line %d: panic(...) in accepted body — return the typed failure value instead", i+1))
		}
	}
	return errs
}

// swallowedErrorErrs rejects error results discarded with the blank
// identifier: `_ = err`, `_, _ = s.store.X(...)`, `rows, _ :=
// s.store.X(...)`, and bare store calls as statements.
func swallowedErrorErrs(body, receiver string) []string {
	isStoreCall := func(call *ast.CallExpr) bool {
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		base := selectorBase(sel.X)
		recv := strings.TrimSuffix(receiver, ".")
		if recv != "" && (base == recv || strings.HasPrefix(base, recv+".")) {
			return true
		}
		return base == "store" || strings.HasSuffix(base, ".store")
	}
	var errs []string
	// Re-parse once with the real fset for line mapping.
	fs, blk, off, ok2 := parseAnyBodyBlockFset(body)
	if !ok2 {
		return nil
	}
	ast.Inspect(blk, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			// `_ = err` / `_ = errSomething`
			if len(x.Lhs) == 1 && len(x.Rhs) == 1 && isBlankIdent(x.Lhs[0]) {
				if id, ok := x.Rhs[0].(*ast.Ident); ok && isErrLikeName(id.Name) {
					errs = append(errs, fmt.Sprintf("[swallowed-error] line %d: `_ = %s` ignores an error value — check it or return it", fs.Position(x.Pos()).Line-off, id.Name))
					return true
				}
			}
			// `_, _ = call`, `rows, _ := call`, `_ = call` where call is a store call.
			if len(x.Rhs) == 1 {
				if call, ok := x.Rhs[0].(*ast.CallExpr); ok && isStoreCall(call) {
					// Multi-result store calls return (rows/value, error):
					// only a blank at the error position swallows the error;
					// `_, err := call` is a legitimate capture.
					check := false
					if len(x.Lhs) == 1 {
						check = isBlankIdent(x.Lhs[0])
					} else if len(x.Lhs) >= 2 {
						check = isBlankIdent(x.Lhs[len(x.Lhs)-1])
					}
					if check {
						errs = append(errs, fmt.Sprintf("[swallowed-error] line %d: blank identifier swallows the error result of a store call — capture and check the returned error", fs.Position(x.Pos()).Line-off))
					}
				}
			}
		case *ast.ExprStmt:
			call, ok := x.X.(*ast.CallExpr)
			if !ok || !isStoreCall(call) {
				return true
			}
			errs = append(errs, fmt.Sprintf("[swallowed-error] line %d: bare store call statement discards its return/error — capture it (err = ... / rows, err := ...)", fs.Position(x.Pos()).Line-off))
		}
		return true
	})
	// Dedup line+message.
	seen := map[string]bool{}
	out := errs[:0]
	for _, e := range errs {
		if !seen[e] {
			seen[e] = true
			out = append(out, e)
		}
	}
	return out
}

func isBlankIdent(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == "_"
}

func isErrLikeName(s string) bool {
	l := strings.ToLower(s)
	return l == "err" || strings.HasPrefix(l, "err") || strings.HasSuffix(l, "err")
}

// ignoredParamErrs rejects declared parameters never referenced by the body.
// Parameters named "_" (or prefixed "_") are intentionally optional and are
// not flagged. OptionalParams names are optional too: only the parameters
// actually present in the declaration are checked, so a non-fixed signature
// that omits an optional parameter is not misreported as an unused one.
func ignoredParamErrs(body string, params []plan.FnParam) []string {
	return ignoredParamErrsWithOptions(body, params, nil)
}

func ignoredParamErrsWithOptions(body string, params []plan.FnParam, optional map[string]bool) []string {
	fs, fd, _, ok := parseFuncDecl(body)
	if !ok || fd.Body == nil {
		return nil
	}
	if optional == nil {
		optional = map[string]bool{}
	}
	_ = params
	names := map[string]token.Pos{}
	// Only declared parameters can be ignored; the params slice may describe
	// names an optional/non-fixed declaration deliberately omitted.
	if fd.Type != nil && fd.Type.Params != nil {
		for _, f := range fd.Type.Params.List {
			for _, id := range f.Names {
				if id.Name == "_" || strings.HasPrefix(id.Name, "_") || id.Name == common.GoCtx || id.Name == "ctx" || optional[id.Name] {
					continue
				}
				names[id.Name] = id.Pos()
			}
		}
	}
	if len(names) == 0 {
		return nil
	}
	used := map[string]bool{}
	skip := map[*ast.Ident]bool{}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			skip[x.Sel] = true
		case *ast.KeyValueExpr:
			if id, ok := x.Key.(*ast.Ident); ok {
				skip[id] = true
			}
		case *ast.LabeledStmt:
			skip[x.Label] = true
		case *ast.AssignStmt:
			// `_ = p` is not a real use of p; a parameter neutralized only by
			// assigning to the blank identifier stays ignored.
			if len(x.Lhs) == 1 && isBlankIdent(x.Lhs[0]) && len(x.Rhs) == 1 {
				if _, isCall := x.Rhs[0].(*ast.CallExpr); !isCall {
					ast.Inspect(x.Rhs[0], func(inner ast.Node) bool {
						if id, ok := inner.(*ast.Ident); ok {
							skip[id] = true
						}
						return true
					})
				}
			}
		}
		return true
	})
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && !skip[id] {
			used[id.Name] = true
		}
		return true
	})
	var out []string
	seen := map[string]bool{}
	for name, pos := range names {
		if used[name] || seen[name] {
			continue
		}
		seen[name] = true
		line := fs.Position(pos).Line - helperWrapOffset(body)
		if line < 1 {
			line = 1
		}
		out = append(out, fmt.Sprintf("[ignored-param] line %d: parameter %q is declared but never used — implement the logic with it (or name it _ only when genuinely optional)", line, name))
	}
	sort.Strings(out)
	return out
}

// noOpConstantErrs rejects an empty/no-op body and a constant-return body.
// RequireWork is set by callers when the view/source/contract shows loops,
// math, store calls, or response shaping (so a constant-only body is a
// dropped implementation, not a legitimate helper). Work is evaluated over
// real computation/state change: blank and constant assignments, parameter
// copies, and branches whose arms only return constants are not work.
func noOpConstantErrs(body string, requireWork bool) []string {
	fs, blk, off, ok := parseAnyBodyBlockFset(body)
	if !ok || blk == nil {
		return nil
	}
	if len(blk.List) == 0 {
		return []string{"[noop] the accepted body is empty — implement the legacy logic before returning"}
	}
	constVars := collectConstVars(blk)
	hasWork := false
	hasReturn := false
	allConstReturns := true
	ast.Inspect(blk, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			hasWork = true
		case *ast.IncDecStmt:
			hasWork = true
		case *ast.AssignStmt:
			if assignmentIsWork(x, constVars) {
				hasWork = true
			}
		case *ast.ValueSpec:
			for i := range x.Values {
				if exprRealWork(x.Values[i], constVars) {
					hasWork = true
				}
			}
		case *ast.ReturnStmt:
			hasReturn = true
			if len(x.Results) == 0 {
				return true
			}
			for _, r := range x.Results {
				if !isConstForNoOp(r, constVars) {
					allConstReturns = false
				}
				if exprRealWork(r, constVars) {
					hasWork = true
				}
			}
		case *ast.SendStmt:
			hasWork = true
		}
		return true
	})
	var errs []string
	if hasReturn && allConstReturns && !hasWork {
		errs = append(errs, fmt.Sprintf("[constant-return] line %d: body only returns constant value(s) — implement the legacy computation/logic instead of a constant seam", fs.Position(blk.Pos()).Line-off))
		return errs
	}
	if requireWork && !hasWork {
		errs = append(errs, fmt.Sprintf("[noop] line %d: body performs no work (no computation, call, branch effect, or assignment) — implement the legacy logic shown in the view", fs.Position(blk.Pos()).Line-off))
	}
	return errs
}

// collectConstVars computes the set of local names whose every assignment is
// a constant expression (including aliases of other constant locals).
func collectConstVars(blk *ast.BlockStmt) map[string]bool {
	assigns := map[string][]ast.Expr{}
	set := func(name string, e ast.Expr) {
		if name == "" || name == "_" || e == nil {
			return
		}
		assigns[name] = append(assigns[name], e)
	}
	ast.Inspect(blk, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range x.Lhs {
				id, ok := lhs.(*ast.Ident)
				if !ok {
					continue
				}
				var e ast.Expr
				if len(x.Rhs) == len(x.Lhs) {
					e = x.Rhs[i]
				} else if len(x.Rhs) == 1 {
					e = x.Rhs[0]
				}
				set(id.Name, e)
			}
		case *ast.ValueSpec:
			for i, name := range x.Names {
				if i < len(x.Values) {
					set(name.Name, x.Values[i])
				}
			}
		}
		return true
	})
	vars := map[string]bool{}
	for pass := 0; pass < 8; pass++ {
		changed := false
		for name, exprs := range assigns {
			if vars[name] {
				continue
			}
			all := true
			for _, e := range exprs {
				if !isConstForNoOp(e, vars) {
					all = false
					break
				}
			}
			if all {
				vars[name] = true
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	return vars
}

// isConstForNoOp reports whether e is a compile-time constant expression or
// an identifier proven assigned only constants.
func isConstForNoOp(e ast.Expr, constVars map[string]bool) bool {
	switch x := e.(type) {
	case *ast.BasicLit:
		return true
	case *ast.Ident:
		return x.Name == "nil" || x.Name == "true" || x.Name == "false" || constVars[x.Name]
	case *ast.UnaryExpr:
		return isConstForNoOp(x.X, constVars)
	case *ast.ParenExpr:
		return isConstForNoOp(x.X, constVars)
	case *ast.BinaryExpr:
		return isConstForNoOp(x.X, constVars) && isConstForNoOp(x.Y, constVars)
	}
	return false
}

// exprRealWork reports whether an expression performs a non-trivial
// computation (not a literal, constant, or bare identifier copy).
func exprRealWork(e ast.Expr, constVars map[string]bool) bool {
	if e == nil || isConstForNoOp(e, constVars) {
		return false
	}
	switch x := e.(type) {
	case *ast.ParenExpr:
		return exprRealWork(x.X, constVars)
	case *ast.Ident:
		return false
	case *ast.BasicLit:
		return false
	case *ast.UnaryExpr:
		return exprRealWork(x.X, constVars) || !isConstForNoOp(x, constVars)
	case *ast.BinaryExpr:
		return true
	case *ast.SelectorExpr, *ast.IndexExpr, *ast.SliceExpr, *ast.StarExpr,
		*ast.CallExpr, *ast.CompositeLit, *ast.FuncLit, *ast.TypeAssertExpr:
		return true
	}
	return true
}

// assignmentIsWork reports whether an assignment changes state with a
// computed value; blank discards and constant/parameter copies are not work.
func assignmentIsWork(x *ast.AssignStmt, constVars map[string]bool) bool {
	allBlank := true
	for _, lhs := range x.Lhs {
		if !isBlankIdent(lhs) {
			allBlank = false
			break
		}
	}
	if allBlank {
		return false
	}
	for i, rhs := range x.Rhs {
		if len(x.Rhs) == len(x.Lhs) {
			_ = i
		}
		if exprRealWork(rhs, constVars) {
			return true
		}
	}
	return false
}

func isConstExpr(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.BasicLit:
		return true
	case *ast.Ident:
		return x.Name == "nil" || x.Name == "true" || x.Name == "false"
	case *ast.UnaryExpr:
		return isConstExpr(x.X)
	case *ast.ParenExpr:
		return isConstExpr(x.X)
	}
	return false
}

// emptyBranchErrs rejects empty if/else blocks and constant-condition
// branches (`if true` / `if false` — an unconditional branch).
func emptyBranchErrs(body string) []string {
	fs, block, off, ok := parseAnyBodyBlockFset(body)
	if !ok {
		return nil
	}
	var errs []string
	ast.Inspect(block, func(n ast.Node) bool {
		ifs, ok := n.(*ast.IfStmt)
		if !ok {
			return true
		}
		line := fs.Position(ifs.Pos()).Line - off
		if ifs.Body != nil && len(ifs.Body.List) == 0 {
			errs = append(errs, fmt.Sprintf("[empty-branch] line %d: empty if body — implement the branch effect or remove the dead header", line))
		}
		if blk, ok := ifs.Else.(*ast.BlockStmt); ok && len(blk.List) == 0 {
			errs = append(errs, fmt.Sprintf("[empty-branch] line %d: empty else body — implement the else effect or remove the dead header", line))
		}
		if id, ok := ifs.Cond.(*ast.Ident); ok && (id.Name == "true" || id.Name == "false") {
			errs = append(errs, fmt.Sprintf("[unconditional-branch] line %d: constant condition `if %s` is an unconditional branch — use the legacy guard predicate", line, id.Name))
		}
		return true
	})
	return errs
}

// responseCompletenessErrs requires every required response field to be
// assigned/shaped in the body and rejects a field set only to a constant
// literal (a wrong-path/constant-instead-of-row heuristic). Only real
// response shaping counts: bare locals with the same name as a field and
// unrelated struct literals do not, constant assignments to response
// selectors are rejected, and a field shaped only on one branch of an if
// without the opposite branch shaping/terminating is reported.
func responseCompletenessErrs(body string, required []string, opts ...BodyGateOptions) []string {
	if len(required) == 0 {
		return nil
	}
	fs, block, off, ok := parseAnyBodyBlockFset(body)
	if !ok {
		return nil
	}
	constVars := collectConstVars(block)
	type use struct {
		line   int
		pos    token.Pos
		constV bool
	}
	uses := map[string][]use{}
	mark := func(name string, pos token.Pos, isConst bool) {
		if name == "" {
			return
		}
		uses[name] = append(uses[name], use{line: fs.Position(pos).Line - off, pos: pos, constV: isConst})
	}
	ast.Inspect(block, func(n ast.Node) bool {
		cl, ok := n.(*ast.CompositeLit)
		if !ok || !isResponseCompositeType(cl.Type) {
			return true
		}
		for _, elt := range cl.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			if id, ok := kv.Key.(*ast.Ident); ok {
				mark(id.Name, id.Pos(), isConstForNoOp(kv.Value, constVars))
			}
		}
		return true
	})
	ast.Inspect(block, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for i, lhs := range as.Lhs {
			name, ok := responseAssignTarget(lhs)
			if !ok {
				continue
			}
			var rhs ast.Expr
			if len(as.Rhs) == len(as.Lhs) {
				rhs = as.Rhs[i]
			}
			isConst := false
			if rhs != nil {
				isConst = isConstForNoOp(rhs, constVars)
			}
			mark(name, lhs.Pos(), isConst)
		}
		return true
	})
	type ifSpan struct {
		node       *ast.IfStmt
		thenStart  token.Pos
		thenEnd    token.Pos
		elseStart  token.Pos
		elseEnd    token.Pos
		hasElse    bool
		elseIsIf   bool
		elseBlock  ast.Node
		thenBlock  ast.Node
		elseIfNode *ast.IfStmt
	}
	var ifs []ifSpan
	ast.Inspect(block, func(n ast.Node) bool {
		ifsNode, ok := n.(*ast.IfStmt)
		if !ok || ifsNode.Body == nil {
			return true
		}
		sp := ifSpan{node: ifsNode, thenStart: ifsNode.Body.Pos(), thenEnd: ifsNode.Body.End(), thenBlock: ifsNode.Body}
		if ifsNode.Else != nil {
			sp.hasElse = true
			sp.elseStart = ifsNode.Else.Pos()
			sp.elseEnd = ifsNode.Else.End()
			sp.elseBlock = ifsNode.Else
			if eif, ok := ifsNode.Else.(*ast.IfStmt); ok {
				sp.elseIsIf = true
				sp.elseIfNode = eif
			}
		}
		ifs = append(ifs, sp)
		return true
	})
	// useInSpan returns whether a nonconstant use of field sits in [start,end).
	useInSpan := func(f string, start, end token.Pos) bool {
		for _, u := range uses[f] {
			if !u.constV && u.pos >= start && u.pos < end {
				return true
			}
		}
		return false
	}
	spanTerminates := func(block ast.Node) bool {
		switch b := block.(type) {
		case *ast.BlockStmt:
			return len(b.List) > 0 && terminates(b.List[len(b.List)-1])
		case *ast.IfStmt:
			return false
		}
		return false
	}
	var errs []string
	for _, f := range required {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		us := uses[f]
		if len(us) == 0 {
			errs = append(errs, fmt.Sprintf("[response-completeness] response field %q is never assigned or shaped — map it from the returned row/request in the response struct literal", f))
			continue
		}
		nonConst := false
		conditionalOnly := true
		branchIncomplete := false
		for _, u := range us {
			if u.constV {
				continue
			}
			nonConst = true
			enclosed := false
			for _, sp := range ifs {
				inThen := u.pos >= sp.thenStart && u.pos < sp.thenEnd
				inElse := sp.hasElse && u.pos >= sp.elseStart && u.pos < sp.elseEnd
				if !inThen && !inElse {
					continue
				}
				enclosed = true
				if inThen {
					// A one-sided if (e.g. `if row != nil { append(...) }`)
					// is the ordinary optional-row shape; branch-completeness
					// is only enforced when an explicit else exists.
					if sp.hasElse {
						oppositeHasUse := useInSpan(f, sp.elseStart, sp.elseEnd) || (!sp.elseIsIf && spanTerminates(sp.elseBlock))
						if !oppositeHasUse {
							// An else-if chain covers the alternate path only if
							// every nested branch shapes the field or terminates.
							if sp.elseIsIf && sp.elseIfNode != nil && ifChainCovers(sp.elseIfNode, f, useInSpan, spanTerminates) {
								oppositeHasUse = true
							}
						}
						if !oppositeHasUse {
							branchIncomplete = true
						}
					}
				} else {
					thenHasUse := useInSpan(f, sp.thenStart, sp.thenEnd) || spanTerminates(sp.thenBlock)
					if !thenHasUse {
						branchIncomplete = true
					}
				}
			}
			if !enclosed {
				conditionalOnly = false
			}
		}
		if !nonConst {
			errs = append(errs, fmt.Sprintf("[response-completeness] line %d: response field %q is set only to a constant/zero literal — map it from the returned row field (row.X.String) instead", us[0].line, f))
			continue
		}
		if conditionalOnly && branchIncomplete {
			errs = append(errs, fmt.Sprintf("[response-completeness] line %d: response field %q is shaped only on one branch — shape it on every reachable path (or terminate the other branch)", us[0].line, f))
		}
	}
	return errs
}

// isResponseCompositeType limits response-field KeyValue matching to the
// generated response struct shapes (names containing "Resp"/"Response"), so
// an unrelated local composite literal cannot satisfy a required field.
func isResponseCompositeType(t ast.Expr) bool {
	name := ""
	switch x := t.(type) {
	case *ast.SelectorExpr:
		name = x.Sel.Name
	case *ast.Ident:
		name = x.Name
	default:
		return false
	}
	lower := strings.ToLower(name)
	return strings.Contains(lower, "resp") || strings.Contains(lower, "response")
}

// responseAssignTarget returns the field name of a response selector
// assignment (`resp.Name = ...`, `data[i].Name = ...`). Bare identifiers are
// locals, not response shaping.
func responseAssignTarget(lhs ast.Expr) (string, bool) {
	sel, ok := lhs.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	root := sel
	for {
		switch x := root.X.(type) {
		case *ast.SelectorExpr:
			root = x
		case *ast.IndexExpr:
			if id, ok := x.X.(*ast.Ident); ok {
				l := strings.ToLower(id.Name)
				if l == "row" || l == "rows" {
					return "", false
				}
			}
			return sel.Sel.Name, true
		case *ast.Ident:
			l := strings.ToLower(x.Name)
			if l == "row" || l == "rows" {
				return "", false
			}
			return sel.Sel.Name, true
		default:
			return sel.Sel.Name, true
		}
	}
}

func ifChainCovers(ifNode *ast.IfStmt, field string, useInSpan func(string, token.Pos, token.Pos) bool, terminates func(ast.Node) bool) bool {
	if ifNode == nil || ifNode.Body == nil {
		return false
	}
	thenOK := useInSpan(field, ifNode.Body.Pos(), ifNode.Body.End()) || terminates(ifNode.Body)
	if !thenOK {
		return false
	}
	if ifNode.Else == nil {
		return false
	}
	if eif, ok := ifNode.Else.(*ast.IfStmt); ok {
		return ifChainCovers(eif, field, useInSpan, terminates)
	}
	return useInSpan(field, ifNode.Else.Pos(), ifNode.Else.End()) || terminates(ifNode.Else)
}

// SelectorVariantContract is one dynamic cursor variant: its guard predicate,
// the method it runs, and the row fields it shapes. Supplied by flow
// metadata when the pipeline has it. Guard is the normalized Go predicate;
// RawGuard keeps the legacy spelling for provenance; Default marks an
// else/default arm explicitly (never matched as a predicate).
type SelectorVariantContract struct {
	Name       string
	Guard      string
	RawGuard   string
	Method     string
	Fields     []string
	MultiRow   bool
	Default    bool
	Unresolved bool
}

// SelectorContract is the dynamic-cursor selector table a body must honor:
// test the selector, select each variant under its guard, call its method
// there (never hoisted/unconditionally), and iterate fetched rows when
// required.
type SelectorContract struct {
	Selector    string
	Variants    []SelectorVariantContract
	RequireLoop bool
}

// dynamicSelectorErrs is the dynamic-selector gate: when selector variant
// metadata is supplied, the body must select a variant under its guard, must
// not hoist/call all variants unconditionally, and must iterate fetched rows
// when the contract says so.
func dynamicSelectorErrs(body string, sel SelectorContract) []string {
	return selectorContractErrs(body, sel)
}

type selectorCtx struct {
	kind string // if, else, case, default
	// canons holds every canonical expression in this context's predicate
	// (including subexpressions and synthesized switch tag==case predicates).
	canons map[string]bool
	// selectorCanons holds expression canons that can identify the selector
	// being tested by this context.
	selectorCanons map[string]bool
}

type selectorCallSite struct {
	name  string
	pos   token.Pos
	stack []selectorCtx
}

func selectorContractErrs(body string, sel SelectorContract) []string {
	if len(sel.Variants) == 0 && sel.Selector == "" && !sel.RequireLoop {
		return nil
	}
	fs, block, _, ok := parseAnyBodyBlockFset(body)
	if !ok {
		return nil
	}
	aliases := bodyAliases(block)
	selCanon := ""
	if strings.TrimSpace(sel.Selector) != "" {
		if ge, err := parser.ParseExpr(strings.TrimSpace(sel.Selector)); err == nil {
			selCanon = canonExpr(ge, aliases)
		}
	}
	idx := collectConditionIndex(block)
	var calls []selectorCallSite
	newCtxFromExpr := func(kind string, exprs ...ast.Expr) selectorCtx {
		c := selectorCtx{kind: kind, canons: map[string]bool{}, selectorCanons: map[string]bool{}}
		for _, e := range exprs {
			if e == nil {
				continue
			}
			ast.Inspect(e, func(n ast.Node) bool {
				if ex, ok := n.(ast.Expr); ok {
					c.canons[canonExpr(ex, aliases)] = true
				}
				return true
			})
		}
		return c
	}
	collectCallsInNode := func(n ast.Node, stack []selectorCtx) {
		if n == nil {
			return
		}
		ast.Inspect(n, func(inner ast.Node) bool {
			call, ok := inner.(*ast.CallExpr)
			if !ok {
				return true
			}
			name := ""
			switch fn := call.Fun.(type) {
			case *ast.SelectorExpr:
				name = fn.Sel.Name
			case *ast.Ident:
				name = fn.Name
			}
			if name != "" {
				calls = append(calls, selectorCallSite{name: name, pos: call.Pos(), stack: append([]selectorCtx(nil), stack...)})
			}
			return true
		})
	}
	var walkStmts func(list []ast.Stmt, stack []selectorCtx)
	walkStmts = func(list []ast.Stmt, stack []selectorCtx) {
		for _, st := range list {
			switch x := st.(type) {
			case *ast.BlockStmt:
				walkStmts(x.List, stack)
			case *ast.IfStmt:
				if x.Init != nil {
					collectCallsInNode(x.Init, stack)
				}
				collectCallsInNode(x.Cond, stack)
				thenCtx := newCtxFromExpr("if", x.Cond)
				walkStmts(x.Body.List, append(append([]selectorCtx(nil), stack...), thenCtx))
				if x.Else != nil {
					switch e := x.Else.(type) {
					case *ast.IfStmt:
						// else-if is its own guarded branch; its predicate
						// carries the nested dispatch condition.
						walkStmts([]ast.Stmt{e}, stack)
					case *ast.BlockStmt:
						elseCtx := newCtxFromExpr("else", x.Cond)
						walkStmts(e.List, append(append([]selectorCtx(nil), stack...), elseCtx))
					}
				}
			case *ast.SwitchStmt:
				if x.Init != nil {
					collectCallsInNode(x.Init, stack)
				}
				collectCallsInNode(x.Tag, stack)
				for _, cst := range x.Body.List {
					cc, ok := cst.(*ast.CaseClause)
					if !ok {
						continue
					}
					if len(cc.List) == 0 {
						ctx := selectorCtx{kind: "default", canons: map[string]bool{}, selectorCanons: map[string]bool{}}
						for _, e := range []ast.Expr{x.Tag} {
							if e == nil {
								continue
							}
							ast.Inspect(e, func(n ast.Node) bool {
								if ex, ok := n.(ast.Expr); ok {
									ctx.selectorCanons[canonExpr(ex, aliases)] = true
									ctx.canons[canonExpr(ex, aliases)] = true
								}
								return true
							})
						}
						walkStmts(cc.Body, append(append([]selectorCtx(nil), stack...), ctx))
						continue
					}
					caseCtx := selCtxForCase(x.Tag, cc.List, aliases)
					walkStmts(cc.Body, append(append([]selectorCtx(nil), stack...), caseCtx))
				}
			case *ast.ForStmt:
				if x.Init != nil {
					collectCallsInNode(x.Init, stack)
				}
				collectCallsInNode(x.Cond, stack)
				if x.Post != nil {
					collectCallsInNode(x.Post, stack)
				}
				walkStmts(x.Body.List, stack)
			case *ast.RangeStmt:
				collectCallsInNode(x.X, stack)
				walkStmts(x.Body.List, stack)
			case *ast.SelectStmt:
				for _, cst := range x.Body.List {
					cc, ok := cst.(*ast.CommClause)
					if !ok {
						continue
					}
					if cc.Comm != nil {
						collectCallsInNode(cc.Comm, stack)
					}
					walkStmts(cc.Body, stack)
				}
			default:
				collectCallsInNode(st, stack)
			}
		}
	}
	walkStmts(block.List, nil)
	hasLoop := false
	ast.Inspect(block, func(n ast.Node) bool {
		switch n.(type) {
		case *ast.ForStmt, *ast.RangeStmt:
			hasLoop = true
		}
		return true
	})
	var errs []string
	selectorTested := selCanon != "" && idx.canons[selCanon]
	if sel.Selector != "" && len(sel.Variants) > 0 && !selectorTested {
		errs = append(errs, fmt.Sprintf("[selector] selector %q is never tested in an if/switch condition — dispatch is hoisted/missing; branch on the selector before running variants", sel.Selector))
	}
	// selectorInCtx reports whether a context predicate tests the selector.
	selectorInCtx := func(c selectorCtx) bool {
		if selCanon == "" {
			return false
		}
		return c.canons[selCanon] || c.selectorCanons[selCanon]
	}
	ctxControlsGuard := func(c selectorCtx, want string) bool {
		if want == "" {
			return false
		}
		return c.canons[want]
	}
	for _, v := range sel.Variants {
		name := v.Name
		if name == "" {
			name = v.Method
		}
		if strings.EqualFold(strings.TrimSpace(v.Guard), "else") || strings.EqualFold(strings.TrimSpace(v.Guard), "default") {
			v.Default = true
			v.Guard = ""
		}
		if v.Default && strings.TrimSpace(v.RawGuard) == "" {
			v.RawGuard = "else"
		}
		if v.RawGuard != "" && v.Guard == "" && !v.Default {
			errs = append(errs, fmt.Sprintf("[selector] variant %q guard `%s` is not a normalized Go request predicate — map the guard to request fields so dispatch can be verified", name, v.RawGuard))
		}
		want := ""
		if v.Guard != "" {
			ge, err := parser.ParseExpr(strings.TrimSpace(v.Guard))
			if err != nil {
				errs = append(errs, fmt.Sprintf("[selector] variant %q guard `%s` is not a valid Go predicate: %v", name, v.Guard, err))
			} else {
				want = canonExpr(ge, aliases)
			}
		}
		if !v.Default && want != "" && !idx.canons[want] {
			errs = append(errs, fmt.Sprintf("[selector] variant %q guard `%s` is not selected by any if/switch condition in the body", name, v.Guard))
		}
		if v.Method == "" {
			if v.Unresolved || strings.TrimSpace(v.RawGuard) != "" || v.Default {
				errs = append(errs, fmt.Sprintf("[selector] variant %q has no resolved store method — the cursor variant could not be mapped to a DB method; fix the plan/mapping instead of emitting an incomplete dispatch", name))
			}
		} else {
			var sites []selectorCallSite
			for _, c := range calls {
				if c.name == v.Method {
					sites = append(sites, c)
				}
			}
			if len(sites) == 0 {
				errs = append(errs, fmt.Sprintf("[selector] variant %q method %s is never called — run this variant under its selector guard", name, v.Method))
			} else if !(len(sel.Variants) == 1 && v.Guard == "" && !v.Default && sel.Selector == "" && strings.TrimSpace(v.RawGuard) == "") {
				for _, site := range sites {
					controlled := false
					for _, c := range site.stack {
						if v.Default {
							if c.kind == "default" && (selCanon == "" || selectorInCtx(c)) {
								controlled = true
								break
							}
							if c.kind == "else" && (selCanon == "" || selectorInCtx(c)) {
								controlled = true
								break
							}
							continue
						}
						if want != "" {
							if c.kind == "if" || c.kind == "case" {
								if ctxControlsGuard(c, want) {
									controlled = true
									break
								}
							}
							continue
						}
						// No explicit guard predicate: require the call to be
						// under a condition/switch case that tests the selector.
						if c.kind == "if" || c.kind == "case" {
							if selectorInCtx(c) {
								controlled = true
								break
							}
						}
					}
					if !controlled {
						if v.Default {
							errs = append(errs, fmt.Sprintf("[selector] default variant %q method %s is called outside the selector's default/else arm — move it under default:/else", name, v.Method))
						} else if v.Guard != "" {
							errs = append(errs, fmt.Sprintf("[selector] variant %q method %s is called unconditionally/outside its guard `%s` — move it under the selector guard", name, v.Method, v.Guard))
						} else {
							errs = append(errs, fmt.Sprintf("[selector] variant %q method %s is called unconditionally/hoisted — move it under its selector guard/condition", name, v.Method))
						}
						break
					}
				}
			}
		}
		for _, f := range v.Fields {
			f = strings.TrimSpace(f)
			if f != "" && !bodyMentionsField(body, f) {
				errs = append(errs, fmt.Sprintf("[selector] variant %q does not shape returned row field %q", name, f))
			}
		}
	}
	requireLoop := sel.RequireLoop
	if !requireLoop {
		for _, v := range sel.Variants {
			if v.MultiRow {
				requireLoop = true
			}
		}
	}
	if requireLoop && !hasLoop {
		errs = append(errs, "[selector] dynamic cursor body does not iterate fetched rows — range over the slice returned by the selected variant")
	}
	_ = fs
	return dedupeErrs(errs)
}

func selCtxForCase(tag ast.Expr, caseExprs []ast.Expr, aliases map[string]string) selectorCtx {
	ctx := selectorCtx{kind: "case", canons: map[string]bool{}, selectorCanons: map[string]bool{}}
	addExpr := func(e ast.Expr) {
		if e == nil {
			return
		}
		ast.Inspect(e, func(n ast.Node) bool {
			if ex, ok := n.(ast.Expr); ok {
				c := canonExpr(ex, aliases)
				ctx.canons[c] = true
				if tag != nil && e != nil {
					ctx.selectorCanons[c] = true
				}
			}
			return true
		})
	}
	addExpr(tag)
	tagCanon := ""
	if tag != nil {
		tagCanon = canonExpr(tag, aliases)
	}
	for _, ce := range caseExprs {
		addExpr(ce)
		ceCanon := canonExpr(ce, aliases)
		if tagCanon != "" {
			ctx.canons[canonBinary(token.EQL, tagCanon, ceCanon)] = true
		}
	}
	return ctx
}

// bodyAliases collects simple local aliases of request fields/selectors so
// `flag := request.Flag; if flag == "Y"` compares as the same predicate.
func bodyAliases(block *ast.BlockStmt) map[string]string {
	raw := map[string]ast.Expr{}
	ast.Inspect(block, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			if len(x.Lhs) == len(x.Rhs) {
				for i, lhs := range x.Lhs {
					id, ok := lhs.(*ast.Ident)
					if !ok || id.Name == "_" {
						continue
					}
					switch x.Rhs[i].(type) {
					case *ast.Ident, *ast.SelectorExpr:
						raw[id.Name] = x.Rhs[i]
					}
				}
			}
		case *ast.ValueSpec:
			for i, name := range x.Names {
				if i >= len(x.Values) || name.Name == "_" {
					continue
				}
				switch x.Values[i].(type) {
				case *ast.Ident, *ast.SelectorExpr:
					raw[name.Name] = x.Values[i]
				}
			}
		}
		return true
	})
	aliases := map[string]string{}
	for pass := 0; pass < 4; pass++ {
		changed := false
		for name, rhs := range raw {
			if _, ok := aliases[name]; ok {
				continue
			}
			aliases[name] = canonExpr(rhs, aliases)
			changed = true
		}
		if !changed {
			break
		}
	}
	return aliases
}

// canonExpr renders an expression into a stable, whitespace-free canonical
// form (with body aliases resolved and comparison operands ordered so
// `"Y" == flag` and `flag == "Y"` compare equal).
func canonExpr(e ast.Expr, aliases map[string]string) string {
	if e == nil {
		return ""
	}
	switch x := e.(type) {
	case *ast.ParenExpr:
		return canonExpr(x.X, aliases)
	case *ast.Ident:
		if v, ok := aliases[x.Name]; ok {
			return v
		}
		return x.Name
	case *ast.SelectorExpr:
		return canonExpr(x.X, aliases) + "." + x.Sel.Name
	case *ast.BasicLit:
		return strings.TrimSpace(x.Value)
	case *ast.UnaryExpr:
		return x.Op.String() + canonExpr(x.X, aliases)
	case *ast.BinaryExpr:
		l, r := canonExpr(x.X, aliases), canonExpr(x.Y, aliases)
		return canonBinary(x.Op, l, r)
	case *ast.CallExpr:
		parts := make([]string, 0, len(x.Args))
		for _, a := range x.Args {
			parts = append(parts, canonExpr(a, aliases))
		}
		return canonExpr(x.Fun, aliases) + "(" + strings.Join(parts, ",") + ")"
	case *ast.IndexExpr:
		return canonExpr(x.X, aliases) + "[" + canonExpr(x.Index, aliases) + "]"
	case *ast.SliceExpr:
		lo, hi := "", ""
		if x.Low != nil {
			lo = canonExpr(x.Low, aliases)
		}
		if x.High != nil {
			hi = canonExpr(x.High, aliases)
		}
		return canonExpr(x.X, aliases) + "[" + lo + ":" + hi + "]"
	case *ast.StarExpr:
		return "*" + canonExpr(x.X, aliases)
	case *ast.CompositeLit:
		return exprText(token.NewFileSet(), x)
	default:
		return strings.Join(strings.Fields(exprText(token.NewFileSet(), e)), " ")
	}
}

func canonBinary(op token.Token, l, r string) string {
	if op == token.EQL || op == token.NEQ {
		if isLitCanon(l) && !isLitCanon(r) {
			l, r = r, l
		}
	}
	if op == token.LAND || op == token.LOR {
		if l > r {
			l, r = r, l
		}
	}
	return "(" + l + " " + op.String() + " " + r + ")"
}

func isLitCanon(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	if s == "true" || s == "false" || s == "nil" {
		return true
	}
	c := s[0]
	return c == '"' || c == '`' || c == '\'' || (c >= '0' && c <= '9')
}

type conditionIndex struct {
	aliases map[string]string
	canons  map[string]bool
}

// collectConditionIndex gathers canonical predicates (whole conditions and
// all subexpressions, plus synthesized switch tag==case comparisons) from
// the body's if/for/switch conditions. Only condition text participates —
// reads in assignments/bodies never satisfy a guard.
func collectConditionIndex(block *ast.BlockStmt) *conditionIndex {
	aliases := bodyAliases(block)
	idx := &conditionIndex{aliases: aliases, canons: map[string]bool{}}
	addExpr := func(e ast.Expr) {
		if e == nil {
			return
		}
		ast.Inspect(e, func(n ast.Node) bool {
			if ex, ok := n.(ast.Expr); ok {
				idx.canons[canonExpr(ex, aliases)] = true
			}
			return true
		})
	}
	ast.Inspect(block, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.IfStmt:
			addExpr(x.Cond)
		case *ast.ForStmt:
			if x.Cond != nil {
				addExpr(x.Cond)
			}
		case *ast.SwitchStmt:
			for _, st := range x.Body.List {
				cc, ok := st.(*ast.CaseClause)
				if !ok {
					continue
				}
				if len(cc.List) == 0 {
					addExpr(x.Tag)
					continue
				}
				tagCanon := ""
				if x.Tag != nil {
					addExpr(x.Tag)
					tagCanon = canonExpr(x.Tag, aliases)
				}
				for _, ce := range cc.List {
					addExpr(ce)
					if x.Tag != nil {
						idx.canons[canonBinary(token.EQL, tagCanon, canonExpr(ce, aliases))] = true
					}
				}
			}
		}
		return true
	})
	return idx
}

func tokenInText(text, tok string) bool {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return false
	}
	normText := strings.Join(strings.Fields(text), " ")
	normTok := strings.Join(strings.Fields(tok), " ")
	if normTok == "" {
		return false
	}
	isWord := func(c byte) bool {
		return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
	}
	for offset := 0; offset <= len(normText)-len(normTok); {
		i := strings.Index(normText[offset:], normTok)
		if i < 0 {
			return false
		}
		i += offset
		end := i + len(normTok)
		prevOK := i == 0 || (!isWord(normText[i-1]) && normText[i-1] != '.')
		nextOK := end >= len(normText) || (!isWord(normText[end]) && normText[end] != '.')
		if prevOK && nextOK {
			return true
		}
		offset = i + 1
	}
	return false
}

func isFieldOnlyGuard(guard string) bool {
	e, err := parser.ParseExpr(strings.TrimSpace(guard))
	if err != nil {
		return false
	}
	for {
		if p, ok := e.(*ast.ParenExpr); ok {
			e = p.X
			continue
		}
		break
	}
	switch e.(type) {
	case *ast.Ident, *ast.SelectorExpr:
		return true
	}
	return false
}

// guardTokensPresent matches a guard/predicate against condition predicates
// (callers pass condition text such as a flow guard); it never accepts a
// mere identifier read in the body.
func guardTokensPresent(text, guard string) bool {
	guard = strings.TrimSpace(guard)
	if guard == "" {
		return true
	}
	// Wrap the condition text as an if statement and match via the same
	// canonical predicate index the body gate uses.
	fs := token.NewFileSet()
	src := "package p\nfunc _() { if " + text + " { } }\n"
	f, err := parser.ParseFile(fs, "cond.go", src, 0)
	if err != nil {
		return false
	}
	var block *ast.BlockStmt
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
			block = fd.Body
		}
	}
	if block == nil {
		return false
	}
	idx := collectConditionIndex(block)
	if isFieldOnlyGuard(guard) {
		return fieldGuardPresent(idx, guard)
	}
	return guardMatchesConditionIndex(idx, guard)
}

func fieldGuardPresent(idx *conditionIndex, guard string) bool {
	if idx == nil {
		return false
	}
	e, err := parser.ParseExpr(strings.TrimSpace(guard))
	if err != nil {
		return false
	}
	want := canonExpr(e, idx.aliases)
	return idx.canons[want]
}

func guardMatchesConditionIndex(idx *conditionIndex, guard string) bool {
	if idx == nil {
		return false
	}
	e, err := parser.ParseExpr(strings.TrimSpace(guard))
	if err != nil {
		return false
	}
	return idx.canons[canonExpr(e, idx.aliases)]
}

// bodyMentionsField reports whether field appears as a real Go identifier or
// selector field in the body (comments/string literals ignored).
func bodyMentionsField(body, field string) bool {
	_, block, _, ok := parseAnyBodyBlockFset(body)
	if !ok {
		return tokenInText(stripGoCommentsAndStrings(body), field)
	}
	found := false
	ast.Inspect(block, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			if x.Sel.Name == field {
				found = true
			}
		case *ast.Ident:
			if x.Name == field {
				found = true
			}
		}
		return !found
	})
	return found
}

// legacyErrorCodePresent reports whether code appears in an actual error
// construction/return/error-field assignment in reachable code. Comments and
// inert string literals cannot satisfy the legacy error-code contract.
func legacyErrorCodePresent(body, code string) bool {
	if strings.TrimSpace(code) == "" {
		return false
	}
	_, block, _, ok := parseAnyBodyBlockFset(body)
	if !ok || block == nil {
		return false
	}
	exprHasCode := func(e ast.Expr) bool {
		found := false
		ast.Inspect(e, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if ok && lit.Kind == token.STRING && strings.Contains(lit.Value, code) {
				found = true
				return false
			}
			return !found
		})
		return found
	}
	collectIdents := func(e ast.Expr, out map[string]bool) {
		if e == nil {
			return
		}
		ast.Inspect(e, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.Ident:
				out[x.Name] = true
			case *ast.SelectorExpr:
				out[x.Sel.Name] = true
			}
			return true
		})
	}
	varAssigns := map[string][]ast.Expr{}
	errIdents := map[string]bool{}
	found := false
	addErrorExpr := func(e ast.Expr) {
		if e == nil {
			return
		}
		if exprHasCode(e) {
			found = true
		}
		collectIdents(e, errIdents)
	}
	var errTargetName func(ast.Expr) string
	errTargetName = func(e ast.Expr) string {
		switch x := e.(type) {
		case *ast.Ident:
			return x.Name
		case *ast.SelectorExpr:
			return x.Sel.Name
		case *ast.StarExpr:
			return errTargetName(x.X)
		}
		return ""
	}
	isErrName := func(name string) bool {
		l := strings.ToLower(name)
		return l == "err" || strings.Contains(l, "err") || strings.Contains(l, "msg") || l == "message"
	}
	ast.Inspect(block, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			if isErrorConstructorCall(x) {
				for _, a := range x.Args {
					addErrorExpr(a)
				}
			}
		case *ast.ReturnStmt:
			for _, r := range x.Results {
				// Returning a constructed error is handled by the CallExpr
				// branch; a direct returned string containing the code is
				// also a real return path.
				if exprHasCode(r) {
					// Only treat direct return of a code-bearing value as
					// semantic when it is not a bare discarded expression.
					found = true
				}
				collectIdents(r, errIdents)
			}
		case *ast.AssignStmt:
			rhsOf := func(i int) ast.Expr {
				if len(x.Rhs) == len(x.Lhs) {
					return x.Rhs[i]
				}
				if len(x.Rhs) == 1 {
					return x.Rhs[0]
				}
				return nil
			}
			for i, lhs := range x.Lhs {
				rhs := rhsOf(i)
				if rhs == nil {
					continue
				}
				name := errTargetName(lhs)
				if l, ok := lhs.(*ast.Ident); ok {
					if l.Name != "_" {
						varAssigns[l.Name] = append(varAssigns[l.Name], rhs)
					}
					// A bare error-ish local assignment is only semantic once
					// that local is consumed in an error context (errors.New,
					// return, or an error-field assignment); assigning a
					// literal to an unused `msg` local is inert.
					continue
				}
				if isErrName(name) {
					addErrorExpr(rhs)
				}
			}
		case *ast.ValueSpec:
			for i, name := range x.Names {
				if i >= len(x.Values) {
					continue
				}
				if name.Name != "_" {
					varAssigns[name.Name] = append(varAssigns[name.Name], x.Values[i])
				}
			}
		case *ast.KeyValueExpr:
			if id, ok := x.Key.(*ast.Ident); ok && isErrName(id.Name) {
				addErrorExpr(x.Value)
			}
		}
		return true
	})
	if found {
		return true
	}
	// Resolve simple string variables used in an error context:
	// `msg := "S99001"; return nil, errors.New(msg)`.
	for pass := 0; pass < 6 && !found; pass++ {
		changed := false
		for name := range errIdents {
			for _, rhs := range varAssigns[name] {
				if exprHasCode(rhs) {
					found = true
					break
				}
				before := len(errIdents)
				collectIdents(rhs, errIdents)
				if len(errIdents) != before {
					changed = true
				}
			}
			if found {
				break
			}
		}
		if found || !changed {
			break
		}
	}
	return found
}

func isErrorConstructorCall(call *ast.CallExpr) bool {
	if call == nil {
		return false
	}
	name := ""
	switch fn := call.Fun.(type) {
	case *ast.SelectorExpr:
		name = fn.Sel.Name
		if pkg, ok := fn.X.(*ast.Ident); ok {
			if (pkg.Name == "errors" && name == "New") || (pkg.Name == "fmt" && name == "Errorf") {
				return true
			}
		}
	case *ast.Ident:
		name = fn.Name
	}
	l := strings.ToLower(name)
	return l == "newerror" || strings.HasPrefix(l, "errorf") || (strings.HasPrefix(l, "new") && strings.Contains(l, "error"))
}

// contractParityErrs checks required legacy error codes, guards/FNOTPRES/
// session contract, and response fields against the body (the view is used
// for presence-guard extraction when guards are not explicitly supplied).
// Each missing item yields an explicit, category-tagged note naming the
// missing code/guard/field.
func contractParityErrs(view, body string, errCodes, guards, responseFields []string, opts ...BodyGateOptions) []string {
	var errs []string
	for _, code := range errCodes {
		code = strings.TrimSpace(code)
		if code == "" {
			continue
		}
		if !legacyErrorCodePresent(body, code) {
			errs = append(errs, fmt.Sprintf("[error-parity] legacy error code %s is missing from the body's error paths — return errors.New(\"%s...\")/fmt.Errorf on that failure path (a comment or inert string does not satisfy the contract)", code, code))
		}
	}
	allGuards := append([]string{}, guards...)
	if view != "" {
		allGuards = append(allGuards, extractViewPresenceGuards(view)...)
	}
	seenGuard := map[string]bool{}
	for _, g := range allGuards {
		g = strings.TrimSpace(g)
		if g == "" || seenGuard[g] {
			continue
		}
		seenGuard[g] = true
		if !contractGuardPresent(body, g) {
			errs = append(errs, fmt.Sprintf("[guard-parity] required guard/FNOTPRES/session contract missing from body: %s — keep the guard/fallback live as an if/switch predicate on the field", g))
		}
	}
	errs = append(errs, responseCompletenessErrs(body, responseFields, opts...)...)
	if len(opts) > 0 {
		o := opts[0]
		if o.DynamicSelector != nil {
			errs = append(errs, dynamicSelectorErrs(body, *o.DynamicSelector)...)
		}
		if o.RequireWork {
			errs = append(errs, noOpConstantErrs(body, true)...)
			errs = append(errs, emptyBranchErrs(body)...)
		}
		if o.RejectUnexpected {
			errs = append(errs, unexpectedCallErrs(body, o.AllowedStore, o.AllowedHelpers)...)
		}
	}
	return errs
}

// contractGuardPresent checks a guard reference against the body's actual
// if/switch predicates: expression guards must match a condition structurally,
// and field-only guards require the field to be tested in a condition, not
// merely read somewhere in the body.
func contractGuardPresent(body, guard string) bool {
	_, block, _, ok := parseAnyBodyBlockFset(body)
	if !ok || block == nil {
		return false
	}
	idx := collectConditionIndex(block)
	if isFieldOnlyGuard(guard) {
		return fieldGuardPresent(idx, guard)
	}
	return guardMatchesConditionIndex(idx, guard)
}

func extractViewPresenceGuards(view string) []string {
	re := regexp.MustCompile(`request\.([A-Za-z_][A-Za-z0-9_]*)`)
	var out []string
	seen := map[string]bool{}
	for _, ln := range strings.Split(view, "\n") {
		t := strings.TrimSpace(ln)
		if !strings.HasPrefix(t, "if ") {
			continue
		}
		if !strings.Contains(t, `""`) && !strings.Contains(t, "FNOTPRES") {
			continue
		}
		for _, m := range re.FindAllStringSubmatch(t, -1) {
			g := "request." + m[1]
			if !seen[g] {
				seen[g] = true
				out = append(out, g)
			}
		}
	}
	return out
}

// controllerSQLLeakRe matches SQL statement shapes in controller string
// literals (same contract as the PF-6.5 SQL-free artifact scan).
var controllerSQLLeakRe = regexp.MustCompile(`(?is)\bselect\s+(?:\*|distinct\b|[\w."]+\s*,|[\w."]+\s+from\b)|\binsert\s+into\b|\bupdate\s+[\w."]+\s+set\b|\bdelete\s+from\b|\bmerge\s+into\b|\bexec\s+sql\b`)

// controllerSQLErrs rejects raw SQL string literals in controller/helper
// bodies: SQL belongs exclusively in generated db methods.
func controllerSQLErrs(body string) []string {
	fs, block, off, ok := parseAnyBodyBlockFset(body)
	if !ok || block == nil {
		return nil
	}
	var errs []string
	ast.Inspect(block, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		val := strings.Trim(lit.Value, "\"`")
		if controllerSQLLeakRe.MatchString(val) {
			errs = append(errs, fmt.Sprintf("[sql] line %d: SQL string literal in controller body — call the generated store method instead of writing SQL", fs.Position(lit.Pos()).Line-off))
		}
		return true
	})
	return errs
}

// exprText renders an AST expression back to source (whitespace-normalized
// by go/printer), independent of which synthetic prelude the parse used.
func exprText(fs *token.FileSet, n ast.Node) string {
	if n == nil {
		return ""
	}
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, fs, n); err != nil {
		return ""
	}
	return buf.String()
}

// unexpectedCallErrs rejects invented store/helper calls: every call whose
// selector base is the store receiver must name a declared store method, and
// every receiver helper call must name a declared helper. nil allow-sets
// disable that half of the check (callers without a contract stay silent).
func unexpectedCallErrs(body string, allowedStore, allowedHelpers map[string]bool) []string {
	fs, block, off, ok := parseAnyBodyBlockFset(body)
	if !ok {
		return nil
	}
	var errs []string
	seen := map[string]bool{}
	ast.Inspect(block, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		base, method := selectorBase(sel.X), sel.Sel.Name
		isStore := base == "store" || strings.HasSuffix(base, ".store")
		if isStore && allowedStore != nil && !allowedStore[method] {
			key := "store." + method
			if !seen[key] {
				seen[key] = true
				errs = append(errs, fmt.Sprintf("[undeclared-call] line %d: store method %s is not in the declared store contract — call only the DB contract methods", fs.Position(call.Pos()).Line-off, method))
			}
			return true
		}
		isRecvHelper := (base == common.GoCtrlRecv || base == common.GoStoreRecv) && !isStore
		if isRecvHelper && allowedHelpers != nil && !allowedHelpers[method] {
			key := "helper." + method
			if !seen[key] {
				seen[key] = true
				errs = append(errs, fmt.Sprintf("[undeclared-call] line %d: helper method %s is not in the declared helper contract — call only generated helpers", fs.Position(call.Pos()).Line-off, method))
			}
		}
		return true
	})
	return errs
}

// helperBodyGateErrs is the shared contract-complete gate for synthesized
// helper/stub bodies: no placeholders, no panic, no swallowed errors, no
// ignored params, no no-op/constant return, and no empty/unconditional
// branches.
func helperBodyGateErrs(body string, params []plan.FnParam, opts BodyGateOptions) []string {
	var errs []string
	errs = append(errs, placeholderMarkerErrs(body)...)
	errs = append(errs, panicErrs(body)...)
	errs = append(errs, swallowedErrorErrs(body, opts.StoreReceiver)...)
	errs = append(errs, ignoredParamErrsWithOptions(body, params, opts.OptionalParams)...)
	errs = append(errs, noOpConstantErrs(body, true)...)
	errs = append(errs, emptyBranchErrs(body)...)
	errs = append(errs, controllerSQLErrs(body)...)
	if opts.RejectUnexpected {
		errs = append(errs, unexpectedCallErrs(body, opts.AllowedStore, opts.AllowedHelpers)...)
	}
	return errs
}

// parseAnyBodyBlock parses either a complete function/method or bare
// statements into its body block with a body-relative line offset.
func parseAnyBodyBlock(body string) (*token.FileSet, *ast.BlockStmt, int, bool) {
	fs, block, off, ok := parseAnyBodyBlockFset(body)
	if !ok {
		return nil, nil, 0, false
	}
	return fs, block, off, true
}

func parseAnyBodyBlockFset(body string) (*token.FileSet, *ast.BlockStmt, int, bool) {
	if fs, fd, off, ok := parseFuncDecl(body); ok && fd.Body != nil {
		return fs, fd.Body, off, true
	}
	fs, block, off, ok := parseBodyWrapped(body)
	return fs, block, off, ok
}

// parseFuncDecl parses a complete function or method declaration (with
// package prelude if absent) and returns its FuncDecl and the line offset
// needed to map positions back to body-relative lines.
func parseFuncDecl(body string) (*token.FileSet, *ast.FuncDecl, int, bool) {
	src := body
	off := 0
	if !strings.Contains(src, "package ") {
		src = "package controller\n\n" + src
		off = 2
	}
	fs := token.NewFileSet()
	f, err := parser.ParseFile(fs, "gate.go", src, 0)
	if err != nil {
		return nil, nil, 0, false
	}
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok {
			return fs, fd, off, true
		}
	}
	return nil, nil, 0, false
}

func helperWrapOffset(body string) int {
	if !strings.Contains(body, "package ") {
		return 2
	}
	return 0
}

func wrappedForBody(body string) string {
	if strings.Contains(body, "package ") {
		return body
	}
	return "package controller\n\n" + body
}

func exprSource(wrapped string, fset *token.FileSet, n ast.Node) string {
	if n == nil {
		return ""
	}
	start := fset.Position(n.Pos()).Offset
	end := fset.Position(n.End()).Offset
	if start < 0 || end > len(wrapped) || start >= end {
		return ""
	}
	return wrapped[start:end]
}
