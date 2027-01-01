// Package ctlcheck runs a controller-only compile check over a staged
// conversion tree. It builds the generated controller package together with
// the generated models and a stub store interface in a temporary Go module,
// using local stub modules for the target's logger/utils packages and for
// external library dependencies (sqlx, zap). Nothing here touches the network
// and no target service checkout is required.
//
// The check is deliberately controller-only: generated handler/DB/model code
// has its own compile prerequisites (for example the store's GetDB handle)
// tracked separately from the controller layer. The stub store interface is
// rebuilt from the generated db/interface.go signatures so controller calls
// are type-checked against the real store contract, and it adds the no-arg
// GetDB() *sqlx.DB the transaction wrapper's controller body expects. That
// keeps DB-side scaffolding gaps from masking controller-side compile errors.
//
// Wiring note: this package is an executable helper (used by tests) rather
// than a pipeline gate today because the run has no paths.mainGo anchor to a
// target module. To wire it into cmd/tuxconv later, call Check with
// ForModule(opts.BaseDir, opts.Plan.Mapping.Module) after the controller
// units have rendered; no target module checkout is needed.
package ctlcheck

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Options configures one controller compile check.
type Options struct {
	// BaseDir is the staged conversion root (convert Options.BaseDir).
	BaseDir string
	// ServicePath is the service directory relative to BaseDir, slash-separated
	// (for example "pkg/services/item"). Empty means BaseDir itself holds the
	// generated packages (fn-library mode), or is auto-discovered when a
	// service subtree is present.
	ServicePath string
	// ModulePath is the target Go module path's root segment (for example
	// "root-folder"). When empty it is inferred from the generated imports.
	ModulePath string
	// Vet also runs `go vet ./...` after `go build ./...`.
	Vet bool
	// KeepTemp keeps the staged temporary module and records its path in
	// Result.Dir; tests and debugging can inspect the stubbed tree.
	KeepTemp bool
}

// Result is the outcome of one controller-only compile check.
type Result struct {
	OK     bool
	Dir    string
	Output string
	Errors []string
	// InjectedGetDB reports that the staged store stub had to synthesize
	// GetDB() *sqlx.DB because the generated db/interface.go did not declare
	// it (legacy tree). Generated stores now declare it themselves, so a
	// fresh conversion reports false.
	InjectedGetDB bool
}

// ForModule builds Options from a staged root and the plan mapping's Module
// value (for example "root-folder/pkg/services/item"). The module root is its
// first path segment and the service path is the remainder.
func ForModule(baseDir, mappingModule string) Options {
	o := Options{BaseDir: baseDir}
	m := strings.Trim(strings.TrimSpace(mappingModule), "/")
	if m == "" {
		return o
	}
	parts := strings.SplitN(m, "/", 2)
	o.ModulePath = parts[0]
	if len(parts) == 2 {
		o.ServicePath = parts[1]
	}
	return o
}

