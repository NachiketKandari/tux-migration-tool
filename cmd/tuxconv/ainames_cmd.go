package main

import (
	"context"
	"flag"
	"fmt"
	"go/token"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"tux-migration-tool/internal/budget"
	"tux-migration-tool/internal/common"
	"tux-migration-tool/internal/flow"
	"tux-migration-tool/internal/gen"
	"tux-migration-tool/internal/ir"
	"tux-migration-tool/internal/llm"
	"tux-migration-tool/internal/plan"
	"tux-migration-tool/internal/telemetry"
)

// ainames implements `tuxconv ainames <entry-file> -mapping <yaml> [--force]`
// — the naming half of the deterministic-draft workflow. Phase 1
// (`discover -no-llm`) emits a zero-AI draft; phase 2 is the user's manual
// prune; phase 3 is this command: it names ONLY the surviving entries
// (endpoint name/route plus their dbMethods pins), patching the yaml
// in place line-by-line so every comment, census note, and user edit
// outside the touched values survives byte-for-byte. Phase 4 (`convertgo`)
// is unchanged.
//
// Entries already carrying an `# ai-suggested` name/route (and dbMethod
// pins already marked ai-suggested) are skipped — their names are the user's
// or a prior pass's decision — while deterministic names not marked
// ai-suggested are still named and missing db-method pins are filled from an
// extra batched pass. Pass -force (or -rename) to intentionally re-name
// existing ai-suggested entries; -all is kept as an alias for "name every
// uncovered entry" and never renames ai-suggested entries by itself. A
// naming failure degrades to the deterministic picker for that entry — the
// pass always produces a loader-legal yaml.
func runAINames(ctx context.Context, args []string) error {
	log := telemetry.Log(ctx)
	fs := flag.NewFlagSet("ainames", flag.ContinueOnError)
	mappingPath := fs.String("mapping", "", "Mapping YAML to name in place (required)")
	all := fs.Bool("all", false, "Name all entries not already marked ai-suggested (does not re-name ai-suggested entries; use -force)")
	force := fs.Bool("force", false, "Re-name entries/db pins already marked ai-suggested")
	rename := fs.Bool("rename", false, "Alias for -force")
	rowPins := fs.Bool("row-pins", false, "Accept AI-proposed row struct names (validated with the generator row-shape signature); off by default")
	configPath := fs.String("config", "", "Path to .tuxconv.yaml (default: ./.tuxconv.yaml when present, else defaults)")
	flagArgs, positional := reorderArgs(args)
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	if *mappingPath == "" {
		return fmt.Errorf("ainames: -mapping <yaml> is required")
	}
	if len(positional) != 1 {
		return fmt.Errorf("ainames: pass exactly one entry file (the .pc the mapping converts)")
	}
	forceNames := *force || *rename
	_ = all // -all never renames ai-suggested entries; -force is the explicit opt-in
	cfg, cfgSource, err := loadRunConfig(*configPath)
	if err != nil {
		return err
	}
	logConfigRouting(ctx, cfg, cfgSource)
	client := resolveLLMClient(ctx, cfg, false, "ai naming")
	if client == nil {
		return fmt.Errorf("ainames: no LLM client (set run.llm: true in .tuxconv.yaml) — `discover -no-llm` drafts already carry deterministic names")
	}
	w, err := newWiringChecked(ctx, cfg)
	if err != nil {
		return err
	}

	mapping, err := plan.LoadMapping(*mappingPath)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(*mappingPath)
	if err != nil {
		return err
	}

	entry := positional[0]
	files, err := extractFlowIR(entry, cfg)
	if err != nil {
		return err
	}
	var f *ir.File
	for _, cand := range files {
		if filepath.Base(cand.Path) == filepath.Base(entry) {
			f = cand
			break
		}
	}
	if f == nil {
		return fmt.Errorf("ainames: no IR extracted for %s", entry)
	}
	if f.Entry == "" {
		return fmt.Errorf("ainames: %s has no entry function — nothing to name", entry)
	}
	src, err := os.ReadFile(f.Path)
	if err != nil {
		return err
	}
	facts, err := flow.ScanForIR(string(src), f)
	if err != nil {
		return err
	}
	tree := flow.Build(src, facts, f.Entry, f)

	// The naming context mirrors discoverCore exactly: the axis fold for
	// scenarioRef endpoints, the candidate census for condition ones.
	var scens []*flow.Scenario
	var diff *flow.ScenarioDiff
	axis := tree.DispatchAxisFor(src)
	if axis != nil {
		scens = flow.Scenarios(tree, axis)
		diff = flow.DiffScenarios(f.Entry, scens)
	}
	scenByKey := map[string]*flow.Scenario{}
	for _, sc := range scens {
		scenByKey[sc.Key] = sc
	}
	candByKey := map[string]flow.Candidate{}
	for _, c := range flow.Discover(tree, f.Conditions) {
		candByKey[c.Key] = c
	}

	queriesByID := make(map[string]*ir.Query, len(f.Queries))
	for _, q := range f.Queries {
		queriesByID[q.ID] = q
	}

	// Pre-existing colliding row pins (e.g. two differently-shaped queries
	// pinned to one struct name in an earlier hand/AI edit) would fail the
	// dry-run render. Drop the later colliding pins deterministically with a
	// warning instead of making the user strip them manually.
	var droppedRowIDs []string
	if stripped, dropped := dropCollidingRowPins(mapping, queriesByID, string(raw), log); len(dropped) > 0 {
		raw = []byte(stripped)
		droppedRowIDs = dropped
		log.Warn("dropped colliding pre-existing row pins", "queries", dropped)
	}

	// Which blocks still need naming: every mapped endpoint whose name
	// line is not yet ai-suggested (or all of them under -force).
	lines := strings.Split(string(raw), "\n")
	blocks := endpointBlocks(lines)
	dbStates := scanDBMethodLines(lines)
	existingAIDB := map[string]bool{}
	for id, st := range dbStates {
		if st.AISuggested {
			existingAIDB[id] = true
		}
	}
	need := map[string]bool{} // refKey → naming required
	skippedEndpoints := 0
	for _, b := range blocks {
		if _, ok := endpointForRef(mapping, b); !ok {
			continue
		}
		if b.aiNamed && !forceNames {
			skippedEndpoints++
			continue
		}
		need[b.refKey()] = true
	}

	universe := ainamesQueryUniverse(mapping, f, tree, scenByKey, src)

	// Existing names/routes occupy the uniqueness space the loader enforces.
	// Endpoints being named this run drop their old values from the taken
	// set so a re-proposal of the same name/route is not suffixed against
	// itself.
	suggestions := map[string]aiSuggestion{}
	usedNames := map[string]bool{}
	usedRoutes := map[string]bool{}
	for _, e := range mapping.Endpoints {
		key := endpointRefKey(e)
		if need[key] {
			continue
		}
		if e.Name != "" {
			usedNames[e.Name] = true
		}
		if e.Route != "" {
			usedRoutes[e.Route] = true
		}
	}
	opts := nameOptions{rowPins: *rowPins, mapping: mapping, llm: w.llm}

	log.Info("ai naming pass started", "mapping", *mappingPath, "endpoints", len(mapping.Endpoints), "to_name", len(need), "force", forceNames, "row_pins", *rowPins)
	namedEndpoints := 0
	for _, e := range mapping.Endpoints {
		key := endpointRefKey(e)
		if !need[key] {
			continue
		}
		sug, err := nameEndpointWithOptions(ctx, log, client, w, f, tree, e, scenByKey, diff, candByKey, queriesByID, src, opts)
		if err != nil {
			return err
		}
		// Loader-legal uniqueness: colliding proposals gain the
		// distinguishing token then a numeric suffix — advisory still,
		// always editable.
		sug.Name = uniqueEndpointName(sug.Name, endpointNameToken(e), usedNames)
		if sug.Route == "" {
			sug.Route = "/" + kebabName(sug.Name)
		}
		sug.Route = uniqueEndpointRoute(sug.Route, endpointRouteToken(e), usedRoutes)
		suggestions[key] = sug
		namedEndpoints++
		log.Info("ai naming proposal", "ref", key, "name", sug.Name, "route", sug.Route, "db_pins", len(sug.Methods))
	}

	// Global/extra db-method pass: mapping dbMethods entries not covered by
	// any endpoint suggestion this run (helper-owned/shared queries), and
	// not already ai-suggested unless -force.
	coveredByEndpoint := map[string]bool{}
	for key, sug := range suggestions {
		if key == globalDBMethodSuggestionKey {
			continue
		}
		for id, pin := range sug.Methods {
			if pin.Name != "" {
				coveredByEndpoint[id] = true
			}
		}
	}
	var dbTargets []string
	for _, id := range universe {
		if !forceNames && existingAIDB[id] {
			continue
		}
		if coveredByEndpoint[id] {
			continue
		}
		if _, ok := queriesByID[id]; !ok {
			log.Debug("dbMethods pin skipped — query not present in the entry IR", "query", id)
			continue
		}
		dbTargets = append(dbTargets, id)
	}
	sort.Strings(dbTargets)
	dbPinsNamed := 0
	if len(dbTargets) > 0 {
		sug, err := aiNameDBMethodsWithOptions(ctx, log, client, w.budget, f, dbTargets, queriesByID, w.audit, opts)
		if err != nil {
			log.Warn("global db method naming failed — existing pins kept", "queries", len(dbTargets), "error", err)
		} else if len(sug.Methods) > 0 {
			suggestions[globalDBMethodSuggestionKey] = sug
			for _, pin := range sug.Methods {
				if pin.Name != "" {
					dbPinsNamed++
				}
			}
			log.Info("global db method pass", "queries_named", len(sug.Methods), "queries_requested", len(dbTargets), "row_pins", *rowPins)
		}
	}

	// Stable shared-query pin resolution: first suggestion in mapping
	// endpoint order wins; conflicts are logged.
	order := make([]string, 0, len(mapping.Endpoints)+1)
	for _, e := range mapping.Endpoints {
		order = append(order, endpointRefKey(e))
	}
	order = append(order, globalDBMethodSuggestionKey)
	resolveSharedMethodPins(suggestions, order, log)
	if *rowPins {
		// Dedupe across ALL merged suggestions after cross-endpoint merge.
		dedupeRowNamesWith(mapping, suggestions, queriesByID, log)
	} else {
		for key := range suggestions {
			sug := suggestions[key]
			clearRowPins(&sug)
			suggestions[key] = sug
		}
	}

	if err := validateAINameSuggestions(suggestions, mapping); err != nil {
		return err
	}

	skippedDB := 0
	if !forceNames {
		skippedDB = len(existingAIDB)
	}
	skippedExisting := skippedEndpoints + skippedDB
	if len(suggestions) == 0 && len(droppedRowIDs) == 0 {
		finalText := string(raw)
		covered, total, _ := ainamesCoverage(finalText, universe)
		log.Info("ai naming pass completed", "mapping", *mappingPath, "named_endpoints", 0,
			"query_pins_covered", covered, "query_pins_total", total,
			"skipped_existing", skippedExisting, "skipped_endpoints", skippedEndpoints, "skipped_db_pins", skippedDB,
			"yaml_written", false)
		fmt.Printf("ainames: nothing to name — named 0 endpoint(s), query pins %d/%d, skipped %d existing (use --force to re-name ai-suggested entries)\n",
			covered, total, skippedExisting)
		return nil
	}

	patched := patchMappingYAML(string(raw), blocks, suggestions, forceNames)

	// Pre-write dry-run: load the patched yaml through the real mapping
	// loader, build the plan, and render models to catch validation,
	// route, and row-pin shape failures before the original is touched.
	fnFiles := make([]*ir.File, 0, len(files))
	for _, cand := range files {
		if cand.Path != f.Path {
			fnFiles = append(fnFiles, cand)
		}
	}
	tmpPath, err := validatePatchedMapping(*mappingPath, string(raw), patched, f, fnFiles, string(src), w.budget)
	if err != nil {
		return err
	}
	if err := os.Rename(tmpPath, *mappingPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("ainames: replace %s: %w", *mappingPath, err)
	}

	covered, total, _ := ainamesCoverage(patched, universe)
	log.Info("ai naming pass completed", "mapping", *mappingPath, "named_endpoints", namedEndpoints,
		"db_pins_named", dbPinsNamed, "query_pins_covered", covered, "query_pins_total", total,
		"skipped_existing", skippedExisting, "skipped_endpoints", skippedEndpoints, "skipped_db_pins", skippedDB,
		"yaml_patched_in_place", true)
	fmt.Printf("ainames: named %d endpoint(s), query pins %d/%d, skipped %d existing in %s — review the diff, then convertgo\n",
		namedEndpoints, covered, total, skippedExisting, *mappingPath)
	return nil
}

