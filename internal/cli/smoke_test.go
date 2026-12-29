package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rasul-musayev/dockhop/internal/daemon"
	"github.com/rasul-musayev/dockhop/internal/proxy"
	"github.com/rasul-musayev/dockhop/internal/sshx/sshtest"
)

// TestRealBinarySmoke is the T4 subprocess smoke test, guarded by
// DOCKHOP_E2E=1. It builds the real dockhop binary, runs `up` against an
// in-process sshtest SSH server (`--host ssh://test@127.0.0.1:<port>`, which
// `ssh -G` resolves), checks the endpoint end to end, then runs `down` and
// verifies no process, state or endpoint is left behind.
func TestRealBinarySmoke(t *testing.T) {
	if os.Getenv("DOCKHOP_E2E") != "1" {
		t.Skip("set DOCKHOP_E2E=1 to run the real-binary smoke test")
	}
	clearDockhopEnv(t)

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "dockhop")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.Command("go", "build", "-ldflags", "-X main.version=0.1.0-smoke", "-o", bin, "./cmd/dockhop")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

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
	listen := ""
	if runtime.GOOS == "windows" {
		listen = fmt.Sprintf("npipe:////./pipe/dockhop-smoke-%d", os.Getpid())
	} else {
		listen = "unix://" + filepath.ToSlash(filepath.Join(stateDir, "docker.sock"))
	}
	host := fmt.Sprintf("ssh://test@127.0.0.1:%d", srv.Port)

	// Seed an oversized log so `up` has to rotate it before spawning.
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "dockhop.log"), make([]byte, logRotateSize+4096), 0o600); err != nil {
		t.Fatal(err)
	}

	// Always clean up a leaked daemon.
	var daemonPID int
	t.Cleanup(func() {
		if st, err := daemon.ReadState(stateDir); err == nil && st != nil {
			daemonPID = st.PID
		}
		if daemonPID > 0 && daemon.PIDAlive(daemonPID) {
			_ = daemon.Kill(daemonPID)
			time.Sleep(200 * time.Millisecond)
		}
		proxy.RemoveEndpointFile(listen)
	})

	out, errOut, code := runBinary(t, bin, 30*time.Second,
		"up", "--state-dir", stateDir, "--host", host, "--identity", ident, "--known-hosts", known, "--listen", listen, "--wait", "15s")
	t.Logf("up: exit %d\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
	if code != 0 {
		t.Fatalf("up exited %d", code)
	}
	want := "endpoint: " + listen + "\nDOCKER_HOST=" + listen + "\n"
	if out != want {
		t.Fatalf("up stdout = %q, want %q", out, want)
	}

	// Log rotation happened before the spawn.
	if fi, err := os.Stat(filepath.Join(stateDir, "dockhop.log.old")); err != nil || fi.Size() <= logRotateSize {
		t.Errorf("dockhop.log.old = %v, %v (want rotated file > 1MB)", fi, err)
	}

	st, err := daemon.ReadState(stateDir)
	if err != nil {
		t.Fatalf("daemon.json after up: %v", err)
	}
	daemonPID = st.PID
	if !daemon.PIDAlive(st.PID) || st.PID == os.Getpid() {
		t.Fatalf("daemon pid %d is not a live separate process", st.PID)
	}
	if st.Host != host || st.Endpoint != listen || st.Version != "0.1.0-smoke" {
		t.Errorf("daemon.json = %+v", st)
	}

	// HTTP through the real endpoint over SSH to the mock Docker API.
	body := smokeHTTPGet(t, listen, "/version")
	if !strings.Contains(body, `"Version":"0.1.0-mock"`) {
		t.Errorf("/version via endpoint = %q", body)
	}

	// status: exit 0 with connected JSON.
	out, errOut, code = runBinary(t, bin, 10*time.Second, "status", "--state-dir", stateDir)
	if code != 0 {
		t.Fatalf("status: exit %d stderr %q", code, errOut)
	}
	var status proxy.Status
	if err := json.Unmarshal([]byte(out), &status); err != nil {
		t.Fatalf("status JSON: %v (%q)", err, out)
	}
	if !status.SSH.Connected || status.PID != st.PID || status.Version != "0.1.0-smoke" {
		t.Errorf("status = %+v", status)
	}

	// down: exit 0, state + endpoint gone, process exited.
	out, errOut, code = runBinary(t, bin, 15*time.Second, "down", "--state-dir", stateDir)
	if code != 0 || !strings.Contains(out, "stopped") {
		t.Fatalf("down: exit %d stdout %q stderr %q", code, out, errOut)
	}
	if _, err := daemon.ReadState(stateDir); !os.IsNotExist(err) {
		t.Errorf("daemon.json still present: %v", err)
	}
	if _, err := proxy.FetchStatus(listen, 300*time.Millisecond); err == nil {
		t.Error("endpoint still answers after down")
	}
	deadline := time.Now().Add(5 * time.Second)
	for daemon.PIDAlive(st.PID) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if daemon.PIDAlive(st.PID) {
		t.Errorf("daemon pid %d still alive after down", st.PID)
	}
	if runtime.GOOS != "windows" {
		if _, err := os.Stat(filepath.Join(stateDir, "docker.sock")); !os.IsNotExist(err) {
			t.Errorf("socket file left behind: %v", err)
		}
	}
	// The daemon log recorded start and stop.
	logBytes, _ := os.ReadFile(filepath.Join(stateDir, "dockhop.log"))
	for _, wantMsg := range []string{"daemon starting", "ssh connected", "daemon stopped"} {
		if !strings.Contains(string(logBytes), wantMsg) {
			t.Errorf("dockhop.log missing %q:\n%s", wantMsg, logBytes)
		}
	}
}

func runBinary(t *testing.T, bin string, timeout time.Duration, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("dockhop %s timed out: %v", strings.Join(args, " "), ctx.Err())
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return out.String(), errb.String(), ee.ExitCode()
		}
		t.Fatalf("dockhop %s: %v", strings.Join(args, " "), err)
	}
	return out.String(), errb.String(), 0
}

func smokeHTTPGet(t *testing.T, endpoint, path string) string {
	t.Helper()
	c, err := proxy.Dial(context.Background(), endpoint)
	if err != nil {
		t.Fatalf("dial %s: %v", endpoint, err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: docker\r\nConnection: close\r\n\r\n", path)
	br := bufio.NewReader(c)
	line, err := br.ReadString('\n')
	if err != nil || !strings.Contains(line, " 200 ") {
		t.Fatalf("GET %s status line %q err %v", path, line, err)
	}
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("headers: %v", err)
		}
		if strings.TrimRight(l, "\r\n") == "" {
			break
		}
	}
	body, err := io.ReadAll(br)
	if err != nil && len(body) == 0 {
		t.Fatalf("body: %v", err)
	}
	return string(body)
}