// Check stages the generated controller package and its dependencies in a
// temporary module and runs `go build ./...` (and optionally `go vet ./...`).
// A setup/I/O failure returns err; compile failures are reported through
// Result.OK=false and Result.Errors.
func Check(ctx context.Context, opts Options) (Result, error) {
	if strings.TrimSpace(opts.BaseDir) == "" {
		return Result{}, fmt.Errorf("ctlcheck: BaseDir is required")
	}
	baseAbs, err := filepath.Abs(opts.BaseDir)
	if err != nil {
		return Result{}, fmt.Errorf("ctlcheck: resolve base %q: %w", opts.BaseDir, err)
	}
	serviceDir, err := resolveServiceDir(baseAbs, opts.ServicePath)
	if err != nil {
		return Result{}, err
	}
	srcServiceDir := baseAbs
	if serviceDir != "" {
		srcServiceDir = filepath.Join(baseAbs, filepath.FromSlash(serviceDir))
	}
	controllerDir := filepath.Join(srcServiceDir, "controller")
	if entries, derr := os.ReadDir(controllerDir); derr != nil || !hasGoFile(controllerDir, entries) {
		return Result{}, fmt.Errorf("ctlcheck: no generated controller Go files under %s", controllerDir)
	}

	modulePath := strings.TrimSpace(opts.ModulePath)
	if modulePath == "" {
		modulePath, err = inferModulePath(controllerDir)
		if err != nil {
			return Result{}, err
		}
	}

	tmp, err := os.MkdirTemp("", "tuxctlcheck-*")
	if err != nil {
		return Result{}, fmt.Errorf("ctlcheck: temp module: %w", err)
	}
	res := Result{}
	if opts.KeepTemp {
		res.Dir = tmp
	} else {
		defer os.RemoveAll(tmp)
	}

	destServiceDir := tmp
	if serviceDir != "" {
		destServiceDir = filepath.Join(tmp, filepath.FromSlash(serviceDir))
	}
	destController := filepath.Join(destServiceDir, "controller")
	destModels := filepath.Join(destServiceDir, "models")
	destDB := filepath.Join(destServiceDir, "db")

	if err := copyGoFiles(controllerDir, destController); err != nil {
		return Result{}, err
	}
	modelsImport, err := stageModels(srcServiceDir, destModels, modulePath, serviceDir)
	if err != nil {
		return Result{}, err
	}
	injectedGetDB, err := stageDBStub(srcServiceDir, destDB, modelsImport, controllerDir)
	if err != nil {
		return Result{}, err
	}
	res.InjectedGetDB = injectedGetDB
	if err := stageTargetStubs(tmp); err != nil {
		return Result{}, err
	}
	if err := writeGoMod(tmp, modulePath); err != nil {
		return Result{}, err
	}

	steps := [][]string{{"build", "./..."}}
	if opts.Vet {
		steps = append(steps, []string{"vet", "./..."})
	}
	var output strings.Builder
	for _, step := range steps {
		out, runErr := runGo(ctx, tmp, step...)
		output.WriteString(out)
		if runErr != nil {
			res.Output = output.String()
			res.Errors = trimOutput(out)
			if len(res.Errors) == 0 {
				res.Errors = []string{runErr.Error()}
			}
			return res, nil
		}
	}
	res.Output = output.String()
	res.OK = true
	return res, nil
}

// resolveServiceDir finds the service package directory relative to base.
func resolveServiceDir(base, servicePath string) (string, error) {
	if servicePath != "" {
		clean := path.Clean(strings.ReplaceAll(servicePath, "\\", "/"))
		if clean == "." {
			clean = ""
		}
		if _, err := os.Stat(filepath.Join(base, filepath.FromSlash(clean), "controller")); err != nil {
			return "", fmt.Errorf("ctlcheck: service path %q has no controller directory under %s", servicePath, base)
		}
		return clean, nil
	}
	if entries, err := os.ReadDir(filepath.Join(base, "controller")); err == nil && hasGoFile(filepath.Join(base, "controller"), entries) {
		return "", nil
	}
	var found []string
	err := filepath.WalkDir(base, func(p string, d os.DirEntry, werr error) error {
		if werr != nil {
			return nil
		}
		if !d.IsDir() || d.Name() != "controller" {
			return nil
		}
		entries, rerr := os.ReadDir(p)
		if rerr != nil || !hasGoFile(p, entries) {
			return nil
		}
		rel, rerr := filepath.Rel(base, filepath.Dir(p))
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			rel = ""
		}
		found = append(found, rel)
		return filepath.SkipDir
	})
	if err != nil {
		return "", fmt.Errorf("ctlcheck: discover controller directory: %w", err)
	}
	if len(found) == 0 {
		return "", fmt.Errorf("ctlcheck: no controller package found under %s", base)
	}
	if len(found) > 1 {
		sort.Strings(found)
		return "", fmt.Errorf("ctlcheck: multiple controller packages under %s (%s) — set ServicePath", base, strings.Join(found, ", "))
	}
	return found[0], nil
}

func hasGoFile(dir string, entries []os.DirEntry) bool {
	if entries == nil {
		var err error
		entries, err = os.ReadDir(dir)
		if err != nil {
			return false
		}
	}
	for _, e := range entries {
		n := e.Name()
		if !e.IsDir() && strings.HasSuffix(n, ".go") && !strings.HasSuffix(n, "_test.go") {
			return true
		}
	}
	return false
}

