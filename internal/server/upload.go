package server

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

type uploadSpec struct {
	target   string
	mode     string
	useLLM   bool
	files    []string // source paths relative to <job>/input, slash-separated
	mappings []string // mapping paths relative to <job>/mappings, slash-separated
}

var (
	errFileTooLarge = errors.New("file exceeds limit")
	errZipTooLarge  = errors.New("zip uncompressed bytes exceed limit")
)

func (s *Server) parseUpload(w http.ResponseWriter, r *http.Request, jobDir string, allowDraft bool) (*uploadSpec, *apiError) {
	c := s.cfg.Server
	if r.Body == nil {
		return nil, errAPI(http.StatusBadRequest, "invalid_upload", "multipart body is required")
	}
	if r.ContentLength > c.MaxUploadBytes {
		return nil, errAPI(http.StatusRequestEntityTooLarge, "upload_too_large", "upload exceeds total size limit")
	}
	r.Body = http.MaxBytesReader(w, r.Body, c.MaxUploadBytes)

	mr, err := r.MultipartReader()
	if err != nil {
		return nil, errAPI(http.StatusBadRequest, "invalid_upload", "expected a multipart/form-data body")
	}

	inputDir := filepath.Join(jobDir, "input")
	mappingsDir := filepath.Join(jobDir, "mappings")
	usedInput := map[string]bool{}
	usedMappings := map[string]bool{}
	var files, mappings []string

	targetRaw := ""
	modeRaw := ""
	useLLMRaw := ""
	targetSet, modeSet, useLLMSet := false, false, false
	archivePath := ""
	archiveCount := 0
	fileParts := 0

	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, multipartReadError(err)
		}
		name := part.FormName()
		filename := rawPartFilename(part)

		switch name {
		case "target", "useLLM", "mode":
			if filename != "" {
				_ = part.Close()
				return nil, errAPI(http.StatusBadRequest, "invalid_upload", "form field must not be a file")
			}
			val, rerr := readSmallField(part)
			_ = part.Close()
			if rerr != nil {
				return nil, multipartReadError(rerr)
			}
			switch name {
			case "target":
				if targetSet {
					return nil, errAPI(http.StatusBadRequest, "invalid_upload", "duplicate target field")
				}
				targetSet = true
				targetRaw = val
			case "mode":
				if modeSet {
					return nil, errAPI(http.StatusBadRequest, "invalid_upload", "duplicate mode field")
				}
				modeSet = true
				modeRaw = val
			default:
				if useLLMSet {
					return nil, errAPI(http.StatusBadRequest, "invalid_upload", "duplicate useLLM field")
				}
				useLLMSet = true
				useLLMRaw = val
			}
		case "files", "mapping", "archive":
			if filename == "" {
				_ = part.Close()
				return nil, errAPI(http.StatusBadRequest, "invalid_upload", "file field requires a filename")
			}
			base, nerr := validateUploadFilename(filename)
			if nerr != nil {
				_ = part.Close()
				return nil, nerr
			}
			switch name {
			case "archive":
				if archiveCount > 0 {
					_ = part.Close()
					return nil, errAPI(http.StatusBadRequest, "invalid_upload", "only one archive is allowed")
				}
				if !strings.EqualFold(path.Ext(base), ".zip") {
					_ = part.Close()
					return nil, errAPI(http.StatusBadRequest, "invalid_extension", "archive must be a .zip file")
				}
				archivePath = filepath.Join(jobDir, ".upload.zip")
				cerr := copyToFile(archivePath, part, c.MaxUploadBytes, os.O_CREATE|os.O_WRONLY|os.O_TRUNC)
				_ = part.Close()
				if cerr != nil {
					return nil, fileCopyError(cerr, "upload_too_large")
				}
				archiveCount++
			case "files":
				if !hasSourceExt(base) {
					_ = part.Close()
					return nil, errAPI(http.StatusBadRequest, "invalid_extension", "source files must be .pc, .pcf, .spz or .spc")
				}
				fileParts++
				if fileParts > c.MaxFiles {
					_ = part.Close()
					return nil, errAPI(http.StatusBadRequest, "too_many_files", "too many uploaded files")
				}
				if err := os.MkdirAll(inputDir, 0o700); err != nil {
					_ = part.Close()
					return nil, errAPI(http.StatusInternalServerError, "internal_error", "failed to create input directory")
				}
				rel, werr := writeStagedFile(inputDir, base, usedInput, part, c.MaxFileBytes)
				_ = part.Close()
				if werr != nil {
					return nil, fileCopyError(werr, "file_too_large")
				}
				files = append(files, rel)
			case "mapping":
				if !hasMappingExt(base) {
					_ = part.Close()
					return nil, errAPI(http.StatusBadRequest, "invalid_extension", "mapping files must be .yaml or .yml")
				}
				fileParts++
				if fileParts > c.MaxFiles {
					_ = part.Close()
					return nil, errAPI(http.StatusBadRequest, "too_many_files", "too many uploaded files")
				}
				if err := os.MkdirAll(mappingsDir, 0o700); err != nil {
					_ = part.Close()
					return nil, errAPI(http.StatusInternalServerError, "internal_error", "failed to create mappings directory")
				}
				rel, werr := writeStagedFile(mappingsDir, base, usedMappings, part, c.MaxFileBytes)
				_ = part.Close()
				if werr != nil {
					return nil, fileCopyError(werr, "file_too_large")
				}
				mappings = append(mappings, rel)
			}
		default:
			_ = part.Close()
			return nil, errAPI(http.StatusBadRequest, "invalid_upload", "unknown form field")
		}
	}

	if archivePath != "" {
		defer os.Remove(archivePath)
		if len(files) > 0 {
			return nil, errAPI(http.StatusBadRequest, "archive_conflict", "upload either files or archive, not both")
		}
		extracted, aerr := s.extractArchive(archivePath, inputDir, usedInput)
		if aerr != nil {
			return nil, aerr
		}
		files = append(files, extracted...)
	}
	if len(files) == 0 {
		return nil, errAPI(http.StatusBadRequest, "no_files", "at least one Pro*C source file is required")
	}

	target := strings.ToLower(strings.TrimSpace(targetRaw))
	if target == "" {
		target = "go"
	}
	switch target {
	case "go", "py", "cs":
	default:
		return nil, errAPI(http.StatusBadRequest, "invalid_target", "target must be go, py or cs")
	}

	useLLM := false
	switch strings.ToLower(strings.TrimSpace(useLLMRaw)) {
	case "", "false":
		useLLM = false
	case "true":
		useLLM = true
	default:
		return nil, errAPI(http.StatusBadRequest, "invalid_use_llm", "useLLM must be true or false")
	}
	if useLLM && !c.AllowLLM {
		return nil, errAPI(http.StatusBadRequest, "llm_not_allowed", "useLLM is disabled on this server")
	}

	mode := strings.ToLower(strings.TrimSpace(modeRaw))
	if mode == "" {
		mode = modeAuto
	}
	switch mode {
	case modeAuto:
	case modeDraft:
		if !allowDraft {
			return nil, errAPI(http.StatusBadRequest, "invalid_mode", "draft mode is not supported on this endpoint")
		}
		if target == "py" {
			return nil, errAPI(http.StatusBadRequest, "invalid_mode", "draft mode is not supported for target py")
		}
	default:
		return nil, errAPI(http.StatusBadRequest, "invalid_mode", "mode must be auto or draft")
	}

	sort.Strings(files)
	sort.Strings(mappings)
	return &uploadSpec{target: target, mode: mode, useLLM: useLLM, files: files, mappings: mappings}, nil
}

