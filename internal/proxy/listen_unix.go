//go:build !windows

package proxy

import (
	"context"
	"fmt"
	"net"
)

// Listen binds the local endpoint. On Unix only unix:// endpoints exist.
func Listen(e Endpoint) (net.Listener, error) {
	if e.Proto != "unix" {
		return nil, fmt.Errorf("endpoint busy: %s (protocol %q is not supported on this OS)", e.Addr, e.Proto)
	}
	return listenUnix(e.Addr)
}

func dialEndpoint(ctx context.Context, e Endpoint) (net.Conn, error) {
	if e.Proto != "unix" {
		return nil, fmt.Errorf("unsupported endpoint protocol %q", e.Proto)
	}
	var d net.Dialer
	return d.DialContext(ctx, "unix", e.Addr)
}
