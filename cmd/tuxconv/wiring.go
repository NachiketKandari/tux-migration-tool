package main

import (
	"context"
	"fmt"

	"tux-migration-tool/internal/audit"
	"tux-migration-tool/internal/budget"
	"tux-migration-tool/internal/config"
	"tux-migration-tool/internal/convert"
	"tux-migration-tool/internal/llm"
	"tux-migration-tool/internal/telemetry"
	"tux-migration-tool/internal/templates"
)

// runWiring is the run-wide collaborator bundle (A5.2): one budget and one
// audit recorder cover every service/file in a run — the budget is
// immutable, the recorder mutex-guarded. Built once per command from the
// run config; the LLM client stays per-purpose (resolveLLMClient) because
// its disable log names the seam. The DB handle stays optional
// (resolveDBHandle): nil/disabled offline, never fatal.
type runWiring struct {
	cfg    *config.Config
	budget budget.Budget
	audit  *audit.Recorder // nil when the archive folder is unavailable
	db     dbHandle
	llm    *llmRunConfig
}

// llmRunConfig is the resolved run-wide LLM wiring: per-seam request options
// (temperature pointer incl. 0, reasoning/provider/seed/top_p/extra), run
// token/cost limits, replay store, per-attempt timeout, continuation limit,
// and the resolved model/profile provenance. Built once per command from the
// config (concurrency.llmWorkers is reserved and validated to 1).
type llmRunConfig struct {
	settings  *convert.LLMRunSettings
	resolved  map[string]config.ResolvedOptions
	limits    *llm.RunLimits
	replay    *llm.ReplayStore
	allowMiss bool
}

func loadLLMRunConfig(cfg *config.Config) (*llmRunConfig, error) {
	if cfg == nil {
		return nil, nil
	}
	m, err := cfg.Route("")
	if err != nil {
		return nil, err
	}
	seams := map[string]config.ResolvedOptions{}
	for _, seam := range []string{"controller", "helper", "stub", "naming"} {
		seams[seam] = cfg.ResolveOptions(m, seam)
	}
	lim := cfg.RunLimits()
	var replay *llm.ReplayStore
	if lim.ReplayDir != "" {
		replay, err = llm.LoadReplayDir(lim.ReplayDir)
		if err != nil {
			return nil, fmt.Errorf("llm.replayDir %s: %w", lim.ReplayDir, err)
		}
	}
	limits := llm.NewRunLimits(lim.MaxRunTokens, lim.MaxRunCostUSD)
	settings := &convert.LLMRunSettings{
		Seams:             seams,
		Model:             m.Model,
		Profile:           m.Name,
		ReasoningFallback: lim.ReasoningFallback,
		AttemptTimeout:    lim.AttemptTimeout,
		ContinuationLimit: lim.ContinuationLimit,
		Replay:            replay,
		AllowReplayMiss:   !lim.ReplayStrict,
		RunLimits:         limits,
		Workers:           cfg.Concurrency.LLMWorkers,
	}
	return &llmRunConfig{
		settings:  settings,
		resolved:  seams,
		limits:    limits,
		replay:    replay,
		allowMiss: !lim.ReplayStrict,
	}, nil
}

// applyNamingLLM copies the resolved naming seam options and run controls
// into a naming seam input.
func applyNamingLLM(run *llmRunConfig, in *llm.SeamInput) {
	if run == nil || in == nil {
		return
	}
	if run.settings != nil {
		in.Model = run.settings.Model
		in.Profile = run.settings.Profile
	}
	if r, ok := run.resolved["naming"]; ok {
		if r.Temperature != nil {
			t := *r.Temperature
			in.TemperaturePtr = &t
			in.Temperature = t
		}
		if r.SeamMaxTokens > 0 {
			in.MaxTokens = r.SeamMaxTokens
		}
		if r.MaxTokens > 0 {
			in.EndpointMaxTokens = r.MaxTokens
		}
		in.Reasoning = r.Reasoning
		in.Provider = r.Provider
		in.Seed = r.Seed
		in.TopP = r.TopP
		in.Extra = r.Extra
	}
	if run.settings != nil {
		in.ReasoningFallback = run.settings.ReasoningFallback
		in.MaxAttemptDuration = run.settings.AttemptTimeout
		in.Replay = run.settings.Replay
		in.AllowReplayMiss = run.settings.AllowReplayMiss
		in.RunLimits = run.settings.RunLimits
		// Naming JSON responses are not continuation-safe; keep disabled.
	}
}

