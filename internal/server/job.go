package server

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	statusQueued    = "queued"
	statusRunning   = "running"
	statusDrafted   = "drafted"
	statusDone      = "done"
	statusFailed    = "failed"
	statusCancelled = "cancelled"

	modeAuto  = "auto"
	modeDraft = "draft"

	stageNotRun    = "not_run"
	stageQueued    = "queued"
	stageRunning   = "running"
	stageSkipped   = "skipped"
	stageDone      = "done"
	stageFailed    = "failed"
	stageCancelled = "cancelled"
)

type opKind string

const (
	opKindAuto    opKind = "auto"
	opKindDraft   opKind = "draft"
	opKindConvert opKind = "convert"
)

type llmJSON struct {
	Requested bool `json:"requested"`
	Effective bool `json:"effective"`
	Calls     int  `json:"calls"`
}

type stageJSON struct {
	Status      string  `json:"status"`
	LLM         llmJSON `json:"llm"`
	StartedAt   string  `json:"started_at"`
	CompletedAt string  `json:"completed_at"`
	Error       string  `json:"error"`
}

type stagesJSON struct {
	Draft     stageJSON `json:"draft"`
	Scenarios stageJSON `json:"scenarios"`
	Convert   stageJSON `json:"convert"`
}

type scenarioArtifactJSON struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
	Size int64  `json:"size"`
}

type scenariosJSON struct {
	Status    string                 `json:"status"`
	AxesText  string                 `json:"axes_text"`
	Artifacts []scenarioArtifactJSON `json:"artifacts"`
	Notes     []string               `json:"notes"`
}

type convertedJSON struct {
	Status string   `json:"status"`
	Target string   `json:"target"`
	Root   string   `json:"root"`
	Files  []string `json:"files"`
	LLM    llmJSON  `json:"llm"`
	Error  string   `json:"error"`
}

type artifactsJSON struct {
	Archive   string `json:"archive"`
	Logs      string `json:"logs"`
	Mappings  string `json:"mappings"`
	Scenarios string `json:"scenarios"`
	Files     string `json:"files"`
}

type jobJSON struct {
	ID          string        `json:"id"`
	Status      string        `json:"status"`
	Phase       string        `json:"phase"`
	Mode        string        `json:"mode"`
	Target      string        `json:"target"`
	UseLLM      bool          `json:"use_llm"`
	LLM         llmJSON       `json:"llm"`
	Stages      stagesJSON    `json:"stages"`
	Scenarios   scenariosJSON `json:"scenarios"`
	Converted   convertedJSON `json:"converted"`
	CreatedAt   string        `json:"created_at"`
	StartedAt   string        `json:"started_at"`
	CompletedAt string        `json:"completed_at"`
	Error       string        `json:"error"`
	Files       []string      `json:"files"`
	Mappings    []string      `json:"mappings"`
	Artifacts   artifactsJSON `json:"artifacts"`
	Notes       []string      `json:"notes"`
}

type stageState struct {
	status      string
	requested   bool
	effective   bool
	calls       int
	startedAt   time.Time
	completedAt time.Time
	errMsg      string
}

func (st stageState) toJSON() stageJSON {
	status := st.status
	if status == "" {
		status = stageNotRun
	}
	return stageJSON{
		Status: status,
		LLM: llmJSON{
			Requested: st.requested,
			Effective: st.effective,
			Calls:     st.calls,
		},
		StartedAt:   formatTime(st.startedAt),
		CompletedAt: formatTime(st.completedAt),
		Error:       st.errMsg,
	}
}

type convertedState struct {
	status string
	target string
	root   string
	files  []string
	errMsg string
}

