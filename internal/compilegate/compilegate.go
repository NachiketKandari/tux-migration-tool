// Package compilegate is the offline generated-tree compile/typecheck gate.
//
// It builds a temporary Go module from a staged conversion tree (models, db,
// controller, handler, optional mocks) with local stub modules/packages for
// every external dependency and for the target project's pkg/* support
// packages (logger, utils, network, repo). Nothing here touches the network:
// GOPROXY is off and every dependency is satisfied by a local replace stub,
// so the gate works on a laptop with no target-service checkout at all.
package compilegate

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"tux-migration-tool/internal/plan"
)

// Options configures one generated-tree compile gate run.
type Options struct {
	// BaseDir is the conversion output root (convert Options.BaseDir).
	BaseDir string
	// Mapping supplies the module/service identity and readDBs names. When
	// nil the gate infers the package root from the generated imports.
	Mapping *plan.Mapping
	// WithGorm includes the gorm stub dependency (harmless when unused).
	WithGorm bool
	// Vet runs go vet after a green go build (default true when called via
	// Check; CheckBody keeps it off for per-body speed).
	Vet bool
	// KeepTemp leaves the temporary module on disk in Result.Dir.
	KeepTemp bool
	// Packages optionally narrows the build to slash-separated package dirs
	// relative to the module root. Empty means every generated package.
	Packages []string
}

// Result is the outcome of one compile gate run.
type Result struct {
	OK     bool
	Dir    string
	Output string
	Errors []string
	// Degraded marks a run that could not execute (for example the go
	// toolchain is absent); callers in "auto" mode treat it as syntax-only.
	Degraded      bool
	DegradeReason string
}

// Available reports whether the Go toolchain is on PATH.
func Available() (string, bool) {
	p, err := exec.LookPath("go")
	if err != nil {
		return "", false
	}
	return p, true
}

// Check runs go build and (when opts.Vet) go vet over the generated packages
// of the staged tree at opts.BaseDir. A setup failure returns err; compile
// failures are reported in Result.OK=false with trimmed Result.Errors.
func Check(ctx context.Context, opts Options) (Result, error) {
	if strings.TrimSpace(opts.BaseDir) == "" {
		return Result{}, fmt.Errorf("compilegate: BaseDir is required")
	}
	// The batched generated-tree gate always runs build + vet; only the
	// per-body CheckBody fast path skips vet.
	opts.Vet = true
	if _, ok := Available(); !ok {
		return Result{Degraded: true, DegradeReason: "go toolchain not found on PATH"}, nil
	}
	base, err := filepath.Abs(opts.BaseDir)
	if err != nil {
		return Result{}, fmt.Errorf("compilegate: resolve base %q: %w", opts.BaseDir, err)
	}
	mp, rel, err := moduleLayout(opts.Mapping, base)
	if err != nil {
		return Result{}, err
	}
	if err := ensureTreeHasGo(base); err != nil {
		return Result{}, err
	}
	return runCheck(ctx, base, opts, mp, rel, nil)
}

// bodyInject describes a candidate method file injected into a copy of the
// staged tree for a per-body compile check.
type bodyInject struct {
	// MethodName is stripped from every existing controller file in the temp
	// copy before the candidate is written.
	MethodName string
	// RelDir is the controller package directory relative to the module root
	// (for example "det/controller" or "controller").
	RelDir string
	// FileName is the candidate file name inside RelDir.
	FileName string
	// Source is the complete candidate file contents (package + imports +
	// method).
	Source string
}

