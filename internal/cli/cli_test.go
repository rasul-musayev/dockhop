package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rasul-musayev/dockhop/internal/config"
	"github.com/rasul-musayev/dockhop/internal/daemon"
	"github.com/rasul-musayev/dockhop/internal/proxy"
	"github.com/rasul-musayev/dockhop/internal/sshx/sshtest"
)

// resetSeams restores the package seams after a test that overrides them.
func resetSeams(t *testing.T) {
	t.Helper()
	origSpawn, origRead, origProbe, origShutdown, origPoll, origRunSSH, origExe :=
		spawnFn, readStateFn, probeFn, shutdownFn, pollInterval, runSSHFn, executableFn
	t.Cleanup(func() {
		spawnFn, readStateFn, probeFn, shutdownFn, pollInterval, runSSHFn, executableFn =
			origSpawn, origRead, origProbe, origShutdown, origPoll, origRunSSH, origExe
	})
}

// clearDockhopEnv makes DOCKHOP_* environment variables unset for a test.
func clearDockhopEnv(t *testing.T) {
	t.Helper()
	t.Setenv("DOCKHOP_HOST", "")
	t.Setenv("DOCKHOP_LISTEN", "")
	t.Setenv("DOCKHOP_STATE_DIR", "")
}

// shortDir returns a short temporary directory: AF_UNIX paths on Windows are
// limited to ~108 bytes and t.TempDir() embeds the test name.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "dh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func run(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := Main(args, &out, &errb)
	return code, out.String(), errb.String()
}

type cliRig struct {
	srv      *sshtest.Server
	stateDir string
	ident    string
	known    string
	listen   string
}

func newCLIRig(t *testing.T) *cliRig {
	t.Helper()
	clearDockhopEnv(t)
	resetSeams(t)
	srv := sshtest.Start(t)
	dir := t.TempDir()
	ident := filepath.Join(dir, "id_test")
	if err := os.WriteFile(ident, srv.ClientKeyPEM(), 0o600); err != nil {
		t.Fatal(err)
	}
	known := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(known, []byte(srv.KnownHostsLine()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stateDir := shortDir(t)
	listen := "unix://" + filepath.ToSlash(filepath.Join(stateDir, "docker.sock"))
	return &cliRig{srv: srv, stateDir: stateDir, ident: ident, known: known, listen: listen}
}

// cannedSSHG returns `ssh -G vps` output pointing at the test server.
func (r *cliRig) cannedSSHG() config.SSHRunner {
	return func(ctx context.Context, host string) (string, error) {
		if host != "vps" {
			return "", fmt.Errorf("unexpected host %q", host)
		}
		return fmt.Sprintf("hostname 127.0.0.1\nport %d\nuser test\nidentityfile %s\n", r.srv.Port, r.ident), nil
	}
}

// testConfig is the config `up` will persist for this rig.
func (r *cliRig) testConfig() config.Config {
	return config.Config{
		Version:        config.Version,
		Host:           "vps",
		Listen:         r.listen,
		RemoteCommand:  config.RemoteCommand,
		Identity:       r.ident,
		KnownHosts:     r.known,
		Keepalive:      "15s",
		ConnectTimeout: "2s",
		MaxConns:       8,
		Resolved:       config.Resolved{Hostname: "127.0.0.1", Port: r.srv.Port, User: "test", IdentityFiles: []string{r.ident}},
	}
}

// fakeDaemon is an in-process daemon started by a fake spawnFn.
type fakeDaemon struct {
	mu    sync.Mutex
	calls int
	stop  func()
}

func (f *fakeDaemon) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// startInProcess makes spawnFn start daemon.Run in this process against the
// config persisted in stateDir. It returns the fake daemon handle.
func startInProcess(t *testing.T, stateDir string) *fakeDaemon {
	t.Helper()
	f := &fakeDaemon{}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})
	spawnFn = func(exe, dir, logFile string) (int, error) {
		f.mu.Lock()
		f.calls++
		first := f.calls == 1
		f.mu.Unlock()
		if !first {
			return 0, fmt.Errorf("spawn called twice")
		}
		cfg, err := config.Load(dir)
		if err != nil {
			return 0, err
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = daemon.Run(ctx, *cfg, dir, daemon.Deps{Version: "0.1.0-test", LogFile: logFile})
		}()
		return 0, nil
	}
	return f
}

