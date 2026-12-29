// Package sshx holds one persistent SSH connection and opens one SSH session
// channel (running the constant remote command) per local Docker connection.
package sshx

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// ErrFatal marks errors that retrying cannot fix: bad host key, failed
// authentication, unusable identity, missing known_hosts. The daemon stops on
// these; everything else is transient and retried with backoff.
var ErrFatal = errors.New("fatal ssh error")

// Status is the SSH section of the control status document.
type Status struct {
	Connected  bool   `json:"connected"`
	Since      string `json:"since"`
	LastError  string `json:"last_error"`
	Reconnects int    `json:"reconnects"`
	// AcceptedHostKey describes a key just added under --accept-new-host-key.
	AcceptedHostKey string `json:"accepted_host_key,omitempty"`
}

// Opener is the narrow interface the proxy needs.
type Opener interface {
	Open(ctx context.Context) (net.Conn, error)
}

// Dialer is the full SSH connection interface (proxy seam, test seam).
type Dialer interface {
	Opener
	Connect(ctx context.Context) error
	Status() Status
	Close() error
}

// Config is the SSH client configuration (built from config.Config by callers).
type Config struct {
	Host             string // alias, used in error messages
	Hostname         string
	Port             int
	User             string
	IdentityFiles    []string
	Identity         string // explicit --identity overrides IdentityFiles
	KnownHosts       string // empty = ~/.ssh/known_hosts
	AcceptNewHostKey bool
	Keepalive        time.Duration
	ConnectTimeout   time.Duration
	RemoteCommand    string
	AgentSock        string // empty = platform default
}

const (
	initialBackoff = 250 * time.Millisecond
	maxBackoff     = 5 * time.Second
	maxOpenRetries = 40
	openRetryDelay = 50 * time.Millisecond
)

// keepaliveReply is how long a keepalive reply may take before the transport
// is considered dead. A variable so tests can shorten it.
var keepaliveReply = 10 * time.Second

// Client is the single-connection SSH dialer.
type Client struct {
	cfg Config
	log *slog.Logger

	authOnce sync.Once
	methods  []ssh.AuthMethod
	tried    []string
	authErr  error

	hkOnce sync.Once
	hk     *hostKeys
	hkErr  error

	mu            sync.Mutex
	conn          *ssh.Client
	genDone       chan struct{}
	dialing       chan struct{}
	backoff       time.Duration
	everConnected bool
	status        Status
	closed        bool
}

// New returns a Client; no network activity happens until Connect or Open.
func New(cfg Config, log *slog.Logger) *Client {
	if cfg.Port == 0 {
		cfg.Port = 22
	}
	if cfg.Keepalive <= 0 {
		cfg.Keepalive = 15 * time.Second
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = 10 * time.Second
	}
	if cfg.RemoteCommand == "" {
		cfg.RemoteCommand = "docker system dial-stdio"
	}
	if log == nil {
		log = slog.New(slog.NewTextHandler(nopWriter{}, nil))
	}
	return &Client{cfg: cfg, log: log}
}

type nopWriter struct{}

func (nopWriter) Write(p []byte) (int, error) { return len(p), nil }

// Connect keeps trying to establish the SSH connection until it succeeds, a
// fatal error occurs, or ctx is done. Transient failures are retried with
// backoff.
func (c *Client) Connect(ctx context.Context) error {
	_, err := c.ensureConn(ctx)
	return err
}

// ensureConn returns the current live client, dialing if needed. Concurrent
// callers share one in-flight dial (singleflight).
func (c *Client) ensureConn(ctx context.Context) (*ssh.Client, error) {
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, errors.New("ssh client closed")
		}
		if c.conn != nil {
			conn := c.conn
			c.mu.Unlock()
			return conn, nil
		}
		if ch := c.dialing; ch != nil {
			c.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		ch := make(chan struct{})
		c.dialing = ch
		c.mu.Unlock()

		conn, err := c.dialOnce(ctx)

		c.mu.Lock()
		c.dialing = nil
		close(ch)
		if err == nil {
			if c.closed {
				c.mu.Unlock()
				conn.Close()
				return nil, errors.New("ssh client closed")
			}
			c.attachLocked(conn)
			c.mu.Unlock()
			return conn, nil
		}
		fatal := errors.Is(err, ErrFatal)
		c.status.LastError = err.Error()
		wait := c.nextBackoffLocked()
		c.mu.Unlock()
		if c.log != nil {
			c.log.Warn("ssh connect failed", "host", c.cfg.Host, "error", err)
		}
		if fatal {
			return nil, err
		}
		if serr := sleepCtx(ctx, wait); serr != nil {
			return nil, serr
		}
	}
}

