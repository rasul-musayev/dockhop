package sshx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// streamAddr is a dummy net.Addr for stream connections.
type streamAddr string

func (a streamAddr) Network() string { return "ssh" }
func (a streamAddr) String() string  { return string(a) }

// stderrRing keeps the last max bytes written to it.
type stderrRing struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (r *stderrRing) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.max == 0 {
		r.max = 2048
	}
	r.buf = append(r.buf, p...)
	if len(r.buf) > r.max {
		r.buf = r.buf[len(r.buf)-r.max:]
	}
	return len(p), nil
}

func (r *stderrRing) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.TrimSpace(string(r.buf))
}

// streamConn adapts an SSH session running the remote command to a net.Conn.
// CloseWrite closes the session stdin, which sends channel EOF to the remote
// process while output keeps flowing.
type streamConn struct {
	sess      *ssh.Session
	stdin     io.WriteCloser
	stdout    io.Reader
	stderr    *stderrRing
	remoteCmd string
	addr      string
	onErr     func(error)

	readBytes atomic.Int64
	firstErr  atomic.Pointer[error]

	closeOnce sync.Once
	waitOnce  sync.Once
	waitErr   error
	closed    atomic.Bool
}

func openStream(ctx context.Context, client *ssh.Client, remoteCmd string, onErr func(error)) (*streamConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sess, err := client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("ssh session open: %w", err)
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		sess.Close()
		return nil, fmt.Errorf("ssh stdin: %w", err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		sess.Close()
		return nil, fmt.Errorf("ssh stdout: %w", err)
	}
	ring := &stderrRing{}
	sess.Stderr = ring
	if err := sess.Start(remoteCmd); err != nil {
		sess.Close()
		return nil, fmt.Errorf("ssh exec %q: %w", remoteCmd, err)
	}
	return &streamConn{
		sess:      sess,
		stdin:     stdin,
		stdout:    stdout,
		stderr:    ring,
		remoteCmd: remoteCmd,
		addr:      client.RemoteAddr().String(),
		onErr:     onErr,
	}, nil
}

func (s *streamConn) Read(p []byte) (int, error) {
	n, err := s.stdout.Read(p)
	if n > 0 {
		s.readBytes.Add(int64(n))
	}
	if err == nil {
		return n, nil
	}
	if errors.Is(err, io.EOF) {
		if s.readBytes.Load() == 0 {
			if ferr := s.classifyExit(); ferr != nil {
				return n, ferr
			}
		}
		return n, io.EOF
	}
	s.signal(err)
	return n, err
}

// classifyExit waits for the channel exit status and turns a failed remote
// command (for example docker missing, exit 127) into a descriptive error.
func (s *streamConn) classifyExit() error {
	s.waitOnce.Do(func() { s.waitErr = s.sess.Wait() })
	if s.waitErr == nil {
		return nil
	}
	var ee *ssh.ExitError
	if errors.As(s.waitErr, &ee) {
		stderr := s.stderr.String()
		if ee.ExitStatus() == 127 {
			return fmt.Errorf("docker not found on host (%s): remote `%s` exited 127; is docker installed on the remote host? stderr: %s",
				s.addr, s.remoteCmd, orNone(stderr))
		}
		return fmt.Errorf("remote `%s` failed on %s: exit status %d; stderr: %s", s.remoteCmd, s.addr, ee.ExitStatus(), orNone(stderr))
	}
	if errors.Is(s.waitErr, io.EOF) || strings.Contains(s.waitErr.Error(), "closed") {
		return nil
	}
	return fmt.Errorf("remote `%s` failed on %s: %v; stderr: %s", s.remoteCmd, s.addr, s.waitErr, orNone(s.stderr.String()))
}

func orNone(s string) string {
	if s == "" {
		return "(empty)"
	}
	return s
}

func (s *streamConn) Write(p []byte) (int, error) {
	n, err := s.stdin.Write(p)
	if err != nil {
		s.signal(err)
	}
	return n, err
}

// CloseWrite sends EOF to the remote command's stdin (channel EOF).
func (s *streamConn) CloseWrite() error {
	return s.stdin.Close()
}

func (s *streamConn) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		s.stdin.Close()
		err = s.sess.Close()
		s.waitOnce.Do(func() { s.waitErr = s.sess.Wait() })
	})
	return err
}

func (s *streamConn) signal(err error) {
	if s.closed.Load() {
		return
	}
	if s.onErr != nil {
		s.onErr(err)
	}
}

func (s *streamConn) LocalAddr() net.Addr  { return streamAddr("local") }
func (s *streamConn) RemoteAddr() net.Addr { return streamAddr(s.addr) }

// Deadlines are not supported; the pump closes streams on shutdown instead.
func (s *streamConn) SetDeadline(time.Time) error      { return nil }
func (s *streamConn) SetReadDeadline(time.Time) error  { return nil }
func (s *streamConn) SetWriteDeadline(time.Time) error { return nil }