type job struct {
	s          *Server
	id         string
	dir        string
	target     string
	mode       string
	sourceRels []string
	collector  *logCollector

	mu           sync.Mutex
	status       string
	phase        string
	useLLM       bool
	llmCalls     int
	llmEffective bool
	mappings     []string
	notes        []string
	createdAt    time.Time
	startedAt    time.Time
	completedAt  time.Time
	errMsg       string

	draftStage        stageState
	scenariosStage    stageState
	convertStage      stageState
	axesText          string
	scenarioArtifacts []scenarioArtifactJSON
	scenarioNotes     []string
	converted         convertedState

	op     *jobOp
	closed bool

	mappingMu sync.Mutex
}

type jobOp struct {
	job    *job
	kind   opKind
	useLLM bool
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

func newJob(s *Server, id, dir string, spec *uploadSpec, collector *logCollector) *job {
	mode := spec.mode
	if mode == "" {
		mode = modeAuto
	}
	return &job{
		s:                 s,
		id:                id,
		dir:               dir,
		target:            spec.target,
		mode:              mode,
		useLLM:            spec.useLLM,
		sourceRels:        append([]string(nil), spec.files...),
		collector:         collector,
		status:            statusQueued,
		phase:             statusQueued,
		mappings:          append([]string{}, spec.mappings...),
		notes:             []string{},
		createdAt:         time.Now(),
		draftStage:        stageState{status: stageNotRun},
		scenariosStage:    stageState{status: stageNotRun},
		convertStage:      stageState{status: stageNotRun},
		scenarioArtifacts: []scenarioArtifactJSON{},
		scenarioNotes:     []string{},
		converted: convertedState{
			status: stageNotRun,
			target: spec.target,
			files:  []string{},
		},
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
	scenarioArtifacts := append([]scenarioArtifactJSON{}, j.scenarioArtifacts...)
	scenarioNotes := append([]string{}, j.scenarioNotes...)
	convFiles := append([]string{}, j.converted.files...)

	artifacts := artifactsJSON{
		Logs:      "/api/v1/jobs/" + j.id + "/logs",
		Mappings:  "/api/v1/jobs/" + j.id + "/mappings",
		Scenarios: "/api/v1/jobs/" + j.id + "/scenarios",
		Files:     "/api/v1/jobs/" + j.id + "/files",
	}
	switch {
	case j.status == statusDone:
		artifacts.Archive = "/api/v1/jobs/" + j.id + "/archive"
	case j.mode == modeDraft && j.status == statusDrafted:
		artifacts.Archive = "/api/v1/jobs/" + j.id + "/archive?scope=draft"
	case j.mode == modeDraft && j.status == statusFailed &&
		(j.draftStage.status == stageDone || j.draftStage.status == stageSkipped):
		artifacts.Archive = "/api/v1/jobs/" + j.id + "/archive?scope=draft"
	}

	scenStatus := j.scenariosStage.status
	if scenStatus == "" {
		scenStatus = stageNotRun
	}
	convStatus := j.converted.status
	if convStatus == "" {
		convStatus = stageNotRun
	}
	convTarget := j.converted.target
	if convTarget == "" {
		convTarget = j.target
	}
	mode := j.mode
	if mode == "" {
		mode = modeAuto
	}

	return jobJSON{
		ID:     j.id,
		Status: j.status,
		Phase:  j.phase,
		Mode:   mode,
		Target: j.target,
		UseLLM: j.useLLM,
		LLM: llmJSON{
			Requested: j.useLLM,
			Effective: j.llmEffective,
			Calls:     j.llmCalls,
		},
		Stages: stagesJSON{
			Draft:     j.draftStage.toJSON(),
			Scenarios: j.scenariosStage.toJSON(),
			Convert:   j.convertStage.toJSON(),
		},
		Scenarios: scenariosJSON{
			Status:    scenStatus,
			AxesText:  j.axesText,
			Artifacts: scenarioArtifacts,
			Notes:     scenarioNotes,
		},
		Converted: convertedJSON{
			Status: convStatus,
			Target: convTarget,
			Root:   j.converted.root,
			Files:  convFiles,
			LLM: llmJSON{
				Requested: j.convertStage.requested,
				Effective: j.convertStage.effective,
				Calls:     j.convertStage.calls,
			},
			Error: j.converted.errMsg,
		},
		CreatedAt:   formatTime(j.createdAt),
		StartedAt:   formatTime(j.startedAt),
		CompletedAt: formatTime(j.completedAt),
		Error:       j.errMsg,
		Files:       files,
		Mappings:    mappings,
		Artifacts:   artifacts,
		Notes:       notes,
	}
}

func (j *job) sourceRelsCopy() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string{}, j.sourceRels...)
}