func TestVersionAndUsage(t *testing.T) {
	origVersion, origCommit := Version, Commit
	t.Cleanup(func() { Version, Commit = origVersion, origCommit })
	Version, Commit = "0.1.0-test", "abc1234"

	code, out, errb := run("version")
	if code != 0 || errb != "" {
		t.Fatalf("version: code %d stderr %q", code, errb)
	}
	want := fmt.Sprintf("dockhop 0.1.0-test (abc1234) %s/%s", runtime.GOOS, runtime.GOARCH)
	if strings.TrimSpace(out) != want {
		t.Errorf("version output = %q, want %q", strings.TrimSpace(out), want)
	}

	Commit = ""
	code, out, _ = run("version")
	if code != 0 || !strings.HasPrefix(strings.TrimSpace(out), "dockhop 0.1.0-test "+runtime.GOOS+"/") {
		t.Errorf("version without commit = %q code %d", out, code)
	}

	// help → 0 on stdout; no args / unknown command / bad flag → 2.
	if code, out, _ := run("--help"); code != 0 || !strings.Contains(out, "dockhop up") {
		t.Errorf("help: code %d out %q", code, out)
	}
	if code, _, errb := run(); code != 2 || !strings.Contains(errb, "Usage:") {
		t.Errorf("no args: code %d stderr %q", code, errb)
	}
	if code, _, errb := run("frobnicate"); code != 2 || !strings.Contains(errb, `unknown command "frobnicate"`) {
		t.Errorf("unknown command: code %d stderr %q", code, errb)
	}
	if code, _, _ := run("up", "--no-such-flag"); code != 2 {
		t.Errorf("bad flag: code %d, want 2", code)
	}
	if code, _, errb := run("status", "surplus"); code != 2 || !strings.Contains(errb, "unexpected argument") {
		t.Errorf("surplus arg: code %d stderr %q", code, errb)
	}
}

func TestUpRequiresHost(t *testing.T) {
	clearDockhopEnv(t)
	dir := t.TempDir()
	code, _, errb := run("up", "--state-dir", dir)
	if code != 2 || !strings.Contains(errb, "no host configured") {
		t.Fatalf("up without host: code %d stderr %q", code, errb)
	}
}

// TestUpHelpShowsHostFlag: the -host usage line must read as a flag with a
// string argument, not pick up "ssh -G" as the placeholder from backticks.
func TestUpHelpShowsHostFlag(t *testing.T) {
	code, _, errb := run("up", "--help")
	if code != 0 {
		t.Fatalf("up --help: code %d, want 0", code)
	}
	if !strings.Contains(errb, "-host string") || !strings.Contains(errb, "(resolved with ssh -G)") {
		t.Errorf("up --help missing host flag help: %q", errb)
	}
}

