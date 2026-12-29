// Package config holds the persisted dockhop configuration, host resolution
// (ssh -G) and the state/config directory helpers.
package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	Version          = 1
	DefaultKeepalive = 15 * time.Second
	DefaultTimeout   = 10 * time.Second
	DefaultMaxConns  = 64
	RemoteCommand    = "docker system dial-stdio"
)

// ErrSSHMissing is returned by the default ssh -G runner when no ssh binary
// is available. Resolve then falls back to ParseDirect.
var ErrSSHMissing = errors.New("ssh binary not found")

// ErrProxyNotSupported is returned when the resolved host uses ProxyJump or
// ProxyCommand, which v0.1 does not support.
var ErrProxyNotSupported = errors.New("not supported in v0.1; use a tunnel or drop ProxyJump")

// Resolved is the cached result of host resolution (ssh -G or fallback).
type Resolved struct {
	Hostname      string   `json:"hostname"`
	Port          int      `json:"port"`
	User          string   `json:"user"`
	IdentityFiles []string `json:"identity_files"`
	ProxyJump     string   `json:"proxy_jump"`
	ProxyCommand  string   `json:"proxy_command"`
}

// Config is the on-disk config.json document.
type Config struct {
	Version          int      `json:"version"`
	Host             string   `json:"host"`
	Listen           string   `json:"listen"`
	RemoteCommand    string   `json:"remote_command"`
	Identity         string   `json:"identity"`
	KnownHosts       string   `json:"known_hosts"`
	AcceptNewHostKey bool     `json:"accept_new_host_key"`
	Keepalive        string   `json:"keepalive"`
	ConnectTimeout   string   `json:"connect_timeout"`
	MaxConns         int      `json:"max_conns"`
	Resolved         Resolved `json:"resolved"`
}

// Overrides carries values that were set explicitly (flag or env). A nil
// field means "not set".
type Overrides struct {
	Host             *string
	Listen           *string
	Identity         *string
	KnownHosts       *string
	AcceptNewHostKey *bool
	Keepalive        *string
	ConnectTimeout   *string
	MaxConns         *int
	StateDir         *string
}

// StateDir returns the per-user state directory for the given platform.
func StateDir(goos string, getenv func(string) string) string {
	// Join with the target platform's separator, not the host's: the tests
	// (and any cross-platform caller) evaluate other GOOS values from any host.
	if goos == "windows" {
		base := getenv("LOCALAPPDATA")
		if base == "" {
			if v := getenv("USERPROFILE"); v != "" {
				base = strings.TrimRight(v, `\/`) + `\AppData\Local`
			}
		}
		if base == "" {
			return "dockhop"
		}
		return strings.TrimRight(base, `\/`) + `\dockhop`
	}
	join := func(parts ...string) string { return strings.Join(parts, "/") }
	clean := func(p string) string { return strings.TrimRight(p, "/") }
	if v := getenv("XDG_STATE_HOME"); v != "" {
		return join(clean(v), "dockhop")
	}
	home := getenv("HOME")
	if home == "" {
		home = "."
	}
	return join(clean(home), ".local", "state", "dockhop")
}

// DefaultListen returns the default local endpoint URL for the platform.
func DefaultListen(goos, stateDir string) string {
	if goos == "windows" {
		return "npipe:////./pipe/dockhop"
	}
	return "unix://" + filepath.ToSlash(filepath.Join(stateDir, "docker.sock"))
}

// Defaults returns the built-in defaults. The Listen field is left empty;
// an empty Listen means DefaultListen(goos, stateDir) at use time.
func Defaults(goos string, getenv func(string) string) Config {
	return Config{
		Version:        Version,
		RemoteCommand:  RemoteCommand,
		Keepalive:      DefaultKeepalive.String(),
		ConnectTimeout: DefaultTimeout.String(),
		MaxConns:       DefaultMaxConns,
	}
}

