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

// ReplayKey builds the lookup key from transcript + normalized-options hashes.
func ReplayKey(promptSHA256, optionsSHA256 string) string {
	return promptSHA256 + "|" + optionsSHA256
}

type replayRecord struct {
	path string
	ex   audit.Exchange
}

// ReplayStore indexes recorded audit exchanges by transcript/options hash so
// a run can be replayed offline without calling any provider. Multiple
// exchanges sharing one key (for example a retry whose messages happen to be
// identical) are stored as an ordered sequence by attempt/continuation so
// replay preserves attempt ordering instead of silently last-file-wins.
type ReplayStore struct {
	mu      sync.RWMutex
	entries map[string][]audit.Exchange
	dir     string
}

// LoadReplayDir recursively loads Exchange JSON artifacts from dir and
// indexes those carrying transcript/options hashes. It fails loudly when dir
// is unreadable or contains malformed JSON files (including malformed
// Exchange-shaped artifacts).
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
	grouped := map[string][]replayRecord{}
	for _, path := range files {
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil, fmt.Errorf("llm: read replay file %s: %w", path, rerr)
		}
		var e audit.Exchange
		if jerr := json.Unmarshal(data, &e); jerr != nil {
			// Non-Exchange JSON artifacts may share the audit directory
			// (arrays, summaries, ledgers), but malformed JSON or a
			// malformed Exchange-shaped object must fail loudly.
			var probe any
			if perr := json.Unmarshal(data, &probe); perr != nil {
				return nil, fmt.Errorf("llm: parse replay file %s: %w", path, perr)
			}
			obj, ok := probe.(map[string]any)
			if !ok {
				continue
			}
			if _, hasPrompt := obj["prompt"]; hasPrompt {
				return nil, fmt.Errorf("llm: parse exchange replay file %s: %w", path, jerr)
			}
			if _, hasResponse := obj["response"]; hasResponse {
				return nil, fmt.Errorf("llm: parse exchange replay file %s: %w", path, jerr)
			}
			if _, hasSHA := obj["prompt_sha256"]; hasSHA {
				return nil, fmt.Errorf("llm: parse exchange replay file %s: %w", path, jerr)
			}
			if _, hasSHA := obj["options_sha256"]; hasSHA {
				return nil, fmt.Errorf("llm: parse exchange replay file %s: %w", path, jerr)
			}
			continue
		}
		if e.PromptSHA256 == "" || e.OptionsSHA256 == "" {
			continue
		}
		if e.Origin == "" {
			e.Origin = "live"
		}
		key := ReplayKey(e.PromptSHA256, e.OptionsSHA256)
		grouped[key] = append(grouped[key], replayRecord{path: path, ex: e})
	}
	s := &ReplayStore{entries: make(map[string][]audit.Exchange, len(grouped)), dir: dir}
	for key, recs := range grouped {
		// Deterministic attempt ordering: attempt number, continuation flag
		// then path breaks ties without relying on filesystem order.
		sort.SliceStable(recs, func(i, j int) bool {
			if recs[i].ex.Attempt != recs[j].ex.Attempt {
				return recs[i].ex.Attempt < recs[j].ex.Attempt
			}
			if recs[i].ex.Continuation != recs[j].ex.Continuation {
				return !recs[i].ex.Continuation
			}
			return recs[i].path < recs[j].path
		})
		list := make([]audit.Exchange, 0, len(recs))
		for _, r := range recs {
			list = append(list, r.ex)
		}
		s.entries[key] = list
	}
	return s, nil
}

// NewReplayStore builds a store from in-memory exchanges (tests / tooling).
func NewReplayStore(exchanges []audit.Exchange) *ReplayStore {
	s := &ReplayStore{entries: map[string][]audit.Exchange{}}
	// Preserve caller order for equal-key sequences except where Attempt
	// explicitly orders them; stable sort per key keeps deterministic replay.
	grouped := map[string][]audit.Exchange{}
	for _, e := range exchanges {
		if e.PromptSHA256 == "" || e.OptionsSHA256 == "" {
			continue
		}
		key := ReplayKey(e.PromptSHA256, e.OptionsSHA256)
		grouped[key] = append(grouped[key], e)
	}
	for key, list := range grouped {
		sort.SliceStable(list, func(i, j int) bool { return list[i].Attempt < list[j].Attempt })
		s.entries[key] = list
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
	n := 0
	for _, list := range s.entries {
		n += len(list)
	}
	return n
}

// DuplicateKeys returns the number of extra exchanges sharing an existing
// key (>= 1 means the store carries ordered multi-attempt sequences).
func (s *ReplayStore) DuplicateKeys() int {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, list := range s.entries {
		if len(list) > 1 {
			n += len(list) - 1
		}
	}
	return n
}

// Dir returns the directory the store was loaded from ("" for in-memory).
func (s *ReplayStore) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// Lookup returns the first ordered entry for the key.
func (s *ReplayStore) Lookup(promptSHA256, optionsSHA256 string) (Response, audit.Exchange, bool) {
	return s.LookupAt(promptSHA256, optionsSHA256, 0)
}

// LookupAt returns the seq-th entry for the key (0-based, attempt order), or
// false when no such entry exists. Returned exchanges are copies.
func (s *ReplayStore) LookupAt(promptSHA256, optionsSHA256 string, seq int) (Response, audit.Exchange, bool) {
	if s == nil || seq < 0 {
		return Response{}, audit.Exchange{}, false
	}
	key := ReplayKey(promptSHA256, optionsSHA256)
	s.mu.RLock()
	list := s.entries[key]
	var e audit.Exchange
	ok := seq < len(list)
	if ok {
		e = list[seq]
	}
	s.mu.RUnlock()
	if !ok {
		return Response{}, audit.Exchange{}, false
	}
	return responseFromExchange(e), e, true
}

func responseFromExchange(e audit.Exchange) Response {
	providerReported := e.ProviderReported
	modelReported := e.ServedModelReported
	costReported := e.CostReported || e.CostUSD > 0
	u := Usage{
		PromptTokens:        e.PromptTokens,
		CompletionTokens:    e.CompletionTokens,
		TotalTokens:         e.TotalTokens,
		Estimated:           e.UsageEstimated,
		ReasoningTokens:     e.ReasoningTokens,
		CostUSD:             e.CostUSD,
		CostReported:        costReported,
		Provider:            e.Provider,
		ProviderReported:    providerReported,
		ServedModel:         e.ServedModel,
		ServedModelReported: modelReported,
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
		ProviderReported:     providerReported,
		Model:                e.ServedModel,
		ModelReported:        modelReported,
		HTTPStatus:           e.HTTPStatus,
		CostUSD:              e.CostUSD,
		CostReported:         costReported,
		RawResponse:          e.RawResponse,
		RawResponseTruncated: e.RawResponseTruncated,
		Elapsed:              time.Duration(e.ElapsedMS) * time.Millisecond,
	}
}