func copyGoFiles(src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return fmt.Errorf("ctlcheck: read %s: %w", src, err)
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return fmt.Errorf("ctlcheck: mkdir %s: %w", dst, err)
	}
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		data, rerr := os.ReadFile(filepath.Join(src, n))
		if rerr != nil {
			return fmt.Errorf("ctlcheck: read %s: %w", filepath.Join(src, n), rerr)
		}
		if werr := os.WriteFile(filepath.Join(dst, n), data, 0o644); werr != nil {
			return fmt.Errorf("ctlcheck: write %s: %w", filepath.Join(dst, n), werr)
		}
	}
	return nil
}

// stageModels copies the generated models package into the temp module, or
// writes an empty package when the plan has no model surface (fn-library mode).
func stageModels(srcServiceDir, destModels, modulePath, serviceDir string) (string, error) {
	modelImport := path.Join(modulePath, serviceDir, "models")
	srcModels := filepath.Join(srcServiceDir, "models")
	if entries, err := os.ReadDir(srcModels); err == nil && hasGoFile(srcModels, entries) {
		if err := copyGoFiles(srcModels, destModels); err != nil {
			return "", err
		}
		return modelImport, nil
	}
	if err := os.MkdirAll(destModels, 0o755); err != nil {
		return "", fmt.Errorf("ctlcheck: mkdir %s: %w", destModels, err)
	}
	if err := os.WriteFile(filepath.Join(destModels, "stub.go"), []byte("package models\n"), 0o644); err != nil {
		return "", fmt.Errorf("ctlcheck: write models stub: %w", err)
	}
	return modelImport, nil
}

var storeFieldRe = regexp.MustCompile(`\bstore\s+db\.([A-Za-z_][A-Za-z0-9_]*)`)

// stageDBStub writes a db package containing just the store interface
// declarations extracted from the generated db/interface.go. A generated
// store declares GetDB() *sqlx.DB itself; a legacy/hand-written interface
// that omits it still gets one injected as a compatibility fallback, and the
// returned injected flag reports that regeneration is needed.
func stageDBStub(srcServiceDir, destDB, modelsImport, controllerDir string) (bool, error) {
	if err := os.MkdirAll(destDB, 0o755); err != nil {
		return false, fmt.Errorf("ctlcheck: mkdir %s: %w", destDB, err)
	}
	srcIface := filepath.Join(srcServiceDir, "db", "interface.go")
	var decls []string
	importsByName := map[string]string{}
	needed := map[string]bool{}
	injected := false
	if data, err := os.ReadFile(srcIface); err == nil {
		fset := token.NewFileSet()
		f, perr := parser.ParseFile(fset, srcIface, data, 0)
		if perr != nil {
			return false, fmt.Errorf("ctlcheck: parse %s: %w", srcIface, perr)
		}
		for _, imp := range f.Imports {
			p, uerr := strconv.Unquote(imp.Path.Value)
			if uerr != nil {
				continue
			}
			name := path.Base(p)
			if imp.Name != nil && imp.Name.Name != "" && imp.Name.Name != "_" && imp.Name.Name != "." {
				name = imp.Name.Name
			}
			importsByName[name] = p
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.TYPE {
				continue
			}
			for _, spec := range gd.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok {
					continue
				}
				it, ok := ts.Type.(*ast.InterfaceType)
				if !ok {
					continue
				}
				hasGetDB := false
				for _, field := range it.Methods.List {
					for _, name := range field.Names {
						if name.Name == "GetDB" {
							hasGetDB = true
						}
					}
				}
				ast.Inspect(it, func(n ast.Node) bool {
					if sel, ok := n.(*ast.SelectorExpr); ok {
						if id, ok := sel.X.(*ast.Ident); ok {
							needed[id.Name] = true
						}
					}
					return true
				})
				var buf bytes.Buffer
				gen := &ast.GenDecl{Tok: token.TYPE, Specs: []ast.Spec{ts}}
				if perr := format.Node(&buf, fset, gen); perr != nil {
					return false, fmt.Errorf("ctlcheck: render store interface %s: %w", ts.Name.Name, perr)
				}
				block := buf.String()
				if !hasGetDB {
					block = addInterfaceMethod(block, "GetDB() *sqlx.DB")
					needed["sqlx"] = true
					injected = true
				}
				decls = append(decls, block)
			}
		}
	}
	if len(decls) == 0 {
		name := "Store"
		if data, err := os.ReadFile(filepath.Join(controllerDir, "interface.go")); err == nil {
			if m := storeFieldRe.FindStringSubmatch(string(data)); len(m) == 2 {
				name = m[1]
			}
		}
		decls = append(decls, "type "+name+" interface {\n\tGetDB() *sqlx.DB\n}")
		needed["sqlx"] = true
		injected = true
	}

	stdOrKnown := map[string]string{
		"context": "context",
		"time":    "time",
		"sql":     "database/sql",
		"sqlx":    "github.com/jmoiron/sqlx",
		"models":  modelsImport,
		"zap":     "go.uber.org/zap",
		"fmt":     "fmt",
		"errors":  "errors",
	}
	type impLine struct{ name, path string }
	lines := map[string]impLine{}
	for qual := range needed {
		p := importsByName[qual]
		if p == "" {
			p = stdOrKnown[qual]
		}
		if p == "" {
			continue // unknown qualifier will surface as a compile error
		}
		base := path.Base(p)
		alias := ""
		if base != qual {
			alias = qual
		}
		lines[p] = impLine{name: alias, path: p}
	}
	paths := make([]string, 0, len(lines))
	for p := range lines {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var sb strings.Builder
	sb.WriteString("package db\n\n")
	if len(paths) > 0 {
		sb.WriteString("import (\n")
		for _, p := range paths {
			ln := lines[p]
			if ln.name != "" {
				fmt.Fprintf(&sb, "\t%s %q\n", ln.name, ln.path)
			} else {
				fmt.Fprintf(&sb, "\t%q\n", ln.path)
			}
		}
		sb.WriteString(")\n\n")
	}
	sb.WriteString(strings.Join(decls, "\n\n"))
	sb.WriteString("\n")
	src, ferr := format.Source([]byte(sb.String()))
	if ferr != nil {
		return false, fmt.Errorf("ctlcheck: format db stub: %w\n%s", ferr, sb.String())
	}
	if err := os.WriteFile(filepath.Join(destDB, "stub.go"), src, 0o644); err != nil {
		return false, fmt.Errorf("ctlcheck: write db stub: %w", err)
	}
	return injected, nil
}

