// Package llm is the OpenAI-compatible generation client (PRD Phase 1, R1):
// chat completions with SSE streaming, bounded retries, token accounting,
// and run-id-correlated logging. The Client interface is the pipeline seam —
// on-prem vLLM and the OpenRouter dev profile are the same wire protocol; the
// httptest fake (fake.go) stands in for CI.
package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tux-migration-tool/internal/config"
	"tux-migration-tool/internal/telemetry"
)

// Message is one chat message.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ChatRequest is a completion request. The endpoint's defaults are filled by
// the caller (config.Merged / config.ResolveOptions); MaxTokens 0 means
// endpoint default. Temperature is legacy float64: explicit zero needs
// TemperatureSet=true or TemperaturePtr (so temp=0 is distinguishable from
// "inherit endpoint default").
type ChatRequest struct {
	Model          string
	Profile        string // resolved profile name (provenance/replay metadata; not sent)
	Messages       []Message
	Temperature    float64
	TemperatureSet bool
	TemperaturePtr *float64
	MaxTokens      int
	Stream         bool
	Reasoning      *config.ReasoningOptions
	Provider       *config.ProviderOptions
	Seed           *int
	TopP           *float64
	Extra          map[string]any
}

// Usage is the token accounting for one call. Estimated marks a derived
// count (chars/4) for endpoints that do not report usage.
type Usage struct {
	PromptTokens        int     `json:"prompt_tokens"`
	CompletionTokens    int     `json:"completion_tokens"`
	TotalTokens         int     `json:"total_tokens"`
	Estimated           bool    `json:"estimated,omitempty"`
	ReasoningTokens     int     `json:"reasoning_tokens,omitempty"`
	CostUSD             float64 `json:"cost_usd,omitempty"`
	CostReported        bool    `json:"cost_reported,omitempty"`
	Provider            string  `json:"provider,omitempty"`
	ProviderReported    bool    `json:"provider_reported,omitempty"`
	ServedModel         string  `json:"served_model,omitempty"`
	ServedModelReported bool    `json:"served_model_reported,omitempty"`
}

// Response is the assembled completion.
type Response struct {
	ID                   string
	Content              string
	Reasoning            string
	FinishReason         string
	Usage                Usage
	Provider             string
	ProviderReported     bool
	Model                string
	ModelReported        bool
	HTTPStatus           int
	CostUSD              float64
	CostReported         bool
	RawResponse          string
	RawResponseTruncated bool
	Elapsed              time.Duration
}

// Client is the LLM seam consumed by the pipeline. Stream invokes onDelta
// per token delta and returns the assembled Response.
type Client interface {
	Chat(ctx context.Context, req ChatRequest) (Response, error)
	Stream(ctx context.Context, req ChatRequest, onDelta func(string) error) (Response, error)
}

// Endpoint is the resolved connection parameters for one model profile.
type Endpoint struct {
	ProfileName    string
	Model          string
	APIBase        string
	APIKey         string // empty = keyless endpoint; never logged
	Temperature    float64
	MaxTokens      int
	Stream         bool
	Timeout        time.Duration
	Retries        int
	Reasoning      *config.ReasoningOptions
	Provider       *config.ProviderOptions
	Seed           *int
	TopP           *float64
	Extra          map[string]any
	AttemptTimeout time.Duration
}

// HTTPError is a typed non-2xx response carrying the status code and any
// bounded Retry-After hint (never the API key).
type HTTPError struct {
	StatusCode    int
	Status        string
	Body          string
	RetryAfter    time.Duration
	HasRetryAfter bool
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("llm: endpoint returned %s: %s", e.Status, e.Body)
}

// RetryAfterOf extracts a bounded Retry-After hint from an error when present.
func RetryAfterOf(err error) (time.Duration, bool) {
	var he *HTTPError
	if errors.As(err, &he) && he.HasRetryAfter {
		return he.RetryAfter, true
	}
	return 0, false
}

// HTTPStatusOf extracts an HTTP status code from an error when present.
func HTTPStatusOf(err error) int {
	var he *HTTPError
	if errors.As(err, &he) {
		return he.StatusCode
	}
	return 0
}

var retryBaseDelay = 500 * time.Millisecond

