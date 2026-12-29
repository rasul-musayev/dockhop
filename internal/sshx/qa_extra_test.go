package sshx

import (
	"strings"
	"testing"
	"time"
)

// TestKeepaliveTimeoutDropsAndNextOpenReconnects: when the peer stops
// answering keepalives (black-holed link, not a TCP reset), the client must
// drop the transport after the reply timeout, report the failure, and redial on
// the next Open.
func TestKeepaliveTimeoutDropsAndNextOpenReconnects(t *testing.T) {
	env := newEnv(t)
	orig := keepaliveReply
	keepaliveReply = 150 * time.Millisecond
	t.Cleanup(func() { keepaliveReply = orig })

	env.srv.StallKeepalives(true)
	cfg := env.cfg()
	cfg.Keepalive = 40 * time.Millisecond
	c := env.client(cfg)
	defer c.Close()
	if err := c.Connect(ctxT(t)); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if resp := ping(t, c); resp.Body != "OK" {
		t.Fatalf("ping before stall = %+v", resp)
	}
	baseline := env.srv.TransportAccepts()

	st := waitDisconnected(t, c)
	if !strings.Contains(st.LastError, "keepalive") {
		t.Errorf("LastError = %q, want a keepalive timeout/failure", st.LastError)
	}
	if st.Reconnects != 0 {
		t.Errorf("reconnects before redial = %d, want 0", st.Reconnects)
	}

	env.srv.StallKeepalives(false)
	if resp := ping(t, c); resp.Body != "OK" {
		t.Fatalf("ping after reconnect = %+v", resp)
	}
	if got := env.srv.TransportAccepts() - baseline; got != 1 {
		t.Errorf("transport accepts after drop = %d, want 1 redial", got)
	}
	if st := c.Status(); !st.Connected || st.Reconnects != 1 || st.LastError != "" {
		t.Errorf("status after reconnect = %+v", st)
	}
}
