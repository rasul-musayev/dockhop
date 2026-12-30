package sshx

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"
)

// netAddr is a minimal net.Addr for synthetic callbacks.
type netAddr string

func (a netAddr) Network() string { return "tcp" }
func (a netAddr) String() string  { return string(a) }

// authMethods builds the publickey auth methods: ssh-agent first, then the
// identity files (--identity, or the resolved ssh-config IdentityFile list).
// tried describes every source examined and why it was skipped; it is used in
// the "no auth succeeded" error message.
func authMethods(cfg Config) (methods []ssh.AuthMethod, tried []string, err error) {
	// All public keys (agent and identity files) go into ONE publickey auth
	// method. x/crypto marks the method name "publickey" as tried after the
	// first method of that type fails, so a second ssh.PublicKeys(...) entry
	// would never be attempted; on macOS an always-present but empty agent
	// socket would otherwise shadow every identity file.
	var agentSigners func() []ssh.Signer
	sock := cfg.AgentSock
	if sock == "" {
		sock = defaultAgentSock()
	}
	if sock == "" {
		tried = append(tried, "agent: SSH_AUTH_SOCK not set")
	} else {
		conn, derr := agentDial(sock)
		if derr != nil {
			tried = append(tried, fmt.Sprintf("agent %s (unavailable: %v)", sock, derr))
		} else {
			// The agent connection lives for the process lifetime.
			ag := agent.NewClient(conn)
			agentSigners = func() []ssh.Signer {
				signers, aerr := ag.Signers()
				if aerr != nil {
					// A broken agent must not block the identity files.
					return nil
				}
				return signers
			}
			tried = append(tried, fmt.Sprintf("agent %s", sock))
		}
	}

	files := cfg.IdentityFiles
	if cfg.Identity != "" {
		files = []string{cfg.Identity}
	}
	var fileSigners []ssh.Signer
	seen := map[string]bool{}
	for _, f := range files {
		f = expandHome(f)
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		b, rerr := os.ReadFile(f)
		if rerr != nil {
			tried = append(tried, fmt.Sprintf("key %s (%v)", f, rerr))
			continue
		}
		signer, perr := ssh.ParsePrivateKey(b)
		if perr != nil {
			var pm *ssh.PassphraseMissingError
			if errors.As(perr, &pm) {
				tried = append(tried, fmt.Sprintf("key %s: passphrase-protected; add to ssh-agent (ssh-add) and retry", f))
				continue
			}
			tried = append(tried, fmt.Sprintf("key %s: %v", f, perr))
			continue
		}
		fileSigners = append(fileSigners, signer)
		tried = append(tried, fmt.Sprintf("key %s", f))
	}
	if agentSigners == nil && len(fileSigners) == 0 {
		return nil, tried, fmt.Errorf("%w: no usable auth methods (publickey only): %s", ErrFatal, strings.Join(tried, "; "))
	}
	methods = append(methods, ssh.PublicKeysCallback(func() ([]ssh.Signer, error) {
		var signers []ssh.Signer
		if agentSigners != nil {
			signers = append(signers, agentSigners()...)
		}
		return append(signers, fileSigners...), nil
	}))
	return methods, tried, nil
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return p
		}
		if p == "~" {
			return home
		}
		return filepath.Join(home, p[2:])
	}
	return p
}

// hostKeys implements the known_hosts host key callback, including the
// opt-in accept-new behaviour (append + log) and changed-key fatal errors.
type hostKeys struct {
	host      string
	path      string
	acceptNew bool
	log       *slog.Logger

	mu       sync.Mutex
	base     ssh.HostKeyCallback // nil when the file did not exist and accept-new is off
	accepted string              // description of the key added during this run
}

