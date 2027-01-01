package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"tux-migration-tool/internal/server"
	"tux-migration-tool/internal/telemetry"
)

// runServe implements `tuxconv serve`: the long-running HTTP API mode.
//
// The process stays thin: it parses the CLI overrides, resolves the run
// config (explicit -config > ./.tuxconv.yaml > TUXCONV_CONFIG > defaults),
// points server jobs at the same tuxconv binary via os.Executable(), and
// hands the signal-aware context to server.Run for graceful shutdown. All
// logging rides the telemetry logger initialized by main — never
// reinitialize it here.
func runServe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	configPath := fs.String("config", "", "Path to .tuxconv.yaml (default: ./.tuxconv.yaml when present, else defaults)")
	addr := fs.String("addr", "", "Listen address override (default: server.addr from config)")
	workDir := fs.String("work-dir", "", "Server work directory override (default: server.workDir from config)")

	flagArgs, positional := reorderArgs(args)
	if err := fs.Parse(flagArgs); err != nil {
		return err
	}
	if len(positional) > 0 {
		return fmt.Errorf("serve: unexpected arguments: %v", positional)
	}

	cfg, cfgSource, err := loadRunConfig(*configPath)
	if err != nil {
		return err
	}
	logConfigRouting(ctx, cfg, cfgSource)

	childConfigPath, err := resolveServeConfigPath(cfgSource)
	if err != nil {
		return err
	}
	binary, err := resolveServeBinary()
	if err != nil {
		return err
	}

	log := telemetry.Log(ctx)
	effectiveAddr := firstNonEmpty(*addr, cfg.Server.Addr)
	effectiveWorkDir := firstNonEmpty(*workDir, cfg.Server.WorkDir)
	log.Info("serve starting",
		"addr", effectiveAddr,
		"work_dir", effectiveWorkDir,
		"config", cfgSource,
		"binary", binary)

	srv, err := server.New(server.Options{
		Binary:     binary,
		ConfigPath: childConfigPath,
		Version:    version,
		Cfg:        cfg,
		Logger:     log,
		Addr:       *addr,
		WorkDir:    *workDir,
	})
	if err != nil {
		return fmt.Errorf("serve: %w", err)
	}

	runCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Release the signal handler once shutdown begins so a second SIGINT/
	// SIGTERM forces an immediate exit instead of being swallowed.
	go func() {
		<-runCtx.Done()
		stop()
	}()

	if err := srv.Run(runCtx); err != nil {
		if !(errors.Is(err, context.Canceled) && runCtx.Err() != nil) {
			log.Error("serve stopped", "error", err)
			return fmt.Errorf("serve: %w", err)
		}
	}
	log.Info("serve stopped", "addr", effectiveAddr)
	return nil
}

// resolveServeConfigPath turns the config source reported by loadRunConfig
// into the absolute path passed to child engine invocations. The "defaults"
// sentinel (and empty) means no config file was loaded, so children get "".
func resolveServeConfigPath(cfgSource string) (string, error) {
	if cfgSource == "" {
		return "", nil
	}
	if cfgSource == "defaults" {
		// "defaults" is the no-file sentinel, but an explicit -config defaults
		// can legitimately name a real file; only treat it as a sentinel when
		// no such file exists.
		if _, err := os.Stat(cfgSource); err != nil {
			return "", nil
		}
	}
	abs, err := filepath.Abs(cfgSource)
	if err != nil {
		return "", fmt.Errorf("serve: resolve config path %q: %w", cfgSource, err)
	}
	return abs, nil
}

// resolveServeBinary resolves the current executable to an absolute path so
// job children invoke the same tuxconv binary regardless of job cwd.
func resolveServeBinary() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("serve: resolve executable: %w", err)
	}
	abs, err := filepath.Abs(exe)
	if err != nil {
		return "", fmt.Errorf("serve: resolve executable path %q: %w", exe, err)
	}
	return abs, nil
}
