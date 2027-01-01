package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func writeCfg(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), ".tuxconv.yaml")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func baseYAML(extra string) string {
	return `run:
  profile: synthetic-profile
  maxOutputTokens: 4096
  charsPerToken: 4
  maxPromptTokens: 1000
  maxContextTokens: 8000
  temperature: 0.2
models:
  - name: synthetic-profile
    provider: openai-compatible
    model: synthetic/model
    apiBase: https://example.test/v1
    apiKeyEnv: SYNTHETIC_API_KEY
    requestOptions:
      temperature: 0.1
      maxTokens: 2048
      retries: 2
` + extra
}

func TestLoadBackwardCompatibleDefaultsLLM(t *testing.T) {
	p := writeCfg(t, baseYAML("concurrency:\n  workers: 1\n"))
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Concurrency.LLMWorkers != 1 {
		t.Fatalf("llmWorkers default = %d, want 1", cfg.Concurrency.LLMWorkers)
	}
	lim := cfg.RunLimits()
	if !lim.ReplayStrict {
		t.Fatalf("replay strict should default true")
	}
	temp, maxTok, stream, timeout, retries := cfg.Merged(&cfg.Models[0])
	if temp != 0.1 || maxTok != 2048 || stream || timeout != 120*time.Second || retries != 2 {
		t.Fatalf("Merged changed: %v %d %v %v %d", temp, maxTok, stream, timeout, retries)
	}
}

