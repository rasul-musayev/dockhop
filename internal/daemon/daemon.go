// Package daemon runs one dockhop daemon: it owns the local endpoint, the
// single SSH connection, and the daemon.json state file.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/rasul-musayev/dockhop/internal/config"
	"github.com/rasul-musayev/dockhop/internal/proxy"
	"github.com/rasul-musayev/dockhop/internal/sshx"
)

// SSHConfig converts the persisted configuration into the SSH client
// configuration (sshx does not import config).
func SSHConfig(cfg config.Config) sshx.Config {
	r := cfg.Resolved
	return sshx.Config{
		Host:             cfg.Host,
		Hostname:         r.Hostname,
		Port:             r.Port,
		User:             r.User,
		IdentityFiles:    r.IdentityFiles,
		Identity:         cfg.Identity,
		KnownHosts:       cfg.KnownHosts,
		AcceptNewHostKey: cfg.AcceptNewHostKey,
		Keepalive:        cfg.KeepaliveDuration(),
		ConnectTimeout:   cfg.ConnectTimeoutDuration(),
		RemoteCommand:    cfg.RemoteCommand,
	}
}

// Deps are the injectable dependencies of Run.
type Deps struct {
	Log     *slog.Logger
	Version string
	// LogFile is recorded in daemon.json and status; defaults to
	// <stateDir>/dockhop.log.
	LogFile string
	// NewDialer overrides the SSH dialer factory (tests).
	NewDialer func(sshx.Config, *slog.Logger) sshx.Dialer
	// Tuning overrides (tests shorten them).
	OpenTimeout  time.Duration
	SlotsWait    time.Duration
	DrainTimeout time.Duration
}

// Run binds the endpoint, writes daemon.json, connects eagerly and serves
// until ctx is canceled, POST /_dockhop/shutdown arrives, or a fatal SSH error
// occurs. It removes daemon.json before returning.
func Run(ctx context.Context, cfg config.Config, stateDir string, deps Deps) error {
	log := deps.Log
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	logFile := deps.LogFile
	if logFile == "" {
		logFile = filepath.Join(stateDir, "dockhop.log")
	}

	ep, err := proxy.ParseEndpoint(cfg.Listen, runtime.GOOS)
	if err != nil {
		return err
	}
	ln, err := proxy.Listen(ep)
	if err != nil {
		return err
	}

	newDialer := deps.NewDialer
	if newDialer == nil {
		newDialer = func(c sshx.Config, l *slog.Logger) sshx.Dialer { return sshx.New(c, l) }
	}
	dialer := newDialer(SSHConfig(cfg), log)
	// Closed on every exit path; idempotent.
	defer dialer.Close()

	started := time.Now().UTC()
	p := &proxy.Proxy{
		Opener:       dialer,
		MaxConns:     cfg.MaxConns,
		Log:          log,
		Version:      deps.Version,
		PID:          os.Getpid(),
		Endpoint:     ep.URL,
		Host:         cfg.Host,
		StartedAt:    started,
		LogFile:      logFile,
		SSHStatus:    dialer.Status,
		OpenTimeout:  deps.OpenTimeout,
		SlotsWait:    deps.SlotsWait,
		DrainTimeout: deps.DrainTimeout,
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	p.OnShutdown = cancel

	st := State{
		PID:       os.Getpid(),
		Endpoint:  ep.URL,
		Host:      cfg.Host,
		StartedAt: started.Format(time.RFC3339),
		Version:   deps.Version,
		LogFile:   logFile,
	}
	if err := WriteState(stateDir, st); err != nil {
		ln.Close()
		return fmt.Errorf("write daemon.json: %w", err)
	}
	defer RemoveState(stateDir)

	log.Info("daemon starting", "endpoint", ep.URL, "host", cfg.Host, "pid", st.PID, "version", deps.Version)

	serveDone := make(chan error, 1)
	go func() { serveDone <- p.Serve(runCtx, ln) }()

	connectDone := make(chan error, 1)
	go func() { connectDone <- dialer.Connect(runCtx) }()

	var fatalErr error
	var serveErr error
	served := false
	for !served {
		select {
		case err := <-serveDone:
			serveErr = err
			served = true
		case err := <-connectDone:
			connectDone = nil
			if err == nil {
				log.Info("ssh connected", "host", cfg.Host)
				continue
			}
			if errors.Is(err, sshx.ErrFatal) {
				fatalErr = err
				cancel()
				serveErr = <-serveDone
				served = true
				continue
			}
			// Non-fatal: Connect only returns early when runCtx is done;
			// keep waiting for Serve to wind down.
			if runCtx.Err() == nil {
				log.Warn("ssh connect failed; will retry on first connection", "error", err)
			}
		}
	}
	cancel()
	if fatalErr != nil {
		log.Error("fatal ssh error; stopping daemon", "error", fatalErr)
		return fatalErr
	}
	if serveErr != nil {
		log.Error("proxy stopped with error", "error", serveErr)
		return serveErr
	}
	log.Info("daemon stopped", "endpoint", ep.URL)
	return nil
}
