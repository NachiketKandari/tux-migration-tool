package config

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/url"
	"strings"
	"time"
)

// Validate enforces the schema invariants: exactly one default profile,
// unique names, OpenAI-compatible endpoints with resolvable URLs, positive
// budgets, and known enum values. Errors name the offending field so a
// mis-edited yaml fails at load, never mid-run.
func (c *Config) Validate() error {
	if c.Run.Profile == "" {
		return fmt.Errorf("run.profile must not be empty")
	}
	for _, bad := range []struct {
		name string
		v    int
	}{
		{"run.maxContextTokens", c.Run.MaxContextTokens},
		{"run.maxPromptTokens", c.Run.MaxPromptTokens},
		{"run.maxOutputTokens", c.Run.MaxOutputTokens},
		{"run.charsPerToken", c.Run.CharsPerToken},
	} {
		if bad.v <= 0 {
			return fmt.Errorf("%s must be positive, got %d", bad.name, bad.v)
		}
	}
	if c.Run.MaxPromptTokens > c.Run.MaxContextTokens {
		return fmt.Errorf("run.maxPromptTokens (%d) exceeds the context window (%d)", c.Run.MaxPromptTokens, c.Run.MaxContextTokens)
	}
	switch c.Run.TokenPolicy {
	case "", "static":
		// The static policy ignores the dynamic knobs — a stray
		// modelContextTokens on a static run stays inert.
	case "dynamic":
		if c.Run.ModelContextTokens <= 0 {
			return fmt.Errorf("run.tokenPolicy \"dynamic\" requires run.modelContextTokens (the provider's context length)")
		}
		if c.Run.ModelMaxOutputTokens <= 0 {
			return fmt.Errorf("run.tokenPolicy \"dynamic\" requires run.modelMaxOutputTokens (the provider's per-request completion cap)")
		}
		if c.Run.ModelContextTokens < c.Run.ModelMaxOutputTokens {
			return fmt.Errorf("run.modelContextTokens (%d) is below run.modelMaxOutputTokens (%d)", c.Run.ModelContextTokens, c.Run.ModelMaxOutputTokens)
		}
		if c.Run.OutputReserveTokens < 0 {
			return fmt.Errorf("run.outputReserveTokens must not be negative, got %d", c.Run.OutputReserveTokens)
		}
	default:
		return fmt.Errorf("run.tokenPolicy %q: only \"static\" or \"dynamic\"", c.Run.TokenPolicy)
	}
	if math.IsNaN(c.Run.Temperature) || math.IsInf(c.Run.Temperature, 0) || c.Run.Temperature < 0 || c.Run.Temperature > 2 {
		return fmt.Errorf("run.temperature %v out of range [0,2]", c.Run.Temperature)
	}

	if len(c.Models) == 0 {
		return fmt.Errorf("models[] must not be empty")
	}
	seen := map[string]bool{}
	for i := range c.Models {
		m := &c.Models[i]
		if m.Name == "" {
			return fmt.Errorf("models[%d].name must not be empty", i)
		}
		if seen[m.Name] {
			return fmt.Errorf("duplicate model profile %q", m.Name)
		}
		seen[m.Name] = true
		if m.Provider != "openai-compatible" {
			return fmt.Errorf("models[%d].provider %q: only \"openai-compatible\" is supported (R1)", i, m.Provider)
		}
		if m.Model == "" {
			return fmt.Errorf("models[%d].model must not be empty", i)
		}
		u, err := url.Parse(m.APIBase)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("models[%d].apiBase %q is not a valid http(s) URL", i, m.APIBase)
		}
		if u.User != nil {
			return fmt.Errorf("models[%d].apiBase must not embed credentials; use apiKeyEnv instead", i)
		}
		// No apiKeyEnv/apiKey is a deliberate keyless endpoint; a *named*
		// env var that is unset with no literal fallback errors at
		// Model.APIKey() time so a typo'd name never silently goes keyless.
		if m.Options.Temperature != nil && (*m.Options.Temperature < 0 || *m.Options.Temperature > 2) {
			return fmt.Errorf("models[%d].requestOptions.temperature %v out of range [0,2]", i, *m.Options.Temperature)
		}
		if m.Options.MaxTokens < 0 {
			return fmt.Errorf("models[%d].requestOptions.maxTokens must not be negative", i)
		}
		if m.Options.Retries < 0 {
			return fmt.Errorf("models[%d].requestOptions.retries must not be negative", i)
		}
		if time.Duration(m.Options.Timeout) < 0 {
			return fmt.Errorf("models[%d].requestOptions.timeout must not be negative", i)
		}
		if err := ValidateRequestOptions(&m.Options, fmt.Sprintf("models[%d].requestOptions", i)); err != nil {
			return err
		}
	}

	// The default profile must route to an existing entry.
	if _, err := c.Route(""); err != nil {
		return fmt.Errorf("run.profile: %w", err)
	}

	switch c.Elision.Mode {
	case "safe", "off":
	default:
		return fmt.Errorf("elision.mode %q: only \"safe\" or \"off\"", c.Elision.Mode)
	}
	if c.Concurrency.Workers < 1 {
		return fmt.Errorf("concurrency.workers must be >= 1, got %d", c.Concurrency.Workers)
	}
	if c.Concurrency.LLMWorkers < 1 {
		return fmt.Errorf("concurrency.llmWorkers must be >= 1, got %d", c.Concurrency.LLMWorkers)
	}
	if c.Concurrency.LLMWorkers != 1 {
		return fmt.Errorf("concurrency.llmWorkers is reserved: bounded parallel LLM execution is not implemented yet; set it to 1 (sequential), got %d", c.Concurrency.LLMWorkers)
	}
	if err := ValidateLLMConfig(c.LLM); err != nil {
		return err
	}
	if c.ValidateCfg.MaxRetries < 0 {
		return fmt.Errorf("validate.maxRetries must not be negative, got %d", c.ValidateCfg.MaxRetries)
	}
	switch c.ValidateCfg.Compile {
	case "auto", "always", "never":
	default:
		return fmt.Errorf("validate.compile %q: only \"auto\", \"always\" or \"never\"", c.ValidateCfg.Compile)
	}
	if c.ValidateCfg.Compile == "always" && strings.TrimSpace(c.Paths.MainGo) == "" {
		return fmt.Errorf("validate.compile \"always\" requires paths.mainGo (the target module anchor)")
	}

	for _, p := range []struct{ name, v string }{
		{"paths.ledger", c.Paths.Ledger},
		{"paths.state", c.Paths.State},
		{"paths.staged", c.Paths.Staged},
	} {
		if strings.TrimSpace(p.v) == "" {
			return fmt.Errorf("%s must not be empty", p.name)
		}
	}

	// Buffer-role registry (PF-4.1): roles are a fixed vocabulary — a typo
	// must fail at load, never degrade silently mid-run.
	for name, role := range c.Buffers.Roles {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("buffers.roles: buffer name must not be empty")
		}
		if !BufferRoleNames[role] {
			return fmt.Errorf("buffers.roles[%q]: unknown role %q (want input, output, send or recv)", name, role)
		}
	}

	// batchpy conventions (PRD-2026-09-08 BP-7): enum fields are a fixed
	// vocabulary; the wrapper spellings must be present or the generated
	// module cannot compile.
	b := c.Batchpy
	for _, p := range []struct{ name, v string }{
		{"batchpy.wrapperModule", b.WrapperModule},
		{"batchpy.routerClass", b.RouterClass},
		{"batchpy.readMode", b.ReadMode},
		{"batchpy.writeMode", b.WriteMode},
		{"batchpy.entrypoint", b.Entrypoint},
	} {
		if strings.TrimSpace(p.v) == "" {
			return fmt.Errorf("%s must not be empty", p.name)
		}
	}
	switch b.Shape {
	case "auto", "repo":
	default:
		return fmt.Errorf("batchpy.shape %q: only \"auto\" or \"repo\"", b.Shape)
	}
	switch b.DMLLoop {
	case "batch", "rowbyrow":
	default:
		return fmt.Errorf("batchpy.dmlLoop %q: only \"batch\" or \"rowbyrow\"", b.DMLLoop)
	}
	if b.ChunkSize < 1 {
		return fmt.Errorf("batchpy.chunkSize must be >= 1, got %d", b.ChunkSize)
	}
	// database (optional live-Oracle access, internal/db): disabled by
	// default (no DSN), which is valid — the pipeline runs offline. Only
	// the pool knobs are validated; a missing DSN never fails the run.
	if c.Database.MaxOpenConns < 0 {
		return fmt.Errorf("database.maxOpenConns must not be negative, got %d", c.Database.MaxOpenConns)
	}
	if c.Database.MaxIdleConns < 0 {
		return fmt.Errorf("database.maxIdleConns must not be negative, got %d", c.Database.MaxIdleConns)
	}
	if time.Duration(c.Database.ConnMaxLifetime) < 0 {
		return fmt.Errorf("database.connMaxLifetime must not be negative")
	}
	if err := ValidateServer(c.Server); err != nil {
		return err
	}
	return nil
}

