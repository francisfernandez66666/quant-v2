# install_flow_collector_tasks.ps1 - register/unregister the three flow collector windows.
#
# Each task runs MON-FRI at one window start (09:25 / 12:55 / 15:35) and repeats every
# 3 minutes for the window duration; the launcher itself is idempotent (live lock => SKIP
# busy=1; outside window => SKIP outside_window). No /ET end-boundary is used (schtasks /ET
# pins EndBoundary to the registration day; known trap).
#
# Dry-run by default; -Apply registers, -Uninstall removes. No admin-box deployment here.
# Anchors (ASCII): FLOW_COLLECTOR_TASKS_RESULT=DRYRUN|INSTALLED|UNINSTALLED|ABORT

param(
    [string]$GatewayDir = "C:\qmt\quant-trading-v2\qmt_gateway",
    [string]$PsExe = "$env:WINDIR\System32\WindowsPowerShell\v1.0\powershell.exe",
    [string]$StartScript = "",
    [string]$TaskPrefix = "QMTF-",
    [switch]$Apply,
    [switch]$Uninstall
)

$ErrorActionPreference = "Stop"

if (-not $StartScript) { $StartScript = Join-Path $PSScriptRoot "start_flow_collector.ps1" }

# Name prefix fixed: QMTF-Flow-Collector-Start; one task per window covers its own window.
$jobs = @(
    @{ Name = "QMTF-Flow-Collector-Start-0925"; St = "09:25"; Ri = 3; Du = "02:10" },
    @{ Name = "QMTF-Flow-Collector-Start-1255"; St = "12:55"; Ri = 3; Du = "02:10" },
    @{ Name = "QMTF-Flow-Collector-Start-1535"; St = "15:35"; Ri = 3; Du = "00:55" }
)
# FACAI isolation: non-default prefix overrides the three task names in place;
# default "QMTF-" keeps the historical literals above unchanged.
if ($TaskPrefix -ne "QMTF-") {
    foreach ($j in $jobs) {
        $suffix = $j.Name.Substring("QMTF-".Length)
        $j.Name = $TaskPrefix + $suffix
    }
}
$defaultGw = "C:\qmt\quant-trading-v2\qmt_gateway"
$instanceMode = ($TaskPrefix -ne "QMTF-") -or ([string]::Equals($GatewayDir.TrimEnd('\'), $defaultGw, [System.StringComparison]::OrdinalIgnoreCase) -eq $false)

if ($Uninstall) {
    foreach ($j in $jobs) {
        if (-not $Apply) {
            Write-Host ("WOULD_DELETE task=" + $j.Name)
            continue
        }
        & schtasks /Delete /TN $j.Name /F | Out-Null
        Write-Host ("DELETED task=" + $j.Name)
    }
    Write-Host ("FLOW_COLLECTOR_TASKS_RESULT=" + $(if ($Apply) { "UNINSTALLED" } else { "DRYRUN" }))
    exit 0
}

if (-not (Test-Path $StartScript)) {
    Write-Host "FLOW_COLLECTOR_TASKS_RESULT=ABORT reason=no_start_script"
    exit 2
}
if ($instanceMode) {
    $tr = ('"{0}" -NoProfile -ExecutionPolicy Bypass -File "{1}" -GatewayDir "{2}" -RequireInstancePython' -f $PsExe, $StartScript, $GatewayDir)
} else {
    $tr = ('"{0}" -NoProfile -ExecutionPolicy Bypass -File "{1}" -GatewayDir "{2}"' -f $PsExe, $StartScript, $GatewayDir)
}

foreach ($j in $jobs) {
    $createArgs = @(
        "/Create", "/TN", $j.Name, "/SC", "WEEKLY", "/D", "MON,TUE,WED,THU,FRI",
        "/ST", $j.St, "/RI", [string]$j.Ri, "/DU", $j.Du, "/TR", $tr, "/F"
    )
    if (-not $Apply) {
        Write-Host ("WOULD_CREATE task=" + $j.Name + " SC=WEEKLY D=MON,TUE,WED,THU,FRI ST=" + $j.St + " RI=" + $j.Ri + " DU=" + $j.Du)
        continue
    }
    & schtasks @createArgs | Out-Null
    if ($LASTEXITCODE -ne 0) {
        Write-Host ("FLOW_COLLECTOR_TASKS_RESULT=ABORT reason=schtasks_failed task=" + $j.Name + " rc=" + $LASTEXITCODE)
        exit 2
    }
    Write-Host ("CREATED task=" + $j.Name + " ST=" + $j.St + " RI=" + $j.Ri + " DU=" + $j.Du)
}

Write-Host ("FLOW_COLLECTOR_TASKS_RESULT=" + $(if ($Apply) { "INSTALLED" } else { "DRYRUN" }))
