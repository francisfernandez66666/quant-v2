# stop_leg.ps1 —— 停掉本机执行腿并清空"已写给桥还没执行"的清单（§FRIEND-PROFILE 批 3）
#
# 为什么"清 bridge_cmd.json"不是多余一步：撤销动作的真实顺序是
#   先停腿 → 再清待发 → 才注销钥匙（明细 §9.3 的规则 1）。
# 只停服务不清这个文件，那台机器下次起来会把旧指令再执行一遍——
# 钥匙都撤了单照下，正是 B-N4「未登录＝结构性不能下单」的反面。
# 计数与原子写都在 leg_ops.py（真源），本脚本只调用。
param(
    [string]$GatewayDir  = "C:\qmt\quant-trading-v2\qmt_gateway",
    [string]$PythonExe   = "C:\Python312\python.exe",
    [string]$GatewayTask = "QMTF-Gateway-Ensure",
    [string]$CloseTask   = "QMTF-Close",
    [int]$GatewayPort    = 0,
    [switch]$DryRun
)

$ErrorActionPreference = "Stop"

# 1) 先把守护任务禁掉：否则"停进程 → 5 分钟后被自动拉起"，腿根本停不住。
# WQ5 / §494：禁用必须有回读证据；回读失败/非 Disabled 一律 fail nonzero，
# 绝不带着"也许还在跑"的状态去清队列或报成功。
function Fail-StopLeg([string]$reason) {
    Write-Host ("STOPLEG_RESULT=ABORT reason={0}" -f $reason)
    exit 40
}
foreach ($t in @($GatewayTask, $CloseTask)) {
    if ($DryRun) { Write-Host "STOPLEG step=disable_task task=$t"; continue }
    schtasks /Change /TN $t /DISABLE | Out-Null
    if ($LASTEXITCODE -ne 0) { Fail-StopLeg "task_disable_failed:$t" }
    # 禁用回读必须用 Get-ScheduledTask 的 State 枚举判——schtasks 的 LIST 文本在
    # zh-CN 机器上是「已禁用」，2027-01-02 真机演练实测 `-match "Disabled"` 永远判不过，
    # 会把已成功的禁用误读成 unverified 而 ABORT（locale 依赖缺陷）。
    $state = ""
    try { $state = [string](Get-ScheduledTask -TaskName $t -ErrorAction Stop).State } catch { Fail-StopLeg "task_query_failed:$t" }
    if ($state -ne "Disabled") { Fail-StopLeg "task_disable_unverified:$t" }
    Write-Host "STOPLEG step=disabled task=$t verified=1 state=$state"
}

# 2) 停网关进程（只按本机命令行匹配，绝不碰远程机器：B-N5）
# §FACAI-ISOLATION（2026-12-22）：只停命令行含本实例 "<GatewayDir>\gateway.py" 全路径的
# python 进程；只含 "gateway.py" 但路径不是本实例的（含无法判定）一律告警跳过，绝不误杀另一实例。
# WQ5：CIM 枚举异常按 unknown 处理并中止，绝不把枚举失败读成 not_running。
$gwTarget = [System.IO.Path]::GetFullPath((Join-Path $GatewayDir "gateway.py"))
$procs = @()
try {
    $allPy = Get-CimInstance Win32_Process -Filter "Name='python.exe'" -ErrorAction Stop
} catch {
    Fail-StopLeg "process_enum_unknown"
}
foreach ($p in $allPy) {
    $cl = [string]$p.CommandLine
    if (-not $cl) { continue }
    if ($cl.IndexOf($gwTarget, [System.StringComparison]::OrdinalIgnoreCase) -ge 0) {
        $procs += $p
    } elseif ($cl -match "gateway\.py") {
        Write-Host ("STOPLEG step=skip_ambiguous pid={0} reason=gateway_path_not_instance" -f $p.ProcessId)
    }
}
if (-not $procs) { Write-Host "STOPLEG step=no_process reason=not_running" }
foreach ($p in $procs) {
    if ($DryRun) { Write-Host ("STOPLEG step=kill pid={0}" -f $p.ProcessId); continue }
    Stop-Process -Id $p.ProcessId -Force
    Write-Host ("STOPLEG step=killed pid={0}" -f $p.ProcessId)
}
# WQ5 / §494：端口身份复核——未知监听或仍由本实例网关占用即中止，
# 不进入清队列/钥匙注销；$GatewayPort=0 表示本实例未配置独立网关端口。
if (-not $DryRun -and $GatewayPort -gt 0) {
    # 2027-01-02 真机演练实测：先整表枚举再按端口过滤——Get-NetTCPConnection -LocalPort
    # 在"零监听"（端口已空＝停腿成功态）时会抛 NoMatching 异常，直接 -ErrorAction Stop
    # 会把成功误读成 listener_enum_unknown 而中止。整表枚举失败才是真 unknown。
    $allListen = @()
    try { $allListen = @(Get-NetTCPConnection -State Listen -ErrorAction Stop) } catch {
        Fail-StopLeg "listener_enum_unknown"
    }
    $listeners = @($allListen | Where-Object { $_.LocalPort -eq $GatewayPort })
    foreach ($ln in $listeners) {
        $owner = $null
        try { $owner = Get-CimInstance Win32_Process -Filter ("ProcessId={0}" -f $ln.OwningProcess) -ErrorAction Stop } catch {
            Fail-StopLeg "listener_identity_unknown"
        }
        if ($owner -and ([string]$owner.CommandLine).IndexOf($gwTarget, [System.StringComparison]::OrdinalIgnoreCase) -ge 0) {
            Fail-StopLeg "listener_still_gateway"
        }
    }
    Write-Host ("STOPLEG step=listener_verified port={0}" -f $GatewayPort)
}

# 3) 清空待发命令文件 + 报剩余未交付行数（真源在 leg_ops）
$ops = Join-Path $GatewayDir "leg_ops.py"
$cmd = Join-Path $GatewayDir "bridge_cmd.json"
$db  = Join-Path $GatewayDir "data.db"
if (-not (Test-Path $ops)) {
    Write-Host "STOPLEG_RESULT=ABORT reason=no_leg_ops"
    Write-Host "HINT: 判据真源缺失时不许只停服务就往下走（清命令文件这一步会整条漏掉）"
    exit 30
}
if ($DryRun) {
    Write-Host ("STOPLEG step=clear_cmd_file file={0}" -f $cmd)
    Write-Host "STOPLEG_RESULT=DRYRUN"
    exit 0
}
& $PythonExe $ops stop-cmd --cmd $cmd --db $db
if ($LASTEXITCODE -ne 0) {
    Write-Host "STOPLEG_RESULT=ABORT reason=clear_failed exit=$LASTEXITCODE"
    exit $LASTEXITCODE
}
Write-Host "STOPLEG_RESULT=OK next=rotate_token_revoke"
Write-Host "HINT: 下一步才是注销钥匙（顺序反了＝钥匙没了、旧指令还在这台机器上等执行）"
