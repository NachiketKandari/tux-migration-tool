package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

type mappingFileJSON struct {
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	UpdatedAt string `json:"updated_at"`
}

type mappingContentJSON struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	UpdatedAt string `json:"updated_at"`
}

type mappingPutRequest struct {
	Content    *string `json:"content"`
	BaseSHA256 string  `json:"base_sha256"`
}

type mappingPutJSON struct {
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	UpdatedAt string `json:"updated_at"`
	YAMLValid bool   `json:"yaml_valid"`
}

func jobIsBusy(j *job) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return true
	}
	return j.op != nil || j.status == statusQueued || j.status == statusRunning
}

func requireJobIdle(j *job) *apiError {
	if jobIsBusy(j) {
		return errAPI(http.StatusConflict, "job_busy", "job has an active operation")
	}
	return nil
}

func validateMappingPath(rel string) (string, *apiError) {
	norm, err := validateRelPath(rel)
	if err != nil {
		return "", errAPI(http.StatusBadRequest, "invalid_path", "invalid mapping path")
	}
	base := path.Base(norm)
	if !hasMappingExt(base) || isForbiddenUploadName(base) {
		return "", errAPI(http.StatusBadRequest, "invalid_path", "invalid mapping path")
	}
	return norm, nil
}

func (s *Server) handleListMappings(w http.ResponseWriter, r *http.Request, meta *reqMeta, id string) {
	j := s.lookupJob(id)
	if j == nil {
		writeAPIError(w, http.StatusNotFound, "job_not_found", "job not found")
		return
	}
	meta.setJobID(id)
	if aerr := requireJobIdle(j); aerr != nil {
		writeAPIError(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	dir := filepath.Join(j.dir, "mappings")
	metas, err := listArtifacts(dir, func(rel string) bool {
		base := path.Base(rel)
		return hasMappingExt(base) && !isForbiddenUploadName(base)
	})
	if err != nil {
		s.logger.Error("mapping list failed", "job_id", id, "error", sanitizeErrorString(err, j))
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "failed to list mappings")
		return
	}
	entries := make([]mappingFileJSON, 0, len(metas))
	for _, m := range metas {
		full, _, exists, rerr := resolveArtifactPath(dir, m.Path)
		if rerr != nil || !exists {
			continue
		}
		sum, herr := hashFile(full)
		if herr != nil {
			s.logger.Error("mapping hash failed", "job_id", id, "path", m.Path, "error", sanitizeErrorString(herr, j))
			writeAPIError(w, http.StatusInternalServerError, "internal_error", "failed to read mapping metadata")
			return
		}
		entries = append(entries, mappingFileJSON{
			Path:      m.Path,
			Size:      m.Size,
			SHA256:    sum,
			UpdatedAt: formatTime(m.UpdatedAt),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"mappings": entries})
}

func (s *Server) handleGetMapping(w http.ResponseWriter, r *http.Request, meta *reqMeta, id, rel string) {
	j := s.lookupJob(id)
	if j == nil {
		writeAPIError(w, http.StatusNotFound, "job_not_found", "job not found")
		return
	}
	meta.setJobID(id)
	if aerr := requireJobIdle(j); aerr != nil {
		writeAPIError(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	norm, aerr := validateMappingPath(rel)
	if aerr != nil {
		s.logRejectStatus(meta, aerr.Status, aerr.Code, aerr.Msg)
		writeAPIError(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	dir := filepath.Join(j.dir, "mappings")
	full, normOut, exists, err := resolveArtifactPath(dir, norm)
	if err != nil {
		s.writeArtifactPathError(w, meta, j, err, "mapping_not_found")
		return
	}
	if !exists {
		writeAPIError(w, http.StatusNotFound, "mapping_not_found", "mapping not found")
		return
	}
	data, err := readArtifactBounded(full, s.cfg.Server.MaxFileBytes)
	if err != nil {
		s.writeArtifactReadError(w, meta, j, err, "mapping_too_large", "failed to read mapping")
		return
	}
	sum := sha256.Sum256(data)
	updated := formatTime(fileModTimeOrNow(full))
	writeJSON(w, http.StatusOK, mappingContentJSON{
		Path:      normOut,
		Content:   string(data),
		Size:      int64(len(data)),
		SHA256:    hex.EncodeToString(sum[:]),
		UpdatedAt: updated,
	})
}

func (s *Server) handlePutMapping(w http.ResponseWriter, r *http.Request, meta *reqMeta, id, rel string) {
	j := s.lookupJob(id)
	if j == nil {
		writeAPIError(w, http.StatusNotFound, "job_not_found", "job not found")
		return
	}
	meta.setJobID(id)
	if aerr := requireJobIdle(j); aerr != nil {
		writeAPIError(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	if j.mode != modeDraft {
		writeAPIError(w, http.StatusConflict, "invalid_state", "only draft-mode jobs support mapping edits")
		return
	}
	norm, aerr := validateMappingPath(rel)
	if aerr != nil {
		s.logRejectStatus(meta, aerr.Status, aerr.Code, aerr.Msg)
		writeAPIError(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}

	maxBody := s.cfg.Server.MaxFileBytes
	if maxBody > (1<<62)/6 {
		maxBody = 1 << 62
	} else {
		maxBody = maxBody*6 + 4096 // JSON escaping can grow content substantially
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var req mappingPutRequest
	if err := dec.Decode(&req); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			s.logRejectStatus(meta, http.StatusRequestEntityTooLarge, "mapping_too_large", "mapping body exceeds size limit")
			writeAPIError(w, http.StatusRequestEntityTooLarge, "mapping_too_large", "mapping body exceeds size limit")
			return
		}
		s.logRejectStatus(meta, http.StatusBadRequest, "invalid_json", "request body must be JSON with content and optional base_sha256")
		writeAPIError(w, http.StatusBadRequest, "invalid_json", "request body must be JSON with content and optional base_sha256")
		return
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		s.logRejectStatus(meta, http.StatusBadRequest, "invalid_json", "request body must contain a single JSON object")
		writeAPIError(w, http.StatusBadRequest, "invalid_json", "request body must contain a single JSON object")
		return
	}
	if req.Content == nil {
		s.logRejectStatus(meta, http.StatusBadRequest, "invalid_json", "content field is required")
		writeAPIError(w, http.StatusBadRequest, "invalid_json", "content field is required")
		return
	}
	content := *req.Content
	if int64(len(content)) > s.cfg.Server.MaxFileBytes {
		s.logRejectStatus(meta, http.StatusRequestEntityTooLarge, "mapping_too_large", "mapping content exceeds size limit")
		writeAPIError(w, http.StatusRequestEntityTooLarge, "mapping_too_large", "mapping content exceeds size limit")
		return
	}
	if ok, msg := validateMappingYAML(content); !ok {
		s.logRejectStatus(meta, http.StatusUnprocessableEntity, "invalid_mapping", msg)
		writeAPIError(w, http.StatusUnprocessableEntity, "invalid_mapping", msg)
		return
	}

	j.mappingMu.Lock()
	defer j.mappingMu.Unlock()
	// Re-check under the mapping write lock: a conversion may have started
	// between the early idle check and acquiring this lock.
	if aerr := requireJobIdle(j); aerr != nil {
		writeAPIError(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	if j.mode != modeDraft {
		writeAPIError(w, http.StatusConflict, "invalid_state", "only draft-mode jobs support mapping edits")
		return
	}

	dir := filepath.Join(j.dir, "mappings")
	full, normOut, exists, err := resolveArtifactPath(dir, norm)
	if err != nil {
		if errors.Is(err, errArtifactNotFound) {
			full = filepath.Join(dir, filepath.FromSlash(norm))
			normOut = norm
			exists = false
		} else {
			s.writeArtifactPathError(w, meta, j, err, "mapping_not_found")
			return
		}
	}
	if base := strings.TrimSpace(req.BaseSHA256); base != "" {
		if !exists {
			s.logger.Warn("mapping conflict", "job_id", id, "path", normOut, "request_id", meta.requestID)
			writeAPIError(w, http.StatusConflict, "mapping_conflict", "mapping was modified since it was read")
			return
		}
		current, herr := hashFile(full)
		if herr != nil {
			s.logger.Error("mapping hash failed", "job_id", id, "path", normOut, "error", sanitizeErrorString(herr, j))
			writeAPIError(w, http.StatusInternalServerError, "internal_error", "failed to verify mapping revision")
			return
		}
		if current != base {
			s.logger.Warn("mapping conflict", "job_id", id, "path", normOut, "request_id", meta.requestID)
			writeAPIError(w, http.StatusConflict, "mapping_conflict", "mapping was modified since it was read")
			return
		}
	}

	if err := writeFileAtomic(full, []byte(content)); err != nil {
		if errors.Is(err, errUnsafeArtifactPath) {
			s.writeArtifactPathError(w, meta, j, err, "mapping_not_found")
			return
		}
		s.logger.Error("mapping write failed", "job_id", id, "path", normOut, "error", sanitizeErrorString(err, j))
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "failed to save mapping")
		return
	}
	sum := sha256.Sum256([]byte(content))
	hash := hex.EncodeToString(sum[:])
	updated := formatTime(fileModTimeOrNow(full))
	s.refreshMappings(j)

	s.logger.Info("mapping updated",
		"job_id", id,
		"path", normOut,
		"size", len(content),
		"sha256", hash,
		"created", !exists,
		"request_id", meta.requestID,
	)
	writeJSON(w, http.StatusOK, mappingPutJSON{
		Path:      normOut,
		Size:      int64(len(content)),
		SHA256:    hash,
		UpdatedAt: updated,
		YAMLValid: true,
	})
}

func fileModTimeOrNow(full string) time.Time {
	if fi, err := os.Lstat(full); err == nil && fi.Mode().IsRegular() {
		return fi.ModTime()
	}
	return time.Now()
}

func (s *Server) writeArtifactPathError(w http.ResponseWriter, meta *reqMeta, j *job, err error, notFoundCode string) {
	switch {
	case errors.Is(err, errUnsafeArtifactPath), errors.Is(err, errArtifactNotRegular):
		s.logRejectStatus(meta, http.StatusBadRequest, "invalid_path", "invalid artifact path")
		writeAPIError(w, http.StatusBadRequest, "invalid_path", "invalid artifact path")
	case errors.Is(err, errArtifactNotFound):
		writeAPIError(w, http.StatusNotFound, notFoundCode, "artifact not found")
	default:
		s.logger.Error("artifact access failed", "job_id", j.id, "error", sanitizeErrorString(err, j))
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "failed to access artifact")
	}
}

func (s *Server) writeArtifactReadError(w http.ResponseWriter, meta *reqMeta, j *job, err error, tooLargeCode, internalMsg string) {
	switch {
	case errors.Is(err, errArtifactTooLarge):
		s.logRejectStatus(meta, http.StatusRequestEntityTooLarge, tooLargeCode, "artifact exceeds size limit")
		writeAPIError(w, http.StatusRequestEntityTooLarge, tooLargeCode, "artifact exceeds size limit")
	case errors.Is(err, errUnsafeArtifactPath), errors.Is(err, errArtifactNotRegular):
		s.logRejectStatus(meta, http.StatusBadRequest, "invalid_path", "invalid artifact path")
		writeAPIError(w, http.StatusBadRequest, "invalid_path", "invalid artifact path")
	case errors.Is(err, os.ErrNotExist):
		writeAPIError(w, http.StatusNotFound, "artifact_not_found", "artifact not found")
	default:
		s.logger.Error("artifact read failed", "job_id", j.id, "error", sanitizeErrorString(err, j))
		writeAPIError(w, http.StatusInternalServerError, "internal_error", internalMsg)
	}
}