func (j *job) sourceTarget() string {
	inputDir := filepath.Join(j.dir, "input")
	if len(j.sourceRels) == 1 {
		return filepath.Join(inputDir, filepath.FromSlash(j.sourceRels[0]))
	}
	return inputDir
}

func (j *job) mappingCount() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.mappings)
}

func (j *job) mappingPaths() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string{}, j.mappings...)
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

func (j *job) setLLMState(requested bool, calls int, effective bool) {
	j.mu.Lock()
	j.useLLM = requested
	j.llmCalls = calls
	j.llmEffective = effective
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

func (j *job) markRunning(phase string) {
	now := time.Now()
	j.mu.Lock()
	j.status = statusRunning
	j.phase = phase
	if j.startedAt.IsZero() {
		j.startedAt = now
	}
	j.mu.Unlock()
}

func (j *job) logLines(tail int) []string {
	if j.collector == nil {
		return []string{}
	}
	return j.collector.linesTail(tail)
}

func (j *job) closeCollector() {
	if j.collector != nil {
		j.collector.Close()
	}
}

func (j *job) prepareOp(kind opKind, useLLM bool, phase string) (*jobOp, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed || j.op != nil {
		return nil, false
	}
	ctx, cancel := context.WithCancel(context.Background())
	op := &jobOp{
		job:    j,
		kind:   kind,
		useLLM: useLLM,
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	j.op = op
	j.status = statusQueued
	if phase == "" {
		phase = statusQueued
	}
	j.phase = phase
	j.errMsg = ""
	j.completedAt = time.Time{}
	if kind == opKindAuto || kind == opKindDraft || kind == opKindConvert {
		j.useLLM = useLLM
		j.llmCalls = 0
		j.llmEffective = false
	}
	if kind == opKindConvert {
		now := time.Now()
		j.convertStage = stageState{status: stageQueued, requested: useLLM, startedAt: now}
		j.converted = convertedState{
			status: stageQueued,
			target: j.target,
			files:  []string{},
		}
	}
	return op, true
}

// closeAndCancelActive marks the job closed (no new operations) and cancels
// any active operation, returning it so callers can wait for cleanup.
func (j *job) closeAndCancelActive() *jobOp {
	j.mu.Lock()
	j.closed = true
	op := j.op
	if op != nil {
		op.cancel()
	}
	j.mu.Unlock()
	return op
}

func (j *job) cancelActive() {
	j.mu.Lock()
	op := j.op
	if op != nil {
		op.cancel()
	}
	j.mu.Unlock()
}

func (j *job) durationSinceStart(now time.Time) float64 {
	j.mu.Lock()
	started := j.startedAt
	if started.IsZero() {
		started = j.createdAt
	}
	j.mu.Unlock()
	if started.IsZero() {
		return 0
	}
	return float64(now.Sub(started).Microseconds()) / 1000.0
}

func (j *job) beginDraftStage(requested bool) {
	now := time.Now()
	j.mu.Lock()
	j.draftStage = stageState{status: stageRunning, requested: requested, startedAt: now}
	j.mu.Unlock()
}

func (j *job) finishDraftStage(status string, calls int, effective bool, errMsg string) {
	now := time.Now()
	j.mu.Lock()
	if j.draftStage.startedAt.IsZero() {
		j.draftStage.startedAt = now
	}
	j.draftStage.status = status
	j.draftStage.calls = calls
	j.draftStage.effective = effective
	j.draftStage.errMsg = errMsg
	j.draftStage.completedAt = now
	j.mu.Unlock()
}

func (j *job) skipDraftStage(requested bool) {
	now := time.Now()
	j.mu.Lock()
	j.draftStage = stageState{
		status:      stageSkipped,
		requested:   requested,
		startedAt:   now,
		completedAt: now,
	}
	j.mu.Unlock()
}

func (j *job) beginScenariosStage(requested bool) {
	now := time.Now()
	j.mu.Lock()
	j.scenariosStage = stageState{status: stageRunning, requested: requested, startedAt: now}
	j.mu.Unlock()
}

func (j *job) finishScenariosStage(status, errMsg string) {
	now := time.Now()
	j.mu.Lock()
	if j.scenariosStage.startedAt.IsZero() {
		j.scenariosStage.startedAt = now
	}
	j.scenariosStage.status = status
	j.scenariosStage.errMsg = errMsg
	j.scenariosStage.completedAt = now
	j.mu.Unlock()
}

func (j *job) setScenarios(status string, artifacts []scenarioArtifactJSON, axesText string, notes []string, errMsg string) {
	now := time.Now()
	if artifacts == nil {
		artifacts = []scenarioArtifactJSON{}
	}
	if notes == nil {
		notes = []string{}
	}
	j.mu.Lock()
	if j.scenariosStage.startedAt.IsZero() {
		j.scenariosStage.startedAt = now
	}
	j.scenariosStage.status = status
	j.scenariosStage.errMsg = errMsg
	j.scenariosStage.completedAt = now
	j.scenarioArtifacts = append([]scenarioArtifactJSON{}, artifacts...)
	j.axesText = axesText
	j.scenarioNotes = append([]string{}, notes...)
	j.mu.Unlock()
}

func (j *job) beginConvertStage(requested bool) {
	now := time.Now()
	j.mu.Lock()
	j.convertStage = stageState{status: stageRunning, requested: requested, startedAt: now}
	j.converted = convertedState{
		status: stageRunning,
		target: j.target,
		files:  []string{},
	}
	j.mu.Unlock()
}

func (j *job) finishConvertStage(status string, calls int, effective bool, errMsg string) {
	now := time.Now()
	j.mu.Lock()
	if j.convertStage.startedAt.IsZero() {
		j.convertStage.startedAt = now
	}
	j.convertStage.status = status
	j.convertStage.calls = calls
	j.convertStage.effective = effective
	j.convertStage.errMsg = errMsg
	j.convertStage.completedAt = now
	j.mu.Unlock()
}

func (j *job) markConvertFailed(errMsg string) {
	j.mu.Lock()
	j.converted.status = stageFailed
	j.converted.target = j.target
	j.converted.root = ""
	j.converted.files = []string{}
	j.converted.errMsg = errMsg
	if j.mode == modeDraft {
		j.notes = append(j.notes, "conversion failed; draft artifacts retained for retry")
	}
	j.mu.Unlock()
}

func (j *job) markConvertDone(files []string) {
	if files == nil {
		files = []string{}
	}
	j.mu.Lock()
	j.converted.status = stageDone
	j.converted.target = j.target
	j.converted.root = "out"
	j.converted.files = append([]string{}, files...)
	j.converted.errMsg = ""
	j.mu.Unlock()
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
		if strings.HasPrefix(d.Name(), ".") {
			return nil
		}
		if !hasMappingExt(d.Name()) {
			return nil
		}
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if _, verr := validateRelPath(relSlash); verr != nil {
			return nil
		}
		rels = append(rels, relSlash)
		return nil
	})
	sort.Strings(rels)
	if rels == nil {
		rels = []string{}
	}
	j.setMappings(rels)
}