const (
	maxBodyBytes     = 4 << 20 // 4 MiB response body cap
	maxRawResponse   = 64 << 10
	maxHTTPErrorBody = 2 << 10
	maxRetryAfter    = 30 * time.Second
)

var errBodyTooLarge = errors.New("llm: response body exceeds 4MiB limit")

type openaiClient struct {
	endpoint Endpoint
	http     *http.Client
}

// New builds the OpenAI-compatible client for one endpoint.
func New(endpoint Endpoint) Client {
	c := &openaiClient{endpoint: endpoint}
	if endpoint.Timeout > 0 {
		c.http = &http.Client{Timeout: endpoint.Timeout}
	} else {
		c.http = &http.Client{}
	}
	return c
}

// EndpointInfo exposes the resolved endpoint defaults to the seam runner so
// replay keys/audit provenance can include the effective model, profile,
// max_tokens and temperature even when callers omit per-request fields.
func (c *openaiClient) EndpointInfo() Endpoint { return c.endpoint }

type cancelReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelReadCloser) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// Chat performs a non-streaming completion.
func (c *openaiClient) Chat(ctx context.Context, req ChatRequest) (Response, error) {
	start := time.Now()
	req.Stream = false
	payload := c.payload(req)
	body, err := json.Marshal(payload)
	if err != nil {
		return Response{}, err
	}
	raw, err := c.doWithRetries(ctx, body)
	if err != nil {
		return Response{}, err
	}
	defer raw.Body.Close()

	data, truncated, err := readBounded(raw.Body, maxBodyBytes)
	if err != nil {
		return Response{HTTPStatus: raw.StatusCode, Elapsed: time.Since(start)}, err
	}
	rawStr, rawTrunc := boundedString(string(data), maxRawResponse)
	rawStr = c.redact(rawStr)
	if truncated {
		rawTrunc = true
	}
	var wire wireResponse
	if err := json.Unmarshal(data, &wire); err != nil {
		return Response{HTTPStatus: raw.StatusCode, Elapsed: time.Since(start)},
			fmt.Errorf("llm: decode response: %w", err)
	}
	if len(wire.Choices) == 0 {
		return Response{HTTPStatus: raw.StatusCode, Elapsed: time.Since(start)},
			fmt.Errorf("llm: response carried no choices")
	}
	resp := Response{
		ID:                   wire.ID,
		Content:              wire.Choices[0].Message.Content,
		Reasoning:            firstNonEmpty(wire.Choices[0].Message.Reasoning, wire.Choices[0].Message.ReasoningContent),
		FinishReason:         wire.Choices[0].FinishReason,
		HTTPStatus:           raw.StatusCode,
		RawResponse:          rawStr,
		RawResponseTruncated: rawTrunc,
		Elapsed:              time.Since(start),
	}
	resp.ProviderReported = strings.TrimSpace(wire.Provider) != ""
	resp.Provider = firstNonEmpty(wire.Provider, c.endpoint.ProfileName)
	resp.ModelReported = strings.TrimSpace(wire.Model) != ""
	resp.Model = firstNonEmpty(wire.Model, requestedModel(req, c.endpoint.Model))
	resp.Usage = usageOf(wire.Usage, req, resp.Content, resp.Provider, resp.ProviderReported, resp.Model, resp.ModelReported)
	if resp.Usage.CostUSD > 0 {
		resp.CostUSD = resp.Usage.CostUSD
	}
	resp.CostReported = resp.Usage.CostReported
	c.logCall(ctx, req, resp)
	return resp, nil
}

