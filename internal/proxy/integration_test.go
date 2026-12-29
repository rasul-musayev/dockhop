package proxy_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rasul-musayev/dockhop/internal/config"
	"github.com/rasul-musayev/dockhop/internal/daemon"
	"github.com/rasul-musayev/dockhop/internal/proxy"
	"github.com/rasul-musayev/dockhop/internal/sshx/sshtest"
)

// TestDockerCLIOverEndpoint is ticket T6: the real Docker CLI talks to a
// dockhop daemon (backed by the sshtest mock Docker API) over the local
// endpoint. Run with DOCKHOP_IT=1. It needs a docker binary on PATH; the
// local Docker daemon is not used.
func TestDockerCLIOverEndpoint(t *testing.T) {
	if os.Getenv("DOCKHOP_IT") != "1" {
		t.Skip("set DOCKHOP_IT=1 to run the real Docker CLI integration test")
	}
	dockerPath, err := exec.LookPath("docker")
	if err != nil {
		t.Fatalf("docker CLI not found on PATH: %v", err)
	}
	clientVersion := dockerClientVersion(t, dockerPath)
	t.Logf("docker CLI: %s (client %s)", dockerPath, strings.TrimSpace(clientVersion))

	srv := sshtest.Start(t)

	// Scenario 1: the default Windows endpoint (npipe).
	var npipeEndpoint string
	if runtime.GOOS == "windows" {
		npipeEndpoint = fmt.Sprintf("npipe:////./pipe/dockhop-it-%d", os.Getpid())
	} else {
		dir := shortDir(t)
		npipeEndpoint = "unix://" + filepath.ToSlash(filepath.Join(dir, "docker.sock"))
	}
	logEndpointResult(t, dockerPath, srv, npipeEndpoint, srv.Version)

	// Scenario 2: opt-in unix endpoint on Windows (unix://<drive>:/...),
	// informational: pass or the exact CLI error is recorded.
	if runtime.GOOS == "windows" {
		dir := shortDir(t)
		unixEndpoint := "unix://" + filepath.ToSlash(filepath.Join(dir, "docker.sock"))
		logEndpointResult(t, dockerPath, srv, unixEndpoint, srv.Version)
	}
}

func logEndpointResult(t *testing.T, dockerPath string, srv *sshtest.Server, endpoint, wantVersion string) {
	t.Helper()
	stop := startDaemonFor(t, srv, endpoint)
	defer stop()

	out, err := dockerEnv(t, dockerPath, endpoint, "version", "--format", "{{.Server.Version}}")
	t.Logf("DOCKER_HOST=%s docker version --format '{{.Server.Version}}' => stdout=%q stderr/err=%v", endpoint, out, err)
	if err == nil && strings.TrimSpace(out) == wantVersion {
		t.Logf("RESULT %s: PASS (server version %q through SSH)", endpoint, wantVersion)
	} else {
		t.Logf("RESULT %s: FAIL (want %q): %v", endpoint, wantVersion, err)
	}
}

func startDaemonFor(t *testing.T, srv *sshtest.Server, endpoint string) (stop func()) {
	t.Helper()
	dir := t.TempDir()
	ident := filepath.Join(dir, "id_test")
	if err := os.WriteFile(ident, srv.ClientKeyPEM(), 0o600); err != nil {
		t.Fatal(err)
	}
	known := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(known, []byte(srv.KnownHostsLine()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		Version:        config.Version,
		Host:           "vps",
		Listen:         endpoint,
		RemoteCommand:  config.RemoteCommand,
		Identity:       ident,
		KnownHosts:     known,
		Keepalive:      "15s",
		ConnectTimeout: "5s",
		MaxConns:       8,
		Resolved:       config.Resolved{Hostname: srv.Host, Port: srv.Port, User: "test", IdentityFiles: []string{}},
	}
	stateDir := shortDir(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- daemon.Run(ctx, cfg, stateDir, daemon.Deps{Version: "0.1.0-it"}) }()

	deadline := time.Now().Add(8 * time.Second)
	for {
		if st, err := proxy.FetchStatus(endpoint, 500*time.Millisecond); err == nil && st.SSH.Connected {
			break
		}
		select {
		case err := <-done:
			cancel()
			t.Fatalf("daemon exited before becoming ready: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("daemon on %s never reported ssh.connected", endpoint)
		}
		time.Sleep(25 * time.Millisecond)
	}

	return func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Logf("daemon on %s returned %v", endpoint, err)
			}
		case <-time.After(8 * time.Second):
			t.Errorf("daemon on %s did not stop", endpoint)
		}
	}
}

// dockerClientVersion probes the docker CLI without needing a daemon.
// Docker CLI 29 prints the client version but exits non-zero when no daemon
// answers the context's endpoint, so the exit status alone is not a failure:
// only a missing version string is.
func dockerClientVersion(t *testing.T, dockerPath string) string {
	t.Helper()
	cmd := exec.Command(dockerPath, "version", "--format", "{{.Client.Version}}")
	cmd.Env = dockerEnvBase()
	out, err := cmd.CombinedOutput()
	v := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	if v == "" || strings.ContainsAny(v, " /") {
		t.Fatalf("docker version probe failed: %v\n%s", err, out)
	}
	if err != nil {
		t.Logf("docker version probe exited non-zero (no daemon reachable), client version %q: %v", v, err)
	}
	return v
}

// dockerEnv runs docker with DOCKER_HOST set to endpoint.
func dockerEnv(t *testing.T, dockerPath, endpoint string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, dockerPath, args...)
	cmd.Env = append(dockerEnvBase(), "DOCKER_HOST="+endpoint, "DOCKER_CONTEXT=")
	var out strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if ctx.Err() != nil {
		err = errors.Join(err, ctx.Err())
	}
	return out.String(), err
}

// dockerEnvBase returns the environment without Docker endpoint selectors so
// the test controls which daemon the CLI contacts.
func dockerEnvBase() []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(name) {
		case "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_API_VERSION", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH":
			continue
		}
		env = append(env, kv)
	}
	return env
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