func (c *Client) nextBackoffLocked() time.Duration {
	if c.backoff == 0 {
		c.backoff = initialBackoff
	} else {
		c.backoff *= 2
		if c.backoff > maxBackoff {
			c.backoff = maxBackoff
		}
	}
	return c.backoff
}

func (c *Client) attachLocked(conn *ssh.Client) {
	done := make(chan struct{})
	c.conn = conn
	c.genDone = done
	c.status.Connected = true
	c.status.Since = time.Now().UTC().Format(time.RFC3339)
	c.status.LastError = ""
	if c.everConnected {
		c.status.Reconnects++
	}
	c.everConnected = true
	c.backoff = 0
	if c.hk != nil {
		if a := c.hk.Accepted(); a != "" {
			c.status.AcceptedHostKey = a
		}
	}
	go c.watchConn(conn, done)
	go c.keepalive(conn, done)
}

// watchConn notices transport loss (peer reset, network drop) immediately.
func (c *Client) watchConn(conn *ssh.Client, done <-chan struct{}) {
	err := conn.Wait()
	if err == nil {
		err = errors.New("connection closed")
	}
	c.drop(conn, fmt.Errorf("ssh connection lost: %w", err))
}

// keepalive sends keepalive@openssh.com every Keepalive interval and closes
// the connection when the reply is missing or the request fails.
func (c *Client) keepalive(conn *ssh.Client, done <-chan struct{}) {
	t := time.NewTicker(c.cfg.Keepalive)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			reply := make(chan error, 1)
			go func() {
				// Any reply (success or failure) proves the transport is alive.
				_, _, err := conn.SendRequest("keepalive@openssh.com", true, nil)
				reply <- err
			}()
			select {
			case <-done:
				return
			case err := <-reply:
				if err != nil {
					c.drop(conn, fmt.Errorf("keepalive failed: %w", err))
					return
				}
			case <-time.After(keepaliveReply):
				c.drop(conn, errors.New("keepalive timeout"))
				return
			}
		}
	}
}

// drop clears the connection if it is still the current one.
func (c *Client) drop(conn *ssh.Client, err error) {
	c.mu.Lock()
	if c.conn != conn {
		c.mu.Unlock()
		return
	}
	c.conn = nil
	if c.genDone != nil {
		close(c.genDone)
		c.genDone = nil
	}
	c.status.Connected = false
	if err != nil {
		c.status.LastError = err.Error()
	}
	c.mu.Unlock()
	if c.log != nil {
		c.log.Warn("ssh disconnected", "host", c.cfg.Host, "error", err)
	}
	conn.Close()
}

// Status returns a snapshot of the connection state.
func (c *Client) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.status
}

// Close tears down the SSH connection and rejects further use.
func (c *Client) Close() error {
	c.mu.Lock()
	c.closed = true
	conn := c.conn
	c.conn = nil
	if c.genDone != nil {
		close(c.genDone)
		c.genDone = nil
	}
	c.status.Connected = false
	c.mu.Unlock()
	if conn != nil {
		c.log.Info("ssh closed", "host", c.cfg.Host)
		return conn.Close()
	}
	return nil
}

