package server

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"path/filepath"
)

type scenarioContentJSON struct {
	Path        string `json:"path"`
	Content     string `json:"content"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
}

func (s *Server) handleListScenarios(w http.ResponseWriter, r *http.Request, meta *reqMeta, id string) {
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
	snap := j.snapshot()
	writeJSON(w, http.StatusOK, snap.Scenarios)
}

func (s *Server) handleGetScenario(w http.ResponseWriter, r *http.Request, meta *reqMeta, id, rel string) {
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
	dir := filepath.Join(j.dir, "scenarios")
	full, norm, exists, err := resolveArtifactPath(dir, rel)
	if err != nil {
		s.writeArtifactPathError(w, meta, j, err, "scenario_not_found")
		return
	}
	if !exists {
		writeAPIError(w, http.StatusNotFound, "scenario_not_found", "scenario artifact not found")
		return
	}
	data, err := readArtifactBounded(full, s.cfg.Server.MaxFileBytes)
	if err != nil {
		s.writeArtifactReadError(w, meta, j, err, "scenario_too_large", "failed to read scenario artifact")
		return
	}
	ct := contentTypeFor(norm)
	if parseBoolQuery(r.URL.Query().Get("raw")) {
		writeRawArtifact(w, data, ct)
		return
	}
	sum := sha256.Sum256(data)
	writeJSON(w, http.StatusOK, scenarioContentJSON{
		Path:        norm,
		Content:     string(data),
		ContentType: ct,
		Size:        int64(len(data)),
		SHA256:      hex.EncodeToString(sum[:]),
	})
}
