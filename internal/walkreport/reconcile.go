package walkreport

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"tux-migration-tool/internal/ledger"
	"tux-migration-tool/internal/plan"
	"tux-migration-tool/internal/validate"
)

// ReconcileInput carries the three authoritative sources the reconciliation
// compares: the plan (what should exist), the ledger (the terminal state each
// unit recorded) and the staged tree (what actually landed).
type ReconcileInput struct {
	Plan    *plan.Plan
	Mapping *plan.Mapping // optional; defaults to Plan.Mapping
	Ledger  *ledger.Ledger
	// Tree is the staged output root (either the convert BaseDir root or the
	// per-service subtree containing controller/, db/, ...).
	Tree string
	// Queries optionally supplies the IR query IDs (main + fn files) for
	// orphan detection alongside Plan.Skipped and Mapping.DBMethods keys.
	Queries []string
	// Compile is the compile/typecheck gate outcome (nil = not run).
	Compile *validate.Result
}

// StubInventory is the stub/seam census read from the generated tree.
//
// Synthesized counts stubs whose fnstubs.go body is an LLM-synthesized
// implementation. Declined counts planned stubs that did not synthesize
// (typed explicit-failure seams, legacy panics, or missing bodies) — typed
// seams are never classified as synthesized. Typed is the subset emitted as
// typed explicit-failure seams (the default stub form); Panic is the legacy
// panic subset. TPCallTyped counts separate tpcall placeholder seams.
type StubInventory struct {
	Planned     int      `json:"planned"`
	Synthesized int      `json:"synthesized"`
	Declined    int      `json:"declined"`
	Panic       int      `json:"panic"`
	Typed       int      `json:"typed"`
	TPCallTyped int      `json:"tpcall_typed,omitempty"`
	PanicNames  []string `json:"panic_names,omitempty"`
	TypedNames  []string `json:"typed_names,omitempty"`
	TPCallNames []string `json:"tpcall_names,omitempty"`
}

// CompileStatus is the reconciliation's compile/typecheck summary.
type CompileStatus struct {
	Ran           bool     `json:"ran"`
	Tier          string   `json:"tier,omitempty"`
	OK            bool     `json:"ok"`
	Degraded      bool     `json:"degraded,omitempty"`
	DegradeReason string   `json:"degrade_reason,omitempty"`
	Errors        []string `json:"errors,omitempty"`
	Summary       string   `json:"summary,omitempty"`
}

// ReconcileReport is the unit/gap reconciliation: planned methods vs emitted
// methods, ledger terminal states, stub/seam inventory, orphan queries and
// compile status. It is additive on WalkReport (Reconcile field).
type ReconcileReport struct {
	Service string `json:"service,omitempty"`
	Tree    string `json:"tree,omitempty"`

	PlannedControllers []string `json:"planned_controllers,omitempty"`
	EmittedControllers []string `json:"emitted_controllers,omitempty"`
	MissingControllers []string `json:"missing_controllers,omitempty"`
	PlaceholderMethods []string `json:"placeholder_methods,omitempty"`

	PlannedHelpers []string `json:"planned_helpers,omitempty"`
	EmittedHelpers []string `json:"emitted_helpers,omitempty"`
	MissingHelpers []string `json:"missing_helpers,omitempty"`

	PlannedDBMethods []string `json:"planned_db_methods,omitempty"`
	EmittedDBMethods []string `json:"emitted_db_methods,omitempty"`
	MissingDBMethods []string `json:"missing_db_methods,omitempty"`

	PlannedHandlerMethods []string `json:"planned_handler_methods,omitempty"`
	EmittedHandlerMethods []string `json:"emitted_handler_methods,omitempty"`
	MissingHandlerMethods []string `json:"missing_handler_methods,omitempty"`

	InterfaceMissing []string `json:"interface_missing,omitempty"`
	MissingFiles     []string `json:"missing_files,omitempty"`

	LedgerStates     map[string]string `json:"ledger_states,omitempty"`
	MissingUnits     []string          `json:"missing_units,omitempty"`
	FailedUnits      []string          `json:"failed_units,omitempty"`
	PlaceholderUnits []string          `json:"placeholder_units,omitempty"`
	SkippedUnits     []string          `json:"skipped_units,omitempty"`
	DeviatedUnits    []string          `json:"deviated_units,omitempty"`

	OrphanQueries []string       `json:"orphan_queries,omitempty"`
	Stubs         *StubInventory `json:"stubs,omitempty"`
	Compile       *CompileStatus `json:"compile,omitempty"`
}

