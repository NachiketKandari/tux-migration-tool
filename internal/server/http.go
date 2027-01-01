package server

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ctxKey int

const reqMetaKey ctxKey = 1

type reqMeta struct {
	requestID string
	mu        sync.Mutex
	jobID     string
}

func newReqMeta(requestID string) *reqMeta {
	return &reqMeta{requestID: requestID}
}

func (m *reqMeta) setJobID(id string) {
	m.mu.Lock()
	m.jobID = id
	m.mu.Unlock()
}

func (m *reqMeta) getJobID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.jobID
}

func metaFromRequest(r *http.Request) *reqMeta {
	if m, ok := r.Context().Value(reqMetaKey).(*reqMeta); ok {
		return m
	}
	return newReqMeta("")
}

type apiError struct {
	Status int
	Code   string
	Msg    string
}

func (e *apiError) Error() string { return e.Msg }

func errAPI(status int, code, msg string) *apiError {
	return &apiError{Status: status, Code: code, Msg: msg}
}

type errorResponse struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAPIError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, errorResponse{Error: msg, Code: code})
}

type statusWriter struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (w *statusWriter) WriteHeader(code int) {
	if w.wrote {
		return
	}
	w.status = code
	w.wrote = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *statusWriter) statusCode() int {
	if !w.wrote {
		return http.StatusOK
	}
	return w.status
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := newRequestID()
	meta := newReqMeta(reqID)
	meta.setJobID(jobIDFromPath(r.URL.Path))
	ctx := context.WithValue(r.Context(), reqMetaKey, meta)
	r = r.WithContext(ctx)

	sw := &statusWriter{ResponseWriter: w}
	sw.Header().Set("X-Request-Id", reqID)
	sw.Header().Set("X-Content-Type-Options", "nosniff")

	defer func() {
		attrs := []any{
			"method", r.Method,
			"path", r.URL.Path,
			"status", sw.statusCode(),
			"duration_ms", float64(time.Since(start).Microseconds()) / 1000.0,
			"request_id", reqID,
		}
		if jid := meta.getJobID(); jid != "" {
			attrs = append(attrs, "job_id", jid)
		}
		s.logger.Info("http request", attrs...)
	}()

	if r.URL.Path != "/healthz" && s.token != "" {
		if !s.authorized(r) {
			s.logger.Warn("auth failed",
				"method", r.Method,
				"path", r.URL.Path,
				"status", http.StatusUnauthorized,
				"request_id", reqID,
			)
			sw.Header().Set("WWW-Authenticate", "Bearer")
			writeAPIError(sw, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
			return
		}
	}

	s.route(sw, r, meta)
}

func (s *Server) authorized(r *http.Request) bool {
	h := r.Header.Get("Authorization")
	parts := strings.SplitN(h, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return false
	}
	got := strings.TrimSpace(parts[1])
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1
}

func jobIDFromPath(p string) string {
	const prefix = "/api/v1/jobs/"
	if !strings.HasPrefix(p, prefix) {
		return ""
	}
	rest := strings.TrimPrefix(p, prefix)
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[:i]
	}
	return rest
}

