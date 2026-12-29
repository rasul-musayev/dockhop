package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rasul-musayev/dockhop/internal/sshx"
)

func TestParseEndpoint(t *testing.T) {
	tests := []struct {
		in, goos string
		ok       bool
		proto    string
		addr     string
		url      string
	}{
		{"unix:///home/u/.local/state/dockhop/docker.sock", "linux", true, "unix", "/home/u/.local/state/dockhop/docker.sock", "unix:///home/u/.local/state/dockhop/docker.sock"},
		{"unix://C:/Users/u/docker.sock", "windows", true, "unix", "C:/Users/u/docker.sock", "unix://C:/Users/u/docker.sock"},
		{"unix:///C:/Users/u/docker.sock", "windows", true, "unix", "C:/Users/u/docker.sock", "unix://C:/Users/u/docker.sock"},
		{"unix://C:\\Users\\u\\docker.sock", "windows", false, "", "", ""},
		{"unix://relative/docker.sock", "linux", false, "", "", ""},
		{"unix://", "linux", false, "", "", ""},
		{"unix:///", "linux", false, "", "", ""},
		{"npipe:////./pipe/dockhop", "windows", true, "npipe", "//./pipe/dockhop", "npipe:////./pipe/dockhop"},
		{"npipe:////./pipe/dockhop", "linux", false, "", "", ""},
		{"npipe:////./pipe/", "windows", false, "", "", ""},
		{"npipe://./pipe/dockhop", "windows", false, "", "", ""},
		{"tcp://127.0.0.1:2375", "linux", false, "", "", ""},
		{"", "linux", false, "", "", ""},
	}
	for _, tc := range tests {
		ep, err := ParseEndpoint(tc.in, tc.goos)
		if tc.ok != (err == nil) {
			t.Errorf("ParseEndpoint(%q, %q) err = %v, want ok=%v", tc.in, tc.goos, err, tc.ok)
			continue
		}
		if !tc.ok {
			continue
		}
		if ep.Proto != tc.proto || ep.Addr != tc.addr || ep.URL != tc.url {
			t.Errorf("ParseEndpoint(%q, %q) = %+v, want %s %s %s", tc.in, tc.goos, ep, tc.proto, tc.addr, tc.url)
		}
	}
}

// fakeOpener dials a per-test remote listener, or calls fn.
type fakeOpener struct {
	mu    sync.Mutex
	calls int
	fn    func(ctx context.Context) (net.Conn, error)
}

func (o *fakeOpener) Open(ctx context.Context) (net.Conn, error) {
	o.mu.Lock()
	o.calls++
	o.mu.Unlock()
	return o.fn(ctx)
}

func (o *fakeOpener) Calls() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.calls
}

type testEnv struct {
	t        testing.TB
	endpoint string
	proxy    *Proxy
	cancel   context.CancelFunc
	done     chan struct{}
	err      error
	opener   *fakeOpener
}

