# Guest-side GBot updater. Launched by the host's scripts/update-guest.sh
# through the guest daemon's cua MCP endpoint:
#   cmd /c powershell -NoProfile -ExecutionPolicy Bypass -File <this> ...
# cmd reads the script straight off the share — no ShellExecute, which would
# raise the Open-File zone warning for a dotted UNC path — and the arguments
# arrive as a process command line, not keystrokes.
#
# Contract with the host:
#   writes gb-update-status.txt  (next to this script) — one line per stage
#   writes gb-update-result.json (next to this script) — always written: the
#   verdict, ok or the error
#
# The installer is copied locally before running so a share hiccup mid-install
# cannot corrupt the run; every MD5 the host passes is verified. The old
# daemon is killed here — the cua channel the trigger rode in on dies with it,
# which is fine: this process is independent of the daemon.
param(
    [Parameter(Mandatory)] [string] $Installer,
    [Parameter(Mandatory)] [string] $InstallerMd5,
    [string] $BinRel = '.gbot\bin\gbot.exe',
    [string] $BinMd5 = '',
    [int[]]  $HealthPorts = @(8765, 8766)
)
$ErrorActionPreference = 'Stop'
$status = Join-Path $PSScriptRoot 'gb-update-status.txt'
$result = Join-Path $PSScriptRoot 'gb-update-result.json'
function Log($msg) { "$(Get-Date -Format o) $msg" | Out-File -Append -Encoding utf8 $status }
function Fail($msg) {
    Log "FAIL $msg"
    @{ ok = $false; error = "$msg"; finishedAt = (Get-Date -Format o) } |
        ConvertTo-Json | Out-File -Encoding utf8 $result
    exit 1
}
try {
    $exe = Join-Path $env:TEMP 'gb-update.exe'

    Log "stage=copy src=$Installer"
    Copy-Item $Installer $exe -Force

    Log 'stage=verify-installer'
    $md5 = (Get-FileHash $exe -Algorithm MD5).Hash.ToLower()
    if ($md5 -ne $InstallerMd5) { Fail "installer md5 mismatch: $md5 want $InstallerMd5" }

    Log 'stage=kill'
    # Guarded: with EAP=Stop, taskkill's stderr on a not-running process would
    # surface as a NativeCommandError and fail the run on a benign condition.
    if (Get-Process gbot -ErrorAction SilentlyContinue) {
        taskkill /IM gbot.exe /F | Out-Null
        $deadline = (Get-Date).AddSeconds(30)
        while ((Get-Date) -lt $deadline -and (Get-Process gbot -ErrorAction SilentlyContinue)) {
            Start-Sleep -Milliseconds 500
        }
        if (Get-Process gbot -ErrorAction SilentlyContinue) { Fail 'gbot.exe survived taskkill' }
    } else {
        Log 'no gbot.exe running'
    }

    Log 'stage=install'
    $p = Start-Process $exe -ArgumentList '/S' -Wait -PassThru
    Log "install exit=$($p.ExitCode)"
    if ($p.ExitCode -ne 0) { Fail "installer exit code $($p.ExitCode)" }

    $bin = Join-Path $env:USERPROFILE $BinRel
    Log "stage=verify-bin path=$bin"
    if (-not (Test-Path $bin)) { Fail "installed exe missing: $bin" }
    if ($BinMd5) {
        $bmd5 = (Get-FileHash $bin -Algorithm MD5).Hash.ToLower()
        if ($bmd5 -ne $BinMd5) { Fail "installed exe md5 mismatch: $bmd5 want $BinMd5" }
    }

    Log 'stage=launch'
    # Explicit -d: Start-Process runs with PowerShell's console as parent, so
    # a bare launch would AttachConsole-succeed and flip the daemon-mode gate
    # into a hidden TUI (console-TUI is for interactive cmd runs only).
    Start-Process $bin -ArgumentList '-d'

    Log "stage=health ports=$($HealthPorts -join ',')"
    $deadline = (Get-Date).AddSeconds(90)
    $healthy = $false
    while ((Get-Date) -lt $deadline -and -not $healthy) {
        foreach ($port in $HealthPorts) {
            try {
                $r = Invoke-WebRequest "http://127.0.0.1:$port/" -UseBasicParsing -TimeoutSec 3
                if ($r.StatusCode -eq 200) { $healthy = $true; Log "health ok port=$port"; break }
            } catch { }
        }
        if (-not $healthy) { Start-Sleep -Seconds 2 }
    }
    if (-not $healthy) { Fail "daemon silent on $($HealthPorts -join ',') for 90s" }

    @{ ok = $true; finishedAt = (Get-Date -Format o) } | ConvertTo-Json | Out-File -Encoding utf8 $result
    Log 'DONE'
} catch {
    Fail "$_"
}
