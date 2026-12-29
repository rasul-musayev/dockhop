package daemon

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rasul-musayev/dockhop/internal/config"
	"github.com/rasul-musayev/dockhop/internal/proxy"
	"github.com/rasul-musayev/dockhop/internal/sshx"
	"github.com/rasul-musayev/dockhop/internal/sshx/sshtest"
)

type testRig struct {
	srv      *sshtest.Server
	cfg      config.Config
	stateDir string
	ident    string
	known    string
}

func newRig(t *testing.T) *testRig {
	t.Helper()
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
	// AF_UNIX paths are limited to ~108 bytes on Windows and t.TempDir()
	// embeds the test name, so use a short directory for the socket.
	stateDir := shortDir(t)
	sock := filepath.Join(stateDir, "docker.sock")
	cfg := config.Config{
		Version:        1,
		Host:           "vps",
		Listen:         "unix://" + filepath.ToSlash(sock),
		RemoteCommand:  config.RemoteCommand,
		Identity:       ident,
		KnownHosts:     known,
		Keepalive:      "15s",
		ConnectTimeout: "2s",
		MaxConns:       8,
		Resolved: config.Resolved{
			Hostname:      srv.Host,
			Port:          srv.Port,
			User:          "test",
			IdentityFiles: []string{},
		},
	}
	return &testRig{srv: srv, cfg: cfg, stateDir: stateDir, ident: ident, known: known}
}

// runHandle tracks an in-process Run call.
type runHandle struct {
	done chan struct{}
	err  error
}

func (h *runHandle) Done() <-chan struct{} { return h.done }