// addInterfaceMethod inserts a method line before the interface declaration's
// closing brace.
func addInterfaceMethod(block, method string) string {
	i := strings.LastIndex(block, "}")
	if i < 0 {
		return block
	}
	head := strings.TrimRight(block[:i], "\n")
	// Keep one blank line inside an empty interface; compact otherwise.
	if strings.HasSuffix(head, "{") {
		return head + "\n\t" + method + "\n" + block[i:]
	}
	return head + "\n\t" + method + "\n" + block[i:]
}

// stageTargetStubs writes local replacements for the target's logger/utils
// packages and the two third-party modules generated controller code can
// reference (github.com/jmoiron/sqlx, go.uber.org/zap).
func stageTargetStubs(tmp string) error {
	files := map[string]string{
		"pkg/logger/logger.go": `package logger

// Logger is a permissive stub: generated controller bodies only call Debug
// (and occasionally the other leveled methods) on logger.Log(ctx).
type Logger struct{}

// Log returns the stub logger for any context-like value.
func Log(ctx any) *Logger { return &Logger{} }

func (l *Logger) Debug(args ...any) {}
func (l *Logger) Info(args ...any)  {}
func (l *Logger) Warn(args ...any)  {}
func (l *Logger) Error(args ...any) {}

// LoggerInit keeps package initialization call sites compilable.
func LoggerInit(args ...any) {}
`,
		"pkg/utils/utils.go": `package utils

import (
	"context"

	"github.com/jmoiron/sqlx"
)

// ExecTransaction is the controller template's transaction wrapper. The stub
// runs the closure with a zero Tx so the controller body type-checks.
func ExecTransaction(ctx context.Context, db *sqlx.DB, fn func(*sqlx.Tx) error) error {
	if fn == nil {
		return nil
	}
	return fn(&sqlx.Tx{})
}
`,
		"stubs/sqlx/go.mod": "module github.com/jmoiron/sqlx\n\ngo 1.21\n",
		"stubs/sqlx/sqlx.go": `package sqlx

import (
	"context"
	"database/sql"
)

type DB struct{}
type Tx struct{}

func (*DB) GetContext(ctx context.Context, dest any, query string, args ...any) error { return nil }
func (*DB) SelectContext(ctx context.Context, dest any, query string, args ...any) error {
	return nil
}
func (*DB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return nil, nil
}
func (*DB) NamedExecContext(ctx context.Context, query string, arg any) (sql.Result, error) {
	return nil, nil
}
func (*Tx) GetContext(ctx context.Context, dest any, query string, args ...any) error { return nil }
func (*Tx) SelectContext(ctx context.Context, dest any, query string, args ...any) error {
	return nil
}
func (*Tx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return nil, nil
}
func (*Tx) NamedExecContext(ctx context.Context, query string, arg any) (sql.Result, error) {
	return nil, nil
}
`,
		"stubs/zap/go.mod": "module go.uber.org/zap\n\ngo 1.21\n",
		"stubs/zap/zap.go": `package zap

type Field struct{}

func Any(key string, value any) Field { return Field{} }
func Error(err error) Field           { return Field{} }

type Logger struct{}

func New(options ...any) *Logger                  { return &Logger{} }
func (*Logger) Debug(msg string, fields ...Field) {}
func (*Logger) Info(msg string, fields ...Field)  {}
func (*Logger) Warn(msg string, fields ...Field)  {}
func (*Logger) Error(msg string, fields ...Field) {}
`,
	}
	for rel, body := range files {
		dst := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return fmt.Errorf("ctlcheck: mkdir %s: %w", filepath.Dir(dst), err)
		}
		if err := os.WriteFile(dst, []byte(body), 0o644); err != nil {
			return fmt.Errorf("ctlcheck: write %s: %w", dst, err)
		}
	}
	return nil
}