// shortTempDir returns a short temporary directory for unix sockets.
// t.TempDir() embeds the test name and on macOS exceeds the 104-byte
// sun_path limit (bind: invalid argument).
func shortTempDir(tb testing.TB) string {
	tb.Helper()
	dir, err := os.MkdirTemp("", "dh")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// startProxy starts a proxy on a unix endpoint in a temp dir.
func startProxy(t *testing.T, serve func(net.Conn), tweak func(*Proxy)) *testEnv {
	t.Helper()
	return startProxyOn(t, Endpoint{Proto: "unix", Addr: filepath.Join(shortTempDir(t), "docker.sock")}, serve, tweak)
}

// startProxyOn starts a proxy on the given endpoint, backed by a remote
// listener that serves each opened stream with serve.
func startProxyOn(t *testing.T, ep Endpoint, serve func(net.Conn), tweak func(*Proxy)) *testEnv {
	t.Helper()
	remoteLn, err := net.Listen("unix", filepath.Join(shortTempDir(t), "remote.sock"))
	if err != nil {
		t.Fatalf("remote listen: %v", err)
	}
	if serve != nil {
		go func() {
			for {
				c, err := remoteLn.Accept()
				if err != nil {
					return
				}
				go func() {
					defer c.Close()
					serve(c)
				}()
			}
		}()
	}
	t.Cleanup(func() { remoteLn.Close() })

	opener := &fakeOpener{fn: func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", remoteLn.Addr().String())
	}}

	if ep.URL == "" {
		ep.URL = "unix://" + filepath.ToSlash(ep.Addr)
	}
	ln, err := Listen(ep)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	p := &Proxy{
		MaxConns:     8,
		Version:      "0.1.0-test",
		PID:          1234,
		Endpoint:     ep.URL,
		Host:         "vps",
		StartedAt:    time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC),
		SlotsWait:    300 * time.Millisecond,
		DrainTimeout: 150 * time.Millisecond,
	}
	if tweak != nil {
		tweak(p)
	}
	if p.Opener == nil {
		p.Opener = opener
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	env := &testEnv{t: t, endpoint: ep.URL, proxy: p, cancel: cancel, done: done, opener: opener}
	go func() {
		env.err = p.Serve(ctx, ln)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})

	// Wait until the endpoint answers.
	deadline := time.Now().Add(3 * time.Second)
	for {
		c, derr := Dial(ctx, ep.URL)
		if derr == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("endpoint never became ready: %v", derr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The readiness dial itself counts as an accepted connection but carries
	// no request; wait for it to be drained.
	time.Sleep(20 * time.Millisecond)

	return env
}

func (e *testEnv) dial() net.Conn {
	e.t.Helper()
	c, err := Dial(context.Background(), e.endpoint)
	if err != nil {
		e.t.Fatalf("dial endpoint: %v", err)
	}
	e.t.Cleanup(func() { c.Close() })
	return c
}

func TestGETAndPOSTFlowByteExact(t *testing.T) {
	type seen struct {
		method, path string
		body         []byte
	}
	got := make(chan seen, 2)
	env := startProxy(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		req, err := readHTTPRequest(br)
		if err != nil {
			return
		}
		body, _ := io.ReadAll(req.Body)
		got <- seen{req.Method, req.URL.Path, body}
		if req.Method == "GET" {
			// Chunked response with two chunks and a trailer-free terminator.
			io.WriteString(c, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\nContent-Type: text/plain\r\n\r\n5\r\nhello\r\n6\r\n world\r\n0\r\n\r\n")
			return
		}
		io.WriteString(c, "HTTP/1.1 201 Created\r\nContent-Length: 3\r\n\r\nok\n")
	}, nil)
	_ = env

	// GET with a chunked response.
	c := env.dial()
	io.WriteString(c, "GET /_ping HTTP/1.1\r\nHost: docker\r\n\r\n")
	resp, err := readHTTPResponse(bufio.NewReader(c))
	if err != nil {
		t.Fatalf("GET response: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "hello world" {
		t.Fatalf("GET resp = %d %q", resp.StatusCode, body)
	}
	c.Close()

	// POST with a body larger than one read buffer.
	payload := bytes.Repeat([]byte("abcdefgh"), 1024) // 8 KB
	c2 := env.dial()
	fmt.Fprintf(c2, "POST /containers/create?name=x HTTP/1.1\r\nHost: docker\r\nContent-Length: %d\r\n\r\n", len(payload))
	c2.Write(payload)
	resp2, err := readHTTPResponse(bufio.NewReader(c2))
	if err != nil {
		t.Fatalf("POST response: %v", err)
	}
	rb, _ := io.ReadAll(resp2.Body)
	if resp2.StatusCode != 201 || string(rb) != "ok\n" {
		t.Fatalf("POST resp = %d %q", resp2.StatusCode, rb)
	}

	for i := 0; i < 2; i++ {
		s := <-got
		switch s.method {
		case "GET":
			if s.path != "/_ping" {
				t.Errorf("GET path = %q", s.path)
			}
		case "POST":
			if s.path != "/containers/create?name=x" {
				t.Errorf("POST path = %q", s.path)
			}
			if !bytes.Equal(s.body, payload) {
				t.Errorf("POST body mismatch: got %d bytes want %d", len(s.body), len(payload))
			}
		default:
			t.Errorf("unexpected method %q", s.method)
		}
	}
}

func TestHijackedEchoHalfClose(t *testing.T) {
	// On Windows, AF_UNIX occasionally loses a half-close FIN (reproduced
	// without dockhop code: ~2/1600 connections), which stalls this scenario.
	// Retry up to 3 times; every assertion stays the same.
	for attempt := 1; attempt <= 3; attempt++ {
		if hijackedEchoHalfCloseOnce(t) {
			return
		}
		t.Logf("attempt %d: half-close did not complete; retrying (known Windows AF_UNIX FIN loss)", attempt)
	}
	t.Fatal("hijacked echo half-close failed on 3 attempts")
}

func hijackedEchoHalfCloseOnce(t *testing.T) bool {
	t.Helper()
	env := startProxy(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		req, err := readHTTPRequest(br)
		if err != nil {
			return
		}
		_ = req
		// 101 upgrade, write a banner, then echo everything until the client
		// half-closes; only then send the trailer. The trailer proves EOF
		// reached the remote side while the remote could still write.
		io.WriteString(c, "HTTP/1.1 101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		io.WriteString(c, "banner\n")
		n, _ := io.Copy(c, br)
		fmt.Fprintf(c, "bye:%d\n", n)
	}, nil)

	c := env.dial()
	io.WriteString(c, "POST /_upgrade HTTP/1.1\r\nHost: docker\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\nping")
	cw := c.(interface{ CloseWrite() error })
	if err := cw.CloseWrite(); err != nil {
		t.Logf("local CloseWrite: %v", err)
		return false
	}
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	out, err := io.ReadAll(c)
	s := string(out)
	if !strings.HasPrefix(s, "HTTP/1.1 101 UPGRADED\r\n") {
		t.Logf("no upgrade response: err=%v got=%q", err, out)
		return false
	}
	if !strings.Contains(s, "banner\npingbye:4\n") {
		t.Logf("incomplete echo transcript (err=%v): %q", err, s)
		return false
	}
	return true
}

func TestOpenerErrorReturns502(t *testing.T) {
	env := startProxy(t, nil, func(p *Proxy) {
		p.Opener = &fakeOpener{fn: func(context.Context) (net.Conn, error) {
			return nil, errors.New("ssh is down")
		}}
	})
	c := env.dial()
	io.WriteString(c, "GET /_ping HTTP/1.1\r\nHost: docker\r\n\r\n")
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	out, _ := io.ReadAll(c)
	if !strings.Contains(string(out), "HTTP/1.1 502 Bad Gateway") || !strings.Contains(string(out), "ssh is down") {
		t.Fatalf("opener error response = %q", out)
	}
}

func TestControlEndpoints(t *testing.T) {
	var shutdownCalls atomic.Int32
	var env *testEnv
	env = startProxy(t, func(c net.Conn) {
		t.Error("remote must not be dialed for control requests")
	}, func(p *Proxy) {
		p.SSHStatus = func() sshx.Status { return sshx.Status{Connected: true, Since: "2026-12-28T10:00:01Z", Reconnects: 2} }
		p.OnShutdown = func() {
			shutdownCalls.Add(1)
			env.cancel()
		}
	})

	// GET /_dockhop/status is answered locally.
	c := env.dial()
	io.WriteString(c, "GET /_dockhop/status HTTP/1.1\r\nHost: dockhop\r\n\r\n")
	resp, err := readHTTPResponseRaw(bufio.NewReader(c))
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if resp.code != 200 {
		t.Fatalf("status code = %d", resp.code)
	}
	var st map[string]any
	if err := json.Unmarshal(resp.body, &st); err != nil {
		t.Fatalf("status JSON: %v (%q)", err, resp.body)
	}
	for _, k := range []string{"version", "pid", "endpoint", "host", "started_at", "ssh", "conns", "log_file"} {
		if _, ok := st[k]; !ok {
			t.Errorf("status missing key %q", k)
		}
	}
	sshObj, _ := st["ssh"].(map[string]any)
	if sshObj["connected"] != true || sshObj["reconnects"] != float64(2) {
		t.Errorf("ssh section = %v", sshObj)
	}
	conns, _ := st["conns"].(map[string]any)
	if conns["max"] != float64(8) {
		t.Errorf("conns section = %v", conns)
	}
	if env.opener.Calls() != 0 {
		t.Errorf("opener called %d times for control request", env.opener.Calls())
	}
	c.Close()

	// Wrong method → 405.
	c2 := env.dial()
	io.WriteString(c2, "DELETE /_dockhop/status HTTP/1.1\r\nHost: dockhop\r\n\r\n")
	r2, err := readHTTPResponseRaw(bufio.NewReader(c2))
	if err != nil {
		t.Fatalf("405: %v", err)
	}
	if r2.code != 405 {
		t.Errorf("DELETE status code = %d, want 405", r2.code)
	}
	c2.Close()

	// Unknown control path → 404.
	c3 := env.dial()
	io.WriteString(c3, "GET /_dockhop/other HTTP/1.1\r\nHost: dockhop\r\n\r\n")
	r3, err := readHTTPResponseRaw(bufio.NewReader(c3))
	if err != nil {
		t.Fatalf("404: %v", err)
	}
	if r3.code != 404 {
		t.Errorf("unknown control code = %d, want 404", r3.code)
	}
	c3.Close()

	// POST /_dockhop/shutdown → 202 then OnShutdown.
	if err := RequestShutdown(env.endpoint, 2*time.Second); err != nil {
		t.Fatalf("RequestShutdown: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for shutdownCalls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if shutdownCalls.Load() != 1 {
		t.Fatalf("OnShutdown calls = %d, want 1", shutdownCalls.Load())
	}
	if env.opener.Calls() != 0 {
		t.Errorf("opener called %d times for control requests", env.opener.Calls())
	}
	// Serve must return promptly after cancellation.
	select {
	case <-env.done:
		if env.err != nil {
			t.Errorf("Serve returned %v", env.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after shutdown")
	}
}

func TestFetchAndShutdownHelpersAgainstProxy(t *testing.T) {
	var env *testEnv
	env = startProxy(t, func(c net.Conn) {
		t.Error("remote must not be dialed for control requests")
	}, func(p *Proxy) {
		p.OnShutdown = func() { env.cancel() }
	})
	st, err := FetchStatus(env.endpoint, 2*time.Second)
	if err != nil {
		t.Fatalf("FetchStatus: %v", err)
	}
	if st.Version != "0.1.0-test" || st.PID != 1234 || st.Host != "vps" || st.Endpoint != env.endpoint {
		t.Errorf("status = %+v", st)
	}
	if err := RequestShutdown(env.endpoint, 2*time.Second); err != nil {
		t.Fatalf("RequestShutdown: %v", err)
	}
	<-env.done
	// After shutdown the socket must no longer answer.
	if _, err := FetchStatus(env.endpoint, 300*time.Millisecond); err == nil {
		t.Error("status still answers after shutdown")
	}
}

func TestConnCapWaitsThenCloses(t *testing.T) {
	release := make(chan struct{})
	opened := make(chan struct{}, 8)
	var env *testEnv
	env = startProxy(t, func(c net.Conn) {
		opened <- struct{}{}
		<-release
	}, func(p *Proxy) {
		p.MaxConns = 2
		p.SlotsWait = 250 * time.Millisecond
	})
	defer close(release)

	// Occupy both slots with connections that send a request and stay open.
	held := make([]net.Conn, 2)
	for i := range held {
		c := env.dial()
		io.WriteString(c, "GET /_ping HTTP/1.1\r\nHost: docker\r\n\r\n")
		held[i] = c
	}
	for i := 0; i < 2; i++ {
		select {
		case <-opened:
		case <-time.After(3 * time.Second):
			t.Fatalf("data conn %d did not reach remote", i)
		}
	}
	callsBefore := env.opener.Calls()

	// The third connection waits SlotsWait, then gets closed without the
	// opener being called again.
	c3 := env.dial()
	start := time.Now()
	io.WriteString(c3, "GET /_ping HTTP/1.1\r\nHost: docker\r\n\r\n")
	c3.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 16)
	_, err := c3.Read(buf)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("3rd conn got data %q, want close", buf)
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("3rd conn was not closed within SlotsWait: %v", err)
	}
	if elapsed < 200*time.Millisecond {
		t.Errorf("3rd conn closed after %v, should have waited for a slot", elapsed)
	}
	if env.opener.Calls() != callsBefore {
		t.Errorf("opener called %d times, want %d", env.opener.Calls(), callsBefore)
	}
	for _, c := range held {
		c.Close()
	}
}

func TestCtxCancelClosesListenerAndActiveConns(t *testing.T) {
	env := startProxy(t, func(c net.Conn) {
		// Remote stays silent until the local conn is cut.
		io.Copy(io.Discard, c)
	}, func(p *Proxy) { p.DrainTimeout = 100 * time.Millisecond })

	c := env.dial()
	io.WriteString(c, "GET /_ping HTTP/1.1\r\nHost: docker\r\n\r\n")
	time.Sleep(100 * time.Millisecond) // let the conn reach the remote

	env.cancel()
	select {
	case <-env.done:
		if env.err != nil {
			t.Errorf("Serve returned %v", env.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after ctx cancel")
	}

	c.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := io.ReadAll(c); err != nil {
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			t.Error("active conn was not closed on shutdown")
		}
	}
	if _, err := Dial(context.Background(), env.endpoint); err == nil {
		t.Error("listener still accepts after shutdown")
	}
}

func TestListenBusyAndStale(t *testing.T) {
	// A live endpoint must not be stolen.
	dir := shortTempDir(t)
	ep := Endpoint{Proto: "unix", Addr: filepath.Join(dir, "d.sock")}
	ep.URL = "unix://" + filepath.ToSlash(ep.Addr)
	ln, err := Listen(ep)
	if err != nil {
		t.Fatalf("first Listen: %v", err)
	}
	if _, err := Listen(ep); err == nil || !strings.Contains(err.Error(), "endpoint busy") {
		t.Fatalf("second Listen err = %v, want endpoint busy", err)
	}
	ln.Close()

	// A stale socket file (left behind after the listener is closed without
	// unlink) is replaced after a failed dial.
	ln2, err := Listen(ep)
	if err != nil {
		t.Fatalf("Listen after close: %v", err)
	}
	ln2.Close()
}

// --- minimal raw HTTP helpers (net/http client is not used for proxying) ---

type rawResponse struct {
	code   int
	header map[string]string
	body   []byte
}

func readHTTPResponseRaw(br *bufio.Reader) (*rawResponse, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	parts := strings.SplitN(strings.TrimRight(line, "\r\n"), " ", 3)
	if len(parts) < 2 {
		return nil, fmt.Errorf("bad status line %q", line)
	}
	var code int
	if _, err := fmt.Sscanf(parts[1], "%d", &code); err != nil {
		return nil, err
	}
	hdr := map[string]string{}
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
		hdr[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	// With Content-Length, stop after the body: do not wait for EOF, which
	// would depend on a half-close FIN arriving (Windows AF_UNIX occasionally
	// loses it).
	if cl := hdr["content-length"]; cl != "" {
		n, cerr := strconv.Atoi(cl)
		if cerr != nil || n < 0 {
			return nil, fmt.Errorf("bad Content-Length %q", cl)
		}
		body := make([]byte, n)
		if _, err := io.ReadFull(br, body); err != nil {
			return nil, err
		}
		return &rawResponse{code: code, header: hdr, body: body}, nil
	}
	body, err := io.ReadAll(br)
	if err != nil {
		return nil, err
	}
	return &rawResponse{code: code, header: hdr, body: body}, nil
}

// httpRequest is the subset of a parsed request the fake remote needs.
type httpRequest struct {
	Method string
	URL    *urlLike
	Body   io.Reader
}

type urlLike struct{ Path string }

func readHTTPRequest(br *bufio.Reader) (*httpRequest, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	parts := strings.SplitN(strings.TrimRight(line, "\r\n"), " ", 3)
	if len(parts) < 2 {
		return nil, fmt.Errorf("bad request line %q", line)
	}
	req := &httpRequest{Method: parts[0], URL: &urlLike{Path: parts[1]}}
	contentLength := 0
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
		if strings.EqualFold(strings.TrimSpace(k), "content-length") {
			fmt.Sscanf(strings.TrimSpace(v), "%d", &contentLength)
		}
	}
	if contentLength > 0 {
		req.Body = io.LimitReader(br, int64(contentLength))
	} else {
		req.Body = strings.NewReader("")
	}
	return req, nil
}

type httpResponse struct {
	StatusCode int
	Body       io.Reader
}

func readHTTPResponse(br *bufio.Reader) (*httpResponse, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	parts := strings.SplitN(strings.TrimRight(line, "\r\n"), " ", 3)
	if len(parts) < 2 {
		return nil, fmt.Errorf("bad status line %q", line)
	}
	var code int
	if _, err := fmt.Sscanf(parts[1], "%d", &code); err != nil {
		return nil, err
	}
	hdr := map[string]string{}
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
		hdr[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	var body io.Reader
	switch {
	case strings.Contains(strings.ToLower(hdr["transfer-encoding"]), "chunked"):
		body = &chunkedReader{br: br}
	case hdr["content-length"] != "":
		var n int
		fmt.Sscanf(hdr["content-length"], "%d", &n)
		body = io.LimitReader(br, int64(n))
	default:
		body = br
	}
	return &httpResponse{StatusCode: code, Body: body}, nil
}

// chunkedReader decodes an HTTP/1.1 chunked body from br.
type chunkedReader struct {
	br   *bufio.Reader
	rem  int
	done bool
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	if c.done {
		return 0, io.EOF
	}
	for c.rem == 0 {
		line, err := c.br.ReadString('\n')
		if err != nil {
			return 0, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(line, "%x", &n); err != nil {
			return 0, fmt.Errorf("bad chunk size %q", line)
		}
		if n == 0 {
			c.done = true
			return 0, io.EOF
		}
		c.rem = n
	}
	if len(p) > c.rem {
		p = p[:c.rem]
	}
	n, err := c.br.Read(p)
	c.rem -= n
	if c.rem == 0 {
		// Consume CRLF after chunk data.
		if _, err2 := c.br.ReadString('\n'); err2 != nil && err == nil {
			err = err2
		}
	}
	return n, err
}
