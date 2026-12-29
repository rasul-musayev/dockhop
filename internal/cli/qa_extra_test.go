package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/rasul-musayev/dockhop/internal/config"
	"github.com/rasul-musayev/dockhop/internal/daemon"
)

// TestUpDifferentHostWhileRunningIsRefused: a healthy daemon already serves
// the endpoint for host A; `up --host B` must not print success and must not
// overwrite config.json with host B while the daemon keeps talking to A.
func TestUpDifferentHostWhileRunningIsRefused(t *testing.T) {
	rig := newCLIRig(t)
	runSSHFn = func(ctx context.Context, host string) (string, error) {
		return fmt.Sprintf("hostname 127.0.0.1\nport %d\nuser test\nidentityfile %s\n", rig.srv.Port, rig.ident), nil
	}
	fake := startInProcess(t, rig.stateDir)
	code, _, errb := run("up", "--state-dir", rig.stateDir, "--host", "vps", "--listen", rig.listen,
		"--identity", rig.ident, "--known-hosts", rig.known, "--wait", "5s")
	if code != 0 {
		t.Fatalf("first up: code %d stderr %q", code, errb)
	}
	t.Cleanup(func() { run("down", "--state-dir", rig.stateDir) })

	code, out, errb := run("up", "--state-dir", rig.stateDir, "--host", "otherhost", "--wait", "2s")
	if code != 1 {
		t.Fatalf("up for a different host while running: code %d stdout %q stderr %q, want exit 1", code, out, errb)
	}
	if out != "" {
		t.Errorf("stdout = %q, want empty on refusal", out)
	}
	if !strings.Contains(errb, "already running") || !strings.Contains(errb, "dockhop down") {
		t.Errorf("stderr = %q, want already-running refusal naming `dockhop down`", errb)
	}
	saved, err := config.Load(rig.stateDir)
	if err != nil {
		t.Fatalf("config.json: %v", err)
	}
	if saved.Host != "vps" {
		t.Errorf("config.json host = %q after refused up, want vps (the running daemon's host)", saved.Host)
	}
	if fake.CallCount() != 1 {
		t.Errorf("spawn calls = %d, want 1", fake.CallCount())
	}
}

// TestUpCleansStaleStateAndStartsFresh: a daemon.json from a crashed daemon
// (dead pid, unreachable endpoint, leftover socket file) must be cleaned up by
// the next `up`, which then starts one fresh daemon on the same endpoint.
func TestUpCleansStaleStateAndStartsFresh(t *testing.T) {
	rig := newCLIRig(t)
	runSSHFn = rig.cannedSSHG()
	if err := daemon.WriteState(rig.stateDir, daemon.State{PID: 0x3FFFFFF0, Endpoint: rig.listen, Host: "vps"}); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(rig.stateDir, "docker.sock"), nil, 0o600)
	fake := startInProcess(t, rig.stateDir)
	t.Cleanup(func() { run("down", "--state-dir", rig.stateDir) })

	code, out, errb := run("up", "--state-dir", rig.stateDir, "--host", "vps", "--listen", rig.listen,
		"--identity", rig.ident, "--known-hosts", rig.known, "--wait", "5s")
	if code != 0 {
		t.Fatalf("up over stale state: code %d stderr %q", code, errb)
	}
	if want := "endpoint: " + rig.listen + "\nDOCKER_HOST=" + rig.listen + "\n"; out != want {
		t.Errorf("up stdout = %q, want %q", out, want)
	}
	if fake.CallCount() != 1 {
		t.Errorf("spawn calls = %d, want 1", fake.CallCount())
	}
	st, err := daemon.ReadState(rig.stateDir)
	if err != nil {
		t.Fatalf("daemon.json after restart: %v", err)
	}
	if st.PID != os.Getpid() {
		t.Errorf("daemon.json pid = %d, want the fresh daemon %d", st.PID, os.Getpid())
	}
}

// TestDownDoesNotKillRecycledPID: a daemon.json whose pid now belongs to an
// unrelated live process (pid reuse after a crash) must be cleaned up without
// killing that process.
func TestDownDoesNotKillRecycledPID(t *testing.T) {
	clearDockhopEnv(t)
	resetSeams(t)
	dir := shortDir(t)
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("ping", "-n", "30", "127.0.0.1")
	} else {
		cmd = exec.Command("sleep", "30")
	}
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot start unrelated helper process: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

	ep := "unix://" + filepath.ToSlash(filepath.Join(dir, "docker.sock"))
	if err := daemon.WriteState(dir, daemon.State{PID: cmd.Process.Pid, Endpoint: ep, Host: "vps"}); err != nil {
		t.Fatal(err)
	}
	code, out, errb := run("down", "--state-dir", dir)
	if code != 0 || !strings.Contains(out, "cleaned stale state") {
		t.Fatalf("down: code %d stdout %q stderr %q, want stale cleanup", code, out, errb)
	}
	if !daemon.PIDAlive(cmd.Process.Pid) {
		t.Errorf("down killed unrelated live process pid %d; it must not", cmd.Process.Pid)
	}
	if _, err := daemon.ReadState(dir); !os.IsNotExist(err) {
		t.Errorf("daemon.json still present after stale cleanup: %v", err)
	}
}