func (s *Server) route(w http.ResponseWriter, r *http.Request, meta *reqMeta) {
	p := r.URL.Path
	switch {
	case p == "/healthz":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "version": s.version})
		return
	case p == "/api/v1/version":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, http.MethodGet)
			return
		}
		s.handleVersion(w)
		return
	case p == "/api/v1/jobs":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleCreateJob(w, r, meta)
		return
	case p == "/api/v1/convert":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleConvert(w, r, meta)
		return
	case strings.HasPrefix(p, "/api/v1/jobs/"):
		rest := strings.TrimPrefix(p, "/api/v1/jobs/")
		if rest == "" {
			writeAPIError(w, http.StatusNotFound, "not_found", "route not found")
			return
		}
		id := rest
		sub := ""
		hadSlash := false
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			id = rest[:i]
			sub = rest[i+1:]
			hadSlash = true
		}
		if id == "" || (hadSlash && sub == "") {
			writeAPIError(w, http.StatusNotFound, "not_found", "route not found")
			return
		}
		switch {
		case sub == "":
			switch r.Method {
			case http.MethodGet:
				s.handleGetJob(w, r, meta, id)
			case http.MethodDelete:
				s.handleDeleteJob(w, r, meta, id)
			default:
				methodNotAllowed(w, http.MethodGet+", "+http.MethodDelete)
			}
			return
		case sub == "logs":
			if r.Method != http.MethodGet {
				methodNotAllowed(w, http.MethodGet)
				return
			}
			s.handleJobLogs(w, r, meta, id)
			return
		case sub == "archive":
			if r.Method != http.MethodGet {
				methodNotAllowed(w, http.MethodGet)
				return
			}
			s.handleJobArchive(w, r, meta, id)
			return
		case sub == "convert":
			if r.Method != http.MethodPost {
				methodNotAllowed(w, http.MethodPost)
				return
			}
			s.handleConvertJob(w, r, meta, id)
			return
		case sub == "mappings":
			if r.Method != http.MethodGet {
				methodNotAllowed(w, http.MethodGet)
				return
			}
			s.handleListMappings(w, r, meta, id)
			return
		case strings.HasPrefix(sub, "mappings/"):
			rel := strings.TrimPrefix(sub, "mappings/")
			switch r.Method {
			case http.MethodGet:
				s.handleGetMapping(w, r, meta, id, rel)
			case http.MethodPut:
				s.handlePutMapping(w, r, meta, id, rel)
			default:
				methodNotAllowed(w, http.MethodGet+", "+http.MethodPut)
			}
			return
		case sub == "scenarios":
			if r.Method != http.MethodGet {
				methodNotAllowed(w, http.MethodGet)
				return
			}
			s.handleListScenarios(w, r, meta, id)
			return
		case strings.HasPrefix(sub, "scenarios/"):
			if r.Method != http.MethodGet {
				methodNotAllowed(w, http.MethodGet)
				return
			}
			s.handleGetScenario(w, r, meta, id, strings.TrimPrefix(sub, "scenarios/"))
			return
		case sub == "files":
			if r.Method != http.MethodGet {
				methodNotAllowed(w, http.MethodGet)
				return
			}
			s.handleListFiles(w, r, meta, id)
			return
		case strings.HasPrefix(sub, "files/"):
			if r.Method != http.MethodGet {
				methodNotAllowed(w, http.MethodGet)
				return
			}
			s.handleGetFile(w, r, meta, id, strings.TrimPrefix(sub, "files/"))
			return
		}
	}
	writeAPIError(w, http.StatusNotFound, "not_found", "route not found")
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
}

func (s *Server) handleVersion(w http.ResponseWriter) {
	type limitsView struct {
		MaxUploadBytes          int64 `json:"max_upload_bytes"`
		MaxFileBytes            int64 `json:"max_file_bytes"`
		MaxFiles                int   `json:"max_files"`
		MaxZipUncompressedBytes int64 `json:"max_zip_uncompressed_bytes"`
		JobTimeoutSeconds       int   `json:"job_timeout_seconds"`
		SyncTimeoutSeconds      int   `json:"sync_timeout_seconds"`
		MaxConcurrent           int   `json:"max_concurrent"`
		RetentionMinutes        int   `json:"retention_minutes"`
	}
	c := s.cfg.Server
	writeJSON(w, http.StatusOK, map[string]any{
		"service":        "tuxconv",
		"version":        s.version,
		"engine_version": s.version,
		"allow_llm":      c.AllowLLM,
		"auth_required":  s.token != "",
		"limits": limitsView{
			MaxUploadBytes:          c.MaxUploadBytes,
			MaxFileBytes:            c.MaxFileBytes,
			MaxFiles:                c.MaxFiles,
			MaxZipUncompressedBytes: c.MaxZipUncompressedBytes,
			JobTimeoutSeconds:       c.JobTimeoutSeconds,
			SyncTimeoutSeconds:      c.SyncTimeoutSeconds,
			MaxConcurrent:           c.MaxConcurrent,
			RetentionMinutes:        c.RetentionMinutes,
		},
	})
}

