// Package cli implements the dockhop commands: up, down, status, doctor,
// serve (hidden) and version.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/rasul-musayev/dockhop/internal/config"
	"github.com/rasul-musayev/dockhop/internal/daemon"
	"github.com/rasul-musayev/dockhop/internal/proxy"
	"github.com/rasul-musayev/dockhop/internal/sshx"
)

// Version and Commit are set from cmd/dockhop main (ldflags).
var (
	Version = "dev"
	Commit  = ""
)

// Injectable seams (tests replace them).
var (
	spawnFn      = daemon.Spawn
	readStateFn  = daemon.ReadState
	probeFn      = daemon.Probe
	shutdownFn   = proxy.RequestShutdown
	pollInterval = 100 * time.Millisecond
	runSSHFn     config.SSHRunner // nil = config.DefaultRunner
	executableFn = os.Executable
	signalCtxFn  = func() (context.Context, context.CancelFunc) {
		return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	}
	userHomeDir = os.UserHomeDir
)

const logRotateSize = 1 << 20 // 1 MB

// Main runs one dockhop command and returns the process exit code:
// 0 ok, 1 failure / not connected, 2 usage.
func Main(args []string, stdout, stderr io.Writer) int {
	e := &env{goos: runtime.GOOS, getenv: os.Getenv, stdout: stdout, stderr: stderr}
	if len(args) == 0 {
		e.usage()
		return 2
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "up":
		return e.cmdUp(rest)
	case "down":
		return e.cmdDown(rest)
	case "status":
		return e.cmdStatus(rest)
	case "doctor":
		return e.cmdDoctor(rest)
	case "serve":
		return e.cmdServe(rest)
	case "version":
		return e.cmdVersion(rest)
	case "help", "-h", "-help", "--help":
		e.usageTo(e.stdout)
		return 0
	default:
		fmt.Fprintf(e.stderr, "dockhop: unknown command %q\n\n", cmd)
		e.usage()
		return 2
	}
}

type env struct {
	goos           string
	getenv         func(string) string
	stdout, stderr io.Writer
}

type flagValues struct {
	host           string
	listen         string
	identity       string
	knownHosts     string
	acceptNew      bool
	keepalive      string
	connectTimeout string
	maxConns       int
	stateDir       string
	wait           time.Duration
	offline        bool
	force          bool
}

func addConfigFlags(fs *flag.FlagSet, fv *flagValues) {
	fs.StringVar(&fv.host, "host", "", "SSH host alias (resolved with ssh -G)")
	fs.StringVar(&fv.listen, "listen", "", "local endpoint URL (unix://<abs path> or npipe:////./pipe/<name>)")
	fs.StringVar(&fv.identity, "identity", "", "private key file (overrides ssh config IdentityFile)")
	fs.StringVar(&fv.knownHosts, "known-hosts", "", "known_hosts file (default ~/.ssh/known_hosts)")
	fs.BoolVar(&fv.acceptNew, "accept-new-host-key", false, "trust an unknown host key and append it to known_hosts")
	fs.StringVar(&fv.keepalive, "keepalive", "15s", "keepalive interval")
	fs.StringVar(&fv.connectTimeout, "connect-timeout", "10s", "SSH connect timeout")
	fs.IntVar(&fv.maxConns, "max-conns", 64, "maximum concurrent Docker connections")
	fs.StringVar(&fv.stateDir, "state-dir", "", "state directory (default per-user)")
}

// parseFlags builds and parses a FlagSet. It returns (nil, exit) when the
// command should end right away: exit 0 for --help, 2 for usage errors.
func (e *env) parseFlags(name string, args []string, setup func(fs *flag.FlagSet)) (*flag.FlagSet, int) {
	fs := flag.NewFlagSet("dockhop "+name, flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	setup(fs)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, 0
		}
		return nil, 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(e.stderr, "dockhop %s: unexpected argument %q\n", name, fs.Arg(0))
		return nil, 2
	}
	return fs, -1
}