// TestUpEndpointBusyByForeignListener: when another (non-dockhop) listener
// owns the requested endpoint, `up` must exit 1 and surface "endpoint busy"
// from the daemon log instead of reporting success or hanging.
func TestUpEndpointBusyByForeignListener(t *testing.T) {
	clearDockhopEnv(t)
	resetSeams(t)
	rig := newCLIRig(t)
	runSSHFn = rig.cannedSSHG()
	pollInterval = 20 * time.Millisecond

	sockPath := filepath.Join(rig.stateDir, "docker.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("foreign listener on %s: %v", sockPath, err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			// Accept and hold: not an HTTP server, so control probes time out.
			go func() { io.Copy(io.Discard, c); c.Close() }()
		}
	}()

	spawned := false
	spawnFn = func(exe, dir, logFile string) (int, error) {
		cfg, err := config.Load(dir)
		if err != nil {
			return 0, err
		}
		spawned = true
		lf, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return 0, err
		}
		log := slog.New(slog.NewTextHandler(lf, nil))
		err = daemon.Run(context.Background(), *cfg, dir, daemon.Deps{Version: "test", Log: log, LogFile: logFile})
		if err != nil {
			log.Error("serve failed", "error", err)
		}
		lf.Close()
		// The daemon exited during startup, as a real spawned process would.
		return 0x3FFFFFF0, nil
	}

	code, _, errb := run("up", "--state-dir", rig.stateDir, "--host", "vps", "--listen", rig.listen,
		"--identity", rig.ident, "--known-hosts", rig.known, "--wait", "3s")
	if !spawned {
		t.Error("spawn was never called")
	}
	if code != 1 {
		t.Fatalf("up code = %d, want 1 (stderr %q)", code, errb)
	}
	if !strings.Contains(errb, "endpoint busy") {
		t.Errorf("stderr missing daemon's 'endpoint busy' error:\n%s", errb)
	}
}

// TestUpAcceptNewHostKeyPrintsKeyPersistsKnownHosts: end to end through the
// CLI, `--accept-new-host-key` adds one parseable known_hosts line for the
// host:port, prints `accepted host key: <type> SHA256:...` before the stable
// endpoint lines, and does not print it again once the key is trusted.
func TestUpAcceptNewHostKeyPrintsKeyPersistsKnownHosts(t *testing.T) {
	rig := newCLIRig(t)
	runSSHFn = rig.cannedSSHG()
	startInProcess(t, rig.stateDir)
	kh := filepath.Join(t.TempDir(), "known_hosts") // does not exist yet
	if _, err := os.Stat(kh); !os.IsNotExist(err) {
		t.Fatalf("precondition: %s must not exist: %v", kh, err)
	}

	args := []string{"up", "--state-dir", rig.stateDir, "--host", "vps", "--listen", rig.listen,
		"--identity", rig.ident, "--known-hosts", kh, "--accept-new-host-key", "--wait", "5s"}
	code, out, errb := run(args...)
	if code != 0 {
		t.Fatalf("up --accept-new-host-key: code %d stderr %q", code, errb)
	}
	t.Cleanup(func() { run("down", "--state-dir", rig.stateDir) })
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("up stdout = %q, want accepted-host-key line + endpoint + DOCKER_HOST", out)
	}
	if !strings.HasPrefix(lines[0], "accepted host key: ssh-ed25519 SHA256:") {
		t.Errorf("first line = %q, want accepted host key with ssh-ed25519 SHA256 fingerprint", lines[0])
	}
	if lines[1] != "endpoint: "+rig.listen || lines[2] != "DOCKER_HOST="+rig.listen {
		t.Errorf("up stdout = %q, want stable endpoint lines after the accepted-key line", out)
	}

	b, err := os.ReadFile(kh)
	if err != nil {
		t.Fatalf("known_hosts not created: %v", err)
	}
	content := strings.TrimRight(string(b), "\r\n")
	if strings.Contains(content, "\n") || content == "" {
		t.Fatalf("known_hosts = %q, want exactly one line", string(b))
	}
	marker, hosts, key, _, _, err := ssh.ParseKnownHosts(b)
	if err != nil {
		t.Fatalf("known_hosts line not parseable, and so unusable for the next connection: %v (%q)", err, content)
	}
	wantHost := "[" + rig.srv.Host + "]:" + strconv.Itoa(rig.srv.Port)
	if marker != "" || len(hosts) != 1 || hosts[0] != wantHost {
		t.Errorf("known_hosts marker/hosts = %q/%v, want \"\"/[%q] (host:port pinned)", marker, hosts, wantHost)
	}
	if got := ssh.FingerprintSHA256(key); got != rig.srv.HostKeyFingerprint() {
		t.Errorf("known_hosts key fingerprint = %q, want %q", got, rig.srv.HostKeyFingerprint())
	}

	// Second up: the key is already trusted; known_hosts gains no second line.
	code, out, errb = run("up", "--state-dir", rig.stateDir, "--wait", "5s")
	if code != 0 {
		t.Fatalf("second up: code %d stderr %q", code, errb)
	}
	if !strings.HasSuffix(out, "endpoint: "+rig.listen+"\nDOCKER_HOST="+rig.listen+"\n") {
		t.Errorf("second up stdout = %q, want the stable endpoint lines at the end", out)
	}
	b2, err := os.ReadFile(kh)
	if err != nil {
		t.Fatalf("known_hosts after second up: %v", err)
	}
	if lines2 := strings.Split(strings.TrimRight(string(b2), "\r\n"), "\n"); len(lines2) != 1 {
		t.Errorf("known_hosts has %d lines after second up, want 1: %q", len(lines2), string(b2))
	}
}
