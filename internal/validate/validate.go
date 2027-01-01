// Package validate implements the two-tier validation design
// (plan-conversion §2): Tier A — stdlib go/parser + gofmt idempotence — runs
// on every generated file on every laptop; Tier B — go build / go vet /
// go test (and an optional smoke run) — runs only where the target Go
// service exists, anchored by paths.mainGo. A missing target degrades to
// Tier A with a WARN: the environment is never a run failure unless
// validate.compile is "always".
package validate

import (
	"context"
	"fmt"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"tux-migration-tool/internal/compilegate"
	"tux-migration-tool/internal/plan"
)

// Options carries the validator wiring from .tuxconv.yaml.
type Options struct {
	MainGo   string // a file inside the target module; "" = generated-only compile gate
	Compile  string // auto | always | never
	RunSmoke bool   // `go run .` after a green Tier B
	// BaseDir is the staged/generated tree root. When set (or when
	// Mapping is set) auto/always compile validation can run the offline
	// generated-tree compile gate even without paths.mainGo.
	BaseDir string
	// Mapping supplies the module/service/readDBs identity for the
	// generated-tree compile gate.
	Mapping *plan.Mapping
	// WithGorm includes the gorm stub dependency when the store renders
	// the legacy *gorm.DB handle.
	WithGorm bool
}

// Result is one validation outcome.
type Result struct {
	Tier          string // "syntax" | "compile"
	OK            bool
	CompileOK     bool
	Errors        []string // trimmed, ready for a bounded retry loop
	DegradeReason string   // why Tier B was skipped ("" when it ran)
	Summary       string   // one-line human summary for the ledger
}

// Validator executes the validation tiers.
type Validator struct {
	opts Options
}

// New returns a Validator for the run's options.
func New(opts Options) *Validator { return &Validator{opts: opts} }

// ResolveModuleRoot walks up from anchor (a file inside the module) to the
// nearest go.mod — the Tier-B working directory.
func ResolveModuleRoot(anchor string) (string, error) {
	if anchor == "" {
		return "", fmt.Errorf("validate: no anchor file")
	}
	abs, err := filepath.Abs(anchor)
	if err != nil {
		return "", fmt.Errorf("validate: resolve %s: %w", anchor, err)
	}
	if fi, err := os.Stat(abs); err == nil && fi.IsDir() {
		abs = filepath.Join(abs, "main.go") // allow directory anchors
	}
	dir := filepath.Dir(abs)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("validate: no go.mod above %s", anchor)
		}
		dir = parent
	}
}

// WithGeneratedTarget returns a copy of the validator carrying the
// service's staged tree root and mapping, so CompileAll can run the offline
// generated-tree compile gate when paths.mainGo is absent (or alongside a
// wired target).
func (v *Validator) WithGeneratedTarget(base string, mapping *plan.Mapping, withGorm bool) *Validator {
	nv := &Validator{opts: v.opts}
	nv.opts.BaseDir = base
	nv.opts.Mapping = mapping
	nv.opts.WithGorm = withGorm
	return nv
}

// TierBEnabled reports whether the compile tier can run and, when it cannot
// under mode "auto", why (the degrade reason surfaced as one WARN).
func (v *Validator) TierBEnabled() (bool, string) {
	switch v.opts.Compile {
	case "never":
		return false, "validate.compile is \"never\""
	case "always":
		if _, err := ResolveModuleRoot(v.opts.MainGo); err != nil {
			if v.generatedTreePresent() {
				return true, ""
			}
			return false, fmt.Sprintf("validate.compile is \"always\" but the target is missing: %v", err)
		}
		return true, ""
	default: // auto
		if v.opts.MainGo != "" {
			if _, err := ResolveModuleRoot(v.opts.MainGo); err != nil {
				if v.generatedTreePresent() {
					return true, ""
				}
				return false, fmt.Sprintf("paths.mainGo %q does not resolve to a module: %v — validating syntax-only", v.opts.MainGo, err)
			}
			return true, ""
		}
		if v.generatedTreePresent() {
			return true, ""
		}
		return false, "paths.mainGo is empty and no generated staged tree exists — validating syntax-only"
	}
}

