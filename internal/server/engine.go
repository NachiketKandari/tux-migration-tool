package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxCapturedLines     = 5000
	maxCapturedBytes     = 1 << 20
	maxCapturedFileBytes = 4 << 20
	maxCapturedLineLen   = 8192
	maxCapturedOutput    = 512 << 10
)

var llmCountRE = regexp.MustCompile(`(?i)\b(\d+)\s+llm\s+calls\b|\bllm_calls\s*=\s*(\d+)\b|\bllm\s+calls\s*[:=]\s*(\d+)\b`)

type logCollector struct {
	mu        sync.Mutex
	lines     []string
	totalSize int
	calls     int
	jobDir    string
	workRoot  string
	file      *os.File
	fileBytes int64
}

func newLogCollector(path, jobDir, workRoot string) (*logCollector, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	return &logCollector{lines: []string{}, jobDir: jobDir, workRoot: workRoot, file: f}, nil
}

func (c *logCollector) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.file != nil {
		_ = c.file.Close()
		c.file = nil
	}
}

func (c *logCollector) addLine(line string) {
	line = strings.TrimRight(line, "\r")
	line = sanitizeLogLine(line, c.jobDir, c.workRoot)
	c.mu.Lock()
	defer c.mu.Unlock()

	if m := llmCountRE.FindStringSubmatch(line); m != nil {
		for _, g := range m[1:] {
			if g != "" {
				if n, err := strconv.Atoi(g); err == nil {
					c.calls += n
				}
				break
			}
		}
	}

	c.lines = append(c.lines, line)
	c.totalSize += len(line) + 1
	for len(c.lines) > maxCapturedLines || (c.totalSize > maxCapturedBytes && len(c.lines) > 1) {
		c.totalSize -= len(c.lines[0]) + 1
		c.lines = c.lines[1:]
	}
	if c.file != nil && c.fileBytes < maxCapturedFileBytes {
		b := []byte(line + "\n")
		if remain := maxCapturedFileBytes - c.fileBytes; int64(len(b)) > remain {
			b = b[:remain]
		}
		if _, err := c.file.Write(b); err == nil {
			c.fileBytes += int64(len(b))
		}
	}
}

func (c *logCollector) llmCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func (c *logCollector) linesTail(tail int) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(c.lines)
	if n == 0 {
		return []string{}
	}
	var start int
	switch {
	case tail < 0:
		start = 0
	case tail == 0:
		return []string{}
	default:
		start = n - tail
		if start < 0 {
			start = 0
		}
	}
	out := make([]string, n-start)
	copy(out, c.lines[start:])
	return out
}

type lineWriter struct {
	mu  sync.Mutex
	c   *logCollector
	buf []byte
}

func newLineWriter(c *logCollector) *lineWriter {
	return &lineWriter{c: c}
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		idx := bytes.IndexByte(w.buf, '\n')
		if idx < 0 {
			break
		}
		line := string(w.buf[:idx])
		w.buf = w.buf[idx+1:]
		w.c.addLine(line)
	}
	if len(w.buf) > maxCapturedLineLen*2 {
		w.c.addLine(string(w.buf[:maxCapturedLineLen]))
		w.buf = append([]byte(nil), w.buf[maxCapturedLineLen:]...)
	}
	return len(p), nil
}

func (w *lineWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) > 0 {
		w.c.addLine(string(w.buf))
		w.buf = nil
	}
}

func sanitizeLogLine(s, jobDir, workRoot string) string {
	if jobDir != "" {
		s = strings.ReplaceAll(s, jobDir, "<job>")
	}
	if workRoot != "" {
		s = strings.ReplaceAll(s, workRoot, "<work>")
	}
	var b strings.Builder
	b.Grow(len(s))
	count := 0
	for _, r := range s {
		if count >= maxCapturedLineLen {
			b.WriteString("…")
			break
		}
		count++
		if r == '\t' {
			b.WriteRune(r)
		} else if r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func sanitizeText(s string, j *job) string {
	if s == "" {
		return ""
	}
	if j != nil {
		if j.dir != "" {
			s = strings.ReplaceAll(s, j.dir, "<job>")
		}
		if j.s != nil && j.s.workRoot != "" {
			s = strings.ReplaceAll(s, j.s.workRoot, "<work>")
		}
	}
	return s
}

type capBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *capBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < b.limit {
		remain := b.limit - b.buf.Len()
		if len(p) > remain {
			_, _ = b.buf.Write(p[:remain])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *capBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type engineResult struct {
	code   int
	calls  int
	stdout string
}

// withBaseArgsForJob builds subcommand args shared by every child: user args,
// -log-dir and -config when present. It intentionally does not add -no-llm so
// commands without an LLM flag (flow) can use it too.
func (s *Server) withBaseArgsForJob(j *job, sub string, rest ...string) []string {
	args := make([]string, 0, len(rest)+6)
	args = append(args, sub)
	args = append(args, rest...)
	args = append(args, "-log-dir", filepath.Join(j.dir, "logs"))
	if s.configPath != "" {
		args = append(args, "-config", s.configPath)
	}
	return args
}

func (s *Server) withCommonArgs(j *job, llmActive bool, sub string, rest ...string) []string {
	args := s.withBaseArgsForJob(j, sub, rest...)
	if !llmActive {
		args = append(args, "-no-llm")
	}
	return args
}

// execEngine runs the tuxconv binary with argv only (never a shell), records
// sanitized line logs in the job collector, and reports the exit code, the
// number of LLM calls observed for this command, and optionally captured
// stdout (used for read-only axes listings).
func (s *Server) execEngine(ctx context.Context, j *job, phase string, llmRequested bool, captureStdout bool, args []string) (engineResult, error) {
	start := time.Now()
	beforeCalls := j.collector.llmCalls()
	s.logger.Info("engine command started",
		"job_id", j.id,
		"phase", phase,
		"command", args[0],
		"args", args[1:],
		"llm_requested", llmRequested,
	)

	cmd := exec.CommandContext(ctx, s.binary, args...)
	cmd.Dir = j.dir
	cmd.Env = os.Environ()
	cmd.WaitDelay = 2 * time.Second
	stdout := newLineWriter(j.collector)
	stderr := newLineWriter(j.collector)
	var capBuf *capBuffer
	if captureStdout {
		capBuf = &capBuffer{limit: maxCapturedOutput}
		cmd.Stdout = io.MultiWriter(stdout, capBuf)
	} else {
		cmd.Stdout = stdout
	}
	cmd.Stderr = stderr

	err := cmd.Run()
	stdout.Flush()
	stderr.Flush()

	code := 0
	if err != nil {
		code = -1
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
	}
	calls := j.collector.llmCalls() - beforeCalls
	if calls < 0 {
		calls = 0
	}
	res := engineResult{code: code, calls: calls}
	if capBuf != nil {
		res.stdout = capBuf.String()
	}
	dur := time.Since(start)
	attrs := []any{
		"job_id", j.id,
		"phase", phase,
		"command", args[0],
		"exit_code", code,
		"duration_ms", float64(dur.Microseconds()) / 1000.0,
		"llm_requested", llmRequested,
		"llm_calls", calls,
	}
	if err != nil {
		attrs = append(attrs, "error", sanitizeErrorString(err, j))
	}
	s.logger.Info("engine command finished", attrs...)
	return res, err
}
