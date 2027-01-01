package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"tux-migration-tool/internal/audit"
)

// ErrReplayMiss is wrapped by replay miss errors (missing prompt/options key).
var ErrReplayMiss = errors.New("llm: replay miss")

// ReplayKey builds the lookup key from prompt + normalized-options hashes.
func ReplayKey(promptSHA256, optionsSHA256 string) string {
	return promptSHA256 + "|" + optionsSHA256
}

// ReplayStore indexes recorded audit exchanges by prompt/options hash so a
// run can be replayed offline without calling any provider.
type ReplayStore struct {
	mu      sync.RWMutex
	entries map[string]audit.Exchange
	dir     string
}

// LoadReplayDir recursively loads Exchange JSON artifacts from dir and
// indexes those carrying prompt/options hashes. It fails loudly when dir is
// unreadable or contains malformed JSON files.
func LoadReplayDir(dir string) (*ReplayStore, error) {
	if strings.ContainsRune(dir, '\x00') {
		return nil, fmt.Errorf("llm: replay dir contains NUL")
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("llm: replay dir %s: %w", dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("llm: replay dir %s is not a directory", dir)
	}
	var files []string
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(d.Name()), ".json") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("llm: walk replay dir %s: %w", dir, err)
	}
	sort.Strings(files)
	s := &ReplayStore{entries: map[string]audit.Exchange{}, dir: dir}
	for _, path := range files {
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil, fmt.Errorf("llm: read replay file %s: %w", path, rerr)
		}
		var e audit.Exchange
		if jerr := json.Unmarshal(data, &e); jerr != nil {
			// Non-Exchange JSON artifacts may share the audit directory
			// (arrays, summaries, ledgers); skip anything that is not an
			// object carrying a prompt field, but fail on a malformed
			// Exchange-shaped file.
			var probe map[string]any
			if perr := json.Unmarshal(data, &probe); perr != nil {
				continue
			}
			if _, hasPrompt := probe["prompt"]; !hasPrompt {
				continue
			}
			return nil, fmt.Errorf("llm: parse replay file %s: %w", path, jerr)
		}
		if e.PromptSHA256 == "" || e.OptionsSHA256 == "" {
			continue
		}
		if e.Origin == "" {
			e.Origin = "live"
		}
		s.entries[ReplayKey(e.PromptSHA256, e.OptionsSHA256)] = e
	}
	return s, nil
}

// NewReplayStore builds a store from in-memory exchanges (tests / tooling).
func NewReplayStore(exchanges []audit.Exchange) *ReplayStore {
	s := &ReplayStore{entries: map[string]audit.Exchange{}}
	for _, e := range exchanges {
		if e.PromptSHA256 == "" || e.OptionsSHA256 == "" {
			continue
		}
		s.entries[ReplayKey(e.PromptSHA256, e.OptionsSHA256)] = e
	}
	return s
}

// Len returns the number of indexed exchanges.
func (s *ReplayStore) Len() int {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.entries)
}

// Dir returns the directory the store was loaded from ("" for in-memory).
func (s *ReplayStore) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// Lookup returns a reconstructed Response for the key, or (zero, Exchange{},
// false) on miss. Returned exchanges are copies.
func (s *ReplayStore) Lookup(promptSHA256, optionsSHA256 string) (Response, audit.Exchange, bool) {
	if s == nil {
		return Response{}, audit.Exchange{}, false
	}
	key := ReplayKey(promptSHA256, optionsSHA256)
	s.mu.RLock()
	e, ok := s.entries[key]
	s.mu.RUnlock()
	if !ok {
		return Response{}, audit.Exchange{}, false
	}
	return responseFromExchange(e), e, true
}

func responseFromExchange(e audit.Exchange) Response {
	u := Usage{
		PromptTokens:     e.PromptTokens,
		CompletionTokens: e.CompletionTokens,
		TotalTokens:      e.TotalTokens,
		Estimated:        e.UsageEstimated,
		ReasoningTokens:  e.ReasoningTokens,
		CostUSD:          e.CostUSD,
		Provider:         e.Provider,
		ServedModel:      e.ServedModel,
	}
	if u.TotalTokens == 0 {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
	return Response{
		Content:              e.Response,
		Reasoning:            e.Reasoning,
		FinishReason:         e.FinishReason,
		Usage:                u,
		Provider:             e.Provider,
		Model:                e.ServedModel,
		HTTPStatus:           e.HTTPStatus,
		CostUSD:              e.CostUSD,
		RawResponse:          e.RawResponse,
		RawResponseTruncated: e.RawResponseTruncated,
		Elapsed:              time.Duration(e.ElapsedMS) * time.Millisecond,
	}
}
