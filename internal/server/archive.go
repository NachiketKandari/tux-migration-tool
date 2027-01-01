package server

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
)

type archiveSummary struct {
	ID             string     `json:"id"`
	Mode           string     `json:"mode"`
	Target         string     `json:"target"`
	UseLLM         bool       `json:"use_llm"`
	LLM            llmJSON    `json:"llm"`
	Stages         stagesJSON `json:"stages"`
	Files          []string   `json:"files"`
	Mappings       []string   `json:"mappings"`
	ConvertedFiles []string   `json:"converted_files"`
	ScenarioCount  int        `json:"scenario_count"`
	CreatedAt      string     `json:"created_at"`
	StartedAt      string     `json:"started_at"`
	CompletedAt    string     `json:"completed_at"`
	Notes          []string   `json:"notes"`
}

func (s *Server) serveJobArchive(w http.ResponseWriter, r *http.Request, j *job, scope string) {
	zipPath, size, err := s.buildArchive(j, scope)
	if err != nil {
		s.logger.Error("archive build failed", "job_id", j.id, "error", sanitizeErrorString(err, j))
		writeAPIError(w, http.StatusInternalServerError, "archive_failed", "failed to build archive")
		return
	}
	defer os.Remove(zipPath)

	f, err := os.Open(zipPath)
	if err != nil {
		s.logger.Error("archive open failed", "job_id", j.id, "error", sanitizeErrorString(err, j))
		writeAPIError(w, http.StatusInternalServerError, "archive_failed", "failed to open archive")
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="tuxconv-%s.zip"`, j.id))
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, f); err != nil {
		s.logger.Warn("archive stream failed", "job_id", j.id, "error", sanitizeErrorString(err, j))
	}
}

func (s *Server) buildArchive(j *job, scope string) (string, int64, error) {
	snap := j.snapshot()
	tmp, err := os.CreateTemp(s.workRoot, ".archive-*.zip")
	if err != nil {
		return "", 0, err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		return "", 0, err
	}
	zw := zip.NewWriter(tmp)

	mappingRels, err := addArchiveDir(zw, filepath.Join(j.dir, "mappings"), "mapping")
	if err != nil {
		_ = zw.Close()
		return "", 0, err
	}
	scenarioRels, err := addArchiveDir(zw, filepath.Join(j.dir, "scenarios"), "scenarios")
	if err != nil {
		_ = zw.Close()
		return "", 0, err
	}
	var convertedRels []string
	if scope == "full" {
		convertedRels, err = addArchiveDir(zw, filepath.Join(j.dir, "out"), "converted")
		if err != nil {
			_ = zw.Close()
			return "", 0, err
		}
	}

	mappings := snap.Mappings
	if len(mappingRels) > 0 {
		mappings = mappingRels
	}
	if mappings == nil {
		mappings = []string{}
	}
	files := snap.Files
	if files == nil {
		files = []string{}
	}
	if convertedRels == nil {
		convertedRels = []string{}
	}
	notes := snap.Notes
	if notes == nil {
		notes = []string{}
	}
	scenarioCount := len(scenarioRels)
	if scenarioCount == 0 {
		scenarioCount = len(snap.Scenarios.Artifacts)
	}
	mode := snap.Mode
	if mode == "" {
		mode = modeAuto
	}
	summary := archiveSummary{
		ID:             snap.ID,
		Mode:           mode,
		Target:         snap.Target,
		UseLLM:         snap.UseLLM,
		LLM:            snap.LLM,
		Stages:         snap.Stages,
		Files:          files,
		Mappings:       mappings,
		ConvertedFiles: convertedRels,
		ScenarioCount:  scenarioCount,
		CreatedAt:      snap.CreatedAt,
		StartedAt:      snap.StartedAt,
		CompletedAt:    snap.CompletedAt,
		Notes:          notes,
	}
	data, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		_ = zw.Close()
		return "", 0, err
	}
	data = append(data, '\n')
	hdr := &zip.FileHeader{Name: "summary.json", Method: zip.Deflate}
	sw, err := zw.CreateHeader(hdr)
	if err != nil {
		_ = zw.Close()
		return "", 0, err
	}
	if _, err := sw.Write(data); err != nil {
		_ = zw.Close()
		return "", 0, err
	}
	if err := zw.Close(); err != nil {
		return "", 0, err
	}
	if err := tmp.Close(); err != nil {
		return "", 0, err
	}
	info, err := os.Stat(tmpPath)
	if err != nil {
		return "", 0, err
	}
	cleanup = false
	return tmpPath, info.Size(), nil
}

func addArchiveDir(zw *zip.Writer, baseDir, prefix string) ([]string, error) {
	var rels []string
	err := filepath.WalkDir(baseDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) && p == baseDir {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, rerr := filepath.Rel(baseDir, p)
		if rerr != nil {
			return rerr
		}
		relSlash := filepath.ToSlash(rel)
		entryName := prefix + "/" + relSlash
		if verr := validateZipEntryName(entryName); verr != nil {
			return fmt.Errorf("unsafe archive entry name: %w", verr)
		}
		f, oerr := os.Open(p)
		if oerr != nil {
			return oerr
		}
		defer f.Close()
		info, ierr := f.Stat()
		if ierr != nil {
			return ierr
		}
		hdr := &zip.FileHeader{Name: entryName, Method: zip.Deflate}
		hdr.SetModTime(info.ModTime())
		w, cerr := zw.CreateHeader(hdr)
		if cerr != nil {
			return cerr
		}
		if _, cerr := io.Copy(w, f); cerr != nil {
			return cerr
		}
		rels = append(rels, relSlash)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(rels)
	return rels, nil
}
