package config

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func strp(s string) *string { return &s }
func intp(i int) *int       { return &i }
func boolp(b bool) *bool    { return &b }

func TestStateDir(t *testing.T) {
	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	if got := StateDir("windows", env(map[string]string{"LOCALAPPDATA": `C:\Users\u\AppData\Local`})); got != `C:\Users\u\AppData\Local\dockhop` {
		t.Errorf("windows state dir = %q", got)
	}
	if got := StateDir("windows", env(map[string]string{"USERPROFILE": `C:\Users\u`})); got != `C:\Users\u\AppData\Local\dockhop` {
		t.Errorf("windows fallback state dir = %q", got)
	}
	if got := StateDir("linux", env(map[string]string{"HOME": "/home/u"})); got != "/home/u/.local/state/dockhop" {
		t.Errorf("linux state dir = %q", got)
	}
	if got := StateDir("linux", env(map[string]string{"HOME": "/home/u", "XDG_STATE_HOME": "/x"})); got != "/x/dockhop" {
		t.Errorf("xdg state dir = %q", got)
	}
	if got := StateDir("darwin", env(map[string]string{"HOME": "/Users/u/", "XDG_STATE_HOME": "/x"})); got != "/x/dockhop" {
		t.Errorf("darwin xdg state dir = %q", got)
	}
}

func TestDefaultListen(t *testing.T) {
	if got := DefaultListen("windows", `C:\s`); got != "npipe:////./pipe/dockhop" {
		t.Errorf("windows default listen = %q", got)
	}
	if got := DefaultListen("linux", "/home/u/.local/state/dockhop"); got != "unix:///home/u/.local/state/dockhop/docker.sock" {
		t.Errorf("linux default listen = %q", got)
	}
}

func TestPrecedence(t *testing.T) {
	dir := t.TempDir()
	// file layer
	if err := Save(dir, Config{Host: "filehost", Keepalive: "20s", MaxConns: 5}); err != nil {
		t.Fatal(err)
	}
	file, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	env := func(k string) string {
		return map[string]string{"DOCKHOP_HOST": "envhost", "DOCKHOP_LISTEN": "unix:///tmp/env.sock"}[k]
	}
	// default -> file -> env -> flag
	cfg := Defaults("linux", env)
	if cfg.Keepalive != "15s" || cfg.MaxConns != 64 {
		t.Fatalf("defaults wrong: %+v", cfg)
	}
	cfg = Merge(*file, EnvOverrides(env))
	if cfg.Host != "envhost" || cfg.Listen != "unix:///tmp/env.sock" || cfg.Keepalive != "20s" {
		t.Fatalf("env over file wrong: %+v", cfg)
	}
	cfg = Merge(cfg, Overrides{Host: strp("flaghost"), MaxConns: intp(9), AcceptNewHostKey: boolp(true)})
	if cfg.Host != "flaghost" || cfg.MaxConns != 9 || !cfg.AcceptNewHostKey {
		t.Fatalf("flag over env wrong: %+v", cfg)
	}
	if cfg.Listen != "unix:///tmp/env.sock" || cfg.Keepalive != "20s" {
		t.Fatalf("unrelated fields changed: %+v", cfg)
	}
	// unset flag does not clobber file
	cfg2 := Merge(*file, Overrides{})
	if cfg2.Host != "filehost" {
		t.Fatalf("empty overrides changed host: %+v", cfg2)
	}
}

func TestSaveLoadPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	in := Defaults("linux", func(string) string { return "" })
	in.Host = "vps"
	in.Listen = "unix:///tmp/x.sock"
	if err := Save(dir, in); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Host != "vps" || got.Listen != "unix:///tmp/x.sock" || got.RemoteCommand != RemoteCommand || got.Version != Version {
		t.Fatalf("roundtrip mismatch: %+v", got)
	}
	// JSON schema uses the documented keys.
	b, _ := os.ReadFile(filepath.Join(dir, "config.json"))
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"version", "host", "listen", "remote_command", "identity", "known_hosts", "accept_new_host_key", "keepalive", "connect_timeout", "max_conns", "resolved"} {
		if _, ok := raw[k]; !ok {
			t.Errorf("config.json missing key %q", k)
		}
	}
	if os.PathSeparator == '/' {
		if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
			t.Errorf("state dir mode = %v, want 0700", fi.Mode().Perm())
		}
		if fi, _ := os.Stat(filepath.Join(dir, "config.json")); fi.Mode().Perm() != 0o600 {
			t.Errorf("config.json mode = %v, want 0600", fi.Mode().Perm())
		}
	}
	// no temp files left behind
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("unexpected files in state dir: %v", entries)
	}
	// missing file
	if _, err := Load(t.TempDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing config err = %v", err)
	}
}