// Stream performs an SSE completion, invoking onDelta per content token.
func (c *openaiClient) Stream(ctx context.Context, req ChatRequest, onDelta func(string) error) (Response, error) {
	start := time.Now()
	req.Stream = true
	payload := c.payload(req)
	body, err := json.Marshal(payload)
	if err != nil {
		return Response{}, err
	}
	raw, err := c.doWithRetries(ctx, body)
	if err != nil {
		return Response{}, err
	}
	defer raw.Body.Close()

	var resp Response
	resp.HTTPStatus = raw.StatusCode
	lr := &limitingReader{r: raw.Body, max: maxBodyBytes}
	scanner := bufio.NewScanner(lr)
	scanner.Buffer(make([]byte, 0, 64*1024), maxBodyBytes)
	var rawBuf strings.Builder
	for scanner.Scan() {
		line := scanner.Text()
		if rawBuf.Len() < maxRawResponse {
			remain := maxRawResponse - rawBuf.Len()
			chunk := line + "\n"
			if len(chunk) > remain {
				rawBuf.WriteString(chunk[:remain])
				resp.RawResponseTruncated = true
			} else {
				rawBuf.WriteString(chunk)
			}
		} else {
			resp.RawResponseTruncated = true
		}
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if strings.TrimSpace(data) == "[DONE]" {
			break
		}
		var chunk wireStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return Response{HTTPStatus: raw.StatusCode, Elapsed: time.Since(start)},
				fmt.Errorf("llm: decode stream chunk: %w", err)
		}
		if chunk.ID != "" {
			resp.ID = chunk.ID
		}
		if chunk.Provider != "" {
			resp.Provider = chunk.Provider
			resp.ProviderReported = true
		}
		if chunk.Model != "" {
			resp.Model = chunk.Model
			resp.ModelReported = true
		}
		if chunk.Usage != nil && (chunk.Usage.PromptTokens+chunk.Usage.CompletionTokens+chunk.Usage.TotalTokens > 0 || chunk.Usage.ReasoningTokens() > 0 || chunk.Usage.Cost() > 0) {
			u := usageOf(chunk.Usage, req, resp.Content, firstNonEmpty(resp.Provider, c.endpoint.ProfileName), resp.ProviderReported, resp.Model, resp.ModelReported)
			u.ReasoningTokens = maxInt(u.ReasoningTokens, chunk.Usage.ReasoningTokens())
			resp.Usage = u
			if u.CostUSD > 0 {
				resp.CostUSD = u.CostUSD
			}
			resp.CostReported = u.CostReported
		}
		for _, ch := range chunk.Choices {
			if s, ok := ch.FinishReason.(string); ok && s != "" {
				resp.FinishReason = s
			}
			deltaReasoning := firstNonEmpty(ch.Delta.Reasoning, ch.Delta.ReasoningContent)
			if deltaReasoning != "" {
				resp.Reasoning += deltaReasoning
			}
			if ch.Delta.Content == "" {
				continue
			}
			resp.Content += ch.Delta.Content
			if onDelta != nil {
				if err := onDelta(ch.Delta.Content); err != nil {
					return Response{HTTPStatus: raw.StatusCode, Elapsed: time.Since(start)}, err
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, errBodyTooLarge) {
			return Response{HTTPStatus: raw.StatusCode, Elapsed: time.Since(start)}, err
		}
		return Response{HTTPStatus: raw.StatusCode, Elapsed: time.Since(start)},
			fmt.Errorf("llm: stream read: %w", err)
	}
	if resp.Usage.TotalTokens == 0 && resp.Usage.PromptTokens == 0 && resp.Usage.CompletionTokens == 0 && resp.Usage.ReasoningTokens == 0 && resp.Usage.CostUSD == 0 && !resp.Usage.CostReported {
		resp.Usage = estimateUsage(req, resp.Content)
	}
	if resp.Provider == "" {
		resp.Provider = c.endpoint.ProfileName
	}
	if resp.Model == "" {
		resp.Model = requestedModel(req, c.endpoint.Model)
	}
	resp.Usage.Provider = resp.Provider
	resp.Usage.ProviderReported = resp.ProviderReported
	resp.Usage.ServedModel = resp.Model
	resp.Usage.ServedModelReported = resp.ModelReported
	resp.RawResponse = c.redact(rawBuf.String())
	resp.Elapsed = time.Since(start)
	c.logCall(ctx, req, resp)
	return resp, nil
}

type wireMessage struct {
	Role             string `json:"role"`
	Content          string `json:"content"`
	Reasoning        string `json:"reasoning"`
	ReasoningContent string `json:"reasoning_content"`
}

type wireResponse struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Choices  []struct {
		Message      wireMessage `json:"message"`
		FinishReason string      `json:"finish_reason"`
	} `json:"choices"`
	Usage *wireUsage `json:"usage"`
}

