package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/svcgen"
	scanner "tux-migration-tool/internal/tsscan"
)

// runServicepy implements `tuxconv convertsvcpy <file.pc>`: one Tuxedo
// service source becomes a Python service package directory under
// <out>/<package>/ (service module, repository, externals, docs, tests).
func runServicepy(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("convertsvcpy", flag.ContinueOnError)
	outRoot := fs.String("out", "services", "Output root directory for the generated package")
	configPath := fs.String("config", "", "Path to .tuxconv.yaml (default: ./.tuxconv.yaml when present, else defaults)")
	noLLM := fs.Bool("no-llm", false, "Accepted for parity with convertbatchpy; unused by the deterministic service pipeline")
	_ = noLLM

	flagArgs, positional := reorderArgs(args)
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	if len(positional) != 1 {
		return fmt.Errorf("convertsvcpy: expected exactly one .pc file argument, got %d", len(positional))
	}
	path := positional[0]

	if _, _, err := loadRunConfig(*configPath); err != nil {
		return err
	}

	src, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("convertsvcpy: read %s: %w", path, err)
	}
	facts, err := scanner.ScanFile(path)
	if err != nil {
		return fmt.Errorf("convertsvcpy: scan %s: %w", path, err)
	}
	irf, err := ir.ExtractFileOpts(path, ir.DefaultOptions())
	if err != nil {
		return fmt.Errorf("convertsvcpy: extract %s: %w", path, err)
	}
	if irf.Entry == "" {
		return fmt.Errorf("convertsvcpy: %s has no Tuxedo service entry — this command converts services, not batches (use convertbatchpy for batch programs)", path)
	}

	plan := svcgen.Build(irf, facts, path)
	files := svcgen.Render(plan, string(src))

	pkgDir := filepath.Join(*outRoot, plan.Package)
	rels := make([]string, 0, len(files))
	for rel := range files {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	for _, rel := range rels {
		dst := filepath.Join(pkgDir, rel)
		if dir := filepath.Dir(dst); dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("convertsvcpy: create dir %s: %w", dir, err)
			}
		}
		if err := os.WriteFile(dst, []byte(files[rel]), 0o644); err != nil {
			return fmt.Errorf("convertsvcpy: write %s: %w", dst, err)
		}
	}

	summary := fmt.Sprintf("convertsvcpy: service=%s package=%s files=%d statements=%d inputs=%d send=%d",
		plan.Service, pkgDir, len(files), len(plan.Statements), len(plan.Inputs), len(plan.SendFields))
	if len(plan.ArityErrors) > 0 {
		summary += fmt.Sprintf(" arity_errors=%d [%s]", len(plan.ArityErrors), strings.Join(plan.ArityErrors, "; "))
	} else {
		summary += " arity_errors=0"
	}
	fmt.Println(summary)
	return nil
}
