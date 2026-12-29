#!/bin/sh
# Local sshd + Docker-in-Docker rig for dockhop benchmarks, stress runs and CI.
#
#   scripts/remote-rig.sh up   [--name NAME] [--port PORT] [--alias ALIAS]
#   scripts/remote-rig.sh down [--name NAME] [--port PORT] [--alias ALIAS]
#
# `up` starts a privileged docker:dind container with an OpenSSH server
# (key-only auth, user "dev" in the docker group, MaxSessions 64) published on
# 127.0.0.1:PORT. It creates a throwaway ed25519 key at
# $HOME/.ssh/dockhop_remote_ed25519 when missing, adds a managed Host block to
# $HOME/.ssh/config, appends ALL host key types to $HOME/.ssh/known_hosts (a
# single type can produce a false "host key changed" error when the client
# negotiates another type), waits for dockerd inside the container and for
# `ssh ALIAS true` + `docker -H ssh://ALIAS version` to work. Exits non-zero
# (and removes the container) on failure.
#
# `down` removes the container, the managed config block and the known_hosts
# lines for [127.0.0.1]:PORT. Idempotent. The key file is left in place.
#
# Defaults: NAME and ALIAS = dockhop-remote, PORT = 2222. Environment
# DOCKHOP_RIG_NAME / DOCKHOP_RIG_PORT / DOCKHOP_RIG_ALIAS override defaults.
# Requires: docker, ssh, ssh-keygen, awk, grep. POSIX sh (set -eu).
set -eu

usage() {
    echo "usage: $0 up|down [--name NAME] [--port PORT] [--alias ALIAS]" >&2
    exit 2
}

die() {
    echo "remote-rig: $1" >&2
    exit 1
}

[ $# -ge 1 ] || usage
cmd="$1"
shift
case "$cmd" in
    up|down) ;;
    *) usage ;;
esac

name="${DOCKHOP_RIG_NAME:-dockhop-remote}"
port="${DOCKHOP_RIG_PORT:-2222}"
alias="${DOCKHOP_RIG_ALIAS:-dockhop-remote}"
while [ $# -ge 1 ]; do
    case "$1" in
        --name)  [ $# -ge 2 ] || usage; name="$2"; shift 2 ;;
        --port)  [ $# -ge 2 ] || usage; port="$2"; shift 2 ;;
        --alias) [ $# -ge 2 ] || usage; alias="$2"; shift 2 ;;
        *) usage ;;
    esac
done
case "$port" in
    ''|*[!0-9]*) usage ;;
esac

ssh_dir="$HOME/.ssh"
key="$ssh_dir/dockhop_remote_ed25519"
cfg="$ssh_dir/config"
kh="$ssh_dir/known_hosts"
hostpat="[127.0.0.1]:$port"
begin_marker="# >>> dockhop remote-rig >>>"
end_marker="# <<< dockhop remote-rig <<<"

# remove_block FILE BEGIN END: delete a managed marker block from FILE.
remove_block() {
    [ -f "$1" ] || return 0
    awk -v b="$2" -v e="$3" '
        $0 == b { skip = 1; next }
        $0 == e { skip = 0; next }
        !skip { print }
    ' "$1" > "$1.rig-tmp"
    mv "$1.rig-tmp" "$1"
}

# remove_known_host: drop known_hosts lines for [127.0.0.1]:PORT.
remove_known_host() {
    [ -f "$kh" ] || return 0
    grep -v -F "$hostpat " "$kh" > "$kh.rig-tmp" || true
    mv "$kh.rig-tmp" "$kh"
}

if [ "$cmd" = "down" ]; then
    command -v docker >/dev/null 2>&1 || die "docker CLI not found on PATH"
    if docker container inspect "$name" >/dev/null 2>&1; then
        docker rm -f "$name" >/dev/null || die "could not remove container $name"
    fi
    remove_block "$cfg" "$begin_marker" "$end_marker"
    remove_known_host
    echo "remote-rig: down (container=$name alias=$alias)"
    exit 0
fi

# --- up ---------------------------------------------------------------------
command -v docker >/dev/null 2>&1 || die "docker CLI not found on PATH"
command -v ssh >/dev/null 2>&1 || die "ssh not found on PATH"
command -v ssh-keygen >/dev/null 2>&1 || die "ssh-keygen not found on PATH"
command -v awk >/dev/null 2>&1 || die "awk not found on PATH"