// Reconcile builds the gap/unit reconciliation from plan + ledger + tree.
func Reconcile(in ReconcileInput) (*ReconcileReport, error) {
	rep := &ReconcileReport{Tree: in.Tree}
	mapping := in.Mapping
	if mapping == nil && in.Plan != nil {
		mapping = in.Plan.Mapping
	}
	if mapping != nil {
		rep.Service = mapping.Service
	} else if in.Plan != nil {
		rep.Service = in.Plan.Service
	}
	serviceRoot := resolveServiceRoot(in.Tree, rep.Service, mapping)

	var ctrlMethods, dbMethods, helperFileMethods, handlerMethods map[string]bool
	var placeholderMethods map[string]bool
	if serviceRoot != "" {
		ctrlMethods, placeholderMethods = parseServiceMethods(filepath.Join(serviceRoot, "controller"))
		rep.EmittedControllers = sortedSet(ctrlMethods)
		rep.PlaceholderMethods = sortedSet(placeholderMethods)
		helperFileMethods = parseFileMethodNames(filepath.Join(serviceRoot, "controller", "fns.go"))
		rep.EmittedHelpers = sortedSet(helperFileMethods)
		dbMethods, _ = parseServiceMethods(filepath.Join(serviceRoot, "db"))
		rep.EmittedDBMethods = sortedSet(dbMethods)
		// Handler methods are also read from the handler package.
		handlerMethods = parsePackageMethodNames(filepath.Join(serviceRoot, "handler"))
		rep.EmittedHandlerMethods = sortedSet(handlerMethods)
	} else {
		ctrlMethods, dbMethods, helperFileMethods, handlerMethods = map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
		placeholderMethods = map[string]bool{}
	}

	// Planned sets from the plan (or ledger entries when no plan was given).
	if in.Plan != nil {
		for _, u := range in.Plan.Units {
			switch u.Kind {
			case plan.KindControllerMethod:
				rep.PlannedControllers = append(rep.PlannedControllers, u.Name)
			case plan.KindFnHelper:
				rep.PlannedHelpers = append(rep.PlannedHelpers, u.Name)
			case plan.KindDBMethod:
				rep.PlannedDBMethods = append(rep.PlannedDBMethods, u.Name)
			case plan.KindHandlerMethod:
				rep.PlannedHandlerMethods = append(rep.PlannedHandlerMethods, u.Name)
			}
		}
	} else {
		if in.Ledger != nil {
			for _, e := range in.Ledger.Units {
				switch e.Kind {
				case string(plan.KindControllerMethod):
					rep.PlannedControllers = append(rep.PlannedControllers, e.Name)
				case string(plan.KindFnHelper):
					rep.PlannedHelpers = append(rep.PlannedHelpers, e.Name)
				case string(plan.KindDBMethod):
					rep.PlannedDBMethods = append(rep.PlannedDBMethods, e.Name)
				case string(plan.KindHandlerMethod):
					rep.PlannedHandlerMethods = append(rep.PlannedHandlerMethods, e.Name)
				}
			}
		}
		if mapping != nil && len(rep.PlannedControllers) == 0 {
			for _, e := range mapping.Endpoints {
				if e.Name != "" {
					rep.PlannedControllers = append(rep.PlannedControllers, e.Name)
				}
			}
		}
	}
	sort.Strings(rep.PlannedControllers)
	sort.Strings(rep.PlannedHelpers)
	sort.Strings(rep.PlannedDBMethods)
	sort.Strings(rep.PlannedHandlerMethods)

	rep.MissingControllers = missingFrom(rep.PlannedControllers, ctrlMethods)
	for _, h := range rep.PlannedHelpers {
		if !helperFileMethods[h] {
			rep.MissingHelpers = append(rep.MissingHelpers, h)
		}
	}
	rep.MissingDBMethods = missingFrom(rep.PlannedDBMethods, dbMethods)
	rep.MissingHandlerMethods = missingFrom(rep.PlannedHandlerMethods, handlerMethods)

	// Interface satisfaction: every method declared in controller/db/handler
	// interface.go needs an implementation in the same package (mock files
	// and mock receiver types are excluded from the method sets above).
	if ctrlDir := filepath.Join(serviceRoot, "controller"); serviceRoot != "" && dirExists(ctrlDir) {
		for _, m := range interfaceMethods(filepath.Join(ctrlDir, "interface.go")) {
			if !ctrlMethods[m] {
				rep.InterfaceMissing = append(rep.InterfaceMissing, "controller."+m)
			}
		}
	}
	if serviceRoot != "" {
		if dbDir := filepath.Join(serviceRoot, "db"); dirExists(dbDir) {
			for _, m := range interfaceMethods(filepath.Join(dbDir, "interface.go")) {
				if !dbMethods[m] {
					rep.InterfaceMissing = append(rep.InterfaceMissing, "db."+m)
				}
			}
		}
		if hDir := filepath.Join(serviceRoot, "handler"); dirExists(hDir) {
			for _, m := range interfaceMethods(filepath.Join(hDir, "interface.go")) {
				if !handlerMethods[m] {
					rep.InterfaceMissing = append(rep.InterfaceMissing, "handler."+m)
				}
			}
		}
	}
	sort.Strings(rep.InterfaceMissing)

	// Missing expected files inferred from the plan's unit target paths.
	if in.Plan != nil && serviceRoot != "" {
		seenMissing := map[string]bool{}
		for _, u := range in.Plan.Units {
			switch u.Kind {
			case plan.KindControllerMethod, plan.KindFnHelper, plan.KindDBMethod, plan.KindHandlerMethod:
				rel := targetRel(in.Plan, u.TargetPath)
				p := filepath.Join(serviceRoot, filepath.FromSlash(rel))
				if _, err := os.Stat(p); os.IsNotExist(err) && !seenMissing[rel] {
					seenMissing[rel] = true
					rep.MissingFiles = append(rep.MissingFiles, rel)
				}
			}
		}
		sort.Strings(rep.MissingFiles)
	}

	// Ledger terminal states per planned unit.
	if in.Ledger != nil {
		rep.LedgerStates = map[string]string{}
		for id, e := range in.Ledger.Units {
			if e == nil {
				continue
			}
			rep.LedgerStates[id] = string(e.Status)
			if e.Status == ledger.StatusPlaceholder || e.Placeholder {
				rep.PlaceholderUnits = append(rep.PlaceholderUnits, e.Name)
			}
			switch e.Status {
			case ledger.StatusFailed:
				rep.FailedUnits = append(rep.FailedUnits, e.Name)
			case ledger.StatusSkipped:
				rep.SkippedUnits = append(rep.SkippedUnits, e.Name)
			case ledger.StatusDeviated:
				rep.DeviatedUnits = append(rep.DeviatedUnits, e.Name)
			}
		}
		if in.Plan != nil {
			for _, u := range in.Plan.Units {
				if u.Kind == plan.KindMocks {
					continue
				}
				e, ok := in.Ledger.Units[u.ID]
				if !ok || e == nil || e.Status == ledger.StatusPlanned || e.Status == ledger.StatusGenerated || e.Status == "" {
					rep.MissingUnits = append(rep.MissingUnits, string(u.Kind)+":"+u.Name)
				}
			}
		} else {
			for _, e := range in.Ledger.Units {
				if e == nil {
					continue
				}
				if e.Status == ledger.StatusPlanned || e.Status == ledger.StatusGenerated || e.Status == "" {
					rep.MissingUnits = append(rep.MissingUnits, e.Kind+":"+e.Name)
				}
			}
		}
	}
	sort.Strings(rep.FailedUnits)
	sort.Strings(rep.PlaceholderUnits)
	sort.Strings(rep.SkippedUnits)
	sort.Strings(rep.DeviatedUnits)
	sort.Strings(rep.MissingUnits)

	// Stub/seam inventory from the generated controller tree.
	if serviceRoot != "" {
		rep.Stubs = stubInventory(serviceRoot, in.Plan)
	} else {
		rep.Stubs = stubInventory("", in.Plan)
	}

	// Orphan queries: IR/mapping queries with no plan unit and no explicit
	// skip record.
	rep.OrphanQueries = orphanQueries(in.Plan, mapping, in.Queries)

	if in.Compile != nil {
		rep.Compile = compileStatus(in.Compile)
	}
	return rep, nil
}