// hostKeyCallback loads known_hosts (creating an empty file only under
// accept-new) and returns the callback state.
func hostKeyCallback(cfg Config, log *slog.Logger) (*hostKeys, error) {
	path := cfg.KnownHosts
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("%w: cannot locate known_hosts: %v", ErrFatal, err)
		}
		path = filepath.Join(home, ".ssh", "known_hosts")
	}
	h := &hostKeys{host: cfg.Host, path: path, acceptNew: cfg.AcceptNewHostKey, log: log}
	if h.acceptNew {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, fmt.Errorf("%w: known_hosts %s: %v", ErrFatal, path, err)
		}
		f.Close()
	}
	cb, err := knownhosts.New(path)
	if err != nil {
		if !h.acceptNew && errors.Is(err, os.ErrNotExist) {
			// Missing known_hosts without accept-new: every host is unknown.
			return h, nil
		}
		return nil, fmt.Errorf("%w: known_hosts %s: %v", ErrFatal, path, err)
	}
	h.base = cb
	return h, nil
}

// Callback is the ssh.HostKeyCallback.
func (h *hostKeys) Callback(hostname string, remote net.Addr, key ssh.PublicKey) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	var err error
	if h.base != nil {
		err = h.base(hostname, remote, key)
	} else {
		err = &knownhosts.KeyError{}
	}
	if err == nil {
		return nil
	}
	var ke *knownhosts.KeyError
	if !errors.As(err, &ke) {
		return fmt.Errorf("%w: host key check for %s: %v", ErrFatal, h.host, err)
	}
	fp := key.Type() + " " + ssh.FingerprintSHA256(key)
	if len(ke.Want) > 0 {
		want := ke.Want[0].Key
		return fmt.Errorf("%w: host key for %s (%s) changed: got %s, known_hosts has %s %s (%s); possible MITM attack, or the host was reinstalled — remove the outdated entry from %s and retry",
			ErrFatal, h.host, hostname, fp, want.Type(), ssh.FingerprintSHA256(want), h.path, h.path)
	}
	if !h.acceptNew {
		return fmt.Errorf("%w: host key for %s (%s) not in %s (%s); pass --accept-new-host-key to trust it", ErrFatal, h.host, hostname, h.path, fp)
	}
	line := knownhosts.Line([]string{knownhosts.Normalize(hostname)}, key)
	f, oerr := os.OpenFile(h.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if oerr != nil {
		return fmt.Errorf("%w: append known_hosts %s: %v", ErrFatal, h.path, oerr)
	}
	if _, werr := f.WriteString(line + "\n"); werr != nil {
		f.Close()
		return fmt.Errorf("%w: append known_hosts %s: %v", ErrFatal, h.path, werr)
	}
	f.Close()
	h.accepted = fmt.Sprintf("%s (%s) added to %s", fp, hostname, h.path)
	if h.log != nil {
		h.log.Info("accepted new host key", "host", h.host, "addr", hostname, "fingerprint", fp, "known_hosts", h.path)
	}
	if cb, nerr := knownhosts.New(h.path); nerr == nil {
		h.base = cb
	}
	return nil
}

// Accepted returns the key accepted during this run, if any.
func (h *hostKeys) Accepted() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.accepted
}

// KnownHostFingerprints returns the fingerprints of the known_hosts entries
// that apply to hostPort ("host" or "host:port").
func KnownHostFingerprints(path, hostPort string) ([]string, error) {
	cb, err := knownhosts.New(path)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	addr := hostPort
	if !strings.Contains(hostPort, ":") {
		addr = hostPort + ":22"
	}
	var out []string
	rest := b
	for len(rest) > 0 {
		_, _, key, _, next, err := ssh.ParseKnownHosts(rest)
		if err != nil || key == nil {
			// Skip unparsable line.
			_, nl, ok := cutLine(rest)
			if !ok {
				break
			}
			rest = nl
			continue
		}
		rest = next
		if cerr := cb(addr, netAddr(addr), key); cerr == nil {
			out = append(out, ssh.FingerprintSHA256(key))
		}
	}
	return out, nil
}

func cutLine(b []byte) (line, rest []byte, ok bool) {
	for i, c := range b {
		if c == '\n' {
			return b[:i], b[i+1:], true
		}
	}
	return b, nil, false
}