// overridesFrom collects the configuration flags that were set explicitly.
func overridesFrom(fs *flag.FlagSet, fv *flagValues) config.Overrides {
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	var ov config.Overrides
	if set["host"] {
		v := fv.host
		ov.Host = &v
	}
	if set["listen"] {
		v := fv.listen
		ov.Listen = &v
	}
	if set["identity"] {
		v := fv.identity
		ov.Identity = &v
	}
	if set["known-hosts"] {
		v := fv.knownHosts
		ov.KnownHosts = &v
	}
	if set["accept-new-host-key"] {
		v := fv.acceptNew
		ov.AcceptNewHostKey = &v
	}
	if set["keepalive"] {
		v := fv.keepalive
		ov.Keepalive = &v
	}
	if set["connect-timeout"] {
		v := fv.connectTimeout
		ov.ConnectTimeout = &v
	}
	if set["max-conns"] {
		v := fv.maxConns
		ov.MaxConns = &v
	}
	return ov
}

// resolveStateDir applies flag > DOCKHOP_STATE_DIR > default.
func (e *env) resolveStateDir(fs *flag.FlagSet, fv *flagValues) string {
	sd := config.StateDir(e.goos, e.getenv)
	if ov := config.EnvOverrides(e.getenv); ov.StateDir != nil {
		sd = *ov.StateDir
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "state-dir" {
			sd = fv.stateDir
		}
	})
	return sd
}

func (e *env) usage() { e.usageTo(e.stderr) }

func (e *env) usageTo(w io.Writer) {
	fmt.Fprint(w, `dockhop - reach a remote Docker daemon over SSH through a local endpoint

Usage:
  dockhop up     [--host H] [--listen URL] [--identity F] [--known-hosts F]
                 [--accept-new-host-key] [--keepalive 15s] [--connect-timeout 10s]
                 [--max-conns 64] [--state-dir D] [--wait 15s]
  dockhop down   [--state-dir D] [--force]
  dockhop status [--state-dir D]
  dockhop doctor [--state-dir D] [--offline]
  dockhop version

Environment: DOCKHOP_HOST, DOCKHOP_LISTEN, DOCKHOP_STATE_DIR.
Precedence: flag > environment > config.json > default.
`)
}

func (e *env) cmdVersion(args []string) int {
	fs, code := e.parseFlags("version", args, func(*flag.FlagSet) {})
	if fs == nil {
		return code
	}
	v := Version
	if Commit != "" {
		v += " (" + Commit + ")"
	}
	fmt.Fprintf(e.stdout, "dockhop %s %s/%s\n", v, e.goos, runtime.GOARCH)
	return 0
}

// --- up ---------------------------------------------------------------------

