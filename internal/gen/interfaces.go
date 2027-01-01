package gen

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"tux-migration-tool/internal/common"
	"tux-migration-tool/internal/goast"
	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/plan"
	"tux-migration-tool/internal/templates"
)

// sortedUnits returns the plan's units in ID order (deterministic).
func sortedUnits(p *plan.Plan) []plan.Unit {
	units := make([]plan.Unit, len(p.Units))
	copy(units, p.Units)
	sort.SliceStable(units, func(i, j int) bool { return units[i].ID < units[j].ID })
	return units
}

// DBMethodsFile assembles db/<service>.go: package header, the exact import
// set the rendered bodies need (unused imports are compile errors, so the
// set is derived per method kind), and every db unit's method body.
func (s *Service) DBMethodsFile(p *plan.Plan) (string, error) {
	var bodies []string
	need := struct{ sql, errors, fmt, time, sqlx, models bool }{}
	for _, u := range sortedUnits(p) {
		if u.Kind != plan.KindDBMethod {
			continue
		}
		q := s.Query(u.QueryIDs[0])
		if q == nil {
			return "", fmt.Errorf("gen: db unit %s references unknown query %q", u.ID, u.QueryIDs[0])
		}
		body, _, _, err := s.DBMethod(u)
		if err != nil {
			return "", err
		}
		bodies = append(bodies, body)
		pin, _ := s.Pin(u.QueryIDs[0])
		for _, pp := range pin.Params {
			if strings.HasSuffix(pp, ":time.Time") {
				need.time = true
			}
		}
		// Derive imports from what the rendered body actually references:
		// tx reads, RETURNING outputs, merge tx bodies and plain DML each
		// need a different subset (unused imports fail the compile gate).
		if strings.Contains(body, "sql.") {
			need.sql = true
		}
		if strings.Contains(body, "sqlx.") {
			need.sqlx = true
		}
		if strings.Contains(body, "errors.") {
			need.errors = true
		}
		if strings.Contains(body, "fmt.") {
			need.fmt = true
		}
		if strings.Contains(body, "models.") {
			need.models = true
		}
		if hasTimeParam(methodParams(s, q)) {
			need.time = true
		}
	}
	var sb strings.Builder
	sb.WriteString("package db\n\nimport (\n")
	writeImport := func(path string) { sb.WriteString("\t\"" + path + "\"\n") }
	writeImport("context")
	if need.sql {
		writeImport("database/sql")
	}
	if need.errors {
		writeImport("errors")
	}
	if need.fmt {
		writeImport("fmt")
	}
	if need.sqlx {
		writeImport("github.com/jmoiron/sqlx")
	}
	writeImport(s.Module + "/pkg/logger")
	if need.models {
		writeImport(s.ModelsPkg)
	}
	if need.time {
		writeImport("time")
	}
	if need.fmt || need.errors || need.sql || need.sqlx {
		sb.WriteString("\n")
	}
	writeImport("go.uber.org/zap")
	sb.WriteString(")\n")
	for _, b := range bodies {
		sb.WriteString("\n" + strings.TrimRight(b, "\n") + "\n")
	}
	return gofmt(sb.String())
}

// gofmt normalizes manually assembled Go sources so generated files pass
// the Tier-A gofmt check byte-for-byte.
func gofmt(src string) (string, error) {
	return goast.Emit("gen: assembled source", src)
}

// methodParams resolves a query's parameter specs (binds + pin) without
// rendering — used for import derivation.
func methodParams(s *Service, q *ir.Query) []templates.ParamSpec {
	pin, _ := s.Pin(q.ID)
	params, err := s.dbParams(q, pin)
	if err != nil {
		return nil
	}
	return params
}