// ValidateServer enforces the server section's numeric/addr invariants. Token
// resolution and the loopback/token startup rule live in internal/server so a
// config file can load cleanly without requiring the named env var at load
// time (the stock loopback config has no token at all).
func ValidateServer(s ServerConfig) error {
	if strings.TrimSpace(s.Addr) == "" {
		return fmt.Errorf("server.addr must not be empty")
	}
	if _, _, err := net.SplitHostPort(strings.TrimSpace(s.Addr)); err != nil {
		return fmt.Errorf("server.addr %q must be host:port: %w", s.Addr, err)
	}
	for _, bad := range []struct {
		name string
		v    int64
	}{
		{"server.maxUploadBytes", s.MaxUploadBytes},
		{"server.maxFileBytes", s.MaxFileBytes},
		{"server.maxZipUncompressedBytes", s.MaxZipUncompressedBytes},
	} {
		if bad.v <= 0 {
			return fmt.Errorf("%s must be positive, got %d", bad.name, bad.v)
		}
	}
	for _, bad := range []struct {
		name string
		v    int
	}{
		{"server.maxFiles", s.MaxFiles},
		{"server.jobTimeoutSeconds", s.JobTimeoutSeconds},
		{"server.syncTimeoutSeconds", s.SyncTimeoutSeconds},
		{"server.maxConcurrent", s.MaxConcurrent},
		{"server.retentionMinutes", s.RetentionMinutes},
	} {
		if bad.v <= 0 {
			return fmt.Errorf("%s must be positive, got %d", bad.name, bad.v)
		}
	}
	return nil
}