func (e *env) cmdUp(args []string) int {
	var fv flagValues
	fs, code := e.parseFlags("up", args, func(fs *flag.FlagSet) {
		addConfigFlags(fs, &fv)
		fs.DurationVar(&fv.wait, "wait", 15*time.Second, "how long to wait for the SSH connection")
	})
	if fs == nil {
		return code
	}
	stateDir := e.resolveStateDir(fs, &fv)

	base := config.Defaults(e.goos, e.getenv)
	if existing, err := config.Load(stateDir); err == nil {
		base = *existing
	} else if !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(e.stderr, "dockhop up: %v\n", err)
		return 1
	}
	cfg := config.Merge(base, config.EnvOverrides(e.getenv))
	cfg = config.Merge(cfg, overridesFrom(fs, &fv))
	if strings.TrimSpace(cfg.Host) == "" {
		// Missing required flag is a usage error: exit 2 per the CLI contract.
		fmt.Fprintln(e.stderr, "dockhop up: no host configured: pass --host")
		return 2
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(e.stderr, "dockhop up: %v\n", err)
		return 1
	}

	rr, err := config.ResolveInfo(context.Background(), cfg.Host, runSSHFn)
	if err != nil {
		fmt.Fprintf(e.stderr, "dockhop up: %v\n", err)
		return 1
	}
	cfg.Resolved = rr.Resolved
	if cfg.Listen == "" {
		cfg.Listen = config.DefaultListen(e.goos, stateDir)
	}
	if _, err := proxy.ParseEndpoint(cfg.Listen, e.goos); err != nil {
		fmt.Fprintf(e.stderr, "dockhop up: %v\n", err)
		return 1
	}
	// Already running? Decide before saving config.json so a refused `up`
	// cannot overwrite the configuration of the daemon that is still serving.
	var running *proxy.Status
	var stale *daemon.State
	if st, rerr := readStateFn(stateDir); rerr == nil && st != nil {
		if status, perr := e.probeGrace(st, time.Second); perr == nil {
			if st.Endpoint != cfg.Listen || st.Host != cfg.Host {
				fmt.Fprintf(e.stderr, "dockhop up: a daemon for %s is already running at %s; run `dockhop down` first\n", st.Host, st.Endpoint)
				return 1
			}
			running = status
		} else {
			// Stale state (pid dead or control unreachable): clean and start fresh.
			stale = st
		}
	}

	if err := config.Save(stateDir, cfg); err != nil {
		fmt.Fprintf(e.stderr, "dockhop up: save config: %v\n", err)
		return 1
	}
	if running != nil {
		return e.awaitConnected(running, cfg.Host, fv.wait)
	}
	if stale != nil {
		daemon.RemoveState(stateDir)
		proxy.RemoveEndpointFile(stale.Endpoint)
	}

	// Something else already owns the requested endpoint.
	if status, perr := probeFn(cfg.Listen, 500*time.Millisecond); perr == nil {
		fmt.Fprintf(e.stderr, "dockhop up: endpoint busy: %s (owned by pid %d); set --listen or stop that process\n", cfg.Listen, status.PID)
		return 1
	}

	logFile := filepath.Join(stateDir, "dockhop.log")
	rotateLog(logFile, logRotateSize)
	exe, err := executableFn()
	if err != nil {
		fmt.Fprintf(e.stderr, "dockhop up: locate executable: %v\n", err)
		return 1
	}
	pid, err := spawnFn(exe, stateDir, logFile)
	if err != nil {
		fmt.Fprintf(e.stderr, "dockhop up: %v\n", err)
		return 1
	}

	deadline := time.Now().Add(fv.wait)
	sawState := false
	var lastErr error
	for {
		st, rerr := readStateFn(stateDir)
		if rerr == nil && st != nil {
			sawState = true
			if status, perr := probeFn(st.Endpoint, 500*time.Millisecond); perr == nil {
				if status.SSH.Connected {
					e.printSuccess(st.Endpoint, status.SSH.AcceptedHostKey)
					return 0
				}
				lastErr = errors.New(sshReason(status))
			} else {
				lastErr = perr
			}
		} else if !sawState && pid > 0 && !daemon.PIDAlive(pid) {
			// Give the state file one more chance before declaring an early exit.
			if st2, rerr2 := readStateFn(stateDir); rerr2 == nil && st2 != nil {
				continue
			}
			fmt.Fprintln(e.stderr, "dockhop up: daemon exited during startup")
			if tail := tailFile(logFile, 2048); tail != "" {
				fmt.Fprintln(e.stderr, tail)
			}
			return 1
		} else if sawState {
			// State existed and vanished: the daemon exited.
			fmt.Fprintln(e.stderr, "dockhop up: daemon exited during startup")
			if tail := tailFile(logFile, 2048); tail != "" {
				fmt.Fprintln(e.stderr, tail)
			}
			return 1
		} else {
			lastErr = errors.New("daemon has not written its state yet")
		}
		if time.Now().After(deadline) {
			if lastErr == nil {
				lastErr = errors.New("no status from daemon")
			}
			fmt.Fprintf(e.stderr, "dockhop up: not connected after %s: %v\n", fv.wait, lastErr)
			return 1
		}
		time.Sleep(pollInterval)
	}
}