// DBInterface renders db/interface.go: the store struct, the accumulating
// <Service>Store interface (one signature line per db unit), and the
// constructor (PRD §4.2.3).
func (s *Service) DBInterface(p *plan.Plan) (string, error) {
	data := templates.DBInterfaceData{
		Package:   "db",
		StoreType: "store",
		IfaceName: s.If + "Store",
		CtorName:  "New" + s.If + "Store",
		WithGorm:  s.WithGorm,
		ReadDBs:   s.Mapping.ReadDBs,
	}
	usesModels := false
	usesTime := false
	for _, u := range sortedUnits(p) {
		if u.Kind != plan.KindDBMethod {
			continue
		}
		_, sig, _, err := s.DBMethod(u)
		if err != nil {
			return "", err
		}
		if strings.Contains(sig, "models.") {
			usesModels = true
		}
		if strings.Contains(sig, "time.") {
			usesTime = true
		}
		data.Methods = append(data.Methods, sig)
	}
	if usesModels {
		data.ModelsPkg = s.ModelsPkg
	}
	if usesTime {
		data.ExtraImports = append(data.ExtraImports, `"time"`)
	}
	if len(data.Methods) == 0 {
		return "", fmt.Errorf("gen: plan has no db units")
	}
	return s.render(templates.DBInterfaceFile, data)
}

// AccumulateDBInterface appends one method signature to db/interface.go —
// the accumulating-interface contract (§4.2.3, OQ14). A missing file is
// created from the template skeleton first, so single-run and incremental
// paths converge on the same shape.
func (s *Service) AccumulateDBInterface(path, signature string) error {
	if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) {
		skeleton, err := s.DBInterfaceSkeleton()
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("gen: create %s: %w", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(skeleton), 0o644); err != nil {
			return fmt.Errorf("gen: write %s: %w", path, err)
		}
	}
	if _, err := goast.AccumulateInterface(path, "db", s.If+"Store", signature); err != nil {
		return err
	}
	// The transaction wrapper calls c.store.GetDB(); converge older partial
	// interface files by ensuring the method is declared exactly once. The
	// skeleton already carries it, so this is a no-op for fresh files.
	if _, err := goast.AccumulateInterface(path, "db", s.If+"Store", "GetDB() *sqlx.DB"); err != nil {
		return err
	}
	imports := []string{"github.com/jmoiron/sqlx"}
	if strings.Contains(signature, "models.") {
		imports = append(imports, s.ModelsPkg)
	}
	if strings.Contains(signature, "time.") {
		imports = append(imports, "time")
	}
	return goast.AddImports(path, imports...)
}

func (s *Service) DBInterfaceSkeleton() (string, error) {
	return s.render(templates.DBInterfaceFile, templates.DBInterfaceData{
		Package:   "db",
		StoreType: "store",
		IfaceName: s.If + "Store",
		CtorName:  "New" + s.If + "Store",
		WithGorm:  s.WithGorm,
		ReadDBs:   s.Mapping.ReadDBs,
	})
}

// ControllerInterface renders controller/interface.go with one method
// signature per mapped endpoint (PRD §4.8.6).
func (s *Service) ControllerInterface(p *plan.Plan) (string, error) {
	data := templates.ControllerInterfaceData{
		Package:    "controller",
		StructName: common.LowerFirst(s.Mapping.Service) + "Controller",
		IfaceName:  s.If + "Controller",
		CtorName:   "New" + s.If + "Controller",
		DBPkg:      s.Mapping.ImportPath("db"),
		ModelsPkg:  s.ModelsPkg,
		StoreIface: "db." + s.If + "Store",
	}
	for _, e := range s.Mapping.Endpoints {
		data.Methods = append(data.Methods,
			fmt.Sprintf("%s(%s context.Context, request *models.%s) (data []*models.%s, err error)",
				e.Name, common.GoCtx, s.requestType(e.Name), s.responseType(e.Name)))
	}
	return s.render(templates.ControllerInterfaceFile, data)
}

// FnStubFile renders controller/fnstubs.go — the typed explicit-failure
// seams for unresolved external fns (stub-and-carry-on, 2026-09-10, typed
// seams P1). The controller bodies call these typed symbols; the signature is
// deterministic (prototype or call-site inference), never variadic any.
func (s *Service) FnStubFile(p *plan.Plan) (string, error) {
	return s.FnStubFileWithSynth(p, nil)
}