func writeGoMod(tmp, modulePath string) error {
	src := fmt.Sprintf(`module %s

go 1.21

require (
	github.com/jmoiron/sqlx v0.0.0
	go.uber.org/zap v0.0.0
)

replace github.com/jmoiron/sqlx => ./stubs/sqlx

replace go.uber.org/zap => ./stubs/zap
`, modulePath)
	if err := os.WriteFile(filepath.Join(tmp, "go.mod"), []byte(src), 0o644); err != nil {
		return fmt.Errorf("ctlcheck: write go.mod: %w", err)
	}
	return nil
}

// inferModulePath reads the generated controller imports and takes the module
// root segment from a target import (models/db/logger).
func inferModulePath(controllerDir string) (string, error) {
	entries, err := os.ReadDir(controllerDir)
	if err != nil {
		return "", fmt.Errorf("ctlcheck: read controller dir: %w", err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		p := filepath.Join(controllerDir, e.Name())
		f, perr := parser.ParseFile(fset, p, nil, parser.ImportsOnly)
		if perr != nil {
			continue
		}
		for _, imp := range f.Imports {
			ip, uerr := strconv.Unquote(imp.Path.Value)
			if uerr != nil {
				continue
			}
			if !strings.HasSuffix(ip, "/models") && !strings.HasSuffix(ip, "/db") && !strings.HasSuffix(ip, "/logger") {
				continue
			}
			root := strings.SplitN(ip, "/", 2)[0]
			if root != "" {
				return root, nil
			}
		}
	}
	return "", fmt.Errorf("ctlcheck: ModulePath is empty and could not be inferred from controller imports under %s", controllerDir)
}

func runGo(ctx context.Context, dir string, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(cctx, "go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GO111MODULE=on",
		"GOPROXY=off",
		"GOSUMDB=off",
		"GOWORK=off",
		"GOFLAGS=-mod=mod",
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func trimOutput(out string) []string {
	var lines []string
	for _, ln := range strings.Split(out, "\n") {
		ln = strings.TrimRight(ln, " \t\r")
		if ln == "" {
			continue
		}
		lines = append(lines, ln)
		if len(lines) >= 40 {
			lines = append(lines, "… (output trimmed)")
			break
		}
	}
	return lines
}
