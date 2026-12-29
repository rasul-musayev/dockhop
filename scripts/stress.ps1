#Requires -Version 5.1
<#
.SYNOPSIS
Heavy stress measurements against a real SSH host: plain `ssh://` context vs
dockhop. Writes one JSON report to .team/bench/stress-<stamp>.json.

.DESCRIPTION
Usage (Windows PowerShell 5.1 or PowerShell 7):
  .\scripts\stress.ps1 <ssh-host> [count] [-Dockhop <path>] [-OutDir <dir>]
                       [-RigContainer <name>] [-Parallel 20] [-SkipContext]

  <ssh-host>      host alias understood by ssh / `docker -H ssh://<host>`
  [count]         sequential `docker ps` samples per scenario (default 50)
  -RigContainer   name of the local Docker container that runs the sshd under
                  test. Needed for the reconnect section: sshd is killed and
                  restarted inside that container with `docker exec`. Without
                  it the reconnect section reports "not run".
  -SkipContext    skip the `docker context ls` timing section (it creates and
                  removes two temporary docker contexts named dockhop-bench-*).

Sections (each prints raw samples + summary, and is recorded as
{status:"not run", reason} when it cannot be executed; nothing is invented):
  1. sequential `docker ps` latency: p50/p90/p99 over [count] samples, each way
  2. [Parallel] parallel `docker ps`: wall time per batch, 3 rounds, each way
  3. `docker run --rm busybox true` x10 sequential, each way
  4. streaming `docker run --rm busybox head -c 5000000 /dev/zero`, each way
  5. reconnect: restart sshd, time until the next `docker ps` succeeds, each way
  6. `docker context ls` wall time with an ssh:// vs a dockhop active context

Prerequisite: non-interactive SSH auth, docker CLI on PATH, a built dockhop
binary (DOCKHOP_BIN or -Dockhop or on PATH). If docker, dockhop or the remote
host is unavailable the script prints "not run: <reason>" and exits 2.
#>
[CmdletBinding()]
param(
    [Parameter(Position = 0)][string]$RemoteHost,
    [Parameter(Position = 1)][int]$Count = 50,
    [string]$Dockhop = $env:DOCKHOP_BIN,
    [string]$OutDir = "",
    [string]$RigContainer = "",
    [int]$Parallel = 20,
    [switch]$SkipContext
)

Set-StrictMode -Version 2.0
$ErrorActionPreference = 'Stop'

function Show-Usage {
    [Console]::Error.WriteLine("usage: stress.ps1 <ssh-host> [count] [-Dockhop <path>] [-OutDir <dir>] [-RigContainer <name>] [-Parallel 20] [-SkipContext]")
    exit 2
}

function Stop-NotRun([string]$reason) {
    Write-Output ("not run: " + $reason)
    exit 2
}

if ([string]::IsNullOrWhiteSpace($RemoteHost)) { Show-Usage }
if ($Count -lt 1 -or $Count -gt 10000) { Show-Usage }
if ($Parallel -lt 1 -or $Parallel -gt 500) { Show-Usage }

$dockerCmd = Get-Command docker -ErrorAction SilentlyContinue
if ($null -eq $dockerCmd) { Stop-NotRun "docker CLI not found on PATH" }
$dockerPath = $dockerCmd.Source

if ([string]::IsNullOrWhiteSpace($Dockhop)) {
    $dockhopCmd = Get-Command dockhop -ErrorAction SilentlyContinue
    if ($null -eq $dockhopCmd) { Stop-NotRun "dockhop binary not found (build it or set DOCKHOP_BIN)" }
    $dockhopPath = $dockhopCmd.Source
} else {
    if (-not (Test-Path -LiteralPath $Dockhop)) { Stop-NotRun "dockhop binary not found at $Dockhop" }
    $dockhopPath = (Resolve-Path -LiteralPath $Dockhop).Path
}
if ([string]::IsNullOrWhiteSpace($OutDir)) {
    $OutDir = Join-Path (Split-Path -Parent $PSScriptRoot) ".team/bench"
}
if (-not (Test-Path -LiteralPath $OutDir)) {
    New-Item -ItemType Directory -Path $OutDir -Force | Out-Null
}

# --- helpers ---------------------------------------------------------------

