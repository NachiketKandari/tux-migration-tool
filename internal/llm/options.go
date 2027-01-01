package llm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"tux-migration-tool/internal/config"
)

// RequestOptionsMap normalizes a ChatRequest's generation options into the
// JSON-friendly map persisted in audit.Exchange.RequestOptions and hashed
// for replay keys. It never includes authentication material.
func RequestOptionsMap(req ChatRequest) map[string]any {
	m := map[string]any{
		"temperature": temperatureOf(req),
		"max_tokens":  req.MaxTokens,
		"stream":      req.Stream,
	}
	if req.TemperatureSet || req.TemperaturePtr != nil {
		m["temperature_set"] = true
	}
	if req.Model != "" {
		m["model"] = req.Model
	}
	if req.Profile != "" {
		m["profile"] = req.Profile
	}
	if req.Reasoning != nil {
		m["reasoning"] = reasoningMap(req.Reasoning)
	}
	if req.Provider != nil {
		m["provider"] = providerMap(req.Provider)
	}
	if req.Seed != nil {
		m["seed"] = *req.Seed
	}
	if req.TopP != nil {
		m["top_p"] = *req.TopP
	}
	if len(req.Extra) > 0 {
		extra := make(map[string]any, len(req.Extra))
		for k, v := range req.Extra {
			if config.AllowedExtraKey(k) {
				extra[k] = v
			}
		}
		if len(extra) > 0 {
			m["extra"] = extra
		}
	}
	return m
}

func temperatureOf(req ChatRequest) float64 {
	if req.TemperaturePtr != nil {
		return *req.TemperaturePtr
	}
	return req.Temperature
}

func reasoningMap(r *config.ReasoningOptions) map[string]any {
	m := map[string]any{}
	if r.Enabled != nil {
		m["enabled"] = *r.Enabled
	}
	if r.Effort != "" {
		m["effort"] = r.Effort
	}
	if r.MaxTokens > 0 {
		m["max_tokens"] = r.MaxTokens
	}
	if r.Exclude {
		m["exclude"] = true
	}
	return m
}

func providerMap(p *config.ProviderOptions) map[string]any {
	m := map[string]any{}
	if len(p.Order) > 0 {
		m["order"] = append([]string(nil), p.Order...)
	}
	if p.AllowFallbacks != nil {
		m["allow_fallbacks"] = *p.AllowFallbacks
	}
	if p.RequireParameters {
		m["require_parameters"] = true
	}
	if len(p.Quantizations) > 0 {
		m["quantizations"] = append([]string(nil), p.Quantizations...)
	}
	return m
}

// HashPrompt returns the SHA-256 hex digest of an archived prompt string.
func HashPrompt(archived string) string {
	sum := sha256.Sum256([]byte(archived))
	return hex.EncodeToString(sum[:])
}

// HashMessages returns the canonical SHA-256 hex digest of the full chat
// transcript (system + user + retry/repair/continuation turns). Replay keys
// hash the transcript rather than only the base archived prompt so retry
// attempts (which add feedback/repair messages) never collide.
func HashMessages(messages []Message) string {
	b, err := json.Marshal(messages)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// HashOptions returns the canonical SHA-256 hex digest of an options map
// (encoding/json sorts map keys, giving a stable digest).
func HashOptions(opts map[string]any) string {
	b, err := json.Marshal(opts)
	if err != nil {
		// Maps built by RequestOptionsMap are always JSON-encodable.
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
