package server

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"path/filepath"
	"strconv"
)

type fileEntryJSON struct {
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	UpdatedAt string `json:"updated_at"`
}

type fileContentJSON struct {
	Path        string `json:"path"`
	Content     string `json:"content"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
}

func requireConvertedOutput(j *job) *apiError {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.status != statusDone || j.converted.status != stageDone {
		return errAPI(http.StatusConflict, "not_converted", "job has no converted output")
	}
	return nil
}

func (s *Server) handleListFiles(w http.ResponseWriter, r *http.Request, meta *reqMeta, id string) {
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
	if aerr := requireConvertedOutput(j); aerr != nil {
		writeAPIError(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	outDir := filepath.Join(j.dir, "out")
	metas, err := listArtifacts(outDir, nil)
	if err != nil {
		s.logger.Error("converted file list failed", "job_id", id, "error", sanitizeErrorString(err, j))
		writeAPIError(w, http.StatusInternalServerError, "internal_error", "failed to list converted files")
		return
	}
	entries := make([]fileEntryJSON, 0, len(metas))
	for _, m := range metas {
		entries = append(entries, fileEntryJSON{
			Path:      m.Path,
			Size:      m.Size,
			UpdatedAt: formatTime(m.UpdatedAt),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": entries})
}

func (s *Server) handleGetFile(w http.ResponseWriter, r *http.Request, meta *reqMeta, id, rel string) {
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
	if aerr := requireConvertedOutput(j); aerr != nil {
		writeAPIError(w, aerr.Status, aerr.Code, aerr.Msg)
		return
	}
	outDir := filepath.Join(j.dir, "out")
	full, norm, exists, err := resolveArtifactPath(outDir, rel)
	if err != nil {
		s.writeArtifactPathError(w, meta, j, err, "file_not_found")
		return
	}
	if !exists {
		writeAPIError(w, http.StatusNotFound, "file_not_found", "converted file not found")
		return
	}
	data, err := readArtifactBounded(full, s.cfg.Server.MaxFileBytes)
	if err != nil {
		s.writeArtifactReadError(w, meta, j, err, "file_too_large", "failed to read converted file")
		return
	}
	ct := contentTypeFor(norm)
	if parseBoolQuery(r.URL.Query().Get("raw")) {
		writeRawArtifact(w, data, ct)
		return
	}
	sum := sha256.Sum256(data)
	writeJSON(w, http.StatusOK, fileContentJSON{
		Path:        norm,
		Content:     string(data),
		ContentType: ct,
		Size:        int64(len(data)),
		SHA256:      hex.EncodeToString(sum[:]),
	})
}

func writeRawArtifact(w http.ResponseWriter, data []byte, contentType string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}