// probeGrace probes a recorded endpoint, tolerating a daemon that is still
// binding for up to grace when its pid is alive.
func (e *env) probeGrace(st *daemon.State, grace time.Duration) (*proxy.Status, error) {
	deadline := time.Now().Add(grace)
	for {
		status, err := probeFn(st.Endpoint, 500*time.Millisecond)
		if err == nil {
			return status, nil
		}
		if !daemon.PIDAlive(st.PID) || time.Now().After(deadline) {
			return nil, err
		}
		time.Sleep(pollInterval)
	}
}

// awaitConnected polls the endpoint until ssh.connected or wait elapses.
func (e *env) awaitConnected(initial *proxy.Status, host string, wait time.Duration) int {
	deadline := time.Now().Add(wait)
	status := initial
	lastErr := sshReason(status)
	for {
		if status != nil && status.SSH.Connected {
			e.printSuccess(status.Endpoint, status.SSH.AcceptedHostKey)
			return 0
		}
		if time.Now().After(deadline) {
			fmt.Fprintf(e.stderr, "dockhop up: not connected to %s after %s: %s\n", host, wait, lastErr)
			return 1
		}
		time.Sleep(pollInterval)
		st, err := probeFn(status.Endpoint, 500*time.Millisecond)
		if err != nil {
			// The daemon may have exited; report what we know.
			fmt.Fprintf(e.stderr, "dockhop up: not connected to %s: %v\n", host, err)
			return 1
		}
		status = st
		lastErr = sshReason(status)
	}
}

func sshReason(st *proxy.Status) string {
	if st != nil && st.SSH.LastError != "" {
		return st.SSH.LastError
	}
	return "waiting for ssh connection"
}

// printSuccess writes the stable script output for `up`.
func (e *env) printSuccess(endpoint, acceptedHostKey string) {
	if acceptedHostKey != "" {
		fmt.Fprintf(e.stdout, "accepted host key: %s\n", acceptedHostKey)
	}
	fmt.Fprintf(e.stdout, "endpoint: %s\n", endpoint)
	fmt.Fprintf(e.stdout, "DOCKER_HOST=%s\n", endpoint)
}

// --- down -------------------------------------------------------------------

func (e *env) cmdDown(args []string) int {
	var fv flagValues
	fs, code := e.parseFlags("down", args, func(fs *flag.FlagSet) {
		fs.StringVar(&fv.stateDir, "state-dir", "", "state directory (default per-user)")
		fs.BoolVar(&fv.force, "force", false, "kill the daemon without asking it to shut down")
	})
	if fs == nil {
		return code
	}
	stateDir := e.resolveStateDir(fs, &fv)

	st, err := readStateFn(stateDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(e.stdout, "dockhop: not running")
			return 0
		}
		fmt.Fprintf(e.stderr, "dockhop down: %v\n", err)
		return 1
	}
	if fv.force {
		return e.killDaemon(stateDir, st)
	}
	if err := shutdownFn(st.Endpoint, 2*time.Second); err != nil {
		if daemon.PIDAlive(st.PID) && st.PID != os.Getpid() {
			return e.killDaemon(stateDir, st)
		}
		daemon.RemoveState(stateDir)
		proxy.RemoveEndpointFile(st.Endpoint)
		fmt.Fprintf(e.stdout, "cleaned stale state (%s was not running)\n", st.Host)
		return 0
	}
	// Wait up to 5s for the daemon to stop answering and remove its state.
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, perr := probeFn(st.Endpoint, 300*time.Millisecond)
		_, serr := readStateFn(stateDir)
		if perr != nil && errors.Is(serr, os.ErrNotExist) {
			break
		}
		if time.Now().After(deadline) {
			return e.killDaemon(stateDir, st)
		}
		time.Sleep(pollInterval)
	}
	proxy.RemoveEndpointFile(st.Endpoint)
	fmt.Fprintf(e.stdout, "stopped %s (%s)\n", st.Host, st.Endpoint)
	return 0
}