// start launches Run in a goroutine and waits until the daemon answers status.
func (r *testRig) start(t *testing.T, tweak func(*config.Config)) (cancel context.CancelFunc, h *runHandle) {
	t.Helper()
	cfg := r.cfg
	if tweak != nil {
		tweak(&cfg)
	}
	ep, err := proxy.ParseEndpoint(cfg.Listen, runtime.GOOS)
	if err != nil {
		t.Fatalf("parse endpoint: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h = &runHandle{done: make(chan struct{})}
	go func() { h.err = Run(ctx, cfg, r.stateDir, Deps{Version: "0.1.0-test"}); close(h.done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := Probe(ep.URL, 500*time.Millisecond); err == nil {
			break
		}
		select {
		case <-h.done:
			cancel()
			t.Fatalf("daemon exited early: %v", h.err)
		default:
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("daemon never answered status on %s", ep.URL)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-h.done:
		case <-time.After(5 * time.Second):
		}
	})
	return cancel, h
}

func TestRunServesHTTPViaEndpoint(t *testing.T) {
	rig := newRig(t)
	cancel, h := rig.start(t, nil)

	// daemon.json exists and matches the live daemon.
	st, err := ReadState(rig.stateDir)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	if st.PID != os.Getpid() || st.Host != "vps" || st.Endpoint != rig.cfg.Listen || st.Version != "0.1.0-test" {
		t.Errorf("state = %+v", st)
	}
	if _, err := time.Parse(time.RFC3339, st.StartedAt); err != nil {
		t.Errorf("started_at %q: %v", st.StartedAt, err)
	}

	// Wait until the SSH connection is reported connected.
	deadline := time.Now().Add(5 * time.Second)
	var status *proxy.Status
	for {
		status, err = Probe(rig.cfg.Listen, time.Second)
		if err == nil && status.SSH.Connected {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ssh never connected; last status %+v err %v", status, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if status.PID != os.Getpid() || status.Host != "vps" || status.Conns.Max != 8 || status.SSH.Since == "" {
		t.Errorf("status = %+v", status)
	}

	// Real HTTP through the endpoint, over SSH, to the mock Docker API.
	body := httpGet(t, rig.cfg.Listen, "/version")
	if !strings.Contains(body, `"Version":"0.1.0-mock"`) {
		t.Errorf("/version body = %q", body)
	}
	if rig.srv.SessionOpens() == 0 {
		t.Error("no exec session was opened")
	}

	// Shutdown: cancel stops the daemon, removes state and frees the endpoint.
	cancel()
	select {
	case <-h.done:
		if h.err != nil {
			t.Fatalf("Run returned %v", h.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	if _, err := ReadState(rig.stateDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("daemon.json still present after exit: %v", err)
	}
	if _, err := Probe(rig.cfg.Listen, 300*time.Millisecond); err == nil {
		t.Error("endpoint still answers after daemon exit")
	}
}

func TestShutdownControlStopsDaemon(t *testing.T) {
	rig := newRig(t)
	_, h := rig.start(t, nil)
	if err := proxy.RequestShutdown(rig.cfg.Listen, 2*time.Second); err != nil {
		t.Fatalf("RequestShutdown: %v", err)
	}
	select {
	case <-h.done:
		if h.err != nil {
			t.Fatalf("Run returned %v", h.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not stop after /_dockhop/shutdown")
	}
	if _, err := ReadState(rig.stateDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("daemon.json still present: %v", err)
	}
}

func TestSecondDaemonOnSameEndpointIsBusy(t *testing.T) {
	rig := newRig(t)
	rig.start(t, nil)

	other := &testRig{srv: rig.srv, cfg: rig.cfg, stateDir: t.TempDir(), ident: rig.ident, known: rig.known}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := Run(ctx, other.cfg, other.stateDir, Deps{Version: "0.1.0-test"})
	if err == nil || !strings.Contains(err.Error(), "endpoint busy") {
		t.Fatalf("second Run err = %v, want endpoint busy", err)
	}
	// The second daemon must not leave state behind, and the first stays up.
	if _, err := ReadState(other.stateDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("second daemon wrote daemon.json: %v", err)
	}
	if _, err := Probe(rig.cfg.Listen, time.Second); err != nil {
		t.Errorf("first daemon stopped answering: %v", err)
	}
}

func TestFatalSSHErrorStopsDaemon(t *testing.T) {
	rig := newRig(t)
	// Empty known_hosts without accept-new: unknown host key is fatal.
	if err := os.WriteFile(rig.known, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := &runHandle{done: make(chan struct{})}
	go func() { h.err = Run(ctx, rig.cfg, rig.stateDir, Deps{Version: "0.1.0-test"}); close(h.done) }()
	select {
	case <-h.done:
		if h.err == nil {
			t.Fatal("Run returned nil, want fatal ssh error")
		}
		if !errors.Is(h.err, sshx.ErrFatal) {
			t.Fatalf("Run err = %v, want sshx.ErrFatal", h.err)
		}
		if !strings.Contains(h.err.Error(), "not in") && !strings.Contains(h.err.Error(), "known_hosts") {
			t.Errorf("fatal error text = %v", h.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not stop on fatal ssh error")
	}
	if _, err := ReadState(rig.stateDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("daemon.json still present: %v", err)
	}
	// Endpoint must be released so a fixed config can bind it.
}

func TestTransientSSHFailureKeepsDaemonRunning(t *testing.T) {
	rig := newRig(t)
	// Point at a port with no listener: transient, daemon stays up and reports
	// last_error.
	rig.cfg.Resolved.Port = freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := &runHandle{done: make(chan struct{})}
	go func() { h.err = Run(ctx, rig.cfg, rig.stateDir, Deps{Version: "0.1.0-test"}); close(h.done) }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		st, err := Probe(rig.cfg.Listen, 500*time.Millisecond)
		if err == nil && st.SSH.LastError != "" {
			if st.SSH.Connected {
				t.Errorf("ssh.connected = true with unreachable host")
			}
			break
		}
		select {
		case <-h.done:
			t.Fatalf("daemon exited on transient failure: %v", h.err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("no last_error reported; last err %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	select {
	case <-h.done:
		if h.err != nil {
			t.Errorf("Run returned %v", h.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop after cancel")
	}
}

func TestPIDAliveAndIsStale(t *testing.T) {
	if !PIDAlive(os.Getpid()) {
		t.Error("PIDAlive(self) = false")
	}
	if PIDAlive(0) || PIDAlive(-5) {
		t.Error("PIDAlive(non-positive) = true")
	}
	dead := 0x3FFFFFF0 // far above any pid limit on Windows and Linux
	if PIDAlive(dead) {
		t.Errorf("PIDAlive(%d) = true for unused pid", dead)
	}

	if !IsStale(nil) || !IsStale(&State{PID: dead, Endpoint: "unix:///nonexistent/x.sock"}) {
		t.Error("IsStale(dead pid) = false")
	}
	unreachable := "unix://" + filepath.ToSlash(filepath.Join(t.TempDir(), "nope.sock"))
	if !IsStale(&State{PID: os.Getpid(), Endpoint: unreachable}) {
		t.Error("IsStale(live pid, dead endpoint) = false")
	}

	rig := newRig(t)
	rig.start(t, nil)
	st, err := ReadState(rig.stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if IsStale(st) {
		t.Error("IsStale(live daemon) = true")
	}
}

func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "dh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// httpGet sends a minimal HTTP/1.1 GET through the endpoint and returns the
// response body.
func httpGet(t *testing.T, endpointURL, path string) string {
	t.Helper()
	c, err := proxy.Dial(context.Background(), endpointURL)
	if err != nil {
		t.Fatalf("dial %s: %v", endpointURL, err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: docker\r\nConnection: close\r\n\r\n", path)
	br := bufio.NewReader(c)
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	if !strings.Contains(line, " 200 ") {
		t.Fatalf("GET %s status line %q", path, line)
	}
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read header: %v", err)
		}
		if strings.TrimRight(l, "\r\n") == "" {
			break
		}
	}
	body, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(body)
}