// AllowedSeams is the fixed per-seam override vocabulary.
var AllowedSeams = map[string]bool{
	"naming":        true, // discover/ainames naming passes
	"controller":    true,
	"helper":        true,
	"stub":          true,
	"fn_stub_synth": true, // alias for stub
}

// ReasoningEfforts is the fixed reasoning effort vocabulary ("" = provider default).
var ReasoningEfforts = map[string]bool{
	"":       true,
	"low":    true,
	"medium": true,
	"high":   true,
	"xhigh":  true,
}

// ValidateRequestOptions checks the profile-level requestOptions plus its
// per-seam overrides and allowlisted extra map.
func ValidateRequestOptions(o *RequestOptions, path string) error {
	if o.Temperature != nil && (*o.Temperature < 0 || *o.Temperature > 2 || math.IsNaN(*o.Temperature)) {
		return fmt.Errorf("%s.temperature %v out of range [0,2]", path, *o.Temperature)
	}
	if o.TopP != nil && (math.IsNaN(*o.TopP) || math.IsInf(*o.TopP, 0)) {
		return fmt.Errorf("%s.topP must be finite", path)
	}
	if err := ValidateReasoningOptions(o.Reasoning, path+".reasoning"); err != nil {
		return err
	}
	if err := ValidateProviderOptions(o.Provider, path+".provider"); err != nil {
		return err
	}
	if err := ValidateExtra(o.Extra, path+".extra"); err != nil {
		return err
	}
	for seam, so := range o.Seams {
		if !AllowedSeams[seam] {
			return fmt.Errorf("%s.seams[%q]: unknown seam (allowed: naming, controller, helper, stub, fn_stub_synth)", path, seam)
		}
		sp := fmt.Sprintf("%s.seams[%q]", path, seam)
		if so.Temperature != nil && (*so.Temperature < 0 || *so.Temperature > 2 || math.IsNaN(*so.Temperature)) {
			return fmt.Errorf("%s.temperature %v out of range [0,2]", sp, *so.Temperature)
		}
		if so.MaxTokens < 0 {
			return fmt.Errorf("%s.maxTokens must not be negative", sp)
		}
		if so.TopP != nil && (math.IsNaN(*so.TopP) || math.IsInf(*so.TopP, 0)) {
			return fmt.Errorf("%s.topP must be finite", sp)
		}
		if err := ValidateReasoningOptions(so.Reasoning, sp+".reasoning"); err != nil {
			return err
		}
		if err := ValidateProviderOptions(so.Provider, sp+".provider"); err != nil {
			return err
		}
	}
	return nil
}

