package convert

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"tux-migration-tool/internal/gen"
	"tux-migration-tool/internal/ledger"
	"tux-migration-tool/internal/plan"
)

// addResultFile records one emitted artifact in Result.Files, deduped: the
// controller/fns files are appended once per generated method, so the raw
// slice used to repeat the same path N times and inflated the file count.
func addResultFile(res *Result, path string) {
	if res == nil || path == "" {
		return
	}
	clean := filepath.Clean(path)
	for _, f := range res.Files {
		if filepath.Clean(f) == clean {
			return
		}
	}
	res.Files = append(res.Files, path)
}

// recordControllerPlaceholder accounts one emitted controller placeholder.
func recordControllerPlaceholder(res *Result, name string) {
	if res == nil {
		return
	}
	res.PlaceholderControllers++
	if !containsString(res.Placeholders, name) {
		res.Placeholders = append(res.Placeholders, name)
	}
}

// recordHelperPlaceholder accounts one emitted fn-helper placeholder.
func recordHelperPlaceholder(res *Result, name string) {
	if res == nil {
		return
	}
	res.PlaceholderHelpers++
	if !containsString(res.Placeholders, name) {
		res.Placeholders = append(res.Placeholders, name)
	}
}

func containsString(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

// unitLedgerMeta returns the plan unit's kind/name for a ledger transition,
// falling back to the artifact's synthetic kind/name when the id does not
// match a plan unit (defensive: ledger entries stay aligned with the plan).
func unitLedgerMeta(p *plan.Plan, id, fallbackKind, fallbackName string) (kind, name string) {
	if p != nil {
		for _, u := range p.Units {
			if u.ID == id {
				return string(u.Kind), u.Name
			}
		}
	}
	return fallbackKind, fallbackName
}

// missingPlannedUnits reconciles the plan, ledger and emitted tree:
//   - every planned controller/handler/db/interface unit has a terminal
//     ledger state (not missing/planned);
//   - every planned controller/fn-helper/db/handler method exists in the
//     generated tree;
//   - every method declared by the controller/db/handler interfaces has an
//     implementation in the corresponding package (interface satisfaction).
//
// The returned entries are stable, sorted strings ready for the summary JSON
// and the fail-closed error.
func missingPlannedUnits(opts Options, svc *gen.Service, ctrlFilePath, fnFilePath, dbFilePath string) []string {
	if opts.Plan == nil {
		return nil
	}
	set := map[string]bool{}
	add := func(s string) { set[s] = true }

	ctrlDir := filepath.Dir(ctrlFilePath)
	var dbDir string
	handlerDir := ""
	if svc != nil && svc.Mapping != nil {
		if p, err := opts.absPath(opts.BaseDir, svc.Mapping.ImportPath("handler")); err == nil {
			handlerDir = p
		}
	}
	if dbFilePath != "" {
		dbDir = filepath.Dir(dbFilePath)
	} else if svc != nil && svc.Mapping != nil {
		if p, err := opts.absPath(opts.BaseDir, svc.Mapping.ImportPath("db")); err == nil {
			dbDir = p
		}
	}

	// Package method sets (live function declarations with a receiver).
	ctrlMethods := packageMethods(ctrlDir)
	dbMethods := packageMethods(dbDir)
	handlerMethods := packageMethods(handlerDir)

	// Ledger terminal-state check and method-existence check per unit.
	for _, u := range opts.Plan.Units {
		if u.Kind == plan.KindMocks {
			continue // mocks are regenerated outside convert.Run (best-effort)
		}
		entry, ok := opts.Ledger.Units[u.ID]
		if !ok || entry == nil || !isTerminalStatus(entry.Status) {
			add("unit:" + string(u.Kind) + ":" + u.Name)
		}
		switch u.Kind {
		case plan.KindControllerMethod:
			if !ctrlMethods[u.Name] {
				add("controller:" + u.Name)
			}
		case plan.KindFnHelper:
			if !ctrlMethods[u.Name] {
				add("helper:" + u.Name)
			}
		case plan.KindDBMethod:
			if !dbMethods[u.Name] {
				add("db:" + u.Name)
			}
		case plan.KindHandlerMethod:
			if !handlerMethods[u.Name] {
				add("handler:" + u.Name)
			}
		}
		if u.Kind == plan.KindControllerMethod || u.Kind == plan.KindFnHelper || u.Kind == plan.KindDBMethod || u.Kind == plan.KindHandlerMethod {
			if path, err := opts.absPath(opts.BaseDir, u.TargetPath); err == nil {
				if _, serr := os.Stat(path); os.IsNotExist(serr) {
					add("file:" + filepath.ToSlash(relPath(opts.BaseDir, path)))
				}
			}
		}
	}

	// Interface satisfaction: every interface method needs a live method in
	// the same package (implementers live in sibling files).
	if ctrlDir != "" {
		for _, m := range interfaceMethods(filepath.Join(ctrlDir, "interface.go")) {
			if !ctrlMethods[m] {
				add("interface:controller." + m)
			}
		}
	}
	if dbDir != "" {
		for _, m := range interfaceMethods(filepath.Join(dbDir, "interface.go")) {
			if !dbMethods[m] {
				add("interface:db." + m)
			}
		}
	}
	if handlerDir != "" {
		for _, m := range interfaceMethods(filepath.Join(handlerDir, "interface.go")) {
			if !handlerMethods[m] {
				add("interface:handler." + m)
			}
		}
	}

	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func isTerminalStatus(s ledger.UnitStatus) bool {
	switch s {
	case ledger.StatusAppended, ledger.StatusValidated, ledger.StatusFailed,
		ledger.StatusSkipped, ledger.StatusPlaceholder, ledger.StatusDeviated, ledger.StatusBlocked:
		return true
	}
	return false
}

// packageMethods parses every non-test, non-mock .go file in dir and returns
// the names of declared methods (receiver functions). Generated mocks are
// excluded so a mock method can never mask a missing concrete controller /
// store / interface method; methods declared on mock receiver types are
// ignored for the same reason. Unparseable/missing dirs yield an empty set
// (callers report the resulting missing units).
func packageMethods(dir string) map[string]bool {
	out := map[string]bool{}
	if dir == "" {
		return out
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		if isMockFileName(e.Name()) {
			continue
		}
		addDeclaredMethods(filepath.Join(dir, e.Name()), out)
	}
	return out
}

// isMockFileName reports whether name is a generated-mock file (mock_*.go /
// *_mock.go) that must not participate in interface-satisfaction checks.
func isMockFileName(name string) bool {
	base := strings.ToLower(filepath.Base(name))
	return strings.HasPrefix(base, "mock_") || strings.HasSuffix(base, "_mock.go")
}

// mockReceiver reports whether a method receiver's base type name is a
// generated mock type (MockSvcStore, MockSvcController, ...).
func mockReceiver(recv *ast.FieldList) bool {
	if recv == nil || len(recv.List) == 0 {
		return false
	}
	typ := recv.List[0].Type
	for {
		switch t := typ.(type) {
		case *ast.StarExpr:
			typ = t.X
		case *ast.IndexExpr:
			typ = t.X
		case *ast.IndexListExpr:
			typ = t.X
		case *ast.Ident:
			return strings.HasPrefix(t.Name, "Mock")
		default:
			return false
		}
	}
}

func addDeclaredMethods(path string, out map[string]bool) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	if err != nil || f == nil {
		return
	}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Recv == nil || mockReceiver(fd.Recv) {
			continue
		}
		out[fd.Name.Name] = true
	}
}