func rawPartFilename(part *multipart.Part) string {
	cd := part.Header.Get("Content-Disposition")
	if cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil {
			if fn, ok := params["filename"]; ok {
				return fn
			}
		}
	}
	return part.FileName()
}

func multipartReadError(err error) *apiError {
	if isMaxBytesError(err) {
		return errAPI(http.StatusRequestEntityTooLarge, "upload_too_large", "upload exceeds total size limit")
	}
	var ae *apiError
	if errors.As(err, &ae) {
		return ae
	}
	return errAPI(http.StatusBadRequest, "invalid_upload", "malformed multipart upload")
}

func fileCopyError(err error, tooLargeCode string) *apiError {
	if isMaxBytesError(err) {
		return errAPI(http.StatusRequestEntityTooLarge, "upload_too_large", "upload exceeds total size limit")
	}
	if errors.Is(err, errFileTooLarge) {
		return errAPI(http.StatusRequestEntityTooLarge, tooLargeCode, "file exceeds size limit")
	}
	if errors.Is(err, errZipTooLarge) {
		return errAPI(http.StatusRequestEntityTooLarge, "zip_too_large", "archive exceeds uncompressed size limit")
	}
	return errAPI(http.StatusInternalServerError, "internal_error", "failed to store uploaded file")
}

func readSmallField(r io.Reader) (string, error) {
	b, err := io.ReadAll(io.LimitReader(r, 1025))
	if err != nil {
		return "", err
	}
	if len(b) > 1024 {
		return "", errAPI(http.StatusBadRequest, "invalid_upload", "form field is too long")
	}
	return strings.TrimSpace(string(b)), nil
}