func compileStatus(r *validate.Result) *CompileStatus {
	if r == nil {
		return nil
	}
	cs := &CompileStatus{
		Ran:           r.Tier == "compile" && r.DegradeReason == "",
		Tier:          r.Tier,
		OK:            r.OK,
		Degraded:      r.DegradeReason != "",
		DegradeReason: r.DegradeReason,
		Errors:        append([]string(nil), r.Errors...),
		Summary:       r.Summary,
	}
	return cs
}

// Findings returns the strict-mode findings for the reconciliation. Waivers
// match either a whole finding, its category prefix before ":", or the item
// suffix after ":" (e.g. "missing-controller", "missing-controller:Foo",
// "Foo").
func (r *ReconcileReport) Findings(waive []string) []string {
	if r == nil {
		return nil
	}
	var out []string
	add := func(category, item string) {
		f := category
		if item != "" {
			f += ":" + item
		}
		if isWaived(f, category, item, waive) {
			return
		}
		out = append(out, f)
	}
	for _, f := range r.MissingFiles {
		add("missing-file", f)
	}
	for _, m := range r.MissingControllers {
		add("missing-controller", m)
	}
	for _, m := range r.MissingHelpers {
		add("missing-helper", m)
	}
	for _, m := range r.MissingDBMethods {
		add("missing-db-method", m)
	}
	for _, m := range r.MissingHandlerMethods {
		add("missing-handler", m)
	}
	for _, m := range r.InterfaceMissing {
		add("missing-interface", m)
	}
	for _, u := range r.MissingUnits {
		add("missing-unit", u)
	}
	for _, u := range r.FailedUnits {
		add("failed-unit", u)
	}
	for _, u := range r.PlaceholderUnits {
		add("placeholder-unit", u)
	}
	for _, m := range r.PlaceholderMethods {
		add("placeholder-method", m)
	}
	if r.Stubs != nil {
		for _, n := range r.Stubs.PanicNames {
			add("panic-stub", n)
		}
	}
	for _, q := range r.OrphanQueries {
		add("orphan-query", q)
	}
	if r.Compile != nil && r.Compile.Ran && !r.Compile.OK {
		errText := r.Compile.Summary
		if len(r.Compile.Errors) > 0 {
			errText = r.Compile.Errors[0]
		}
		add("compile", errText)
	}
	return out
}