func (e *env) killDaemon(stateDir string, st *daemon.State) int {
	if st.PID > 0 && st.PID != os.Getpid() && daemon.PIDAlive(st.PID) {
		if !daemon.SameExecutable(st.PID) {
			// The recorded pid was reused by an unrelated process after a crash:
			// clean the state, never kill a process that is not dockhop.
			daemon.RemoveState(stateDir)
			proxy.RemoveEndpointFile(st.Endpoint)
			fmt.Fprintf(e.stdout, "cleaned stale state (%s pid %d is not dockhop)\n", st.Host, st.PID)
			return 0
		}
		if err := daemon.Kill(st.PID); err != nil {
			fmt.Fprintf(e.stderr, "dockhop down: kill pid %d: %v\n", st.PID, err)
			return 1
		}
		deadline := time.Now().Add(3 * time.Second)
		for daemon.PIDAlive(st.PID) && time.Now().Before(deadline) {
			time.Sleep(pollInterval)
		}
	}
	daemon.RemoveState(stateDir)
	proxy.RemoveEndpointFile(st.Endpoint)
	fmt.Fprintf(e.stdout, "killed %s (pid %d)\n", st.Host, st.PID)
	return 0
}

// --- status -----------------------------------------------------------------

func (e *env) cmdStatus(args []string) int {
	var fv flagValues
	fs, code := e.parseFlags("status", args, func(fs *flag.FlagSet) {
		fs.StringVar(&fv.stateDir, "state-dir", "", "state directory (default per-user)")
	})
	if fs == nil {
		return code
	}
	stateDir := e.resolveStateDir(fs, &fv)

	st, err := readStateFn(stateDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(e.stdout, "dockhop: not running")
			return 1
		}
		fmt.Fprintf(e.stderr, "dockhop status: %v\n", err)
		return 1
	}
	status, perr := probeFn(st.Endpoint, time.Second)
	if perr != nil {
		fmt.Fprintf(e.stdout, "dockhop: stale state: daemon pid %d (%s) is not answering on %s; run `dockhop up` to restart or `dockhop down` to clean up\n", st.PID, st.Host, st.Endpoint)
		return 1
	}
	b, err := json.MarshalIndent(status, "", "  ")
	if err != nil {
		fmt.Fprintf(e.stderr, "dockhop status: %v\n", err)
		return 1
	}
	fmt.Fprintln(e.stdout, string(b))
	return 0
}

// --- serve ------------------------------------------------------------------