func TestLoadExtendedLLMAndOptions(t *testing.T) {
	extra := `      reasoning:
        enabled: true
        effort: high
        maxTokens: 1024
        exclude: true
      provider:
        order: [synthetic-a]
        allowFallbacks: false
        requireParameters: true
        quantizations: [fp8]
      seed: 7
      topP: 0.9
      extra:
        safe_flag: true
        mode: fast
      seams:
        controller:
          temperature: 0
          maxTokens: 1500
          reasoning:
            enabled: false
            effort: low
          seed: 3
          topP: 0.5
        fn_stub_synth:
          maxTokens: 777
llm:
  maxRunTokens: 50000
  maxRunCostUSD: 2.5
  attemptTimeout: 45s
  replayDir: conversion_logs/replay
  replayStrict: false
  continuationLimit: 2
  reasoningFallback:
    enabled: true
    effort: low
concurrency:
  workers: 2
  llmWorkers: 1
`
	// Insert extra requestOptions at the right indentation by replacing the
	// previous requestOptions block wholesale.
	y := `run:
  profile: synthetic-profile
  maxOutputTokens: 4096
  charsPerToken: 4
  maxPromptTokens: 1000
  maxContextTokens: 8000
  temperature: 0.2
models:
  - name: synthetic-profile
    provider: openai-compatible
    model: synthetic/model
    apiBase: https://example.test/v1
    apiKeyEnv: SYNTHETIC_API_KEY
    requestOptions:
      temperature: 0.1
      maxTokens: 2048
      retries: 2
` + extra
	cfg, err := Load(writeCfg(t, y))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	m := &cfg.Models[0]
	o := m.Options
	if o.Reasoning == nil || o.Reasoning.Enabled == nil || !*o.Reasoning.Enabled || o.Reasoning.Effort != "high" || o.Reasoning.MaxTokens != 1024 || !o.Reasoning.Exclude {
		t.Fatalf("reasoning not decoded: %+v", o.Reasoning)
	}
	if o.Provider == nil || len(o.Provider.Order) != 1 || o.Provider.AllowFallbacks == nil || *o.Provider.AllowFallbacks || !o.Provider.RequireParameters || len(o.Provider.Quantizations) != 1 {
		t.Fatalf("provider not decoded: %+v", o.Provider)
	}
	if o.Seed == nil || *o.Seed != 7 || o.TopP == nil || *o.TopP != 0.9 {
		t.Fatalf("seed/topP: %v %v", o.Seed, o.TopP)
	}
	if o.Extra["safe_flag"] != true || o.Extra["mode"] != "fast" {
		t.Fatalf("extra: %+v", o.Extra)
	}
	if cfg.Concurrency.LLMWorkers != 1 || cfg.LLM.MaxRunTokens != 50000 || cfg.LLM.ContinuationLimit != 2 {
		t.Fatalf("llm/concurrency: %+v %+v", cfg.LLM, cfg.Concurrency)
	}
	lim := cfg.RunLimits()
	if lim.ReplayStrict || lim.MaxRunTokens != 50000 || lim.MaxRunCostUSD != 2.5 || lim.AttemptTimeout != 45*time.Second || lim.ReplayDir != "conversion_logs/replay" || lim.ContinuationLimit != 2 {
		t.Fatalf("RunLimits: %+v", lim)
	}
	if lim.ReasoningFallback == nil || lim.ReasoningFallback.Effort != "low" {
		t.Fatalf("fallback: %+v", lim.ReasoningFallback)
	}

	// Base resolution.
	r := cfg.ResolvedOptions(m, "")
	if r.Temperature == nil || *r.Temperature != 0.1 || r.MaxTokens != 2048 || r.Retries != 2 || r.Timeout != 120*time.Second {
		t.Fatalf("base resolve: %+v", r)
	}
	if r.Reasoning == nil || r.Provider == nil || r.Seed == nil || *r.Seed != 7 || r.TopP == nil {
		t.Fatalf("base extended options missing: %+v", r)
	}
	// Seam override: temperature 0 must stay non-nil pointer and 0.
	rc := cfg.ResolvedOptions(m, "controller")
	if rc.Temperature == nil || *rc.Temperature != 0 {
		t.Fatalf("controller temp = %v, want ptr to 0", rc.Temperature)
	}
	if rc.MaxTokens != 1500 || rc.Seed == nil || *rc.Seed != 3 || rc.TopP == nil || *rc.TopP != 0.5 {
		t.Fatalf("controller overrides: %+v", rc)
	}
	if rc.Reasoning == nil || rc.Reasoning.Enabled == nil || *rc.Reasoning.Enabled || rc.Reasoning.Effort != "low" {
		t.Fatalf("controller reasoning: %+v", rc.Reasoning)
	}
	// Alias lookup: seam stub picks fn_stub_synth override.
	rs := cfg.ResolvedOptions(m, "stub")
	if rs.MaxTokens != 777 {
		t.Fatalf("stub alias maxTokens = %d, want 777", rs.MaxTokens)
	}
	// EffectiveOptions wrapper.
	tp, mt, _, _, _, _, _, _, _, _ := cfg.EffectiveOptions(m, "controller")
	if tp == nil || *tp != 0 || mt != 1500 {
		t.Fatalf("EffectiveOptions: %v %d", tp, mt)
	}
	// Extra cloning: mutating resolved map does not mutate config.
	if r.Extra == nil {
		t.Fatal("extra nil")
	}
	r.Extra["mode"] = "mutated"
	if m.Options.Extra["mode"] != "fast" {
		t.Fatal("ResolvedOptions leaked mutable extra map")
	}
}