# Run docker with -H <host>, never throwing on non-zero exit.
function Invoke-DockerQuiet {
    param([string]$DockerHost, [string[]]$DArgs)
    $prev = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        $out = & $dockerPath -H $DockerHost @DArgs 2>&1
        $code = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $prev
    }
    return @{ Code = $code; Out = (Convert-NativeOutput $out) }
}

function Invoke-DockhopQuiet {
    param([string[]]$DArgs)
    $prev = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        $out = & $dockhopPath @DArgs 2>&1
        $code = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $prev
    }
    return @{ Code = $code; Out = (Convert-NativeOutput $out) }
}

# Under Windows PowerShell 5.1 native stderr lines arrive as ErrorRecords whose
# string form includes the "FullyQualifiedErrorId : NativeCommandError" noise.
# Return just the message text so recorded errors are the real tool output.
function Convert-NativeOutput {
    param($Items)
    $lines = @()
    foreach ($o in @($Items)) {
        if ($o -is [System.Management.Automation.ErrorRecord]) {
            $t = $null
            if ($null -ne $o.Exception -and -not [string]::IsNullOrWhiteSpace($o.Exception.Message)) {
                $t = (($o.Exception.Message -split "`r?`n") | Where-Object { $_ -ne '' } | Select-Object -First 1)
            }
            if ([string]::IsNullOrWhiteSpace($t)) {
                $t = (([string]$o -split "`r?`n") | Where-Object { $_ -ne '' -and $_ -ne 'System.Management.Automation.RemoteException' } | Select-Object -First 1)
            }
            if (-not [string]::IsNullOrWhiteSpace($t)) { $lines += $t }
        } elseif ($null -ne $o) {
            $lines += [string]$o
        }
    }
    return (($lines -join "`n").Trim())
}

function Get-Percentile {
    param([double[]]$Sorted, [double]$P)
    if ($Sorted.Count -eq 0) { return $null }
    $idx = [int][math]::Ceiling($P * $Sorted.Count) - 1
    if ($idx -lt 0) { $idx = 0 }
    if ($idx -ge $Sorted.Count) { $idx = $Sorted.Count - 1 }
    return $Sorted[$idx]
}

function Get-Stats {
    param($Samples, [int]$Failed = 0)
    if ($null -eq $Samples -or $Samples.Count -eq 0) {
        return [ordered]@{ n = 0; failed = $Failed }
    }
    $sorted = @($Samples | ForEach-Object { [double]$_ })
    [Array]::Sort($sorted)
    $sum = 0.0
    foreach ($v in $sorted) { $sum += $v }
    return [ordered]@{
        n       = $sorted.Count
        failed  = $Failed
        min_ms  = [math]::Round($sorted[0], 2)
        p50_ms  = [math]::Round((Get-Percentile $sorted 0.50), 2)
        p90_ms  = [math]::Round((Get-Percentile $sorted 0.90), 2)
        p99_ms  = [math]::Round((Get-Percentile $sorted 0.99), 2)
        max_ms  = [math]::Round($sorted[$sorted.Count - 1], 2)
        mean_ms = [math]::Round($sum / $sorted.Count, 2)
        samples = @($sorted | ForEach-Object { [math]::Round($_, 2) })
    }
}