// ValidateReasoningOptions validates a reasoning options block.
func ValidateReasoningOptions(r *ReasoningOptions, path string) error {
	if r == nil {
		return nil
	}
	if !ReasoningEfforts[r.Effort] {
		return fmt.Errorf("%s.effort %q: only low, medium, high, xhigh (or empty) are allowed", path, r.Effort)
	}
	if r.MaxTokens < 0 {
		return fmt.Errorf("%s.maxTokens must not be negative, got %d", path, r.MaxTokens)
	}
	return nil
}

// ValidateProviderOptions validates provider routing preferences.
func ValidateProviderOptions(p *ProviderOptions, path string) error {
	if p == nil {
		return nil
	}
	for i, v := range p.Order {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("%s.order[%d] must not be empty", path, i)
		}
	}
	for i, v := range p.Quantizations {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("%s.quantizations[%d] must not be empty", path, i)
		}
	}
	return nil
}

// ValidateLLMConfig validates the top-level llm runtime section.
func ValidateLLMConfig(l LLMConfig) error {
	if l.MaxRunTokens < 0 {
		return fmt.Errorf("llm.maxRunTokens must not be negative, got %d", l.MaxRunTokens)
	}
	if l.MaxRunCostUSD < 0 || math.IsNaN(l.MaxRunCostUSD) || math.IsInf(l.MaxRunCostUSD, 0) {
		return fmt.Errorf("llm.maxRunCostUSD must be non-negative and finite, got %v", l.MaxRunCostUSD)
	}
	if time.Duration(l.AttemptTimeout) < 0 {
		return fmt.Errorf("llm.attemptTimeout must not be negative")
	}
	if l.ContinuationLimit < 0 {
		return fmt.Errorf("llm.continuationLimit must not be negative, got %d", l.ContinuationLimit)
	}
	if strings.ContainsRune(l.ReplayDir, '\x00') {
		return fmt.Errorf("llm.replayDir must not contain NUL")
	}
	return ValidateReasoningOptions(l.ReasoningFallback, "llm.reasoningFallback")
}

var forbiddenExtraSubstrings = []string{"key", "token", "secret", "auth", "password", "credential"}

// AllowedExtraKey reports whether an extra request field name passes the
// safety allowlist (no credential-shaped keys).
func AllowedExtraKey(k string) bool {
	if strings.TrimSpace(k) == "" || len(k) > 64 {
		return false
	}
	low := strings.ToLower(k)
	for _, bad := range forbiddenExtraSubstrings {
		if strings.Contains(low, bad) {
			return false
		}
	}
	return true
}

// ValidateExtra validates the allowlisted extra request map: safe keys only,
// scalar or simple JSON values (no nested maps), bounded size.
func ValidateExtra(extra map[string]any, path string) error {
	if len(extra) == 0 {
		return nil
	}
	if len(extra) > 32 {
		return fmt.Errorf("%s: too many keys (%d, max 32)", path, len(extra))
	}
	total := 0
	for k, v := range extra {
		if !AllowedExtraKey(k) {
			return fmt.Errorf("%s[%q]: key is not allowed (must be non-empty, <=64 chars, and must not contain key/token/secret/auth/password/credential)", path, k)
		}
		switch vv := v.(type) {
		case nil, bool, string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, json.Number:
			if s, ok := vv.(string); ok && len(s) > 2048 {
				return fmt.Errorf("%s[%q]: string value too large (%d bytes, max 2048)", path, k, len(s))
			}
		case []any:
			if len(vv) > 64 {
				return fmt.Errorf("%s[%q]: list too large (%d items, max 64)", path, k, len(vv))
			}
			for i, item := range vv {
				switch item.(type) {
				case nil, bool, string, int, int64, float64, json.Number:
				default:
					return fmt.Errorf("%s[%q][%d]: only scalar list items are allowed", path, k, i)
				}
			}
		case []string:
			if len(vv) > 64 {
				return fmt.Errorf("%s[%q]: list too large (%d items, max 64)", path, k, len(vv))
			}
		default:
			return fmt.Errorf("%s[%q]: unsupported value type %T (only scalars and simple scalar lists are allowed)", path, k, v)
		}
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("%s[%q]: value is not JSON-encodable: %w", path, k, err)
		}
		total += len(b)
	}
	if total > 4096 {
		return fmt.Errorf("%s: extra values too large (%d bytes, max 4096)", path, total)
	}
	return nil
}
