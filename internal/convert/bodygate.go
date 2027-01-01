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
// not flagged.
func ignoredParamErrs(body string, params []plan.FnParam) []string {
	fs, fd, _, ok := parseFuncDecl(body)
	if !ok || fd.Body == nil {
		return nil
	}
	names := map[string]token.Pos{}
	if len(params) > 0 {
		for _, p := range params {
			if p.Name == "" || strings.HasPrefix(p.Name, "_") || p.Name == common.GoCtx || p.Name == "ctx" {
				continue
			}
			names[p.Name] = fd.Pos()
		}
	}
	// Also include any declaration parameters not listed by the caller so a
	// synthesized signature with an extra unused parameter is caught.
	if fd.Type != nil && fd.Type.Params != nil {
		for _, f := range fd.Type.Params.List {
			for _, id := range f.Names {
				if id.Name == "_" || strings.HasPrefix(id.Name, "_") || id.Name == common.GoCtx || id.Name == "ctx" {
					continue
				}
				if _, ok := names[id.Name]; !ok {
					names[id.Name] = id.Pos()
				}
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
// dropped implementation, not a legitimate helper).
func noOpConstantErrs(body string, requireWork bool) []string {
	fs, blk, off, ok := parseAnyBodyBlockFset(body)
	if !ok || blk == nil {
		return nil
	}
	if len(blk.List) == 0 {
		return []string{"[noop] the accepted body is empty — implement the legacy logic before returning"}
	}
	hasWork := false
	hasReturn := false
	allConstReturns := true
	ast.Inspect(blk, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
			hasWork = true
		case *ast.AssignStmt:
			hasWork = true
		case *ast.CallExpr:
			hasWork = true
		case *ast.IfStmt:
			if x.Body != nil && len(x.Body.List) > 0 {
				hasWork = true
			}
		case *ast.ReturnStmt:
			hasReturn = true
			if len(x.Results) == 0 {
				return true
			}
			for _, r := range x.Results {
				if !isConstExpr(r) {
					allConstReturns = false
					hasWork = true
				}
			}
		}
		return true
	})
	var errs []string
	if hasReturn && allConstReturns && !hasWork {
		errs = append(errs, fmt.Sprintf("[constant-return] line %d: body only returns constant value(s) — implement the legacy computation/logic instead of a constant seam", fs.Position(blk.Pos()).Line-off))
		return errs
	}
	if requireWork && !hasWork {
		errs = append(errs, fmt.Sprintf("[noop] line %d: body performs no work (no branch, loop, assignment, or call) — implement the legacy logic shown in the view", fs.Position(blk.Pos()).Line-off))
	}
	return errs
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
// literal (a wrong-path/constant-instead-of-row heuristic).
func responseCompletenessErrs(body string, required []string, opts ...BodyGateOptions) []string {
	if len(required) == 0 {
		return nil
	}
	fs, block, off, ok := parseAnyBodyBlockFset(body)
	if !ok {
		return nil
	}
	type use struct {
		line   int
		constV bool
	}
	uses := map[string][]use{}
	mark := func(name string, pos token.Pos, isConst bool) {
		if name == "" {
			return
		}
		uses[name] = append(uses[name], use{line: fs.Position(pos).Line - off, constV: isConst})
	}
	ast.Inspect(block, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.KeyValueExpr:
			if id, ok := x.Key.(*ast.Ident); ok {
				mark(id.Name, id.Pos(), isConstExpr(x.Value))
			}
		case *ast.AssignStmt:
			for i, lhs := range x.Lhs {
				var name string
				switch l := lhs.(type) {
				case *ast.SelectorExpr:
					name = l.Sel.Name
				case *ast.Ident:
					name = l.Name
				}
				_ = i
				mark(name, lhs.Pos(), false)
			}
		}
		return true
	})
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
		for _, u := range us {
			if !u.constV {
				nonConst = true
				break
			}
		}
		if !nonConst {
			errs = append(errs, fmt.Sprintf("[response-completeness] line %d: response field %q is set only to a constant/zero literal — map it from the returned row field (row.X.String) instead", us[0].line, f))
		}
	}
	return errs
}

