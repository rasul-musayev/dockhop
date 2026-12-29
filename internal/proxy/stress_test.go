package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rasul-musayev/dockhop/internal/sshx"
	"github.com/rasul-musayev/dockhop/internal/sshx/sshtest"
)

// Stress tests: load the whole path (local endpoint -> proxy pump -> real SSH
// channels -> in-process mock Docker API) without any external host. They
// prove behaviour under load (byte-exact results, connection cap, goroutine
// hygiene, half-close) and log timings for the QA report. They are not
// performance assertions: wall-clock numbers on a shared VM are noisy.

var stressSeq atomic.Int64

// startProxyOverSSHT starts a proxy whose Opener is a real sshx.Client
// connected to the in-process sshtest SSH server: every proxied connection
// opens one SSH session channel on a single TCP transport, exactly like
// production. The local endpoint is a named pipe on Windows (unique per test)
// and a unix socket in a short temp dir elsewhere.
func startProxyOverSSHT(tb testing.TB, tweak func(*Proxy)) (*testEnv, *sshtest.Server) {
	tb.Helper()
	srv := sshtest.Start(tb)
	dir := tb.TempDir()
	keyPath := filepath.Join(dir, "id_test")
	if err := os.WriteFile(keyPath, srv.ClientKeyPEM(), 0o600); err != nil {
		tb.Fatalf("write client key: %v", err)
	}
	kh := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(kh, []byte(srv.KnownHostsLine()+"\n"), 0o600); err != nil {
		tb.Fatalf("write known_hosts: %v", err)
	}
	client := sshx.New(sshx.Config{
		Host:           "stress",
		Hostname:       srv.Host,
		Port:           srv.Port,
		User:           "test",
		IdentityFiles:  []string{keyPath},
		KnownHosts:     kh,
		Keepalive:      15 * time.Second,
		ConnectTimeout: 5 * time.Second,
		RemoteCommand:  sshtest.DialStdioCommand,
		AgentSock:      filepath.Join(dir, "no-agent.sock"),
	}, nil)
	cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
	err := client.Connect(cctx)
	ccancel()
	if err != nil {
		tb.Fatalf("ssh connect to sshtest: %v", err)
	}
	tb.Cleanup(func() { client.Close() })

	var ep Endpoint
	if runtime.GOOS == "windows" {
		name := fmt.Sprintf("dockhop-stress-%d-%d", os.Getpid(), stressSeq.Add(1))
		ep = Endpoint{Proto: "npipe", Addr: "//./pipe/" + name, URL: "npipe:////./pipe/" + name}
	} else {
		short, err := os.MkdirTemp("", "dh")
		if err != nil {
			tb.Fatalf("temp dir: %v", err)
		}
		tb.Cleanup(func() { os.RemoveAll(short) })
		ep = Endpoint{Proto: "unix", Addr: filepath.Join(short, "s.sock")}
		ep.URL = "unix://" + ep.Addr
	}
	ln, err := Listen(ep)
	if err != nil {
		tb.Fatalf("listen %s: %v", ep.URL, err)
	}

	p := &Proxy{
		Opener:       client,
		MaxConns:     256,
		Version:      "0.1.0-stress",
		PID:          os.Getpid(),
		Endpoint:     ep.URL,
		Host:         "stress",
		StartedAt:    time.Now(),
		SlotsWait:    2 * time.Second,
		DrainTimeout: time.Second,
	}
	if tweak != nil {
		tweak(p)
	}

	sctx, scancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	env := &testEnv{t: tb, endpoint: ep.URL, proxy: p, cancel: scancel, done: done}
	go func() {
		env.err = p.Serve(sctx, ln)
		close(done)
	}()
	tb.Cleanup(func() {
		scancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})

	// Wait until the endpoint accepts connections. The readiness dial sends
	// no request bytes, so it never opens an SSH stream.
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, derr := Dial(sctx, ep.URL)
		if derr == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			tb.Fatalf("endpoint never became ready: %v", derr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Let the empty readiness connection drain (no slot, no stream).
	for i := 0; i < 200 && p.Status().Conns.Total > 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	return env, srv
}

// waitFor polls cond until it is true or the timeout elapses.
func waitFor(tb testing.TB, timeout time.Duration, what string, cond func() bool) {
	tb.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			tb.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// pingOnce performs one full Docker-style request through the endpoint:
// dial, GET /_ping, read the response by Content-Length, close.
func pingOnce(endpoint string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c, err := Dial(ctx, endpoint)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(timeout))
	if _, err := io.WriteString(c, "GET /_ping HTTP/1.1\r\nHost: docker\r\nConnection: close\r\n\r\n"); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	resp, err := readHTTPResponseRaw(bufio.NewReader(c))
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	if resp.code != 200 || string(resp.body) != "OK" {
		return fmt.Errorf("response %d %q, want 200 %q", resp.code, resp.body, "OK")
	}
	return nil
}

// TestStressSequentialRequestsOverRealSSH: 200 sequential requests must all
// succeed byte-exact, each on its own SSH channel, all on ONE TCP transport.
func TestStressSequentialRequestsOverRealSSH(t *testing.T) {
	const n = 200
	env, srv := startProxyOverSSHT(t, func(p *Proxy) { p.MaxConns = 8 })
	acceptsBefore := srv.TransportAccepts()

	start := time.Now()
	for i := 0; i < n; i++ {
		if err := pingOnce(env.endpoint, 5*time.Second); err != nil {
			t.Fatalf("request %d/%d: %v", i+1, n, err)
		}
	}
	elapsed := time.Since(start)

	if got := srv.SessionOpens(); got != n {
		t.Errorf("ssh session opens = %d, want %d (one exec channel per proxied connection)", got, n)
	}
	if got := srv.TransportAccepts(); got != acceptsBefore {
		t.Errorf("tcp accepts = %d during run, want %d (the transport must be reused)", got, acceptsBefore)
	}
	waitFor(t, 3*time.Second, "active conns back to 0", func() bool { return env.proxy.Status().Conns.Active == 0 })
	if st := env.proxy.Status(); st.Conns.Total != n {
		t.Errorf("conns.total = %d, want %d", st.Conns.Total, n)
	}
	t.Logf("%d sequential GET /_ping via proxy+SSH: total %.1f ms, %.2f ms/request, 1 TCP transport",
		n, float64(elapsed.Microseconds())/1000, float64(elapsed.Microseconds())/1000/n)
}

// TestStressConcurrentRequestsOverRealSSH: 64 concurrent requests (the
// default MaxConns) must all succeed, each on its own SSH channel, on one TCP
// transport.
func TestStressConcurrentRequestsOverRealSSH(t *testing.T) {
	const clients = 64
	env, srv := startProxyOverSSHT(t, func(p *Proxy) { p.MaxConns = clients })
	acceptsBefore := srv.TransportAccepts()

	errs := make(chan error, clients)
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := pingOnce(env.endpoint, 15*time.Second); err != nil {
				errs <- fmt.Errorf("client %d: %w", i, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	elapsed := time.Since(start)
	for err := range errs {
		t.Errorf("%v", err)
	}

	if got := srv.SessionOpens(); got != clients {
		t.Errorf("ssh session opens = %d, want %d", got, clients)
	}
	if got := srv.TransportAccepts(); got != acceptsBefore {
		t.Errorf("tcp accepts = %d during run, want %d (one transport for 64 concurrent streams)", got, acceptsBefore)
	}
	waitFor(t, 3*time.Second, "active conns back to 0", func() bool { return env.proxy.Status().Conns.Active == 0 })
	t.Logf("%d concurrent GET /_ping via proxy+SSH: wall %.1f ms, 1 TCP transport",
		clients, float64(elapsed.Microseconds())/1000)
}

// TestStressConnCapHoldsUnderRealSSH: with MaxConns slots held open by live
// connections, extra clients are closed after SlotsWait without ever opening
// an SSH stream; once the holders leave, the cap is released.
func TestStressConnCapHoldsUnderRealSSH(t *testing.T) {
	const maxConns = 8
	const extra = 16
	env, srv := startProxyOverSSHT(t, func(p *Proxy) {
		p.MaxConns = maxConns
		p.SlotsWait = 400 * time.Millisecond
	})

	// Hold every slot: a connection that sent its request and read the
	// response but stays open keeps its slot until it closes.
	holders := make([]net.Conn, 0, maxConns)
	defer func() {
		for _, c := range holders {
			c.Close()
		}
	}()
	for i := 0; i < maxConns; i++ {
		c, err := Dial(context.Background(), env.endpoint)
		if err != nil {
			t.Fatalf("holder %d dial: %v", i, err)
		}
		c.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.WriteString(c, "GET /_ping HTTP/1.1\r\nHost: docker\r\n\r\n"); err != nil {
			c.Close()
			t.Fatalf("holder %d write: %v", i, err)
		}
		resp, err := readHTTPResponseRaw(bufio.NewReader(c))
		if err != nil || resp.code != 200 || string(resp.body) != "OK" {
			c.Close()
			t.Fatalf("holder %d response: %+v err=%v", i, resp, err)
		}
		c.SetDeadline(time.Time{})
		holders = append(holders, c)
	}
	waitFor(t, 2*time.Second, "all holders active", func() bool {
		return env.proxy.Status().Conns.Active == maxConns
	})
	sessionsBefore := srv.SessionOpens()

	results := make(chan string, extra)
	var wg sync.WaitGroup
	for i := 0; i < extra; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			c, err := Dial(ctx, env.endpoint)
			if err != nil {
				results <- "dial: " + err.Error()
				return
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.WriteString(c, "GET /_ping HTTP/1.1\r\nHost: docker\r\n\r\n"); err != nil {
				results <- "write: " + err.Error()
				return
			}
			buf := make([]byte, 1)
			n, rerr := c.Read(buf)
			if n == 0 && rerr != nil {
				results <- "closed"
				return
			}
			results <- fmt.Sprintf("got %d bytes, err=%v", n, rerr)
		}()
	}
	wg.Wait()
	close(results)
	refused := 0
	for r := range results {
		if r != "closed" {
			t.Errorf("excess client result = %q, want closed without response", r)
			continue
		}
		refused++
	}
	if refused != extra {
		t.Errorf("refused clients = %d, want %d", refused, extra)
	}
	if got := srv.SessionOpens() - sessionsBefore; got != 0 {
		t.Errorf("ssh streams opened for refused clients = %d, want 0", got)
	}

	for _, c := range holders {
		c.Close()
	}
	holders = nil
	waitFor(t, 3*time.Second, "active conns back to 0", func() bool { return env.proxy.Status().Conns.Active == 0 })
	if err := pingOnce(env.endpoint, 5*time.Second); err != nil {
		t.Errorf("request after slots released: %v", err)
	}
}

// echoLarge sends payload as POST /_echo and reads the echo back
// concurrently (so neither direction can block the other), verifying the
// SHA-256 of what came back. It returns the wall time for the full trip.
func echoLarge(endpoint string, payload []byte, timeout time.Duration) (time.Duration, error) {
	wantHash := sha256.Sum256(payload)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c, err := Dial(ctx, endpoint)
	if err != nil {
		return 0, fmt.Errorf("dial: %w", err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(timeout))

	start := time.Now()
	writeDone := make(chan error, 1)
	go func() {
		// Connection: close is a test-double workaround, not a dockhop
		// requirement: sshtest's embedded net/http server over chanConn
		// truncates a keep-alive /_echo response at the first 32 KB chunk
		// (the raw bytes on the wire were verified complete in QA). The
		// proxy is a byte pump and does not parse HTTP.
		header := fmt.Sprintf("POST /_echo HTTP/1.1\r\nHost: docker\r\nConnection: close\r\nContent-Type: application/octet-stream\r\nContent-Length: %d\r\n\r\n", len(payload))
		if _, err := io.WriteString(c, header); err != nil {
			writeDone <- err
			return
		}
		rest := payload
		for len(rest) > 0 {
			n, werr := c.Write(rest)
			rest = rest[n:]
			if werr != nil {
				writeDone <- werr
				return
			}
		}
		writeDone <- nil
	}()

	resp, err := readHTTPResponse(bufio.NewReaderSize(c, 64*1024))
	if err != nil {
		return 0, fmt.Errorf("response header: %w", err)
	}
	if resp.StatusCode != 200 {
		return 0, fmt.Errorf("status %d, want 200", resp.StatusCode)
	}
	h := sha256.New()
	n, err := io.Copy(h, resp.Body)
	if err != nil {
		return 0, fmt.Errorf("echo body after %d bytes: %w", n, err)
	}
	if werr := <-writeDone; werr != nil {
		return 0, fmt.Errorf("write request: %w", werr)
	}
	elapsed := time.Since(start)
	if n != int64(len(payload)) {
		return elapsed, fmt.Errorf("echoed %d bytes, want %d", n, len(payload))
	}
	if !bytes.Equal(h.Sum(nil), wantHash[:]) {
		return elapsed, errors.New("echo payload sha256 mismatch")
	}
	return elapsed, nil
}

// TestStressLargePayloadOverRealSSH: 32 MB uploaded and 32 MB echoed back
// through the proxy and real SSH channels, verified by SHA-256. Logs the
// measured throughput; skipped with -short.
func TestStressLargePayloadOverRealSSH(t *testing.T) {
	if testing.Short() {
		t.Skip("32 MB echo test skipped in -short mode")
	}
	const size = 32 << 20
	pattern := []byte("dockhop-0123456789abcdef-0123456")
	payload := bytes.Repeat(pattern, (size+len(pattern)-1)/len(pattern))[:size]

	env, _ := startProxyOverSSHT(t, func(p *Proxy) { p.MaxConns = 8 })
	// Warm-up with a small body so code paths and buffers are hot.
	if _, err := echoLarge(env.endpoint, payload[:64<<10], 15*time.Second); err != nil {
		t.Fatalf("warm-up echo: %v", err)
	}
	elapsed, err := echoLarge(env.endpoint, payload, 60*time.Second)
	if err != nil {
		t.Fatalf("32 MB echo: %v", err)
	}
	if elapsed <= 0 {
		elapsed = time.Nanosecond
	}
	mbps := float64(2*size) / (1 << 20) / elapsed.Seconds()
	t.Logf("32 MB echo (32 MB up + 32 MB down) via proxy+SSH: %.1f ms, %.1f MB/s combined", float64(elapsed.Microseconds())/1000, mbps)
}

// TestStressHalfCloseUnderLoad: 16 concurrent hijacked echo streams each send
// 64 KB and half-close; each must get every byte back plus the trailer that
// the remote only writes after observing EOF, proving half-close survives
// under load.
func TestStressHalfCloseUnderLoad(t *testing.T) {
	const streams = 16
	const payloadSize = 64 << 10
	env, _ := startProxyOverSSHT(t, func(p *Proxy) { p.MaxConns = streams })

	payload := make([]byte, payloadSize)
	for i := range payload {
		payload[i] = byte(i*31 + 7)
	}

	errs := make(chan error, streams)
	var wg sync.WaitGroup
	for i := 0; i < streams; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := hijackedEchoOnce(env.endpoint, payload, 20*time.Second); err != nil {
				errs <- fmt.Errorf("stream %d: %w", i, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	waitFor(t, 3*time.Second, "active conns back to 0", func() bool { return env.proxy.Status().Conns.Active == 0 })
}

func hijackedEchoOnce(endpoint string, payload []byte, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c, err := Dial(ctx, endpoint)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(timeout))

	req := "POST /_upgrade HTTP/1.1\r\nHost: docker\r\nConnection: Upgrade\r\nUpgrade: echo\r\nContent-Length: 0\r\n\r\n"
	if _, err := io.WriteString(c, req); err != nil {
		return fmt.Errorf("write upgrade: %w", err)
	}
	br := bufio.NewReader(c)
	status, err := br.ReadString('\n')
	if err != nil {
		return fmt.Errorf("read status: %w", err)
	}
	if !strings.Contains(status, " 101 ") {
		return fmt.Errorf("status %q, want 101", strings.TrimSpace(status))
	}
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			return fmt.Errorf("read upgrade header: %w", err)
		}
		if strings.TrimRight(l, "\r\n") == "" {
			break
		}
	}

	// Read the echo concurrently with the write so a full socket buffer can
	// never block the upload.
	type readResult struct {
		data []byte
		err  error
	}
	readDone := make(chan readResult, 1)
	go func() {
		b, rerr := io.ReadAll(br)
		readDone <- readResult{b, rerr}
	}()
	if _, err := c.Write(payload); err != nil {
		return fmt.Errorf("write payload: %w", err)
	}
	cw, ok := c.(interface{ CloseWrite() error })
	if !ok {
		return errors.New("endpoint connection has no CloseWrite")
	}
	if err := cw.CloseWrite(); err != nil {
		return fmt.Errorf("CloseWrite: %w", err)
	}
	res := <-readDone
	if res.err != nil {
		return fmt.Errorf("read echo: %w", res.err)
	}
	trailer := "bye:" + strconv.Itoa(len(payload)) + "\n"
	want := make([]byte, 0, len(payload)+len(trailer))
	want = append(want, payload...)
	want = append(want, trailer...)
	if !bytes.Equal(res.data, want) {
		return fmt.Errorf("echo mismatch: got %d bytes, want %d (payload %d + trailer %q)", len(res.data), len(want), len(payload), trailer)
	}
	return nil
}

// TestStressNoGoroutineGrowthAfterLoad: after 100 sequential plus 32
// concurrent requests (and a settle period) the process must be back to its
// pre-load goroutine count.
func TestStressNoGoroutineGrowthAfterLoad(t *testing.T) {
	env, _ := startProxyOverSSHT(t, func(p *Proxy) { p.MaxConns = 64 })
	// Warm up so lazily created goroutines (klauspost, http server, ...) exist
	// before the baseline is taken.
	if err := pingOnce(env.endpoint, 5*time.Second); err != nil {
		t.Fatalf("warm-up: %v", err)
	}
	waitFor(t, 3*time.Second, "warm-up conn to finish", func() bool { return env.proxy.Status().Conns.Active == 0 })
	before := runtime.NumGoroutine()

	for i := 0; i < 100; i++ {
		if err := pingOnce(env.endpoint, 5*time.Second); err != nil {
			t.Fatalf("sequential %d: %v", i, err)
		}
	}
	errs := make(chan error, 32)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := pingOnce(env.endpoint, 15*time.Second); err != nil {
				errs <- fmt.Errorf("concurrent %d: %w", i, err)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("%v", err)
	}
	waitFor(t, 3*time.Second, "active conns back to 0", func() bool { return env.proxy.Status().Conns.Active == 0 })
	if st := env.proxy.Status(); st.Conns.Total != 133 {
		t.Errorf("conns.total = %d, want 133 (1 warm-up + 100 sequential + 32 concurrent)", st.Conns.Total)
	}

	// Goroutine teardown is asynchronous; allow a short settle and a small
	// tolerance for runtime/GC helper goroutines.
	const tolerance = 4
	var after int
	deadline := time.Now().Add(5 * time.Second)
	for {
		after = runtime.NumGoroutine()
		if after <= before+tolerance {
			break
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			buf = buf[:runtime.Stack(buf, true)]
			t.Errorf("goroutines before=%d after=%d (tolerance +%d)\n%s", before, after, tolerance, buf)
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("goroutines before load=%d, after settle=%d", before, after)
}
