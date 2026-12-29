package proxy

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// isEOF reports whether err is a plain end-of-stream from a closed peer.
func isEOF(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed)
}

// TestBurstAtConnCapNeverExceedsMax: a burst of 4x MaxConns simultaneous
// clients must never produce more than MaxConns concurrent SSH streams (no
// admission without a slot, no overshoot), the excess connections must be
// closed after SlotsWait, control requests must still be answered while every
// slot is held, and the cap must be released again afterwards.
func TestBurstAtConnCapNeverExceedsMax(t *testing.T) {
	const maxConns = 3
	const clients = 12
	release := make(chan struct{})
	var releaseOnce sync.Once
	openGate := func() { releaseOnce.Do(func() { close(release) }) }
	defer openGate()

	var inFlight, peak atomic.Int32
	opened := make(chan struct{}, clients)
	env := startProxy(t, func(c net.Conn) {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		opened <- struct{}{}
		<-release
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
		inFlight.Add(-1)
	}, func(p *Proxy) {
		p.MaxConns = maxConns
		p.SlotsWait = 250 * time.Millisecond
	})

	wrote := make(chan struct{}, clients)
	results := make(chan string, clients)
	var wg sync.WaitGroup
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := env.dial()
			defer c.Close()
			if _, err := io.WriteString(c, "GET /_ping HTTP/1.1\r\nHost: docker\r\n\r\n"); err != nil {
				wrote <- struct{}{}
				results <- "write:" + err.Error()
				return
			}
			wrote <- struct{}{}
			c.SetReadDeadline(time.Now().Add(5 * time.Second))
			// Parse the response by Content-Length instead of reading until
			// EOF: an admitted stream's EOF depends on a half-close FIN, which
			// Windows AF_UNIX occasionally drops (the response still arrives).
			resp, rerr := readHTTPResponseRaw(bufio.NewReader(c))
			if rerr != nil {
				if isEOF(rerr) {
					results <- "closed"
					return
				}
				results <- "err:" + rerr.Error()
				return
			}
			if resp.code != 200 || string(resp.body) != "ok" {
				results <- "bad:" + fmt.Sprintf("%d %q", resp.code, resp.body)
				return
			}
			results <- "ok"
		}()
	}
	for i := 0; i < clients; i++ {
		<-wrote
	}
	for i := 0; i < maxConns; i++ {
		select {
		case <-opened:
		case <-time.After(3 * time.Second):
			t.Fatalf("only %d of %d allowed streams reached the remote", i, maxConns)
		}
	}
	// Wait past SlotsWait so every excess connection has been refused.
	time.Sleep(600 * time.Millisecond)
	if got := env.opener.Calls(); got != maxConns {
		t.Errorf("opener calls while slots held = %d, want %d", got, maxConns)
	}
	if p := peak.Load(); p != maxConns {
		t.Errorf("peak concurrent streams = %d, want %d", p, maxConns)
	}

	// Control requests bypass the data cap while every slot is held.
	ctl := env.dial()
	io.WriteString(ctl, "GET /_dockhop/status HTTP/1.1\r\nHost: dockhop\r\n\r\n")
	ctl.SetReadDeadline(time.Now().Add(2 * time.Second))
	resp, err := readHTTPResponseRaw(bufio.NewReader(ctl))
	ctl.Close()
	if err != nil || resp.code != 200 {
		t.Errorf("control while cap held: %+v err=%v", resp, err)
	}

	openGate()
	wg.Wait()
	close(results)
	counts := map[string]int{}
	for r := range results {
		if strings.HasPrefix(r, "bad:") || strings.HasPrefix(r, "err:") || strings.HasPrefix(r, "write:") {
			t.Errorf("client result %q", r)
			continue
		}
		counts[r]++
	}
	if counts["ok"] != maxConns || counts["closed"] != clients-maxConns {
		t.Errorf("results = %v, want %d ok and %d closed", counts, maxConns, clients-maxConns)
	}
	if inFlight.Load() != 0 {
		t.Errorf("remote streams still in flight = %d", inFlight.Load())
	}
	// The proxy decrements Active in the handler's defer, which can run just
	// after the last client has read its response: wait briefly for it.
	deadline := time.Now().Add(2 * time.Second)
	for {
		got := env.proxy.Status().Conns.Active
		if got == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("active conns after burst = %d, want 0", got)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestHalfCloseRemoteFirstKeepsUploadOpen: when the remote side half-closes
// its write side, the client must see EOF while its own upload direction keeps
// working until it half-closes too.
func TestHalfCloseRemoteFirstKeepsUploadOpen(t *testing.T) {
	// Windows AF_UNIX occasionally drops a half-close FIN (reproduced without
	// dockhop code: ~2/1600 connections), which stalls this scenario. Retry up
	// to 3 times; the assertions are unchanged.
	for attempt := 1; attempt <= 3; attempt++ {
		if halfCloseRemoteFirstOnce(t) {
			return
		}
		t.Logf("attempt %d: half-close did not complete; retrying (known Windows AF_UNIX FIN loss)", attempt)
	}
	t.Fatal("remote-first half-close failed on 3 attempts")
}

func halfCloseRemoteFirstOnce(t *testing.T) bool {
	t.Helper()
	remote := make(chan string, 1)
	env := startProxy(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		line, err := br.ReadString('\n')
		if err != nil {
			remote <- "read-line-err: " + err.Error()
			return
		}
		io.WriteString(c, "part1")
		if err := c.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
			remote <- "closewrite-err: " + err.Error()
			return
		}
		rest, _ := io.ReadAll(br) // client keeps sending after seeing our EOF
		remote <- line + "|" + string(rest)
	}, nil)

	c := env.dial()
	io.WriteString(c, "GET /_ping HTTP/1.1\r\nHost: docker\r\n\r\n")
	c.SetReadDeadline(time.Now().Add(4 * time.Second))
	got, err := io.ReadAll(c) // "part1" followed by EOF from the remote half-close
	if string(got) != "part1" {
		t.Logf("client read = %q (err=%v), want %q", got, err, "part1")
		return false
	}
	// The remote has closed its write side; the upload direction is still open.
	if _, err := io.WriteString(c, "part2"); err != nil {
		t.Logf("write after remote EOF: %v", err)
		return false
	}
	if err := c.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Logf("local CloseWrite: %v", err)
		return false
	}
	select {
	case s := <-remote:
		want := "GET /_ping HTTP/1.1\r\n|Host: docker\r\n\r\npart2"
		if s != want {
			t.Logf("remote saw %q, want %q", s, want)
			return false
		}
		return true
	case <-time.After(4 * time.Second):
		t.Logf("remote never saw the client's data/EOF after its own half-close")
		return false
	}
}

