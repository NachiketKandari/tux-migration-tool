package server

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const (
	statusQueued    = "queued"
	statusRunning   = "running"
	statusDone      = "done"
	statusFailed    = "failed"
	statusCancelled = "cancelled"
)

type llmJSON struct {
	Requested bool `json:"requested"`
	Effective bool `json:"effective"`
	Calls     int  `json:"calls"`
}

type artifactsJSON struct {
	Archive string `json:"archive"`
	Logs    string `json:"logs"`
}

type jobJSON struct {
	ID          string        `json:"id"`
	Status      string        `json:"status"`
	Phase       string        `json:"phase"`
	Target      string        `json:"target"`
	UseLLM      bool          `json:"use_llm"`
	LLM         llmJSON       `json:"llm"`
	CreatedAt   string        `json:"created_at"`
	StartedAt   string        `json:"started_at"`
	CompletedAt string        `json:"completed_at"`
	Error       string        `json:"error"`
	Files       []string      `json:"files"`
	Mappings    []string      `json:"mappings"`
	Artifacts   artifactsJSON `json:"artifacts"`
	Notes       []string      `json:"notes"`
}

type job struct {
	s          *Server
	id         string
	dir        string
	target     string
	useLLM     bool
	sourceRels []string
	collector  *logCollector

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	mu          sync.Mutex
	status      string
	phase       string
	mappings    []string
	notes       []string
	llmCalls    int
	createdAt   time.Time
	startedAt   time.Time
	completedAt time.Time
	errMsg      string
}

func newJob(s *Server, id, dir string, spec *uploadSpec, collector *logCollector) *job {
	ctx, cancel := context.WithCancel(context.Background())
	return &job{
		s:          s,
		id:         id,
		dir:        dir,
		target:     spec.target,
		useLLM:     spec.useLLM,
		sourceRels: append([]string(nil), spec.files...),
		collector:  collector,
		ctx:        ctx,
		cancel:     cancel,
		done:       make(chan struct{}),
		status:     statusQueued,
		phase:      statusQueued,
		mappings:   append([]string{}, spec.mappings...),
		notes:      []string{},
		createdAt:  time.Now(),
	}
}

func (j *job) isDone() bool {
	select {
	case <-j.done:
		return true
	default:
		return false
	}
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func (j *job) snapshot() jobJSON {
	j.mu.Lock()
	defer j.mu.Unlock()
	files := append([]string{}, j.sourceRels...)
	mappings := append([]string{}, j.mappings...)
	notes := append([]string{}, j.notes...)
	archiveURL := ""
	if j.status == statusDone {
		archiveURL = "/api/v1/jobs/" + j.id + "/archive"
	}
	return jobJSON{
		ID:     j.id,
		Status: j.status,
		Phase:  j.phase,
		Target: j.target,
		UseLLM: j.useLLM,
		LLM: llmJSON{
			Requested: j.useLLM,
			Effective: j.useLLM && j.llmCalls > 0,
			Calls:     j.llmCalls,
		},
		CreatedAt:   formatTime(j.createdAt),
		StartedAt:   formatTime(j.startedAt),
		CompletedAt: formatTime(j.completedAt),
		Error:       j.errMsg,
		Files:       files,
		Mappings:    mappings,
		Artifacts: artifactsJSON{
			Archive: archiveURL,
			Logs:    "/api/v1/jobs/" + j.id + "/logs",
		},
		Notes: notes,
	}
}

func (j *job) sourceRelsCopy() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string{}, j.sourceRels...)
}

func (j *job) mappingCount() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.mappings)
}

func (j *job) setMappings(rels []string) {
	j.mu.Lock()
	j.mappings = append([]string{}, rels...)
	j.mu.Unlock()
}

func (j *job) addNote(note string) {
	j.mu.Lock()
	j.notes = append(j.notes, note)
	j.mu.Unlock()
}

func (j *job) setLLMCalls(n int) {
	j.mu.Lock()
	j.llmCalls = n
	j.mu.Unlock()
}

func (j *job) setPhase(phase string) {
	j.mu.Lock()
	old := j.phase
	if old == phase {
		j.mu.Unlock()
		return
	}
	j.phase = phase
	j.mu.Unlock()
	j.s.logger.Info("job phase", "job_id", j.id, "from", old, "to", phase)
}