// EnvOverrides reads DOCKHOP_HOST, DOCKHOP_LISTEN and DOCKHOP_STATE_DIR.
func EnvOverrides(getenv func(string) string) Overrides {
	var ov Overrides
	if v := getenv("DOCKHOP_HOST"); v != "" {
		ov.Host = &v
	}
	if v := getenv("DOCKHOP_LISTEN"); v != "" {
		ov.Listen = &v
	}
	if v := getenv("DOCKHOP_STATE_DIR"); v != "" {
		ov.StateDir = &v
	}
	return ov
}

// Merge applies the non-nil override fields on top of cfg and returns the result.
func Merge(cfg Config, ov Overrides) Config {
	if ov.Host != nil {
		cfg.Host = *ov.Host
	}
	if ov.Listen != nil {
		cfg.Listen = *ov.Listen
	}
	if ov.Identity != nil {
		cfg.Identity = *ov.Identity
	}
	if ov.KnownHosts != nil {
		cfg.KnownHosts = *ov.KnownHosts
	}
	if ov.AcceptNewHostKey != nil {
		cfg.AcceptNewHostKey = *ov.AcceptNewHostKey
	}
	if ov.Keepalive != nil {
		cfg.Keepalive = *ov.Keepalive
	}
	if ov.ConnectTimeout != nil {
		cfg.ConnectTimeout = *ov.ConnectTimeout
	}
	if ov.MaxConns != nil {
		cfg.MaxConns = *ov.MaxConns
	}
	return cfg
}

// KeepaliveDuration parses Keepalive, falling back to the default.
func (c Config) KeepaliveDuration() time.Duration {
	d, err := time.ParseDuration(c.Keepalive)
	if err != nil || d <= 0 {
		return DefaultKeepalive
	}
	return d
}

// ConnectTimeoutDuration parses ConnectTimeout, falling back to the default.
func (c Config) ConnectTimeoutDuration() time.Duration {
	d, err := time.ParseDuration(c.ConnectTimeout)
	if err != nil || d <= 0 {
		return DefaultTimeout
	}
	return d
}

// Validate checks the user-editable fields.
func (c Config) Validate() error {
	if strings.TrimSpace(c.Host) == "" {
		return errors.New("no host configured: pass --host")
	}
	if d, err := time.ParseDuration(c.Keepalive); err != nil || d <= 0 {
		return fmt.Errorf("invalid keepalive %q", c.Keepalive)
	}
	if d, err := time.ParseDuration(c.ConnectTimeout); err != nil || d <= 0 {
		return fmt.Errorf("invalid connect-timeout %q", c.ConnectTimeout)
	}
	if c.MaxConns <= 0 {
		return fmt.Errorf("invalid max-conns %d", c.MaxConns)
	}
	if c.RemoteCommand == "" {
		return errors.New("empty remote_command")
	}
	return nil
}

// Load reads <dir>/config.json. A missing file returns an error satisfying
// errors.Is(err, os.ErrNotExist).
func Load(dir string) (*Config, error) {
	b, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("config.json: %w", err)
	}
	if c.Version == 0 {
		c.Version = Version
	}
	if c.RemoteCommand == "" {
		c.RemoteCommand = RemoteCommand
	}
	return &c, nil
}

