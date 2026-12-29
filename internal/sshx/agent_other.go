//go:build !windows

package sshx

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"time"
)

// defaultAgentSock returns SSH_AUTH_SOCK (empty when unset).
func defaultAgentSock() string {
	return os.Getenv("SSH_AUTH_SOCK")
}

// agentDial connects to a unix-socket ssh-agent.
func agentDial(sock string) (net.Conn, error) {
	if strings.HasPrefix(sock, `\\.\pipe\`) || strings.HasPrefix(sock, "//./pipe/") {
		return nil, fmt.Errorf("named pipe agent socket %s is only supported on Windows", sock)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var d net.Dialer
	return d.DialContext(ctx, "unix", sock)
}
