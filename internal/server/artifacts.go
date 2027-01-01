package server

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

var (
	errUnsafeArtifactPath = errors.New("unsafe artifact path")
	errArtifactNotFound   = errors.New("artifact not found")
	errArtifactNotRegular = errors.New("artifact is not a regular file")
	errArtifactTooLarge   = errors.New("artifact exceeds size limit")
)

// validateRelPath accepts only clean, relative, slash-separated artifact paths:
// no absolute paths, drive letters, backslashes, control characters, empty
// segments, dotfiles, "." or "..".
func validateRelPath(rel string) (string, error) {
	if rel == "" || len(rel) > 1024 {
		return "", errUnsafeArtifactPath
	}
	if strings.HasPrefix(rel, "/") || strings.HasSuffix(rel, "/") {
		return "", errUnsafeArtifactPath
	}
	if strings.ContainsAny(rel, "\\:") {
		return "", errUnsafeArtifactPath
	}
	for _, r := range rel {
		if r < 0x20 || r == 0x7f {
			return "", errUnsafeArtifactPath
		}
	}
	segs := strings.Split(rel, "/")
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." || len(seg) > 255 {
			return "", errUnsafeArtifactPath
		}
		if strings.HasPrefix(seg, ".") {
			return "", errUnsafeArtifactPath
		}
	}
	return strings.Join(segs, "/"), nil
}

// resolveArtifactPath validates rel and walks it under root without following
// symlinks. Missing final components are reported via exists=false so writes
// can create files; reads treat them as not found.
func resolveArtifactPath(root, rel string) (full, norm string, exists bool, err error) {
	norm, err = validateRelPath(rel)
	if err != nil {
		return "", "", false, errUnsafeArtifactPath
	}
	if root == "" {
		return "", "", false, errUnsafeArtifactPath
	}
	fi, lerr := os.Lstat(root)
	if lerr != nil {
		if os.IsNotExist(lerr) {
			return "", norm, false, errArtifactNotFound
		}
		return "", "", false, lerr
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return "", "", false, errUnsafeArtifactPath
	}

	segs := strings.Split(norm, "/")
	cur := root
	exists = true
	for i, seg := range segs {
		cur = filepath.Join(cur, seg)
		info, serr := os.Lstat(cur)
		if serr != nil {
			if os.IsNotExist(serr) {
				exists = false
				break
			}
			return "", "", false, serr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", "", false, errUnsafeArtifactPath
		}
		if i < len(segs)-1 {
			if !info.IsDir() {
				return "", "", false, errArtifactNotRegular
			}
		} else if info.IsDir() || !info.Mode().IsRegular() {
			return "", "", false, errArtifactNotRegular
		}
	}

	full = filepath.Join(root, filepath.FromSlash(norm))
	check, rerr := filepath.Rel(root, full)
	if rerr != nil || check == ".." || strings.HasPrefix(check, ".."+string(filepath.Separator)) || filepath.IsAbs(check) {
		return "", "", false, errUnsafeArtifactPath
	}
	return full, norm, exists, nil
}

func readArtifactBounded(full string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(full)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errArtifactNotRegular
	}
	if fi.Size() > maxBytes {
		return nil, errArtifactTooLarge
	}
	b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > maxBytes {
		return nil, errArtifactTooLarge
	}
	return b, nil
}

func hashFile(full string) (string, error) {
	f, err := os.Open(full)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeFileAtomic(full string, data []byte) error {
	dir := filepath.Dir(full)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if fi, err := os.Lstat(dir); err != nil {
		return err
	} else if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return errUnsafeArtifactPath
	}
	tmp, err := os.CreateTemp(dir, ".tuxconv-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, full); err != nil {
		return err
	}
	cleanup = false
	return nil
}

var yamlLineRE = regexp.MustCompile(`line (\d+)`)

func validateMappingYAML(content string) (bool, string) {
	dec := yaml.NewDecoder(strings.NewReader(content))
	var node yaml.Node
	if err := dec.Decode(&node); err != nil {
		if errors.Is(err, io.EOF) {
			return true, ""
		}
		return false, yamlErrorMessage(err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err != nil {
		if errors.Is(err, io.EOF) {
			return true, ""
		}
		return false, yamlErrorMessage(err)
	}
	return false, "mapping YAML must contain a single document"
}

func yamlErrorMessage(err error) string {
	if m := yamlLineRE.FindStringSubmatch(err.Error()); m != nil && len(m) == 2 {
		return "mapping YAML is invalid at line " + m[1]
	}
	return "mapping YAML is invalid"
}

type artifactMeta struct {
	Path      string
	Size      int64
	UpdatedAt time.Time
}

func listArtifacts(root string, filter func(rel string) bool) ([]artifactMeta, error) {
	fi, err := os.Lstat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return []artifactMeta{}, nil
		}
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return nil, errUnsafeArtifactPath
	}
	out := []artifactMeta{}
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if _, verr := validateRelPath(relSlash); verr != nil {
			return nil
		}
		if filter != nil && !filter(relSlash) {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		out = append(out, artifactMeta{Path: relSlash, Size: info.Size(), UpdatedAt: info.ModTime()})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Path < out[k].Path })
	return out, nil
}

func scenarioKind(rel string) string {
	lower := strings.ToLower(path.Base(rel))
	switch {
	case strings.HasSuffix(lower, ".axes.json") || strings.HasSuffix(lower, ".axes.md"):
		return "axes"
	case strings.HasSuffix(lower, ".shared.json") || strings.HasSuffix(lower, ".shared.md"):
		return "shared"
	case strings.HasSuffix(lower, ".qreuse.json") || strings.HasSuffix(lower, ".qreuse.md"):
		return "qreuse"
	case strings.HasSuffix(lower, ".pc"):
		return "slice"
	default:
		return "other"
	}
}

func scanScenarioArtifacts(dir string) []scenarioArtifactJSON {
	metas, err := listArtifacts(dir, nil)
	if err != nil {
		return []scenarioArtifactJSON{}
	}
	out := make([]scenarioArtifactJSON, 0, len(metas))
	for _, m := range metas {
		out = append(out, scenarioArtifactJSON{
			Path: m.Path,
			Kind: scenarioKind(m.Path),
			Size: m.Size,
		})
	}
	return out
}

func listConvertedFiles(outDir string) []string {
	metas, err := listArtifacts(outDir, nil)
	if err != nil {
		return []string{}
	}
	out := make([]string, 0, len(metas))
	for _, m := range metas {
		out = append(out, m.Path)
	}
	return out
}

func contentTypeFor(rel string) string {
	switch strings.ToLower(path.Ext(rel)) {
	case ".json":
		return "application/json"
	case ".md":
		return "text/markdown; charset=utf-8"
	case ".xml":
		return "application/xml"
	case ".yaml", ".yml":
		return "text/yaml; charset=utf-8"
	case ".html", ".htm":
		// Never serve generated content as executable HTML.
		return "text/plain; charset=utf-8"
	default:
		return "text/plain; charset=utf-8"
	}
}

func parseBoolQuery(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}