func (s *Server) handleCreateJob(w http.ResponseWriter, r *http.Request, meta *reqMeta) {
	j, _, snap, aerr := s.createJobFromUpload(w, r, meta, true)
	if aerr != nil {
		if aerr.Status >= 500 {
			s.logger.Error("job creation failed", "status", aerr.Status, "code", aerr.Code, "request_id", meta.requestID)
		}
		writeAPIError(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	w.Header().Set("Location", "/api/v1/jobs/"+j.id)
	writeJSON(w, http.StatusAccepted, snap)
}

func (s *Server) handleConvert(w http.ResponseWriter, r *http.Request, meta *reqMeta) {
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "zip"
	}
	if format != "zip" && format != "json" {
		s.logReject(meta, "invalid_format", "format must be zip or json")
		writeAPIError(w, http.StatusBadRequest, "invalid_format", "format must be zip or json")
		return
	}

	j, op, _, aerr := s.createJobFromUpload(w, r, meta, false)
	if aerr != nil {
		if aerr.Status >= 500 {
			s.logger.Error("job creation failed", "status", aerr.Status, "code", aerr.Code, "request_id", meta.requestID)
		}
		writeAPIError(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}

	timeout := time.Duration(s.cfg.Server.SyncTimeoutSeconds) * time.Second
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-op.done:
	case <-timer.C:
		s.logger.Info("sync convert timed out; job continues asynchronously",
			"job_id", j.id, "request_id", meta.requestID, "sync_timeout_seconds", s.cfg.Server.SyncTimeoutSeconds)
		w.Header().Set("Location", "/api/v1/jobs/"+j.id)
		writeJSON(w, http.StatusAccepted, j.snapshot())
		return
	case <-r.Context().Done():
		return
	}

	snap := j.snapshot()
	if snap.Status != "done" {
		code := "job_failed"
		if snap.Status == "cancelled" {
			code = "job_cancelled"
		}
		msg := snap.Error
		if msg == "" {
			msg = "conversion failed"
		}
		w.Header().Set("X-Job-Id", j.id)
		s.logger.Warn("sync convert failed", "job_id", j.id, "status", snap.Status, "code", code, "request_id", meta.requestID)
		writeAPIError(w, http.StatusInternalServerError, code, msg)
		return
	}
	if format == "json" {
		writeJSON(w, http.StatusOK, snap)
		return
	}
	s.serveJobArchive(w, r, j, "full")
}

func (s *Server) handleConvertJob(w http.ResponseWriter, r *http.Request, meta *reqMeta, id string) {
	j := s.lookupJob(id)
	if j == nil {
		writeAPIError(w, http.StatusNotFound, "job_not_found", "job not found")
		return
	}
	meta.setJobID(id)

	if j.mode != modeDraft {
		writeAPIError(w, http.StatusConflict, "invalid_state", "only draft-mode jobs support staged conversion")
		return
	}
	if j.target != "go" && j.target != "cs" {
		writeAPIError(w, http.StatusConflict, "invalid_state", "target does not support staged conversion")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req struct {
		UseLLM bool `json:"useLLM"`
	}
	var decErr error
	decErr = dec.Decode(&req)
	if decErr != nil && !errors.Is(decErr, io.EOF) {
		var mbe *http.MaxBytesError
		if errors.As(decErr, &mbe) {
			s.logRejectStatus(meta, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds size limit")
			writeAPIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds size limit")
			return
		}
		s.logRejectStatus(meta, http.StatusBadRequest, "invalid_json", "request body must be JSON with optional useLLM")
		writeAPIError(w, http.StatusBadRequest, "invalid_json", "request body must be JSON with optional useLLM")
		return
	}
	if decErr == nil {
		var trailing any
		if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
			s.logRejectStatus(meta, http.StatusBadRequest, "invalid_json", "request body must contain a single JSON object")
			writeAPIError(w, http.StatusBadRequest, "invalid_json", "request body must contain a single JSON object")
			return
		}
	}
	if req.UseLLM && !s.cfg.Server.AllowLLM {
		s.logReject(meta, "llm_not_allowed", "useLLM is disabled on this server")
		writeAPIError(w, http.StatusBadRequest, "llm_not_allowed", "useLLM is disabled on this server")
		return
	}

	op, ok := s.prepareConvertOp(j, req.UseLLM)
	if !ok {
		j.mu.Lock()
		busy := j.op != nil || j.closed
		status := j.status
		draftStatus := j.draftStage.status
		mappingCount := len(j.mappings)
		j.mu.Unlock()
		if busy || status == statusQueued || status == statusRunning {
			writeAPIError(w, http.StatusConflict, "job_busy", "job already has an active operation")
			return
		}
		if status == statusCancelled {
			writeAPIError(w, http.StatusConflict, "invalid_state", "job was cancelled")
			return
		}
		if draftStatus == stageFailed && mappingCount == 0 {
			writeAPIError(w, http.StatusConflict, "invalid_state", "draft stage failed and no mappings are available")
			return
		}
		if draftStatus == stageNotRun || draftStatus == stageRunning || draftStatus == stageQueued {
			writeAPIError(w, http.StatusConflict, "invalid_state", "job has not completed drafting")
			return
		}
		writeAPIError(w, http.StatusConflict, "invalid_state", "job cannot be converted in its current state")
		return
	}

	snap := j.snapshot()
	s.logger.Info("conversion requested", "job_id", id, "target", j.target, "use_llm", req.UseLLM, "request_id", meta.requestID)
	s.logger.Info("job queued", "job_id", id, "target", j.target, "phase", "converting")
	go s.runOp(j, op)
	writeJSON(w, http.StatusAccepted, snap)
}

// prepareConvertOp atomically validates job state and starts a convert
// operation, returning the operation to launch.
func (s *Server) prepareConvertOp(j *job, useLLM bool) (*jobOp, bool) {
	j.mappingMu.Lock()
	defer j.mappingMu.Unlock()
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed || j.op != nil {
		return nil, false
	}
	if j.mode != modeDraft || (j.target != "go" && j.target != "cs") {
		return nil, false
	}
	if j.status == statusQueued || j.status == statusRunning || j.status == statusCancelled {
		return nil, false
	}
	draftOK := j.draftStage.status == stageDone || j.draftStage.status == stageSkipped ||
		(j.draftStage.status == stageFailed && len(j.mappings) > 0)
	if !draftOK {
		return nil, false
	}
	ctx, cancel := context.WithCancel(context.Background())
	op := &jobOp{
		job:    j,
		kind:   opKindConvert,
		useLLM: useLLM,
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	j.op = op
	j.status = statusQueued
	j.phase = "converting"
	j.errMsg = ""
	j.completedAt = time.Time{}
	j.useLLM = useLLM
	j.llmCalls = 0
	j.llmEffective = false
	now := time.Now()
	j.convertStage = stageState{status: stageQueued, requested: useLLM, startedAt: now}
	j.converted = convertedState{
		status: stageQueued,
		target: j.target,
		files:  []string{},
	}
	return op, true
}

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request, meta *reqMeta, id string) {
	j := s.lookupJob(id)
	if j == nil {
		writeAPIError(w, http.StatusNotFound, "job_not_found", "job not found")
		return
	}
	meta.setJobID(id)
	writeJSON(w, http.StatusOK, j.snapshot())
}

func (s *Server) handleJobLogs(w http.ResponseWriter, r *http.Request, meta *reqMeta, id string) {
	j := s.lookupJob(id)
	if j == nil {
		writeAPIError(w, http.StatusNotFound, "job_not_found", "job not found")
		return
	}
	meta.setJobID(id)

	tail := 200
	if raw := strings.TrimSpace(r.URL.Query().Get("tail")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			s.logReject(meta, "invalid_tail", "tail must be a non-negative integer")
			writeAPIError(w, http.StatusBadRequest, "invalid_tail", "tail must be a non-negative integer")
			return
		}
		if n == 0 {
			tail = -1 // all captured lines
		} else {
			tail = n
		}
	}
	lines := j.logLines(tail)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if len(lines) > 0 {
		_, _ = io.WriteString(w, strings.Join(lines, "\n")+"\n")
	}
}

func (s *Server) handleJobArchive(w http.ResponseWriter, r *http.Request, meta *reqMeta, id string) {
	j := s.lookupJob(id)
	if j == nil {
		writeAPIError(w, http.StatusNotFound, "job_not_found", "job not found")
		return
	}
	meta.setJobID(id)
	scope := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("scope")))
	if scope == "" {
		scope = "full"
	}
	if scope != "full" && scope != "draft" {
		s.logReject(meta, "invalid_scope", "scope must be full or draft")
		writeAPIError(w, http.StatusBadRequest, "invalid_scope", "scope must be full or draft")
		return
	}
	if scope == "draft" {
		if !draftArchiveAvailable(j) {
			writeAPIError(w, http.StatusConflict, "draft_not_available", "no draft artifacts are available")
			return
		}
	} else {
		snap := j.snapshot()
		if snap.Status != statusDone {
			writeAPIError(w, http.StatusConflict, "job_not_done", "job has not completed successfully")
			return
		}
	}
	s.serveJobArchive(w, r, j, scope)
}