func (s *Server) mappingsHaveAIMarker(j *job) bool {
	dir := filepath.Join(j.dir, "mappings")
	found := false
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() || !hasMappingExt(d.Name()) {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil || info.Size() > s.cfg.Server.MaxFileBytes {
			return nil
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			return nil
		}
		if strings.Contains(string(b), "ai-suggested") {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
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
		terminal := j.status == statusDone || j.status == statusDrafted ||
			j.status == statusFailed || j.status == statusCancelled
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
		j.closeAndCancelActive()
		j.closeCollector()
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

func (s *Server) finalizeDrafted(j *job, op *jobOp) {
	now := time.Now()
	j.mu.Lock()
	j.status = statusDrafted
	j.phase = statusDrafted
	j.completedAt = now
	j.errMsg = ""
	j.mu.Unlock()

	snap := j.snapshot()
	s.logger.Info("job drafted",
		"job_id", j.id,
		"status", statusDrafted,
		"target", snap.Target,
		"mode", snap.Mode,
		"duration_ms", j.durationSinceStart(now),
		"llm_requested", snap.LLM.Requested,
		"llm_effective", snap.LLM.Effective,
		"llm_calls", snap.LLM.Calls,
		"mappings", len(snap.Mappings),
		"scenarios", snap.Scenarios.Status,
		"scenario_artifacts", len(snap.Scenarios.Artifacts),
	)
}

func (s *Server) finalizeDone(j *job, op *jobOp) {
	now := time.Now()
	j.mu.Lock()
	j.status = statusDone
	j.phase = statusDone
	j.completedAt = now
	j.errMsg = ""
	j.mu.Unlock()

	snap := j.snapshot()
	s.logger.Info("job completed",
		"job_id", j.id,
		"status", statusDone,
		"target", snap.Target,
		"mode", snap.Mode,
		"duration_ms", j.durationSinceStart(now),
		"llm_requested", snap.LLM.Requested,
		"llm_effective", snap.LLM.Effective,
		"llm_calls", snap.LLM.Calls,
		"files", len(snap.Files),
		"mappings", len(snap.Mappings),
		"converted_files", len(snap.Converted.Files),
	)
}

func (s *Server) finalizeFailed(j *job, op *jobOp, errMsg string) {
	errMsg = sanitizeText(errMsg, j)
	now := time.Now()
	j.mu.Lock()
	if j.status == statusDone || j.status == statusDrafted || j.status == statusCancelled {
		j.mu.Unlock()
		return
	}
	j.status = statusFailed
	j.phase = statusFailed
	j.completedAt = now
	j.errMsg = errMsg
	j.mu.Unlock()

	s.logger.Error("job failed",
		"job_id", j.id,
		"status", statusFailed,
		"target", j.target,
		"mode", j.mode,
		"duration_ms", j.durationSinceStart(now),
		"error", errMsg,
	)
}

func (s *Server) finalizeCancelled(j *job, op *jobOp) {
	now := time.Now()
	j.mu.Lock()
	if j.status == statusDone || j.status == statusDrafted {
		j.mu.Unlock()
		return
	}
	j.status = statusCancelled
	j.phase = statusCancelled
	j.completedAt = now
	j.errMsg = "cancelled"
	for _, st := range []*stageState{&j.draftStage, &j.scenariosStage, &j.convertStage} {
		if st.status == stageRunning || st.status == stageQueued {
			st.status = stageCancelled
			st.errMsg = "cancelled"
			st.completedAt = now
		}
	}
	if j.converted.status == stageQueued || j.converted.status == stageRunning {
		j.converted.status = stageCancelled
		j.converted.target = j.target
		j.converted.root = ""
		j.converted.files = []string{}
		j.converted.errMsg = "cancelled"
	}
	j.mu.Unlock()

	s.logger.Info("job cancelled",
		"job_id", j.id,
		"status", statusCancelled,
		"target", j.target,
		"mode", j.mode,
		"duration_ms", j.durationSinceStart(now),
		"error", "cancelled",
	)
}
