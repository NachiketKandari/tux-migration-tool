package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"tux-migration-tool/internal/config"
	"tux-migration-tool/internal/flow"
	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/ledger"
	"tux-migration-tool/internal/plan"
	"tux-migration-tool/internal/telemetry"
	tsscan "tux-migration-tool/internal/tsscan"
	"tux-migration-tool/internal/validate"
	"tux-migration-tool/internal/walkreport"
)

// runWalkreport implements `tuxconv walkreport <corpus> [-controller DIR]`.
// It is the walk plan's P0 instrument (docs/deterministic-walk-plan.md), and
// it is the subcommand the plan left as an open shape question: a new
// subcommand rather than a `flow -report` flag, because the census reads
// EMITTED OUTPUT rather than the source, and folding that into `flow` would
// have made a source-analysis command quietly depend on a conversion having
// already been run.
//
// Two independent measurements, either of which may be requested alone:
//
//	<corpus>            per-function flow coverage — how much of the C walk
//	                    we UNDERSTAND (the parser-accuracy guard)
//	-controller DIR     a census of every tuxconv:TODO in an emitted
//	                    controller tree, bucketed by reason code — how much
//	                    of what we understood we could RENDER
//
// Inspection only: nothing is staged, no LLM is called (the census reads
// text and the coverage comes from the deterministic parser), and no pipeline
// state changes. -no-llm is therefore implied rather than offered — there is
// no seam here for it to govern.
func runWalkreport(ctx context.Context, args []string) error {
	log := telemetry.Log(ctx)
	fs := flag.NewFlagSet("walkreport", flag.ContinueOnError)
	controller := fs.String("controller", "", "Emitted controller tree to census (default: the conventional staged path, skipped if absent)")
	outPath := fs.String("out", "", "Write the report JSON to this path (default: print the text report)")
	jsonOut := fs.Bool("json", false, "Print the report as JSON instead of the text summary")
	configPath := fs.String("config", "", "Path to .tuxconv.yaml (default: ./.tuxconv.yaml when present, else defaults)")
	failOnFindings := fs.Bool("strict", false, "Exit non-zero when the census has findings (e.g. an unclassified TODO shape) or reconciliation finds missing units/panic stubs/orphan queries")
	mappingFlag := fs.String("mapping", "", "Mapping YAML for plan/ledger/tree reconciliation (default: convert.mapping from config)")
	ledgerFlag := fs.String("ledger", "", "Ledger directory or <service>.ledger.json for reconciliation (default: paths.ledger from config)")
	waiveFlag := fs.String("waive", "", "Comma-separated strict findings/waiver tokens (e.g. missing-controller:FnX, panic-stub, orphan-query)")

	flagArgs, positional := reorderArgs(args)
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	if len(positional) == 0 {
		return fmt.Errorf("must provide a Pro*C file or a directory to walk-report")
	}
	target := positional[0]

	cfg, _, err := loadRunConfig(*configPath)
	if err != nil {
		return err
	}

	report, irFiles, err := walkreportCorpusWithIR(ctx, target, cfg, *controller)
	if err != nil {
		return err
	}
	waivers := parseWaivers(*waiveFlag)
	if err := attachReconcile(ctx, target, cfg, report, irFiles, *controller, *mappingFlag, *ledgerFlag); err != nil {
		return err
	}

	if *jsonOut || *outPath != "" {
		data, err := walkreport.MarshalJSON(report)
		if err != nil {
			return err
		}
		if *outPath == "" {
			fmt.Println(string(data))
		} else if err := writeWalkreportJSON(*outPath, data); err != nil {
			return err
		}
		if *outPath != "" {
			log.Info("walkreport json written", "path", *outPath)
		}
	} else {
		var b strings.Builder
		report.Render(&b)
		fmt.Print(b.String())
	}

	findings := report.Tidy()
	var strictFindings []string
	for _, f := range findings {
		// Findings are about the INSTRUMENT or about an unregistered gap
		// shape, not about the conversion failing. That distinction decides
		// the exit code: -strict is for CI, where an unclassified shape
		// must not pass unnoticed.
		log.Warn("walkreport finding", "finding", f)
		if !*failOnFindings {
			continue
		}
		if strings.HasPrefix(f, "census is empty") {
			// A complete tree legitimately carries no gaps; keep the
			// non-strict warning but do not fail strict CI on it. (No
			// waiver is needed or consulted for this advisory.)
			continue
		}
		if strings.Contains(f, "matched no registered reason code") && waivesAny(waivers, "unclassified-todo", "unclassified", walkreport.ReasonUnclassified) {
			continue
		}
		strictFindings = append(strictFindings, f)
	}
	if report.Reconcile != nil {
		rf := report.Reconcile.Findings(waivers)
		for _, f := range rf {
			log.Warn("walkreport reconcile finding", "finding", f)
			if *failOnFindings {
				strictFindings = append(strictFindings, f)
			}
		}
	}
	if *failOnFindings && len(strictFindings) > 0 {
		return fmt.Errorf("walkreport: %s", strictFindings[0])
	}
	log.Info("walkreport complete", "target", target,
		"files", len(report.Coverage), "gaps", censusTotal(report))
	return nil
}

