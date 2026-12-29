# Security

## Threat model

- **The SSH user is the ceiling.** dockhop authenticates to the remote host as an SSH user (from `--host user@host` or ssh-config `User`). Whatever that user can do, a local process that can reach the dockhop endpoint can effectively do through Docker (run containers, mount host paths, and so on).
- **Rootful Docker = root on the remote host.** If the remote `docker` CLI talks to a rootful daemon (the default `/var/run/docker.sock`), Docker access is equivalent to root on that host. `dockhop doctor` prints `[warn] remote user: resolved user is root: Docker access is root-equivalent on the remote host` when the resolved user is `root`. Prefer a dedicated non-root user with rootless Docker — see [rootless.md](rootless.md).
- **Local endpoint = local API access.** Anyone who can connect to the endpoint (Unix socket or Windows named pipe) can use the remote daemon with the SSH user's rights. dockhop binds the endpoint for the current user only: Unix socket mode 0600 inside a 0700 state directory (Unix), Windows named pipe with the owner-only security descriptor `D:P(A;;GA;;;OW)`. The local endpoint also answers `/_dockhop/status` and `/_dockhop/shutdown`; both require access to the endpoint.
- **Stolen SSH key.** dockhop adds no credential store: a stolen key or a running ssh-agent with the key loaded is enough to connect, exactly as with `ssh`.

## Host key verification

- **Strict by default.** The daemon verifies the host key against `--known-hosts` (default `~/.ssh/known_hosts`) using strict checking. Note: `ssh` options in `~/.ssh/config` such as `StrictHostKeyChecking` and `UserKnownHostsFile` are **not** read for verification — only `ssh -G` is used, to resolve hostname, user, port and identity files; the known_hosts path is dockhop's own flag/default. If `known_hosts` is missing and `--accept-new-host-key` is off, every host is treated as unknown and the connection fails.
- **Unknown host:** fatal error with the key type and SHA256 fingerprint, e.g. `host key for vps (203.0.113.5:22) not in /home/u/.ssh/known_hosts (ssh-ed25519 SHA256:…)`. `up` exits 1; the daemon stops.
- **Changed host key:** always fatal, even with `--accept-new-host-key`: `host key for vps (203.0.113.5:22) changed: got …, known_hosts has …; possible MITM attack, or the host was reinstalled — remove the outdated entry from <path> and retry`.
- **`--accept-new-host-key` (TOFU).** For an unknown host only, the key is appended to `known_hosts` (created with mode 0600 if missing) and the connection continues. The fingerprint is written to the log and printed to `up` stdout as `accepted host key: ssh-ed25519 SHA256:… (addr) added to <path>`. **Verify that fingerprint against the server out of band** (provider console, `ssh-keyscan` compared with a known value) before trusting it. Subsequent connections are strict; the key is never silently replaced.
- The callback uses the `golang.org/x/crypto/ssh/knownhosts` package. Hashed host names (`|1|…`) in an existing `known_hosts` are handled by that package; new entries are written as `[host]:port` lines for non-22 ports.
- **No insecure mode.** There is no flag to skip host key verification.

## Authentication material

- **Publickey only.** Password and keyboard-interactive auth are not offered.
- **ssh-agent first.** The daemon tries the agent before key files: `SSH_AUTH_SOCK` if set, otherwise on Windows `\\.\pipe\openssh-ssh-agent` (on Unix an unset `SSH_AUTH_SOCK` means no agent is tried). The agent keeps the key (and any passphrase) inside the agent process; dockhop only asks it to sign.
- **Key files are read directly and must be unencrypted.** `--identity <file>` (one file, overrides ssh-config `IdentityFile`s) or the `IdentityFile` list from `ssh -G` are read and parsed by the daemon with `ssh.ParsePrivateKey`. An encrypted file is skipped with `key <file>: passphrase-protected; add to ssh-agent (ssh-add) and retry`. Prefer the agent when the key has a passphrase.
- Key file paths are stored in `config.json` (when given with `--identity`/`--known-hosts`); no key material, passphrase or token is stored anywhere.
- The agent is a local socket/pipe; its protection is up to the agent (on Windows, the `ssh-agent` service runs per-user). Do not point `SSH_AUTH_SOCK` at an agent shared with other users.

## What dockhop never does

- **No agent forwarding** (`ForwardAgent`/auth-agent forwarding requests are never made to the remote).
- **No remote command interpolation.** The remote command is the constant `docker system dial-stdio` from `config.json`'s `remote_command`. Host names, user input and HTTP request contents are never part of a command line or shell string; the SSH client requests `exec` with that fixed command.
- **No port forwarding** (no `direct-tcpip` or streamlocal forwarding channels).
- **No secrets stored**: `config.json` and `daemon.json` contain paths, flags and runtime state only.
- **No privilege escalation**, no `sudo`, no writing to the remote host.
- **No auto-editing** of `~/.ssh/config`, `~/.docker/config.json` or Docker contexts.
- **No request logging**: the log carries lifecycle and connection events, not HTTP bodies or headers.

## Local state files

| Item | Unix | Windows |
|---|---|---|
| State directory | created 0700 | created with default user ACL (per-user profile directory `%LOCALAPPDATA%\dockhop`) |
| `config.json` | 0600, atomic (temp file + rename) | written to a temp file then renamed; mode bits are not enforced by Windows |
| `daemon.json` | 0600, atomic | same |
| Endpoint socket | `chmod 0600` after bind | named pipe SDDL `D:P(A;;GA;;;OW)` — owner only |
| Log `dockhop.log` | created by the daemon under the state directory | same |

The 0700/0600 modes are set through Go's `os` calls; the permission assertions in the test suite run only on Unix (not executed on Windows in this release). Keep the state directory on a local, non-shared disk.

## Remote hardening checklist

- **Use a dedicated non-root SSH user** for Docker access, not `root`. Use rootless Docker for that user where possible ([rootless.md](rootless.md)) so Docker access is not host root.
- **Do not use `command="..."` in `authorized_keys` to restrict the key.** A forced command replaces the requested command, so it would break `docker system dial-stdio` (and dockhop would fail to connect). If you need to force a command, you would have to make it run `docker system dial-stdio` itself — untested with dockhop in this release.
- **Restrict who can log in:** sshd `AllowUsers` / `AllowGroups`, `PermitRootLogin no`, key-only auth (`PasswordAuthentication no`, `KbdInteractiveAuthentication no`). dockhop only needs publickey auth.
- **Raise `MaxSessions` consciously.** OpenSSH defaults to 10 concurrent sessions per connection; dockhop opens one session per concurrent Docker connection (default cap 64). Raise it in `sshd_config` for Compose/Buildx workloads, or lower `--max-conns` to match.
- **Firewall the SSH port** to known addresses or put it behind a VPN / tunnel; dockhop does not add transport security of its own — it relies on SSH.
- **Protect the remote Docker socket** as you would any root-equivalent API. Do not expose `dockerd` on TCP.
- **Keep `known_hosts` verified** and review `dockhop doctor` output after the host changes.
- **Client machine:** the daemon runs as your local user and reads your SSH keys/agent; treat the state directory and the endpoint as credentials.
