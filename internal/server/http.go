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
		parts := strings.Split(rest, "/")
		if len(parts) == 0 || parts[0] == "" {
			writeAPIError(w, http.StatusNotFound, "not_found", "route not found")
			return
		}
		id := parts[0]
		switch {
		case len(parts) == 1:
			switch r.Method {
			case http.MethodGet:
				s.handleGetJob(w, r, meta, id)
			case http.MethodDelete:
				s.handleDeleteJob(w, r, meta, id)
			default:
				methodNotAllowed(w, http.MethodGet+", "+http.MethodDelete)
			}
			return
		case len(parts) == 2 && parts[1] == "logs":
			if r.Method != http.MethodGet {
				methodNotAllowed(w, http.MethodGet)
				return
			}
			s.handleJobLogs(w, r, meta, id)
			return
		case len(parts) == 2 && parts[1] == "archive":
			if r.Method != http.MethodGet {
				methodNotAllowed(w, http.MethodGet)
				return
			}
			s.handleJobArchive(w, r, meta, id)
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
	j, snap, aerr := s.createJobFromUpload(w, r, meta)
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

	j, _, aerr := s.createJobFromUpload(w, r, meta)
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
	case <-j.done:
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
	s.serveJobArchive(w, r, j)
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
	snap := j.snapshot()
	if snap.Status != "done" {
		writeAPIError(w, http.StatusConflict, "job_not_done", "job has not completed successfully")
		return
	}
	s.serveJobArchive(w, r, j)
}

func (s *Server) handleDeleteJob(w http.ResponseWriter, r *http.Request, meta *reqMeta, id string) {
	j := s.lookupJob(id)
	if j == nil {
		writeAPIError(w, http.StatusNotFound, "job_not_found", "job not found")
		return
	}
	meta.setJobID(id)
	j.cancel()
	select {
	case <-j.done:
	case <-time.After(10 * time.Second):
		s.logger.Warn("job delete wait timed out; cleaning workspace anyway", "job_id", id, "request_id", meta.requestID)
	}

	s.mu.Lock()
	if s.jobs[id] == j {
		delete(s.jobs, id)
	}
	s.mu.Unlock()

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

func (s *Server) createJobFromUpload(w http.ResponseWriter, r *http.Request, meta *reqMeta) (*job, jobJSON, *apiError) {
	_, _ = s.pruneExpired(time.Now())

	id := newJobID()
	dir := filepath.Join(s.jobsDir, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, jobJSON{}, errAPI(http.StatusInternalServerError, "internal_error", "failed to create job workspace")
	}
	for _, sub := range []string{"input", "mappings", "out", "logs"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			_ = os.RemoveAll(dir)
			return nil, jobJSON{}, errAPI(http.StatusInternalServerError, "internal_error", "failed to initialize job workspace")
		}
	}
	spec, aerr := s.parseUpload(w, r, dir)
	if aerr != nil {
		_ = os.RemoveAll(dir)
		if aerr.Status < 500 {
			s.logRejectStatus(meta, aerr.Status, aerr.Code, aerr.Msg)
		}
		return nil, jobJSON{}, aerr
	}
	collector, err := newLogCollector(filepath.Join(dir, "logs", "captured.log"), dir, s.workRoot)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, jobJSON{}, errAPI(http.StatusInternalServerError, "internal_error", "failed to initialize job logs")
	}

	j := newJob(s, id, dir, spec, collector)
	s.mu.Lock()
	s.jobs[id] = j
	s.mu.Unlock()
	meta.setJobID(id)

	s.logger.Info("job created",
		"job_id", id,
		"target", spec.target,
		"use_llm", spec.useLLM,
		"files", len(spec.files),
		"mappings", len(spec.mappings),
		"request_id", meta.requestID,
	)
	// Snapshot before launching the worker so the 202 response deterministically
	// reports the queued state.
	snap := j.snapshot()
	s.logger.Info("job queued", "job_id", id, "target", spec.target)
	go s.runJob(j)
	return j, snap, nil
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
