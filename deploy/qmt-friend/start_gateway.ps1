# start_gateway.ps1 —— 朋友机器网关纯拉起器（§FRIEND-PROFILE 批 2 补，2026-11-08）
#
# 为什么单独一个文件（而不是看门狗 /Run 自己）：watchdog GatewayEnsure 只负责"判端口 + 跑自证 +
# 触发拉起"，真正的拉起必须是一个**独立**的计划任务（QMTF-Gateway-Start），与 QMTF-Client-Start
# 同形——会话内直起会随会话被杀（10-29 实证），任务拉起的进程才活得久。
#
# 职责（极简，不抄任何业务判据）：
#   1) 读 friend.env 注入 QUANT_GATEWAY_BIND / ALLOWED_IPS 给子进程（gateway.py 据此绑定 overlay
#      地址、判来源白名单；缺了就收敛回 127.0.0.1，变成"只上报不收单"的半条命形态）；
#   2) 起服务之前先跑出厂档自证（判据真源在 gateway.py）；
#   3) 已在监听则幂等跳过；否则 Start-Process gateway.py（脱离当前 shell，进程随任务结束不亡）；
#   4) 不随交易日闸门——装填器自证与看门狗兜底都要能随时拉起。
#
# 判读锚点（纯 ASCII）：GATEWAY_START_RESULT=ALREADY|STARTED|ABORT reason=ascii
#
# 用法（计划任务 QMTF-Gateway-Start 调用）：
#   powershell -NoProfile -ExecutionPolicy Bypass -File start_gateway.ps1 -GatewayDir "C:\qmt\..."

param(
    [string]$GatewayDir = "C:\qmt\quant-trading-v2\qmt_gateway",
    [string]$PythonExe  = "C:\Python312\python.exe",
    # §FACAI-ISOLATION（2026-12-22）：实例端口。admin 缺省 8789 逐字不变；facai 由薄 wrapper 传 8790。
    [int]$GatewayPort   = 8789
)

$ErrorActionPreference = "Stop"

function Anchor($action, $reason) {
    # 只打 ASCII：中文经 PowerShell 管道会被码页换成 `?`（11-02 现网两次假象同源）
    Write-Host ("GATEWAY_START_RESULT=$action reason=$reason")
}

$cfg = Join-Path $GatewayDir "config.xt.json"
$gw  = Join-Path $GatewayDir "gateway.py"
if (-not (Test-Path $cfg)) { Anchor "ABORT" "no_config"; exit 2 }
if (-not (Test-Path $gw))  { Anchor "ABORT" "no_gateway"; exit 2 }

# 注入 friend.env（QUANT_GATEWAY_BIND / ALLOWED_IPS）给即将拉起的子进程；
# 子进程继承本脚本的环境，故先设好再 Start-Process。
$envFile = Join-Path $GatewayDir "friend.env"
if (Test-Path $envFile) {
    foreach ($ln in (Get-Content $envFile)) {
        if ($ln -match "^QUANT_GATEWAY_BIND=(.+)$") { $env:QUANT_GATEWAY_BIND = $Matches[1].Trim() }
        if ($ln -match "^ALLOWED_IPS=(.+)$")        { $env:ALLOWED_IPS = $Matches[1].Trim() }
        if ($ln -match "^PYTHON_EXE=(.+)$")         { $PythonExe = $Matches[1].Trim() }
    }
}

# §511 §WATCHDOG-LISTENER-IDENTITY：已在监听不再无条件幂等跳过——先验监听者身份
# （CommandLine 含本实例 gateway.py 全路径），再验 /health ok。
#   身份不匹配（陌生进程）→ ABORT listener_identity_mismatch（不杀、不拉起）；
#   身份未证实（CIM 异常）→ ABORT listener_identity_unknown；
#   身份匹配 + /health ok → ALREADY（幂等跳过）；
#   身份匹配 + /health 不 ok → 停本实例 PID 后继续走启动链（自愈）。
$port = $GatewayPort
$listening = Get-NetTCPConnection -State Listen -LocalPort $port -ErrorAction SilentlyContinue
if ($listening) {
    $probeHostSg = "127.0.0.1"
    $envFileSg = Join-Path $GatewayDir "friend.env"
    if (Test-Path $envFileSg) {
        foreach ($lnSg in (Get-Content $envFileSg)) {
            if ($lnSg -match "^QUANT_GATEWAY_BIND=(.+)$") {
                $bindSg = $Matches[1].Trim()
                if ($bindSg -match "^([^:]+):") { $probeHostSg = $Matches[1] }
            }
        }
    }
    if (($probeHostSg -eq "0.0.0.0") -or ($probeHostSg -eq "::") -or (-not $probeHostSg)) { $probeHostSg = "127.0.0.1" }
    $eapSg = $ErrorActionPreference
    $ErrorActionPreference = "Continue"
    $identSg = $null
    try {
        $pidSg = ($listening | Select-Object -First 1).OwningProcess
        $procSg = Get-CimInstance Win32_Process -Filter "ProcessId=$pidSg" -ErrorAction Stop
        if (-not $procSg) { throw "listener_cim_no_process" }
        $identSg = @{ Pid = $pidSg; CommandLine = [string]$procSg.CommandLine }
    } catch {
        $ErrorActionPreference = $eapSg
        Anchor "ABORT" "listener_identity_unknown"; exit 2
    }
    $ErrorActionPreference = $eapSg
    $wantGwSg = Join-Path $GatewayDir "gateway.py"
    try { $wantGwSg = [IO.Path]::GetFullPath($wantGwSg).ToLowerInvariant() } catch { $wantGwSg = $wantGwSg.ToLowerInvariant() }
    $cmdSg = [string]$identSg.CommandLine
    if (-not $cmdSg -or -not ($cmdSg.ToLowerInvariant().Contains($wantGwSg))) {
        Anchor "ABORT" "listener_identity_mismatch"; exit 2
    }
    $healthOk = $false
    try {
        $respSg = Invoke-WebRequest -Uri "http://${probeHostSg}:$port/health" -UseBasicParsing -TimeoutSec 5
        if ($respSg.StatusCode -eq 200) {
            $docSg = $respSg.Content | ConvertFrom-Json
            $healthOk = [bool]$docSg.ok
        }
    } catch { $healthOk = $false }
    if ($healthOk) { Anchor "ALREADY" "port_listening_health_ok"; exit 0 }
    # 身份已证实为本实例但 /health 不 ok → 停本实例后继续启动链（自愈）。
    Stop-Process -Id $identSg.Pid -Force -ErrorAction SilentlyContinue
    Start-Sleep -Seconds 2
}

# 起服务之前先跑出厂档自证（判据真源在 gateway.py，本脚本不复制任何规则）
# PS5.1: wrap the native call so stderr cannot kill the script under EAP=Stop.
$eapG = $ErrorActionPreference
$ErrorActionPreference = "Continue"
$pyOut = & $PythonExe $gw -c $cfg --profile-check 2>&1
$pyOut | ForEach-Object { Write-Host $_ }
$ErrorActionPreference = $eapG
if ($LASTEXITCODE -ne 0) { Anchor "ABORT" "profile_check_exit_$LASTEXITCODE"; exit 2 }

# 拉起（不随当前 shell 亡：Start-Process 脱离，进程独立存活；看门狗每 5 分钟兜底）
Start-Process -FilePath $PythonExe -ArgumentList @($gw, "-c", $cfg) -WindowStyle Hidden -WorkingDirectory $GatewayDir
Anchor "STARTED" "port=$port"