// FnStubFileWithSynth renders controller/fnstubs.go with LLM-synthesized
// bodies where the stub synthesis seam accepted one (keyed by legacy fn
// name); every other stub keeps its typed explicit-failure seam.
func (s *Service) FnStubFileWithSynth(p *plan.Plan, synth map[string]string) (string, error) {
	data := templates.TypedFnStubFileData{Package: "controller"}
	for _, st := range p.Stubs {
		goName := st.GoName
		if goName == "" {
			goName = common.CamelLowerGo(st.Fn)
		}
		params := st.Params
		ret := st.Return
		if !st.Typed && ret == "" {
			ret = "int" // legacy hand-built stub keeps the corpus int status
		}
		sig := st.Signature
		if sig == "" {
			sig = plan.FormatStubSignature(goName, params, ret)
		}
		reason := st.Reason
		if reason == "" {
			reason = "undefined in the source corpus"
		}
		kind := st.Kind
		if kind == "" {
			kind = plan.StubKindPure
		}
		ps := make([]templates.ParamSpec, 0, len(params))
		for _, pp := range params {
			ps = append(ps, templates.ParamSpec{Name: pp.Name, Type: pp.Type})
		}
		data.Stubs = append(data.Stubs, templates.TypedFnStub{
			Name:       goName,
			Original:   st.Fn,
			Reason:     reason,
			Signature:  sig,
			Params:     ps,
			Return:     ret,
			FailReturn: stubFailureReturn(ret),
			Kind:       kind,
			Body:       synth[st.Fn],
		})
	}
	rendered, err := s.render(templates.FnStubFile, data)
	if err != nil {
		return "", err
	}
	return injectFnStubImports(rendered, s)
}

// injectFnStubImports derives the import block for controller/fnstubs.go
// from the rendered declarations and synthesized bodies: struct types use
// models.*, and pure synthesized helpers may use strings/strconv/time/etc.
func injectFnStubImports(rendered string, svc *Service) (string, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "fnstubs.go", rendered, 0)
	if err != nil {
		return "", fmt.Errorf("gen: parse fnstubs.go: %w", err)
	}
	qualPaths := map[string]string{
		"bytes": "bytes", "context": "context", "errors": "errors", "fmt": "fmt",
		"math": "math", "regexp": "regexp", "sort": "sort", "strconv": "strconv",
		"strings": "strings", "time": "time", "unicode": "unicode", "utf8": "unicode/utf8",
	}
	if svc != nil && svc.ModelsPkg != "" {
		qualPaths["models"] = svc.ModelsPkg
	}
	used := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok {
			used[id.Name] = true
		}
		return true
	})
	type imp struct{ qual, path string }
	var imports []imp
	seenPath := map[string]bool{}
	for qual := range used {
		path, ok := qualPaths[qual]
		if !ok || seenPath[path] {
			continue
		}
		seenPath[path] = true
		imports = append(imports, imp{qual: qual, path: path})
	}
	if len(imports) == 0 {
		return rendered, nil
	}
	sort.Slice(imports, func(i, j int) bool { return imports[i].path < imports[j].path })
	var block strings.Builder
	block.WriteString("\nimport (\n")
	for _, im := range imports {
		base := filepath.Base(im.path)
		if base == im.qual {
			block.WriteString("\t\"" + im.path + "\"\n")
		} else {
			block.WriteString("\t" + im.qual + " \"" + im.path + "\"\n")
		}
	}
	block.WriteString(")\n")
	// Insert after the package clause line.
	end := fset.Position(f.Name.End()).Offset
	nl := strings.IndexByte(rendered[end:], '\n')
	if nl < 0 {
		return rendered + block.String(), nil
	}
	insertAt := end + nl + 1
	out := rendered[:insertAt] + block.String() + rendered[insertAt:]
	formatted, ferr := gofmt(out)
	if ferr != nil {
		return "", ferr
	}
	return formatted, nil
}

// stubFailureReturn renders the explicit failure return of a typed seam:
// -1 for the legacy int status, nil for pointers/slices, zero values for
// scalars, and nothing for a void function.
func stubFailureReturn(ret string) string {
	switch {
	case ret == "":
		return ""
	case ret == "int":
		return "return -1"
	case ret == "string":
		return `return ""`
	case ret == "bool":
		return "return false"
	case strings.HasPrefix(ret, "*"), strings.HasPrefix(ret, "[]"),
		strings.HasPrefix(ret, "map["), strings.HasPrefix(ret, "chan "),
		ret == "error", ret == "any", ret == "interface{}":
		return "return nil"
	case isGenNumericType(ret):
		return "return -1"
	default:
		return "return *new(" + ret + ")"
	}
}