// CheckBody copies the staged tree into a temp module, replaces any existing
// method with the candidate, and runs go build over the controller package.
// Compile errors are filtered to the candidate file so unrelated staged-tree
// breakage never blocks an otherwise valid body. Best-effort: a missing
// toolchain or setup failure degrades to an empty result.
func CheckBody(ctx context.Context, opts Options, pkgDir, fileName, methodName, candidateSource string) (Result, error) {
	if strings.TrimSpace(opts.BaseDir) == "" || strings.TrimSpace(candidateSource) == "" {
		return Result{}, nil
	}
	if _, ok := Available(); !ok {
		return Result{Degraded: true, DegradeReason: "go toolchain not found on PATH"}, nil
	}
	base, err := filepath.Abs(opts.BaseDir)
	if err != nil {
		return Result{}, fmt.Errorf("compilegate: resolve base %q: %w", opts.BaseDir, err)
	}
	mp, rel, err := moduleLayout(opts.Mapping, base)
	if err != nil {
		return Result{}, err
	}
	relDir := pkgDir
	if rel != "" {
		relDir = path.Join(rel, pkgDir)
	}
	inject := &bodyInject{MethodName: methodName, RelDir: relDir, FileName: fileName, Source: candidateSource}
	return runCheck(ctx, base, opts, mp, rel, inject)
}

// moduleLayout derives (modulePath, moduleRel) from the mapping and base.
//
// Generated target paths drop their first path segment under BaseDir
// (convert.absPath), and gen sets Service.Module to that first segment. So
// the temporary module path is the first segment of mapping.Module, and the
// service subtree inside the staged root is mapping.Module minus that segment.
func moduleLayout(m *plan.Mapping, base string) (modulePath, moduleRel string, err error) {
	if m != nil {
		mod := strings.Trim(strings.TrimSpace(m.Module), "/")
		if mod == "" {
			mod = strings.TrimSpace(m.Service)
		}
		if mod != "" {
			parts := strings.SplitN(mod, "/", 2)
			modulePath = parts[0]
			if len(parts) == 2 {
				moduleRel = parts[1]
			}
			return modulePath, moduleRel, nil
		}
	}
	// Infer from the staged tree's generated controller imports.
	mp, ierr := inferModulePath(base)
	if ierr != nil {
		return "", "", ierr
	}
	return mp, "", nil
}