func TestUpStartAlreadyRunningAndDown(t *testing.T) {
	rig := newCLIRig(t)
	runSSHFn = rig.cannedSSHG()
	fake := startInProcess(t, rig.stateDir)

	args := []string{"up", "--state-dir", rig.stateDir, "--host", "vps", "--listen", rig.listen,
		"--identity", rig.ident, "--known-hosts", rig.known, "--wait", "5s"}
	code, out, errb := run(args...)
	if code != 0 {
		t.Fatalf("up: code %d stderr %q stdout %q", code, errb, out)
	}
	wantOut := "endpoint: " + rig.listen + "\nDOCKER_HOST=" + rig.listen + "\n"
	if out != wantOut {
		t.Errorf("up stdout = %q, want %q", out, wantOut)
	}
	if fake.CallCount() != 1 {
		t.Errorf("spawn called %d times, want 1", fake.CallCount())
	}

	// config.json persisted with merged flags and resolved host.
	saved, err := config.Load(rig.stateDir)
	if err != nil {
		t.Fatalf("config.json: %v", err)
	}
	if saved.Host != "vps" || saved.Listen != rig.listen || saved.Identity != rig.ident || saved.KnownHosts != rig.known {
		t.Errorf("saved config = %+v", saved)
	}
	if saved.Resolved.Hostname != "127.0.0.1" || saved.Resolved.Port != rig.srv.Port || saved.Resolved.User != "test" {
		t.Errorf("saved resolved = %+v", saved.Resolved)
	}
	if saved.MaxConns != 64 || saved.Keepalive != "15s" || saved.Version != config.Version {
		t.Errorf("saved defaults = %+v", saved)
	}
	if fi, err := os.Stat(filepath.Join(rig.stateDir, "config.json")); err != nil {
		t.Error(err)
	} else if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("config.json mode = %v, want 0600", fi.Mode().Perm())
	}

	// Second `up` (no flags beyond state-dir) is idempotent: same output, no
	// new spawn, still one daemon.
	code, out, errb = run("up", "--state-dir", rig.stateDir, "--wait", "5s")
	if code != 0 || out != wantOut {
		t.Fatalf("second up: code %d stdout %q stderr %q", code, out, errb)
	}
	if fake.CallCount() != 1 {
		t.Errorf("spawn called %d times after second up, want 1", fake.CallCount())
	}

	// status: 0, JSON with the expected fields.
	code, out, errb = run("status", "--state-dir", rig.stateDir)
	if code != 0 {
		t.Fatalf("status: code %d stderr %q", code, errb)
	}
	var st proxy.Status
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("status JSON: %v (%q)", err, out)
	}
	if st.Version != "0.1.0-test" || st.Host != "vps" || st.Endpoint != rig.listen || !st.SSH.Connected || st.PID != os.Getpid() {
		t.Errorf("status = %+v", st)
	}

	// down stops the daemon and removes state and endpoint.
	code, out, errb = run("down", "--state-dir", rig.stateDir)
	if code != 0 || !strings.Contains(out, "stopped vps") {
		t.Fatalf("down: code %d stdout %q stderr %q", code, out, errb)
	}
	if _, err := daemon.ReadState(rig.stateDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("daemon.json still present after down: %v", err)
	}
	if _, err := proxy.FetchStatus(rig.listen, 300*time.Millisecond); err == nil {
		t.Error("endpoint still answers after down")
	}

	// down again when stopped: exit 0.
	code, out, _ = run("down", "--state-dir", rig.stateDir)
	if code != 0 || !strings.Contains(out, "not running") {
		t.Errorf("second down: code %d stdout %q", code, out)
	}
	// status when stopped: exit 1.
	code, out, _ = run("status", "--state-dir", rig.stateDir)
	if code != 1 || !strings.Contains(out, "not running") {
		t.Errorf("status after down: code %d stdout %q", code, out)
	}
}

func TestUpTimesOutWithoutDaemon(t *testing.T) {
	clearDockhopEnv(t)
	resetSeams(t)
	rig := newCLIRig(t)
	runSSHFn = rig.cannedSSHG()
	spawnFn = func(exe, dir, logFile string) (int, error) { return 0, nil }
	pollInterval = 20 * time.Millisecond

	start := time.Now()
	code, _, errb := run("up", "--state-dir", rig.stateDir, "--host", "vps", "--listen", rig.listen,
		"--known-hosts", rig.known, "--wait", "300ms")
	if code != 1 || !strings.Contains(errb, "not connected after") {
		t.Fatalf("up timeout: code %d stderr %q", code, errb)
	}
	if d := time.Since(start); d < 250*time.Millisecond || d > 4*time.Second {
		t.Errorf("up timeout took %v, want ~300ms", d)
	}
	// config.json is still saved so `serve`/retry sees the configuration.
	if _, err := config.Load(rig.stateDir); err != nil {
		t.Errorf("config.json after timed-out up: %v", err)
	}
}

