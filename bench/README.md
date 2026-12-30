# dockhop benchmarks and stress results

Everything here is measured output, not targets. The committed result for the
first real-host run is [`results/2026-12-29-local-rig.json`](results/2026-12-29-local-rig.json).

A later GitHub Actions run (ubuntu-latest, `real-sshd` job, loopback
`docker:dind` rig, `STRESS_N=20`, Linux client) is kept in
[`results/2026-12-30-ci-linux.json`](results/2026-12-30-ci-linux.json): sequential
`docker ps` p50 145 vs 22 ms, 20-parallel median 358 vs 177 ms, `docker run
busybox true` p50 529 vs 165 ms, 5 MB stream p50 580 vs 222 ms, reconnect
426 (1 attempt) vs 537 ms (4 attempts), `docker context ls` p50 parity (11 ms).
Reconnect timing varies run to run on the shared runner (an earlier CI run:
1459 ms dockhop vs 573 ms ssh).

## Environment (important when reading the numbers)

| | |
| --- | --- |
| Date | 2026-12-29 (UTC) |
| Client | Windows 11 (NT 10.0.26300), Intel Core i5-1135G7 @ 2.40 GHz, 8 logical CPUs |
| Go | go1.27.5 windows/amd64 |
| Docker CLI | 29.2.1 |
| Remote | `dockhop-remote`: `docker:dind` container (dockerd 29.10.2, API 1.57) with OpenSSH_10.6p2, published on `127.0.0.1:2222`; ssh alias `dockhop-remote` in `~/.ssh/config` |
| Network | loopback `127.0.0.1` — RTT ≈ 0 |
| dockhop | dev build, windows/amd64 |

**This measures proxy overhead, not WAN behaviour.** Over loopback there is no
latency to hide, so the win comes only from not spawning `ssh.exe` and not
re-doing the SSH handshake per command. On a WAN link the native `ssh://`
baseline grows by the handshake RTT, while dockhop pays one TCP + channel open
on an existing connection — expect the gap to widen, but that is not measured.

The laptop was running other work during the measurements. The same scripts
were run several times; the spread is reported below and the single cleanest
run is the one embedded in the JSON (`stress_ps1`).

## What was run

1. In-process Go benchmarks (no OS processes, real SSH channels over the
   in-process `sshtest` server, Windows named pipe):

   ```
   go test ./internal/proxy -run '^$' -bench 'BenchmarkProxy' -benchtime=200x -benchmem -count=1
   ```

   | Benchmark | ns/op | MB/s | B/op | allocs/op |
   | --- | ---: | ---: | ---: | ---: |
   | `BenchmarkProxyLatencySequential` | 386 488 | — | 171 500 | 390 |
   | `BenchmarkProxyConcurrent` | 477 778 | — | 173 771 | 394 |
   | `BenchmarkProxyStreamThroughput` (1 MiB payload, 2 MiB counted) | 8 076 335 | 259.67 | 3 995 057 | 1 508 |

   An earlier run of the same command gave 365 088 / 625 886 ns/op and
   280.60 MB/s. Throughput here is the proxy's byte pump only; it is two orders
   of magnitude above what a `docker run` over SSH delivers (below).

2. `scripts/bench.ps1 dockhop-remote 50` — 50 sequential `docker ps`,
   `docker -H ssh://dockhop-remote` vs the dockhop endpoint (`-Dockhop
   dockhop.exe`):

   | Run | Scenario | p50 ms | p90 ms |
   | --- | --- | ---: | ---: |
   | 08:48:32Z | ssh:// | 125.7 | 137.3 |
   | 08:48:32Z | dockhop | 53.7 | 61.0 |
   | 08:55:04Z | ssh:// | 136.6 | 179.0 |
   | 08:55:04Z | dockhop | 56.1 | 63.4 |