// Save writes <dir>/config.json atomically with mode 0600, creating the state
// directory with mode 0700 if needed.
func Save(dir string, cfg Config) error {
	cfg.Version = Version
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp, err := os.CreateTemp(dir, "config-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, filepath.Join(dir, "config.json"))
}

// SSHRunner runs `ssh -G <host>` and returns its stdout.
type SSHRunner func(ctx context.Context, host string) (string, error)

// DefaultRunner runs the local ssh binary with -G and a 5s timeout.
func DefaultRunner(ctx context.Context, host string) (string, error) {
	path, err := exec.LookPath("ssh")
	if err != nil {
		return "", ErrSSHMissing
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "-G", host)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("ssh -G %s: %w: %s", host, err, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", fmt.Errorf("ssh -G %s: %w", host, err)
	}
	return string(out), nil
}

// ResolveResult is the outcome of host resolution.
type ResolveResult struct {
	Resolved Resolved
	// Source is "ssh -G" or "fallback" (ssh binary unavailable).
	Source string
}

// Resolve resolves host using run (nil means DefaultRunner). If the ssh
// binary is missing it falls back to ParseDirect. ProxyJump / ProxyCommand
// are rejected with ErrProxyNotSupported.
func Resolve(ctx context.Context, host string, run SSHRunner) (Resolved, error) {
	r, err := ResolveInfo(ctx, host, run)
	return r.Resolved, err
}

// ResolveInfo is Resolve plus the resolution source.
func ResolveInfo(ctx context.Context, host string, run SSHRunner) (ResolveResult, error) {
	if run == nil {
		run = DefaultRunner
	}
	var res Resolved
	source := "ssh -G"
	out, err := run(ctx, host)
	switch {
	case err == nil:
		res = ParseSSHG(out)
	case errors.Is(err, ErrSSHMissing):
		source = "fallback"
		res = ParseDirect(host, currentUser(), homeDir())
	default:
		return ResolveResult{}, err
	}
	if res.ProxyJump != "" || res.ProxyCommand != "" {
		what := "ProxyJump"
		if res.ProxyJump == "" {
			what = "ProxyCommand"
		}
		return ResolveResult{}, fmt.Errorf("%s is set for %s: %w", what, host, ErrProxyNotSupported)
	}
	if res.Hostname == "" {
		return ResolveResult{}, fmt.Errorf("could not resolve host %q", host)
	}
	if res.Port == 0 {
		res.Port = 22
	}
	return ResolveResult{Resolved: res, Source: source}, nil
}

// ParseSSHG parses the output of `ssh -G <host>`.
func ParseSSHG(out string) Resolved {
	res := Resolved{Port: 22, IdentityFiles: []string{}}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		key, val, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		val = strings.Trim(val, `"`)
		switch strings.ToLower(key) {
		case "hostname":
			res.Hostname = val
		case "user":
			if val != "" {
				res.User = val
			}
		case "port":
			if p, err := strconv.Atoi(val); err == nil && p > 0 {
				res.Port = p
			}
		case "identityfile":
			if val != "" && val != "none" {
				res.IdentityFiles = append(res.IdentityFiles, val)
			}
		case "proxyjump":
			if !isNone(val) {
				res.ProxyJump = val
			}
		case "proxycommand":
			if !isNone(val) {
				res.ProxyCommand = val
			}
		}
	}
	return res
}

func isNone(v string) bool {
	v = strings.ToLower(strings.TrimSpace(v))
	return v == "" || v == "none"
}

// ParseDirect parses [user@]host[:port] and picks default identity files that
// exist under home. It is the fallback when ssh is unavailable.
func ParseDirect(host, user, home string) Resolved {
	res := Resolved{Port: 22, User: user, IdentityFiles: []string{}}
	h := host
	if i := strings.LastIndex(h, "@"); i >= 0 {
		res.User = h[:i]
		h = h[i+1:]
	}
	if strings.HasPrefix(h, "[") {
		if end := strings.Index(h, "]"); end > 0 {
			rest := h[end+1:]
			h = h[1:end]
			if strings.HasPrefix(rest, ":") {
				if p, err := strconv.Atoi(rest[1:]); err == nil && p > 0 {
					res.Port = p
				}
			}
		}
	} else if strings.Count(h, ":") == 1 {
		hostPart, portPart, _ := strings.Cut(h, ":")
		if p, err := strconv.Atoi(portPart); err == nil && p > 0 {
			h = hostPart
			res.Port = p
		}
	}
	res.Hostname = h
	if home != "" {
		for _, name := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
			p := filepath.Join(home, ".ssh", name)
			if _, err := os.Stat(p); err == nil {
				res.IdentityFiles = append(res.IdentityFiles, p)
			}
		}
	}
	return res
}

func homeDir() string {
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return ""
}

func currentUser() string {
	if v := os.Getenv("USER"); v != "" {
		return v
	}
	if v := os.Getenv("USERNAME"); v != "" {
		return v
	}
	return ""
}