func isWaived(finding, category, item string, waive []string) bool {
	for _, w := range waive {
		w = strings.TrimSpace(w)
		if w == "" {
			continue
		}
		if w == finding || w == category || (item != "" && w == item) {
			return true
		}
		// Suffix match for prefixed items like "controller:Foo": waiver
		// "Foo" or "controller.Foo" works too.
		if i := strings.LastIndex(finding, ":"); i >= 0 {
			suffix := finding[i+1:]
			if w == suffix || w == strings.TrimPrefix(suffix, "controller.") || w == strings.TrimPrefix(suffix, "handler.") || w == strings.TrimPrefix(suffix, "db.") {
				return true
			}
		}
	}
	return false
}

func resolveServiceRoot(tree, service string, m *plan.Mapping) string {
	if tree == "" {
		return ""
	}
	if dirExists(filepath.Join(tree, "controller")) || dirExists(filepath.Join(tree, "db")) {
		return tree
	}
	if service != "" {
		if dirExists(filepath.Join(tree, service, "controller")) || dirExists(filepath.Join(tree, service, "db")) {
			return filepath.Join(tree, service)
		}
	}
	// Walk for the first controller/ or db/ package under tree.
	found := ""
	_ = filepath.WalkDir(tree, func(p string, d os.DirEntry, err error) error {
		if err != nil || found != "" {
			return nil
		}
		if d.IsDir() && (d.Name() == "controller" || d.Name() == "db") && hasGoFiles(p) {
			found = filepath.Dir(p)
			return filepath.SkipAll
		}
		return nil
	})
	if found != "" {
		return found
	}
	return tree
}

func hasGoFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".go") && !strings.HasSuffix(e.Name(), "_test.go") {
			return true
		}
	}
	return false
}

func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// isMockFileName reports whether name is a generated mock file (mock_*.go /
// *_mock.go) excluded from method/interface reconciliation.
func isMockFileName(name string) bool {
	base := strings.ToLower(filepath.Base(name))
	return strings.HasPrefix(base, "mock_") || strings.HasSuffix(base, "_mock.go")
}