3. `scripts/stress.ps1 dockhop-remote 50 -RigContainer dockhop-remote` — the
   canonical run is `2026-12-29T08:56:12Z` (`stress_ps1` in the JSON):

   | Section | Native `ssh://` | dockhop | dockhop speedup |
   | --- | --- | --- | ---: |
   | sequential `docker ps`, N=50 | p50 128.9 / p90 176.5 / p99 223.0 ms (mean 139.6) | p50 54.1 / p90 64.2 / p99 74.4 ms (mean 56.1) | 2.38× p50, 2.75× p90, 3.00× p99 |
   | 20 parallel `docker ps`, 3 rounds | median 1352.7 ms (1352.7, 1559.5, 1071.7), 0/60 failed | median 717.7 ms (799.0, 717.7, 579.9), 0/60 failed | 1.88× |
   | `docker run --rm busybox true` ×10 | p50 610.3 ms, p90 775.1, p99 853.5 | p50 370.4 ms, p90 396.6, p99 398.8 | 1.65× p50 |
   | stream 5 MB (`head -c 5000000 /dev/zero`, includes container start) | p50 831.1 ms → 5.7 MiB/s (5.6–6.8) | p50 526.9 ms → 9.1 MiB/s (7.9–10.3) | 1.58× |
   | reconnect after sshd restart (incl. scripted 300 ms outage) | 518.9 ms, 2 attempts (first: connection closed) | 861.5 ms, 1 attempt, `reconnects` 0 → 1 | 0.60× |
   | `docker context ls` ×10 (active ssh:// vs dockhop context) | p50 34.3 ms | p50 38.6 ms | — |

   **Spread across 8 native runs of `stress.ps1` that day** (machine load
   varied): sequential `ssh://` p50 118.0–214.6 ms, dockhop p50 51.9–109.0 ms.
   The parallel, `docker run`, stream and reconnect sections were qualitatively
   identical in every run; the reconnect time for dockhop was 853–900 ms
   (one attempt) and for `ssh://` 494–553 ms (two attempts).

   **Reconnect is not a dockhop win on loopback.** With sshd killed and
   restarted 300 ms later, a fresh `ssh` login succeeded right after restart,
   while dockhop's first command waited ~860 ms for the dead connection to be
   detected and replaced. Both recovered in under 1 s with no manual step; the
   `ssh://` test failed once with `Connection closed by 127.0.0.1 port 2222`
   and succeeded on its second attempt. (In the committed JSON, the canonical
   run's `ssh.first_error` is the PowerShell placeholder
   `System.Management.Automation.RemoteException`; later runs recorded the real
   message quoted above.)

4. `scripts/stress.sh dockhop-remote 50` — run end-to-end under Git Bash
   (MINGW64) on the same machine, `DOCKHOP_BIN=/c/Users/adamali/dockhop/dockhop.exe
   RIG_CONTAINER=dockhop-remote`, JSON validated. All six sections worked,
   including the 5 MB stream and the sshd restart. Its absolute times are much
   higher than `stress.ps1` on both sides (e.g. sequential p50 404 ms vs 219 ms;
   parallel 3613 ms vs 2384 ms; both ≈ 1.5–1.9× apart) because MSYS forks are
   expensive; the ratio is the signal, the absolute numbers are not comparable
   with the native Windows run. **The script has not been run on Linux or macOS
   yet.**

## Settings that mattered

- The rig's sshd was OpenSSH_10.6p2 with the default `MaxSessions 10` for the
  canonical runs. 20 parallel connections all succeeded (0/60 failed), because
  each `docker -H ssh://` and dockhop's channel opens either use separate TCP
  connections or retry channel-open refusals; the cap shows up as latency, not
  errors. The live rig was later raised to `MaxSessions 64` and
  `scripts/remote-rig.sh` writes that setting; the 64 run happened while the
  laptop was busy, so it is not quoted as a comparison.
- The reconnect section kills `sshd`, `sshd-session` and `sshd-auth` (OpenSSH 10
  names) in `$RIG_CONTAINER`, waits for the kill, starts the clock, then starts
  `/usr/sbin/sshd` 300 ms later in the background while polling `docker ps`
  every 100 ms. The 300 ms outage is included in both columns.
- Clock-step guard: `scripts/stress.sh` timings use the wall clock
  (`date +%s%3N`), which can step backwards when the host NTP-corrects (seen on
  GitHub-hosted runners). A sample with a negative interval is never recorded:
  that iteration is dropped and retried, and drops are counted in each
  section's `skipped` field and the top-level `clock_skips`. `scripts/stress.ps1`
  times with `Stopwatch` (monotonic), so it has no such guard. `STRESS_N` sets
  the default sample count for `stress.sh` when `[count]` is omitted (an
  explicit argument wins).

## Reproduce

```powershell
# Windows
$env:DOCKHOP_BIN = "C:\path\to\dockhop.exe"
.\scripts\remote-rig.sh up                      # in Git Bash / WSL / Linux, once
.\scripts\bench.ps1  dockhop-remote 50
.\scripts\stress.ps1 dockhop-remote 50 -RigContainer dockhop-remote
```

```sh
# Linux / macOS
export DOCKHOP_BIN=/path/to/dockhop
scripts/remote-rig.sh up
scripts/bench.sh  dockhop-remote 50
RIG_CONTAINER=dockhop-remote scripts/stress.sh dockhop-remote 50
```

Raw reports go to `.team/bench/` (self-ignored). `scripts/remote-rig.sh down`
removes the container, the managed `~/.ssh/config` block and the `known_hosts`
lines for `[127.0.0.1]:2222`. The stress scripts stop only a dockhop daemon
they started; a daemon that was already running for the host is left running.

## Gaps

- Measured on loopback only; no WAN, no Linux/macOS client run, no `-race`.
- One laptop; docker CLI and dockhop share it with other load.
- `docker context ls` is a client-side command and does not exercise either
  transport; the roughly equal p50 (34 vs 39 ms) only shows dockhop adds no
  measurable client-side cost.