func TestValidateRejectsInvalidNewFields(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{"unknown key strict", baseYAML("unknownTop: 1\n"), "field unknownTop not found"},
		{"bad effort", baseYAML("      reasoning:\n        effort: extreme\n"), "effort"},
		{"negative reasoning maxTokens", baseYAML("      reasoning:\n        maxTokens: -1\n"), "maxTokens"},
		{"empty provider order", baseYAML("      provider:\n        order: [\"\"]\n"), "order[0]"},
		{"empty quantization", baseYAML("      provider:\n        quantizations: [\"\"]\n"), "quantizations[0]"},
		{"negative seed ok but negative maxTokens", baseYAML("      seams:\n        controller:\n          maxTokens: -5\n"), "maxTokens"},
		{"bad seam key", baseYAML("      seams:\n        weird:\n          maxTokens: 10\n"), "unknown seam"},
		{"reserved discover seam rejected", baseYAML("      seams:\n        discover:\n          maxTokens: 10\n"), "unknown seam"},
		{"reserved test seam rejected", baseYAML("      seams:\n        test:\n          maxTokens: 10\n"), "unknown seam"},
		{"forbidden extra key", baseYAML("      extra:\n        api_key: abc\n"), "not allowed"},
		{"forbidden extra token substring", baseYAML("      extra:\n        maxTokens: 5\n"), "not allowed"},
		{"nested map extra", baseYAML("      extra:\n        nested:\n          a: 1\n"), "unsupported value type"},
		{"large extra string", baseYAML("      extra:\n        blob: \"" + strings.Repeat("a", 2100) + "\"\n"), "too large"},
		{"negative llm max tokens", baseYAML("llm:\n  maxRunTokens: -1\n"), "maxRunTokens"},
		{"negative llm cost", baseYAML("llm:\n  maxRunCostUSD: -0.1\n"), "maxRunCostUSD"},
		{"negative attempt timeout", baseYAML("llm:\n  attemptTimeout: -1s\n"), "attemptTimeout"},
		{"negative continuation", baseYAML("llm:\n  continuationLimit: -1\n"), "continuationLimit"},
		{"replayDir NUL", baseYAML("llm:\n  replayDir: \"a\\x00b\"\n"), "NUL"},
		{"llmWorkers zero", baseYAML("concurrency:\n  workers: 1\n  llmWorkers: 0\n"), "llmWorkers"},
		{"llmWorkers reserved >1", baseYAML("concurrency:\n  workers: 1\n  llmWorkers: 2\n"), "reserved"},
		{"negative request timeout", strings.Replace(baseYAML(""), "      retries: 2", "      retries: 2\n      timeout: -1s", 1), "timeout must not be negative"},
		{"NaN run temperature", strings.Replace(baseYAML(""), "  temperature: 0.2", "  temperature: .nan", 1), "run.temperature"},
		{"seam temperature out of range", baseYAML("      seams:\n        controller:\n          temperature: 3\n"), "out of range"},
		{"zero temperature valid but top negative seam max", baseYAML("      seams:\n        controller:\n          topP: 0.5\n          maxTokens: -1\n"), "maxTokens"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeCfg(t, tc.yaml))
			if err == nil {
				t.Fatalf("expected error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}

func TestZeroTemperatureAllowed(t *testing.T) {
	y := `run:
  profile: p
  maxOutputTokens: 100
  charsPerToken: 4
  maxPromptTokens: 100
  maxContextTokens: 1000
models:
  - name: p
    provider: openai-compatible
    model: m
    apiBase: https://example.test/v1
    requestOptions:
      temperature: 0
      seams:
        naming:
          temperature: 0
concurrency:
  workers: 1
  llmWorkers: 1
`
	cfg, err := Load(writeCfg(t, y))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	r := cfg.ResolvedOptions(&cfg.Models[0], "naming")
	if r.Temperature == nil || *r.Temperature != 0 {
		t.Fatalf("temperature = %v, want ptr 0", r.Temperature)
	}
}

func TestDefaultValid(t *testing.T) {
	cfg := Default()
	if cfg.Concurrency.LLMWorkers != 1 {
		t.Fatalf("default llmWorkers = %d", cfg.Concurrency.LLMWorkers)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Default().Validate: %v", err)
	}
}

func TestExampleMatchesDefaults(t *testing.T) {
	p := filepath.Join("..", "..", "configs", ".tuxconv.example.yaml")
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load(example): %v", err)
	}
	def := Default()
	if !reflect.DeepEqual(cfg, def) {
		t.Fatalf("configs/.tuxconv.example.yaml drifted from Default()\nexample=%#v\ndefault=%#v", cfg, def)
	}
}

func TestSeamMaxTokensResolvedSeparately(t *testing.T) {
	y := baseYAML("      seams:\n        controller:\n          maxTokens: 1500\n")
	cfg, err := Load(writeCfg(t, y))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	m := &cfg.Models[0]
	base := cfg.ResolvedOptions(m, "")
	if base.MaxTokens != 2048 || base.SeamMaxTokens != 0 {
		t.Fatalf("base max tokens: %+v", base)
	}
	r := cfg.ResolvedOptions(m, "controller")
	if r.MaxTokens != 1500 || r.SeamMaxTokens != 1500 {
		t.Fatalf("controller seam max tokens: %+v", r)
	}
}
