package proxy

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rasul-musayev/dockhop/internal/sshx"
	"github.com/rasul-musayev/dockhop/internal/sshx/sshtest"
)

// Proxy benchmarks: every iteration opens one local endpoint connection,
// which the proxy turns into one SSH session channel on the existing
// transport, and talks HTTP to the in-process mock Docker API. No external
// host, no docker CLI. Numbers quantify proxy + SSH channel overhead on this
// machine only; see bench/README.md for the real-host measurements.

var benchSeq atomic.Int64

// benchProxy starts a proxy over a real sshx.Client -> sshtest, suitable for
// *testing.B, and returns the local endpoint URL and the SSH server.
func benchProxy(b *testing.B, maxConns int) (string, *sshtest.Server) {
	b.Helper()
	srv := sshtest.Start(b)
	dir := b.TempDir()
	keyPath := filepath.Join(dir, "id_test")
	if err := os.WriteFile(keyPath, srv.ClientKeyPEM(), 0o600); err != nil {
		b.Fatalf("write client key: %v", err)
	}
	kh := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(kh, []byte(srv.KnownHostsLine()+"\n"), 0o600); err != nil {
		b.Fatalf("write known_hosts: %v", err)
	}
	client := sshx.New(sshx.Config{
		Host:           "bench",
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
		b.Fatalf("ssh connect: %v", err)
	}
	b.Cleanup(func() { client.Close() })

	var ep Endpoint
	if runtime.GOOS == "windows" {
		name := fmt.Sprintf("dockhop-bench-%d-%d", os.Getpid(), benchSeq.Add(1))
		ep = Endpoint{Proto: "npipe", Addr: "//./pipe/" + name, URL: "npipe:////./pipe/" + name}
	} else {
		short, err := os.MkdirTemp("", "dh")
		if err != nil {
			b.Fatalf("temp dir: %v", err)
		}
		b.Cleanup(func() { os.RemoveAll(short) })
		ep = Endpoint{Proto: "unix", Addr: filepath.Join(short, "s.sock"), URL: "unix://" + filepath.Join(short, "s.sock")}
	}
	ln, err := Listen(ep)
	if err != nil {
		b.Fatalf("listen: %v", err)
	}
	p := &Proxy{
		Opener:       client,
		MaxConns:     maxConns,
		Version:      "0.1.0-bench",
		Endpoint:     ep.URL,
		Host:         "bench",
		SlotsWait:    2 * time.Second,
		DrainTimeout: time.Second,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		p.Serve(ctx, ln)
		close(done)
	}()
	b.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})

	// Wait for the endpoint, then confirm one stream works before timing.
	deadline := time.Now().Add(5 * time.Second)
	for {
		dctx, dcancel := context.WithTimeout(context.Background(), time.Second)
		c, derr := Dial(dctx, ep.URL)
		dcancel()
		if derr == nil {
			c.Close()
			break
		}
		if time.Now().After(deadline) {
			b.Fatalf("endpoint never ready: %v", derr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	if err := pingOnce(ep.URL, 10*time.Second); err != nil {
		b.Fatalf("warm-up ping: %v", err)
	}
	return ep.URL, srv
}

// pinger performs one GET /_ping round trip and closes the connection.
func pinger(endpoint string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := Dial(ctx, endpoint)
	if err != nil {
		return err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := io.WriteString(c, "GET /_ping HTTP/1.1\r\nHost: docker\r\nConnection: close\r\n\r\n"); err != nil {
		return err
	}
	resp, err := readHTTPResponseRaw(bufio.NewReader(c))
	if err != nil {
		return err
	}
	if resp.code != 200 || string(resp.body) != "OK" {
		return fmt.Errorf("response %d %q", resp.code, resp.body)
	}
	return nil
}

// BenchmarkProxyLatencySequential measures one complete proxied request:
// endpoint dial + SSH channel open + request/response + close.
func BenchmarkProxyLatencySequential(b *testing.B) {
	endpoint, srv := benchProxy(b, 8)
	before := srv.SessionOpens()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := pinger(endpoint); err != nil {
			b.Fatalf("iteration %d: %v", i, err)
		}
	}
	b.StopTimer()
	if got := srv.SessionOpens() - before; got != b.N {
		b.Fatalf("ssh session opens = %d, want %d (one exec channel per request)", got, b.N)
	}
}

// BenchmarkProxyConcurrent measures the same request with RunParallel
// goroutines all sharing the one SSH transport.
func BenchmarkProxyConcurrent(b *testing.B) {
	endpoint, srv := benchProxy(b, 256)
	before := srv.SessionOpens()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := pinger(endpoint); err != nil {
				b.Errorf("request: %v", err)
				return
			}
		}
	})
	b.StopTimer()
	if got := srv.SessionOpens() - before; got != b.N {
		b.Fatalf("ssh session opens = %d, want %d (one exec channel per request)", got, b.N)
	}
}

// BenchmarkProxyStreamThroughput measures a 1 MB POST /_echo body uploaded
// and echoed back (2 MB moved) through the proxy over SSH; the reported MB/s
// is combined throughput (both directions).
func BenchmarkProxyStreamThroughput(b *testing.B) {
	const size = 1 << 20
	pattern := []byte("dockhop-0123456789abcdef-0123456")
	payload := bytes.Repeat(pattern, (size+len(pattern)-1)/len(pattern))[:size]
	endpoint, _ := benchProxy(b, 8)
	if _, err := echoLarge(endpoint, payload, 30*time.Second); err != nil {
		b.Fatalf("warm-up echo: %v", err)
	}
	// net.Conn has no context; echoLarge uses a deadline derived from timeout.
	b.SetBytes(2 * size) // up + down
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := echoLarge(endpoint, payload, 60*time.Second); err != nil {
			b.Fatalf("iteration %d: %v", i, err)
		}
	}
}
