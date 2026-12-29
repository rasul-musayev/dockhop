// Package sshtest is a non-test helper package that starts a real
// golang.org/x/crypto/ssh server on 127.0.0.1:0 with a fixed host key, a fixed
// authorized client key (plus password auth), and an exec handler that accepts
// only `docker system dial-stdio` (serving a mock Docker HTTP API over the
// session) and `command -v docker`.
package sshtest

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// TB is the subset of *testing.T the server needs.
type TB interface {
	Helper()
	Cleanup(func())
	Fatalf(format string, args ...any)
	Errorf(format string, args ...any)
	Logf(format string, args ...any)
}

// Commands accepted by the fake sshd.
const (
	DialStdioCommand = "docker system dial-stdio"
	WhichDockerCmd   = "command -v docker"
)

// Server is a running fake sshd + mock Docker API.
type Server struct {
	Addr    string // 127.0.0.1:port
	Host    string
	Port    int
	HostKey ssh.PublicKey
	// Version is what GET /version reports as Version.
	Version string

	serverConf *ssh.ServerConfig
	clientPEM  []byte

	ln net.Listener

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool

	sessions        atomic.Int64
	accepts         atomic.Int64
	stallKeepalives atomic.Bool
}

// Start launches the server; it is closed via t.Cleanup.
func Start(t TB) *Server {
	t.Helper()
	hostSigner := newSigner(t)
	clientSigner, clientPEM := newSignerPEM(t)

	s := &Server{
		HostKey:   hostSigner.PublicKey(),
		Version:   "0.1.0-mock",
		clientPEM: clientPEM,
		conns:     map[net.Conn]struct{}{},
	}

	clientPub := clientSigner.PublicKey().Marshal()
	conf := &ssh.ServerConfig{
		ServerVersion: "SSH-2.0-dockhop-sshtest",
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == "test" && string(pass) == "secret" {
				return nil, nil
			}
			return nil, errors.New("password rejected")
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(key.Marshal(), clientPub) {
				return nil, nil
			}
			return nil, errors.New("public key rejected")
		},
	}
	conf.AddHostKey(hostSigner)
	s.serverConf = conf

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("sshtest: listen: %v", err)
	}
	s.ln = ln
	s.Addr = ln.Addr().String()
	host, portStr, _ := net.SplitHostPort(s.Addr)
	s.Host = host
	s.Port, _ = strconv.Atoi(portStr)

	go s.acceptLoop()
	t.Cleanup(s.Close)
	return s
}

// ClientKeyPEM returns the private key (OpenSSH PEM) authorized by the server.
func (s *Server) ClientKeyPEM() []byte { return s.clientPEM }

// KnownHostsLine returns a known_hosts line trusting this server's host key.
func (s *Server) KnownHostsLine() string {
	return knownhosts.Line([]string{knownhosts.Normalize(s.Addr)}, s.HostKey)
}

// HostKeyFingerprint returns the SHA256 fingerprint of the server host key.
func (s *Server) HostKeyFingerprint() string { return ssh.FingerprintSHA256(s.HostKey) }

// SessionOpens returns how many exec requests have been received.
func (s *Server) SessionOpens() int { return int(s.sessions.Load()) }

// TransportAccepts returns how many TCP transport connections were accepted.
func (s *Server) TransportAccepts() int { return int(s.accepts.Load()) }

// StallKeepalives makes the server stop answering keepalive@openssh.com
// requests without closing the transport (simulates a black-holed link).
func (s *Server) StallKeepalives(v bool) { s.stallKeepalives.Store(v) }

// DropTransport closes every live transport TCP connection, simulating a
// network drop or a remote sshd restart.
func (s *Server) DropTransport() {
	s.mu.Lock()
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
}

// Close stops the listener and drops all connections.
func (s *Server) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	s.ln.Close()
	for _, c := range conns {
		c.Close()
	}
}

func (s *Server) acceptLoop() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			conn.Close()
			return
		}
		s.conns[conn] = struct{}{}
		s.accepts.Add(1)
		s.mu.Unlock()
		go s.handleConn(conn)
	}
}

func (s *Server) untrack(conn net.Conn) {
	s.mu.Lock()
	delete(s.conns, conn)
	s.mu.Unlock()
}