// TestRequestLineLimitBoundaryAndTrickle pins the 8 KB request-line limit at
// its exact boundary (a line of exactly 8192 bytes parses normally, 8193 bytes
// is treated as an unparsed/opaque line) and checks that a control request
// line split across writes is still recognized.
func TestRequestLineLimitBoundaryAndTrickle(t *testing.T) {
	remoteGot := make(chan int, 4)
	env := startProxy(t, func(c net.Conn) {
		br := bufio.NewReader(c)
		line, _ := br.ReadString('\n')
		remoteGot <- len(line)
		io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
	}, nil)

	mk := func(total int) string {
		const suffix = " HTTP/1.1\r\n"
		pad := total - len("GET /") - len(suffix)
		return "GET /" + strings.Repeat("a", pad) + suffix
	}
	for _, total := range []int{8192, 8193} {
		line := mk(total)
		if len(line) != total {
			t.Fatalf("built line of %d bytes, want %d", len(line), total)
		}
		c := env.dial()
		io.WriteString(c, line+"Host: docker\r\n\r\n")
		c.SetReadDeadline(time.Now().Add(3 * time.Second))
		out, _ := io.ReadAll(c)
		if !strings.Contains(string(out), "200 OK") {
			t.Errorf("%d-byte request line: response = %q, want remote 200", total, out)
		}
		select {
		case n := <-remoteGot:
			if n != total {
				t.Errorf("remote received %d-byte line, want %d", n, total)
			}
		case <-time.After(3 * time.Second):
			t.Errorf("%d-byte request line was not forwarded", total)
		}
	}

	// Control request line trickled in two writes is still answered locally.
	c := env.dial()
	io.WriteString(c, "GET /_dockhop/sta")
	time.Sleep(60 * time.Millisecond)
	io.WriteString(c, "tus HTTP/1.1\r\nHost: dockhop\r\n\r\n")
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	resp, err := readHTTPResponseRaw(bufio.NewReader(c))
	c.Close()
	if err != nil || resp.code != 200 {
		t.Errorf("trickled control request: %+v err=%v", resp, err)
	}
}