// generatedTreePresent reports whether BaseDir holds at least one generated
// Go file (the offline compile gate's input).
func (v *Validator) generatedTreePresent() bool {
	if v.opts.BaseDir == "" {
		return false
	}
	found := false
	_ = filepath.WalkDir(v.opts.BaseDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || found {
			return nil
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".go") && !strings.HasSuffix(d.Name(), "_test.go") {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// CompileGenerated is the independent generated-tree compile/typecheck gate:
// it builds the staged tree at base in a temporary module with local stub
// packages/replace modules and runs go build + go vet on the generated
// packages, with no target checkout and no network. mapping supplies the
// module/service identity and readDBs names (nil infers the module root).
func CompileGenerated(ctx context.Context, base string, mapping *plan.Mapping) Result {
	return CompileGeneratedOpts(ctx, base, mapping, false)
}

// CompileGeneratedOpts is CompileGenerated with the optional withGorm stub
// dependency flag (the gorm stub is included either way; the flag documents
// intent and keeps the signature extensible).
func CompileGeneratedOpts(ctx context.Context, base string, mapping *plan.Mapping, withGorm bool) Result {
	res := Result{Tier: "compile"}
	if _, ok := compilegate.Available(); !ok {
		res.Errors = append(res.Errors, "go toolchain unavailable on PATH")
		res.DegradeReason = "go toolchain unavailable on PATH"
		res.Summary = "compile gate degraded: go toolchain unavailable"
		return res
	}
	cr, err := compilegate.Check(ctx, compilegate.Options{
		BaseDir:  base,
		Mapping:  mapping,
		WithGorm: withGorm,
		Vet:      true,
	})
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		res.Summary = "generated compile gate setup failed"
		return res
	}
	if cr.Degraded {
		res.DegradeReason = cr.DegradeReason
		res.Summary = "compile gate degraded: " + cr.DegradeReason
		return res
	}
	res.CompileOK = cr.OK
	res.OK = cr.OK
	if cr.OK {
		res.Summary = "generated build/vet ok"
	} else {
		res.Errors = append(res.Errors, cr.Errors...)
		res.Summary = fmt.Sprintf("generated compile gate: %d error(s)", len(cr.Errors))
	}
	return res
}

// CompileAll runs Tier B against the target module when paths.mainGo
// resolves, else the offline generated-tree compile gate when a staged tree
// exists (auto/always), else degrades to syntax-only. With opts.RunSmoke the
// target path also runs a smoke `go run .`. Errors surface in the run
// summary; per-body gates own the retry loop.
func (v *Validator) CompileAll(ctx context.Context) Result {
	res := Result{Tier: "compile"}
	if v.opts.Compile == "never" {
		res.DegradeReason = "validate.compile is \"never\""
		res.Summary = "skipped: " + res.DegradeReason
		res.OK = true
		return res
	}
	// Target module path when anchored by paths.mainGo.
	if v.opts.MainGo != "" {
		if root, err := ResolveModuleRoot(v.opts.MainGo); err == nil {
			tr := v.compileTarget(ctx, root)
			// When the staged BaseDir lives outside the target module root,
			// the target build cannot see it: validate the staged tree with
			// the offline gate too rather than leaving it unvalidated.
			if v.opts.BaseDir != "" && v.generatedTreePresent() && !pathWithin(v.opts.BaseDir, root) {
				gr := CompileGeneratedOpts(ctx, v.opts.BaseDir, v.opts.Mapping, v.opts.WithGorm)
				stagedFailed := gr.DegradeReason == ""
				if gr.DegradeReason != "" {
					if v.opts.Compile == "always" {
						stagedFailed = true
						gr.OK = false
						gr.Summary = "validate.compile is \"always\" but staged tree compile degraded: " + gr.DegradeReason
					}
				}
				if stagedFailed && !gr.OK {
					tr.OK = false
					tr.CompileOK = false
					tr.Errors = append(tr.Errors, gr.Errors...)
					if tr.Summary == "" {
						tr.Summary = gr.Summary
					} else {
						tr.Summary += "; staged tree: " + gr.Summary
					}
				}
			}
			return tr
		} else if v.opts.Compile == "always" && !v.generatedTreePresent() {
			res.Errors = append(res.Errors, err.Error())
			res.Summary = "module resolution failed"
			return res
		}
	}
	// Generated-tree compile gate (no target checkout required).
	if v.generatedTreePresent() {
		gr := CompileGeneratedOpts(ctx, v.opts.BaseDir, v.opts.Mapping, v.opts.WithGorm)
		if gr.DegradeReason != "" {
			if v.opts.Compile == "always" {
				gr.OK = false
				gr.Summary = "validate.compile is \"always\" but " + gr.DegradeReason
			} else {
				// auto degrades to syntax-only without failing the run
				gr.OK = true
			}
			return gr
		}
		if !gr.OK && gr.DegradeReason == "" && v.opts.Compile == "always" {
			gr.Summary = "generated compile gate failed"
		}
		return gr
	}
	enabled, degrade := v.TierBEnabled()
	if !enabled {
		res.DegradeReason = degrade
		res.Summary = "skipped: " + degrade
		res.OK = v.opts.Compile != "always" // "always" + missing target is an error state
		return res
	}
	if v.opts.Compile == "always" {
		res.Errors = append(res.Errors, "validate.compile is \"always\" but no target module or generated tree was found")
		res.Summary = "compile target missing"
	}
	return res
}

// pathWithin reports whether path p is the same directory as root or lives
// beneath it (both resolved to absolute cleaned paths).
func pathWithin(p, root string) bool {
	ap, err1 := filepath.Abs(p)
	ar, err2 := filepath.Abs(root)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(ar, ap)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// compileTarget runs build/vet/test against the resolved target module.
func (v *Validator) compileTarget(ctx context.Context, root string) Result {
	res := Result{Tier: "compile"}
	steps := []struct {
		name string
		args []string
	}{
		{"build", []string{"build", "./..."}},
		{"vet", []string{"vet", "./..."}},
		{"test", []string{"test", "./..."}},
	}
	if v.opts.RunSmoke {
		steps = append(steps, struct {
			name string
			args []string
		}{"run", []string{"run", "."}})
	}
	for _, step := range steps {
		out, err := goCmd(ctx, root, step.args...)
		if err != nil {
			res.Errors = append(res.Errors, TrimGoErrors(fmt.Sprintf("go %s: %s", step.name, out))...)
			res.Summary = fmt.Sprintf("go %s failed", step.name)
			res.OK = false
			return res
		}
	}
	res.OK = true
	res.CompileOK = true
	res.Summary = "build/vet/test ok"
	return res
}

// Syntax runs Tier A on one generated Go file: it must parse and be gofmt
// idempotent. Everything else about the file is untouched.
func (v *Validator) Syntax(path string) Result {
	res := Result{Tier: "syntax"}
	src, err := os.ReadFile(path)
	if err != nil {
		res.Summary = "unreadable"
		res.Errors = append(res.Errors, fmt.Sprintf("read %s: %v", path, err))
		return res
	}
	fset := token.NewFileSet()
	if _, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution); err != nil {
		res.Errors = append(res.Errors, TrimGoErrors(err.Error())...)
	}
	formatted, ferr := format.Source(src)
	if ferr != nil {
		res.Errors = append(res.Errors, TrimGoErrors(ferr.Error())...)
	} else if !strings.HasSuffix(string(src), "\n") || string(formatted) != string(src) {
		res.Errors = append(res.Errors, path+": not gofmt-clean (run gofmt -w)")
	}
	res.OK = len(res.Errors) == 0
	res.Summary = "syntax ok"
	if !res.OK {
		res.Summary = fmt.Sprintf("syntax: %d error(s)", len(res.Errors))
	}
	return res
}

// goCmd runs one go toolchain command in dir and returns combined output.
func goCmd(ctx context.Context, dir string, args ...string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(cctx, "go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GO111MODULE=on")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TrimGoErrors keeps compiler-shaped lines from a parse/build error,
// bounded so retry prompts stay small (G6). Exported as the one bounded
// error-trimmer — the convert path's byte-twin copy was deleted (A3.3).
func TrimGoErrors(out string) []string {
	var kept []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, " \t\r")
		if line == "" {
			continue
		}
		kept = append(kept, line)
		if len(kept) >= 40 {
			kept = append(kept, "… (output trimmed)")
			break
		}
	}
	return kept
}
