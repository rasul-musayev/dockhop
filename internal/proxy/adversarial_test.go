package proxy

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestControlReservationOnlyPathPrefix pins which request lines are treated as
// control requests and which are forwarded to the remote daemon as plain data.
func TestControlReservationOnlyPathPrefix(t *testing.T) {
	// remote echoes the first request line it receives back to the client.
	remoteGot := make(chan string, 4)
	var env *testEnv
	env = startProxy(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		line, _ := br.ReadString('\n')
		remoteGot <- line
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	}, func(p *Proxy) {
		p.OnShutdown = func() { env.cancel() }
	})

	forwarded := []string{
		"GET /_dockerhop/status HTTP/1.1\r\nHost: docker\r\n\r\n",
		"GET /v1.41/_dockhop/status HTTP/1.1\r\nHost: docker\r\n\r\n",
		"GET //_dockhop/status HTTP/1.1\r\nHost: docker\r\n\r\n",
		// Absolute-form target: the parser only reserves the origin-form
		// prefix, so this is forwarded as data and never triggers control.
		"GET http://x/_dockhop/status HTTP/1.1\r\nHost: docker\r\n\r\n",
	}
	for _, req := range forwarded {
		c := env.dial()
		io.WriteString(c, req)
		c.SetReadDeadline(time.Now().Add(3 * time.Second))
		resp, rerr := readHTTPResponseRaw(bufio.NewReader(c))
		if rerr != nil || resp.code != 200 {
			t.Errorf("request %q: response = %+v err=%v, want forwarded 200", req, resp, rerr)
		}
		select {
		case got := <-remoteGot:
			if got != strings.SplitN(req, "\r\n", 2)[0]+"\r\n" {
				t.Errorf("remote request line = %q for %q", got, req)
			}
		case <-time.After(2 * time.Second):
			t.Errorf("request %q was not forwarded to remote", req)
		}
	}

	// Local control answers: exact status, query string is not the documented
	// path (404), and the opener is never used for any /_dockhop/ request.
	local := []struct {
		req  string
		code int
	}{
		{"GET /_dockhop/status HTTP/1.1\r\nHost: dockhop\r\n\r\n", 200},
		{"GET /_dockhop/status?x=1 HTTP/1.1\r\nHost: dockhop\r\n\r\n", 404},
		{"GET /_dockhop/ HTTP/1.1\r\nHost: dockhop\r\n\r\n", 404},
		{"PUT /_dockhop/shutdown HTTP/1.1\r\nHost: dockhop\r\n\r\n", 405},
	}
	callsBefore := env.opener.Calls()
	for _, tc := range local {
		c := env.dial()
		io.WriteString(c, tc.req)
		resp, err := readHTTPResponseRaw(bufio.NewReader(c))
		if err != nil {
			t.Fatalf("request %q: %v", tc.req, err)
		}
		if resp.code != tc.code {
			t.Errorf("request %q: code = %d, want %d", tc.req, resp.code, tc.code)
		}
		c.Close()
	}
	if env.opener.Calls() != callsBefore {
		t.Errorf("opener called %d times for control requests", env.opener.Calls()-callsBefore)
	}
}

// TestOversizedRequestLineHandled checks the 8 KB request-line cap: a line
// longer than the cap is not parsed as a control request (even when its prefix
// is /_dockhop/) and is forwarded to the remote as opaque data, byte-exact.
// The control mux is never reachable through such a line.
func TestOversizedRequestLineHandled(t *testing.T) {
	remoteGot := make(chan int, 2)
	env := startProxy(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		line, _ := br.ReadString('\n')
		remoteGot <- len(line)
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	}, nil)

	lines := []string{
		"GET /_dockhop/status?" + strings.Repeat("a", 9000) + " HTTP/1.1\r\n",
		"GET /v1.41/_ping?" + strings.Repeat("b", 9000) + " HTTP/1.1\r\n",
	}
	for _, line := range lines {
		c := env.dial()
		io.WriteString(c, line+"Host: docker\r\n\r\n")
		c.SetReadDeadline(time.Now().Add(3 * time.Second))
		resp, rerr := readHTTPResponseRaw(bufio.NewReader(c))
		if rerr != nil || resp.code != 200 {
			t.Errorf("oversized line response = %+v err=%v, want remote 200 (not a local control answer)", resp, rerr)
		}
		select {
		case n := <-remoteGot:
			if n != len(line) {
				t.Errorf("remote received %d bytes of request line, want %d", n, len(line))
			}
		case <-time.After(2 * time.Second):
			t.Errorf("oversized line was not forwarded")
		}
	}
}