// parseWaivers splits the -waive comma list (trimmed, empty entries dropped).
func parseWaivers(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func waivesAny(waive []string, tokens ...string) bool {
	for _, w := range waive {
		for _, t := range tokens {
			if strings.EqualFold(strings.TrimSpace(w), t) {
				return true
			}
		}
	}
	return false
}

// attachReconcile builds the plan/ledger/tree reconciliation report when a
// mapping is given or a ledger exists (explicit -ledger or paths.ledger).
func attachReconcile(ctx context.Context, target string, cfg *config.Config, report *walkreport.WalkReport, irFiles []*ir.File, controllerFlag, mappingFlag, ledgerFlag string) error {
	tree := controllerFlag
	if tree == "" {
		tree = defaultStagedController(cfg)
	}
	if tree != "" {
		if _, err := os.Stat(tree); err != nil {
			if controllerFlag != "" {
				return fmt.Errorf("walkreport: -controller tree %s does not exist: %w", controllerFlag, err)
			}
			tree = "" // conventional default is optional; explicit flag is not
		}
	}
	mappingPath := mappingFlag
	if mappingPath == "" {
		mappingPath = mappingFor("", cfg)
	}
	// A directory mapping for a single entry: pick the matching yaml.
	if mappingPath != "" {
		if fi, err := os.Stat(mappingPath); err == nil && fi.IsDir() {
			entry := ""
			if len(irFiles) > 0 {
				entry = filepath.Base(irFiles[0].Path)
			}
			if m, err := mappingForEntry(mappingPath, entry); err == nil {
				mappingPath = m
			} else {
				mappingPath = ""
			}
		}
	}
	var mapping *plan.Mapping
	if mappingPath != "" {
		m, err := plan.LoadMapping(mappingPath)
		if err != nil {
			return err
		}
		mapping = m
	}
	var p *plan.Plan
	if mapping != nil {
		built, err := buildWalkPlan(ctx, target, cfg, mapping, irFiles)
		if err != nil {
			return fmt.Errorf("walkreport: build plan for reconciliation: %w", err)
		}
		p = built
	}
	// Ledger: explicit flag, else paths.ledger when present.
	service := ""
	if mapping != nil {
		service = mapping.Service
	} else if p != nil {
		service = p.Service
	}
	led, ledgerFound, err := loadReconcileLedger(ledgerFlag, cfg, service)
	if err != nil {
		return err
	}
	// Reconcile when a mapping/plan was provided or a ledger exists (the
	// explicit -ledger or config paths.ledger); a bare --controller census
	// without either stays census-only.
	if mapping == nil && p == nil && !ledgerFound && ledgerFlag == "" {
		return nil
	}
	if tree == "" && !ledgerFound && p == nil {
		return nil
	}
	var queries []string
	seenQ := map[string]bool{}
	for _, f := range irFiles {
		if f == nil {
			continue
		}
		for _, q := range f.Queries {
			if q.DuplicateOf != "" || seenQ[q.ID] {
				continue
			}
			seenQ[q.ID] = true
			queries = append(queries, q.ID)
		}
	}
	var compileRes *validate.Result
	if mapping != nil && tree != "" && cfg.ValidateCfg.Compile != "never" {
		cr := validate.CompileGenerated(ctx, tree, mapping)
		compileRes = &cr
	}
	rec, err := walkreport.Reconcile(walkreport.ReconcileInput{
		Plan:    p,
		Mapping: mapping,
		Ledger:  led,
		Tree:    tree,
		Queries: queries,
		Compile: compileRes,
	})
	if err != nil {
		return err
	}
	if rec.Service == "" {
		rec.Service = service
	}
	report.Reconcile = rec
	return nil
}

func buildWalkPlan(ctx context.Context, target string, cfg *config.Config, mapping *plan.Mapping, irFiles []*ir.File) (*plan.Plan, error) {
	if len(irFiles) == 0 {
		return nil, fmt.Errorf("no IR files for plan build")
	}
	var main *ir.File
	if mapping.Source != "" {
		for _, f := range irFiles {
			if f != nil && strings.EqualFold(filepath.Base(f.Path), filepath.Base(mapping.Source)) {
				main = f
				break
			}
		}
	}
	if main == nil {
		for _, f := range irFiles {
			if f != nil && f.Entry != "" {
				main = f
				break
			}
		}
	}
	if main == nil {
		main = irFiles[0]
	}
	src, err := os.ReadFile(main.Path)
	if err != nil {
		return nil, err
	}
	var others []*ir.File
	for _, f := range irFiles {
		if f != nil && f != main {
			others = append(others, f)
		}
	}
	return plan.Build(plan.Options{Main: main, Source: string(src), FnFiles: others, Mapping: mapping, Budget: runBudget(cfg.Run)})
}

// loadReconcileLedger resolves -ledger (a directory or .ledger.json file) or
// the configured paths.ledger directory for the service.
func loadReconcileLedger(flagPath string, cfg *config.Config, service string) (*ledger.Ledger, bool, error) {
	if flagPath != "" {
		if fi, err := os.Stat(flagPath); err == nil && !fi.IsDir() {
			return loadLedgerFile(flagPath, service)
		}
		svc := service
		if svc == "" {
			if entries, err := os.ReadDir(flagPath); err == nil {
				for _, e := range entries {
					if strings.HasSuffix(e.Name(), ".ledger.json") {
						svc = strings.TrimSuffix(e.Name(), ".ledger.json")
						break
					}
				}
			}
		}
		if svc == "" {
			return nil, false, fmt.Errorf("walkreport: ledger directory %s has no ledger and no service is known", flagPath)
		}
		l, err := ledger.Load(flagPath, svc)
		if err != nil {
			return nil, false, err
		}
		return l, len(l.Units) > 0, nil
	}
	if cfg.Paths.Ledger == "" {
		return nil, false, nil
	}
	svc := service
	if svc == "" {
		if entries, err := os.ReadDir(cfg.Paths.Ledger); err == nil {
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), ".ledger.json") {
					svc = strings.TrimSuffix(e.Name(), ".ledger.json")
					break
				}
			}
		}
	}
	if svc == "" {
		return nil, false, nil
	}
	if _, err := os.Stat(filepath.Join(cfg.Paths.Ledger, svc+".ledger.json")); err != nil {
		return nil, false, nil
	}
	l, err := ledger.Load(cfg.Paths.Ledger, svc)
	if err != nil {
		return nil, false, err
	}
	return l, true, nil
}