func TestUpReportsDaemonExit(t *testing.T) {
	clearDockhopEnv(t)
	resetSeams(t)
	rig := newCLIRig(t)
	runSSHFn = rig.cannedSSHG()
	pollInterval = 20 * time.Millisecond
	spawnFn = func(exe, dir, logFile string) (int, error) {
		if err := os.WriteFile(logFile, []byte("level=ERROR msg=\"serve failed\" error=\"endpoint busy: npipe:////./pipe/dockhop\"\n"), 0o600); err != nil {
			return 0, err
		}
		go func() {
			// Simulate a daemon that writes daemon.json, then dies.
			_ = daemon.WriteState(dir, daemon.State{PID: 0x3FFFFFF0, Endpoint: rig.listen, Host: "vps"})
			time.Sleep(150 * time.Millisecond)
			daemon.RemoveState(dir)
		}()
		return 0, nil
	}

	code, _, errb := run("up", "--state-dir", rig.stateDir, "--host", "vps", "--listen", rig.listen,
		"--known-hosts", rig.known, "--wait", "3s")
	if code != 1 {
		t.Fatalf("up exit code = %d, want 1 (stderr %q)", code, errb)
	}
	if !strings.Contains(errb, "daemon exited during startup") {
		t.Errorf("stderr = %q, want daemon exited during startup", errb)
	}
	if !strings.Contains(errb, "endpoint busy") {
		t.Errorf("stderr missing log tail: %q", errb)
	}
}