// SelectorVariantContract is one dynamic cursor variant: its guard predicate,
// the method it runs, and the row fields it shapes. Supplied by flow
// metadata when the pipeline has it.
type SelectorVariantContract struct {
	Name     string
	Guard    string
	Method   string
	Fields   []string
	MultiRow bool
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

func selectorContractErrs(body string, sel SelectorContract) []string {
	if len(sel.Variants) == 0 && sel.Selector == "" && !sel.RequireLoop {
		return nil
	}
	fs, block, off, ok := parseAnyBodyBlockFset(body)
	if !ok {
		return nil
	}
	type control struct {
		cond  string
		start token.Pos
		end   token.Pos
	}
	var controls []control
	addCond := func(cond string, start, end token.Pos) {
		if strings.TrimSpace(cond) == "" {
			return
		}
		controls = append(controls, control{cond: cond, start: start, end: end})
	}
	ast.Inspect(block, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.IfStmt:
			addCond(exprText(fs, x.Cond), x.Pos(), x.End())
		case *ast.SwitchStmt:
			tag := exprText(fs, x.Tag)
			var cases []string
			for _, st := range x.Body.List {
				cc, ok := st.(*ast.CaseClause)
				if !ok {
					continue
				}
				var cparts []string
				for _, ce := range cc.List {
					if cs := exprText(fs, ce); cs != "" {
						cparts = append(cparts, cs)
					}
				}
				cs := strings.Join(cparts, ", ")
				cases = append(cases, cs)
				addCond(strings.TrimSpace(tag+" "+cs), cc.Pos(), cc.End())
			}
			addCond(strings.TrimSpace(tag+" "+strings.Join(cases, " ")), x.Pos(), x.End())
		case *ast.ForStmt:
			if x.Cond != nil {
				addCond(exprText(fs, x.Cond), x.Body.Pos(), x.Body.End())
			}
		}
		return true
	})
	type callSite struct {
		name string
		pos  token.Pos
	}
	var calls []callSite
	ast.Inspect(block, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fn := call.Fun.(type) {
		case *ast.SelectorExpr:
			calls = append(calls, callSite{fn.Sel.Name, call.Pos()})
		case *ast.Ident:
			calls = append(calls, callSite{fn.Name, call.Pos()})
		}
		return true
	})
	hasLoop := false
	ast.Inspect(block, func(n ast.Node) bool {
		switch n.(type) {
		case *ast.ForStmt, *ast.RangeStmt:
			hasLoop = true
		}
		return true
	})
	var errs []string
	selectorTested := false
	if sel.Selector != "" {
		for _, ctrl := range controls {
			if tokenInText(ctrl.cond, sel.Selector) {
				selectorTested = true
				break
			}
		}
	}
	if sel.Selector != "" && len(sel.Variants) > 0 && !selectorTested {
		errs = append(errs, fmt.Sprintf("[selector] selector %q is never tested in a condition — dispatch is hoisted/missing; branch on the selector before running variants", sel.Selector))
	}
	for _, v := range sel.Variants {
		name := v.Name
		if name == "" {
			name = v.Method
		}
		if v.Guard != "" {
			matched := false
			for _, ctrl := range controls {
				if guardTokensPresent(ctrl.cond, v.Guard) {
					matched = true
					break
				}
			}
			if !matched {
				errs = append(errs, fmt.Sprintf("[selector] variant %q guard `%s` is not selected by any if/switch condition in the body", name, v.Guard))
			}
		}
		if v.Method != "" {
			var sites []token.Pos
			for _, c := range calls {
				if c.name == v.Method {
					sites = append(sites, c.pos)
				}
			}
			if len(sites) == 0 {
				errs = append(errs, fmt.Sprintf("[selector] variant %q method %s is never called — run this variant under its selector guard", name, v.Method))
			} else {
				// A single variant with no guard/selector is the ordinary
				// non-dynamic path: calling it unconditionally is correct.
				if len(sel.Variants) == 1 && v.Guard == "" && sel.Selector == "" {
					continue
				}
				for _, pos := range sites {
					controlled := false
					for _, ctrl := range controls {
						if pos < ctrl.start || pos >= ctrl.end {
							continue
						}
						if v.Guard != "" && guardTokensPresent(ctrl.cond, v.Guard) {
							controlled = true
							break
						}
						if v.Guard == "" && sel.Selector != "" && tokenInText(ctrl.cond, sel.Selector) {
							controlled = true
							break
						}
						if v.Guard == "" && sel.Selector == "" {
							controlled = true
							break
						}
					}
					if !controlled {
						errs = append(errs, fmt.Sprintf("[selector] variant %q method %s is called unconditionally/hoisted — move it under its selector guard/condition", name, v.Method))
						break
					}
				}
			}
		}
		for _, f := range v.Fields {
			if strings.TrimSpace(f) != "" && !strings.Contains(body, f) {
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
	_ = off
	return errs
}

func tokenInText(text, tok string) bool {
	if strings.TrimSpace(tok) == "" {
		return false
	}
	if strings.Contains(text, tok) {
		return true
	}
	for _, part := range strings.Split(tok, ".") {
		if part != "" && strings.Contains(text, part) {
			return true
		}
	}
	return false
}

// guardTokensPresent matches a required guard/predicate against body text:
// direct normalized containment wins; otherwise all string/number literals
// and at least one significant identifier from the guard must appear.
func guardTokensPresent(text, guard string) bool {
	normText := strings.Join(strings.Fields(text), " ")
	normGuard := strings.Join(strings.Fields(guard), " ")
	if normGuard == "" {
		return true
	}
	if strings.Contains(normText, normGuard) {
		return true
	}
	// Literal tokens must all survive (the comparison value is the guard's
	// substance); identifier tokens need at least one match.
	lits := quotedOrNumRe.FindAllString(normGuard, -1)
	for _, lit := range lits {
		if !strings.Contains(text, lit) {
			return false
		}
	}
	idents := identRe.FindAllString(stripQuoted(normGuard), -1)
	significant := 0
	matched := false
	for _, id := range idents {
		if len(id) < 2 || goGuardKeywords[id] {
			continue
		}
		significant++
		if strings.Contains(text, id) {
			matched = true
		}
	}
	if significant == 0 {
		return len(lits) > 0
	}
	return matched
}

var quotedOrNumRe = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|\b\d+(?:\.\d+)?\b`)
var goGuardKeywords = map[string]bool{
	"if": true, "else": true, "for": true, "range": true, "switch": true, "case": true,
	"default": true, "return": true, "true": true, "false": true, "nil": true, "and": true,
	"or": true, "not": true, "request": true, "ctx": true, "err": true, "data": true,
	"func": true, "var": true, "string": true, "int": true, "int64": true, "bool": true,
}

func stripQuoted(s string) string {
	var sb strings.Builder
	inStr, inChar, esc := false, false, false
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
		default:
			sb.WriteByte(c)
		}
	}
	return sb.String()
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
		if !strings.Contains(body, code) {
			errs = append(errs, fmt.Sprintf("[error-parity] legacy error code %s is missing from the body — return errors.New(\"%s...\") on that failure path (or retain the code in the error text)", code, code))
		}
	}
	allGuards := append([]string{}, guards...)
	if len(allGuards) == 0 && view != "" {
		allGuards = extractViewPresenceGuards(view)
	}
	for _, g := range allGuards {
		g = strings.TrimSpace(g)
		if g == "" {
			continue
		}
		if !contractGuardPresent(body, g) {
			errs = append(errs, fmt.Sprintf("[guard-parity] required guard/FNOTPRES/session contract missing from body: %s — keep the guard/fallback live (presence check, error code, or session contract)", g))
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

// contractGuardPresent checks a guard reference against the body, accepting
// either direct normalized text or an if-condition mentioning the field.
func contractGuardPresent(body, guard string) bool {
	if guardTokensPresent(body, guard) {
		return true
	}
	// Field-only guard reference (e.g. "request.SampleFlag"): accept an
	// if/switch condition that mentions it.
	if !strings.ContainsAny(guard, "=!<>\"'") {
		for _, cond := range bodyConditionTexts(body) {
			if tokenInText(cond, guard) {
				return true
			}
		}
	}
	return false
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

func bodyConditionTexts(body string) []string {
	fs, block, _, ok := parseAnyBodyBlockFset(body)
	if !ok {
		return nil
	}
	var out []string
	ast.Inspect(block, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.IfStmt:
			out = append(out, exprText(fs, x.Cond))
		case *ast.SwitchStmt:
			out = append(out, exprText(fs, x.Tag))
		case *ast.ForStmt:
			if x.Cond != nil {
				out = append(out, exprText(fs, x.Cond))
			}
		}
		return true
	})
	return out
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
	errs = append(errs, ignoredParamErrs(body, params)...)
	errs = append(errs, noOpConstantErrs(body, true)...)
	errs = append(errs, emptyBranchErrs(body)...)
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