func (e *env) cmdServe(args []string) int {
	var fv flagValues
	fs, code := e.parseFlags("serve", args, func(fs *flag.FlagSet) {
		addConfigFlags(fs, &fv)
	})
	if fs == nil {
		return code
	}
	stateDir := e.resolveStateDir(fs, &fv)

	cfg, err := config.Load(stateDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(e.stderr, "dockhop serve: no config.json in %s; run `dockhop up --host <host>` first\n", stateDir)
		} else {
			fmt.Fprintf(e.stderr, "dockhop serve: %v\n", err)
		}
		return 1
	}
	if cfg.Listen == "" {
		cfg.Listen = config.DefaultListen(e.goos, stateDir)
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(e.stderr, "dockhop serve: config: %v\n", err)
		return 1
	}
	if _, err := proxy.ParseEndpoint(cfg.Listen, e.goos); err != nil {
		fmt.Fprintf(e.stderr, "dockhop serve: %v\n", err)
		return 1
	}

	log := slog.New(slog.NewTextHandler(e.stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, stop := signalCtxFn()
	defer stop()
	if err := daemon.Run(ctx, *cfg, stateDir, daemon.Deps{Log: log, Version: Version}); err != nil {
		log.Error("serve failed", "error", err)
		return 1
	}
	return 0
}

// --- doctor -----------------------------------------------------------------

func (e *env) cmdDoctor(args []string) int {
	var fv flagValues
	fs, code := e.parseFlags("doctor", args, func(fs *flag.FlagSet) {
		fs.StringVar(&fv.stateDir, "state-dir", "", "state directory (default per-user)")
		fs.BoolVar(&fv.offline, "offline", false, "skip the remote docker probe")
	})
	if fs == nil {
		return code
	}
	stateDir := e.resolveStateDir(fs, &fv)
	failed := false
	ok := func(name, detail string) { fmt.Fprintf(e.stdout, "[ok]   %s: %s\n", name, detail) }
	warn := func(name, detail string) { fmt.Fprintf(e.stdout, "[warn] %s: %s\n", name, detail) }
	fail := func(name, detail string) { failed = true; fmt.Fprintf(e.stdout, "[fail] %s: %s\n", name, detail) }
	skip := func(name, detail string) { fmt.Fprintf(e.stdout, "[skip] %s: %s\n", name, detail) }

	// 1. state directory.
	if fi, err := os.Stat(stateDir); err == nil && fi.IsDir() {
		if tf, werr := os.CreateTemp(stateDir, ".doctor-*"); werr != nil {
			fail("state dir", fmt.Sprintf("%s is not writable: %v", stateDir, werr))
		} else {
			tf.Close()
			os.Remove(tf.Name())
			ok("state dir", stateDir)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		warn("state dir", stateDir+" does not exist yet (created by `dockhop up`)")
	} else if err != nil {
		fail("state dir", fmt.Sprintf("%s: %v", stateDir, err))
	} else {
		fail("state dir", stateDir+" is not a directory")
	}

	// 2. config.
	cfg, cfgErr := config.Load(stateDir)
	if cfgErr != nil {
		if errors.Is(cfgErr, os.ErrNotExist) {
			fail("config", fmt.Sprintf("no config.json in %s (run `dockhop up --host <host>`)", stateDir))
		} else {
			fail("config", cfgErr.Error())
		}
	} else {
		listen := cfg.Listen
		if listen == "" {
			listen = config.DefaultListen(e.goos, stateDir)
		}
		ok("config", fmt.Sprintf("host %s, listen %s", cfg.Host, listen))
		if err := cfg.Validate(); err != nil {
			fail("config", err.Error())
		}
	}

	// 3. resolution (live).
	var resolved *config.Resolved
	if cfg != nil {
		rr, err := config.ResolveInfo(context.Background(), cfg.Host, runSSHFn)
		switch {
		case err != nil:
			fail("resolution", err.Error())
		default:
			res := rr.Resolved
			resolved = &res
			detail := fmt.Sprintf("%s@%s:%d (via %s)", res.User, res.Hostname, res.Port, rr.Source)
			if diff := diffResolved(cfg.Resolved, res); diff != "" {
				warn("resolution", detail+"; differs from cached config.json ("+diff+"); run `dockhop up` to refresh")
			} else {
				ok("resolution", detail)
			}
			if res.User == "root" {
				warn("remote user", "resolved user is root: Docker access is root-equivalent on the remote host")
			}
		}

		// 4. known_hosts.
		khPath := cfg.KnownHosts
		if khPath == "" {
			home := ""
			if h, err := userHomeDir(); err == nil {
				home = h
			}
			khPath = filepath.Join(home, ".ssh", "known_hosts")
		}
		if resolved != nil {
			hostPort := net.JoinHostPort(resolved.Hostname, fmt.Sprintf("%d", resolved.Port))
			fps, err := sshx.KnownHostFingerprints(khPath, hostPort)
			switch {
			case err != nil:
				if cfg.AcceptNewHostKey {
					warn("known_hosts", fmt.Sprintf("%s unreadable (%v); --accept-new-host-key will create it on connect", khPath, err))
				} else {
					fail("known_hosts", fmt.Sprintf("%s: %v", khPath, err))
				}
			case len(fps) == 0:
				if cfg.AcceptNewHostKey {
					warn("known_hosts", fmt.Sprintf("no entry for %s in %s yet; --accept-new-host-key will add it on connect", hostPort, khPath))
				} else {
					fail("known_hosts", fmt.Sprintf("no host key for %s in %s (use --accept-new-host-key on `dockhop up`)", hostPort, khPath))
				}
			default:
				ok("known_hosts", fmt.Sprintf("%s: %s", hostPort, strings.Join(fps, ", ")))
			}
		} else {
			skip("known_hosts", "needs a resolved host")
		}
	} else {
		skip("resolution", "no config")
		skip("known_hosts", "no config")
	}

	// 5. daemon.
	st, derr := readStateFn(stateDir)
	switch {
	case derr != nil && errors.Is(derr, os.ErrNotExist):
		fail("daemon", "not running (run `dockhop up`)")
	case derr != nil:
		fail("daemon", derr.Error())
	default:
		status, perr := probeFn(st.Endpoint, time.Second)
		switch {
		case perr != nil:
			fail("daemon", fmt.Sprintf("stale state: pid %d (%s) is not answering on %s; run `dockhop down` and `dockhop up`", st.PID, st.Host, st.Endpoint))
		case !status.SSH.Connected:
			fail("daemon", fmt.Sprintf("running pid %d on %s, but ssh disconnected: %s", status.PID, status.Endpoint, sshReason(status)))
		default:
			ok("daemon", fmt.Sprintf("running pid %d on %s, ssh connected since %s (reconnects %d)", status.PID, status.Endpoint, status.SSH.Since, status.SSH.Reconnects))
		}
	}

	// 6. remote docker.
	switch {
	case fv.offline:
		skip("remote docker", "--offline")
	case cfg == nil:
		skip("remote docker", "no config")
	default:
		ctx, cancel := context.WithTimeout(context.Background(), cfg.ConnectTimeoutDuration()+5*time.Second)
		dialer := sshx.New(daemon.SSHConfig(*cfg), nil)
		path, err := func() (string, error) {
			defer dialer.Close()
			if err := dialer.Connect(ctx); err != nil {
				return "", err
			}
			return dialer.RemoteDockerPath(ctx)
		}()
		cancel()
		if err != nil {
			fail("remote docker", err.Error())
		} else {
			ok("remote docker", path)
		}
	}

	if failed {
		return 1
	}
	return 0
}

func diffResolved(cached, live config.Resolved) string {
	var diffs []string
	if cached.Hostname != live.Hostname {
		diffs = append(diffs, fmt.Sprintf("hostname %s -> %s", cached.Hostname, live.Hostname))
	}
	if cached.Port != live.Port {
		diffs = append(diffs, fmt.Sprintf("port %d -> %d", cached.Port, live.Port))
	}
	if cached.User != live.User {
		diffs = append(diffs, fmt.Sprintf("user %s -> %s", cached.User, live.User))
	}
	if strings.Join(cached.IdentityFiles, ",") != strings.Join(live.IdentityFiles, ",") {
		diffs = append(diffs, fmt.Sprintf("identity_files %v -> %v", cached.IdentityFiles, live.IdentityFiles))
	}
	return strings.Join(diffs, "; ")
}

// --- log helpers ------------------------------------------------------------

// rotateLog renames path to path+".old" when it exceeds maxSize bytes.
func rotateLog(path string, maxSize int64) {
	fi, err := os.Stat(path)
	if err != nil || fi.Size() <= maxSize {
		return
	}
	old := path + ".old"
	_ = os.Remove(old)
	_ = os.Rename(path, old)
}

// tailFile returns at most the last max bytes of path.
func tailFile(path string, max int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return ""
	}
	off := int64(0)
	if fi.Size() > max {
		off = fi.Size() - max
	}
	buf := make([]byte, fi.Size()-off)
	n, err := f.ReadAt(buf, off)
	if err != nil && n == 0 {
		return ""
	}
	return strings.TrimSpace(string(buf[:n]))
}