func TestDownCleansStaleState(t *testing.T) {
	clearDockhopEnv(t)
	resetSeams(t)
	dir := shortDir(t)
	ep := "unix://" + filepath.ToSlash(filepath.Join(dir, "docker.sock"))
	if err := daemon.WriteState(dir, daemon.State{PID: 0x3FFFFFF0, Endpoint: ep, Host: "vps"}); err != nil {
		t.Fatal(err)
	}
	// A leftover socket file from the crashed daemon.
	_ = os.WriteFile(filepath.Join(dir, "docker.sock"), nil, 0o600)

	code, out, errb := run("down", "--state-dir", dir)
	if code != 0 || !strings.Contains(out, "cleaned stale state") {
		t.Fatalf("down stale: code %d stdout %q stderr %q", code, out, errb)
	}
	if _, err := daemon.ReadState(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("daemon.json still present: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "docker.sock")); !os.IsNotExist(err) {
		t.Errorf("stale socket file still present: %v", err)
	}
}

func TestStatusStaleState(t *testing.T) {
	clearDockhopEnv(t)
	resetSeams(t)
	dir := shortDir(t)
	ep := "unix://" + filepath.ToSlash(filepath.Join(dir, "missing.sock"))
	// Live pid (this test process) but nothing answers on the endpoint.
	if err := daemon.WriteState(dir, daemon.State{PID: os.Getpid(), Endpoint: ep, Host: "vps"}); err != nil {
		t.Fatal(err)
	}
	code, out, _ := run("status", "--state-dir", dir)
	if code != 1 || !strings.Contains(out, "stale state") || !strings.Contains(out, "dockhop up") {
		t.Errorf("status stale: code %d stdout %q", code, out)
	}
}

func TestUpPrecedenceFlagOverEnvOverFile(t *testing.T) {
	clearDockhopEnv(t)
	resetSeams(t)
	rig := newCLIRig(t)
	type call struct{ host string }
	var calls []call
	runSSHFn = func(ctx context.Context, host string) (string, error) {
		calls = append(calls, call{host})
		return "", errors.New("stop here")
	}
	// Seed config.json with host "filehost".
	seed := config.Defaults(runtime.GOOS, os.Getenv)
	seed.Host = "filehost"
	if err := config.Save(rig.stateDir, seed); err != nil {
		t.Fatal(err)
	}

	// 1. flag beats env and file.
	t.Setenv("DOCKHOP_HOST", "envhost")
	code, _, _ := run("up", "--state-dir", rig.stateDir, "--host", "flaghost")
	if code != 1 {
		t.Fatalf("up code = %d, want 1", code)
	}
	// 2. env beats file.
	code, _, _ = run("up", "--state-dir", rig.stateDir)
	if code != 1 {
		t.Fatalf("up code = %d, want 1", code)
	}
	// 3. file used when neither is set.
	t.Setenv("DOCKHOP_HOST", "")
	code, _, _ = run("up", "--state-dir", rig.stateDir)
	if code != 1 {
		t.Fatalf("up code = %d, want 1", code)
	}
	want := []string{"flaghost", "envhost", "filehost"}
	if len(calls) != len(want) {
		t.Fatalf("resolve calls = %v, want %v", calls, want)
	}
	for i, w := range want {
		if calls[i].host != w {
			t.Errorf("resolve call %d host = %q, want %q", i, calls[i].host, w)
		}
	}
	// The failed resolutions must not have overwritten the file config.
	loaded, err := config.Load(rig.stateDir)
	if err != nil || loaded.Host != "filehost" {
		t.Errorf("config.json changed by failed up: %+v err %v", loaded, err)
	}
}

func TestUpProxyJumpFatal(t *testing.T) {
	clearDockhopEnv(t)
	resetSeams(t)
	rig := newCLIRig(t)
	runSSHFn = func(ctx context.Context, host string) (string, error) {
		return "hostname 127.0.0.1\nuser test\nport 22\nproxyjump bastion\n", nil
	}
	code, _, errb := run("up", "--state-dir", rig.stateDir, "--host", "vps", "--listen", rig.listen)
	if code != 1 || !strings.Contains(errb, "ProxyJump") || !strings.Contains(errb, "not supported in v0.1") {
		t.Errorf("up with ProxyJump: code %d stderr %q", code, errb)
	}
}

func TestDoctorHealthyAndOffline(t *testing.T) {
	rig := newCLIRig(t)
	runSSHFn = rig.cannedSSHG()
	startInProcess(t, rig.stateDir)

	// up persists config.json and starts the in-process daemon.
	code, _, errb := run("up", "--state-dir", rig.stateDir, "--host", "vps", "--listen", rig.listen,
		"--identity", rig.ident, "--known-hosts", rig.known, "--wait", "5s")
	if code != 0 {
		t.Fatalf("up: code %d stderr %q", code, errb)
	}

	code, out, errb := run("doctor", "--state-dir", rig.stateDir)
	if code != 0 {
		t.Fatalf("doctor: code %d\nstdout:\n%s\nstderr:\n%s", code, out, errb)
	}
	for _, want := range []string{
		"[ok]   state dir:",
		"[ok]   config: host vps",
		"[ok]   resolution: test@127.0.0.1:",
		"(via ssh -G)",
		"[ok]   known_hosts: 127.0.0.1:",
		"SHA256:",
		"[ok]   daemon: running pid ",
		"ssh connected since",
		"[ok]   remote docker: /usr/bin/docker",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor output missing %q:\n%s", want, out)
		}
	}

	// --offline skips the remote probe.
	code, out, _ = run("doctor", "--state-dir", rig.stateDir, "--offline")
	if code != 0 || !strings.Contains(out, "[skip] remote docker: --offline") {
		t.Errorf("doctor --offline: code %d\n%s", code, out)
	}
}