// TestEmptyMalformedAndEarlyCloseConnections: a client that connects and
// closes without data, or half-closes before sending a line, must never reach
// the opener; a malformed request line is forwarded as opaque data (the proxy
// is a byte pump, not an HTTP server).
//
// The remote side stops reading after a short idle period instead of waiting
// for EOF: on Windows AF_UNIX a client's CloseWrite (FIN) is occasionally lost
// by the OS (reproduced with a stdlib-only probe: 2/1600 connections), which
// would otherwise hang the handler and flake the test.
func TestEmptyMalformedAndEarlyCloseConnections(t *testing.T) {
	remoteGot := make(chan string, 4)
	env := startProxy(t, func(c net.Conn) {
		c.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
		b, _ := io.ReadAll(c)
		remoteGot <- string(b)
		io.WriteString(c, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n")
	}, nil)

	// connect + close
	c := env.dial()
	c.Close()
	// connect + immediate write-side close
	c2 := env.dial()
	c2.(interface{ CloseWrite() error }).CloseWrite()
	c2.Close()
	time.Sleep(100 * time.Millisecond)
	if env.opener.Calls() != 0 {
		t.Fatalf("opener called %d times for empty connections, want 0", env.opener.Calls())
	}

	// malformed request line without HTTP version: forwarded verbatim.
	c3 := env.dial()
	io.WriteString(c3, "GARBAGE-LINE\r\n\r\n")
	c3.(interface{ CloseWrite() error }).CloseWrite()
	c3.SetReadDeadline(time.Now().Add(4 * time.Second))
	resp, rerr := readHTTPResponseRaw(bufio.NewReader(c3))
	if rerr != nil || resp.code != 400 {
		t.Errorf("malformed forward response = %+v err=%v, want 400 from remote", resp, rerr)
	}
	select {
	case got := <-remoteGot:
		if got != "GARBAGE-LINE\r\n\r\n" {
			t.Errorf("remote got %q", got)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("malformed request was not forwarded")
	}

	// partial line followed by a write-side close: the partial bytes reach the
	// remote without the proxy hanging.
	c4 := env.dial()
	io.WriteString(c4, "GET /_ping")
	c4.(interface{ CloseWrite() error }).CloseWrite()
	select {
	case got := <-remoteGot:
		if got != "GET /_ping" {
			t.Errorf("remote got %q, want partial line", got)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("partial line + CloseWrite was not flushed to remote")
	}
	c4.Close()
}

// TestSlowConsumerDoesNotBlockShutdown: a client that requests data and never
// reads must not keep Serve from returning after cancellation.
func TestSlowConsumerDoesNotBlockShutdown(t *testing.T) {
	remoteDone := make(chan struct{})
	started := make(chan struct{}, 1)
	env := startProxy(t, func(c net.Conn) {
		started <- struct{}{}
		chunk := bytes.Repeat([]byte("x"), 64*1024)
		for {
			if _, err := c.Write(chunk); err != nil {
				close(remoteDone)
				return
			}
		}
	}, func(p *Proxy) { p.DrainTimeout = 150 * time.Millisecond })

	c := env.dial()
	io.WriteString(c, "GET /_ping HTTP/1.1\r\nHost: docker\r\n\r\n")
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("remote never started flooding")
	}
	// Let the local socket buffer fill so the pump blocks on the client.
	time.Sleep(150 * time.Millisecond)

	env.cancel()
	select {
	case <-env.done:
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return while a slow consumer was attached")
	}
	select {
	case <-remoteDone:
	case <-time.After(3 * time.Second):
		t.Error("remote side was not released after shutdown")
	}
	c.Close()
}

// TestNoGoroutineLeakAfterShutdown exercises control, data and idle
// connections and checks the proxy's goroutines are gone after Serve returns.
func TestNoGoroutineLeakAfterShutdown(t *testing.T) {
	base := runtime.NumGoroutine()
	var env *testEnv
	env = startProxy(t, func(c net.Conn) {
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	}, func(p *Proxy) {
		p.OnShutdown = func() { env.cancel() }
		p.DrainTimeout = 150 * time.Millisecond
	})

	for i := 0; i < 6; i++ {
		c := env.dial()
		io.WriteString(c, "GET /_ping HTTP/1.1\r\nHost: docker\r\n\r\n")
	}
	for i := 0; i < 3; i++ {
		c := env.dial()
		io.WriteString(c, "GET /_dockhop/status HTTP/1.1\r\nHost: dockhop\r\n\r\n")
		readHTTPResponseRaw(bufio.NewReader(c))
	}
	idle := env.dial() // never sends anything
	_ = idle
	time.Sleep(150 * time.Millisecond)

	env.cancel()
	select {
	case <-env.done:
	case <-time.After(4 * time.Second):
		t.Fatal("Serve did not return")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		n := runtime.NumGoroutine()
		if n <= base+2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutines after shutdown = %d, baseline %d", n, base)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestDefaultSlotsWaitIsTwoSeconds checks the contract default: an excess
// connection waits about 2s for a slot, then is closed.
func TestDefaultSlotsWaitIsTwoSeconds(t *testing.T) {
	release := make(chan struct{})
	opened := make(chan struct{}, 2)
	env := startProxy(t, func(c net.Conn) {
		opened <- struct{}{}
		<-release
	}, func(p *Proxy) {
		p.MaxConns = 1
		p.SlotsWait = 0 // exercise the default
	})
	defer close(release)

	held := env.dial()
	io.WriteString(held, "GET /_ping HTTP/1.1\r\nHost: docker\r\n\r\n")
	select {
	case <-opened:
	case <-time.After(3 * time.Second):
		t.Fatal("first conn never reached remote")
	}

	c := env.dial()
	start := time.Now()
	io.WriteString(c, "GET /_ping HTTP/1.1\r\nHost: docker\r\n\r\n")
	c.SetReadDeadline(time.Now().Add(6 * time.Second))
	buf := make([]byte, 16)
	_, err := c.Read(buf)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("excess conn got data %q, want close", buf)
	}
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("excess conn was not closed")
	}
	if elapsed < 1800*time.Millisecond || elapsed > 4*time.Second {
		t.Errorf("excess conn closed after %v, want ~2s default SlotsWait", elapsed)
	}
	held.Close()
}