// isMockSource reports whether source carries a generated-mock marker.
func isMockSource(src []byte) bool {
	return strings.Contains(string(src), "Code generated by MockGen") ||
		strings.Contains(string(src), "Source: mockgen")
}

// mockReceiver reports whether a method receiver's base type name is a mock
// type (MockSvcStore, MockSvcController, ...).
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

// parseServiceMethods parses every non-test, non-mock .go file in dir and
// returns method names -> declared, plus placeholder method names (methods
// carrying a deterministic gate-fail / LLM-rejected placeholder marker).
// Mock files and mock receiver types are excluded so a generated mock cannot
// mask a missing controller/store method.
func parseServiceMethods(dir string) (methods map[string]bool, placeholders map[string]bool) {
	set := map[string]bool{}
	ph := map[string]bool{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return set, ph
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		if isMockFileName(e.Name()) {
			continue
		}
		p := filepath.Join(dir, e.Name())
		src, rerr := os.ReadFile(p)
		if rerr != nil || isMockSource(src) {
			continue
		}
		fs := token.NewFileSet()
		f, perr := parser.ParseFile(fs, p, src, parser.ParseComments|parser.SkipObjectResolution)
		if perr != nil || f == nil {
			continue
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv == nil || mockReceiver(fd.Recv) {
				continue
			}
			set[fd.Name.Name] = true
			doc := ""
			if fd.Doc != nil {
				doc = fd.Doc.Text()
			}
			start := fs.Position(fd.Pos()).Offset
			end := fs.Position(fd.End()).Offset
			if start >= 0 && end <= len(src) && start < end {
				body := doc + "\n" + string(src[start:end])
				if strings.Contains(body, "tuxconv:REJECTED") ||
					strings.Contains(body, "deterministic body failed its gates") ||
					strings.Contains(body, "R-DET-GATE-FAILED") ||
					strings.Contains(body, "R-LLM-FAILED") {
					ph[fd.Name.Name] = true
				}
			}
		}
	}
	return set, ph
}

func parseFileMethodNames(path string) map[string]bool {
	out := map[string]bool{}
	if isMockFileName(path) {
		return out
	}
	fs := token.NewFileSet()
	f, err := parser.ParseFile(fs, path, nil, parser.SkipObjectResolution)
	if err != nil || f == nil {
		return out
	}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Recv == nil || mockReceiver(fd.Recv) {
			continue
		}
		out[fd.Name.Name] = true
	}
	return out
}

func parsePackageMethodNames(dir string) map[string]bool {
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
		p := filepath.Join(dir, e.Name())
		src, rerr := os.ReadFile(p)
		if rerr != nil || isMockSource(src) {
			continue
		}
		fs := token.NewFileSet()
		f, err := parser.ParseFile(fs, p, nil, parser.SkipObjectResolution)
		if err != nil || f == nil {
			continue
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv == nil || mockReceiver(fd.Recv) {
				continue
			}
			out[fd.Name.Name] = true
		}
	}
	return out
}

