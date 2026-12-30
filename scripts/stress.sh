#!/bin/sh
# Heavy stress measurements against a real SSH host: plain `ssh://` vs dockhop.
# POSIX sh; the Windows equivalent is scripts/stress.ps1.
#
# Usage: scripts/stress.sh <ssh-host> [count] [out-dir]
#   <ssh-host>  host alias understood by ssh / `docker -H ssh://<host>`
#   [count]     sequential `docker ps` samples per scenario (default: STRESS_N
#               if set and digits, otherwise 50; an explicit [count] wins)
#   [out-dir]   default <repo>/.team/bench
# Environment:
#   STRESS_N       default for [count] when not passed as an argument
#   DOCKHOP_BIN    path to the dockhop binary (default: dockhop on PATH)
#   RIG_CONTAINER  docker container running the sshd under test; enables the
#                  reconnect section (sshd is killed/restarted with docker exec)
#   SKIP_CONTEXT=1 skip the `docker context ls` timing section
#
# Clock-step guard: timings use the wall clock (`date +%s%3N`), which can step
# backwards when NTP corrects the host. A negative interval is never recorded:
# the sample is dropped, that iteration is retried, and the drop is counted in
# the section's "skipped" field and the top-level "clock_skips" total.
#
# Sections (progress on stderr; a section that cannot run is recorded as
# {"status":"not run","reason":...}; nothing is invented):
#   1. sequential `docker ps` latency, p50/p90/p99 over [count], each way
#   2. 20 parallel `docker ps`, 3 rounds after a warm-up batch, each way
#   3. `docker run --rm busybox true` x10 sequential, each way
#   4. streaming 5 MB: `docker run --rm busybox head -c 5000000 /dev/zero`
#   5. reconnect: kill sshd (master + sshd-session/sshd-auth children), let it
#      restart 0.3 s later in the background, time until `docker ps` succeeds
#   6. `docker context ls` x10 with an ssh:// vs dockhop active context
# Writes one JSON report to <out-dir>/stress-<stamp>.json and prints its path.
#
# Exits 2 with "not run: <reason>" when docker, dockhop or the host is missing.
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
count="${2:-${STRESS_N:-50}}"
case "$count" in ''|*[!0-9]*) echo "stress: count must be a positive integer: $count" >&2; usage ;; esac
[ "$count" -ge 1 ] || usage
total_skips=0

script_dir="$(cd "$(dirname "$0")" && pwd)"
out_dir="${3:-$script_dir/../.team/bench}"
parallel=20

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

# Millisecond clock: GNU date fast path, python3 fallback.
now() {
    _v="$(date +%s%3N 2>/dev/null || true)"
    case "$_v" in
        ''|*[!0-9]*) python3 -c 'import time; print(int(time.time()*1000))' ;;
        *) echo "$_v" ;;
    esac
}
now >/dev/null 2>&1 || notrun "no millisecond clock available (need GNU date or python3)"

server_version="$(docker -H "ssh://$host" version --format '{{.Server.Version}}' 2>/dev/null | head -n 1 || true)"
[ -n "$server_version" ] || notrun "remote host $host not reachable over ssh"
client_version="$(docker version --format '{{.Client.Version}}' 2>/dev/null | head -n 1 || true)"
[ -n "$client_version" ] || notrun "could not read docker client version"
dockhop_version="$("$dockhop_path" version 2>/dev/null | head -n 1 || true)"
[ -n "$dockhop_version" ] || notrun "dockhop version failed"
os_desc="$(uname -sr 2>/dev/null || echo unknown)"
stamp="$(date -u +%Y%m%dT%H%M%SZ)"
ssh_url="ssh://$host"
tmp_dir="$(mktemp -d "${TMPDIR:-/tmp}/dockhop-stress.XXXXXX")" || notrun "mktemp failed"
# Only stop a daemon this script started; a daemon that was already running
# (same host) is left running, because `dockhop up` is idempotent for it.
started_dockhop=0
cleanup() {
    if [ "$started_dockhop" = "1" ]; then
        "$dockhop_path" down >/dev/null 2>&1 || true
    fi
    rm -rf "$tmp_dir" 2>/dev/null || true
    :
}
trap cleanup EXIT INT TERM

