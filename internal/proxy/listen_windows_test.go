//go:build windows

package proxy

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Microsoft/go-winio"
)

// TestListenNamedPipeOwnerOnly covers T1/T3 on the real Windows named pipe:
// the default-style endpoint binds with the owner-only SDDL, the same user
// dials it through winio, a second Listen on the same name reports endpoint
// busy, and the control API answers over the pipe.
func TestListenNamedPipeOwnerOnly(t *testing.T) {
	name := fmt.Sprintf("dockhop-test-%d", os.Getpid())
	ep, err := ParseEndpoint("npipe:////./pipe/"+name, "windows")
	if err != nil {
		t.Fatal(err)
	}
	env := startProxyOn(t, ep, func(c net.Conn) { t.Error("remote must not be dialed") }, nil)

	// A direct winio dial (what Docker CLI uses on Windows) reaches the
	// control API.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := winio.DialPipeContext(ctx, ep.Addr)
	if err != nil {
		t.Fatalf("winio dial %s: %v", ep.Addr, err)
	}
	io.WriteString(c, "GET /_dockhop/status HTTP/1.1\r\nHost: dockhop\r\n\r\n")
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	out, _ := io.ReadAll(c)
	c.Close()
	if !strings.Contains(string(out), "HTTP/1.1 200 OK") || !strings.Contains(string(out), `"host":"vps"`) {
		t.Fatalf("status over npipe = %q", out)
	}

	if env.opener.Calls() != 0 {
		t.Errorf("opener called %d times for control request", env.opener.Calls())
	}

	// The same name is busy while the first listener is alive.
	if _, err := Listen(ep); err == nil || !strings.Contains(err.Error(), "endpoint busy") {
		t.Errorf("second Listen err = %v, want endpoint busy", err)
	}
}

// TestNamedPipeHalfClose covers risk D3: on a real winio pipe the pump's
// CloseWrite must reach the client as EOF while the other direction keeps
// flowing.
func TestNamedPipeHalfClose(t *testing.T) {
	name := fmt.Sprintf("dockhop-test-hc-%d", os.Getpid())
	ep, err := ParseEndpoint("npipe:////./pipe/"+name, "windows")
	if err != nil {
		t.Fatal(err)
	}
	env := startProxyOn(t, ep, func(c net.Conn) {
		// Read the request line + headers, answer 101, then echo everything
		// until the client half-closes and only then write the trailer.
		br := bufio.NewReader(c)
		if _, err := readHTTPRequest(br); err != nil {
			return
		}
		io.WriteString(c, "HTTP/1.1 101 UPGRADED\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		io.WriteString(c, "banner\n")
		n, _ := io.Copy(c, br)
		fmt.Fprintf(c, "bye:%d\n", n)
	}, nil)

	c, err := Dial(context.Background(), env.endpoint)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	io.WriteString(c, "POST /_upgrade HTTP/1.1\r\nHost: docker\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\nping")
	if err := c.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatalf("local CloseWrite: %v", err)
	}
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	out, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("read echo: %v (got %q)", err, out)
	}
	s := string(out)
	if !strings.HasPrefix(s, "HTTP/1.1 101 UPGRADED\r\n") || !strings.Contains(s, "banner\npingbye:4\n") {
		t.Fatalf("echo transcript = %q", s)
	}
}