if docker container inspect "$name" >/dev/null 2>&1; then
    die "container $name already exists; run '$0 down' first"
fi

fail() {
    echo "remote-rig: $1" >&2
    docker rm -f "$name" >/dev/null 2>&1 || true
    exit 1
}

mkdir -p "$ssh_dir"
chmod 700 "$ssh_dir"
if [ ! -f "$key" ]; then
    ssh-keygen -q -t ed25519 -N "" -C "dockhop-remote-rig" -f "$key" || die "ssh-keygen failed"
fi
pub="$(cat "$key.pub")"

docker run -d --privileged --name "$name" -p "127.0.0.1:$port:22" -e DOCKER_TLS_CERTDIR= docker:dind >/dev/null \
    || fail "docker run failed (is the Docker daemon running?)"

# Wait for dockerd inside the container.
i=0
until docker exec "$name" docker info >/dev/null 2>&1; do
    i=$((i + 1))
    [ "$i" -le 60 ] || fail "dockerd did not become ready inside $name within 60s"
    sleep 1
done

# OpenSSH server + the busybox image used by the run/stream checks.
docker exec "$name" sh -c 'apk add --no-cache openssh-server >/dev/null' \
    || fail "could not install openssh-server in $name (no network in the container?)"
if ! docker exec "$name" docker pull -q busybox >/dev/null 2>&1; then
    echo "remote-rig: warning: could not pull busybox inside $name; the first 'docker run busybox' will pull it or fail" >&2
fi

# User, key, sshd config, start sshd. The pubkey arrives on stdin.
printf '%s\n' "$pub" | docker exec -i "$name" sh -c '
set -e
adduser -D -s /bin/sh dev 2>/dev/null || true
grep -q "^docker:" /etc/group || addgroup -S docker 2>/dev/null || true
addgroup dev docker 2>/dev/null || true
mkdir -p /home/dev/.ssh /run/sshd
chmod 700 /home/dev/.ssh
cat > /home/dev/.ssh/authorized_keys
chmod 600 /home/dev/.ssh/authorized_keys
chown -R dev:dev /home/dev/.ssh
sed -i "s/^dev:!/dev:*:/" /etc/shadow
ssh-keygen -A >/dev/null
cat >> /etc/ssh/sshd_config <<EOF

# dockhop remote-rig
PasswordAuthentication no
PermitRootLogin no
PubkeyAuthentication yes
MaxSessions 64
EOF
/usr/sbin/sshd
' || fail "could not configure sshd in $name"

# Host keys: write every type, prefixed with [127.0.0.1]:PORT.
hostkeys="$(docker exec "$name" sh -c 'cat /etc/ssh/ssh_host_*_key.pub')" || fail "could not read host keys"
[ -f "$kh" ] || { touch "$kh"; chmod 600 "$kh"; }
remove_known_host
printf '%s\n' "$hostkeys" | while IFS= read -r line; do
    [ -n "$line" ] || continue
    printf '%s %s\n' "$hostpat" "$line" >> "$kh"
done

# Managed ssh config block.
[ -f "$cfg" ] || { touch "$cfg"; chmod 600 "$cfg"; }
remove_block "$cfg" "$begin_marker" "$end_marker"
{
    printf '%s\n' "$begin_marker"
    printf 'Host %s\n' "$alias"
    printf '  HostName 127.0.0.1\n'
    printf '  Port %s\n' "$port"
    printf '  User dev\n'
    printf '  IdentityFile %s\n' "$key"
    printf '  IdentitiesOnly yes\n'
    printf '%s\n' "$end_marker"
} >> "$cfg"

# Wait for ssh to answer, then prove docker works over the alias.
i=0
ok=0
while [ "$i" -lt 30 ]; do
    if ssh -o BatchMode=yes -o ConnectTimeout=3 "$alias" true >/dev/null 2>&1; then
        ok=1
        break
    fi
    i=$((i + 1))
    sleep 1
done
[ "$ok" -eq 1 ] || fail "ssh $alias did not become usable within 30s"

server="$(docker -H "ssh://$alias" version --format '{{.Server.Version}}' 2>/dev/null || true)"
[ -n "$server" ] || fail "docker over ssh://$alias failed (is user dev in the docker group?)"

echo "remote-rig: up (container=$name alias=$alias port=$port docker=$server)"