func draftArchiveAvailable(j *job) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed && j.op != nil {
		return false
	}
	if j.status == statusQueued || j.status == statusRunning {
		return false
	}
	if j.draftStage.status == stageDone || j.draftStage.status == stageSkipped {
		return true
	}
	return len(j.mappings) > 0 || len(j.scenarioArtifacts) > 0
}

func (s *Server) handleDeleteJob(w http.ResponseWriter, r *http.Request, meta *reqMeta, id string) {
	j := s.lookupJob(id)
	if j == nil {
		writeAPIError(w, http.StatusNotFound, "job_not_found", "job not found")
		return
	}
	meta.setJobID(id)
	if op := j.closeAndCancelActive(); op != nil {
		select {
		case <-op.done:
		case <-time.After(10 * time.Second):
			s.logger.Warn("job delete wait timed out; cleaning workspace anyway", "job_id", id, "request_id", meta.requestID)
		}
	}

	s.mu.Lock()
	if s.jobs[id] == j {
		delete(s.jobs, id)
	}
	s.mu.Unlock()
	j.closeCollector()

	if err := os.RemoveAll(j.dir); err != nil {
		s.logger.Warn("job workspace cleanup failed", "job_id", id, "error", sanitizeErrorString(err, j))
	} else {
		s.logger.Info("job workspace cleaned", "job_id", id, "reason", "delete")
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) lookupJob(id string) *job {
	if id == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.jobs[id]
}

func (s *Server) jobsList() []*job {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*job, 0, len(s.jobs))
	for _, j := range s.jobs {
		out = append(out, j)
	}
	return out
}