function Format-Stats([string]$Name, $S) {
    if ($null -eq $S -or -not ($S.Contains('p50_ms'))) { return ("{0,-8} no successful samples (failed={1})" -f $Name, $S.failed) }
    return ("{0,-8} n={1,-3} fail={2}  min={3,7:N1}  p50={4,7:N1}  p90={5,7:N1}  p99={6,7:N1}  max={7,7:N1}  mean={8,7:N1} ms" -f `
            $Name, $S.n, $S.failed, $S.min_ms, $S.p50_ms, $S.p90_ms, $S.p99_ms, $S.max_ms, $S.mean_ms)
}

# Start a docker CLI child process without waiting.
function Start-DockerProc {
    param([string]$DockerHost, [string[]]$DArgs, [bool]$RedirectStdout = $true)
    $psi = New-Object System.Diagnostics.ProcessStartInfo
    $psi.FileName = $dockerPath
    $all = @('-H', $DockerHost) + $DArgs
    $quoted = @()
    foreach ($a in $all) {
        if ($a -match '[\s"]') { $quoted += ('"' + ($a -replace '"', '\"') + '"') } else { $quoted += $a }
    }
    $psi.Arguments = ($quoted -join ' ')
    $psi.UseShellExecute = $false
    $psi.CreateNoWindow = $true
    $psi.RedirectStandardOutput = $RedirectStdout
    $psi.RedirectStandardError = $true
    $p = New-Object System.Diagnostics.Process
    $p.StartInfo = $psi
    [void]$p.Start()
    return $p
}

# Start an arbitrary process (no shell) with stdout/stderr captured.
function Start-RawProc {
    param([string]$Exe, [string]$ArgLine)
    $psi = New-Object System.Diagnostics.ProcessStartInfo
    $psi.FileName = $Exe
    $psi.Arguments = $ArgLine
    $psi.UseShellExecute = $false
    $psi.CreateNoWindow = $true
    $psi.RedirectStandardOutput = $true
    $psi.RedirectStandardError = $true
    $p = New-Object System.Diagnostics.Process
    $p.StartInfo = $psi
    [void]$p.Start()
    return $p
}

# One parallel batch: start $Jobs `docker ps`, wait for all, return wall time.
function Measure-ParallelBatch {
    param([string]$DockerHost, [int]$Jobs)
    $sw = [System.Diagnostics.Stopwatch]::StartNew()
    $procs = @()
    for ($i = 0; $i -lt $Jobs; $i++) { $procs += (Start-DockerProc -DockerHost $DockerHost -DArgs @('ps')) }
    $failed = 0
    $firstErr = ""
    foreach ($p in $procs) {
        $outTask = $p.StandardOutput.ReadToEndAsync()
        $errTask = $p.StandardError.ReadToEndAsync()
        [void]$p.WaitForExit()
        if ($p.ExitCode -ne 0) {
            $failed++
            if ([string]::IsNullOrWhiteSpace($firstErr)) {
                $t = (($errTask.Result + "`n" + $outTask.Result).Trim() -split "`r?`n" | Where-Object { $_ -ne '' } | Select-Object -Last 1)
                $firstErr = $t
            }
        }
        $p.Dispose()
    }
    $sw.Stop()
    return @{ ms = [math]::Round($sw.Elapsed.TotalMilliseconds, 1); failed = $failed; first_error = $firstErr }
}

# Result placeholder for a section that could not run.
function NotRun([string]$reason) {
    return [ordered]@{ status = 'not run'; reason = $reason }
}

# [count] sequential `docker ps`, after one warm-up call. Returns $null when
# the warm-up fails (the caller reports "not run").
function Measure-Sequential {
    param([string]$DockerHost, [int]$N)
    $warm = Invoke-DockerQuiet $DockerHost @('ps')
    if ($warm.Code -ne 0) { return $null }
    $samples = New-Object System.Collections.Generic.List[double]
    $failed = 0
    for ($i = 0; $i -lt $N; $i++) {
        $sw = [System.Diagnostics.Stopwatch]::StartNew()
        $r = Invoke-DockerQuiet $DockerHost @('ps')
        $sw.Stop()
        if ($r.Code -ne 0) { $failed++; continue }
        $samples.Add($sw.Elapsed.TotalMilliseconds)
    }
    return (Get-Stats $samples $failed)
}

# Stream $Bytes from `docker run --rm busybox head -c <Bytes> /dev/zero`,
# writing stdout raw (BaseStream, no text decoding) to a temp file, and return
# wall time + bytes actually received. Includes container start and dial.
function Measure-Stream {
    param([string]$DockerHost, [long]$Bytes)
    $tmp = Join-Path ([System.IO.Path]::GetTempPath()) ("dockhop-stream-" + [guid]::NewGuid().ToString('N') + ".bin")
    $psi = New-Object System.Diagnostics.ProcessStartInfo
    $psi.FileName = $dockerPath
    $psi.Arguments = ('-H "{0}" run --rm busybox head -c {1} /dev/zero' -f $DockerHost, $Bytes)
    $psi.UseShellExecute = $false
    $psi.CreateNoWindow = $true
    $psi.RedirectStandardOutput = $true
    $psi.RedirectStandardError = $true
    $p = New-Object System.Diagnostics.Process
    $p.StartInfo = $psi
    $sw = [System.Diagnostics.Stopwatch]::StartNew()
    [void]$p.Start()
    $errTask = $p.StandardError.ReadToEndAsync()
    $fs = [System.IO.File]::Create($tmp)
    try {
        $p.StandardOutput.BaseStream.CopyTo($fs)
    } finally {
        $fs.Close()
    }
    [void]$p.WaitForExit()
    $sw.Stop()
    $code = $p.ExitCode
    $err = ""
    if ($code -ne 0) {
        $err = (($errTask.Result.Trim() -split "`r?`n") | Where-Object { $_ -ne '' } | Select-Object -Last 1)
    }
    $p.Dispose()
    $len = 0
    if (Test-Path -LiteralPath $tmp) {
        $len = (Get-Item -LiteralPath $tmp).Length
        Remove-Item -LiteralPath $tmp -Force
    }
    $ms = $sw.Elapsed.TotalMilliseconds
    $mbps = 0.0
    if ($ms -gt 0) { $mbps = ($len / 1MB) / ($ms / 1000.0) }
    return @{ ms = $ms; bytes = $len; code = $code; error = $err; mb_s = $mbps }
}