func isGenNumericType(t string) bool {
	switch t {
	case "int8", "int16", "int32", "int64", "uint", "uint8", "uint16", "uint32", "uint64",
		"float32", "float64", "byte", "rune":
		return true
	}
	return false
}

// HandlerInterface renders handler/interface.go: handler struct + interface
// + constructor + the wiring function building the store from the existing
// repo (OQ11).
func (s *Service) HandlerInterface(p *plan.Plan) (string, error) {
	// The gorm variant's store ctor leads with `oracle *gorm.DB`, and the
	// wiring has no source for that handle: it builds every store argument from
	// repo.Databases.ReadDatabase.<name>, which are read handles. Emitting the
	// call anyway produced a wiring function that did not compile (N args
	// against N+1 params), so refuse loudly instead. Set db.withGorm: false, or
	// extend the mapping with a write-DB list to source the oracle.
	if s.WithGorm {
		return "", fmt.Errorf("gen: handler wiring cannot satisfy db.withGorm — the store ctor takes an oracle *gorm.DB that readDBs (%v) cannot supply; set db.withGorm: false or add a write-DB mapping field", templates.ReadDBsOrDefault(s.Mapping.ReadDBs))
	}
	data := templates.HandlerInterfaceData{
		Package:         "handler",
		Module:          s.Module,
		Service:         s.Mapping.Service,
		StructName:      common.LowerFirst(s.Mapping.Service) + "Handler",
		IfaceName:       s.If + "Handler",
		CtorName:        "New" + s.If + "Handler",
		WiringFnName:    s.If + "Controller",
		ControllerIface: s.If + "Controller",
		ControllerCtor:  "New" + s.If + "Controller",
		StoreCtor:       "New" + s.If + "Store",
		ControllerPkg:   s.Mapping.ImportPath("controller"),
		DBPkg:           s.Mapping.ImportPath("db"),
		ReadDBs:         s.Mapping.ReadDBs,
		CtxName:         common.GoCtx,
	}
	for _, e := range s.Mapping.Endpoints {
		data.Methods = append(data.Methods, e.Name)
	}
	return s.render(templates.HandlerInterfaceFile, data)
}

// HandlerMethodsFile assembles handler/<service>.go: the deterministic gin
// glue per endpoint (bind → controller call → response shaping).
func (s *Service) HandlerMethodsFile() (string, error) {
	var sb strings.Builder
	sb.WriteString("package handler\n\nimport (\n")
	sb.WriteString("\t\"" + s.Module + "/pkg/logger\"\n")
	sb.WriteString("\t\"" + s.Module + "/pkg/network\"\n")
	sb.WriteString("\t\"" + s.ModelsPkg + "\"\n\n")
	sb.WriteString("\t\"github.com/gin-gonic/gin\"\n")
	sb.WriteString(")\n")
	for _, e := range s.Mapping.Endpoints {
		body, err := s.render(templates.HandlerMethod, templates.HandlerMethodData{
			StructName:      common.LowerFirst(s.Mapping.Service) + "Handler",
			Name:            e.Name,
			RequestType:     "models." + s.requestType(e.Name),
			Receiver:        common.GoHandlerRecv,
			CtxName:         common.GoCtx,
			ControllerField: "controller",
		})
		if err != nil {
			return "", err
		}
		sb.WriteString("\n" + strings.TrimRight(body, "\n") + "\n")
	}
	return gofmt(sb.String())
}

// Router renders the router snippet for the user's transport layer (R8: the
// transport exists — tuxconv emits the registration lines, never scaffolding).
func (s *Service) Router() (string, error) {
	data := templates.RouterData{Service: s.Mapping.Service}
	for _, e := range s.Mapping.Endpoints {
		data.Routes = append(data.Routes, templates.RouteSpec{Path: e.Route, Handler: e.Name})
	}
	return s.render(templates.RouterSnippet, data)
}
