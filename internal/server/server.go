// Package server implements the long-running HTTP API for `tuxconv serve`
// (docs/server-plan.md). Jobs execute the tuxconv binary as an isolated
// subprocess in a per-job workspace; the server owns upload validation,
// auth, concurrency/timeout limits, retention, archive packaging and
// structured logging.
package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"tux-migration-tool/internal/config"
)

// Options configures a Server.
type Options struct {
	Binary     string // absolute path to the tuxconv executable
	ConfigPath string // absolute path passed as -config to children; "" = defaults
	Version    string
	Cfg        *config.Config
	Logger     *slog.Logger // nil -> slog.Default()
	Addr       string       // optional override of cfg.Server.Addr
	WorkDir    string       // optional override of cfg.Server.WorkDir
}

type Server struct {
	cfg        *config.Config
	logger     *slog.Logger
	binary     string
	configPath string
	version    string
	addr       string
	workRoot   string
	jobsDir    string
	token      string
	authSource string // "none", "literal", "env"

	ephemeralWorkRoot bool

	mu      sync.Mutex
	jobs    map[string]*job
	httpSrv *http.Server

	sem     chan struct{}
	handler http.Handler
}

// New validates options/config and creates a Server. It does not listen;
// call Handler for in-process serving or Run to serve until ctx is done.
func New(opts Options) (*Server, error) {
	if strings.TrimSpace(opts.Binary) == "" {
		return nil, fmt.Errorf("server: binary path is required")
	}
	cfg := opts.Cfg
	if cfg == nil {
		cfg = config.Default()
	}
	if err := config.ValidateServer(cfg.Server); err != nil {
		return nil, fmt.Errorf("server: %w", err)
	}

	addr := strings.TrimSpace(opts.Addr)
	if addr == "" {
		addr = strings.TrimSpace(cfg.Server.Addr)
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return nil, fmt.Errorf("server: addr %q is not host:port: %w", addr, err)
	}

	token, authSource, err := resolveToken(cfg.Server)
	if err != nil {
		return nil, fmt.Errorf("server: %w", err)
	}
	if token == "" && !isLoopbackAddr(addr) {
		return nil, fmt.Errorf("server: refusing non-loopback addr %q without an auth token", addr)
	}

	workRoot := strings.TrimSpace(opts.WorkDir)
	if workRoot == "" {
		workRoot = strings.TrimSpace(cfg.Server.WorkDir)
	}
	ephemeral := false
	if workRoot == "" {
		// Never use a predictable fixed name under a world-writable temp dir:
		// a pre-created attacker-owned directory could hijack job workspaces
		// (and the child engine's cwd/config lookup). Create a unique 0700
		// directory per server start instead.
		workRoot, err = os.MkdirTemp("", "tuxconv-server-*")
		if err != nil {
			return nil, fmt.Errorf("server: creating work dir: %w", err)
		}
		ephemeral = true
	} else {
		workRoot, err = filepath.Abs(workRoot)
		if err != nil {
			return nil, fmt.Errorf("server: resolving work dir: %w", err)
		}
		if err := prepareWorkDir(workRoot); err != nil {
			return nil, fmt.Errorf("server: work dir: %w", err)
		}
	}
	if resolved, rerr := filepath.EvalSymlinks(workRoot); rerr == nil {
		workRoot = resolved
	}
	jobsDir := filepath.Join(workRoot, "jobs")
	if err := prepareWorkDir(jobsDir); err != nil {
		return nil, fmt.Errorf("server: jobs dir: %w", err)
	}

	configPath := strings.TrimSpace(opts.ConfigPath)
	if configPath != "" {
		configPath, err = filepath.Abs(configPath)
		if err != nil {
			return nil, fmt.Errorf("server: resolving config path: %w", err)
		}
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	s := &Server{
		cfg:               cfg,
		logger:            logger,
		binary:            opts.Binary,
		configPath:        configPath,
		version:           opts.Version,
		addr:              addr,
		workRoot:          workRoot,
		jobsDir:           jobsDir,
		token:             token,
		authSource:        authSource,
		ephemeralWorkRoot: ephemeral,
		jobs:              make(map[string]*job),
		sem:               make(chan struct{}, cfg.Server.MaxConcurrent),
	}
	s.handler = http.HandlerFunc(s.serveHTTP)
	return s, nil
}

// Handler returns the HTTP handler (auth, routes, request logging).
func (s *Server) Handler() http.Handler { return s.handler }

// Run serves HTTP until ctx is cancelled (graceful shutdown) or the listener
// fails. It also runs the retention cleanup ticker.
func (s *Server) Run(ctx context.Context) error {
	srv := &http.Server{
		Addr:              s.addr,
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	s.mu.Lock()
	s.httpSrv = srv
	s.mu.Unlock()

	authMode := "disabled"
	if s.token != "" {
		authMode = s.authSource
	}
	s.logger.Info("server started",
		"addr", s.addr,
		"work_dir", s.workRoot,
		"auth", authMode,
		"allow_llm", s.cfg.Server.AllowLLM,
		"max_concurrent", s.cfg.Server.MaxConcurrent,
		"version", s.version,
	)

	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		s.logger.Error("server listen failed", "addr", s.addr, "error", sanitizeErrorString(err, nil))
		return err
	}
	if s.token == "" && !isLoopbackListener(ln.Addr()) {
		_ = ln.Close()
		err := fmt.Errorf("server: refusing non-loopback bound address %q without an auth token", ln.Addr())
		s.logger.Error("server listen refused", "addr", s.addr, "error", err.Error())
		return err
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	tickCtx, stopTicker := context.WithCancel(ctx)
	defer stopTicker()
	go s.retentionLoop(tickCtx)

	// Opportunistic prune on startup.
	_, _ = s.pruneExpired(time.Now())

	select {
	case <-ctx.Done():
		s.logger.Info("server stopping", "addr", s.addr, "reason", "context_cancelled")
		shCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		shErr := s.Shutdown(shCtx)
		serveErr := <-errCh
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			s.logger.Error("server stopped", "addr", s.addr, "error", sanitizeErrorString(serveErr, nil))
			return serveErr
		}
		s.logger.Info("server stopped", "addr", s.addr)
		return shErr
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			s.logger.Info("server stopped", "addr", s.addr)
			return nil
		}
		s.logger.Error("server stopped", "addr", s.addr, "error", sanitizeErrorString(err, nil))
		return err
	}
}

