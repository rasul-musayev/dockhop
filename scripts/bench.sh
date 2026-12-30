#!/usr/bin/env bash
# Measures `docker ps` wall time against an SSH host, once over plain `ssh://`
# and once through dockhop, and writes JSON result files to .team/bench/.
#
# Usage: scripts/bench.sh <ssh-host> [count] [out-dir]
#   <ssh-host>  host alias understood by `ssh` / `docker -H ssh://<host>`
#   [count]     timed iterations per scenario (default 20)
#
# Prerequisites: non-interactive SSH auth to the host (ssh-agent or a key
# without passphrase), a `docker` CLI on PATH and a built `dockhop` binary
# (DOCKHOP_BIN, or on PATH).
#
# Each scenario runs 2 warm-up calls, then `count` timed `docker ps` calls.
# Output: one JSON object per scenario written to .team/bench/ and printed to
# stdout: {scenario,n,p50_ms,p90_ms,os,client_version,remote,dockhop_version}.
# Percentiles use nearest-rank on the sorted samples.
#
# If docker, dockhop or the remote host is unavailable the script prints
# "not run: <reason>" and exits 2. It never fabricates numbers.
set -u

usage() {
    echo "usage: $0 <ssh-host> [count] [out-dir]" >&2
    exit 2
}

notrun() {
    echo "not run: $1"
    exit 2
}

[ $# -ge 1 ] || usage
host="$1"
[ -n "$host" ] || usage
count="${2:-20}"
case "$count" in
    ''|*[!0-9]*) usage ;;
esac
[ "$count" -ge 1 ] || usage

script_dir="$(cd "$(dirname "$0")" && pwd)"
out_dir="${3:-$script_dir/../.team/bench}"

command -v docker >/dev/null 2>&1 || notrun "docker CLI not found on PATH"
docker_path="$(command -v docker)"

if [ -n "${DOCKHOP_BIN:-}" ]; then
    dockhop_path="$DOCKHOP_BIN"
    [ -x "$dockhop_path" ] || notrun "dockhop binary not executable at $DOCKHOP_BIN"
else
    dockhop_path="$(command -v dockhop 2>/dev/null || true)"
    [ -n "$dockhop_path" ] || notrun "dockhop binary not found (build it or set DOCKHOP_BIN)"
fi

mkdir -p "$out_dir" || notrun "cannot create output directory $out_dir"

# Millisecond clock: GNU date first, then python3, then perl (0 = unavailable).
now_ms() {
    case "$clock" in
        gnu)    date +%s%3N ;;
        python) python3 -c 'import time; print(int(time.time()*1000))' ;;
        perl)   perl -MTime::HiRes=time -e 'printf("%d\n", time()*1000)' ;;
        *)      echo 0 ;;
    esac
}
if date +%s%3N >/dev/null 2>&1 && [ "$(date +%s%3N | grep -cE '^[0-9]{13,}$')" -eq 1 ]; then
    clock=gnu
elif command -v python3 >/dev/null 2>&1; then
    clock=python
elif command -v perl >/dev/null 2>&1; then
    clock=perl
else
    clock=none
fi
[ "$clock" != none ] || notrun "no millisecond clock available (need GNU date, python3 or perl)"

# Remote reachability + versions.
server_version="$(docker -H "ssh://$host" version --format '{{.Server.Version}}' 2>/dev/null | head -n 1 || true)"
[ -n "$server_version" ] || notrun "remote host $host not reachable over ssh"
client_version="$(docker version --format '{{.Client.Version}}' 2>/dev/null | head -n 1 || true)"
[ -n "$client_version" ] || notrun "could not read docker client version"
dockhop_version="$("$dockhop_path" version 2>/dev/null | head -n 1 || true)"
[ -n "$dockhop_version" ] || notrun "dockhop version failed"
os_desc="$(uname -sr 2>/dev/null || echo unknown)"
stamp="$(date -u +%Y%m%dT%H%M%SZ)"

cleanup_dockhop() {
    "$dockhop_path" down >/dev/null 2>&1 || true
}

json_escape() {
    # Valid JSON string content: collapse CR/LF/TAB to spaces, drop any other
    # control characters, then escape backslash and double quote.
    printf '%s' "$1" \
        | tr '\015\012\011' '   ' \
        | tr -d '[:cntrl:]' \
        | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g'
}

measure() {
    scenario="$1"
    docker_host="$2"
    i=0
    while [ "$i" -lt 2 ]; do
        docker -H "$docker_host" ps >/dev/null 2>&1 || notrun "warm-up docker ps failed for scenario $scenario"
        i=$((i + 1))
    done
    times_file="$(mktemp)"
    i=0
    while [ "$i" -lt "$count" ]; do
        start="$(now_ms)"
        docker -H "$docker_host" ps >/dev/null 2>&1 || { rm -f "$times_file"; notrun "docker ps failed for scenario $scenario (iteration $((i + 1)))"; }
        end="$(now_ms)"
        echo $((end - start)) >> "$times_file"
        i=$((i + 1))
    done
    sort -n "$times_file" > "$times_file.sorted"
    p50_idx=$(( (count + 1) / 2 ))
    p90_idx=$(( (9 * count + 9) / 10 ))
    [ "$p50_idx" -lt 1 ] && p50_idx=1
    [ "$p90_idx" -gt "$count" ] && p90_idx="$count"
    p50="$(sed -n "${p50_idx}p" "$times_file.sorted")"
    p90="$(sed -n "${p90_idx}p" "$times_file.sorted")"
    rm -f "$times_file" "$times_file.sorted"

    json="$(printf '{"scenario":"%s","n":%d,"p50_ms":%s,"p90_ms":%s,"os":"%s","client_version":"%s","remote":"%s (docker server %s)","dockhop_version":"%s"}' \
        "$(json_escape "$scenario")" "$count" "$p50" "$p90" \
        "$(json_escape "$os_desc")" "$(json_escape "$client_version")" \
        "$(json_escape "$host")" "$(json_escape "$server_version")" \
        "$(json_escape "$dockhop_version")")"
    printf '%s\n' "$json" > "$out_dir/bench-$scenario-$stamp.json"
    printf '%s\n' "$json"
}

# Scenario 1: plain ssh transport.
measure "ssh" "ssh://$host"

# Scenario 2: through dockhop.
up_out="$("$dockhop_path" up --host "$host" 2>&1)" || notrun "dockhop up failed: $(printf '%s' "$up_out" | head -n 1)"
endpoint="$(printf '%s\n' "$up_out" | sed -n 's/^DOCKER_HOST=//p' | head -n 1)"
if [ -z "$endpoint" ]; then
    cleanup_dockhop
    notrun "dockhop up printed no DOCKER_HOST line"
fi
trap cleanup_dockhop EXIT
measure "dockhop" "$endpoint"