func (s *Server) handleConn(raw net.Conn) {
	defer func() {
		raw.Close()
		s.untrack(raw)
	}()
	sc, chans, reqs, err := ssh.NewServerConn(raw, s.serverConf)
	if err != nil {
		return
	}
	defer sc.Close()
	go func() {
		for req := range reqs {
			// With stallKeepalives set, keepalive requests are left unanswered
			// (the transport stays open but silent, like a dead network path).
			if req.Type == "keepalive@openssh.com" && s.stallKeepalives.Load() {
				continue
			}
			// Answer keepalives like OpenSSH does; refuse everything else.
			ok := req.Type == "keepalive@openssh.com"
			if req.WantReply {
				req.Reply(ok, nil)
			}
		}
	}()
	for newCh := range chans {
		if newCh.ChannelType() != "session" {
			newCh.Reject(ssh.UnknownChannelType, "only session channels are supported")
			continue
		}
		ch, chReqs, err := newCh.Accept()
		if err != nil {
			continue
		}
		go s.handleSession(ch, chReqs)
	}
}

func (s *Server) handleSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	for req := range reqs {
		if req.Type != "exec" {
			if req.WantReply {
				req.Reply(false, nil)
			}
			continue
		}
		var payload struct{ Command string }
		if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
			req.Reply(false, nil)
			continue
		}
		s.sessions.Add(1)
		req.Reply(true, nil)
		switch payload.Command {
		case DialStdioCommand:
			s.serveDockerAPI(ch)
			sendExit(ch, 0)
		case WhichDockerCmd:
			io.WriteString(ch, "/usr/bin/docker\n")
			sendExit(ch, 0)
		default:
			io.WriteString(ch.Stderr(), "sh: 1: "+payload.Command+": not found\n")
			sendExit(ch, 127)
		}
		return
	}
}

func sendExit(ch ssh.Channel, code uint32) {
	ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{code}))
}

// serveDockerAPI runs the mock Docker HTTP server over the session channel.
func (s *Server) serveDockerAPI(ch ssh.Channel) {
	cc := newChanConn(ch)
	ln := &onceListener{conn: cc, done: cc.done}
	srv := &http.Server{Handler: s.dockerHandler()}
	srv.Serve(ln)
}

func (s *Server) dockerHandler() http.Handler {
	mux := http.NewServeMux()
	// route registers a path both bare (/_ping) and API-versioned
	// (/v1.47/_ping), which is what Docker CLIs request after negotiation.
	route := func(path string, h http.HandlerFunc) {
		mux.HandleFunc(path, h)
		mux.HandleFunc("/{ver}"+path, h)
	}
	route("/_ping", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h := w.Header()
		h.Set("Api-Version", "1.47")
		h.Set("Docker-Experimental", "false")
		h.Set("Ostype", "linux")
		h.Set("Content-Type", "text/plain; charset=utf-8")
		h.Set("Content-Length", "2")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			io.WriteString(w, "OK")
		}
	})
	route("/version", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"Version":       s.Version,
			"ApiVersion":    "1.47",
			"MinAPIVersion": "1.24",
			"Os":            "linux",
			"Arch":          "amd64",
		})
	})
	route("/_echo", func(w http.ResponseWriter, r *http.Request) {
		if ct := r.Header.Get("Content-Type"); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		if v := r.Header.Get("X-Echo"); v != "" {
			w.Header().Set("X-Echo", v)
		}
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			return
		}
		io.Copy(w, r.Body)
	})
	route("/_upgrade", func(w http.ResponseWriter, r *http.Request) {
		upgrade := r.Header.Get("Upgrade")
		if upgrade == "" {
			http.Error(w, "upgrade required", http.StatusBadRequest)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "hijack unsupported", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: " + upgrade + "\r\n\r\n")
		rw.Flush()
		// Echo every byte as it arrives; after the client half-closes (EOF)
		// write a trailer and close. This proves EOF reached the remote
		// command while the remote could still send.
		var buf [4096]byte
		total := 0
		for {
			n, rerr := rw.Read(buf[:])
			if n > 0 {
				total += n
				if _, werr := rw.Write(buf[:n]); werr != nil {
					return
				}
				if werr := rw.Flush(); werr != nil {
					return
				}
			}
			if rerr != nil {
				break
			}
		}
		rw.WriteString("bye:" + strconv.Itoa(total) + "\n")
		rw.Flush()
	})
	return mux
}