// dbHandle is the minimal surface runWiring keeps from internal/db —
// Enabled/Source only, so wiring never imports database/sql directly and
// the DB stays a separate module.
type dbHandle interface {
	Enabled() bool
	Source() string
}

// runBudget resolves the run's budget from the config: the static ceilings
// plus the dynamic output policy when run.tokenPolicy selects it — the
// per-call output room then derives from the model's real context instead of
// a configured cap (config validate enforces the dynamic knobs).
func runBudget(r config.Run) budget.Budget {
	b := budget.New(r.MaxPromptTokens, r.MaxOutputTokens, r.CharsPerToken)
	if r.TokenPolicy == "dynamic" {
		b.ModelContextTokens = r.ModelContextTokens
		b.ModelMaxOutputTokens = r.ModelMaxOutputTokens
		b.OutputReserveTokens = r.OutputReserveTokens
	}
	return b
}

// newWiring resolves the bundle. Audit degradation is visible (WARN), never
// fatal — the audit trail is best-effort by contract (§4.7). The DB handle
// resolves the same way: offline when no DSN is configured, never fatal —
// conversion runs deterministic without live Oracle.
func newWiring(ctx context.Context, cfg *config.Config) *runWiring {
	w, err := newWiringChecked(ctx, cfg)
	if err != nil {
		telemetry.Log(ctx).Error("llm run configuration unavailable", "error", err)
		if w == nil {
			w = &runWiring{cfg: cfg, budget: runBudget(cfg.Run)}
		}
	}
	return w
}

// newWiringChecked is newWiring with the fail-loud replay/config error
// propagated to LLM-bound commands.
func newWiringChecked(ctx context.Context, cfg *config.Config) (*runWiring, error) {
	log := telemetry.Log(ctx)
	llmCfg, lerr := loadLLMRunConfig(cfg)
	if lerr != nil {
		return nil, lerr
	}
	w := &runWiring{
		cfg:    cfg,
		budget: runBudget(cfg.Run),
		llm:    llmCfg,
	}
	if h, err := resolveDBHandle(ctx, cfg); err != nil {
		log.Warn("database handle unavailable — continuing offline", "error", err)
	} else {
		w.db = h
		if h != nil && h.Enabled() {
			// The pool stays open for the run; call sites that need live
			// verification use their own resolveDBHandle. Closing here
			// would drop it — lifecycle belongs to the holder.
			_ = h
		}
	}
	rec, err := audit.New(auditDir, telemetry.RunIDFromContext(ctx))
	if err != nil {
		log.Warn("audit archive unavailable", "error", err)
		return w, nil
	}
	w.audit = rec
	return w, nil
}

// auditRecorder resolves the run's audit recorder with the standard degrade
// (WARN + nil) for call sites that carry no config — archive helpers.
func auditRecorder(ctx context.Context) *audit.Recorder {
	rec, err := audit.New(auditDir, telemetry.RunIDFromContext(ctx))
	if err != nil {
		telemetry.Log(ctx).Warn("audit archive unavailable", "error", err)
		return nil
	}
	return rec
}

// templateProvider resolves the run's template set (flag > config > embedded):
// a non-empty dir activates the file overlay, where <id>.tmpl files override
// the embedded templates and missing IDs keep the embedded defaults. The
// routing decision is logged once per run so staged output stays auditable.
func templateProvider(ctx context.Context, cfg *config.Config, flagDir string) (templates.Provider, error) {
	dir := flagDir
	if dir == "" {
		dir = cfg.Templates.Dir
	}
	prov, err := templates.Resolve(dir)
	if err != nil {
		return nil, err
	}
	if _, ok := prov.(*templates.FileProvider); ok {
		overridden := 0
		for _, info := range templates.List(prov) {
			if info.Overridden {
				overridden++
			}
		}
		telemetry.Log(ctx).Info("templates: override dir active",
			"dir", dir, "overridden", overridden, "known", len(templates.AllIDs))
	}
	return prov, nil
}
