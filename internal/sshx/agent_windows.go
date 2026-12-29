//go:build windows

package sshx

import (
	"context"
	"net"
	"os"
	"strings"
	"time"

	"github.com/Microsoft/go-winio"
)

// defaultAgentSock returns SSH_AUTH_SOCK or the Windows OpenSSH agent pipe.
func defaultAgentSock() string {
	if v := os.Getenv("SSH_AUTH_SOCK"); v != "" {
		return v
	}
	return `\\.\pipe\openssh-ssh-agent`
}

// agentDial connects to an ssh-agent. Windows named pipes use go-winio;
// any other path is treated as a unix socket.
func agentDial(sock string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if strings.HasPrefix(sock, `\\.\pipe\`) || strings.HasPrefix(sock, "//./pipe/") {
		return winio.DialPipeContext(ctx, sock)
	}
	var d net.Dialer
	return d.DialContext(ctx, "unix", sock)
}