type wireStreamChunk struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Choices  []struct {
		Delta struct {
			Content          string `json:"content"`
			Reasoning        string `json:"reasoning"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"delta"`
		FinishReason any `json:"finish_reason"`
	} `json:"choices"`
	Usage *wireUsage `json:"usage"`
}

type flexFloat struct {
	Set   bool
	Value float64
}

func (f *flexFloat) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		return nil
	}
	if len(s) >= 2 && s[0] == '"' {
		var str string
		if err := json.Unmarshal(b, &str); err != nil {
			return err
		}
		str = strings.TrimSpace(str)
		if str == "" {
			return nil
		}
		v, err := strconv.ParseFloat(str, 64)
		if err != nil {
			return nil // tolerate non-numeric provider strings
		}
		f.Set, f.Value = true, v
		return nil
	}
	var v float64
	if err := json.Unmarshal(b, &v); err != nil {
		return nil
	}
	f.Set, f.Value = true, v
	return nil
}

type wireUsage struct {
	PromptTokens            int  `json:"prompt_tokens"`
	CompletionTokens        int  `json:"completion_tokens"`
	TotalTokens             int  `json:"total_tokens"`
	ReasoningTokensField    *int `json:"reasoning_tokens"`
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
	CostVal      flexFloat `json:"cost"`
	TotalCostVal flexFloat `json:"total_cost"`
}

func (w *wireUsage) ReasoningTokens() int {
	if w == nil {
		return 0
	}
	if w.CompletionTokensDetails != nil && w.CompletionTokensDetails.ReasoningTokens > 0 {
		return w.CompletionTokensDetails.ReasoningTokens
	}
	if w.ReasoningTokensField != nil {
		return *w.ReasoningTokensField
	}
	return 0
}

func (w *wireUsage) Cost() float64 {
	if w == nil {
		return 0
	}
	if w.CostVal.Set && w.CostVal.Value > 0 {
		return w.CostVal.Value
	}
	if w.TotalCostVal.Set && w.TotalCostVal.Value > 0 {
		return w.TotalCostVal.Value
	}
	return 0
}

// CostReported reports whether the provider included a cost field at all
// (even an explicit zero), distinguishing reported-zero from absent.
func (w *wireUsage) CostReported() bool {
	if w == nil {
		return false
	}
	return w.CostVal.Set || w.TotalCostVal.Set
}

func (c *openaiClient) payload(req ChatRequest) map[string]any {
	model := requestedModel(req, c.endpoint.Model)
	temperature := c.endpoint.Temperature
	switch {
	case req.TemperaturePtr != nil:
		temperature = *req.TemperaturePtr
	case req.TemperatureSet || req.Temperature != 0:
		temperature = req.Temperature
	}
	maxTokens := req.MaxTokens
	if maxTokens == 0 {
		maxTokens = c.endpoint.MaxTokens
	}
	reasoning := req.Reasoning
	if reasoning == nil {
		reasoning = c.endpoint.Reasoning
	}
	provider := req.Provider
	if provider == nil {
		provider = c.endpoint.Provider
	}
	seed := req.Seed
	if seed == nil {
		seed = c.endpoint.Seed
	}
	topP := req.TopP
	if topP == nil {
		topP = c.endpoint.TopP
	}
	extra := req.Extra
	if len(extra) == 0 {
		extra = c.endpoint.Extra
	}
	p := map[string]any{
		"model":       model,
		"messages":    req.Messages,
		"temperature": temperature,
		"max_tokens":  maxTokens,
		"stream":      req.Stream,
	}
	if req.Stream {
		p["stream_options"] = map[string]any{"include_usage": true}
	}
	for k, v := range extra {
		if config.AllowedExtraKey(k) {
			p[k] = v
		}
	}
	if reasoning != nil {
		p["reasoning"] = wireReasoning(reasoning)
	}
	if provider != nil {
		p["provider"] = wireProvider(provider)
	}
	if seed != nil {
		p["seed"] = *seed
	}
	if topP != nil {
		p["top_p"] = *topP
	}
	// Standard fields always win over extra collisions.
	p["model"] = model
	p["messages"] = req.Messages
	p["temperature"] = temperature
	if maxTokens > 0 {
		p["max_tokens"] = maxTokens
	} else {
		delete(p, "max_tokens")
	}
	p["stream"] = req.Stream
	return p
}

