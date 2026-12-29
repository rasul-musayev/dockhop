package sshx

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rasul-musayev/dockhop/internal/sshx/sshtest"
)

// BenchmarkOpenOverSSH measures the cost of opening one proxied stream
// (one SSH session channel running `docker system dial-stdio`) against the
// in-process sshtest server. The transport is dialed once before the timer
// starts; every iteration opens and closes one channel, so the result shows
// per-dial channel cost, and the session/accept counters prove no new TCP
// connection or per-request setup is involved.
func BenchmarkOpenOverSSH(b *testing.B) {
	srv := sshtest.Start(b)
	dir := b.TempDir()
	keyPath := filepath.Join(dir, "id_test")
	if err := os.WriteFile(keyPath, srv.ClientKeyPEM(), 0o600); err != nil {
		b.Fatal(err)
	}
	kh := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(kh, []byte(srv.KnownHostsLine()+"\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	c := New(Config{
		Host:           "vps",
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
	defer c.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	err := c.Connect(ctx)
	cancel()
	if err != nil {
		b.Fatalf("connect: %v", err)
	}

	// Warm-up stream so the first channel open (and any lazy setup) is not
	// part of the measurement.
	warm, err := c.Open(context.Background())
	if err != nil {
		b.Fatalf("warm-up open: %v", err)
	}
	warm.Close()

	acceptsAfterWarmup := srv.TransportAccepts()
	sessionsBefore := srv.SessionOpens()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		conn, err := c.Open(context.Background())
		if err != nil {
			b.Fatalf("open %d: %v", i, err)
		}
		conn.Close()
	}
	b.StopTimer()

	// Every iteration must be one exec session on the existing transport.
	want := sessionsBefore + b.N
	deadline := time.Now().Add(3 * time.Second)
	for srv.SessionOpens() < want && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := srv.TransportAccepts(); got != acceptsAfterWarmup {
		b.Fatalf("transport accepts = %d during benchmark, want %d (a new TCP dial happened)", got, acceptsAfterWarmup)
	}
	if got := srv.SessionOpens() - sessionsBefore; got != b.N {
		b.Fatalf("session opens during benchmark = %d, want %d (one exec per stream)", got, b.N)
	}
}
