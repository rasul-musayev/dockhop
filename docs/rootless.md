# Rootless Docker / rootless Podman on the remote

dockhop does not talk to a daemon socket directly. It runs one fixed command on the remote side:

```
docker system dial-stdio
```

That command is the remote `docker` CLI, and it connects to **whatever daemon that CLI is configured for**. So the remote requirement is not "dockhop knows the socket path" — it is "the remote user's `docker` CLI selects the right daemon when run non-interactively over SSH".

## How the remote `docker` CLI chooses a daemon

In order of precedence (Docker CLI behaviour, as documented upstream):

1. `DOCKER_HOST` in the environment of the SSH session.
2. The active Docker **context** (stored in the remote user's `~/.docker/contexts` and `~/.docker/config.json`), e.g. `docker context use rootless`.
3. The default socket `/var/run/docker.sock` (rootful).

For rootless Docker, `dockerd-rootless-setuptool.sh install` typically creates a `rootless` context for the user and prints instructions for `DOCKER_HOST=unix:///run/user/<uid>/docker.sock`. For rootless Podman, `podman system service` exposes a Docker-compatible socket and `podman system connection add` / `DOCKER_HOST` points the Docker CLI at it.

## What to do on the remote host

Pick **one** of these:

- **Use a Docker context (recommended for non-interactive SSH).** Contexts are files in the user's home and do not depend on shell startup files:

  ```sh
  docker context use rootless
  docker context ls        # the `*` marks the active context
  ```

  Because the context is read from `~/.docker`, it applies to the non-interactive `exec` that dockhop triggers, regardless of shell rc files.

- **Set `DOCKER_HOST` in the remote session environment.** Non-interactive SSH commands do not load `~/.bashrc` / `~/.zshrc` in most shells, so exporting `DOCKER_HOST` there usually has **no effect**. If you must use the variable, sshd can read `~/.ssh/environment` when `PermitUserEnvironment yes` is set in `sshd_config` (and sshd is reloaded). That setting weakens sshd's environment isolation; prefer the context.

- **Check what the remote CLI actually uses**, from your local machine:

  ```sh
  ssh vps 'docker context ls; echo "DOCKER_HOST=$DOCKER_HOST"; docker version --format "{{.Server.Version}}"'
  ```

  `docker version` must reach a server; if it prints only the client half and an error, the remote CLI is not pointed at the rootless daemon in a non-interactive session. `dockhop doctor` also runs `command -v docker` on the remote (unless `--offline`) and reports the path found, but it does not check which daemon that CLI talks to.

Then start dockhop as usual — no special flag is needed:

```sh
dockhop up --host vps
```

## Not verified in this release

- There was no reachable remote SSH host during build/QA, so non-interactive `docker system dial-stdio` against a real rootless Docker or rootless Podman daemon was **not tested**. The `dial-stdio` behaviour above is the Docker CLI's documented behaviour and the tests only exercised the in-process test SSH server with a mock Docker API.
- Whether a given sshd configuration reads `~/.ssh/environment` in your setup was not tested here.
- Rootless Podman's Docker-compatible socket (`podman system service`) was not tested with dockhop. dockhop runs the `docker` command; make sure a `docker` CLI is installed on the remote and pointed at the Podman socket.
- If the remote CLI is pointed at a rootless daemon, remember that container port publishing, bind mounts and image storage are all in that daemon's namespace and filesystem view (see [pitfalls.md](pitfalls.md)).

## Security note

Rootless Docker makes Docker access *not* host root (it maps to your unprivileged user, with user-namespace caveats). It is the safer remote setup. Whichever daemon the remote CLI selects is the one the SSH user can control; see [security.md](security.md).