func (j *job) currentPhase() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.phase
}

func (j *job) markRunning(now time.Time) {
	j.mu.Lock()
	j.status = statusRunning
	j.startedAt = now
	j.phase = "running"
	j.mu.Unlock()
}

func (j *job) logLines(tail int) []string {
	if j.collector == nil {
		return []string{}
	}
	return j.collector.linesTail(tail)
}

func (s *Server) runJob(j *job) {
	defer j.cancel()
	defer close(j.done)
	defer j.collector.Close()

	select {
	case s.sem <- struct{}{}:
	case <-j.ctx.Done():
		s.finishJob(j, statusCancelled, "cancelled")
		return
	}
	defer func() { <-s.sem }()

	if j.ctx.Err() != nil {
		s.finishJob(j, statusCancelled, "cancelled")
		return
	}

	timeout := time.Duration(s.cfg.Server.JobTimeoutSeconds) * time.Second
	ctx, cancel := context.WithTimeout(j.ctx, timeout)
	defer cancel()

	started := time.Now()
	j.markRunning(started)
	s.logger.Info("job started", "job_id", j.id, "target", j.target, "use_llm", j.useLLM, "phase", "running")

	llmActive := j.useLLM && s.cfg.Server.AllowLLM
	inputDir := filepath.Join(j.dir, "input")
	outDir := filepath.Join(j.dir, "out")
	mappingDir := filepath.Join(j.dir, "mappings")
	initialMappings := j.mappingCount()

	sources := j.sourceRelsCopy()
	target := inputDir
	if len(sources) == 1 {
		target = filepath.Join(inputDir, filepath.FromSlash(sources[0]))
	}

	runCmd := func(phase string, args []string) bool {
		if j.ctx.Err() != nil {
			s.finishJob(j, statusCancelled, "cancelled")
			return false
		}
		j.setPhase(phase)
		code, err := s.execEngine(ctx, j, args)
		j.setLLMCalls(j.collector.llmCalls())
		if err == nil {
			if j.ctx.Err() != nil {
				s.finishJob(j, statusCancelled, "cancelled")
				return false
			}
			return true
		}
		if j.ctx.Err() != nil {
			s.finishJob(j, statusCancelled, "cancelled")
			return false
		}
		if ctx.Err() == context.DeadlineExceeded {
			s.finishJob(j, statusFailed, fmt.Sprintf("job timed out after %d seconds", s.cfg.Server.JobTimeoutSeconds))
			return false
		}
		s.finishJob(j, statusFailed, fmt.Sprintf("engine %s failed (exit code %d)", args[0], code))
		return false
	}

	switch j.target {
	case "py":
		args := s.withCommonArgs(j, llmActive, "convertbatchpy", target, "-out", outDir)
		if !runCmd("convert", args) {
			return
		}
	case "cs":
		if initialMappings == 0 {
			args := s.withCommonArgs(j, llmActive, "discover", target, "-target", "cs", "-out", mappingDir)
			if !runCmd("discover", args) {
				return
			}
			s.refreshMappings(j)
			args = s.withCommonArgs(j, llmActive, "convertcs", target, "-mapping", mappingDir, "-out", outDir)
			if !runCmd("convert", args) {
				return
			}
		} else {
			args := s.withCommonArgs(j, llmActive, "convertcs", target, "-mapping", mappingDir, "-out", outDir)
			if !runCmd("convert", args) {
				return
			}
		}
	case "go":
		if initialMappings == 0 {
			args := s.withCommonArgs(j, llmActive, "discover", target, "-out", mappingDir)
			if !runCmd("discover", args) {
				return
			}
			s.refreshMappings(j)
			if j.mappingCount() == 0 {
				j.addNote("discovery produced no drafts; using direct fn-lib conversion")
				args = s.withCommonArgs(j, llmActive, "convertgo", target, "-base", outDir)
				if !runCmd("convert", args) {
					return
				}
			} else {
				args = s.withCommonArgs(j, llmActive, "convertgo", target, "-mapping", mappingDir, "-base", outDir)
				if !runCmd("convert", args) {
					return
				}
			}
		} else {
			args := s.withCommonArgs(j, llmActive, "convertgo", target, "-mapping", mappingDir, "-base", outDir)
			if !runCmd("convert", args) {
				return
			}
		}
	default:
		s.finishJob(j, statusFailed, "unsupported target")
		return
	}

	s.refreshMappings(j)
	if !dirHasOutput(outDir) {
		s.finishJob(j, statusFailed, "conversion produced no output")
		return
	}
	calls := j.collector.llmCalls()
	j.setLLMCalls(calls)
	if j.useLLM && calls == 0 {
		j.addNote("LLM requested but engine made 0 LLM calls")
	}
	s.finishJob(j, statusDone, "")
}

