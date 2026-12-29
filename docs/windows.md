# Windows client guide

dockhop targets Windows as a first-class client: the default endpoint is a named pipe, the same kind Docker Desktop uses, so the Docker CLI on Windows can use it through `DOCKER_HOST` or a context.

## Requirements

- Windows 10/11, amd64 or arm64. A built `dockhop.exe` (see the [README](../README.md#install)).
- A remote Linux host with sshd and a `docker` CLI that supports `docker system dial-stdio` (Docker 18.09+).
- On the Windows client: either the Windows OpenSSH client (`ssh.exe`, for `ssh -G` host resolution and `~/.ssh/config`) or no `ssh` at all (dockhop then falls back to `[user@]host[:port]` and `~/.ssh/id_*`). Either way, a key in the Windows OpenSSH agent or an unencrypted key file.

## 1. Load your key into the Windows ssh-agent

Windows OpenSSH ships an `ssh-agent` service. In an **Administrator** PowerShell (one-time):

```powershell
Set-Service ssh-agent -StartupType Automatic
Start-Service ssh-agent
```

Then, as your normal user:

```powershell
ssh-add $env:USERPROFILE\.ssh\id_ed25519
ssh-add -l
```

These are the standard Windows OpenSSH agent commands; they were not executed while writing this guide (the build/test host had no agent service configured for the documentation run). dockhop looks for the agent at `SSH_AUTH_SOCK` if set, otherwise at `\\.\pipe\openssh-ssh-agent`, which is the pipe the Windows `ssh-agent` service creates.

## 2. Host alias

dockhop resolves `--host` with `ssh -G <host>` (5 s timeout) and uses `HostName`, `User`, `Port` and `IdentityFile` from the result. So a normal `%USERPROFILE%\.ssh\config` entry works:

```
Host vps
    HostName 203.0.113.5
    User deploy
    IdentityFile ~/.ssh/id_ed25519
```

Verify the resolution on Windows with the real OpenSSH client:

```powershell
ssh -G vps | Select-String -Pattern '^(hostname|user|port|identityfile|proxyjump) '
```

- `ProxyJump` / `ProxyCommand` must not be set for this host: dockhop v0.1 rejects them at `up` with `ProxyJump is set for vps: not supported in v0.1; use a tunnel or drop ProxyJump`.
- If `ssh.exe` is not on `PATH`, dockhop falls back to parsing `[user@]host[:port]` and trying `%USERPROFILE%\.ssh\id_ed25519`, `id_ecdsa`, `id_rsa`. `dockhop doctor` reports the resolution source (`via ssh -G` or `via fallback`).
- `StrictHostKeyChecking` / `UserKnownHostsFile` from the ssh config are not used for verification; dockhop checks `--known-hosts` (default `%USERPROFILE%\.ssh\known_hosts`) strictly.

## 3. Start

```powershell
.\dockhop.exe up --host vps --accept-new-host-key   # first time only, after verifying the fingerprint
```

Output:

```
accepted host key: ssh-ed25519 SHA256:… (203.0.113.5:22) added to C:\Users\<you>\.ssh\known_hosts
endpoint: npipe:////./pipe/dockhop
DOCKER_HOST=npipe:////./pipe/dockhop
```

In PowerShell, set the variable for the current session exactly as printed:

```powershell
$env:DOCKER_HOST = 'npipe:////./pipe/dockhop'
docker ps
```

Use single quotes: the endpoint has no `$` to expand, and single quotes keep the four slashes intact. If you prefer a Docker context:

```powershell
docker context create dockhop --docker host=npipe:////./pipe/dockhop
docker context use dockhop
docker ps
```

Notes:

- The endpoint is a local named pipe (`\\.\pipe\dockhop`), shared machine-wide by name. The pipe's security descriptor is owner-only, so another user on the same machine cannot use it; if a second user needs their own, pass `--listen npipe:////./pipe/dockhop-<name>` or `--listen unix://C:/...`.
- `docker context use` writes to `%USERPROFILE%\.docker`; a `DOCKER_HOST` environment variable or `-H` takes precedence over the active context.
- State directory: `%LOCALAPPDATA%\dockhop` (override with `--state-dir` or `DOCKHOP_STATE_DIR`). It holds `config.json`, `daemon.json`, `dockhop.log` (rotated to `dockhop.log.old` above 1 MB).
- Check and stop:

```powershell
.\dockhop.exe status
.\dockhop.exe doctor
.\dockhop.exe down
```

## 4. Optional: Unix socket endpoint on Windows

Docker CLI 29.2.1 on Windows can dial an AF_UNIX path. dockhop supports this as an **opt-in**:

```powershell
.\dockhop.exe up --host vps --listen unix://C:/Users/<you>/AppData/Local/dockhop/docker.sock
```

Rules (enforced by `--listen` parsing):

- Forward slashes only; a drive letter is required (`unix://C:/...` or `unix:///C:/...`; backslashes are rejected with `use forward slashes`).
- Windows AF_UNIX socket paths have a ~108-byte limit. Keep the path short (a long user name or deep folder can exceed it). The limit itself was **not exercised** in this release's tests; the supported default is the named pipe.
- In this release's integration test (T6), Docker CLI 29.2.1 completed `docker version` over both `npipe:////./pipe/dockhop-it-…` and a short `unix://C:/Users/.../docker.sock` endpoint, against the in-process test SSH server and a mock Docker API — not against a real remote host.

## Troubleshooting (Windows)

| Symptom | Fix |
|---|---|
| `ssh authentication failed for …: tried agent \\.\pipe\openssh-ssh-agent (unavailable: …); key …: passphrase-protected; add to ssh-agent (ssh-add) and retry` | Start the `ssh-agent` service and `ssh-add` the key, or use an unencrypted key file. The error lists every source tried. |
| `host key for vps (…) not in C:\Users\…\.ssh\known_hosts (…)` | Verify the fingerprint, then re-run `up` with `--accept-new-host-key`, or add the host with `ssh vps` first. |
| `invalid unix endpoint "…": on Windows use unix://C:/path/docker.sock` / `use forward slashes` | Use `unix://C:/...` with forward slashes, or drop `--listen` to use the named pipe. |
| `endpoint busy: \\.\pipe\dockhop …` | Another dockhop daemon (possibly for another host) owns the pipe. `dockhop down`; if it is a daemon for another host, pass `--listen npipe:////./pipe/<other-name>`. |
| `docker` still talks to Docker Desktop | `DOCKER_HOST` / `-H` beats the active context; `docker context use dockhop` switches the context. Check `docker context ls`. |
| `up` works but `status` says `ssh.connected: false` | The SSH connection dropped (sleep, VPN). The daemon redials on the next request; `last_error` shows why. See [pitfalls.md](pitfalls.md). |
| `status`/`down` says `daemon.json: invalid character …` (exit 1) | Corrupt `daemon.json`. Known limitation: the file is left in place. Stop any `dockhop` process, delete `%LOCALAPPDATA%\dockhop\daemon.json`, then `dockhop up`. |