json_escape() {
    # Valid JSON string content: collapse CR/LF/TAB to spaces, drop any other
    # control characters, then escape backslash and double quote.
    printf '%s' "$1" \
        | tr '\015\012\011' '   ' \
        | tr -d '[:cntrl:]' \
        | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g'
}

# stats_json FILE FAILED [SKIPPED]: nearest-rank percentiles of the sample
# lines in FILE. SKIPPED counts clock-step drops retried away.
stats_json() {
    sort -n "$1" > "$1.s"
    n="$(wc -l < "$1.s" | tr -d ' ')"
    skipped="${3:-0}"
    if [ "$n" -eq 0 ]; then
        printf '{"n":0,"failed":%s,"skipped":%s}' "$2" "$skipped"
        return
    fi
    i50=$(( (n + 1) / 2 ))
    i90=$(( (9 * n + 9) / 10 ))
    i99=$(( (99 * n + 99) / 100 ))
    [ "$i50" -lt 1 ] && i50=1
    [ "$i90" -gt "$n" ] && i90="$n"
    [ "$i99" -gt "$n" ] && i99="$n"
    p50="$(sed -n "${i50}p" "$1.s")"
    p90="$(sed -n "${i90}p" "$1.s")"
    p99="$(sed -n "${i99}p" "$1.s")"
    min="$(head -n 1 "$1.s")"
    max="$(tail -n 1 "$1.s")"
    printf '{"n":%s,"failed":%s,"skipped":%s,"min_ms":%s,"p50_ms":%s,"p90_ms":%s,"p99_ms":%s,"max_ms":%s}' \
        "$n" "$2" "$skipped" "$min" "$p50" "$p90" "$p99" "$max"
}

# seq_ps HOST N OUTFILE: N sequential `docker ps` timings (one warm-up first).
# Sets SEQ_FAILED and SEQ_SKIPPED; returns 1 when the warm-up fails.
seq_ps() {
    SEQ_FAILED=0
    SEQ_SKIPPED=0
    : > "$3"
    docker -H "$1" ps >/dev/null 2>&1 || return 1
    _i=0
    while [ "$_i" -lt "$2" ]; do
        _s="$(now)"
        if docker -H "$1" ps >/dev/null 2>&1; then
            _e="$(now)"
            if [ "$_e" -lt "$_s" ]; then
                SEQ_SKIPPED=$((SEQ_SKIPPED + 1))
                [ "$SEQ_SKIPPED" -lt 100 ] || break
                continue
            fi
            echo $((_e - _s)) >> "$3"
        else
            SEQ_FAILED=$((SEQ_FAILED + 1))
        fi
        _i=$((_i + 1))
    done
    return 0
}

# par_batch HOST JOBS: prints "<wall_ms> <failed_jobs> <skipped_batches>" for
# JOBS parallel `docker ps`. Runs in a command substitution, so it cannot set
# caller vars. A batch whose wall interval is negative is retried.
par_batch() {
    _skips=0
    while :; do
        _s="$(now)"
        _pids=""
        _i=0
        while [ "$_i" -lt "$2" ]; do
            ( docker -H "$1" ps >/dev/null 2>&1 ) &
            _pids="$_pids $!"
            _i=$((_i + 1))
        done
        _fail=0
        for _p in $_pids; do
            wait "$_p" || _fail=$((_fail + 1))
        done
        _e="$(now)"
        _w=$((_e - _s))
        [ "$_w" -ge 0 ] && break
        _skips=$((_skips + 1))
        [ "$_skips" -lt 100 ] || break
    done
    echo "$_w $_fail $_skips"
}