func interfaceMethods(path string) []string {
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	fs := token.NewFileSet()
	f, err := parser.ParseFile(fs, path, nil, parser.SkipObjectResolution)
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

// targetRel converts a plan TargetPath (which includes the module import
// prefix) into a path relative to the service output root.
func targetRel(p *plan.Plan, targetPath string) string {
	if p == nil || p.Mapping == nil {
		return targetPath
	}
	mod := strings.Trim(strings.TrimSpace(p.Mapping.Module), "/")
	if mod == "" {
		mod = strings.TrimSpace(p.Mapping.Service)
	}
	if mod == "" {
		return targetPath
	}
	first := strings.SplitN(mod, "/", 2)[0]
	rest := ""
	if i := strings.IndexByte(mod, '/'); i >= 0 {
		rest = mod[i+1:]
	}
	rel := strings.TrimPrefix(targetPath, first+"/")
	if rest != "" {
		rel = strings.TrimPrefix(rel, rest+"/")
	}
	if rel == "" {
		return targetPath
	}
	return rel
}

// stubInventory parses controller/fnstubs.go (synthesized vs typed
// explicit-failure vs panicking seams) and controller/tpcall_placeholders.go
// (separate typed tpcall seams). Typed explicit-failure seams carry
// "tuxconv-generated typed seam" / "TODO: implement" markers and are never
// classified as synthesized.
func stubInventory(serviceRoot string, p *plan.Plan) *StubInventory {
	inv := &StubInventory{}
	if p != nil {
		inv.Planned = len(p.Stubs)
	}
	var entries []os.DirEntry
	var err error
	if serviceRoot != "" {
		entries, err = os.ReadDir(filepath.Join(serviceRoot, "controller"))
	}
	if serviceRoot != "" && err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
				continue
			}
			if isMockFileName(e.Name()) {
				continue
			}
			pth := filepath.Join(serviceRoot, "controller", e.Name())
			src, rerr := os.ReadFile(pth)
			if rerr != nil || isMockSource(src) {
				continue
			}
			isStubFile := e.Name() == "fnstubs.go"
			isTPFile := strings.HasSuffix(e.Name(), "tpcall_placeholders.go")
			if !isStubFile && !isTPFile {
				continue
			}
			fs := token.NewFileSet()
			f, perr := parser.ParseFile(fs, pth, src, parser.ParseComments|parser.SkipObjectResolution)
			if perr != nil || f == nil {
				continue
			}
			for _, d := range f.Decls {
				fd, ok := d.(*ast.FuncDecl)
				if !ok || fd.Recv != nil {
					continue
				}
				if isTPFile {
					inv.TPCallTyped++
					inv.TPCallNames = append(inv.TPCallNames, fd.Name.Name)
					continue
				}
				doc := ""
				if fd.Doc != nil {
					doc = fd.Doc.Text()
				}
				body := ""
				if fd.Body != nil && fd.Body.Pos().IsValid() {
					start := fs.Position(fd.Body.Pos()).Offset
					end := fs.Position(fd.Body.End()).Offset
					if start >= 0 && end <= len(src) && start < end {
						body = string(src[start:end])
					}
				}
				switch {
				case strings.Contains(body, "panic("):
					inv.Panic++
					inv.PanicNames = append(inv.PanicNames, fd.Name.Name)
				case isTypedSeam(doc, body):
					inv.Typed++
					inv.TypedNames = append(inv.TypedNames, fd.Name.Name)
				default:
					inv.Synthesized++
				}
			}
		}
	}
	sort.Strings(inv.PanicNames)
	sort.Strings(inv.TypedNames)
	sort.Strings(inv.TPCallNames)
	if inv.Synthesized > inv.Planned && inv.Planned > 0 {
		inv.Synthesized = inv.Planned
	}
	if inv.Planned > 0 {
		if n := inv.Planned - inv.Synthesized; n > 0 {
			inv.Declined = n
		}
	} else if inv.Panic > 0 {
		inv.Declined = inv.Panic
	}
	return inv
}

// isTypedSeam reports whether a fnstubs.go declaration is a typed
// explicit-failure seam rather than a synthesized implementation. It keys on
// the template's seam comments/signature marker and the explicit failure
// return shape, so a typed seam is never mistaken for synthesized output.
func isTypedSeam(doc, body string) bool {
	if strings.Contains(doc, "tuxconv-synthesized helper") {
		return false
	}
	if strings.Contains(doc, "tuxconv-generated typed seam") ||
		strings.Contains(doc, "typed explicit-failure seam") ||
		strings.Contains(doc, "TODO: implement") {
		return true
	}
	trimmed := strings.TrimSpace(body)
	trimmed = strings.TrimPrefix(trimmed, "{")
	trimmed = strings.TrimSuffix(trimmed, "}")
	trimmed = strings.TrimSpace(trimmed)
	switch trimmed {
	case "return -1", "return nil", `return ""`, "return false",
		"return nil, nil", "return nil, -1":
		return true
	}
	return false
}

func orphanQueries(p *plan.Plan, m *plan.Mapping, queries []string) []string {
	covered := map[string]bool{}
	skipped := map[string]bool{}
	if p != nil {
		for _, u := range p.Units {
			for _, id := range u.QueryIDs {
				covered[id] = true
			}
		}
		for _, s := range p.Skipped {
			skipped[s.QueryID] = true
		}
	}
	set := map[string]bool{}
	consider := func(id string) {
		if id == "" || covered[id] || skipped[id] {
			return
		}
		set[id] = true
	}
	for _, q := range queries {
		consider(q)
	}
	if m != nil {
		for qid := range m.DBMethods {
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

func missingFrom(planned []string, emitted map[string]bool) []string {
	var out []string
	for _, name := range planned {
		if !emitted[name] {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func sortedSet(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