func inferModulePath(base string) (string, error) {
	fset := token.NewFileSet()
	found := ""
	err := filepath.WalkDir(base, func(p string, d os.DirEntry, werr error) error {
		if werr != nil || found != "" {
			return nil
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, p, nil, parser.ImportsOnly)
		if perr != nil {
			return nil
		}
		for _, imp := range f.Imports {
			ip, uerr := strconv.Unquote(imp.Path.Value)
			if uerr != nil {
				continue
			}
			if strings.HasSuffix(ip, "/models") || strings.HasSuffix(ip, "/db") {
				if root := strings.SplitN(ip, "/", 2)[0]; root != "" {
					found = root
					return filepath.SkipAll
				}
			}
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("compilegate: scan imports under %s: %w", base, err)
	}
	if found == "" {
		return "", fmt.Errorf("compilegate: cannot infer module path from generated imports under %s", base)
	}
	return found, nil
}

func ensureTreeHasGo(base string) error {
	fi, err := os.Stat(base)
	if err != nil {
		return fmt.Errorf("compilegate: stat %s: %w", base, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("compilegate: %s is not a directory", base)
	}
	return nil
}

func runCheck(ctx context.Context, base string, opts Options, modulePath, moduleRel string, inject *bodyInject) (Result, error) {
	tmp, err := os.MkdirTemp("", "tuxcompilegate-*")
	if err != nil {
		return Result{}, fmt.Errorf("compilegate: temp module: %w", err)
	}
	res := Result{}
	if opts.KeepTemp {
		res.Dir = tmp
	} else {
		defer os.RemoveAll(tmp)
	}

	// Copy generated .go sources (not tests: generated tests carry their own
	// mock/suite dependencies the compile gate is not meant to require).
	// When BaseDir points directly at a service subtree (controller/, db/,
	// ...) while the mapping carries a nested module path, place the copied
	// tree under moduleRel in the temp module so import paths still resolve.
	copySrc := effectiveTreeRoot(base, opts.Mapping, moduleRel)
	destPrefix := ""
	if moduleRel != "" {
		sub := filepath.Join(base, filepath.FromSlash(moduleRel))
		if fi, err := os.Stat(sub); err == nil && fi.IsDir() {
			// The staged root holds the service subtree at moduleRel: copy
			// only that subtree into the matching module directory.
			copySrc = sub
			destPrefix = moduleRel
		} else if hasServiceDir(base) {
			// BaseDir already is the service subtree.
			destPrefix = moduleRel
		}
	}
	if err := copyGoTree(copySrc, tmp, destPrefix); err != nil {
		return Result{}, err
	}

	// Candidate injection for per-body compile checks.
	candidateRel := ""
	if inject != nil {
		ctrlDir := filepath.Join(tmp, filepath.FromSlash(inject.RelDir))
		if entries, derr := os.ReadDir(ctrlDir); derr == nil {
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
					continue
				}
				p := filepath.Join(ctrlDir, e.Name())
				data, rerr := os.ReadFile(p)
				if rerr != nil {
					return Result{}, rerr
				}
				stripped, _ := stripMethod(string(data), inject.MethodName)
				if stripped != string(data) {
					if werr := os.WriteFile(p, []byte(stripped), 0o644); werr != nil {
						return Result{}, werr
					}
				}
			}
		}
		if err := os.MkdirAll(ctrlDir, 0o755); err != nil {
			return Result{}, err
		}
		if !hasGoFile(ctrlDir) {
			if err := os.WriteFile(filepath.Join(ctrlDir, "tuxconv_scaffold.go"), []byte(scaffoldSource(helperModuleRel(moduleRel), mappingFor(opts))), 0o644); err != nil {
				return Result{}, err
			}
		}
		if err := os.WriteFile(filepath.Join(ctrlDir, inject.FileName), []byte(inject.Source), 0o644); err != nil {
			return Result{}, err
		}
		candidateRel = path.Join(inject.RelDir, inject.FileName)
	}

	// The gate must never accept an empty/stub-only tree: internal support
	// stubs under pkg/* are always written below, so a tree with zero
	// generated non-stub packages would otherwise "build" green. Fail setup.
	if !hasGeneratedPackages(tmp) {
		return Result{}, fmt.Errorf("compilegate: no generated Go packages found under %s", base)
	}

	// Stub support packages under the target module path (pkg/logger etc.).
	if err := writeInternalStubs(tmp, opts.Mapping, opts.WithGorm); err != nil {
		return Result{}, err
	}
	// Third-party stub modules + go.mod.
	if err := writeExternalStubs(tmp); err != nil {
		return Result{}, err
	}
	if err := writeGoMod(tmp, modulePath); err != nil {
		return Result{}, err
	}

	pkgs, err := generatedPackages(tmp)
	if err != nil {
		return Result{}, err
	}
	if inject != nil {
		// Compile the controller package first (faster and candidate-focused).
		candPkg := "./" + path.Dir(candidateRel)
		pkgs = []string{candPkg}
		if candPkg == "./." {
			pkgs = []string{"."}
		}
	} else if len(opts.Packages) > 0 {
		pkgs = selectPackages(pkgs, opts.Packages)
		if len(pkgs) == 0 {
			return Result{}, fmt.Errorf("compilegate: packages %v match no generated package under %s", opts.Packages, base)
		}
	}
	if len(pkgs) == 0 {
		return Result{}, fmt.Errorf("compilegate: no packages to build under %s", base)
	}

	var output strings.Builder
	buildOut, buildErr := runGo(ctx, tmp, append([]string{"build"}, pkgs...)...)
	output.WriteString(buildOut)
	if buildErr != nil {
		res.Output = output.String()
		res.Errors = trimOutput(buildOut)
		if inject != nil {
			res.Errors = filterCandidateErrors(res.Errors, candidateRel)
			if len(res.Errors) == 0 {
				// Unrelated staged-tree failure: best-effort gate accepts.
				res.OK = true
				return res, nil
			}
		}
		if len(res.Errors) == 0 {
			res.Errors = []string{buildErr.Error()}
		}
		return res, nil
	}
	if opts.Vet && inject == nil {
		vetOut, vetErr := runGo(ctx, tmp, append([]string{"vet"}, pkgs...)...)
		output.WriteString(vetOut)
		if vetErr != nil {
			res.Output = output.String()
			res.Errors = trimOutput(vetOut)
			if len(res.Errors) == 0 {
				res.Errors = []string{vetErr.Error()}
			}
			return res, nil
		}
	}
	res.Output = output.String()
	res.OK = true
	return res, nil
}

// mappingFor exists so scaffoldSource can read optional mapping fields.
func mappingFor(opts Options) *plan.Mapping { return opts.Mapping }

func helperModuleRel(rel string) string { return rel }

// scaffoldSource writes a minimal controller receiver scaffold for fn-lib
// trees that have no controller/interface.go yet.
func scaffoldSource(moduleRel string, m *plan.Mapping) string {
	service := "service"
	if m != nil && m.Service != "" {
		service = m.Service
	}
	structName := lowerFirst(service) + "Controller"
	dbImport := ""
	if m != nil {
		dbImport = m.ImportPath("db")
	}
	if dbImport == "" {
		return "package controller\n\ntype " + structName + " struct{}\n"
	}
	return fmt.Sprintf("package controller\n\nimport db %q\n\ntype %s struct {\n\tstore db.%sStore\n}\n",
		dbImport, structName, upperFirst(service))
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func hasGoFile(dir string) bool {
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

func copyGoTree(src, dst, destPrefix string) error {
	return filepath.WalkDir(src, func(p string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			if p != src && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		rel, rerr := filepath.Rel(src, p)
		if rerr != nil {
			return rerr
		}
		outRel := rel
		if destPrefix != "" {
			outRel = filepath.Join(filepath.FromSlash(destPrefix), rel)
		}
		out := filepath.Join(dst, outRel)
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return err
		}
		data, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		return os.WriteFile(out, data, 0o644)
	})
}

// effectiveTreeRoot absorbs a service-named wrapper directory when the
// mapping has a single-segment module (module == service) but the staged
// tree was rooted one level above the service packages.
func effectiveTreeRoot(base string, m *plan.Mapping, moduleRel string) string {
	if moduleRel != "" || m == nil || m.Service == "" {
		return base
	}
	if hasServiceDir(base) {
		return base
	}
	sub := filepath.Join(base, m.Service)
	if hasServiceDir(sub) {
		return sub
	}
	return base
}

func hasServiceDir(base string) bool {
	for _, d := range []string{"controller", "db", "models", "handler"} {
		if fi, err := os.Stat(filepath.Join(base, d)); err == nil && fi.IsDir() {
			return true
		}
	}
	return false
}

// hasGeneratedPackages reports whether tmp holds at least one non-test .go
// file outside the gate's own support-stub directories (top-level pkg/ and
// stubs/). A tree with only those writes would build green without checking
// a single generated package.
func hasGeneratedPackages(tmp string) bool {
	found := false
	_ = filepath.WalkDir(tmp, func(p string, d os.DirEntry, err error) error {
		if err != nil || found {
			return nil
		}
		if d.IsDir() {
			if p == tmp {
				return nil
			}
			if filepath.Dir(p) == tmp && (d.Name() == "stubs" || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		rel, rerr := filepath.Rel(tmp, p)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		// Ignore only the gate's own support-stub roots, not a legitimate
		// generated service tree that happens to live under pkg/ (many
		// target modules place services at pkg/services/<name>).
		if strings.HasPrefix(rel, "stubs/") ||
			rel == "pkg/logger/logger.go" || rel == "pkg/utils/utils.go" ||
			rel == "pkg/network/network.go" || rel == "pkg/repo/repo.go" {
			return nil
		}
		found = true
		return filepath.SkipAll
	})
	return found
}

// selectPackages narrows the generated package list to the requested
// slash-separated dirs relative to the module root. Entries are compared
// after cleaning leading "./" and trailing "/" so both "svc/controller" and
// "./svc/controller" work.
func selectPackages(pkgs, want []string) []string {
	set := map[string]bool{}
	for _, w := range want {
		w = strings.TrimSpace(filepath.ToSlash(w))
		w = strings.TrimPrefix(w, "./")
		w = strings.Trim(w, "/")
		if w != "" && w != "." {
			set["./"+w] = true
		}
	}
	var out []string
	for _, p := range pkgs {
		if set[p] {
			out = append(out, p)
		}
	}
	return out
}

func generatedPackages(tmp string) ([]string, error) {
	seen := map[string]bool{}
	var pkgs []string
	err := filepath.WalkDir(tmp, func(p string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if !d.IsDir() {
			return nil
		}
		name := d.Name()
		if p != tmp && (name == "stubs" || strings.HasPrefix(name, ".")) {
			return filepath.SkipDir
		}
		if p == tmp {
			return nil
		}
		if hasGoFile(p) {
			rel, rerr := filepath.Rel(tmp, p)
			if rerr != nil {
				return rerr
			}
			rel = filepath.ToSlash(rel)
			if !seen[rel] {
				seen[rel] = true
				pkgs = append(pkgs, "./"+rel)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(pkgs)
	return pkgs, nil
}

// stripMethod removes the live method named name from src using AST offsets.
func stripMethod(src, name string) (string, bool) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "ctrl.go", src, parser.SkipObjectResolution)
	if err != nil {
		return src, false
	}
	for _, d := range f.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Recv == nil || fd.Name.Name != name {
			continue
		}
		start := fset.Position(fd.Pos()).Offset
		end := fset.Position(fd.End()).Offset
		if start < 0 || end > len(src) || start >= end {
			return src, false
		}
		rest := strings.TrimLeft(src[end:], "\n")
		head := strings.TrimRight(src[:start], " \t")
		return head + rest, true
	}
	return src, false
}

func writeInternalStubs(tmp string, m *plan.Mapping, withGorm bool) error {
	// Default pkg/ stub roots supported by generated templates. Internal
	// imports are <modulePath>/pkg/<name>; they live at tmp/pkg/<name>.
	// withGorm is accepted for signature stability; the gorm stub module is
	// always present in go.mod and harmless when unused.
	readDBs := []string{"PRIMARY"}
	if m != nil && len(m.ReadDBs) > 0 {
		readDBs = m.ReadDBs
	}
	var fields strings.Builder
	for _, db := range readDBs {
		name := db
		if !token.IsIdentifier(name) {
			name = sanitizeIdent(name)
		}
		fmt.Fprintf(&fields, "\t%s *sqlx.DB\n", name)
	}
	utilsStub := `package utils

import (
	"context"

	"github.com/jmoiron/sqlx"
)

// ExecTransaction is the controller template's transaction wrapper.
func ExecTransaction(ctx context.Context, db *sqlx.DB, fn func(*sqlx.Tx) error) error {
	if fn == nil {
		return nil
	}
	return fn(&sqlx.Tx{})
}
`
	networkStub := `package network

import "github.com/gin-gonic/gin"

type GinContext struct {
	Context *gin.Context
}

func (g *GinContext) BadRequestJSON(args ...any)  {}
func (g *GinContext) FailureJSON(args ...any)     {}
func (g *GinContext) NoContentJSON(args ...any)   {}
func (g *GinContext) SuccessJSON(args ...any)     {}
`
	repoStub := fmt.Sprintf(`package repo

import "github.com/jmoiron/sqlx"

type DataObject struct {
	Databases Databases
}

type Databases struct {
	ReadDatabase ReadDatabase
}

type ReadDatabase struct {
%s}
`, fields.String())
	loggerStub := `package logger

type Logger struct{}

func Log(ctx any) *Logger { return &Logger{} }

func (l *Logger) Debug(args ...any) {}
func (l *Logger) Info(args ...any)  {}
func (l *Logger) Warn(args ...any)  {}
func (l *Logger) Error(args ...any) {}

func LoggerInit(args ...any) {}
`
	files := map[string]string{
		"pkg/logger/logger.go":   loggerStub,
		"pkg/utils/utils.go":     utilsStub,
		"pkg/network/network.go": networkStub,
		"pkg/repo/repo.go":       repoStub,
	}
	for rel, body := range files {
		dst := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, []byte(body), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func sanitizeIdent(s string) string {
	var b strings.Builder
	for i, r := range s {
		ok := r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (i > 0 && r >= '0' && r <= '9')
		if ok {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	out := b.String()
	if out == "" {
		return "DB"
	}
	return out
}

func writeExternalStubs(tmp string) error {
	files := map[string]string{
		"stubs/sqlx/go.mod": "module github.com/jmoiron/sqlx\n\ngo 1.21\n",
		"stubs/sqlx/sqlx.go": `package sqlx

import (
	"context"
	"database/sql"
)

type DB struct{}
type Tx struct{}

func (*DB) GetContext(ctx context.Context, dest any, query string, args ...any) error { return nil }
func (*DB) SelectContext(ctx context.Context, dest any, query string, args ...any) error { return nil }
func (*DB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) { return nil, nil }
func (*DB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row { return nil }
func (*DB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) { return nil, nil }
func (*DB) NamedExecContext(ctx context.Context, query string, arg any) (sql.Result, error) { return nil, nil }

func (*Tx) GetContext(ctx context.Context, dest any, query string, args ...any) error { return nil }
func (*Tx) SelectContext(ctx context.Context, dest any, query string, args ...any) error { return nil }
func (*Tx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) { return nil, nil }
func (*Tx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row { return nil }
func (*Tx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) { return nil, nil }
func (*Tx) NamedExecContext(ctx context.Context, query string, arg any) (sql.Result, error) { return nil, nil }
`,
		"stubs/zap/go.mod": "module go.uber.org/zap\n\ngo 1.21\n",
		"stubs/zap/zap.go": `package zap

type Field struct{}

func Any(key string, value any) Field { return Field{} }
func Error(err error) Field           { return Field{} }
func String(key, val string) Field    { return Field{} }
func Int(key string, val int) Field   { return Field{} }

type Logger struct{}

func New(options ...any) *Logger                  { return &Logger{} }
func (*Logger) Debug(msg string, fields ...Field) {}
func (*Logger) Info(msg string, fields ...Field)  {}
func (*Logger) Warn(msg string, fields ...Field)  {}
func (*Logger) Error(msg string, fields ...Field) {}
`,
		"stubs/gin/go.mod": "module github.com/gin-gonic/gin\n\ngo 1.21\n",
		"stubs/gin/gin.go": `package gin

import "time"

type Context struct{}

func (*Context) Deadline() (deadline time.Time, ok bool) { return time.Time{}, false }
func (*Context) Done() <-chan struct{}                   { return nil }
func (*Context) Err() error                              { return nil }
func (*Context) Value(key any) any                       { return nil }
func (*Context) BindJSON(obj any) error                  { return nil }
func (*Context) JSON(code int, obj any) {}
func (*Context) ShouldBindJSON(obj any) error { return nil }
func (*Context) AbortWithStatus(code int) {}
func (*Context) AbortWithStatusJSON(code int, obj any) {}
func (*Context) Param(key string) string { return "" }
func (*Context) Query(key string) string { return "" }
func (*Context) DefaultQuery(key, def string) string { return def }
func (*Context) Group(relativePath string, handlers ...any) *RouterGroup { return &RouterGroup{} }
func (*Context) POST(relativePath string, handlers ...any) {}
func (*Context) GET(relativePath string, handlers ...any) {}
type RouterGroup struct{}
func (*RouterGroup) POST(relativePath string, handlers ...any) {}
func (*RouterGroup) GET(relativePath string, handlers ...any) {}
`,
		"stubs/gorm/go.mod": "module gorm.io/gorm\n\ngo 1.21\n",
		"stubs/gorm/gorm.go": `package gorm

type DB struct{ Error error }

func (*DB) Find(dest any, conds ...any) *DB { return &DB{} }
func (*DB) Create(value any) *DB           { return &DB{} }
func (*DB) Save(value any) *DB             { return &DB{} }
func (*DB) Delete(value any, conds ...any) *DB { return &DB{} }
`,
		"stubs/gomock_uber/go.mod":             "module go.uber.org/mock\n\ngo 1.21\n",
		"stubs/gomock_uber/gomock/gomock.go":   gomockStub,
		"stubs/gomock_golang/go.mod":           "module github.com/golang/mock\n\ngo 1.21\n",
		"stubs/gomock_golang/gomock/gomock.go": gomockStub,
	}
	for rel, body := range files {
		dst := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, []byte(body), 0o644); err != nil {
			return err
		}
	}
	return nil
}

const gomockStub = `package gomock

import "reflect"

type Controller struct {
	T HelperFunc
}
type Call struct{}
type TestReporter interface {
	Errorf(format string, args ...any)
	Fatalf(format string, args ...any)
}
type TestHelper interface {
	Helper()
	Errorf(format string, args ...any)
	Fatalf(format string, args ...any)
}

type testHelper struct{}

func (testHelper) Helper()                           {}
func (testHelper) Errorf(format string, args ...any) {}
func (testHelper) Fatalf(format string, args ...any) {}

// HelperFunc is both callable (m.ctrl.T().Helper()) and has the TestHelper
// methods directly (m.ctrl.T.Helper()), covering the two mockgen spellings.
type HelperFunc func() TestHelper

func (HelperFunc) Helper()                           {}
func (HelperFunc) Errorf(format string, args ...any) {}
func (HelperFunc) Fatalf(format string, args ...any) {}

func NewController(t any) *Controller {
	return &Controller{T: func() TestHelper { return testHelper{} }}
}
func (c *Controller) Finish() {}
func (c *Controller) Call(receiver any, method string, args ...any) []any { return nil }
func (c *Controller) RecordCallWithMethodType(receiver any, method string, methodType reflect.Type, args ...any) *Call {
	return &Call{}
}
func (c *Controller) RecordCall(receiver any, method string, args ...any) *Call { return &Call{} }
func (c *Call) AnyTimes() *Call { return c }
func (c *Call) Times(n int) *Call { return c }
func (c *Call) MinTimes(n int) *Call { return c }
func (c *Call) MaxTimes(n int) *Call { return c }
func (c *Call) Return(rets ...any) *Call { return c }
func (c *Call) Do(f any) *Call { return c }
func (c *Call) DoAndReturn(f any) *Call { return c }
func (c *Call) After(d any) *Call { return c }
func Any() any { return nil }
func Eq(x any) any { return x }
func Nil() any { return nil }
func Not(x any) any { return x }
`

func writeGoMod(tmp, modulePath string) error {
	src := fmt.Sprintf(`module %s

go 1.21

require (
	github.com/gin-gonic/gin v0.0.0
	github.com/golang/mock v0.0.0
	github.com/jmoiron/sqlx v0.0.0
	go.uber.org/mock v0.0.0
	go.uber.org/zap v0.0.0
	gorm.io/gorm v0.0.0
)

replace github.com/jmoiron/sqlx => ./stubs/sqlx

replace go.uber.org/zap => ./stubs/zap

replace github.com/gin-gonic/gin => ./stubs/gin

replace gorm.io/gorm => ./stubs/gorm

replace go.uber.org/mock => ./stubs/gomock_uber

replace github.com/golang/mock => ./stubs/gomock_golang
`, modulePath)
	if err := os.WriteFile(filepath.Join(tmp, "go.mod"), []byte(src), 0o644); err != nil {
		return fmt.Errorf("compilegate: write go.mod: %w", err)
	}
	return nil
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
		"GOTOOLCHAIN=local",
	)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

func trimOutput(out string) []string {
	var lines []string
	for _, ln := range strings.Split(out, "\n") {
		ln = strings.TrimRight(ln, " \t\r")
		if strings.TrimSpace(ln) == "" {
			continue
		}
		lines = append(lines, ln)
		if len(lines) >= 60 {
			lines = append(lines, "… (output trimmed)")
			break
		}
	}
	return lines
}

func filterCandidateErrors(lines []string, candidateRel string) []string {
	if candidateRel == "" {
		return lines
	}
	base := path.Base(candidateRel)
	var out []string
	for _, ln := range lines {
		if strings.Contains(ln, candidateRel) || strings.Contains(ln, base) {
			out = append(out, ln)
		}
	}
	return out
}