# par_json NAME HOST -> sets PAR_JSON and PAR_SKIPPED.
par_json() {
    _warm_line="$(par_batch "$2" "$parallel")"
    _rest="${_warm_line#* }"
    _warm="${_warm_line%% *}"
    _skipped="${_rest#* }"
    _rounds=""
    _failed=0
    _r=0
    while [ "$_r" -lt 3 ]; do
        _line="$(par_batch "$2" "$parallel")"
        _rest="${_line#* }"
        _ms="${_line%% *}"
        _failed=$((_failed + ${_rest%% *}))
        _skipped=$((_skipped + ${_rest#* }))
        if [ -z "$_rounds" ]; then _rounds="$_ms"; else _rounds="$_rounds,$_ms"; fi
        _r=$((_r + 1))
    done
    PAR_SKIPPED="$_skipped"
    _median="$(printf '%s\n' "$_rounds" | tr ',' '\n' | sort -n | sed -n 2p)"
    PAR_JSON="$(printf '{"jobs":%s,"rounds_ms":[%s],"median_ms":%s,"warmup_ms":%s,"failed":%s,"of":%s,"skipped":%s}' \
        "$parallel" "$_rounds" "$_median" "$_warm" "$_failed" "$((3 * parallel))" "$_skipped")"
    echo "  $1: rounds=[$_rounds] ms  median=$_median ms  failed=$_failed/$((3 * parallel))  skipped=$_skipped" >&2
}

# run_json NAME HOST -> sets RUN_JSON and RUN_SKIPPED.
run_json() {
    : > "$tmp_dir/$1.run"
    _failed=0
    _skipped=0
    _i=0
    while [ "$_i" -lt 10 ]; do
        _s="$(now)"
        if docker -H "$2" run --rm busybox true >/dev/null 2>&1; then
            _e="$(now)"
            if [ "$_e" -lt "$_s" ]; then
                _skipped=$((_skipped + 1))
                [ "$_skipped" -lt 100 ] || break
                continue
            fi
            echo $((_e - _s)) >> "$tmp_dir/$1.run"
        else
            _failed=$((_failed + 1))
        fi
        _i=$((_i + 1))
    done
    RUN_SKIPPED="$_skipped"
    RUN_JSON="$(stats_json "$tmp_dir/$1.run" "$_failed" "$_skipped")"
    echo "  $1: $RUN_JSON" >&2
}

# stream_once HOST: sets STREAM_OK (1/0), STREAM_MS, STREAM_MBS, STREAM_ERR,
# STREAM_SKIP (1 when the wall clock stepped backwards; caller drops & retries).
stream_once() {
    _f="$tmp_dir/stream.bin"
    rm -f "$_f"
    _s="$(now)"
    if docker -H "$1" run --rm busybox head -c 5000000 /dev/zero > "$_f" 2>"$tmp_dir/stream.err"; then
        _code=0
    else
        _code=$?
    fi
    _e="$(now)"
    STREAM_SKIP=0
    if [ "$_e" -lt "$_s" ]; then
        STREAM_SKIP=1
        STREAM_OK=0
        STREAM_MS=0
        STREAM_MBS=0
        STREAM_ERR=""
        return 0
    fi
    _len=0
    [ -f "$_f" ] && _len="$(wc -c < "$_f" | tr -d ' ')"
    _ms=$((_e - _s))
    [ "$_ms" -gt 0 ] || _ms=1
    STREAM_MBS="$(awk -v b="$_len" -v ms="$_ms" 'BEGIN { printf "%.1f", (b / 1048576) / (ms / 1000) }')"
    STREAM_MS="$_ms"
    STREAM_OK=0
    STREAM_ERR=""
    if [ "$_code" -eq 0 ] && [ "$_len" -eq 5000000 ]; then
        STREAM_OK=1
    else
        STREAM_ERR="exit $_code, $_len bytes: $(grep -v '^[[:space:]]*$' "$tmp_dir/stream.err" 2>/dev/null | tail -n 1)"
    fi
}

# stream_json NAME HOST -> sets STREAM_JSON and STREAM_SKIPPED. Warm-up run +
# 3 measured runs; a run with a negative wall interval is dropped and retried.
stream_json() {
    stream_once "$2"   # warm-up (container start)
    _times="$tmp_dir/$1.stream"
    : > "$_times"
    _n=0
    _failed=0
    _skipped=0
    _mbs=""
    _err=""
    while [ "$_n" -lt 3 ]; do
        stream_once "$2"
        if [ "$STREAM_SKIP" -eq 1 ]; then
            _skipped=$((_skipped + 1))
            [ "$_skipped" -lt 100 ] || break
            continue
        fi
        if [ "$STREAM_OK" -eq 1 ]; then
            echo "$STREAM_MS" >> "$_times"
            if [ -z "$_mbs" ]; then _mbs="$STREAM_MBS"; else _mbs="$_mbs,$STREAM_MBS"; fi
        else
            _failed=$((_failed + 1))
            [ -n "$_err" ] || _err="$STREAM_ERR"
        fi
        _n=$((_n + 1))
    done
    STREAM_SKIPPED="$_skipped"
    _st="$(stats_json "$_times" "$_failed" "$_skipped")"
    _body="$(printf '%s' "$_st" | sed 's/}$//')"
    if [ -n "$_err" ]; then _err_json=",\"first_error\":\"$(json_escape "$_err")\""; else _err_json=""; fi
    STREAM_JSON="$(printf '%s,"bytes_expected":5000000,"mb_per_s":[%s]%s}' "$_body" "$_mbs" "$_err_json")"
    echo "  $1: $_st mb_per_s=[$_mbs] $_err" >&2
}

# reconnect_json NAME HOST -> sets REC_JSON and REC_SKIPPED; returns 1 (and
# still sets a "not run" record) when the section cannot run. A restart whose
# wall interval is negative is retried (up to 5 times) and counted as skipped.
reconnect_json() {
    REC_SKIPPED=0
    if ! docker -H "$2" ps >/dev/null 2>&1; then
        REC_JSON="$(printf '{"status":"not run","reason":"docker ps through %s failed before the restart"}' "$1")"
        return 1
    fi
    while :; do
        # Kill master + per-connection children (OpenSSH 9: sshd; 10: sshd-session,
        # sshd-auth) synchronously so the outage is in effect when timing starts.
        docker exec "$RIG_CONTAINER" sh -c 'pkill -x sshd; pkill -x sshd-session; pkill -x sshd-auth' >/dev/null 2>&1 || true
        _start="$(now)"
        ( docker exec "$RIG_CONTAINER" sh -c 'sleep 0.3; /usr/sbin/sshd' >/dev/null 2>&1 ) &
        _restart_pid=$!
        _attempts=0
        _ok=0
        _first_err=""
        while :; do
            _attempts=$((_attempts + 1))
            _err="$( { docker -H "$2" ps >/dev/null; } 2>&1 )" && { _ok=1; break; }
            if [ -z "$_first_err" ]; then
                _first_err="$(printf '%s\n' "$_err" | grep -v '^[[:space:]]*$' | tail -n 1)"
            fi
            _el=$(( $(now) - _start ))
            [ "$_el" -lt 25000 ] || break
            sleep 0.1 2>/dev/null || sleep 1
        done
        _ms=$(( $(now) - _start ))
        wait "$_restart_pid" 2>/dev/null || true
        if [ "$_ms" -ge 0 ]; then break; fi
        REC_SKIPPED=$((REC_SKIPPED + 1))
        if [ "$REC_SKIPPED" -ge 5 ]; then
            REC_JSON="$(printf '{"status":"not run","reason":"wall clock stepped backwards during reconnect","skipped":%s}' "$REC_SKIPPED")"
            echo "  $1: wall clock stepped backwards during reconnect; dropped after $REC_SKIPPED tries" >&2
            return 1
        fi
        sleep 0.2 2>/dev/null || sleep 1
    done
    if [ "$_ok" -eq 1 ]; then
        REC_JSON="$(printf '{"recovered":true,"ms":%s,"attempts":%s,"skipped":%s,"first_error":"%s"}' "$_ms" "$_attempts" "$REC_SKIPPED" "$(json_escape "$_first_err")")"
        echo "  $1: recovered in $_ms ms after $_attempts attempts (first error: $_first_err) skipped=$REC_SKIPPED" >&2
    else
        REC_JSON="$(printf '{"recovered":false,"attempts":%s,"skipped":%s,"first_error":"%s"}' "$_attempts" "$REC_SKIPPED" "$(json_escape "$_first_err")")"
        echo "  $1: NOT recovered within 25 s after $_attempts attempts (first error: $_first_err) skipped=$REC_SKIPPED" >&2
    fi
    return 0
}

# ctx_one CONTEXT OUTFILE -> sets CTX_JSON and CTX_SKIPPED.
ctx_one() {
    CTX_SKIPPED=0
    docker context use "$1" >/dev/null 2>&1 || { CTX_JSON='{"status":"not run","reason":"docker context use failed"}'; return 1; }
    docker context ls >/dev/null 2>&1 || true
    : > "$2"
    _failed=0
    _i=0
    while [ "$_i" -lt 10 ]; do
        _s="$(now)"
        if docker context ls >/dev/null 2>&1; then
            _e="$(now)"
            if [ "$_e" -lt "$_s" ]; then
                CTX_SKIPPED=$((CTX_SKIPPED + 1))
                [ "$CTX_SKIPPED" -lt 100 ] || break
                continue
            fi
            echo $((_e - _s)) >> "$2"
        else
            _failed=$((_failed + 1))
        fi
        _i=$((_i + 1))
    done
    CTX_JSON="$(stats_json "$2" "$_failed" "$CTX_SKIPPED")"
    return 0
}

# --- run the sections -------------------------------------------------------

echo "== sequential docker ps x$count ==" >&2
if seq_ps "$ssh_url" "$count" "$tmp_dir/ssh.seq"; then
    SEQ_SSH="$(stats_json "$tmp_dir/ssh.seq" "$SEQ_FAILED" "${SEQ_SKIPPED:-0}")"
    total_skips=$((total_skips + ${SEQ_SKIPPED:-0}))
else
    SEQ_SSH='{"status":"not run","reason":"docker ps through ssh:// failed during warm-up"}'
fi
echo "  ssh: $SEQ_SSH" >&2

if ! "$dockhop_path" status >/dev/null 2>&1; then started_dockhop=1; fi
up_out="$("$dockhop_path" up --host "$host" 2>&1)" || notrun "dockhop up failed: $(printf '%s' "$up_out" | head -n 1)"
endpoint="$(printf '%s\n' "$up_out" | sed -n 's/^DOCKER_HOST=//p' | head -n 1)"
if [ -z "$endpoint" ]; then
    notrun "dockhop up printed no DOCKER_HOST line"
fi
if seq_ps "$endpoint" "$count" "$tmp_dir/dh.seq"; then
    SEQ_DH="$(stats_json "$tmp_dir/dh.seq" "$SEQ_FAILED" "${SEQ_SKIPPED:-0}")"
    total_skips=$((total_skips + ${SEQ_SKIPPED:-0}))
else
    SEQ_DH='{"status":"not run","reason":"docker ps through dockhop failed during warm-up"}'
fi
echo "  dockhop: $SEQ_DH" >&2

echo "== $parallel parallel docker ps, 3 rounds each ==" >&2
par_json ssh "$ssh_url"
PAR_SSH="$PAR_JSON"
total_skips=$((total_skips + ${PAR_SKIPPED:-0}))
par_json dockhop "$endpoint"
PAR_DH="$PAR_JSON"
total_skips=$((total_skips + ${PAR_SKIPPED:-0}))

echo "== docker run --rm busybox true x10 ==" >&2
run_json ssh "$ssh_url"
RUN_SSH="$RUN_JSON"
total_skips=$((total_skips + ${RUN_SKIPPED:-0}))
run_json dockhop "$endpoint"
RUN_DH="$RUN_JSON"
total_skips=$((total_skips + ${RUN_SKIPPED:-0}))

echo "== streaming 5 MB: docker run --rm busybox head -c 5000000 /dev/zero ==" >&2
stream_json ssh "$ssh_url"
STREAM_SSH="$STREAM_JSON"
total_skips=$((total_skips + ${STREAM_SKIPPED:-0}))
stream_json dockhop "$endpoint"
STREAM_DH="$STREAM_JSON"
total_skips=$((total_skips + ${STREAM_SKIPPED:-0}))

echo "== reconnect: kill sshd in the rig, time until docker ps succeeds ==" >&2
if [ -z "${RIG_CONTAINER:-}" ]; then
    REC_DH='{"status":"not run","reason":"RIG_CONTAINER not set"}'
    REC_SSH='{"status":"not run","reason":"RIG_CONTAINER not set"}'
    echo "  not run: set RIG_CONTAINER=<docker container running the sshd>" >&2
elif ! docker container inspect "$RIG_CONTAINER" >/dev/null 2>&1; then
    REC_DH="$(printf '{"status":"not run","reason":"container %s not found"}' "$RIG_CONTAINER")"
    REC_SSH="$REC_DH"
    echo "  not run: docker container $RIG_CONTAINER not found" >&2
else
    reconnect_json dockhop "$endpoint"
    REC_DH="$REC_JSON"
    total_skips=$((total_skips + ${REC_SKIPPED:-0}))
    reconnect_json ssh "$ssh_url"
    REC_SSH="$REC_JSON"
    total_skips=$((total_skips + ${REC_SKIPPED:-0}))
fi

CONTEXT_JSON='{"status":"not run","reason":"SKIP_CONTEXT=1"}'
if [ "${SKIP_CONTEXT:-0}" != "1" ]; then
    echo "== docker context ls x10 with ssh:// vs dockhop active context ==" >&2
    prev_ctx="$(docker context show 2>/dev/null || echo default)"
    created=""
    if docker context create dockhop-bench-ssh --description "dockhop stress temp" --docker "host=$ssh_url" >/dev/null 2>&1; then
        created="$created dockhop-bench-ssh"
        if docker context create dockhop-bench-dh --description "dockhop stress temp" --docker "host=$endpoint" >/dev/null 2>&1; then
            created="$created dockhop-bench-dh"
            if ctx_one dockhop-bench-ssh "$tmp_dir/ssh.ctx"; then
                CTX_SSH="$CTX_JSON"
                total_skips=$((total_skips + ${CTX_SKIPPED:-0}))
                if ctx_one dockhop-bench-dh "$tmp_dir/dh.ctx"; then
                    CTX_DH="$CTX_JSON"
                    total_skips=$((total_skips + ${CTX_SKIPPED:-0}))
                    CONTEXT_JSON="$(printf '{"ssh":%s,"dockhop":%s}' "$CTX_SSH" "$CTX_DH")"
                    echo "  ssh: $CTX_SSH" >&2
                    echo "  dockhop: $CTX_DH" >&2
                else
                    CONTEXT_JSON="$CTX_DH"
                fi
            else
                CONTEXT_JSON="$CTX_SSH"
            fi
        else
            CONTEXT_JSON='{"status":"not run","reason":"could not create a temporary docker context"}'
        fi
    else
        CONTEXT_JSON='{"status":"not run","reason":"could not create a temporary docker context"}'
    fi
    docker context use "$prev_ctx" >/dev/null 2>&1 || true
    for _c in $created; do docker context rm -f "$_c" >/dev/null 2>&1 || true; done
else
    echo "== context section skipped (SKIP_CONTEXT=1) ==" >&2
fi

out_file="$out_dir/stress-$stamp.json"
{
    printf '{\n'
    printf '  "tool": "stress.sh",\n'
    printf '  "date_utc": "%s",\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    printf '  "os": "%s",\n' "$(json_escape "$os_desc")"
    printf '  "client": "%s",\n' "$(json_escape "$client_version")"
    printf '  "remote": "%s",\n' "$(json_escape "$host") (docker server $(json_escape "$server_version"))"
    printf '  "dockhop": "%s",\n' "$(json_escape "$dockhop_version")"
    printf '  "count": %s,\n' "$count"
    printf '  "parallel_jobs": %s,\n' "$parallel"
    printf '  "clock_skips": %s,\n' "$total_skips"
    printf '  "sequential_docker_ps": {"ssh": %s, "dockhop": %s},\n' "$SEQ_SSH" "$SEQ_DH"
    printf '  "parallel_docker_ps": {"ssh": %s, "dockhop": %s},\n' "$PAR_SSH" "$PAR_DH"
    printf '  "run_true_x10": {"ssh": %s, "dockhop": %s},\n' "$RUN_SSH" "$RUN_DH"
    printf '  "stream_5mb": {"ssh": %s, "dockhop": %s},\n' "$STREAM_SSH" "$STREAM_DH"
    printf '  "reconnect": {"dockhop": %s, "ssh": %s},\n' "$REC_DH" "$REC_SSH"
    printf '  "context_ls": %s\n' "$CONTEXT_JSON"
    printf '}\n'
} > "$out_file"
echo "json: $out_file"
