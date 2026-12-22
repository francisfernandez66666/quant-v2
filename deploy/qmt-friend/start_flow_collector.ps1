# start_flow_collector.ps1 - idempotent launcher for qmt_gateway/flow_collector.py (FLOW-INGEST-PUSH).
#
# Scheduled tasks QMTF-Flow-Collector-Start-* call this script at 09:25 / 12:55 / 15:35
# (MON-FRI) and repeat every 3 minutes across each window:
#   * Beijing wall clock is fixed UTC+8 (never relies on host timezone);
#   * outside the three windows it exits immediately with zero network / no lock / no state write;
#   * inside a window it validates config (max_body_bytes=49152, https), token file readable
#     (never prints token), lock/process liveness (alive -> SKIP busy=1), then starts the hidden
#     long-running collector process; the collector itself re-checks windows/control (enabled,
#     is_trading_day) and is fail-closed.
#
# Anchors (ASCII):
#   FLOW_COLLECTOR_START_RESULT=SKIP reason=outside_window|busy
#   FLOW_COLLECTOR_START_RESULT=STARTED pid=... log=...
#   FLOW_COLLECTOR_START_RESULT=ABORT reason=ascii

param(
    [string]$GatewayDir = "C:\qmt\quant-trading-v2\qmt_gateway",
    [string]$PythonExe = "",
    [switch]$RequireInstancePython
)

$ErrorActionPreference = "Stop"

function Anchor($action, $reason) {
    Write-Host ("FLOW_COLLECTOR_START_RESULT=$action reason=$reason")
}

# 1) Fixed UTC+8 window gate FIRST (zero network/lock/state outside).
$bj = [DateTime]::UtcNow.AddHours(8)
$hm = $bj.ToString("HH:mm")
$windows = @(
    @("09:25", "11:35"),
    @("12:55", "15:05"),
    @("15:35", "16:30")
)
$inWindow = $false
foreach ($w in $windows) {
    if ($hm -ge $w[0] -and $hm -le $w[1]) { $inWindow = $true; break }
}
if (-not $inWindow) {
    Anchor "SKIP" "outside_window"
    exit 0
}

$cfgPath = Join-Path $GatewayDir "flow_collector.json"
$collectorPy = Join-Path $GatewayDir "flow_collector.py"
if (-not (Test-Path $cfgPath)) { Anchor "ABORT" "no_config"; exit 2 }
if (-not (Test-Path $collectorPy)) { Anchor "ABORT" "no_collector"; exit 2 }

try {
    $cfg = Get-Content -Raw -Encoding UTF8 -Path $cfgPath | ConvertFrom-Json
} catch {
    Anchor "ABORT" "bad_config_json"
    exit 2
}
if ([int]$cfg.max_body_bytes -ne 49152) { Anchor "ABORT" "bad_max_body_bytes"; exit 2 }
if (-not ($cfg.cloud_url -match '^https://')) { Anchor "ABORT" "bad_cloud_url"; exit 2 }
if (-not $cfg.token_file) { Anchor "ABORT" "no_token_file"; exit 2 }
$tokenFile = [string]$cfg.token_file
if (-not (Test-Path $tokenFile)) { Anchor "ABORT" "token_file_absent"; exit 2 }
if ((Get-Item $tokenFile).Length -lt 16) { Anchor "ABORT" "token_file_empty"; exit 2 }
Write-Host "FLOW_COLLECTOR_START_CHECK token_present=1 max_body_bytes=49152"

# 2) Python resolution: explicit arg -> friend.env PYTHON_EXE -> default.
if (-not $PythonExe) {
    $envFile = Join-Path $GatewayDir "friend.env"
    if (Test-Path $envFile) {
        foreach ($ln in (Get-Content $envFile)) {
            if ($ln -match "^PYTHON_EXE=(.+)$") { $PythonExe = $Matches[1].Trim() }
        }
    }
}
# FACAI isolation: non-default instance (or explicit -RequireInstancePython) must not
# silently fall back to admin's C:\Python312\python.exe.
$defaultGw = "C:\qmt\quant-trading-v2\qmt_gateway"
$isInstance = $RequireInstancePython -or ([string]::Equals($GatewayDir.TrimEnd('\'), $defaultGw, [System.StringComparison]::OrdinalIgnoreCase) -eq $false)
if (-not $PythonExe) {
    if ($isInstance) { Anchor "ABORT" "no_instance_python"; exit 2 }
    $PythonExe = "C:\Python312\python.exe"
}
if (-not (Test-Path $PythonExe)) { Anchor "ABORT" "python_absent"; exit 2 }

# 3) Lock/process liveness: live pid => idempotent skip. Dead pid lock is left for the
#    collector's own O_EXCL stale-lock takeover (it also handles corrupt lock files).
$stateDir = [string]$cfg.state_dir
if (-not $stateDir) { $stateDir = $GatewayDir }
$lockPath = Join-Path $stateDir "flow_collector.lock"
if (Test-Path $lockPath) {
    $pidVal = 0
    try {
        $raw = (Get-Content -Raw -Path $lockPath).Trim()
        $part = ($raw -split "\|")[0]
        [void][int]::TryParse($part, [ref]$pidVal)
    } catch { $pidVal = 0 }
    if ($pidVal -gt 0) {
        $proc = Get-Process -Id $pidVal -ErrorAction SilentlyContinue
        if ($proc) {
            Anchor "SKIP" "busy"
            Write-Host "FLOW_COLLECTOR_START_CHECK busy=1 pid=$pidVal"
            exit 0
        }
    }
}

# 4) Rolling logs (bounded two generations, no token/response bodies written here).
$logDir = Join-Path $GatewayDir "logs"
if (-not (Test-Path $logDir)) { New-Item -ItemType Directory -Path $logDir -Force | Out-Null }
$outLog = Join-Path $logDir "flow_collector.log"
$errLog = Join-Path $logDir "flow_collector.err.log"
foreach ($lf in @($outLog, $errLog)) {
    if (Test-Path $lf) {
        $prev = $lf + ".1"
        if (Test-Path $prev) { Remove-Item -Force $prev -ErrorAction SilentlyContinue }
        Move-Item -Force $lf $prev -ErrorAction SilentlyContinue
    }
}

# 5) Launch the long-running collector loop hidden (survives this scheduled task). The
#    collector itself enforces windows/control/TLS (default urllib certificate validation).
$argLine = ('-u "{0}" --config "{1}"' -f $collectorPy, $cfgPath)
$proc = Start-Process -FilePath $PythonExe -ArgumentList $argLine -WindowStyle Hidden `
    -WorkingDirectory $GatewayDir -RedirectStandardOutput $outLog -RedirectStandardError $errLog -PassThru
if (-not $proc) { Anchor "ABORT" "spawn_failed"; exit 2 }
Anchor "STARTED" ("pid=" + $proc.Id)