// interfaceMethods parses path and returns every named interface method
// across all interfaces declared in the file (nil on missing/unparseable).
func interfaceMethods(path string) []string {
	if path == "" {
		return nil
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	if err != nil || f == nil {
		return nil
	}
	var out []string
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			it, ok := ts.Type.(*ast.InterfaceType)
			if !ok || it.Methods == nil {
				continue
			}
			for _, m := range it.Methods.List {
				for _, n := range m.Names {
					out = append(out, n.Name)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

// orphanQueries lists IR/mapping queries that no plan unit owns and no
// explicit plan.Skipped record explains. These are silent drops — the
// reconciliation surfaces them (strict mode fails on them).
func orphanQueries(opts Options) []string {
	if opts.Plan == nil {
		return nil
	}
	covered := map[string]bool{}
	for _, u := range opts.Plan.Units {
		for _, qid := range u.QueryIDs {
			covered[qid] = true
		}
	}
	skipped := map[string]bool{}
	for _, s := range opts.Plan.Skipped {
		skipped[s.QueryID] = true
	}
	set := map[string]bool{}
	consider := func(id string) {
		if id == "" || covered[id] || skipped[id] {
			return
		}
		set[id] = true
	}
	if opts.Main != nil {
		for _, q := range opts.Main.Queries {
			if q.DuplicateOf != "" {
				continue
			}
			consider(q.ID)
		}
	}
	for _, f := range opts.FnFiles {
		if f == nil {
			continue
		}
		for _, q := range f.Queries {
			if q.DuplicateOf != "" {
				continue
			}
			consider(q.ID)
		}
	}
	if opts.Plan.Mapping != nil {
		for qid := range opts.Plan.Mapping.DBMethods {
			consider(qid)
		}
	}
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// planQueryIDs gathers the IR query IDs (main + fn files) for the
// reconciliation's orphan-query check.
func planQueryIDs(opts Options) []string {
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	if opts.Main != nil {
		for _, q := range opts.Main.Queries {
			if q.DuplicateOf == "" {
				add(q.ID)
			}
		}
	}
	for _, f := range opts.FnFiles {
		if f == nil {
			continue
		}
		for _, q := range f.Queries {
			if q.DuplicateOf == "" {
				add(q.ID)
			}
		}
	}
	sort.Strings(out)
	return out
}