func wireReasoning(r *config.ReasoningOptions) map[string]any {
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

func wireProvider(p *config.ProviderOptions) map[string]any {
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

func requestedModel(req ChatRequest, endpointModel string) string {
	if req.Model != "" {
		return req.Model
	}
	return endpointModel
}

// doWithRetries posts the payload, retrying transport errors and transient
// statuses with exponential backoff (bounded by the endpoint's retries).
// Retry-After headers (seconds or HTTP date) override the backoff, bounded.
func (c *openaiClient) doWithRetries(ctx context.Context, body []byte) (*http.Response, error) {
	attempts := c.endpoint.Retries + 1
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			delay := retryBaseDelay * time.Duration(1<<uint(min(attempt-1, 4)))
			if ra, ok := RetryAfterOf(lastErr); ok && ra >= 0 {
				if ra > maxRetryAfter {
					ra = maxRetryAfter
				}
				delay = ra
			}
			if delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				case <-timer.C:
				}
			}
		}
		resp, retryable, err := c.post(ctx, body)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if !retryable {
			return nil, err
		}
	}
	return nil, lastErr
}

func (c *openaiClient) post(ctx context.Context, body []byte) (*http.Response, bool, error) {
	url := strings.TrimRight(c.endpoint.APIBase, "/") + "/chat/completions"
	postCtx := ctx
	var cancel context.CancelFunc
	if c.endpoint.AttemptTimeout > 0 {
		postCtx, cancel = context.WithTimeout(ctx, c.endpoint.AttemptTimeout)
	}
	req, err := http.NewRequestWithContext(postCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		if cancel != nil {
			cancel()
		}
		return nil, false, fmt.Errorf("llm: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.endpoint.APIKey != "" {
		// Office / OpenRouter OpenAI-compatible endpoints authenticate with
		// Authorization: Bearer only (no legacy api-key header).
		req.Header.Set("Authorization", "Bearer "+c.endpoint.APIKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if cancel != nil {
			cancel()
		}
		return nil, true, fmt.Errorf("llm: call %s: %w", url, err)
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		if cancel != nil {
			defer cancel()
		}
		snippet, _, _ := readBounded(resp.Body, maxHTTPErrorBody)
		bodyStr := c.redact(strings.TrimSpace(string(snippet)))
		he := &HTTPError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       bodyStr,
		}
		if ra, ok := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()); ok {
			he.RetryAfter = ra
			he.HasRetryAfter = true
		}
		retryable := resp.StatusCode == http.StatusTooManyRequests ||
			resp.StatusCode == http.StatusInternalServerError ||
			resp.StatusCode == http.StatusBadGateway ||
			resp.StatusCode == http.StatusServiceUnavailable ||
			resp.StatusCode == http.StatusGatewayTimeout
		return nil, retryable, he
	}
	if cancel != nil {
		resp.Body = &cancelReadCloser{ReadCloser: resp.Body, cancel: cancel}
	}
	return resp, false, nil
}

func parseRetryAfter(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.ParseFloat(v, 64); err == nil {
		if secs < 0 {
			secs = 0
		}
		d := time.Duration(secs * float64(time.Second))
		if d > maxRetryAfter {
			d = maxRetryAfter
		}
		return d, true
	}
	if t, err := http.ParseTime(v); err == nil {
		d := t.Sub(now)
		if d < 0 {
			d = 0
		}
		if d > maxRetryAfter {
			d = maxRetryAfter
		}
		return d, true
	}
	return 0, false
}

