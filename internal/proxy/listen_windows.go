//go:build windows

package proxy

import (
	"context"
	"fmt"
	"net"

	"github.com/Microsoft/go-winio"
)

// ownerOnlySDDL grants access to the creating user only.
const ownerOnlySDDL = "D:P(A;;GA;;;OW)"

// Listen binds the local endpoint: a Windows named pipe or an AF_UNIX socket.
func Listen(e Endpoint) (net.Listener, error) {
	switch e.Proto {
	case "npipe":
		ln, err := winio.ListenPipe(e.Addr, &winio.PipeConfig{
			SecurityDescriptor: ownerOnlySDDL,
			// Message mode makes CloseWrite (a zero-byte message) work, which
			// the pump needs to propagate half-close to Docker clients.
			MessageMode: true,
		})
		if err != nil {
			return nil, fmt.Errorf("endpoint busy: %s: %w", e.Addr, err)
		}
		return ln, nil
	case "unix":
		return listenUnix(e.Addr)
	}
	return nil, fmt.Errorf("endpoint busy: %s (unsupported protocol %q)", e.Addr, e.Proto)
}

func dialEndpoint(ctx context.Context, e Endpoint) (net.Conn, error) {
	switch e.Proto {
	case "npipe":
		return winio.DialPipeContext(ctx, e.Addr)
	case "unix":
		var d net.Dialer
		return d.DialContext(ctx, "unix", e.Addr)
	}
	return nil, fmt.Errorf("unsupported endpoint protocol %q", e.Proto)
}