# --- environment / prerequisites -------------------------------------------

$probe = Invoke-DockerQuiet ("ssh://" + $RemoteHost) @('version', '--format', '{{.Server.Version}}')
if ($probe.Code -ne 0 -or [string]::IsNullOrWhiteSpace($probe.Out)) {
    $firstLine = ($probe.Out -split "`r?`n" | Where-Object { $_ -ne '' } | Select-Object -Last 1)
    Stop-NotRun ("remote host " + $RemoteHost + " not reachable over ssh (docker exit " + $probe.Code + "): " + $firstLine)
}
$serverVersion = ($probe.Out -split "`r?`n" | Where-Object { $_ -ne '' } | Select-Object -First 1).Trim()
# docker client version does not need a daemon:
$prev = $ErrorActionPreference; $ErrorActionPreference = 'Continue'
$cv = (& $dockerPath version --format '{{.Client.Version}}' 2>&1 | Out-String).Trim()
$ErrorActionPreference = $prev
$clientVersion = (($cv -split "`r?`n") | Where-Object { $_ -ne '' } | Select-Object -First 1)
$dv = Invoke-DockhopQuiet @('version')
if ($dv.Code -ne 0) { Stop-NotRun ("dockhop version failed: " + $dv.Out) }
$dockhopVersion = (($dv.Out -split "`r?`n") | Where-Object { $_ -ne '' } | Select-Object -First 1).Trim()
$osDesc = [System.Environment]::OSVersion.VersionString
$stamp = (Get-Date).ToUniversalTime().ToString('yyyyMMddTHHmmssZ')

$report = [ordered]@{
    tool          = 'stress.ps1'
    date_utc      = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
    os            = $osDesc
    client        = $clientVersion
    remote        = ($RemoteHost + " (docker server " + $serverVersion + ")")
    dockhop       = $dockhopVersion
    count         = $Count
    parallel_jobs = $Parallel
}

$sshHostUrl = "ssh://" + $RemoteHost

# Only stop a daemon this script started; an already-running daemon (same host)
# is left running, because `dockhop up` is idempotent for it.
$startedDockhop = $false
if ((Invoke-DockhopQuiet @('status')).Code -ne 0) { $startedDockhop = $true }

# --- scenario 1: sequential docker ps latency ------------------------------

Write-Output ("== sequential docker ps x{0} ==" -f $Count)
$seqSsh = Measure-Sequential -DockerHost $sshHostUrl -N $Count
if ($null -eq $seqSsh) { $seqSsh = NotRun "ssh:// docker ps failed during warm-up" }
Write-Output ("ssh      " + (Format-Stats 'ssh' $seqSsh))

# --- start dockhop ---------------------------------------------------------

$upOut = Invoke-DockhopQuiet @('up', '--host', $RemoteHost)
if ($upOut.Code -ne 0) {
    $report.sequential_docker_ps = [ordered]@{ ssh = $seqSsh; dockhop = (NotRun ("dockhop up failed: " + (($upOut.Out -split "`r?`n")[0]))) }
    Write-Output ("not run: dockhop up failed (exit " + $upOut.Code + "): " + (($upOut.Out -split "`r?`n") | Where-Object { $_ -ne '' } | Select-Object -First 1))
    $json = $report | ConvertTo-Json -Depth 8
    Set-Content -LiteralPath (Join-Path $OutDir ("stress-" + $stamp + ".json")) -Value $json -Encoding UTF8
    exit 2
}
$endpoint = ""
foreach ($line in ($upOut.Out -split "`r?`n")) {
    if ($line.StartsWith('DOCKER_HOST=')) { $endpoint = $line.Substring('DOCKER_HOST='.Length).Trim(); break }
}
if ([string]::IsNullOrWhiteSpace($endpoint)) {
    [void](Invoke-DockhopQuiet @('down'))
    Stop-NotRun "dockhop up printed no DOCKER_HOST line"
}
$report.dockhop_endpoint = $endpoint