func usageOf(w *wireUsage, req ChatRequest, content, provider string, providerReported bool, servedModel string, servedModelReported bool) Usage {
	if w == nil || (w.TotalTokens == 0 && w.PromptTokens == 0 && w.CompletionTokens == 0 && w.ReasoningTokens() == 0 && w.Cost() == 0 && !w.CostReported()) {
		u := estimateUsage(req, content)
		u.Provider = provider
		u.ProviderReported = providerReported
		u.ServedModel = servedModel
		u.ServedModelReported = servedModelReported
		return u
	}
	u := Usage{
		PromptTokens:        w.PromptTokens,
		CompletionTokens:    w.CompletionTokens,
		TotalTokens:         w.TotalTokens,
		ReasoningTokens:     w.ReasoningTokens(),
		CostUSD:             w.Cost(),
		CostReported:        w.CostReported() || w.Cost() > 0,
		Provider:            provider,
		ProviderReported:    providerReported,
		ServedModel:         servedModel,
		ServedModelReported: servedModelReported,
	}
	if u.TotalTokens == 0 {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	return u
}

func estimateUsage(req ChatRequest, content string) Usage {
	promptChars := 0
	for _, m := range req.Messages {
		promptChars += len(m.Content)
	}
	u := Usage{PromptTokens: promptChars / 4, CompletionTokens: len(content) / 4, Estimated: true}
	u.TotalTokens = u.PromptTokens + u.CompletionTokens
	return u
}

func (c *openaiClient) logCall(ctx context.Context, req ChatRequest, resp Response) {
	u := resp.Usage
	model := requestedModel(req, c.endpoint.Model)
	if resp.Model != "" {
		model = resp.Model
	}
	provider := firstNonEmpty(resp.Provider, c.endpoint.ProfileName)
	telemetry.Log(ctx).Info("llm call complete",
		"profile", c.endpoint.ProfileName,
		"provider", provider,
		"model", model,
		"stream", req.Stream,
		"finish_reason", resp.FinishReason,
		"prompt_tokens", u.PromptTokens,
		"completion_tokens", u.CompletionTokens,
		"reasoning_tokens", u.ReasoningTokens,
		"total_tokens", u.TotalTokens,
		"cost_usd", resp.CostUSD,
		"cost_reported", resp.CostReported,
		"usage_estimated", u.Estimated,
		"provider_reported", resp.ProviderReported,
		"served_model_reported", resp.ModelReported,
		"elapsed_ms", resp.Elapsed.Milliseconds(),
	)
}

func (c *openaiClient) redact(s string) string {
	if c.endpoint.APIKey != "" {
		s = strings.ReplaceAll(s, c.endpoint.APIKey, "[REDACTED]")
	}
	return s
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func readBounded(r io.Reader, max int) ([]byte, bool, error) {
	b, err := io.ReadAll(io.LimitReader(r, int64(max)+1))
	if err != nil {
		return nil, false, err
	}
	if len(b) > max {
		return nil, true, errBodyTooLarge
	}
	return b, false, nil
}

func boundedString(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	return strings.ToValidUTF8(s[:max], ""), true
}

type limitingReader struct {
	r   io.Reader
	n   int64
	max int64
}

func (l *limitingReader) Read(p []byte) (int, error) {
	if l.n >= l.max {
		// Probe one byte to see if the underlying body is actually longer.
		var one [1]byte
		n, err := l.r.Read(one[:])
		if n > 0 {
			return 0, errBodyTooLarge
		}
		if err != nil {
			return 0, err
		}
		return 0, errBodyTooLarge
	}
	if int64(len(p)) > l.max-l.n {
		p = p[:l.max-l.n]
	}
	n, err := l.r.Read(p)
	l.n += int64(n)
	return n, err
}

// NewFromConfig resolves the run's profile (override when non-empty), its
// merged request options, and its API key (R6: env first, gitignored-file
// literal as fallback) into a ready client. The key value is never logged.
func NewFromConfig(ctx context.Context, cfg *config.Config, override string) (Client, error) {
	m, err := cfg.Route(override)
	if err != nil {
		return nil, err
	}
	key, _, err := m.ResolveKey()
	if err != nil {
		return nil, err
	}
	r := cfg.ResolveOptions(m, "")
	temp := cfg.Run.Temperature
	if r.Temperature != nil {
		temp = *r.Temperature
	}
	return New(Endpoint{
		ProfileName:    m.Name,
		Model:          m.Model,
		APIBase:        m.APIBase,
		APIKey:         key,
		Temperature:    temp,
		MaxTokens:      r.MaxTokens,
		Stream:         r.Stream,
		Timeout:        r.Timeout,
		Retries:        r.Retries,
		Reasoning:      r.Reasoning,
		Provider:       r.Provider,
		Seed:           r.Seed,
		TopP:           r.TopP,
		Extra:          r.Extra,
		AttemptTimeout: time.Duration(cfg.LLM.AttemptTimeout),
	}), nil
}
