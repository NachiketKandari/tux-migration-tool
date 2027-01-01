package convert

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"tux-migration-tool/internal/common"
	"tux-migration-tool/internal/compilegate"
	"tux-migration-tool/internal/gen"
	"tux-migration-tool/internal/plan"
)

// bodyCompileErrs runs the best-effort per-body typed gate inside the seam
// retry loop: it stages the candidate method into a temp copy of the current
// generated tree (with stub deps) and runs `go build`, returning only errors
// attributed to the candidate file. It is best-effort by contract: a missing
// toolchain, setup failure, or unrelated staged-tree error yields no notes
// rather than blocking generation; the batched compile gate still reports
// the whole-tree result.
func bodyCompileErrs(ctx context.Context, opts Options, svc *gen.Service, methodName, methodSource string, helper bool) []string {
	if opts.Plan == nil || opts.Plan.Mapping == nil || strings.TrimSpace(opts.BaseDir) == "" || strings.TrimSpace(methodSource) == "" {
		return nil
	}
	if _, ok := compilegate.Available(); !ok {
		return nil
	}
	candidate, err := candidateFileSource(svc, methodSource)
	if err != nil {
		return nil
	}
	fileName := "tuxconv_candidate_" + sanitizeFileToken(methodName) + ".go"
	cctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	res, err := compilegate.CheckBody(cctx, compilegate.Options{
		BaseDir:  opts.BaseDir,
		Mapping:  opts.Plan.Mapping,
		WithGorm: opts.WithGorm,
		Vet:      false,
	}, "controller", fileName, methodName, candidate)
	if err != nil || res.Degraded || res.OK {
		return nil
	}
	pendingMethods := map[string]bool{}
	pendingFuncs := map[string]bool{}
	if opts.Plan != nil {
		for _, h := range opts.Plan.FnHelpers {
			if h.GoName != "" {
				pendingMethods[h.GoName] = true
			}
		}
		for _, st := range opts.Plan.Stubs {
			if st.GoName != "" {
				pendingFuncs[st.GoName] = true
			}
		}
		for _, u := range opts.Plan.Units {
			if u.Kind == plan.KindTPCall && u.Name != "" {
				pendingFuncs[u.Name] = true
			}
		}
	}
	var notes []string
	for _, e := range res.Errors {
		msg := strings.TrimSpace(e)
		// A candidate may call planned helper methods / tpcall seams that are
		// emitted later in the same run; suppress only that exact seam miss.
		if pendingCompileErr(msg, pendingMethods, pendingFuncs) {
			continue
		}
		// Keep notes bounded and stable; go build errors already name the
		// candidate file and line.
		notes = append(notes, "compile: "+msg)
		if len(notes) >= 8 {
			break
		}
	}
	_ = helper
	return notes
}

// pendingCompileErr reports whether msg is specifically the missing pending
// helper method on the generated controller receiver or the missing pending
// package-level seam function. Broad substring matching is deliberately
// avoided so a wrong-field/type error whose text happens to contain a pending
// name is not hidden.
func pendingCompileErr(msg string, pendingMethods, pendingFuncs map[string]bool) bool {
	for name := range pendingFuncs {
		re := regexp.MustCompile(`\bundefined: ` + regexp.QuoteMeta(name) + `\b`)
		if re.MatchString(msg) {
			return true
		}
	}
	for name := range pendingMethods {
		// Go reports a missing method on the controller receiver as:
		//   c.Helper undefined (type *svcController has no field or method Helper)
		re := regexp.MustCompile(`type \*[A-Za-z0-9_.]*Controller has no field or method ` + regexp.QuoteMeta(name) + `\b`)
		if re.MatchString(msg) {
			return true
		}
		re2 := regexp.MustCompile(`\bundefined \(type \*[A-Za-z0-9_.]*Controller has no field or method ` + regexp.QuoteMeta(name) + `\)`)
		if re2.MatchString(msg) {
			return true
		}
	}
	return false
}

// candidateFileSource wraps a rendered method (controller or complete helper
// method) in a compilable package file, deriving only the imports the method
// actually references so an unused import can never fail the candidate.
func candidateFileSource(svc *gen.Service, methodSource string) (string, error) {
	src := "package controller\n\n" + methodSource
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "candidate.go", src, parser.SkipObjectResolution)
	if err != nil {
		return "", err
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
	imports := map[string]string{
		"context": "context",
		"errors":  "errors",
		"fmt":     "fmt",
		"strings": "strings",
		"strconv": "strconv",
		"sql":     "database/sql",
		"sqlx":    "github.com/jmoiron/sqlx",
		"zap":     "go.uber.org/zap",
	}
	if svc != nil {
		if svc.ModelsPkg != "" {
			imports["models"] = svc.ModelsPkg
		}
		if svc.Module != "" {
			imports["logger"] = svc.Module + "/pkg/logger"
			imports["utils"] = svc.Module + "/pkg/utils"
		}
		if svc.Mapping != nil {
			imports["db"] = svc.Mapping.ImportPath("db")
		}
	}
	imports["time"] = "time"
	var paths []string
	seen := map[string]bool{}
	for qual, p := range imports {
		if !used[qual] {
			continue
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		base := filepath.Base(p)
		if base == qual {
			paths = append(paths, fmt.Sprintf("\t%q", p))
		} else {
			paths = append(paths, fmt.Sprintf("\t%s %q", qual, p))
		}
	}
	sort.Strings(paths)
	var b strings.Builder
	b.WriteString("package controller\n\n")
	if len(paths) > 0 {
		b.WriteString("import (\n")
		b.WriteString(strings.Join(paths, "\n"))
		b.WriteString("\n)\n\n")
	}
	b.WriteString(methodSource)
	if !strings.HasSuffix(methodSource, "\n") {
		b.WriteString("\n")
	}
	return b.String(), nil
}

func sanitizeFileToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	if b.Len() == 0 {
		return "body"
	}
	return b.String()
}

// helperMethodSource renders the complete Go method declaration for a fn
// helper candidate so the compile gate sees the same signature callers use.
func helperMethodSource(opts Options, svc *gen.Service, u plan.Unit, body string) (string, error) {
	h, ok := fnHelperOf(opts.Plan, u.Name)
	if !ok {
		return "", fmt.Errorf("convert: no fn record for helper %s", u.Name)
	}
	// The LLM seam's accepted payload is already one complete method
	// declaration; deterministic bodies are also complete methods.
	if strings.Contains(body, "func (") {
		return body, nil
	}
	structName := common.LowerFirst(svc.Mapping.Service) + "Controller"
	return fnHelperDecl(h, structName) + " {\n" + body + "\n}\n", nil
}