func validateUploadFilename(filename string) (string, *apiError) {
	name := strings.TrimSpace(filename)
	if name == "" || len(name) > 255 {
		return "", errAPI(http.StatusBadRequest, "invalid_file_name", "file name must be a non-empty basename")
	}
	if strings.ContainsAny(name, "/\\") || strings.Contains(name, ":") {
		return "", errAPI(http.StatusBadRequest, "invalid_file_name", "file name must be a safe basename")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", errAPI(http.StatusBadRequest, "invalid_file_name", "file name contains control characters")
		}
	}
	if name == "." || name == ".." || strings.HasPrefix(name, ".") {
		return "", errAPI(http.StatusBadRequest, "invalid_file_name", "dotfiles are not allowed")
	}
	if isForbiddenUploadName(name) {
		return "", errAPI(http.StatusBadRequest, "invalid_file_name", "config and template files are not accepted")
	}
	return name, nil
}

func isForbiddenUploadName(name string) bool {
	switch strings.ToLower(name) {
	case ".tuxconv.yaml", ".tuxconv.yml", "tuxconv.yaml", "tuxconv.yml",
		"config", "config.yaml", "config.yml",
		"templates", "templates.yaml", "templates.yml":
		return true
	}
	return false
}

func hasSourceExt(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".pc", ".pcf", ".spz", ".spc":
		return true
	}
	return false
}

func hasMappingExt(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".yaml", ".yml":
		return true
	}
	return false
}

func uniqueRel(used map[string]bool, rel string) string {
	rel = path.Clean(rel)
	if !used[rel] {
		used[rel] = true
		return rel
	}
	dir := path.Dir(rel)
	if dir == "." {
		dir = ""
	}
	base := path.Base(rel)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for i := 2; ; i++ {
		candBase := fmt.Sprintf("%s-%d%s", stem, i, ext)
		cand := candBase
		if dir != "" {
			cand = dir + "/" + candBase
		}
		if !used[cand] {
			used[cand] = true
			return cand
		}
	}
}

func safeJoin(baseDir, rel string) (string, error) {
	clean := path.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("unsafe relative path")
	}
	full := filepath.Join(baseDir, filepath.FromSlash(clean))
	check, err := filepath.Rel(baseDir, full)
	if err != nil || check == ".." || strings.HasPrefix(check, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes base directory")
	}
	return full, nil
}

func writeStagedFile(baseDir, rel string, used map[string]bool, r io.Reader, maxBytes int64) (string, error) {
	finalRel := uniqueRel(used, rel)
	full, err := safeJoin(baseDir, finalRel)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return "", err
	}
	if err := copyToFile(full, r, maxBytes, os.O_CREATE|os.O_WRONLY|os.O_EXCL); err != nil {
		_ = os.Remove(full)
		return "", err
	}
	return finalRel, nil
}

func copyToFile(dst string, r io.Reader, maxBytes int64, flags int) error {
	f, err := os.OpenFile(dst, flags, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()

	buf := make([]byte, 32*1024)
	var total int64
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > maxBytes {
				return errFileTooLarge
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				return werr
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	return nil
}

func validateZipEntryName(name string) error {
	if name == "" || len(name) > 1024 {
		return fmt.Errorf("invalid entry name")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("control character in entry name")
		}
	}
	if strings.Contains(name, "\\") {
		return fmt.Errorf("backslash in entry name")
	}
	if strings.HasPrefix(name, "/") || path.IsAbs(name) {
		return fmt.Errorf("absolute entry name")
	}
	if len(name) >= 2 && name[1] == ':' &&
		((name[0] >= 'a' && name[0] <= 'z') || (name[0] >= 'A' && name[0] <= 'Z')) {
		return fmt.Errorf("drive-qualified entry name")
	}
	trimmed := strings.TrimSuffix(name, "/")
	if trimmed == "" {
		return fmt.Errorf("empty entry name")
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("unsafe path segment")
		}
	}
	return nil
}

func isIgnoredZipEntry(name string) bool {
	trimmed := strings.TrimSuffix(name, "/")
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == "__MACOSX" {
			return true
		}
	}
	base := path.Base(trimmed)
	return base == ".DS_Store"
}

