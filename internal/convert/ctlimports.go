package convert

import (
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path"
	"strconv"
	"strings"
)

// pruneUnusedImports removes import specs whose package identifier is no
// longer referenced anywhere in a generated controller/helper file. The
// file's imports are content-gated on write, but replacing a deterministic
// method (for example an errors.New placeholder) with an accepted body can
// remove the only use of an import the earlier write added. Go treats an
// unused import as a compile error, so the upgrade path prunes it.
func pruneUnusedImports(filePath string) error {
	src, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("convert: read %s for import prune: %w", filePath, err)
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filePath, src, parser.ParseComments)
	if err != nil {
		return fmt.Errorf("convert: parse %s for import prune: %w", filePath, err)
	}
	used := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok {
			if id, ok := sel.X.(*ast.Ident); ok {
				used[id.Name] = true
			}
		}
		return true
	})
	var importDecl *ast.GenDecl
	for _, d := range f.Decls {
		if gd, ok := d.(*ast.GenDecl); ok && gd.Tok == token.IMPORT {
			importDecl = gd
			break
		}
	}
	if importDecl == nil {
		return nil
	}
	var kept []string
	removed := false
	for _, spec := range importDecl.Specs {
		is := spec.(*ast.ImportSpec)
		p, uerr := strconv.Unquote(is.Path.Value)
		if uerr != nil {
			return fmt.Errorf("convert: import path in %s: %w", filePath, uerr)
		}
		name := ""
		if is.Name != nil {
			name = is.Name.Name
		} else {
			name = path.Base(p)
		}
		if name == "_" || name == "." || used[name] {
			raw := strings.TrimSpace(string(src[fset.Position(is.Pos()).Offset:fset.Position(is.End()).Offset]))
			kept = append(kept, raw)
			continue
		}
		removed = true
	}
	if !removed {
		return nil
	}
	start := fset.Position(importDecl.Pos()).Offset
	end := fset.Position(importDecl.End()).Offset
	var replacement string
	if len(kept) > 0 {
		var sb strings.Builder
		sb.WriteString("import (\n")
		for _, k := range kept {
			sb.WriteString("\t" + k + "\n")
		}
		sb.WriteString(")")
		replacement = sb.String()
	}
	out := string(src[:start]) + replacement + string(src[end:])
	formatted, ferr := format.Source([]byte(out))
	if ferr != nil {
		return fmt.Errorf("convert: format %s after import prune: %w", filePath, ferr)
	}
	if err := os.WriteFile(filePath, formatted, 0o644); err != nil {
		return fmt.Errorf("convert: write %s after import prune: %w", filePath, err)
	}
	return nil
}
