# dockhop

Reach a remote Docker daemon over **one** persistent SSH connection through a local endpoint that `DOCKER_HOST` and `docker context` understand.

![go](https://img.shields.io/badge/go-1.27.5-00ADD8)
![license](https://img.shields.io/badge/license-MIT-green)
![platform](https://img.shields.io/badge/platform-windows%20%7C%20linux%20%7C%20darwin-blue)
![version](https://img.shields.io/badge/version-v0.1-orange)

## Why

- **Native `ssh://` spawns an `ssh` process per dial.** Docker CLI's `connhelper` runs a fresh `ssh` for every HTTP connection. Docker tried SSH multiplexing in 2020 (docker/cli [#2132](https://github.com/docker/cli/pull/2132): `docker run` 4.37s → 2.38s) and reverted it because of CI flakiness ([#2303](https://github.com/docker/cli/pull/2303)). It never came back; `docker context ls` with an active `ssh://` context takes ~2.5s ([#2584](https://github.com/docker/cli/issues/2584)).
- **Windows is fragile.** Remote Docker over SSH on Windows breaks with `dial-stdio` / half-closer errors ([#4718](https://github.com/docker/cli/issues/4718)) and `docker login` over Win32-OpenSSH ([#4353](https://github.com/docker/cli/issues/4353)). ControlMaster workarounds are Unix-only.
- **[remote-dockerd](https://github.com/mertemr/remote-dockerd) is recipes only.** It is docs + OpenSSH config edits (ControlMaster), no binary, no Windows path, no reconnect.

## How it works

```
docker CLI / compose / buildx
        │  DOCKER_HOST = local endpoint
        ▼
  dockhop daemon (local process)
        │  ONE persistent SSH connection (keepalive, auto-reconnect)
        ▼
  remote sshd ──► docker system dial-stdio ──► remote dockerd
```

- `dockhop up` resolves the host once with `ssh -G`, writes `config.json`, and spawns a detached daemon (`dockhop serve`).
- The daemon holds one SSH connection and turns each accepted local connection into one SSH `session` channel running the constant command `docker system dial-stdio`. No process is spawned on either side per request besides the remote `docker` CLI call. HTTP (including hijacked `attach`/`exec`/`build` streams) flows end-to-end to the remote daemon.
- The local endpoint also serves a small control API on the same listener: `GET /_dockhop/status` (JSON state) and `POST /_dockhop/shutdown` (202, then stop). Any other `/_dockhop/*` path returns 404 and is never forwarded.
- Connection loss: keepalive every 15s (10s reply timeout) marks the connection dead; the next connection redials with backoff (250ms → 5s). In-flight streams fail.

## Requirements

- **Client:** nothing beyond the `dockhop` binary.
  - The local `ssh` binary is optional. If present, dockhop runs `ssh -G <host>` (5s timeout) to resolve hostname, user, port and `IdentityFile`s. If `ssh` is missing it falls back to parsing `[user@]host[:port]` and trying `~/.ssh/id_ed25519`, `id_ecdsa`, `id_rsa`.
- **Remote:** an SSH server (sshd) and a `docker` CLI that implements `docker system dial-stdio` (Docker 18.09+). dockhop does not check the remote Docker version; if the command fails it reports the exit status and the captured stderr (exit 127 → `docker not found on host`).
- **Remote sshd:** default `MaxSessions 10` limits how many concurrent Docker connections can be open at once; raise it in `sshd_config` for Compose/Buildx bursts (see [docs/pitfalls.md](docs/pitfalls.md)).

## Install

```sh
go install github.com/rasul-musayev/dockhop/cmd/dockhop@latest
```

Or build from source (Go 1.27.5 or newer):

```sh
go build -o dockhop ./cmd/dockhop
# optional: stamp version and commit
go build -ldflags "-X main.version=0.1.0 -X main.commit=$(git rev-parse --short HEAD)" -o dockhop ./cmd/dockhop
```

`dockhop version` prints `dockhop <version> (<commit>) <os>/<arch>`. A plain `go build` reports version `dev`, e.g. `dockhop dev windows/amd64`. Pre-built release binaries are **not yet published**; build from source.

## Quick start

```sh
dockhop up --host vps
```

The host alias is whatever you would pass to `ssh` (resolved with `ssh -G`). On success stdout is stable for scripts:

```
endpoint: npipe:////./pipe/dockhop
DOCKER_HOST=npipe:////./pipe/dockhop
```

(On Linux/macOS the endpoint is `unix:///home/<you>/.local/state/dockhop/docker.sock`.) If `--accept-new-host-key` was used, one line is printed before these:

```
accepted host key: ssh-ed25519 SHA256:… (203.0.113.5:22) added to /home/<you>/.ssh/known_hosts
```

Use the endpoint by exporting the printed line, or register a Docker context:

```sh
export DOCKER_HOST=unix:///home/<you>/.local/state/dockhop/docker.sock   # PowerShell: $env:DOCKER_HOST = "npipe:////./pipe/dockhop"
docker ps

docker context create dockhop --docker host=unix:///home/<you>/.local/state/dockhop/docker.sock
docker context use dockhop
docker ps
```

Inspect and stop:

```sh
dockhop status     # JSON status, exit 0 while the daemon answers
dockhop down       # graceful shutdown; removes state and socket file
```

If `up` cannot connect within `--wait` (default 15s) it exits 1, prints the last SSH error and leaves the daemon running to keep retrying.

## Commands

```
dockhop up     [--host H] [--listen URL] [--identity F] [--known-hosts F]
               [--accept-new-host-key] [--keepalive 15s] [--connect-timeout 10s]
               [--max-conns 64] [--state-dir D] [--wait 15s]
dockhop down   [--state-dir D] [--force]
dockhop status [--state-dir D]
dockhop doctor [--state-dir D] [--offline]
dockhop serve  [--state-dir D]          (hidden; same config flags as up are accepted but ignored)
dockhop version
```

Go's `flag` package accepts both `-flag` and `--flag`. `--help` prints usage and exits 0. Exit codes: `0` ok, `1` failure / not connected, `2` usage.

| Command | Flags | What it does |
|---|---|---|
| `up` | `--host H` (required unless set), `--listen URL`, `--identity F`, `--known-hosts F`, `--accept-new-host-key`, `--keepalive 15s`, `--connect-timeout 10s`, `--max-conns 64`, `--state-dir D`, `--wait 15s` | Resolve host, save `config.json`, start the daemon, wait until SSH is connected. Idempotent for the same host+endpoint. Refuses (`exit 1`) if a daemon for a different host or endpoint is running. |
| `down` | `--state-dir D`, `--force` | Sends `POST /_dockhop/shutdown`, waits up to 5s, falls back to killing the recorded PID. `--force` kills immediately. Exits 0 when nothing is running. |
| `status` | `--state-dir D` | Prints the daemon's status JSON. Exit 0 = daemon answering (SSH may still be disconnected, shown as `ssh.connected:false`), exit 1 = not running or stale. |
| `doctor` | `--state-dir D`, `--offline` | Prints `[ok]`/`[warn]`/`[fail]`/`[skip]` checks: state dir, config, live host resolution (diffed against cached), known_hosts fingerprints, daemon status, remote `docker` (skipped with `--offline`). Exits 1 if any check fails. Warns when the resolved remote user is `root`. |
| `serve` | hidden; `--state-dir D` | Runs the daemon in the foreground reading `config.json`. Logs to stderr. Normally spawned by `up`. |
| `version` | — | Prints `dockhop <version>[(<commit>)] <os>/<arch>`. |

### Environment variables

| Variable | Effect |
|---|---|
| `DOCKHOP_HOST` | Default for `--host` (applied by `up`) |
| `DOCKHOP_LISTEN` | Default for `--listen` (applied by `up`) |
| `DOCKHOP_STATE_DIR` | State directory for every command; `--state-dir` wins |

Precedence: **flag > environment > `config.json` > built-in default**. `up` merges the layers and persists the result to `config.json`; the daemon (`serve`) reads `config.json` only.

### State directory

| OS | Default state directory |
|---|---|
| Windows | `%LOCALAPPDATA%\dockhop` (fallback `%USERPROFILE%\AppData\Local\dockhop`) |
| Linux / macOS | `$XDG_STATE_HOME/dockhop`, else `~/.local/state/dockhop` |

Contents:

| File | Purpose |
|---|---|
| `config.json` | Persisted configuration (mode 0600, written atomically) |
| `daemon.json` | Running daemon: `pid`, `endpoint`, `host`, `started_at`, `version`, `log_file`; removed on clean exit |
| `docker.sock` | Default endpoint on Linux/macOS (mode 0600); removed on stop |
| `dockhop.log` | Daemon log (info level: start/stop, SSH connect/disconnect + error, shutdown). Rotated to `dockhop.log.old` by `up` when it exceeds 1 MB before spawning; one `.old` is kept. |

## Configuration

`config.json` (written by `up`; edit only while the daemon is stopped):

```json
{
  "version": 1,
  "host": "vps",
  "listen": "",
  "remote_command": "docker system dial-stdio",
  "identity": "",
  "known_hosts": "",
  "accept_new_host_key": false,
  "keepalive": "15s",
  "connect_timeout": "10s",
  "max_conns": 64,
  "resolved": {
    "hostname": "203.0.113.5",
    "port": 22,
    "user": "root",
    "identity_files": ["/home/u/.ssh/id_ed25519"],
    "proxy_jump": "",
    "proxy_command": ""
  }
}
```

- `listen` empty means the platform default endpoint at use time.
- `remote_command` has no CLI flag; it is fixed to `docker system dial-stdio` (non-empty is validated, but it is not a supported knob for other commands).
- `resolved` is the cached `ssh -G` result; `doctor` re-resolves live and warns when it differs.

`daemon.json` (written by the daemon, removed on exit):

```json
{"pid":4711,"endpoint":"npipe:////./pipe/dockhop","host":"vps","started_at":"2026-12-28T10:00:00Z","version":"0.1.0","log_file":"C:\\Users\\u\\AppData\\Local\\dockhop\\dockhop.log"}
```

`dockhop status` prints the control API response:

```json
{
  "version": "0.1.0",
  "pid": 4711,
  "endpoint": "npipe:////./pipe/dockhop",
  "host": "vps",
  "started_at": "2026-12-28T10:00:00Z",
  "ssh": {"connected": true, "since": "2026-12-28T10:00:01Z", "last_error": "", "reconnects": 0},
  "conns": {"active": 1, "total": 42, "max": 64},
  "log_file": "C:\\Users\\u\\AppData\\Local\\dockhop\\dockhop.log"
}
```

`ssh.accepted_host_key` appears as well after `--accept-new-host-key` accepted a key in this daemon's lifetime.

## Endpoints

| OS | Default `--listen` | Notes |
|---|---|---|
| Linux / macOS | `unix://<state-dir>/docker.sock` | mode 0600. A leftover socket file is unlinked only when nothing answers on it. |
| Windows | `npipe:////./pipe/dockhop` | Named pipe with an owner-only security descriptor (go-winio `D:P(A;;GA;;;OW)`). |
| Windows (opt-in) | `unix://C:/Users/<you>/AppData/Local/dockhop/docker.sock` | Forward slashes, drive letter required; `unix:///C:/...` is also accepted. Windows AF_UNIX paths have a ~108-byte limit. Verified with Docker CLI 29.2.1 against a mock API over SSH only for short paths, e.g. `unix://C:/Users/.../docker.sock`; the >108-byte failure was not exercised in tests. |

`--listen` grammar: `unix://<abs path>` or, on Windows only, `npipe:////./pipe/<name>`. Invalid values are rejected at `up`. The `DOCKER_HOST=` line printed by `up` is always the endpoint that was just verified.

## Authentication and host keys

- **Publickey only.** No password, no keyboard-interactive, no passphrase prompt (the daemon has no TTY).
- **Order:** ssh-agent first — `SSH_AUTH_SOCK` if set, otherwise on Windows the OpenSSH agent pipe `\\.\pipe\openssh-ssh-agent` (on Unix an unset `SSH_AUTH_SOCK` means no agent) — then `--identity` (single file, overrides ssh-config `IdentityFile`s) or the `IdentityFile`s resolved from `ssh -G`.
- **Key files must be unencrypted.** An encrypted key is skipped with: `key <file>: passphrase-protected; add to ssh-agent (ssh-add) and retry`. If nothing works the error lists every agent socket and key file that was tried.
- **Host keys:** strict `known_hosts` verification by default (`--known-hosts`, default `~/.ssh/known_hosts`). An unknown host is fatal: `host key for <host> (<addr>) not in <path> (<type> SHA256:…); pass --accept-new-host-key to trust it`. A missing `known_hosts` is not created unless `--accept-new-host-key` is given.
- **`--accept-new-host-key`** trusts an unknown host once: the key is appended to `known_hosts` (mode 0600), the SHA256 fingerprint is written to the log and printed by `up`. A **changed** key is always fatal, even with `--accept-new-host-key`: `host key for <host> (<addr>) changed: … possible MITM attack, or the host was reinstalled — remove the outdated entry from <path> and retry`.
- **Host resolution** uses `ssh -G <host>`, so `~/.ssh/config` aliases, `HostName`, `User`, `Port` and `IdentityFile` apply. **ProxyJump and ProxyCommand are not supported in v0.1** — `up` fails with `ProxyJump is set for <host>: not supported in v0.1; use a tunnel or drop ProxyJump`.

## Performance

**Mechanism.** One SSH handshake is paid at `up`. Each new HTTP connection from the Docker CLI opens one SSH session channel on the existing connection (≈ one round trip, no local process spawn) and runs `docker system dial-stdio` remotely.

**Measured — proxy in-process (Go benchmarks).** Against the in-process test SSH server (real SSH channels, no OS processes, Windows named pipe):

```
go test ./internal/proxy -run '^$' -bench 'BenchmarkProxy' -benchtime=200x -benchmem
BenchmarkProxyLatencySequential-8   200   386488 ns/op   171500 B/op   390 allocs/op
BenchmarkProxyConcurrent-8          200   477778 ns/op   173771 B/op   394 allocs/op
BenchmarkProxyStreamThroughput-8    200  8076335 ns/op  259.67 MB/s   3995057 B/op  1508 allocs/op
```

`BenchmarkOpenOverSSH` (one proxied stream open) measured 218 682–1 383 188 ns/op across noisy VM runs. Treat these as **0.2–1.4 ms per stream open and 260–280 MB/s for the byte pump**, not end-to-end numbers.

**Measured — real SSH host, local loopback rig (2026-12-29).** Windows 11 client (i5-1135G7), Go 1.27.5, Docker CLI 29.2.1; remote `dockhop-remote` = `docker:dind` container (dockerd 29.10.2) with OpenSSH 10.6p2 on `127.0.0.1:2222`. **RTT ≈ 0: this measures proxy overhead, not WAN latency.**

| Scenario (canonical run, N as noted) | native `ssh://` | dockhop | dockhop gain |
| --- | --- | --- | ---: |
| sequential `docker ps`, N=50 | p50 128.9 / p90 176.5 / p99 223.0 ms | p50 54.1 / p90 64.2 / p99 74.4 ms | 2.4× p50, 2.8× p90, 3.0× p99 |
| 20 parallel `docker ps`, 3 rounds | median 1353 ms (0/60 failed) | median 718 ms (0/60 failed) | 1.9× |
| `docker run --rm busybox true` ×10 | p50 610 ms / p90 775 ms | p50 370 ms / p90 397 ms | 1.65× p50 |
| stream 5 MB (`head -c 5000000 /dev/zero`, includes container start) | p50 831 ms ≈ 5.7 MiB/s | p50 527 ms ≈ 9.1 MiB/s | 1.6× |
| reconnect after sshd restart (300 ms outage included) | 519 ms, 2 attempts (first: connection closed) | 862 ms, 1 attempt, `reconnects` 0→1 | 0.60× |
| `docker context ls` ×10 (client-side, no daemon traffic) | p50 34 ms | p50 39 ms | ≈ parity |

Across 8 native Windows runs that day the sequential p50 was 118–215 ms for `ssh://` and 52–109 ms for dockhop; the other sections were qualitatively the same every run, and dockhop's reconnect after the sshd restart was 853–900 ms in all of them. Full raw numbers, method and caveats: [bench/README.md](bench/README.md) and [bench/results/2026-12-29-local-rig.json](bench/results/2026-12-29-local-rig.json).

The numbers below are **targets** from research, not results (only loopback has been measured; a WAN host has not):

| Scenario | Comparison | Target (p50 of 20 `docker ps`, LAN RTT 1–5 ms) |
|---|---|---|
| Linux/macOS, no ControlMaster (default) | native `ssh://` | ≥ 2× faster end-to-end |
| Linux/macOS, ControlMaster on | native `ssh://` (~130 ms baseline) | ≤ 100 ms, at least parity |
| Windows client | native `ssh://` context | ≤ 150 ms, no `ssh.exe` on PATH |
| Extra HTTP connection in one process (Compose/Buildx) | per new connection | ≤ 10 ms added |
| Recovery after sleep / network drop | native hang until `ssh -O exit` | first command succeeds ≤ 2 s, no manual step |

**Measure it yourself** (requires non-interactive SSH auth to the host, `docker` on PATH, a built `dockhop`; writes JSON reports to `.team/bench/`):

```powershell
.\scripts\bench.ps1  <ssh-host> [count] [-Dockhop <path>] [-OutDir <dir>]
.\scripts\stress.ps1 <ssh-host> [count] [-RigContainer <name>] [-SkipContext]
```

```sh
scripts/bench.sh  <ssh-host> [count] [out-dir]
scripts/stress.sh <ssh-host> [count] [out-dir]    # RIG_CONTAINER=<name> enables the reconnect section
scripts/remote-rig.sh up|down                     # throwaway docker:dind + sshd rig on 127.0.0.1:2222
```

`bench.*` measures sequential `docker ps` per side (default 20 samples; the runs above used 50). `stress.*` (default 50 samples) measures sequential latency (p50/p90/p99), 20 parallel `docker ps`, `docker run --rm busybox true` ×10, a 5 MB stream, reconnect after an sshd restart (needs `-RigContainer` / `RIG_CONTAINER`, kills and restarts sshd inside that container) and `docker context ls`. Any section that cannot run is recorded as `{"status":"not run","reason":...}` instead of invented data. `remote-rig.sh` creates/removes a `docker:dind` container with an OpenSSH server, a throwaway key in `~/.ssh`, a managed `~/.ssh/config` block and all host key types in `known_hosts`; it was syntax-checked and helper-tested in busybox, not yet run end-to-end on a clean machine. `stress.sh` has been run end-to-end only under Git Bash on Windows (its absolute times are inflated by MSYS forks; the Linux/macOS path is untested). Neither stress script stops a daemon that was already running before it started.

## Comparison

| | Native `ssh://` context | dockhop v0.1 | remote-dockerd | manual `ssh -L` / socket forward |
|---|---|---|---|---|
| What you run | Docker CLI + OpenSSH | one Go binary | nothing (recipes) | OpenSSH + manual flags |
| Persistent connection | only with ControlMaster (Unix) | built in | via ControlMaster | one forward |
| Windows client | broken/fragile (#4718, #4353; ControlMaster N/A) | first-class (named pipe default) | no guidance | manual |
| Remote requirement | `docker` CLI + sshd | `docker` CLI + sshd | `docker` CLI + sshd edits | sshd only |
| Local `DOCKER_HOST` socket | no | yes, printed and managed | no | yes, manual lifecycle |
| Auto-reconnect | no | yes (keepalive + lazy redial) | no | no, tunnel dies |
| ProxyJump | yes | **no** (fatal error) | yes (via ssh config) | yes (via ssh) |

## Security

dockhop stores no secrets: `config.json` holds paths and flags only, the state directory is created 0700 and files 0600 on Unix, and the Windows named pipe is owner-only. Host keys are verified strictly against `known_hosts`; there is no "ignore host key" switch. dockhop never requests SSH agent forwarding, never interpolates user input into the remote command (it is the constant `docker system dial-stdio`), and never escalates privileges.

**The SSH user's access is the ceiling — and if the remote Docker daemon is rootful, Docker access is root on the remote host.** `dockhop doctor` warns when the resolved remote user is `root`. See [docs/security.md](docs/security.md) for the threat model and hardening checklist, and [docs/rootless.md](docs/rootless.md) for rootless Docker on the remote.

## Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `host key for <host> (<addr>) not in <path> (…)` | First connection or `known_hosts` missing. Verify the fingerprint out of band, then re-run with `--accept-new-host-key` or add the key with `ssh-keyscan` / an `ssh` login. |
| `host key for <host> (<addr>) changed: … possible MITM attack, or the host was reinstalled` | The server key differs from `known_hosts`. If the host was rebuilt, remove the outdated line from `known_hosts` and retry. |
| `key <file>: passphrase-protected; add to ssh-agent (ssh-add) and retry` | Encrypted key files are not supported. Add the key to ssh-agent and drop `--identity`, or use an unencrypted key. |
| `ssh authentication failed for <user>@<addr>: tried …` / `no usable auth methods (publickey only): …` | The message lists every agent socket (present/absent) and key file tried. Check the remote `authorized_keys` and that the agent has the key loaded. |
| `docker not found on host (…): remote \`docker system dial-stdio\` exited 127` | No `docker` CLI for the remote user in a non-interactive SSH session. Install it or fix the remote `PATH`. |
| … `(remote sshd MaxSessions limit? raise MaxSessions in sshd_config)` | More concurrent Docker connections than sshd allows (OpenSSH default `MaxSessions 10`). Raise `MaxSessions` on the remote. |
| `endpoint busy: <endpoint> (owned by pid N); set --listen or stop that process` | Another daemon (or a live dockhop daemon for another host) owns the endpoint. `dockhop down`, or pick `--listen npipe:////./pipe/<name>` / `unix://<path>`. |
| `dockhop: stale state: daemon pid N (<host>) is not answering on <endpoint>` | The daemon crashed or was killed. `dockhop up` restarts fresh; `dockhop down` cleans up. `status` exits 1. |
| `dockhop: not running` | `status` exits 1, `down` exits 0. Run `dockhop up --host <host>`. |
| `dockhop up: not connected after 15s: <last_error>` | The daemon is up but SSH did not connect in time (network down, bad auth). The daemon keeps retrying; check `dockhop status` and `--wait`. |
| `dockhop up: a daemon for <host> is already running at <endpoint>; run \`dockhop down\` first` | `up` with a different host or endpoint while a daemon is running. Stop it first. |
| `docker` ignores the endpoint | Precedence: explicit `-H`/`DOCKER_HOST` beats the active `docker context`. Run `docker context use dockhop` (or `default`) and check `docker context ls`. |
| `invalid unix endpoint …: on Windows use unix://C:/path/docker.sock` / `use forward slashes` | Windows `--listen unix://` needs a drive letter and forward slashes; keep the path short (see the 108-byte limit above), or use the default named pipe. |
| `daemon.json: invalid character …` from `status`/`down` (exit 1) | Corrupt `daemon.json` (e.g. power loss mid-write). Known limitation: dockhop leaves the file in place. Stop any `dockhop` process, delete `<state-dir>\daemon.json` and the socket file, then `dockhop up`. |
| `up` after changing flags while a daemon is healthy | Known v0.1 behaviour: `up` for the same host/endpoint reports success without restarting, so changed flags (e.g. `--max-conns`, `--keepalive`) take effect only after `dockhop down` and `dockhop up`. |

## Status / limitations (v0.1) — known gaps

**Verified in this release** (Windows 11, Go 1.27.5, Docker CLI 29.2.1): 74 tests + 4 benchmarks green in ~10 s (`go test ./...`), `go vet` clean, `govulncheck` reports no vulnerabilities, cross-builds for `linux/amd64` and `darwin/arm64`, the real Docker CLI talking to the endpoint through the in-process SSH test server over both the default named pipe and an opt-in unix socket, and — on 2026-12-29 — the real host runs in the Performance section against `docker:dind` + OpenSSH 10.6p2 on a loopback rig (50 sequential `docker ps`, 20 parallel, `docker run`, 5 MB stream, sshd-restart reconnect). Keepalive/reconnect, `MaxSessions` back-pressure and all stress tests were exercised against a real `sshd` there.

**Not verified or not implemented — read before relying on it:**

| Gap | What it means today |
| --- | --- |
| Host key type mismatch is a false "changed" error | Verified 2026-12-29: if `known_hosts` has only one host key type (what a normal interactive `ssh` login adds), dockhop's handshake can negotiate a different type the server offers (in the rig: `ecdsa-sha2-nistp256`) and fails fatally with `host key … changed: got ecdsa-sha2-nistp256 …, known_hosts has ssh-ed25519 …` — two different valid keys, not a MITM. Workaround: add every host key type, e.g. `ssh-keyscan -p 2222 127.0.0.1 >> ~/.ssh/known_hosts` (what `scripts/remote-rig.sh` does). |
| Only a loopback rig has been measured | Real host + real `sshd` were tested only on `127.0.0.1` (RTT ≈ 0, local Docker Desktop, Windows 11 client). No WAN host, no Linux/macOS client run, no rootless Docker on a real host. With sshd at its default `MaxSessions 10`, 20 parallel `docker ps` still all succeeded (channel opens are retried; the cap costs latency, not errors). |
| Reconnect is not faster than `ssh` on loopback | After an sshd restart dockhop recovered in 0.85–0.9 s (one reconnect) vs 0.49–0.55 s for a fresh `ssh://` login; both needed no manual step. On a WAN link the comparison is untested. |
| `remote-rig.sh` not run end-to-end | `scripts/remote-rig.sh` was syntax-checked (`sh -n`), and its `awk`/`known_hosts` helpers were run in busybox, but the script has not provisioned a rig from scratch on a clean machine. The rig used here was created manually. |
| `-race` not run | The build host has no cgo/gcc toolchain. |
| Linux/macOS not executed | Those targets are cross-compiled and vetted only. Unix `0700`/`0600` permission assertions are skipped on Windows; `scripts/stress.sh` was run end-to-end only under Git Bash (MSYS forks inflate its absolute times), never on Linux/macOS. |
| ssh config host-key options not read | `StrictHostKeyChecking` and `UserKnownHostsFile` from `~/.ssh/config` are ignored; dockhop checks `--known-hosts` strictly (see [docs/security.md](docs/security.md)). |
| Windows AF_UNIX path limit | The 108-byte path limit was not exercised; the named pipe is the default and the only endpoint verified with the real Docker CLI on Windows. |
| Corrupt `daemon.json` | `status` and `down` exit 1 and leave the file in place; delete it manually (see Troubleshooting). |
| `up` on a healthy daemon | Does not restart it when flags change (`down` then `up`). It re-prints the accepted-host-key line if a key was accepted earlier in that daemon's lifetime. |
| No ProxyJump / ProxyCommand | Fatally rejected at `up`; put a tunnel in front instead. |
| No password or keyboard-interactive auth | No passphrase prompts either — encrypted keys must be loaded in ssh-agent. |
| One host per state directory | No profiles or multi-host config; use `--state-dir` for a second host. |
| No CI, no release binaries | Install with `go install` or build from source. |

## Documentation

- [INSTALL.md](INSTALL.md) — step-by-step setup, including a prompt for AI coding agents
- [docs/windows.md](docs/windows.md) — Windows client guide (named pipe, ssh-agent service, PowerShell)
- [docs/rootless.md](docs/rootless.md) — remote with rootless Docker / rootless Podman
- [docs/security.md](docs/security.md) — threat model and hardening
- [docs/pitfalls.md](docs/pitfalls.md) — what behaves differently with a remote daemon

## License

MIT — see [LICENSE](LICENSE).

Acknowledgements: inspired by [mertemr/remote-dockerd](https://github.com/mertemr/remote-dockerd) (recipes for remote Docker over SSH). Behaviour facts about Docker CLI's `ssh://` connection helper, the 2020 multiplexing revert and Windows issues come from the linked docker/cli issues and PRs.