func (s *Server) extractArchive(zipPath, inputDir string, used map[string]bool) ([]string, *apiError) {
	c := s.cfg.Server
	f, err := os.Open(zipPath)
	if err != nil {
		return nil, errAPI(http.StatusInternalServerError, "internal_error", "failed to open archive")
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, errAPI(http.StatusInternalServerError, "internal_error", "failed to inspect archive")
	}
	zr, err := zip.NewReader(f, fi.Size())
	if err != nil {
		return nil, errAPI(http.StatusBadRequest, "invalid_zip", "archive is not a valid zip file")
	}
	if len(zr.File) > c.MaxFiles*4+16 {
		return nil, errAPI(http.StatusBadRequest, "too_many_files", "archive contains too many entries")
	}

	var sources []string
	var declaredTotal uint64
	var actualTotal uint64
	nonDirCount := 0
	maxZip := uint64(c.MaxZipUncompressedBytes)
	maxFile := uint64(c.MaxFileBytes)

	for _, zf := range zr.File {
		if err := validateZipEntryName(zf.Name); err != nil {
			return nil, errAPI(http.StatusBadRequest, "zip_invalid", "archive contains an unsafe entry name")
		}
		mode := zf.Mode()
		if mode&os.ModeSymlink != 0 {
			return nil, errAPI(http.StatusBadRequest, "zip_invalid", "archive contains a symlink entry")
		}
		isDir := mode.IsDir() || strings.HasSuffix(zf.Name, "/")
		if isDir {
			continue
		}
		if !mode.IsRegular() && mode.Type() != 0 {
			return nil, errAPI(http.StatusBadRequest, "zip_invalid", "archive contains a non-regular entry")
		}
		nonDirCount++
		if nonDirCount > c.MaxFiles {
			return nil, errAPI(http.StatusBadRequest, "too_many_files", "archive contains too many files")
		}

		if zf.UncompressedSize64 > maxZip-declaredTotal {
			return nil, errAPI(http.StatusRequestEntityTooLarge, "zip_too_large", "archive exceeds uncompressed size limit")
		}
		declaredTotal += zf.UncompressedSize64

		if isIgnoredZipEntry(zf.Name) {
			continue
		}
		base := path.Base(strings.TrimSuffix(zf.Name, "/"))
		if strings.HasPrefix(base, ".") {
			if hasSourceExt(base) {
				return nil, errAPI(http.StatusBadRequest, "invalid_file_name", "archive contains a dotfile source")
			}
			continue
		}
		if isForbiddenUploadName(base) {
			if hasMappingExt(base) || hasSourceExt(base) {
				return nil, errAPI(http.StatusBadRequest, "invalid_file_name", "config and template files are not accepted")
			}
			continue
		}
		if !hasSourceExt(base) {
			continue
		}
		if zf.UncompressedSize64 > maxFile {
			return nil, errAPI(http.StatusRequestEntityTooLarge, "file_too_large", "archive source exceeds per-file size limit")
		}

		rel := uniqueRel(used, strings.TrimSuffix(zf.Name, "/"))
		full, serr := safeJoin(inputDir, rel)
		if serr != nil {
			return nil, errAPI(http.StatusBadRequest, "zip_invalid", "archive contains an unsafe entry name")
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			return nil, errAPI(http.StatusInternalServerError, "internal_error", "failed to create input directory")
		}
		rc, oerr := zf.Open()
		if oerr != nil {
			return nil, errAPI(http.StatusBadRequest, "invalid_zip", "archive entry could not be read")
		}
		written, cerr := copyZipEntry(full, rc, maxFile, maxZip-actualTotal)
		_ = rc.Close()
		if cerr != nil {
			_ = os.Remove(full)
			if errors.Is(cerr, errFileTooLarge) {
				return nil, errAPI(http.StatusRequestEntityTooLarge, "file_too_large", "archive source exceeds per-file size limit")
			}
			if errors.Is(cerr, errZipTooLarge) {
				return nil, errAPI(http.StatusRequestEntityTooLarge, "zip_too_large", "archive exceeds uncompressed size limit")
			}
			return nil, errAPI(http.StatusInternalServerError, "internal_error", "failed to extract archive entry")
		}
		actualTotal += uint64(written)
		sources = append(sources, rel)
	}
	if len(sources) == 0 {
		return nil, errAPI(http.StatusBadRequest, "no_files", "archive contains no Pro*C source files")
	}
	return sources, nil
}

func copyZipEntry(dst string, r io.Reader, perFileMax, totalMax uint64) (int64, error) {
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	buf := make([]byte, 32*1024)
	var total uint64
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			total += uint64(n)
			if total > perFileMax {
				return 0, errFileTooLarge
			}
			if total > totalMax {
				return 0, errZipTooLarge
			}
			if _, werr := f.Write(buf[:n]); werr != nil {
				return 0, werr
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return 0, rerr
		}
	}
	return int64(total), nil
}