try {
    $seqDh = Measure-Sequential -DockerHost $endpoint -N $Count
    if ($null -eq $seqDh) { $seqDh = NotRun "dockhop docker ps failed during warm-up" }
    Write-Output ("dockhop  " + (Format-Stats 'dockhop' $seqDh))
    $report.sequential_docker_ps = [ordered]@{ ssh = $seqSsh; dockhop = $seqDh }

    # --- scenario 2: parallel docker ps ------------------------------------
    Write-Output ("== {0} parallel docker ps, 3 rounds each ==" -f $Parallel)
    $par = [ordered]@{ ssh = $null; dockhop = $null }
    foreach ($sc in @(@{ name = 'ssh'; host = $sshHostUrl }, @{ name = 'dockhop'; host = $endpoint })) {
        $warm = Measure-ParallelBatch -DockerHost $sc.host -Jobs $Parallel
        $rounds = @()
        $failed = 0
        $firstErr = ""
        for ($r = 0; $r -lt 3; $r++) {
            $b = Measure-ParallelBatch -DockerHost $sc.host -Jobs $Parallel
            $rounds += $b.ms
            $failed += $b.failed
            if ([string]::IsNullOrWhiteSpace($firstErr) -and -not [string]::IsNullOrWhiteSpace($b.first_error)) { $firstErr = $b.first_error }
        }
        $sorted = @($rounds | ForEach-Object { [double]$_ })
        [Array]::Sort($sorted)
        $par[$sc.name] = [ordered]@{
            jobs          = $Parallel
            rounds_ms     = $rounds
            median_ms     = [math]::Round($sorted[1], 1)
            warmup_ms     = $warm.ms
            warmup_failed = $warm.failed
            failed        = $failed
            first_error   = $firstErr
        }
        Write-Output ("{0,-8} rounds={1} ms  median={2} ms  failed={3}/{4}  {5}" -f $sc.name, ($rounds -join ', '), $par[$sc.name].median_ms, $failed, (3 * $Parallel), $firstErr)
    }
    $report.parallel_docker_ps = $par

    # --- scenario 3: docker run --rm busybox true x10 ----------------------
    Write-Output ("== docker run --rm busybox true x10 ==")
    $run = [ordered]@{ ssh = $null; dockhop = $null }
    foreach ($sc in @(@{ name = 'ssh'; host = $sshHostUrl }, @{ name = 'dockhop'; host = $endpoint })) {
        $samples = New-Object System.Collections.Generic.List[double]
        $failed = 0
        for ($i = 0; $i -lt 10; $i++) {
            $sw = [System.Diagnostics.Stopwatch]::StartNew()
            $r = Invoke-DockerQuiet $sc.host @('run', '--rm', 'busybox', 'true')
            $sw.Stop()
            if ($r.Code -ne 0) { $failed++; continue }
            $samples.Add($sw.Elapsed.TotalMilliseconds)
        }
        $run[$sc.name] = Get-Stats $samples $failed
        Write-Output ("{0,-8} {1}" -f $sc.name, (Format-Stats $sc.name $run[$sc.name]))
    }
    $report.run_true_x10 = $run

    # --- scenario 4: streaming 5 MB to the client --------------------------
    Write-Output ("== streaming 5 MB: docker run --rm busybox head -c 5000000 /dev/zero ==")
    $stream = [ordered]@{ ssh = $null; dockhop = $null }
    foreach ($sc in @(@{ name = 'ssh'; host = $sshHostUrl }, @{ name = 'dockhop'; host = $endpoint })) {
        # warm-up (container start, busybox already pulled)
        $warm = Measure-Stream -DockerHost $sc.host -Bytes 5000000
        $samples = New-Object System.Collections.Generic.List[double]
        $rates = @()
        $failed = 0
        $err = ""
        for ($i = 0; $i -lt 3; $i++) {
            $s = Measure-Stream -DockerHost $sc.host -Bytes 5000000
            if ($s.bytes -ne 5000000 -or $s.code -ne 0) {
                $failed++
                if ([string]::IsNullOrWhiteSpace($err)) { $err = $s.error }
                continue
            }
            $samples.Add($s.ms)
            $rates += [math]::Round($s.mb_s, 1)
        }
        $st = Get-Stats $samples $failed
        $st['bytes_expected'] = 5000000
        $st['mb_per_s'] = @($rates)
        if (-not [string]::IsNullOrWhiteSpace($err)) { $st['first_error'] = $err }
        $stream[$sc.name] = $st
        Write-Output ("{0,-8} {1}  MB/s={2}  {3}" -f $sc.name, (Format-Stats $sc.name $st), ($rates -join ', '), $err)
    }
    $report.stream_5mb = $stream

    # --- scenario 5: reconnect after sshd restart --------------------------
    Write-Output ("== reconnect: kill sshd in the rig, time until docker ps succeeds ==")
    if ([string]::IsNullOrWhiteSpace($RigContainer)) {
        $report.reconnect = NotRun "no -RigContainer given (pass the docker container name that runs the sshd)"
        Write-Output ("not run: no -RigContainer given")
    } else {
        $prev = $ErrorActionPreference; $ErrorActionPreference = 'Continue'
        $inspect = & $dockerPath inspect $RigContainer 2>&1 | Out-Null
        $existsCode = $LASTEXITCODE
        $ErrorActionPreference = $prev
        if ($existsCode -ne 0) {
            $report.reconnect = NotRun ("docker container " + $RigContainer + " not found")
            Write-Output ("not run: docker container " + $RigContainer + " not found")
        } else {
            $rec = [ordered]@{}
            foreach ($sc in @(@{ name = 'dockhop'; host = $endpoint }, @{ name = 'ssh'; host = $sshHostUrl })) {
                # make sure the path works before we break it
                $pre = Invoke-DockerQuiet $sc.host @('ps')
                if ($pre.Code -ne 0) {
                    $rec[$sc.name] = NotRun ("docker ps through " + $sc.name + " failed before the restart: " + $pre.Out)
                    continue
                }
                $reconnectsBefore = $null
                if ($sc.name -eq 'dockhop') {
                    $st = Invoke-DockhopQuiet @('status')
                    if ($st.Code -eq 0) {
                        try { $reconnectsBefore = ($st.Out | ConvertFrom-Json).ssh.reconnects } catch { $reconnectsBefore = $null }
                    }
                }
                # 1) Kill sshd and every per-connection child (OpenSSH 9:
                #    "sshd"; OpenSSH 10: "sshd-session"/"sshd-auth") and wait
                #    for the kill to finish, so the outage is already in
                #    effect when the stopwatch starts.
                # 2) Start the stopwatch and bring sshd back 0.3 s later in a
                #    background process while the probe loop keeps trying
                #    `docker ps`. Result = literal time until docker ps
                #    succeeds again, including the scripted 300 ms outage.
                $prev = $ErrorActionPreference; $ErrorActionPreference = 'Continue'
                $null = & $dockerPath exec $RigContainer sh -c 'pkill -x sshd; pkill -x sshd-session; pkill -x sshd-auth' 2>&1
                $ErrorActionPreference = $prev
                $sw = [System.Diagnostics.Stopwatch]::StartNew()
                $restartProc = Start-RawProc -Exe $dockerPath -ArgLine ('exec "' + $RigContainer + '" sh -c "sleep 0.3; /usr/sbin/sshd"')
                $attempts = 0
                $firstErr = ""
                $ok = $false
                while ($sw.Elapsed.TotalSeconds -lt 25) {
                    $attempts++
                    $r = Invoke-DockerQuiet $sc.host @('ps')
                    if ($r.Code -eq 0) { $ok = $true; break }
                    if ([string]::IsNullOrWhiteSpace($firstErr)) {
                        $firstErr = (($r.Out -split "`r?`n") | Where-Object { $_ -ne '' } | Select-Object -Last 1)
                    }
                    Start-Sleep -Milliseconds 100
                }
                $sw.Stop()
                $null = $restartProc.StandardOutput.ReadToEndAsync()
                $null = $restartProc.StandardError.ReadToEndAsync()
                [void]$restartProc.WaitForExit()
                $restartCode = $restartProc.ExitCode
                $restartProc.Dispose()
                if (-not $ok) {
                    # sshd never came back; the measurement is meaningless.
                    $rec[$sc.name] = NotRun ("sshd restart failed in container " + $RigContainer + " (exit " + $restartCode + ")")
                    continue
                }
                $recMs = [math]::Round($sw.Elapsed.TotalMilliseconds, 1)
                $entry = [ordered]@{
                    recovered   = $ok
                    ms          = $recMs
                    attempts    = $attempts
                    first_error = $firstErr
                }
                if ($sc.name -eq 'dockhop' -and $null -ne $reconnectsBefore) {
                    $st = Invoke-DockhopQuiet @('status')
                    if ($st.Code -eq 0) {
                        try {
                            $reconnectsAfter = ($st.Out | ConvertFrom-Json).ssh.reconnects
                            $entry['reconnects_before'] = $reconnectsBefore
                            $entry['reconnects_after'] = $reconnectsAfter
                        } catch { }
                    }
                }
                $rec[$sc.name] = $entry
                if ($ok) {
                    Write-Output ("{0,-8} recovered in {1} ms after {2} attempts (first error: {3})" -f $sc.name, $entry.ms, $attempts, $firstErr)
                } else {
                    Write-Output ("{0,-8} NOT recovered within 25 s after {1} attempts (first error: {2})" -f $sc.name, $attempts, $firstErr)
                }
            }
            $report.reconnect = $rec
        }
    }

    # --- scenario 6: docker context ls -------------------------------------
    if ($SkipContext) {
        $report.context_ls = NotRun "skipped (-SkipContext)"
    } else {
        Write-Output ("== docker context ls x10 with ssh:// vs dockhop active context ==")
        $ctx = [ordered]@{}
        $prevCtx = ""
        $created = @()
        $prev = $ErrorActionPreference; $ErrorActionPreference = 'Continue'
        try {
            $prevCtx = (& $dockerPath context show 2>&1 | Out-String).Trim()
            $c1 = & $dockerPath context create dockhop-bench-ssh --description "dockhop stress temp" --docker ("host=" + $sshHostUrl) 2>&1 | Out-String
            if ($LASTEXITCODE -eq 0) { $created += 'dockhop-bench-ssh' } else { throw ("context create ssh: " + $c1.Trim()) }
            $c2 = & $dockerPath context create dockhop-bench-dh --description "dockhop stress temp" --docker ("host=" + $endpoint) 2>&1 | Out-String
            if ($LASTEXITCODE -eq 0) { $created += 'dockhop-bench-dh' } else { throw ("context create dockhop: " + $c2.Trim()) }
            foreach ($pair in @(@{ name = 'ssh'; ctx = 'dockhop-bench-ssh' }, @{ name = 'dockhop'; ctx = 'dockhop-bench-dh' })) {
                $null = & $dockerPath context use $pair.ctx 2>&1
                # warm-up
                $null = & $dockerPath context ls 2>&1
                $samples = New-Object System.Collections.Generic.List[double]
                $failed = 0
                for ($i = 0; $i -lt 10; $i++) {
                    $sw = [System.Diagnostics.Stopwatch]::StartNew()
                    $null = & $dockerPath context ls 2>&1
                    $sw.Stop()
                    if ($LASTEXITCODE -ne 0) { $failed++; continue }
                    $samples.Add($sw.Elapsed.TotalMilliseconds)
                }
                $ctx[$pair.name] = Get-Stats $samples $failed
                Write-Output ("{0,-8} {1}" -f $pair.name, (Format-Stats $pair.name $ctx[$pair.name]))
            }
            $report.context_ls = $ctx
        } catch {
            $report.context_ls = NotRun ("context timing failed: " + $_.Exception.Message)
            Write-Output ("not run: " + $_.Exception.Message)
        } finally {
            if ($prevCtx -ne "") { $null = & $dockerPath context use $prevCtx 2>&1 }
            foreach ($c in $created) { $null = & $dockerPath context rm -f $c 2>&1 }
            $ErrorActionPreference = $prev
        }
    }
} finally {
    if ($startedDockhop) { $null = Invoke-DockhopQuiet @('down') }
}

$report['finished_utc'] = (Get-Date).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
$json = $report | ConvertTo-Json -Depth 8
$file = Join-Path $OutDir ("stress-" + $stamp + ".json")
Set-Content -LiteralPath $file -Value $json -Encoding UTF8
Write-Output ("json: " + $file)
