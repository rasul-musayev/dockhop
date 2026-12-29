#Requires -Version 5.1
<#
.SYNOPSIS
Measures `docker ps` wall time against an SSH host, once over plain `ssh://`
and once through dockhop, and writes JSON result files to .team/bench/.

.DESCRIPTION
Usage (Windows PowerShell 5.1 or PowerShell 7):
  .\scripts\bench.ps1 <ssh-host> [count] [-Dockhop <path>] [-OutDir <dir>]

  <ssh-host>   host alias understood by `ssh` / `docker -H ssh://<host>`
  [count]      timed iterations per scenario (default 20)

Prerequisite: non-interactive SSH auth to the host (ssh-agent or key without
passphrase), a working `docker` CLI on PATH and a built `dockhop` binary
(set DOCKHOP_BIN or -Dockhop, or put dockhop on PATH).

Each scenario runs 2 warm-up calls, then `count` timed `docker ps` calls.
Output: one JSON object per scenario written to .team/bench/ and printed to
stdout: {scenario,n,p50_ms,p90_ms,os,client_version,remote,dockhop_version}.
Percentiles use nearest-rank on the sorted samples.

If docker, dockhop or the remote host is unavailable the script prints
"not run: <reason>" and exits 2. It never fabricates numbers.
#>
[CmdletBinding()]
param(
    [Parameter(Position = 0)][string]$RemoteHost,
    [Parameter(Position = 1)][int]$Count = 20,
    [string]$Dockhop = $env:DOCKHOP_BIN,
    [string]$OutDir = ""
)

Set-StrictMode -Version 2.0
$ErrorActionPreference = 'Stop'

function Show-Usage {
    [Console]::Error.WriteLine("usage: bench.ps1 <ssh-host> [count] [-Dockhop <path>] [-OutDir <dir>]")
    exit 2
}

function Stop-NotRun([string]$reason) {
    Write-Output ("not run: " + $reason)
    exit 2
}

if ([string]::IsNullOrWhiteSpace($RemoteHost)) { Show-Usage }
if ($Count -lt 1 -or $Count -gt 10000) { Show-Usage }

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

# Capture docker output without failing on stderr.
function Invoke-Capture {
    param([string[]]$DockerArgs)
    $prev = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        $out = & $dockerPath @DockerArgs 2>&1
        $code = $LASTEXITCODE
    } finally {
        $ErrorActionPreference = $prev
    }
    return @{ Code = $code; Out = (($out | Out-String).Trim()) }
}

# Remote reachability + versions.
$probe = Invoke-Capture @('-H', "ssh://$RemoteHost", 'version', '--format', '{{.Server.Version}}')
if ($probe.Code -ne 0 -or [string]::IsNullOrWhiteSpace($probe.Out)) {
    $firstLine = ($probe.Out -split "`r?`n" | Select-Object -First 1)
    Stop-NotRun ("remote host " + $RemoteHost + " not reachable over ssh (docker exit " + $probe.Code + "): " + $firstLine)
}
$serverVersion = ($probe.Out -split "`r?`n" | Select-Object -First 1).Trim()

$clientProbe = Invoke-Capture @('version', '--format', '{{.Client.Version}}')
if ($clientProbe.Code -ne 0) { Stop-NotRun ("could not read docker client version: " + $clientProbe.Out) }
$clientVersion = ($clientProbe.Out -split "`r?`n" | Select-Object -First 1).Trim()

# dockhop version straight from the binary.
$dockhopVersion = ""
$prevEap = $ErrorActionPreference
$ErrorActionPreference = 'Continue'
$dv = & $dockhopPath version 2>&1
$dvCode = $LASTEXITCODE
$ErrorActionPreference = $prevEap
if ($dvCode -ne 0) { Stop-NotRun ("dockhop version failed: " + (($dv | Out-String).Trim())) }
$dockhopVersion = (($dv | Out-String).Trim() -split "`r?`n")[0].Trim()

$osDesc = [System.Environment]::OSVersion.VersionString
$stamp = (Get-Date).ToUniversalTime().ToString('yyyyMMddTHHmmssZ')

function Measure-Scenario {
    param([string]$Scenario, [string]$DockerHost)

    $prevEap = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try {
        for ($i = 0; $i -lt 2; $i++) {
            & $dockerPath -H $DockerHost ps *> $null
            if ($LASTEXITCODE -ne 0) { Stop-NotRun ("warm-up docker ps failed for scenario " + $Scenario + " (exit " + $LASTEXITCODE + ")") }
        }
        $samples = New-Object System.Collections.Generic.List[double]
        for ($i = 0; $i -lt $Count; $i++) {
            $sw = [System.Diagnostics.Stopwatch]::StartNew()
            & $dockerPath -H $DockerHost ps *> $null
            $code = $LASTEXITCODE
            $sw.Stop()
            if ($code -ne 0) { Stop-NotRun ("docker ps failed for scenario " + $Scenario + " (exit " + $code + ")") }
            $samples.Add($sw.Elapsed.TotalMilliseconds)
        }
    } finally {
        $ErrorActionPreference = $prevEap
    }

    $sorted = $samples.ToArray()
    [Array]::Sort($sorted)
    $n = $sorted.Count
    $p50 = $sorted[[int][math]::Ceiling(0.50 * $n) - 1]
    $p90 = $sorted[[int][math]::Ceiling(0.90 * $n) - 1]

    $result = [ordered]@{
        scenario        = $Scenario
        n               = $n
        p50_ms          = [math]::Round($p50, 3)
        p90_ms          = [math]::Round($p90, 3)
        os              = $osDesc
        client_version  = $clientVersion
        remote          = ($RemoteHost + " (docker server " + $serverVersion + ")")
        dockhop_version = $dockhopVersion
    }
    $json = $result | ConvertTo-Json -Compress
    $file = Join-Path $OutDir ("bench-" + $Scenario + "-" + $stamp + ".json")
    Set-Content -LiteralPath $file -Value $json -Encoding UTF8
    Write-Output $json
}

# Scenario 1: plain ssh transport.
Measure-Scenario -Scenario 'ssh' -DockerHost ("ssh://" + $RemoteHost)

# Scenario 2: through dockhop.
$prevEap = $ErrorActionPreference
$ErrorActionPreference = 'Continue'
$upOut = & $dockhopPath up --host $RemoteHost 2>&1
$upCode = $LASTEXITCODE
$ErrorActionPreference = $prevEap
$upText = ($upOut | Out-String)
if ($upCode -ne 0) { Stop-NotRun ("dockhop up failed (exit " + $upCode + "): " + ($upText.Trim() -split "`r?`n")[0]) }
$endpoint = ""
foreach ($line in ($upText -split "`r?`n")) {
    if ($line.StartsWith('DOCKER_HOST=')) { $endpoint = $line.Substring('DOCKER_HOST='.Length).Trim(); break }
}
if ([string]::IsNullOrWhiteSpace($endpoint)) {
    & $dockhopPath down *> $null
    Stop-NotRun "dockhop up printed no DOCKER_HOST line"
}
try {
    Measure-Scenario -Scenario 'dockhop' -DockerHost $endpoint
} finally {
    $prevEap = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    & $dockhopPath down *> $null
    $ErrorActionPreference = $prevEap
}