func (s *Server) refreshMappings(j *job) {
	dir := filepath.Join(j.dir, "mappings")
	var rels []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if !hasMappingExt(d.Name()) {
			return nil
		}
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return nil
		}
		rels = append(rels, filepath.ToSlash(rel))
		return nil
	})
	sort.Strings(rels)
	if rels == nil {
		rels = []string{}
	}
	j.setMappings(rels)
}

func (s *Server) finishJob(j *job, status, errMsg string) {
	j.mu.Lock()
	if j.status == statusDone || j.status == statusFailed || j.status == statusCancelled {
		j.mu.Unlock()
		return
	}
	now := time.Now()
	j.status = status
	j.phase = status
	j.completedAt = now
	j.errMsg = errMsg
	started := j.startedAt
	if started.IsZero() {
		started = j.createdAt
	}
	j.mu.Unlock()

	snap := j.snapshot()
	attrs := []any{
		"job_id", j.id,
		"status", status,
		"target", snap.Target,
		"duration_ms", float64(now.Sub(started).Microseconds()) / 1000.0,
	}
	switch status {
	case statusDone:
		attrs = append(attrs,
			"llm_requested", snap.LLM.Requested,
			"llm_effective", snap.LLM.Effective,
			"llm_calls", snap.LLM.Calls,
			"files", len(snap.Files),
			"mappings", len(snap.Mappings),
		)
		s.logger.Info("job completed", attrs...)
	case statusFailed:
		attrs = append(attrs, "error", errMsg)
		s.logger.Error("job failed", attrs...)
	case statusCancelled:
		attrs = append(attrs, "error", errMsg)
		s.logger.Info("job cancelled", attrs...)
	}
}

func dirHasOutput(dir string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, ierr := d.Info()
		if ierr == nil && info.Size() > 0 {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

func (s *Server) pruneExpired(now time.Time) (int, error) {
	cutoff := now.Add(-time.Duration(s.cfg.Server.RetentionMinutes) * time.Minute)
	var expired []*job
	remaining := map[string]bool{}

	s.mu.Lock()
	for id, j := range s.jobs {
		j.mu.Lock()
		terminal := j.status == statusDone || j.status == statusFailed || j.status == statusCancelled
		ref := j.completedAt
		if ref.IsZero() {
			ref = j.createdAt
		}
		j.mu.Unlock()
		if terminal && ref.Before(cutoff) {
			delete(s.jobs, id)
			expired = append(expired, j)
			continue
		}
		remaining[id] = true
	}
	s.mu.Unlock()

	var firstErr error
	removed := 0
	for _, j := range expired {
		j.cancel()
		if err := os.RemoveAll(j.dir); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			s.logger.Warn("job cleanup failed", "job_id", j.id, "reason", "retention", "error", sanitizeErrorString(err, j))
			continue
		}
		removed++
		s.logger.Info("job expired", "job_id", j.id, "reason", "retention")
		s.logger.Info("job workspace cleaned", "job_id", j.id, "reason", "retention")
	}

	entries, err := os.ReadDir(s.jobsDir)
	if err != nil {
		if firstErr == nil {
			firstErr = err
		}
		return removed, firstErr
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if remaining[name] {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		if !info.ModTime().Before(cutoff) {
			continue
		}
		s.mu.Lock()
		_, exists := s.jobs[name]
		s.mu.Unlock()
		if exists {
			continue
		}
		p := filepath.Join(s.jobsDir, name)
		if rerr := os.RemoveAll(p); rerr != nil {
			if firstErr == nil {
				firstErr = rerr
			}
			continue
		}
		removed++
		s.logger.Info("orphan job workspace cleaned", "job_dir", name, "reason", "retention")
	}
	if removed > 0 {
		s.logger.Info("retention cleanup complete", "removed", removed)
	}
	return removed, firstErr
}