// Open returns a bidirectional stream that runs the constant remote command.
// If the connection is gone (or the channel open fails) it redials once, with
// backoff, then retries the channel open.
func (c *Client) Open(ctx context.Context) (net.Conn, error) {
	redialed := false
	for {
		conn, err := c.ensureConn(ctx)
		if err != nil {
			return nil, err
		}
		stream, err := c.openStream(ctx, conn)
		if err == nil {
			return stream, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if redialed {
			return nil, err
		}
		redialed = true
		// A failed channel open on an idle connection usually means the
		// transport is dead: drop it and let ensureConn dial a fresh one.
		c.drop(conn, fmt.Errorf("channel open failed: %w", err))
	}
}

// openStream opens a session, retrying channel-open refusals (sshd
// MaxSessions) 40 times every 50ms before giving up.
func (c *Client) openStream(ctx context.Context, conn *ssh.Client) (net.Conn, error) {
	onErr := func(err error) { c.drop(conn, err) }
	var lastErr error
	for attempt := 0; attempt < maxOpenRetries; attempt++ {
		stream, err := openStream(ctx, conn, c.cfg.RemoteCommand, onErr)
		if err == nil {
			return stream, nil
		}
		lastErr = err
		var oe *ssh.OpenChannelError
		if !errors.As(err, &oe) {
			return nil, err
		}
		if serr := sleepCtx(ctx, openRetryDelay); serr != nil {
			return nil, serr
		}
	}
	c.log.Warn("ssh channel open refused; remote sshd MaxSessions limit? raise MaxSessions in sshd_config", "host", c.cfg.Host, "error", lastErr)
	return nil, fmt.Errorf("%w (remote sshd MaxSessions limit? raise MaxSessions in sshd_config)", lastErr)
}

func (c *Client) dialOnce(ctx context.Context) (*ssh.Client, error) {
	c.authOnce.Do(func() {
		c.methods, c.tried, c.authErr = authMethods(c.cfg)
	})
	if c.authErr != nil {
		return nil, c.authErr
	}
	c.hkOnce.Do(func() {
		c.hk, c.hkErr = hostKeyCallback(c.cfg, c.log)
	})
	if c.hkErr != nil {
		return nil, c.hkErr
	}

	addr := net.JoinHostPort(c.cfg.Hostname, fmt.Sprintf("%d", c.cfg.Port))
	d := net.Dialer{Timeout: c.cfg.ConnectTimeout, KeepAlive: 15 * time.Second}
	raw, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", addr, err)
	}
	cc := &ssh.ClientConfig{
		User:            c.cfg.User,
		Auth:            c.methods,
		HostKeyCallback: c.hk.Callback,
		Timeout:         c.cfg.ConnectTimeout,
	}
	sshConn, chans, reqs, err := ssh.NewClientConn(raw, addr, cc)
	if err != nil {
		raw.Close()
		return nil, c.classifyHandshakeError(addr, err)
	}
	if c.log != nil {
		c.log.Info("ssh connected", "host", c.cfg.Host, "addr", addr, "user", c.cfg.User)
	}
	return ssh.NewClient(sshConn, chans, reqs), nil
}

func (c *Client) classifyHandshakeError(addr string, err error) error {
	if errors.Is(err, ErrFatal) {
		return err
	}
	msg := err.Error()
	if strings.Contains(msg, "unable to authenticate") || strings.Contains(msg, "no supported methods remain") {
		return fmt.Errorf("%w: ssh authentication failed for %s@%s: tried %s (%v)", ErrFatal, c.cfg.User, addr, strings.Join(c.tried, "; "), err)
	}
	return fmt.Errorf("ssh handshake with %s: %w", addr, err)
}

// RemoteDockerPath runs `command -v docker` over a fresh session on the
// current connection (used by doctor). It does not retry with backoff beyond
// the lifetime of ctx.
func (c *Client) RemoteDockerPath(ctx context.Context) (string, error) {
	conn, err := c.ensureConn(ctx)
	if err != nil {
		return "", err
	}
	type result struct {
		out string
		err error
	}
	ch := make(chan result, 1)
	go func() {
		sess, err := conn.NewSession()
		if err != nil {
			ch <- result{err: fmt.Errorf("ssh session open: %w", err)}
			return
		}
		defer sess.Close()
		out, err := sess.Output("command -v docker")
		if err != nil {
			var ee *ssh.ExitError
			if errors.As(err, &ee) && ee.ExitStatus() == 127 {
				ch <- result{err: errors.New("docker not found on host (`command -v docker` exited 127)")}
				return
			}
			ch <- result{err: fmt.Errorf("command -v docker: %w", err)}
			return
		}
		ch <- result{out: strings.TrimSpace(string(out))}
	}()
	select {
	case r := <-ch:
		return r.out, r.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