const sshGOut = `user root
hostname 203.0.113.5
port 2222
identityfile ~/.ssh/id_ed25519
identityfile /home/u/.ssh/id_rsa
proxyjump none
proxycommand none
`

func TestParseSSHG(t *testing.T) {
	r := ParseSSHG(sshGOut)
	if r.Hostname != "203.0.113.5" || r.User != "root" || r.Port != 2222 {
		t.Fatalf("basic fields: %+v", r)
	}
	if len(r.IdentityFiles) != 2 || r.IdentityFiles[1] != "/home/u/.ssh/id_rsa" {
		t.Fatalf("identity files: %+v", r.IdentityFiles)
	}
	if r.ProxyJump != "" || r.ProxyCommand != "" {
		t.Fatalf("none should be empty: %+v", r)
	}

	withProxy := `user deploy
hostname vps.example.com
port 22
identityfile ~/.ssh/id_ed25519
proxyjump bastion
proxycommand ssh -W %h:%p jump
`
	r = ParseSSHG(withProxy)
	if r.ProxyJump != "bastion" || r.ProxyCommand != "ssh -W %h:%p jump" {
		t.Fatalf("proxy fields: %+v", r)
	}
	if r.Port != 22 || r.User != "deploy" || r.Hostname != "vps.example.com" {
		t.Fatalf("fields: %+v", r)
	}
	// Empty output still yields default port.
	if r := ParseSSHG(""); r.Port != 22 {
		t.Fatalf("empty output port = %d", r.Port)
	}
}

func TestParseDirect(t *testing.T) {
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(sshDir, "id_ed25519"), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(sshDir, "id_rsa"), []byte("x"), 0o600)

	r := ParseDirect("root@203.0.113.5:2222", "me", home)
	if r.Hostname != "203.0.113.5" || r.User != "root" || r.Port != 2222 {
		t.Fatalf("user@host:port: %+v", r)
	}
	if len(r.IdentityFiles) != 2 || !strings.HasSuffix(r.IdentityFiles[0], "id_ed25519") || !strings.HasSuffix(r.IdentityFiles[1], "id_rsa") {
		t.Fatalf("identity files: %+v", r.IdentityFiles)
	}
	r = ParseDirect("vps", "me", home)
	if r.Hostname != "vps" || r.User != "me" || r.Port != 22 {
		t.Fatalf("plain host: %+v", r)
	}
	r = ParseDirect("[2001:db8::1]:2200", "me", "")
	if r.Hostname != "2001:db8::1" || r.Port != 2200 {
		t.Fatalf("ipv6: %+v", r)
	}
}

func TestResolveFallbackAndProxy(t *testing.T) {
	ctx := context.Background()
	// ssh missing -> ParseDirect fallback.
	run := func(ctx context.Context, host string) (string, error) { return "", ErrSSHMissing }
	rr, err := ResolveInfo(ctx, "root@10.0.0.9:2201", run)
	if err != nil {
		t.Fatal(err)
	}
	if rr.Source != "fallback" || rr.Resolved.Hostname != "10.0.0.9" || rr.Resolved.Port != 2201 || rr.Resolved.User != "root" {
		t.Fatalf("fallback result: %+v", rr)
	}
	// ssh -G with ProxyJump is fatal.
	run = func(ctx context.Context, host string) (string, error) {
		return "hostname 1.2.3.4\nuser x\nport 22\nproxyjump bastion\n", nil
	}
	_, err = Resolve(ctx, "vps", run)
	if !errors.Is(err, ErrProxyNotSupported) {
		t.Fatalf("proxyjump err = %v", err)
	}
	if !strings.Contains(err.Error(), "not supported in v0.1; use a tunnel or drop ProxyJump") {
		t.Fatalf("proxyjump message = %v", err)
	}
	// ssh -G with ProxyCommand is fatal too.
	run = func(ctx context.Context, host string) (string, error) {
		return "hostname 1.2.3.4\nproxycommand nc %h %p\n", nil
	}
	if _, err := Resolve(ctx, "vps", run); !errors.Is(err, ErrProxyNotSupported) {
		t.Fatalf("proxycommand err = %v", err)
	}
	// ssh -G error is propagated.
	boom := errors.New("boom")
	run = func(ctx context.Context, host string) (string, error) { return "", boom }
	if _, err := Resolve(ctx, "vps", run); !errors.Is(err, boom) {
		t.Fatalf("ssh error = %v", err)
	}
}

func TestValidate(t *testing.T) {
	c := Defaults("linux", func(string) string { return "" })
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for empty host")
	}
	c.Host = "vps"
	if err := c.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	c.Keepalive = "nope"
	if err := c.Validate(); err == nil {
		t.Fatal("expected error for bad keepalive")
	}
}
