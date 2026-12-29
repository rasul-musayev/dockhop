// Package proxy implements the local endpoint: it accepts Docker client
// connections, recognizes the reserved /_dockhop/ control requests, and pumps
// every other connection through one SSH stream (docker system dial-stdio).
package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rasul-musayev/dockhop/internal/sshx"
)

const (
	// ControlPrefix is reserved on the data endpoint and never forwarded.
	ControlPrefix = "/_dockhop/"
	maxReqLine    = 8192
)

// Endpoint is a parsed local endpoint URL.
type Endpoint struct {
	Proto string // "unix" or "npipe"
	Addr  string // socket path or //./pipe/<name>
	URL   string // canonical URL (DOCKER_HOST value)
}

// ParseEndpoint parses "unix://<abs path>" or "npipe:////./pipe/<name>".
func ParseEndpoint(s, goos string) (Endpoint, error) {
	switch {
	case strings.HasPrefix(s, "unix://"):
		rest := strings.TrimPrefix(s, "unix://")
		path := rest
		if goos == "windows" {
			// Accept unix://C:/x/docker.sock and unix:///C:/x/docker.sock.
			p := strings.TrimPrefix(path, "/")
			if len(p) >= 2 && isDrive(p[0]) && p[1] == ':' {
				path = p
			} else {
				return Endpoint{}, fmt.Errorf("invalid unix endpoint %q: on Windows use unix://C:/path/docker.sock", s)
			}
			if strings.Contains(path, `\`) {
				return Endpoint{}, fmt.Errorf("invalid unix endpoint %q: use forward slashes", s)
			}
		} else if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "\x00") {
			return Endpoint{}, fmt.Errorf("invalid unix endpoint %q: path must be absolute", s)
		}
		if path == "" || path == "/" {
			return Endpoint{}, fmt.Errorf("invalid unix endpoint %q: empty path", s)
		}
		return Endpoint{Proto: "unix", Addr: path, URL: "unix://" + path}, nil

	case strings.HasPrefix(s, "npipe://"):
		if goos != "windows" {
			return Endpoint{}, fmt.Errorf("invalid endpoint %q: npipe is only available on Windows", s)
		}
		rest := strings.TrimPrefix(s, "npipe://")
		rest = strings.ReplaceAll(rest, `\`, "/")
		const pipePrefix = "//./pipe/"
		if !strings.HasPrefix(rest, pipePrefix) {
			return Endpoint{}, fmt.Errorf("invalid npipe endpoint %q: want npipe:////./pipe/<name>", s)
		}
		name := strings.TrimPrefix(rest, pipePrefix)
		if name == "" || strings.Contains(name, "/") {
			return Endpoint{}, fmt.Errorf("invalid npipe endpoint %q: want npipe:////./pipe/<name>", s)
		}
		return Endpoint{Proto: "npipe", Addr: pipePrefix + name, URL: "npipe://" + pipePrefix + name}, nil
	}
	return Endpoint{}, fmt.Errorf("invalid endpoint %q: want unix://<path> or (Windows) npipe:////./pipe/<name>", s)
}

func isDrive(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

// listenUnix binds an AF_UNIX socket, mode 0600. A stale socket file is
// unlinked only when a dial to it fails (nothing is listening); a live
// listener means another process owns the endpoint and we report it busy.
func listenUnix(addr string) (net.Listener, error) {
	ln, err := net.Listen("unix", addr)
	if err == nil {
		return ln, chmodEndpoint(addr, ln)
	}
	if !errors.Is(err, syscall.EADDRINUSE) {
		return nil, fmt.Errorf("endpoint busy: %s: %w", addr, err)
	}
	dctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if c, derr := dialEndpoint(dctx, Endpoint{Proto: "unix", Addr: addr}); derr == nil {
		c.Close()
		return nil, fmt.Errorf("endpoint busy: %s", addr)
	}
	if rerr := os.Remove(addr); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return nil, fmt.Errorf("endpoint busy: %s: %w", addr, rerr)
	}
	ln, err = net.Listen("unix", addr)
	if err != nil {
		return nil, fmt.Errorf("endpoint busy: %s: %w", addr, err)
	}
	return ln, chmodEndpoint(addr, ln)
}

// chmodEndpoint restricts a unix socket file to the creating user (Unix only).
func chmodEndpoint(addr string, ln net.Listener) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	if err := os.Chmod(addr, 0o600); err != nil {
		ln.Close()
		os.Remove(addr)
		return fmt.Errorf("chmod endpoint %s: %w", addr, err)
	}
	return nil
}

// RemoveEndpointFile deletes a leftover unix socket file for a unix://
// endpoint URL. Named pipes disappear with their process and are a no-op.
func RemoveEndpointFile(endpointURL string) {
	ep, err := ParseEndpoint(endpointURL, runtime.GOOS)
	if err != nil || ep.Proto != "unix" {
		return
	}
	os.Remove(ep.Addr)
}

// Dial connects to a local endpoint URL (unix socket or Windows named pipe).
func Dial(ctx context.Context, endpointURL string) (net.Conn, error) {
	ep, err := ParseEndpoint(endpointURL, runtime.GOOS)
	if err != nil {
		return nil, err
	}
	return dialEndpoint(ctx, ep)
}

// Delays defaults.
const (
	defaultOpenTimeout  = 10 * time.Second
	defaultSlotsWait    = 2 * time.Second
	defaultDrainTimeout = 3 * time.Second
)

// Conns is the connection section of the control status document.
type Conns struct {
	Active int `json:"active"`
	Total  int `json:"total"`
	Max    int `json:"max"`
}

// Status is the GET /_dockhop/status response document.
type Status struct {
	Version   string      `json:"version"`
	PID       int         `json:"pid"`
	Endpoint  string      `json:"endpoint"`
	Host      string      `json:"host"`
	StartedAt string      `json:"started_at"`
	SSH       sshx.Status `json:"ssh"`
	Conns     Conns       `json:"conns"`
	LogFile   string      `json:"log_file"`
}

// Proxy serves one local endpoint.
type Proxy struct {
	Opener     sshx.Opener
	MaxConns   int
	Log        *slog.Logger
	OnShutdown func()

	// Status fields filled in by the daemon.
	Version   string
	PID       int
	Endpoint  string
	Host      string
	StartedAt time.Time
	LogFile   string
	SSHStatus func() sshx.Status

	// Tunables (tests shorten them).
	OpenTimeout  time.Duration
	SlotsWait    time.Duration
	DrainTimeout time.Duration

	sem    chan struct{}
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	connWG sync.WaitGroup
	active int
	total  int
}

func (p *Proxy) logger() *slog.Logger {
	if p.Log != nil {
		return p.Log
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func (p *Proxy) openTimeout() time.Duration {
	if p.OpenTimeout > 0 {
		return p.OpenTimeout
	}
	return defaultOpenTimeout
}

func (p *Proxy) slotsWait() time.Duration {
	if p.SlotsWait > 0 {
		return p.SlotsWait
	}
	return defaultSlotsWait
}

func (p *Proxy) drainTimeout() time.Duration {
	if p.DrainTimeout > 0 {
		return p.DrainTimeout
	}
	return defaultDrainTimeout
}

// Status returns a snapshot of the control status document.
func (p *Proxy) Status() Status {
	p.mu.Lock()
	active, total := p.active, p.total
	p.mu.Unlock()
	st := Status{
		Version:  p.Version,
		PID:      p.PID,
		Endpoint: p.Endpoint,
		Host:     p.Host,
		Conns:    Conns{Active: active, Total: total, Max: p.MaxConns},
		LogFile:  p.LogFile,
	}
	if !p.StartedAt.IsZero() {
		st.StartedAt = p.StartedAt.UTC().Format(time.RFC3339)
	}
	if p.SSHStatus != nil {
		st.SSH = p.SSHStatus()
	}
	return st
}

// Serve accepts connections on ln until ctx is canceled. On cancellation the
// listener is closed, active connections get DrainTimeout to finish, then are
// closed.
func (p *Proxy) Serve(ctx context.Context, ln net.Listener) error {
	if p.MaxConns <= 0 {
		p.MaxConns = 64
	}
	p.mu.Lock()
	p.sem = make(chan struct{}, p.MaxConns)
	p.conns = map[net.Conn]struct{}{}
	p.mu.Unlock()

	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			ln.Close()
		case <-stop:
		}
	}()

	var acceptErr error
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				break
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			acceptErr = err
			break
		}
		p.mu.Lock()
		p.conns[c] = struct{}{}
		p.mu.Unlock()
		p.connWG.Add(1)
		go func() {
			defer p.connWG.Done()
			defer func() {
				p.mu.Lock()
				delete(p.conns, c)
				p.mu.Unlock()
				c.Close()
			}()
			p.handle(ctx, c)
		}()
	}

	// Shutdown: give active data connections a short grace period, then cut them.
	done := make(chan struct{})
	go func() { p.connWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(p.drainTimeout()):
		p.closeAll()
		select {
		case <-done:
		case <-time.After(time.Second):
		}
	}
	if acceptErr != nil && ctx.Err() == nil {
		return acceptErr
	}
	return nil
}

func (p *Proxy) closeAll() {
	p.mu.Lock()
	conns := make([]net.Conn, 0, len(p.conns))
	for c := range p.conns {
		conns = append(conns, c)
	}
	p.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
}

// handle serves one accepted local connection.
func (p *Proxy) handle(ctx context.Context, c net.Conn) {
	br := bufio.NewReaderSize(c, maxReqLine)
	line, err := readLine(br, maxReqLine)
	if err != nil && len(line) == 0 {
		return
	}

	if method, path, ok := parseRequestLine(line); ok && strings.HasPrefix(path, ControlPrefix) {
		p.handleControl(c, method, path)
		return
	}

	select {
	case p.sem <- struct{}{}:
	case <-time.After(p.slotsWait()):
		p.logger().Warn("connection refused: max-conns reached", "max", p.MaxConns)
		return
	case <-ctx.Done():
		return
	}
	defer func() { <-p.sem }()

	p.mu.Lock()
	p.active++
	p.total++
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.active--
		p.mu.Unlock()
	}()

	openCtx, cancel := context.WithTimeout(ctx, p.openTimeout())
	defer cancel()
	remote, err := p.Opener.Open(openCtx)
	if err != nil {
		p.logger().Warn("ssh open failed; closing local connection", "error", err)
		// 502 lets Docker CLI surface something better than a bare EOF.
		msg := "dockhop: cannot open ssh stream: " + err.Error() + "\n"
		fmt.Fprintf(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(msg), msg)
		return
	}
	defer remote.Close()

	replay := append([]byte(nil), line...)
	if n := br.Buffered(); n > 0 {
		b, _ := br.Peek(n)
		replay = append(replay, b...)
	}
	pump(c, remote, replay)
}

// handleControl answers /_dockhop/ requests locally.
func (p *Proxy) handleControl(c net.Conn, method, path string) {
	switch path {
	case ControlPrefix + "status":
		if method != http.MethodGet {
			writeControl(c, http.StatusMethodNotAllowed, "application/json", nil, "GET")
			return
		}
		b, _ := json.Marshal(p.Status())
		writeControl(c, http.StatusOK, "application/json", b, "")
	case ControlPrefix + "shutdown":
		if method != http.MethodPost {
			writeControl(c, http.StatusMethodNotAllowed, "application/json", nil, "POST")
			return
		}
		writeControl(c, http.StatusAccepted, "application/json", nil, "")
		if p.OnShutdown != nil {
			p.OnShutdown()
		}
	default:
		writeControl(c, http.StatusNotFound, "application/json", []byte(`{"error":"not found"}`), "")
	}
}

func writeControl(c net.Conn, code int, contentType string, body []byte, allow string) {
	var b strings.Builder
	fmt.Fprintf(&b, "HTTP/1.1 %d %s\r\n", code, http.StatusText(code))
	b.WriteString("Content-Type: " + contentType + "\r\n")
	fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	if allow != "" {
		b.WriteString("Allow: " + allow + "\r\n")
	}
	b.WriteString("Connection: close\r\n\r\n")
	c.Write([]byte(b.String()))
	if len(body) > 0 {
		c.Write(body)
	}
}

// readLine reads up to and including '\n', or until EOF, capped at max bytes.
func readLine(br *bufio.Reader, max int) ([]byte, error) {
	var out []byte
	for {
		frag, err := br.ReadSlice('\n')
		out = append(out, frag...)
		if err == bufio.ErrBufferFull {
			if len(out) >= max {
				return out, errors.New("request line too long")
			}
			continue
		}
		if len(out) > max {
			return out[:max], errors.New("request line too long")
		}
		return out, err
	}
}

// parseRequestLine recognizes "METHOD SP PATH SP HTTP/x.y".
func parseRequestLine(line []byte) (method, path string, ok bool) {
	s := strings.TrimRight(string(line), "\r\n")
	parts := strings.SplitN(s, " ", 3)
	if len(parts) != 3 || !strings.HasPrefix(parts[2], "HTTP/") || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// pump copies bytes both ways and propagates half-close: local EOF closes the
// remote stdin (channel EOF), remote EOF closes the local write side.
func pump(local, remote net.Conn, replay []byte) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if len(replay) > 0 {
			if _, err := remote.Write(replay); err != nil {
				local.Close()
				remote.Close()
				return
			}
		}
		if _, err := io.Copy(remote, local); err != nil {
			local.Close()
			remote.Close()
			return
		}
		if !closeWrite(remote) {
			remote.Close()
		}
	}()
	go func() {
		defer wg.Done()
		if _, err := io.Copy(local, remote); err != nil {
			local.Close()
			remote.Close()
			return
		}
		if !closeWrite(local) {
			// No half-close on the local endpoint: close it so the client
			// sees EOF (shortcut: the upload direction ends here too).
			local.Close()
		}
	}()
	wg.Wait()
}

func closeWrite(c net.Conn) bool {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite() == nil
	}
	return false
}

// FetchStatus fetches GET /_dockhop/status from endpointURL.
func FetchStatus(endpointURL string, timeout time.Duration) (*Status, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c, err := Dial(ctx, endpointURL)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if dl, ok := ctx.Deadline(); ok {
		c.SetDeadline(dl)
	}
	if _, err := io.WriteString(c, "GET "+ControlPrefix+"status HTTP/1.1\r\nHost: dockhop\r\nConnection: close\r\n\r\n"); err != nil {
		return nil, err
	}
	br := bufio.NewReader(c)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if !strings.Contains(statusLine, " 200 ") {
		return nil, fmt.Errorf("unexpected status response %q", strings.TrimSpace(statusLine))
	}
	headers := map[string]string{}
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		l = strings.TrimRight(l, "\r\n")
		if l == "" {
			break
		}
		k, v, _ := strings.Cut(l, ":")
		headers[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	var body []byte
	if cl := headers["content-length"]; cl != "" {
		var n int
		fmt.Sscanf(cl, "%d", &n)
		body = make([]byte, n)
		if _, err := io.ReadFull(br, body); err != nil {
			return nil, err
		}
	} else {
		body, err = io.ReadAll(br)
		if err != nil {
			return nil, err
		}
	}
	var st Status
	if err := json.Unmarshal(body, &st); err != nil {
		return nil, fmt.Errorf("decode status: %w", err)
	}
	return &st, nil
}

// RequestShutdown sends POST /_dockhop/shutdown to endpointURL.
func RequestShutdown(endpointURL string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c, err := Dial(ctx, endpointURL)
	if err != nil {
		return err
	}
	defer c.Close()
	if dl, ok := ctx.Deadline(); ok {
		c.SetDeadline(dl)
	}
	if _, err := io.WriteString(c, "POST "+ControlPrefix+"shutdown HTTP/1.1\r\nHost: dockhop\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"); err != nil {
		return err
	}
	br := bufio.NewReader(c)
	line, err := br.ReadString('\n')
	if err != nil {
		return err
	}
	if !strings.Contains(line, " 202 ") {
		return fmt.Errorf("unexpected shutdown response %q", strings.TrimSpace(line))
	}
	return nil
}