func TestDoctorFailures(t *testing.T) {
	t.Run("empty state dir", func(t *testing.T) {
		clearDockhopEnv(t)
		resetSeams(t)
		dir := shortDir(t)
		code, out, _ := run("doctor", "--state-dir", dir, "--offline")
		if code != 1 {
			t.Errorf("code = %d, want 1", code)
		}
		if !strings.Contains(out, "[fail] config:") || !strings.Contains(out, "[fail] daemon: not running") {
			t.Errorf("output:\n%s", out)
		}
	})

	t.Run("resolution differs and warnings", func(t *testing.T) {
		clearDockhopEnv(t)
		resetSeams(t)
		rig := newCLIRig(t)
		// Cached config has port srv.Port; live resolution now reports a
		// different port and root user.
		runSSHFn = func(ctx context.Context, host string) (string, error) {
			return fmt.Sprintf("hostname 127.0.0.1\nport %d\nuser root\n", rig.srv.Port+1), nil
		}
		cfg := rig.testConfig()
		cfg.AcceptNewHostKey = true
		kh := filepath.Join(t.TempDir(), "known_hosts")
		if err := os.WriteFile(kh, []byte(rig.srv.KnownHostsLine()+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg.KnownHosts = kh
		if err := config.Save(rig.stateDir, cfg); err != nil {
			t.Fatal(err)
		}
		code, out, _ := run("doctor", "--state-dir", rig.stateDir, "--offline")
		if !strings.Contains(out, "[warn] resolution:") || !strings.Contains(out, "differs from cached") {
			t.Errorf("missing resolution diff warning:\n%s", out)
		}
		if !strings.Contains(out, "[warn] remote user: resolved user is root") {
			t.Errorf("missing root warning:\n%s", out)
		}
		if !strings.Contains(out, "[fail] daemon: not running") {
			t.Errorf("missing daemon failure:\n%s", out)
		}
		if code != 1 {
			t.Errorf("code = %d, want 1", code)
		}
	})

	t.Run("proxyjump and missing known_hosts", func(t *testing.T) {
		clearDockhopEnv(t)
		resetSeams(t)
		rig := newCLIRig(t)
		runSSHFn = func(ctx context.Context, host string) (string, error) {
			return "hostname 127.0.0.1\nport 22\nuser test\nproxycommand ssh -W %h:%p bastion\n", nil
		}
		cfg := rig.testConfig()
		if err := config.Save(rig.stateDir, cfg); err != nil {
			t.Fatal(err)
		}
		code, out, _ := run("doctor", "--state-dir", rig.stateDir, "--offline")
		if code != 1 || !strings.Contains(out, "[fail] resolution:") || !strings.Contains(out, "ProxyCommand is set") {
			t.Errorf("code %d output:\n%s", code, out)
		}
		if !strings.Contains(out, "[skip] known_hosts: needs a resolved host") {
			t.Errorf("missing known_hosts skip:\n%s", out)
		}
	})
}

func TestServeRequiresConfig(t *testing.T) {
	clearDockhopEnv(t)
	dir := shortDir(t)
	code, _, errb := run("serve", "--state-dir", dir)
	if code != 1 || !strings.Contains(errb, "no config.json") {
		t.Errorf("serve without config: code %d stderr %q", code, errb)
	}
}

func TestRotateLog(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "dockhop.log")
	big := bytes.Repeat([]byte("x"), int(logRotateSize)+10)
	if err := os.WriteFile(path, big, 0o600); err != nil {
		t.Fatal(err)
	}
	rotateLog(path, logRotateSize)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("log not rotated: %v", err)
	}
	if fi, err := os.Stat(path + ".old"); err != nil || fi.Size() != int64(len(big)) {
		t.Errorf("rotated log = %v, %v", fi, err)
	}

	// A small log is left alone.
	if err := os.WriteFile(path, []byte("small"), 0o600); err != nil {
		t.Fatal(err)
	}
	rotateLog(path, logRotateSize)
	if b, err := os.ReadFile(path); err != nil || string(b) != "small" {
		t.Errorf("small log changed: %q %v", b, err)
	}
	if _, err := os.Stat(path + ".old"); err != nil {
		t.Errorf("small log rotated away: %v", err)
	}
}