// Shutdown gracefully stops the HTTP listener and cancels any active job
// operations, waiting for subprocess cleanup to complete until ctx expires.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	srv := s.httpSrv
	jobs := make([]*job, 0, len(s.jobs))
	for _, j := range s.jobs {
		jobs = append(jobs, j)
	}
	s.mu.Unlock()

	var ops []*jobOp
	for _, j := range jobs {
		if op := j.closeAndCancelActive(); op != nil {
			ops = append(ops, op)
		}
	}

	var err error
	if srv != nil {
		err = srv.Shutdown(ctx)
	}
	for _, op := range ops {
		select {
		case <-op.done:
		case <-ctx.Done():
			if err == nil {
				err = ctx.Err()
			}
			return err
		}
	}
	for _, j := range jobs {
		j.closeCollector()
	}
	if s.ephemeralWorkRoot {
		if remErr := os.RemoveAll(s.workRoot); remErr != nil && err == nil {
			err = remErr
		}
	}
	return err
}

// prepareWorkDir creates a private server directory and refuses symlinks or
// non-directories; chmod verifies effective ownership (another user's dir
// fails with a permission error instead of being reused).
func prepareWorkDir(path string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%q must not be a symlink", path)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%q is not a directory", path)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		return fmt.Errorf("setting 0700 permissions on %q: %w", path, err)
	}
	return nil
}

func isLoopbackListener(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok || tcp.IP == nil {
		return false
	}
	return tcp.IP.IsLoopback()
}

func resolveToken(c config.ServerConfig) (token, source string, err error) {
	literal := strings.TrimSpace(c.AuthToken)
	envName := strings.TrimSpace(c.AuthTokenEnv)
	if envName != "" {
		if v := strings.TrimSpace(os.Getenv(envName)); v != "" {
			return v, "env", nil
		}
		if literal != "" {
			return literal, "literal", nil
		}
		return "", "", fmt.Errorf("authTokenEnv %s is not set and no authToken fallback is configured", envName)
	}
	if literal != "" {
		return literal, "literal", nil
	}
	return "", "none", nil
}

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func newRequestID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("req-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func newJobID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("job-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func (s *Server) retentionLoop(ctx context.Context) {
	retention := time.Duration(s.cfg.Server.RetentionMinutes) * time.Minute
	interval := retention / 2
	if interval > time.Minute {
		interval = time.Minute
	}
	if interval < time.Second {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			if n, err := s.pruneExpired(now); err != nil {
				s.logger.Warn("retention cleanup error", "error", sanitizeErrorString(err, nil), "removed", n)
			}
		}
	}
}