// validatePatchedMapping writes patched to a temp file beside path, runs
// plan.LoadMapping + plan.Build + gen.ModelFile against it, and returns the
// temp path only when every check passes. On failure the temp is removed and
// the original mapping is untouched; the error carries a compact diff.
func validatePatchedMapping(path, raw, patched string, f *ir.File, fnFiles []*ir.File, src string, b budget.Budget) (string, error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".ainames-*.yaml")
	if err != nil {
		return "", fmt.Errorf("ainames: create validation temp beside %s: %w", path, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.WriteString(patched); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("ainames: write validation temp: %w", err)
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("ainames: chmod validation temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("ainames: close validation temp: %w", err)
	}

	loaded, err := plan.LoadMapping(tmpName)
	if err != nil {
		return "", fmt.Errorf("ainames: dry-run mapping validation failed for %s — original untouched:\n%w\n%s",
			path, err, mappingDiff(raw, patched))
	}
	p, err := plan.Build(plan.Options{Main: f, Source: src, FnFiles: fnFiles, Mapping: loaded, Budget: b})
	if err != nil {
		return "", fmt.Errorf("ainames: dry-run plan build failed for %s — original untouched:\n%w\n%s",
			path, err, mappingDiff(raw, patched))
	}
	svc, err := gen.NewService(gen.Options{Plan: p, Main: f, FnFiles: fnFiles, Source: src})
	if err != nil {
		return "", fmt.Errorf("ainames: dry-run generator setup failed for %s — original untouched:\n%w\n%s",
			path, err, mappingDiff(raw, patched))
	}
	if _, err := svc.ModelFile(p); err != nil {
		return "", fmt.Errorf("ainames: dry-run model render failed for %s (row pins/routes) — original untouched:\n%w\n%s",
			path, err, mappingDiff(raw, patched))
	}
	cleanup = false
	return tmpName, nil
}

// mappingDiff gives a compact old/new line hint for dry-run failures.
func mappingDiff(old, new string) string {
	a := strings.Split(old, "\n")
	b := strings.Split(new, "\n")
	var sb strings.Builder
	sb.WriteString("diff (preview):\n")
	n := 0
	max := len(a)
	if len(b) > max {
		max = len(b)
	}
	for i := 0; i < max && n < 40; i++ {
		var al, bl string
		hasA, hasB := i < len(a), i < len(b)
		if hasA {
			al = a[i]
		}
		if hasB {
			bl = b[i]
		}
		if hasA && hasB && al == bl {
			continue
		}
		if hasA {
			fmt.Fprintf(&sb, "  - %s\n", al)
			n++
		}
		if hasB {
			fmt.Fprintf(&sb, "+ %s\n", bl)
			n++
		}
	}
	if n == 0 {
		sb.WriteString("  (no textual difference — validation failed on the patched content)\n")
	}
	return sb.String()
}

// dropCollidingRowPins deterministically drops pre-existing row pins that
// claim one struct name for different generator row shapes. The first query
// in sorted id order keeps the row name; later colliders are cleared in the
// mapping object and in the yaml text.
func dropCollidingRowPins(mapping *plan.Mapping, queriesByID map[string]*ir.Query, raw string, log *slog.Logger) (string, []string) {
	if mapping == nil || len(mapping.DBMethods) == 0 {
		return raw, nil
	}
	ids := make([]string, 0, len(mapping.DBMethods))
	for id := range mapping.DBMethods {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	shape := map[string]string{}
	owner := map[string]string{}
	drop := map[string]bool{}
	for _, id := range ids {
		pin := mapping.DBMethods[id]
		if pin.Row == "" {
			continue
		}
		q := queriesByID[id]
		if q == nil {
			continue
		}
		fp, err := gen.RowShapeSignatureFor(mapping, id, q)
		if err != nil {
			log.Warn("pre-existing row pin dropped — generator row shape unavailable",
				"row", pin.Row, "query", id, "error", err)
			drop[id] = true
			continue
		}
		if prev, ok := shape[pin.Row]; ok {
			if prev != fp {
				log.Warn("pre-existing row pin collision — dropping row pin",
					"row", pin.Row, "query", id, "claimed_by", owner[pin.Row])
				drop[id] = true
			}
			continue
		}
		shape[pin.Row] = fp
		owner[pin.Row] = id
	}
	if len(drop) == 0 {
		return raw, nil
	}
	for id := range drop {
		pin := mapping.DBMethods[id]
		pin.Row = ""
		mapping.DBMethods[id] = pin
	}
	lines := strings.Split(raw, "\n")
	lines = stripRowPinsFromLines(lines, drop)
	dropped := make([]string, 0, len(drop))
	for id := range drop {
		dropped = append(dropped, id)
	}
	sort.Strings(dropped)
	return strings.Join(lines, "\n"), dropped
}

// validateAINameSuggestions validates identifiers, non-empty endpoint names
// and routes, method/row identifiers, and suggestion-level uniqueness before
// any yaml rewrite (the post-patch loader validates against the full mapping).
func validateAINameSuggestions(sugs map[string]aiSuggestion, mapping *plan.Mapping) error {
	keys := make([]string, 0, len(sugs))
	for k := range sugs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	names := map[string]string{}
	routes := map[string]string{}
	untouchedRoutes := map[string]string{}
	for _, e := range mapping.Endpoints {
		key := endpointRefKey(e)
		if _, renamed := sugs[key]; !renamed {
			untouchedRoutes[e.Route] = e.Name
		}
	}
	for _, k := range keys {
		sug := sugs[k]
		if k != globalDBMethodSuggestionKey {
			if sug.Name == "" {
				return fmt.Errorf("ainames: suggestion for %s has an empty endpoint name", k)
			}
			if !token.IsIdentifier(sug.Name) || !token.IsExported(sug.Name) {
				return fmt.Errorf("ainames: suggestion for %s has invalid endpoint name %q", k, sug.Name)
			}
			if sug.Route == "" {
				return fmt.Errorf("ainames: suggestion for %s has an empty route", k)
			}
			if err := plan.ValidRoute(sug.Route); err != nil {
				return fmt.Errorf("ainames: suggestion for %s route %q: %w", k, sug.Route, err)
			}
			if prev, dup := names[sug.Name]; dup {
				return fmt.Errorf("ainames: suggestion name %q used twice (%s and %s)", sug.Name, prev, k)
			}
			names[sug.Name] = k
			if prev, dup := routes[sug.Route]; dup {
				return fmt.Errorf("ainames: suggestion route %q used twice (%s and %s)", sug.Route, prev, k)
			}
			if prev, dup := untouchedRoutes[sug.Route]; dup {
				return fmt.Errorf("ainames: suggestion route %q for %s collides with untouched endpoint %s", sug.Route, k, prev)
			}
			routes[sug.Route] = k
		}
		ids := make([]string, 0, len(sug.Methods))
		for id := range sug.Methods {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			pin := sug.Methods[id]
			if !token.IsIdentifier(pin.Name) || !token.IsExported(pin.Name) {
				return fmt.Errorf("ainames: suggestion for %s dbMethods[%q].name %q is not a valid exported Go identifier", k, id, pin.Name)
			}
			if pin.Row != "" && (!token.IsIdentifier(pin.Row) || !token.IsExported(pin.Row)) {
				return fmt.Errorf("ainames: suggestion for %s dbMethods[%q].row %q is not a valid exported Go identifier", k, id, pin.Row)
			}
		}
	}
	return nil
}

// ainamesQueryUniverse lists every query id that participates in coverage
// metrics: all mapped endpoints' referenced queries plus mapping dbMethods
// keys (including helper/mapping-only queries).
func ainamesQueryUniverse(mapping *plan.Mapping, f *ir.File, tree *flow.Tree, scenByKey map[string]*flow.Scenario, src []byte) []string {
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	for _, e := range mapping.Endpoints {
		switch {
		case e.ScenarioRef != "":
			if sc := scenByKey[e.ScenarioRef]; sc != nil {
				for _, id := range scenarioQueryIDs(sc) {
					add(id)
				}
			}
		case e.ScenarioFilter != "":
			filter, ferr := flow.ParseScenarioFilter(e.ScenarioFilter)
			if ferr != nil {
				continue
			}
			sc, serr := flow.ScenarioForFilter(tree, tree.AxesFor(src), filter)
			if serr != nil || sc == nil {
				continue
			}
			for _, id := range scenarioQueryIDs(sc) {
				add(id)
			}
		default:
			cond, cerr := endpointCondition(f, tree, e)
			if cerr != nil || cond == nil {
				continue
			}
			ids := cond.QueryIDs
			if len(ids) == 0 {
				for _, q := range f.Queries {
					if cond.ContainsLine(q.StartLine) {
						ids = append(ids, q.ID)
					}
				}
			}
			for _, id := range ids {
				add(id)
			}
		}
	}
	for id := range mapping.DBMethods {
		add(id)
	}
	sort.Strings(out)
	return out
}

// ainamesCoverage counts query pins marked ai-suggested (with a name) in
// finalText against universe. skippedDB counts existing ai-suggested db lines
// that were left untouched (the caller adds endpoint skips).
func ainamesCoverage(finalText string, universe []string) (covered, total, skippedDB int) {
	states := scanDBMethodLines(strings.Split(finalText, "\n"))
	total = len(universe)
	for _, id := range universe {
		st, ok := states[id]
		if ok && st.AISuggested && st.HasName {
			covered++
		}
	}
	for _, st := range states {
		if st.AISuggested {
			skippedDB++
		}
	}
	return covered, total, skippedDB
}

// nameEndpoint resolves one mapped endpoint's suggestion: the scenario
// naming call (census + unique blocks) for scenarioRef entries, the
// branch naming call for condition/conditionRef ones — the exact seams
// discover uses, so the audit trail and prompts never fork. A failure
// degrades to the deterministic picker.
func nameEndpoint(
	ctx context.Context, log *slog.Logger, client llm.Client, w *runWiring,
	f *ir.File, tree *flow.Tree, e plan.Endpoint,
	scenByKey map[string]*flow.Scenario, diff *flow.ScenarioDiff,
	candByKey map[string]flow.Candidate, queriesByID map[string]*ir.Query, src []byte,
) (aiSuggestion, error) {
	return nameEndpointWithOptions(ctx, log, client, w, f, tree, e, scenByKey, diff, candByKey, queriesByID, src, nameOptions{})
}

func nameEndpointWithOptions(
	ctx context.Context, log *slog.Logger, client llm.Client, w *runWiring,
	f *ir.File, tree *flow.Tree, e plan.Endpoint,
	scenByKey map[string]*flow.Scenario, diff *flow.ScenarioDiff,
	candByKey map[string]flow.Candidate, queriesByID map[string]*ir.Query, src []byte,
	opts nameOptions,
) (aiSuggestion, error) {
	switch {
	case e.ScenarioRef != "":
		sc := scenByKey[e.ScenarioRef]
		if sc == nil {
			return aiSuggestion{}, fmt.Errorf("ainames: endpoint %s references scenario %q — not in the re-derived axis (stale mapping?)", e.Name, e.ScenarioRef)
		}
		sug, err := aiNameScenarioOneWithOptions(ctx, log, client, w.budget, f, sc, queriesByID, strings.Split(string(src), "\n"), diff, w.audit, opts)
		if err != nil {
			log.Warn("ai scenario naming failed — deterministic names used", "scenario", sc.Key, "error", err)
			return deterministicSuggestion(scenarioQueryIDs(sc), sc.Adds, sc.Gets, "Endpoint"+common.CamelGo(sc.Value)), nil
		}
		return sug, nil
	case e.ScenarioFilter != "":
		// Scenario filter (scenario-filter plan §5): the filter's re-fold
		// is the census the naming seam consumes, exactly like a
		// scenarioRef slice.
		filter, err := flow.ParseScenarioFilter(e.ScenarioFilter)
		if err != nil {
			return aiSuggestion{}, fmt.Errorf("ainames: endpoint %s: %w", e.Name, err)
		}
		sc, err := flow.ScenarioForFilter(tree, tree.AxesFor(src), filter)
		if err != nil {
			return aiSuggestion{}, fmt.Errorf("ainames: endpoint %s: %w", e.Name, err)
		}
		sug, err := aiNameScenarioOneWithOptions(ctx, log, client, w.budget, f, sc, queriesByID, strings.Split(string(src), "\n"), diff, w.audit, opts)
		if err != nil {
			log.Warn("ai scenario naming failed — deterministic names used", "scenario", sc.Key, "error", err)
			return deterministicSuggestion(scenarioQueryIDs(sc), sc.Adds, sc.Gets, "Endpoint"+common.CamelGo(sc.Value)), nil
		}
		return sug, nil
	default:
		cond, err := endpointCondition(f, tree, e)
		if err != nil {
			return aiSuggestion{}, err
		}
		sug, err := aiNameOneWithOptions(ctx, log, client, w.budget, f, cond, queriesByID, strings.Split(string(src), "\n"), w.audit, opts)
		if err != nil {
			log.Warn("ai naming failed — deterministic names used", "endpoint", e.Name, "error", err)
			fallback := "Endpoint" + strconv.Itoa(cond.Index)
			if c, ok := candByKey[e.ConditionRef]; ok {
				return deterministicSuggestion(c.QueryIDs, c.Adds, c.Gets, fallback), nil
			}
			gets, adds, _ := flow.Census(cond)
			return deterministicSuggestion(cond.QueryIDs, adds, gets, fallback), nil
		}
		return sug, nil
	}
}

func endpointCondition(f *ir.File, tree *flow.Tree, e plan.Endpoint) (*ir.Condition, error) {
	if e.ConditionRef != "" {
		return flow.ConditionFor(tree, f.Conditions, e.ConditionRef)
	}
	c := f.Condition(e.Condition)
	if c == nil {
		return nil, fmt.Errorf("ainames: endpoint %s maps condition %d — inventory has %d", e.Name, e.Condition, len(f.Conditions))
	}
	return c, nil
}

// endpointNameToken returns the distinguishing suffix used when an endpoint
// proposal collides with another endpoint name.
func endpointNameToken(e plan.Endpoint) string {
	switch {
	case e.ScenarioRef != "":
		if _, v, err := plan.ParseScenarioRef(e.ScenarioRef); err == nil {
			return common.CamelGo(v)
		}
	case e.ConditionRef != "":
		return strings.SplitN(strings.TrimPrefix(e.ConditionRef, "c"), ".", 2)[0]
	default:
		return strconv.Itoa(e.Condition)
	}
	return ""
}

// endpointRouteToken returns the distinguishing suffix used when a suggested
// route collides with an existing route.
func endpointRouteToken(e plan.Endpoint) string {
	switch {
	case e.ScenarioRef != "":
		if _, v, err := plan.ParseScenarioRef(e.ScenarioRef); err == nil {
			return v
		}
	case e.ScenarioFilter != "":
		return e.ScenarioFilter
	case e.ConditionRef != "":
		return e.ConditionRef
	default:
		return strconv.Itoa(e.Condition)
	}
	return ""
}