func newSigner(t TB) ssh.Signer {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("sshtest: generate key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("sshtest: signer: %v", err)
	}
	return signer
}

func newSignerPEM(t TB) (ssh.Signer, []byte) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("sshtest: generate key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("sshtest: signer: %v", err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatalf("sshtest: marshal key: %v", err)
	}
	return signer, pem.EncodeToMemory(block)
}

// pipeAddr is a dummy net.Addr.
type pipeAddr string

func (pipeAddr) Network() string  { return "pipe" }
func (a pipeAddr) String() string { return string(a) }

// chanConn adapts an ssh.Channel to net.Conn; Close closes the channel (and
// signals the listener), CloseWrite sends channel EOF. Read deadlines work by
// timing out the caller while a background goroutine keeps pumping the
// channel, which net/http requires for Hijack to finish its pending
// background read.
type chanConn struct {
	ch        ssh.Channel
	done      chan struct{}
	closeOnce sync.Once

	mu       sync.Mutex
	deadline time.Time
	dlCh     chan struct{} // closed and replaced on every SetReadDeadline

	resCh   chan readResult
	pending []byte
	readErr error
}

type readResult struct {
	data []byte
	err  error
}

func newChanConn(ch ssh.Channel) *chanConn {
	c := &chanConn{ch: ch, done: make(chan struct{}), resCh: make(chan readResult, 1), dlCh: make(chan struct{})}
	go c.pump()
	return c
}

func (c *chanConn) pump() {
	buf := make([]byte, 32*1024)
	for {
		n, err := c.ch.Read(buf)
		if n > 0 {
			c.resCh <- readResult{data: append([]byte(nil), buf[:n]...)}
		}
		if err != nil {
			c.resCh <- readResult{err: err}
			return
		}
	}
}

func (c *chanConn) Read(p []byte) (int, error) {
	for {
		if len(c.pending) > 0 {
			n := copy(p, c.pending)
			c.pending = c.pending[n:]
			return n, nil
		}
		if c.readErr != nil {
			return 0, c.readErr
		}
		c.mu.Lock()
		dl := c.deadline
		dlCh := c.dlCh
		c.mu.Unlock()
		var timer *time.Timer
		var timerC <-chan time.Time
		if !dl.IsZero() {
			d := time.Until(dl)
			if d <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(d)
			timerC = timer.C
		}
		select {
		case res := <-c.resCh:
			if timer != nil {
				timer.Stop()
			}
			if len(res.data) > 0 {
				c.pending = res.data
				continue
			}
			c.readErr = res.err
		case <-timerC:
			return 0, os.ErrDeadlineExceeded
		case <-dlCh:
			// Deadline changed while waiting: re-evaluate.
			if timer != nil {
				timer.Stop()
			}
		}
	}
}

func (c *chanConn) Write(p []byte) (int, error) { return c.ch.Write(p) }

func (c *chanConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		close(c.done)
		err = c.ch.Close()
	})
	return err
}
func (c *chanConn) CloseWrite() error             { return c.ch.CloseWrite() }
func (c *chanConn) LocalAddr() net.Addr           { return pipeAddr("sshtest-local") }
func (c *chanConn) RemoteAddr() net.Addr          { return pipeAddr("sshtest-remote") }
func (c *chanConn) SetDeadline(t time.Time) error { return c.SetReadDeadline(t) }
func (c *chanConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	close(c.dlCh)
	c.dlCh = make(chan struct{})
	c.mu.Unlock()
	return nil
}
func (c *chanConn) SetWriteDeadline(time.Time) error { return nil }

// onceListener yields one connection, then blocks until it is closed.
type onceListener struct {
	conn  net.Conn
	done  <-chan struct{}
	mu    sync.Mutex
	taken bool
}

func (l *onceListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	if !l.taken {
		l.taken = true
		c := l.conn
		l.mu.Unlock()
		return c, nil
	}
	l.mu.Unlock()
	<-l.done
	return nil, net.ErrClosed
}

func (l *onceListener) Close() error   { return nil }
func (l *onceListener) Addr() net.Addr { return pipeAddr("sshtest-listener") }