func (s *Server) createJobFromUpload(w http.ResponseWriter, r *http.Request, meta *reqMeta, allowDraft bool) (*job, *jobOp, jobJSON, *apiError) {
	_, _ = s.pruneExpired(time.Now())

	id := newJobID()
	dir := filepath.Join(s.jobsDir, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, jobJSON{}, errAPI(http.StatusInternalServerError, "internal_error", "failed to create job workspace")
	}
	for _, sub := range []string{"input", "mappings", "out", "logs", "scenarios"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			_ = os.RemoveAll(dir)
			return nil, nil, jobJSON{}, errAPI(http.StatusInternalServerError, "internal_error", "failed to initialize job workspace")
		}
	}
	spec, aerr := s.parseUpload(w, r, dir, allowDraft)
	if aerr != nil {
		_ = os.RemoveAll(dir)
		if aerr.Status < 500 {
			s.logRejectStatus(meta, aerr.Status, aerr.Code, aerr.Msg)
		}
		return nil, nil, jobJSON{}, aerr
	}
	collector, err := newLogCollector(filepath.Join(dir, "logs", "captured.log"), dir, s.workRoot)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, nil, jobJSON{}, errAPI(http.StatusInternalServerError, "internal_error", "failed to initialize job logs")
	}

	j := newJob(s, id, dir, spec, collector)
	opKind := opKindAuto
	if spec.mode == modeDraft {
		opKind = opKindDraft
	}
	op, ok := j.prepareOp(opKind, spec.useLLM, statusQueued)
	if !ok {
		_ = os.RemoveAll(dir)
		return nil, nil, jobJSON{}, errAPI(http.StatusInternalServerError, "internal_error", "failed to initialize job operation")
	}
	s.mu.Lock()
	s.jobs[id] = j
	s.mu.Unlock()
	meta.setJobID(id)

	s.logger.Info("job created",
		"job_id", id,
		"target", spec.target,
		"mode", j.mode,
		"use_llm", spec.useLLM,
		"files", len(spec.files),
		"mappings", len(spec.mappings),
		"request_id", meta.requestID,
	)
	// Snapshot before launching the worker so the 202 response deterministically
	// reports the queued state.
	snap := j.snapshot()
	s.logger.Info("job queued", "job_id", id, "target", spec.target, "mode", j.mode)
	go s.runOp(j, op)
	return j, op, snap, nil
}

func (s *Server) logReject(meta *reqMeta, code, msg string) {
	s.logRejectStatus(meta, http.StatusBadRequest, code, msg)
}

func (s *Server) logRejectStatus(meta *reqMeta, status int, code, msg string) {
	attrs := []any{"code", code, "reason", msg, "status", status}
	if meta != nil {
		attrs = append(attrs, "request_id", meta.requestID)
		if jid := meta.getJobID(); jid != "" {
			attrs = append(attrs, "job_id", jid)
		}
	}
	s.logger.Warn("request rejected", attrs...)
}

func sanitizeErrorString(err error, j *job) string {
	if err == nil {
		return ""
	}
	return sanitizeText(err.Error(), j)
}

func isMaxBytesError(err error) bool {
	var mbe *http.MaxBytesError
	return errors.As(err, &mbe)
}
