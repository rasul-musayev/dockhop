# Installing and setting up dockhop (with an AI agent)

Two ways: do it yourself (commands below), or paste the prompt into an AI coding agent that has shell access to your local machine.

## Manual setup

1. Get the binary (no release binaries are published yet, so build it):

   ```sh
   go install github.com/rasul-musayev/dockhop/cmd/dockhop@latest
   # or from a clone:
   go build -o dockhop ./cmd/dockhop
   ```

2. Make sure you can `ssh <alias>` to the remote host non-interactively (key in ssh-agent or an unencrypted key file; no password prompt — dockhop cannot answer one).
3. Check the remote has a `docker` CLI: `ssh <alias> 'command -v docker && docker version --format "{{.Server.Version}}"'`.
4. Start and test:

   ```sh
   dockhop up --host <alias>
   # first time only, after verifying the fingerprint:
   dockhop up --host <alias> --accept-new-host-key
   ```

5. Use the printed `DOCKER_HOST=...` line (or `docker context create dockhop --docker host=<endpoint>` and `docker context use dockhop`), then `docker ps`.
6. `dockhop doctor` shows checks; `dockhop down` stops the daemon.

## AI-agent setup prompt

Copy everything in the block below into an agent that can run read-only commands on your machine (it is asked to inspect first and ask before changing anything):

```text
You are helping me set up dockhop (a local binary that proxies the Docker CLI to a remote Docker daemon over one SSH connection). Work in two phases. In phase 1 run only read-only checks on both machines; in phase 2 ask me for approval before running any command that changes state.

Phase 1 — inspect (read-only):
1. Local machine:
   - `dockhop version` (if missing: report it and stop after printing the install options: `go install github.com/rasul-musayev/dockhop/cmd/dockhop@latest` or `go build -o dockhop ./cmd/dockhop` from a clone; do not install without asking).
   - `ssh -G <alias>` — show hostname, user, port, identityfile, proxyjump, proxycommand. If proxyjump or proxycommand is set, stop: dockhop v0.1 does not support them. If the user is `root`, tell me that Docker access will be root-equivalent on the remote host.
   - `ssh-add -l` and whether SSH_AUTH_SOCK is set (on Windows, whether the `ssh-agent` service is running with `Get-Service ssh-agent`). On Windows the agent pipe is `\\.\pipe\openssh-ssh-agent`.
   - Whether the host key is present in `~/.ssh/known_hosts`: `ssh-keygen -F '<hostname>'` (or `ssh-keygen -F '<[hostname]:port>'` for a non-22 port). Do not accept an unknown key for me; if it is missing, show me what is missing and explain that the next step will need `--accept-new-host-key` after I verify the fingerprint.
   - `dockhop status` (is a daemon already running?).
2. Remote machine (over the existing ssh alias, read-only commands only):
   - `ssh <alias> 'command -v docker && docker version --format "{{.Server.Version}}"'` — confirm a docker CLI exists and reaches a daemon. If it does not, report the exact error; do not install anything.
   - `ssh <alias> 'docker context ls'` and `ssh <alias> 'echo DOCKER_HOST=$DOCKER_HOST'` — show which daemon the remote CLI uses non-interactively (relevant for rootless Docker).
   - `ssh <alias> 'sshd -T 2>/dev/null | grep -i maxsessions'` (if permitted) — report MaxSessions; default is 10.
   Do not edit any remote file, sshd config, authorized_keys or Docker config.

Phase 2 — after I approve:
1. If the host key is not in known_hosts: tell me the command will use `--accept-new-host-key`, which adds the host key to known_hosts, and ask me to confirm the fingerprint out of band first.
2. Run `dockhop up --host <alias>` (add `--accept-new-host-key` only if I approved it in step 1; add `--identity <file>` only if I named an unencrypted key file; never pass a passphrase or edit my ssh config).
3. If it fails, show the exact stderr and the last lines of the daemon log (`<state-dir>/dockhop.log`; `%LOCALAPPDATA%\dockhop\dockhop.log` on Windows, `~/.local/state/dockhop/dockhop.log` on Linux/macOS) and stop — do not retry with different auth or host-key flags on your own.
4. On success, show me the `endpoint:` and `DOCKER_HOST=` lines, run `docker -H <endpoint> ps` to verify, and run `dockhop doctor`.
5. Ask before running `docker context create dockhop --docker host=<endpoint>` / `docker context use dockhop` (it changes my active Docker context). Ask before `dockhop down`.

Things to never do: put passwords or key contents anywhere, use `ssh-keyscan` to blindly trust a host, disable host key checking, add `-o StrictHostKeyChecking=no` anywhere, edit `~/.ssh/config`, `authorized_keys` or `sshd_config`, or run privileged commands. If something is missing, report it and ask.
```

The prompt assumes `<alias>` is replaced by the SSH host alias you use. All commands it mentions are the ones documented in the [README](README.md), [docs/windows.md](docs/windows.md), [docs/rootless.md](docs/rootless.md) and [docs/security.md](docs/security.md).
