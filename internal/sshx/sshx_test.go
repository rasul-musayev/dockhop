package sshx

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rasul-musayev/dockhop/internal/sshx/sshtest"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type testEnv struct {
	srv         *sshtest.Server
	dir         string
	keyPath     string
	knownHosts  string
	logBuf      *safeBuffer
	lastLogLine func() string
}

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func newEnv(t *testing.T) *testEnv {
	t.Helper()
	srv := sshtest.Start(t)
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "id_test")
	if err := os.WriteFile(keyPath, srv.ClientKeyPEM(), 0o600); err != nil {
		t.Fatal(err)
	}
	kh := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(kh, []byte(srv.KnownHostsLine()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &testEnv{srv: srv, dir: dir, keyPath: keyPath, knownHosts: kh, logBuf: &safeBuffer{}}
}

func (e *testEnv) cfg() Config {
	return Config{
		Host:           "vps",
		Hostname:       e.srv.Host,
		Port:           e.srv.Port,
		User:           "test",
		IdentityFiles:  []string{e.keyPath},
		KnownHosts:     e.knownHosts,
		Keepalive:      50 * time.Millisecond,
		ConnectTimeout: 3 * time.Second,
		RemoteCommand:  sshtest.DialStdioCommand,
		AgentSock:      filepath.Join(e.dir, "no-agent.sock"),
	}
}

func (e *testEnv) client(cfg Config) *Client {
	if cfg.AgentSock == "" {
		cfg.AgentSock = filepath.Join(e.dir, "no-agent.sock")
	}
	if cfg.Keepalive == 0 {
		cfg.Keepalive = 50 * time.Millisecond
	}
	if cfg.ConnectTimeout == 0 {
		cfg.ConnectTimeout = 3 * time.Second
	}
	if cfg.RemoteCommand == "" {
		cfg.RemoteCommand = sshtest.DialStdioCommand
	}
	log := slog.New(slog.NewTextHandler(e.logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return New(cfg, log)
}

func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// httpRoundTrip writes a raw HTTP/1.1 request on conn and parses the response.
func httpRoundTrip(t *testing.T, conn net.Conn, req string) (*httpResponse, *bufio.Reader) {
	t.Helper()
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatalf("write request: %v", err)
	}
	return readResponse(t, conn)
}

type httpResponse struct {
	Status  string
	Headers map[string]string
	Body    string
}

func readResponse(t *testing.T, conn net.Conn) (*httpResponse, *bufio.Reader) {
	t.Helper()
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status line: %v", err)
	}
	resp := &httpResponse{Status: strings.TrimSpace(statusLine), Headers: map[string]string{}}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read headers: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		k, v, _ := strings.Cut(line, ":")
		resp.Headers[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	if cl := resp.Headers["content-length"]; cl != "" {
		n := 0
		fmt.Sscanf(cl, "%d", &n)
		buf := make([]byte, n)
		if _, err := io.ReadFull(br, buf); err != nil {
			t.Fatalf("read body: %v", err)
		}
		resp.Body = string(buf)
	}
	return resp, br
}

func ping(t *testing.T, c *Client) *httpResponse {
	t.Helper()
	conn, err := c.Open(ctxT(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer conn.Close()
	resp, _ := httpRoundTrip(t, conn, "GET /_ping HTTP/1.1\r\nHost: docker\r\nConnection: close\r\n\r\n")
	return resp
}

func TestConnectWithKeyFileAndPing(t *testing.T) {
	env := newEnv(t)
	c := env.client(env.cfg())
	defer c.Close()
	if err := c.Connect(ctxT(t)); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	st := c.Status()
	if !st.Connected || st.Since == "" || st.LastError != "" || st.Reconnects != 0 {
		t.Fatalf("status after connect: %+v", st)
	}
	resp := ping(t, c)
	if !strings.HasPrefix(resp.Status, "HTTP/1.1 200") || resp.Body != "OK" {
		t.Fatalf("ping response: %+v", resp)
	}
	if env.srv.SessionOpens() == 0 {
		t.Fatal("server saw no exec session")
	}
}

func TestPostVersionThroughStream(t *testing.T) {
	env := newEnv(t)
	c := env.client(env.cfg())
	defer c.Close()
	conn, err := c.Open(ctxT(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer conn.Close()
	resp, _ := httpRoundTrip(t, conn, "GET /version HTTP/1.1\r\nHost: docker\r\nConnection: close\r\n\r\n")
	if !strings.Contains(resp.Body, env.srv.Version) {
		t.Fatalf("version body = %q", resp.Body)
	}
}

// Risk item (a): StdinPipe().Close() must actually deliver channel EOF to the
// remote command while remote output still flows back.
func TestHalfCloseDeliversEOFToRemote(t *testing.T) {
	env := newEnv(t)
	c := env.client(env.cfg())
	defer c.Close()
	conn, err := c.Open(ctxT(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer conn.Close()
	cw, ok := conn.(interface{ CloseWrite() error })
	if !ok {
		t.Fatal("stream conn does not implement CloseWrite")
	}
	if _, err := io.WriteString(conn, "POST /_upgrade HTTP/1.1\r\nHost: docker\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\nhello"); err != nil {
		t.Fatalf("write upgrade request: %v", err)
	}
	br := bufio.NewReader(conn)
	status, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(status, "HTTP/1.1 101") {
		t.Fatalf("upgrade status = %q, err = %v", status, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read upgrade headers: %v", err)
		}
		if strings.TrimSpace(line) == "" {
			break
		}
	}
	if err := cw.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	out, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("read after CloseWrite: %v", err)
	}
	got := string(out)
	if !strings.Contains(got, "hello") || !strings.Contains(got, "bye:") {
		t.Fatalf("remote did not see EOF while still sending: got %q", got)
	}
}

func TestUnknownHostKeyFatalThenAcceptNew(t *testing.T) {
	env := newEnv(t)
	ctx := ctxT(t)

	// Unknown host with an empty known_hosts: fatal, fingerprint + hint.
	kh := filepath.Join(env.dir, "empty_known_hosts")
	if err := os.WriteFile(kh, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := env.cfg()
	cfg.KnownHosts = kh
	c := env.client(cfg)
	err := c.Connect(ctx)
	if err == nil {
		t.Fatal("expected fatal error for unknown host key")
	}
	if !errors.Is(err, ErrFatal) {
		t.Fatalf("error is not ErrFatal: %v", err)
	}
	for _, want := range []string{"host key for vps", env.srv.Addr, "not in", kh, env.srv.HostKeyFingerprint(), "--accept-new-host-key"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("unknown-host error missing %q: %v", want, err)
		}
	}
	c.Close()

	// Missing known_hosts file, accept-new off: still fatal, file not created.
	missing := filepath.Join(env.dir, "no_such_known_hosts")
	cfg = env.cfg()
	cfg.KnownHosts = missing
	c = env.client(cfg)
	if err := c.Connect(ctx); !errors.Is(err, ErrFatal) {
		t.Fatalf("missing known_hosts err = %v", err)
	}
	if _, statErr := os.Stat(missing); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("known_hosts must not be created without accept-new: %v", statErr)
	}
	c.Close()

	// accept-new: appends a parseable line and connects.
	cfg = env.cfg()
	cfg.KnownHosts = missing
	cfg.AcceptNewHostKey = true
	c = env.client(cfg)
	if err := c.Connect(ctx); err != nil {
		t.Fatalf("Connect with accept-new: %v", err)
	}
	st := c.Status()
	if !strings.Contains(st.AcceptedHostKey, env.srv.HostKeyFingerprint()) {
		t.Errorf("status.AcceptedHostKey = %q, want fingerprint", st.AcceptedHostKey)
	}
	c.Close()
	if !strings.Contains(env.logBuf.String(), "accepted new host key") {
		t.Errorf("log missing accept-new entry: %s", env.logBuf.String())
	}
	b, err := os.ReadFile(missing)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := knownhosts.New(missing); err != nil {
		t.Fatalf("appended known_hosts not parseable: %v (%q)", err, b)
	}
	fps, err := KnownHostFingerprints(missing, env.srv.Addr)
	if err != nil || len(fps) != 1 || fps[0] != env.srv.HostKeyFingerprint() {
		t.Fatalf("KnownHostFingerprints = %v, %v", fps, err)
	}
	// A second client without accept-new now trusts the host.
	cfg = env.cfg()
	cfg.KnownHosts = missing
	c2 := env.client(cfg)
	defer c2.Close()
	if err := c2.Connect(ctx); err != nil {
		t.Fatalf("Connect after accept-new: %v", err)
	}
}

func TestChangedHostKeyFatal(t *testing.T) {
	env := newEnv(t)
	_, other, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	otherPub, err := ssh.NewPublicKey(other.Public())
	if err != nil {
		t.Fatal(err)
	}
	kh := filepath.Join(env.dir, "changed_known_hosts")
	line := knownhosts.Line([]string{knownhosts.Normalize(env.srv.Addr)}, otherPub)
	if err := os.WriteFile(kh, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := env.cfg()
	cfg.KnownHosts = kh
	cfg.AcceptNewHostKey = true // changed keys stay fatal even with accept-new
	c := env.client(cfg)
	defer c.Close()
	err = c.Connect(ctxT(t))
	if err == nil {
		t.Fatal("expected changed host key error")
	}
	if !errors.Is(err, ErrFatal) {
		t.Fatalf("not fatal: %v", err)
	}
	for _, want := range []string{"changed", "MITM", "remove the outdated entry", env.srv.HostKeyFingerprint()} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("changed-key error missing %q: %v", want, err)
		}
	}
}

func TestEncryptedKeyClearError(t *testing.T) {
	env := newEnv(t)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("secret-pass"))
	if err != nil {
		t.Fatal(err)
	}
	encPath := filepath.Join(env.dir, "id_encrypted")
	if err := os.WriteFile(encPath, bytes.TrimSpace(pem.EncodeToMemory(block)), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := env.cfg()
	cfg.IdentityFiles = []string{encPath}
	cfg.AgentSock = filepath.Join(env.dir, "absent.sock")
	c := env.client(cfg)
	defer c.Close()
	err = c.Connect(ctxT(t))
	if err == nil {
		t.Fatal("expected error for encrypted key")
	}
	if !errors.Is(err, ErrFatal) {
		t.Fatalf("not fatal: %v", err)
	}
	for _, want := range []string{encPath, "passphrase-protected; add to ssh-agent (ssh-add) and retry", "absent.sock"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("encrypted-key error missing %q: %v", want, err)
		}
	}
}

func TestWrongKeyAuthFailureListsTried(t *testing.T) {
	env := newEnv(t)
	// A valid but unauthorized key.
	_, badSigner := newTestSigner(t)
	badPath := filepath.Join(env.dir, "id_bad")
	if err := os.WriteFile(badPath, badSigner, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := env.cfg()
	cfg.IdentityFiles = []string{badPath}
	c := env.client(cfg)
	defer c.Close()
	err := c.Connect(ctxT(t))
	if !errors.Is(err, ErrFatal) {
		t.Fatalf("wrong key should be fatal auth error, got %v", err)
	}
	if !strings.Contains(err.Error(), "authentication failed") || !strings.Contains(err.Error(), "id_bad") {
		t.Fatalf("auth error does not list tried identities: %v", err)
	}
}

func TestAgentAuth(t *testing.T) {
	env := newEnv(t)
	sock := startFakeAgent(t, env.dir)
	cfg := env.cfg()
	cfg.IdentityFiles = nil
	cfg.AgentSock = sock
	c := env.client(cfg)
	defer c.Close()
	if err := c.Connect(ctxT(t)); err != nil {
		t.Fatalf("Connect via agent: %v", err)
	}
	resp := ping(t, c)
	if resp.Body != "OK" {
		t.Fatalf("ping via agent = %+v", resp)
	}
}

// TestEmptyAgentDoesNotShadowIdentityFile guards the macOS case: an
// always-present agent socket with no keys must not consume the single
// "publickey" auth attempt, and the identity file must still authenticate.
func TestEmptyAgentDoesNotShadowIdentityFile(t *testing.T) {
	env := newEnv(t)
	// Short socket path: macOS sun_path is limited to 104 bytes and t.TempDir()
	// embeds the (long) test name.
	short, err := os.MkdirTemp("", "dh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(short) })
	sock := filepath.Join(short, "agent.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen empty agent: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				for {
					typ, _, err := readAgentMsg(c)
					if err != nil {
						return
					}
					if typ != 11 { // only SSH_AGENTC_REQUEST_IDENTITIES
						return
					}
					var buf bytes.Buffer
					binary.Write(&buf, binary.BigEndian, uint32(0))
					if err := writeAgentMsg(c, 12, buf.Bytes()); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	cfg := env.cfg()
	cfg.AgentSock = sock
	c := env.client(cfg)
	defer c.Close()
	if err := c.Connect(ctxT(t)); err != nil {
		t.Fatalf("Connect with empty agent + identity file: %v", err)
	}
	if resp := ping(t, c); resp.Body != "OK" {
		t.Fatalf("ping = %+v", resp)
	}
}

func waitDisconnected(t *testing.T, c *Client) Status {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		st := c.Status()
		if !st.Connected {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("client still connected after drop: %+v", st)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDropTransportReconnectsAndCounts(t *testing.T) {
	env := newEnv(t)
	cfg := env.cfg()
	cfg.Keepalive = 10 * time.Second // reconnect must not depend on keepalive
	c := env.client(cfg)
	defer c.Close()
	if err := c.Connect(ctxT(t)); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	ping(t, c)

	env.srv.DropTransport()
	st := waitDisconnected(t, c)
	if st.LastError == "" {
		t.Error("LastError empty after drop")
	}
	if st.Reconnects != 0 {
		t.Errorf("reconnects before reconnect = %d", st.Reconnects)
	}
	resp := ping(t, c)
	if resp.Body != "OK" {
		t.Fatalf("ping after drop: %+v", resp)
	}
	st = c.Status()
	if !st.Connected || st.Reconnects != 1 || st.LastError != "" {
		t.Fatalf("status after reconnect: %+v", st)
	}
}

func TestConcurrentOpenAfterDropDialsOnce(t *testing.T) {
	env := newEnv(t)
	c := env.client(env.cfg())
	defer c.Close()
	if err := c.Connect(ctxT(t)); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	ping(t, c)
	env.srv.DropTransport()
	waitDisconnected(t, c)
	baseline := env.srv.TransportAccepts()

	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := c.Open(ctxT(t))
			if err != nil {
				errs <- err
				return
			}
			defer conn.Close()
			if _, err := io.WriteString(conn, "GET /_ping HTTP/1.1\r\nHost: docker\r\nConnection: close\r\n\r\n"); err != nil {
				errs <- err
				return
			}
			b, _ := io.ReadAll(conn)
			if !strings.Contains(string(b), "200 OK") || !strings.HasSuffix(string(b), "OK") {
				errs <- fmt.Errorf("unexpected ping response %q", b)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if got := env.srv.TransportAccepts() - baseline; got != 1 {
		t.Errorf("concurrent Open dialed %d times, want 1", got)
	}
	if st := c.Status(); st.Reconnects != 1 {
		t.Errorf("reconnects = %d, want 1", st.Reconnects)
	}
}

func TestRemoteDockerPath(t *testing.T) {
	env := newEnv(t)
	c := env.client(env.cfg())
	defer c.Close()
	ctx := ctxT(t)
	if err := c.Connect(ctx); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	got, err := c.RemoteDockerPath(ctx)
	if err != nil {
		t.Fatalf("RemoteDockerPath: %v", err)
	}
	if got != "/usr/bin/docker" {
		t.Fatalf("RemoteDockerPath = %q", got)
	}
}

func TestMissingRemoteCommandExit127(t *testing.T) {
	env := newEnv(t)
	cfg := env.cfg()
	cfg.RemoteCommand = "definitely-not-a-command"
	c := env.client(cfg)
	defer c.Close()
	conn, err := c.Open(ctxT(t))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer conn.Close()
	_, rerr := io.ReadAll(conn)
	if rerr == nil {
		t.Fatal("expected an error for remote exit 127")
	}
	for _, want := range []string{"exited 127", "not found"} {
		if !strings.Contains(rerr.Error(), want) {
			t.Errorf("exit-127 error missing %q: %v", want, rerr)
		}
	}
}

func TestNoUsableAuthMethodsFatal(t *testing.T) {
	env := newEnv(t)
	cfg := env.cfg()
	cfg.IdentityFiles = []string{filepath.Join(env.dir, "does-not-exist")}
	c := env.client(cfg)
	defer c.Close()
	err := c.Connect(ctxT(t))
	if !errors.Is(err, ErrFatal) {
		t.Fatalf("expected fatal error, got %v", err)
	}
	if !strings.Contains(err.Error(), "no usable auth methods") || !strings.Contains(err.Error(), "does-not-exist") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestOpenWithContextCanceled(t *testing.T) {
	env := newEnv(t)
	c := env.client(env.cfg())
	defer c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Open(ctx); err == nil {
		t.Fatal("expected error from canceled context")
	}
}

// --- helpers ---

func newTestSigner(t *testing.T) (ssh.Signer, []byte) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	return signer, pem.EncodeToMemory(block)
}

// startFakeAgent serves the ssh-agent protocol (request-identities and
// sign-request only) on a unix socket and returns the socket path.
func startFakeAgent(t *testing.T, dir string) string {
	t.Helper()
	// The agent holds the same key the server authorizes (env.keyPath).
	pemBytes, err := os.ReadFile(filepath.Join(dir, "id_test"))
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.ParsePrivateKey(pemBytes)
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "agent.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen agent socket: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveAgentConn(conn, signer)
		}
	}()
	return sock
}

func serveAgentConn(conn net.Conn, signer ssh.Signer) {
	defer conn.Close()
	pub := signer.PublicKey().Marshal()
	for {
		typ, payload, err := readAgentMsg(conn)
		if err != nil {
			return
		}
		switch typ {
		case 11: // SSH_AGENTC_REQUEST_IDENTITIES
			var buf bytes.Buffer
			binary.Write(&buf, binary.BigEndian, uint32(1))
			writeAgentString(&buf, pub)
			writeAgentString(&buf, []byte("dockhop-test"))
			if err := writeAgentMsg(conn, 12, buf.Bytes()); err != nil {
				return
			}
		case 13: // SSH_AGENTC_SIGN_REQUEST
			if len(payload) < 4 {
				return
			}
			blobLen := binary.BigEndian.Uint32(payload)
			rest := payload[4+blobLen:]
			if len(rest) < 4 {
				return
			}
			dataLen := binary.BigEndian.Uint32(rest)
			data := rest[4 : 4+dataLen]
			sig, err := signer.Sign(rand.Reader, data)
			if err != nil {
				return
			}
			var buf bytes.Buffer
			writeAgentString(&buf, ssh.Marshal(sig))
			if err := writeAgentMsg(conn, 14, buf.Bytes()); err != nil {
				return
			}
		default:
			writeAgentMsg(conn, 5, nil) // SSH_AGENT_FAILURE
		}
	}
}

func writeAgentString(buf *bytes.Buffer, b []byte) {
	binary.Write(buf, binary.BigEndian, uint32(len(b)))
	buf.Write(b)
}

func readAgentMsg(r io.Reader) (byte, []byte, error) {
	var lb [4]byte
	if _, err := io.ReadFull(r, lb[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(lb[:])
	if n == 0 || n > 1<<20 {
		return 0, nil, errors.New("agent: bad message length")
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	return buf[0], buf[1:], nil
}

func writeAgentMsg(w io.Writer, typ byte, payload []byte) error {
	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[:4], uint32(len(payload)+1))
	hdr[4] = typ
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}