func loadLedgerFile(path, service string) (*ledger.Ledger, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	var l ledger.Ledger
	if err := json.Unmarshal(data, &l); err != nil {
		return nil, false, fmt.Errorf("walkreport: parse ledger %s: %w", path, err)
	}
	if l.Units == nil {
		l.Units = map[string]*ledger.Entry{}
	}
	if l.Service == "" {
		l.Service = service
	}
	if l.Service == "" {
		base := filepath.Base(path)
		l.Service = strings.TrimSuffix(base, ".ledger.json")
	}
	return &l, len(l.Units) > 0, nil
}

// walkreportCorpus measures one corpus: flow coverage from the source, and a
// census from the emitted tree when one is found.
//
// The census path defaults to the conventional staged location rather than
// being required as a flag, because the common question is "how did the last
// run go" and making the user locate the output would answer a different
// question. A missing tree is not an error — coverage alone is a complete
// request, and Tidy says so rather than the command pretending it measured
// gaps.
func walkreportCorpus(ctx context.Context, target string, cfg *config.Config, controller string) (*walkreport.WalkReport, error) {
	r, _, err := walkreportCorpusWithIR(ctx, target, cfg, controller)
	return r, err
}

func walkreportCorpusWithIR(ctx context.Context, target string, cfg *config.Config, controller string) (*walkreport.WalkReport, []*ir.File, error) {
	log := telemetry.Log(ctx)
	report := &walkreport.WalkReport{Target: target}

	irFiles, err := extractFlowIR(target, cfg)
	if err != nil {
		return nil, nil, err
	}
	if len(irFiles) == 0 {
		return nil, nil, fmt.Errorf("no Pro*C files found in %s", target)
	}

	for _, f := range irFiles {
		src, err := os.ReadFile(f.Path)
		if err != nil {
			return nil, nil, fmt.Errorf("walkreport: read %s: %w", f.Path, err)
		}
		facts, err := flow.ScanForIR(string(src), f)
		if err != nil {
			return nil, nil, fmt.Errorf("walkreport: scan %s: %w", f.Path, err)
		}
		cf := walkreport.CoverageReport{Path: f.Path}
		// Every function, not just the entry: the helper bodies are where
		// P2 works, and `flow`'s own CLI narrows to the entry.
		for _, fn := range walkreportTargets(facts) {
			tree := flow.Build(src, facts, fn, f)
			cov := tree.Coverage
			cf.Functions = append(cf.Functions, walkreport.NewCoverage(
				fn, cov.Classified, cov.CodeLines, cov.Unknown, cov.Residue))
		}
		report.Coverage = append(report.Coverage, cf)
	}

	tree := controller
	explicitTree := controller != ""
	if tree == "" {
		tree = defaultStagedController(cfg)
	}
	if tree == "" {
		return report, irFiles, nil
	}
	if _, err := os.Stat(tree); err != nil {
		if explicitTree {
			return nil, nil, fmt.Errorf("walkreport: -controller tree %s does not exist: %w", tree, err)
		}
		log.Info("no emitted controller tree to census", "path", tree,
			"hint", "run `tuxconv convertgo <target> -no-llm` first")
		return report, irFiles, nil
	}
	c, err := walkreport.CensusDir(tree)
	if err != nil {
		return nil, nil, err
	}
	report.Controller = tree
	report.Census = &c
	return report, irFiles, nil
}

// walkreportTargets picks the functions to measure: every function in the
// file, sorted. Unlike flow's flowTargets, an entry never narrows the set —
// coverage of the helper bodies is the number P2 works against, and the entry
// is only one of the functions in the walk.
func walkreportTargets(facts *tsscan.SourceFacts) []string {
	out := make([]string, 0, len(facts.Functions))
	for _, fn := range facts.Functions {
		out = append(out, fn.Name)
	}
	sort.Strings(out)
	return out
}

// defaultStagedController returns the conventional emitted-tree path, or ""
// when the config does not name one. It is a convention, not a guarantee —
// a run with a custom output dir simply reports coverage only, which Tidy
// states plainly.
func defaultStagedController(cfg *config.Config) string {
	if cfg.Paths.Staged == "" {
		return ""
	}
	return cfg.Paths.Staged
}

func censusTotal(r *walkreport.WalkReport) int {
	if r.Census == nil {
		return 0
	}
	return r.Census.Total
}

func writeWalkreportJSON(path string, data []byte) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("walkreport: create %s: %w", dir, err)
		}
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("walkreport: write %s: %w", path, err)
	}
	return nil
}
