# install_tasks.ps1 —— 朋友机器上四个计划任务的注册/注销（§FRIEND-PROFILE 批 2，2026-11-02）
#
# 为什么必须是计划任务而不是脚本自己常驻：
#   1) QMT 客户端要求交互式桌面会话，服务账号起不来（现网同形：QMT-Ensure-Running 走计划任务）；
#   2) 10-29 实证——在 ssh/远程会话里直接 Start-Process 拉客户端，进程随会话被杀；
#   3) 看门狗自己死了也要有人再把它叫起来（任务计划就是那个"守门人的守门人"）。
#
# 九个任务（名字固定，卸载按全部逐个删）：
#   QMTF-Client-Ensure   盘中每 3 分钟 → watchdog -Mode ClientEnsure  （交易日/时段闸内判客户端在不在，掉了就补拉）
#                         §KEEPALIVE-20261112：原为 DAILY 08:35 单次，那一次若判交易日失败或客户端
#                         晚于 08:35 才登录/崩掉，整天不再补拉 —— 11-12 现网即因此整天无 QMT、
#                         网关 8789 closed、云端 external-brain-3 拒发所有买入单。
#                         §CLIENT-REVIVE-BOOT（2026-11-23）：节拍 10 分钟 → 3 分钟（只是 Get-Process
#                         一次，成本可忽略），另加开机触发器（Delay=PT90S）+ StartWhenAvailable ——
#                         11-23 09:55 重启后没有任何东西拉起客户端，09:55:56 靠人工。
#   QMTF-Client-Start    按需被调用    → 直接起 XtItClient.exe（/IT 交互式，客户端唯一合法拉起通道）
#   QMTF-Gateway-Start   按需被调用    → 直接拉起 gateway.py（读 friend.env 注入 QUANT_GATEWAY_BIND/ALLOWED_IPS；
#                                     无交易日闸门，纯拉起，装填器自证与看门狗兜底都走它）
#   QMTF-Gateway-Ensure  每 5 分钟     → watchdog -Mode GatewayEnsure  （未监听才调 Gateway-Start，起前跑 profile-check）
#   QMTF-Close           每 5 分钟     → watchdog -Mode Close          （脚本内部 15:30 前直接 retry，任务不必做时段判断）
#   QMTF-Carrier-Update  每日 15:40    → carrier_run.ps1（carrier_updater --once）
#   QMTF-Carrier-Update-Intraday  每日 09:30 起每 30 分钟 × 5h30m → carrier_run.ps1 -Intraday
#                         （2026-12-30 owner 裁决：盘中载体下发 10 → 30 分钟；T10 Uplink-Hot 10 分钟不动）
#   QMTF-Uplink          每日 08:50 起每 1 分钟 × 6h50m → report_run.ps1（report_uplink --once）
#                         （§WIRING-12 2026-11-17：08:50–15:40 盘中把持仓/可用余额/委托/成交
#                         「变了才发」上行覆盖——这是让手动 App 卖出在 1 分钟内回传云端的腿；
#                         运营机早有 QMTF-Uplink，friend 包历史上缺这条，一对多回传缺一半。）
#                         §UPLINK-CADENCE（2026-11-23）：原为 MINUTE + /ET 15:40，而 /ET 会把
#                         EndBoundary 钉在注册当天（T7 在 11-18 踩过同一个坑）⇒ 改 DAILY + /RI 1 + /DU 06:50。
#   QMTF-Export-Archive  每日 07:10    → archive_exports.ps1（§EXPORT-ARCHIVE 2026-11-23：
#                         D:\qmt 导出按日归档，15.5 万文件 → 今日+昨日，上行腿单轮 494 秒的真因之一）
#
# 边界：本脚本只在**本机**注册/删除任务（B-N5：对广州零权限；不出现远程计算机名/PSRemoting）。
# 缺省 **只打印不注册**（dry-run），必须显式 -Apply——与 ensure_friend_gateway_config.ps1 同纪律。
#
# 用法：
#   .\install_tasks.ps1                 # 只打印将要注册的九条
#   .\install_tasks.ps1 -Apply          # 真注册（交互式，/IT）
#   .\install_tasks.ps1 -Apply                # 注册成 SYSTEM（默认；会话注销也能跑）
#   .\install_tasks.ps1 -Apply -Interactive   # 回到 /IT 语义（有桌面会话的机器）
#   .\install_tasks.ps1 -Uninstall -Apply

param(
    [string]$GatewayDir  = "C:\qmt\quant-trading-v2\qmt_gateway",
    [string]$Watchdog    = "",
    [string]$QmtExe      = "C:\Program Files (x86)\东莞证券QMT实盘交易端\bin.x64\XtItClient.exe",
    [string]$PsExe       = "$env:WINDIR\System32\WindowsPowerShell\v1.0\powershell.exe",
    [string]$PythonExe   = "C:\Python312\python.exe",
    # §EXPORT-ARCHIVE（2026-11-23）：归档脚本路径（与本脚本同目录分发）。
    [string]$ArchiveScript = "",
    # §FACAI-ISOLATION（2026-12-22）：实例隔离参数。全部带原默认值；admin 不传 = 旧行为逐字不变。
    #   -TaskPrefix 非空 ⇒ 十条任务名换成 <prefix><suffix>，且 T1/T3/T4/T6/T9/历史同步改走薄 wrapper
    #   （schtasks /TR 261 字符上限：facai 的 QMT/网关全路径塞不进命令行）。
    [string]$TaskPrefix = "",
    [string]$InstanceName = "",
    [int]$GatewayPort = 8789,
    [string]$ExportRoot = "",
    [string]$ArchiveRoot = "",
    [string]$ArchiveInstance = "",
    [string]$BridgeDir = "",
    [string]$QmtRoot = "",
    [string]$ToolsDir = "",
    [string]$HistoryScript = "",
    [string]$SourceDataDir = "",
    [string]$TargetDataDir = "",
    [switch]$Apply,
    [switch]$Uninstall,
    # §SYSTEM-TASKS（2026-11-20 现场）：置位时把任务注册成 SYSTEM（ServiceAccount, Highest）而不是
    # 交互式（/IT）。为什么需要它：盒子的交互式会话一注销，**所有 /IT 任务都不再执行**——
    # schtasks /Run 返回"成功"、LastRunTime 却冻结不动，网关/客户端随即停摆且无法自愈
    # （当天 12:2x 起全部静默，13:35 网关进程消失，盘中 UAT 做不成）。
    # 实测：XtItClient.exe 在 SessionId=0 下存活并正常加载策略（v141/v142 都成功 re-init），
    # 所以这条路可用。默认仍走 /IT（有桌面会话时更贴近"谁登录谁拉起"），
    # owner 2026-11-20 裁决：**默认就是 SYSTEM**（无人值守是常态；有桌面会话的机器加 -Interactive
    # 才回 /IT）。理由：交互式会话一注销，所有 /IT 任务静默不执行，而现网那台机器长期无人值守。
    [switch]$RunAsSystem = $true,
    # 反向开关：想回到"谁登录谁拉起"的 /IT 语义时显式加它。
    [switch]$Interactive
)

$ErrorActionPreference = "Stop"

if ($Interactive) { $RunAsSystem = $false }

if (-not $Watchdog) {
    if ($ToolsDir) { $Watchdog = Join-Path $ToolsDir "watchdog.ps1" }
    else { $Watchdog = Join-Path $PSScriptRoot "watchdog.ps1" }
}
if (-not (Test-Path $Watchdog)) {
    Write-Host "TASKS_RESULT=ABORT reason=no_watchdog path=$Watchdog"
    exit 2
}
if (-not $ArchiveScript) { $ArchiveScript = Join-Path $PSScriptRoot "archive_exports.ps1" }

$T1 = "QMTF-Client-Ensure"
$T2 = "QMTF-Client-Start"
$T3 = "QMTF-Gateway-Ensure"
$T4 = "QMTF-Close"
# 第五条（11-05 补，owner 11-04 原话"每天收盘后这些规则自动更新一次"）：
# 内置策略自己不能更新自己（不落文件、不联网），所以更新动作必须由这台机器上的普通进程做。
# 15:40 是刻意选的：收盘结算与三份快照已落（15:00/15:30 那条关闭腿之后），且离次日 08:35 拉起还够远。
$T5 = "QMTF-Carrier-Update"
# 第六条：网关纯拉起任务（与 QMTF-Client-Start 同形——只负责把进程拉起来，不随会话亡）。
#   看门狗 GatewayEnsure 与装填器 enroll 都经它拉起网关；自身无交易日闸门。
$T6 = "QMTF-Gateway-Start"
# 第七条（§NEWS-GATE 2026-11-12 owner 裁决：盘中拉取走计划任务）：09:30–15:00 每 30 分钟（2026-12-30 起）
# 跑 carrier_run.ps1 -Intraday —— carrier_updater --intraday 只投递带 intraday_priority 的
# 反转清单（普通版本推进留给 15:40 班次），投递即有序重启客户端（owner 已勾「重启自动运行」）。
#
# §INTRADAY-TRIGGER-FIX（2026-11-18，现网实锤）：这条任务此前用 /SC MINUTE /ST 09:30
# **外加 /ET 15:00** 注册。schtasks 的 /ET 是「结束边界」而不是「每天到点的窗口终点」——
# 它把 EndBoundary 钉成**注册当天** 15:00（盒子上的实测读数：StartBoundary=2026-11-16T09:30、
# EndBoundary=2026-11-16T15:00），于是这条任务只在装机那天跑过，之后永远不再触发：
# 11-18 云端 10:00 发布 v75（intraday_priority=true）躺在清单里一小时无人拉取，
# 盘中载体一直停在 09:34 装上的 v74。
# 现在改用 **DAILY + /RI 30 + /DU 05:30**：每天 09:30 起、每 30 分钟一轮、连跑 5 小时 30 分
# 到 15:00 收工，且**没有 EndBoundary**（次日照旧）。盒子实测该形态
# START=…T09:30 / END=空 / REP_INTERVAL=PT30M / REP_DURATION=PT5H30M。
$T7 = "QMTF-Carrier-Update-Intraday"
# §WIRING-12 2026-11-17：回报腿调度。运营机早有 QMTF-Uplink、friend 包历史上没有 ⇒
# 朋友那 M 根腿只烘数据不下报（一对多回传缺一半）。这条每 1 分钟跑 report_uplink --once
# （交易时段内、时段闸在 report_uplink/导出节奏里），把持仓/可用余额/委托/成交上行覆盖。
$T8 = "QMTF-Uplink"
# §EXPORT-ARCHIVE（2026-11-23）：D:\qmt 导出按日归档。07:10 刻意选在收盘导出全部落盘之后、
# 08:35 pregen 之前——每天开工前把树收回到「今日+昨日」，上行腿与发现层都省两个数量级。
$T9 = "QMTF-Export-Archive"
# §HUANGTAI P4（2026-12-07）：10s 观测证据热腿。DAILY/St=09:30/Ri=10/Du=06:00
# （到 15:30，与盘中载体腿同窗）；与 T8 共用 report_uplink 的 .uplink.lock，
# 只发 holdings_watch,carrier_shadow，绝不发 fills（fills 仍只走 T8）。
$T10 = "QMTF-Uplink-Hot"
$T11 = "QMTF-Client-BootStart"
$T12 = "QMTF-" + "Daily-Reboot"

# §FACAI-ISOLATION（2026-12-22）：实例前缀覆盖。admin 不传 -TaskPrefix ⇒ 上面十条旧字面量
# 一个字节都不变；facai 传 QMTFF- ⇒ 十条任务名统一换前缀，卸载/复读也走同一组变量。
$TaskPrefix = ([string]$TaskPrefix).Trim()
$InstanceMode = ($TaskPrefix -ne "" -and $TaskPrefix -ne "QMTF-")
# admin 经 §8-8 同步重注册时显式传 -ToolsDir/-QmtExe（走 wrapper 以传全路径 QmtExe，
# 规避 /TR 261 字符上限）；不传任何实例参数保持旧动作形态逐字不变。
$WrapperMode = ($InstanceMode -or $ToolsDir -ne "")
if ($InstanceMode) {
    $T1 = "${TaskPrefix}Client-Ensure"
    $T2 = "${TaskPrefix}Client-Start"
    $T3 = "${TaskPrefix}Gateway-Ensure"
    $T4 = "${TaskPrefix}Close"
    $T5 = "${TaskPrefix}Carrier-Update"
    $T6 = "${TaskPrefix}Gateway-Start"
    $T7 = "${TaskPrefix}Carrier-Update-Intraday"
    $T8 = "${TaskPrefix}Uplink"
    $T9 = "${TaskPrefix}Export-Archive"
    $T10 = "${TaskPrefix}Uplink-Hot"
    $T11 = "${TaskPrefix}Client-BootStart"
    if (-not $ToolsDir) {
        Write-Host "TASKS_RESULT=ABORT reason=no_tools_dir（实例任务必须指向持久 tools 目录，不能指临时解压目录）"
        exit 2
    }
}
$TH = "${TaskPrefix}History-Sync"

function Tr($mode) {
    if ($WrapperMode) {
        return ('"{0}" -NoProfile -ExecutionPolicy Bypass -File "{1}" -Mode {2}' -f `
            $PsExe, (Join-Path $ToolsDir "watchdog_instance.ps1"), $mode)
    }
    return ('"{0}" -NoProfile -ExecutionPolicy Bypass -File "{1}" -Mode {2} -GatewayDir "{3}"' -f `
        $PsExe, $Watchdog, $mode, $GatewayDir)
}

function StartGatewayEntry([string]$defaultPath) {
    if ($WrapperMode) { return (Join-Path $ToolsDir "start_gateway_instance.ps1") }
    return $defaultPath
}

function ArchiveEntry([string]$defaultPath) {
    if ($InstanceMode) { return (Join-Path $ToolsDir "archive_instance.ps1") }
    return $defaultPath
}

function HistoryEntry([string]$defaultPath) {
    if ($InstanceMode) { return (Join-Path $ToolsDir "history_sync_instance.ps1") }
    return $defaultPath
}

if ($Uninstall) {
    $uninstallNames = @($T1, $T2, $T3, $T4, $T5, $T6, $T7, $T8, $T9, $T10, $T11)
    if (-not $InstanceMode) { $uninstallNames += $T12 }
    if ($InstanceMode) { $uninstallNames += $TH }
    foreach ($t in $uninstallNames) {
        if (-not $Apply) {
            Write-Host ("WOULD_DELETE task={0}" -f $t)
            continue
        }
        schtasks /Delete /TN $t /F | Out-Null
        Write-Host ("DELETED task={0}" -f $t)
    }
    Write-Host ("TASKS_RESULT={0}" -f $(if ($Apply) { "UNINSTALLED" } else { "DRYRUN" }))
    exit 0
}

# 九条注册。schtasks 的 /TR 里嵌套引号只能按这种写法转义，PS 5.1 没有更干净的等价物。
$jobs = @(
    # §CLIENT-REVIVE-BOOT（2026-11-23）：节拍 10 → 3 分钟（3 分钟一次 Get-Process 的成本可忽略）。
    @{ Name = $T1; Sc = "MINUTE"; Mn = 3; St = "08:25"; Tr = (Tr "ClientEnsure"); It = $true },
    @{ Name = $T2; Sc = "ONCE";  St = "23:59"; Tr = ('"{0}"' -f $QmtExe); It = $true },
    @{ Name = $T3; Sc = "MINUTE"; Mn = 5; Tr = (Tr "GatewayEnsure"); It = $false },
    @{ Name = $T4; Sc = "MINUTE"; Mn = 5; Tr = (Tr "Close"); It = $false },
    @{ Name = $T6; Sc = "ONCE";  St = "23:59"; It = $false;
       Tr = $(if ($WrapperMode) {
             '"{0}" -NoProfile -ExecutionPolicy Bypass -File "{1}"' -f `
               $PsExe, (StartGatewayEntry (Join-Path $PSScriptRoot "start_gateway.ps1"))
         } else {
             '"{0}" -NoProfile -ExecutionPolicy Bypass -File "{1}" -GatewayDir "{2}"' -f `
               $PsExe, (Join-Path $PSScriptRoot "start_gateway.ps1"), $GatewayDir
         }) },
    @{ Name = $T5; Sc = "DAILY"; St = "15:40"; It = $false;
       Tr = ('"{0}" -NoProfile -ExecutionPolicy Bypass -File "{1}"' -f `
             $PsExe, (Join-Path $GatewayDir "carrier_run.ps1")) },
    @{ Name = $T7; Sc = "DAILY"; St = "09:30"; Ri = 30; Du = "05:30"; It = $false;
       Tr = ('"{0}" -NoProfile -ExecutionPolicy Bypass -File "{1}" -Intraday' -f `
             $PsExe, (Join-Path $GatewayDir "carrier_run.ps1")) },
    # §UPLINK-CADENCE（2026-11-23）：原 `Sc="MINUTE"; Mn=1; St="08:50"; Et="15:40"` ——
    # /ET 会把 EndBoundary 钉在注册当天（T7 于 11-18 已踩过同一坑，T8 当时没改）。
    # 改 DAILY + /RI 1 + /DU 06:50：08:50→15:40，每天重来，没有 EndBoundary。
    @{ Name = $T8; Sc = "DAILY"; St = "08:50"; Ri = 1; Du = "06:50"; It = $false;
       Tr = ('"{0}" -NoProfile -ExecutionPolicy Bypass -File "{1}"' -f `
             $PsExe, (Join-Path $GatewayDir "report_run.ps1")) },
    @{ Name = $T9; Sc = "DAILY"; St = "07:10"; It = $false;
       Tr = ('"{0}" -NoProfile -ExecutionPolicy Bypass -File "{1}"' -f `
             $PsExe, (ArchiveEntry $ArchiveScript)) },
    # §HUANGTAI P4：DAILY + /RI 10 + /DU 06:00，不用 /ET（/ET 会把结束边界钉在注册当天）。
    @{ Name = $T10; Sc = "DAILY"; St = "09:30"; Ri = 10; Du = "06:00"; It = $false;
       Tr = ('"{0}" -NoProfile -ExecutionPolicy Bypass -File "{1}"' -f `
             $PsExe, (Join-Path $GatewayDir "report_run_hot.ps1")) },
    # §DAILY-REBOOT-BOOTSTART：开机后走 BootStart（无时段闸，仅当本实例客户端未运行才拉起）。
    @{ Name = $T11; Sc = "ONCE"; St = "23:59"; Tr = (Tr "BootStart"); It = $false }
)

# §FACAI-ISOLATION（2026-12-22）：dry-run 零写盘（wrapper 也不落盘）。只有 -Apply 才写。
if ($WrapperMode -and $Apply -and -not (Test-Path $ToolsDir)) {
    New-Item -ItemType Directory -Path $ToolsDir -Force | Out-Null
}
function Write-Entry([string]$path, [string]$content) {
    if (-not $Apply) {
        Write-Host ("WOULD_WRITE script={0}" -f $path)
        return
    }
    $enc = New-Object System.Text.UTF8Encoding($false)
    foreach ($ch in $content.ToCharArray()) { if ([int]$ch -gt 127) { $enc = New-Object System.Text.UTF8Encoding($true); break } }
    [System.IO.File]::WriteAllText($path, $content, $enc)
    Write-Host ("WROTE {0}" -f (Split-Path -Leaf $path))
}

# carrier_run.ps1: short /TR wrapper for T5; python comes from friend.env (261-char /TR limit)
$carrierRun = Join-Path $GatewayDir "carrier_run.ps1"
$carrierRunSrc = @'
# carrier_run.ps1 - run carrier_updater once; python path comes from friend.env
# (schtasks /TR is capped at 261 chars, so the python path must NOT be inline)
# §NEWS-GATE 2026-11-12: -Intraday -> carrier_updater --intraday (only applies manifests
# flagged intraday_priority, i.e. reversal-triggered mid-day re-bakes; normal promotion
# stays with the 15:40 shift).
param([string]$GatewayDir = "C:\qmt\quant-trading-v2\qmt_gateway", [switch]$Intraday)
$envFile = Join-Path $GatewayDir "friend.env"
$py = "python"
if (Test-Path $envFile) {
    foreach ($ln in (Get-Content $envFile)) {
        if ($ln -match "^PYTHON_EXE=(.+)$") { $py = $Matches[1].Trim() }
    }
}
$cu = Join-Path $GatewayDir "carrier_updater.py"
$cfg = Join-Path $GatewayDir "config.xt.json"
$extra = @()
if ($Intraday) { $extra += "--intraday" }
$eap = $ErrorActionPreference
$ErrorActionPreference = "Continue"
$out = & $py $cu --once $extra --config $cfg 2>&1
$ErrorActionPreference = $eap
$out | ForEach-Object { Write-Host $_ }
exit $LASTEXITCODE
'@
# §FACAI-ISOLATION：非默认实例的转发脚本默认目录改为本实例目录（admin 不传时逐字节不变）。
if ($GatewayDir -ne "C:\qmt\quant-trading-v2\qmt_gateway") {
    $carrierRunSrc = $carrierRunSrc.Replace("C:\qmt\quant-trading-v2\qmt_gateway", $GatewayDir)
}
Write-Entry $carrierRun $carrierRunSrc

# report_run.ps1: /TR wrapper for T8 QMTF-Uplink. Runs report_uplink --once every minute
# (trading session). This is what makes a MANUAL App sell show up in the cloud within ~1 min:
# the QMT client re-exports 持仓/资产 every ~10s, report_uplink re-reads and posts the changed
# hash. force-consume rides the carrier shifts (T5/T7), which run report_uplink --force.
$reportRun = Join-Path $GatewayDir "report_run.ps1"
$reportRunSrc = @'
# report_run.ps1 - run report_uplink once; python path comes from friend.env (261-char /TR limit)
param([string]$GatewayDir = "C:\qmt\quant-trading-v2\qmt_gateway")
$envFile = Join-Path $GatewayDir "friend.env"
$py = "python"
if (Test-Path $envFile) {
    foreach ($ln in (Get-Content $envFile)) {
        if ($ln -match "^PYTHON_EXE=(.+)$") { $py = $Matches[1].Trim() }
    }
}
$ru = Join-Path $GatewayDir "report_uplink.py"
$cfg = Join-Path $GatewayDir "config.xt.json"
if (-not (Test-Path $ru)) { Write-Host "REPORT_UPLINK result=missing_script"; exit 2 }
$eap = $ErrorActionPreference
$ErrorActionPreference = "Continue"
$out = & $py $ru --config $cfg --once 2>&1
$ErrorActionPreference = $eap
$out | ForEach-Object { Write-Host $_ }
exit $LASTEXITCODE
'@
if ($GatewayDir -ne "C:\qmt\quant-trading-v2\qmt_gateway") {
    $reportRunSrc = $reportRunSrc.Replace("C:\qmt\quant-trading-v2\qmt_gateway", $GatewayDir)
}
Write-Entry $reportRun $reportRunSrc

# report_run_hot.ps1: /TR wrapper for T10 QMTF-Uplink-Hot. 与 T8 同一 python 取数姿势
# （friend.env），只把 --types 收窄到持仓观测 + 影子判定；python 路径仍不进 /TR。
$reportRunHot = Join-Path $GatewayDir "report_run_hot.ps1"
$reportRunHotSrc = @'
# report_run_hot.ps1 - 10s 观测证据上行；python path comes from friend.env (261-char /TR limit)
# §HUANGTAI P4 2026-12-07 / §SELL-OBS-HOTRELOAD 2026-12-18: T10 只发 holdings_watch,carrier_shadow,sell_obs_snapshot，fills 仍走 T8。
param([string]$GatewayDir = "C:\qmt\quant-trading-v2\qmt_gateway")
$envFile = Join-Path $GatewayDir "friend.env"
$py = "python"
if (Test-Path $envFile) {
    foreach ($ln in (Get-Content $envFile)) {
        if ($ln -match "^PYTHON_EXE=(.+)$") { $py = $Matches[1].Trim() }
    }
}
$ru = Join-Path $GatewayDir "report_uplink.py"
$cfg = Join-Path $GatewayDir "config.xt.json"
if (-not (Test-Path $ru)) { Write-Host "REPORT_UPLINK result=missing_script"; exit 2 }
$eap = $ErrorActionPreference
$ErrorActionPreference = "Continue"
$out = & $py $ru --config $cfg --once --types holdings_watch,carrier_shadow,sell_obs_snapshot 2>&1
$ErrorActionPreference = $eap
$out | ForEach-Object { Write-Host $_ }
exit $LASTEXITCODE
'@
if ($GatewayDir -ne "C:\qmt\quant-trading-v2\qmt_gateway") {
    $reportRunHotSrc = $reportRunHotSrc.Replace("C:\qmt\quant-trading-v2\qmt_gateway", $GatewayDir)
}
Write-Entry $reportRunHot $reportRunHotSrc

# §FACAI-ISOLATION（2026-12-22）：facai 薄 wrapper（方案 B，owner §8-9 已裁）。
# 每个需要实例参数的任务入口生成一个薄 wrapper，内嵌实例路径/端口/任务名后转调原脚本；
# 不生成 instance.env；不修改 admin 原脚本。缺关键参数直接 ABORT（fail-closed）。
if ($WrapperMode) {
    $wrapTag = $(if ($InstanceName) { $InstanceName } else { "admin" })
    if ($InstanceMode) {
        if (-not $InstanceName -or -not $ExportRoot -or -not $ArchiveRoot -or -not $ArchiveInstance) {
            Write-Host "TASKS_RESULT=ABORT reason=missing_instance_params"
            exit 2
        }
        if (-not $HistoryScript) { $HistoryScript = Join-Path $ToolsDir "sync_qmt_history.ps1" }
        if (-not $SourceDataDir -or -not $TargetDataDir) {
            Write-Host "TASKS_RESULT=ABORT reason=missing_history_sync_params"
            exit 2
        }
    }
    if (-not $QmtExe) {
        Write-Host "TASKS_RESULT=ABORT reason=missing_qmt_exe"
        exit 2
    }
    if (-not $QmtRoot -and $QmtExe) {
        $QmtRoot = Split-Path -Parent (Split-Path -Parent $QmtExe)
    }
    if ($InstanceMode -and -not $BridgeDir) {
        Write-Host "TASKS_RESULT=ABORT reason=missing_bridge_dir"
        exit 2
    }
    $metaLine = ("# INSTANCE_NAME={0} QMT_EXE={1} QMT_ROOT={2} GATEWAY_DIR={3} GATEWAY_PORT={4} TASK_PREFIX={5} EXPORT_ROOT={6} ARCHIVE_ROOT={7} BRIDGE_DIR={8}" -f `
        $wrapTag, $QmtExe, $QmtRoot, $GatewayDir, $GatewayPort, $TaskPrefix, $ExportRoot, $ArchiveRoot, $BridgeDir)
    $wdSrc = @'
# Generated thin wrapper for instance {0}; do not edit.
{8}
param([string]$Mode = "ClientEnsure")
& "{1}" -Mode $Mode -GatewayDir "{2}" -PythonExe "{3}" -QmtExe "{4}" -ClientTask "{5}" -GatewayTask "{6}" -GatewayPort {7}
exit $LASTEXITCODE
'@ -f $wrapTag, $Watchdog, $GatewayDir, $PythonExe, $QmtExe, $T2, $T6, $GatewayPort, $metaLine
    Write-Entry (Join-Path $ToolsDir "watchdog_instance.ps1") $wdSrc
    $sgSrc = @'
# Generated thin wrapper for instance {0}; do not edit.
{5}
param()
& "{1}" -GatewayDir "{2}" -PythonExe "{3}" -GatewayPort {4}
exit $LASTEXITCODE
'@ -f $wrapTag, (Join-Path $ToolsDir "start_gateway.ps1"), $GatewayDir, $PythonExe, $GatewayPort, $metaLine
    Write-Entry (Join-Path $ToolsDir "start_gateway_instance.ps1") $sgSrc
    if ($InstanceMode) {
        $archSrc = @'
# Generated thin wrapper for instance {0}; do not edit.
{5}
param()
& "{1}" -Root "{2}" -ArchiveRoot "{3}" -Instance "{4}"
exit $LASTEXITCODE
'@ -f $wrapTag, (Join-Path $ToolsDir "archive_exports.ps1"), $ExportRoot, $ArchiveRoot, $ArchiveInstance, $metaLine
        Write-Entry (Join-Path $ToolsDir "archive_instance.ps1") $archSrc
        $hsSrc = @'
# Generated thin wrapper for instance {0}; do not edit.
{4}
param()
& "{1}" -SourceDataDir "{2}" -TargetDataDir "{3}" -Markets "SH,SZ,BJ"
exit $LASTEXITCODE
'@ -f $wrapTag, $HistoryScript, $SourceDataDir, $TargetDataDir, $metaLine
        Write-Entry (Join-Path $ToolsDir "history_sync_instance.ps1") $hsSrc
    }
}

foreach ($j in $jobs) {
    if (-not $Apply) {
        Write-Host ("WOULD_CREATE task={0} sch={1} run={2}" -f $j.Name, $j.Sc, $j.Tr)
        continue
    }
    if ($j.Name -eq $T5) {
        if (-not (Test-Path $PythonExe)) {
            Write-Host "TASKS_RESULT=ABORT reason=no_python_for_carrier_update（注册了也是空跑：先装 Python 再重跑本脚本）"
            exit 2
        }
        if (-not (Test-Path (Join-Path $GatewayDir "carrier_updater.py"))) {
            Write-Host "TASKS_RESULT=ABORT reason=no_carrier_updater"
            exit 2
        }
    }
    if ($j.Name -eq $T8 -or $j.Name -eq $T10) {
        if (-not (Test-Path (Join-Path $GatewayDir "report_uplink.py"))) {
            Write-Host "TASKS_RESULT=ABORT reason=no_report_uplink（回传腿缺脚本：注册了也是空跑）"
            exit 2
        }
    }
    if ($j.Name -eq $T10) {
        if (-not (Test-Path (Join-Path $GatewayDir "report_run_hot.ps1"))) {
            Write-Host "TASKS_RESULT=ABORT reason=no_report_run_hot（T10 的 /TR wrapper 缺失）"
            exit 2
        }
    }
    if ($j.Name -eq $T9) {
        if (-not (Test-Path $ArchiveScript)) {
            Write-Host "TASKS_RESULT=ABORT reason=no_archive_exports（归档腿缺脚本：注册了也是空跑）"
            exit 2
        }
    }
    if (-not (Test-Path $QmtExe) -and $j.Name -eq $T2) {
        Write-Host "TASKS_RESULT=ABORT reason=no_qmt_exe（QMT 客户端路径不对，注册了也是空跑；装填器应先修 -QmtExe）"
        exit 2
    }
    $args1 = @("/Create", "/TN", $j.Name, "/TR", $j.Tr, "/SC", $j.Sc)
    if ($j.Sc -eq "DAILY") { $args1 += @("/ST", $j.St) }
    if ($j.Sc -eq "ONCE") { $args1 += @("/ST", $j.St, "/SD", (Get-Date -Format "yyyy/MM/dd")) }
    if ($j.Sc -eq "MINUTE") {
        $args1 += @("/MO", $j.Mn)
        if ($j.St) { $args1 += @("/ST", $j.St) }   # 保活腿：08:25 起跑，之后每 3 分钟一轮
    }
    # §INTRADAY-TRIGGER-FIX（2026-11-18）：盘中窗口改成「DAILY + 重复窗口」而不是 MINUTE + /ET。
    # /ET 会把结束边界钉在注册当天，任务次日即不再触发（现网 11-16 装机后从未再跑）。
    if ($j.Ri) { $args1 += @("/RI", $j.Ri) }
    if ($j.Du) { $args1 += @("/DU", $j.Du) }
    if ($RunAsSystem) {
        # SYSTEM 与 /IT 互斥：schtasks 同时给这两个会直接报错，所以走一个分支。
        $args1 += @("/RU", "SYSTEM", "/RL", "HIGHEST")
    } elseif ($j.It) {
        $args1 += "/IT"   # 交互式：客户端需要有桌面会话（会话注销时任务会静默不执行）
    }
    $args1 += "/F"
    & schtasks @args1 | Out-Null
    if ($LASTEXITCODE -ne 0) {
        Write-Host ("TASKS_RESULT=ABORT reason=create_failed task={0} exit={1}" -f $j.Name, $LASTEXITCODE)
        exit 2
    }
    Write-Host ("CREATED task={0}" -f $j.Name)
}

# §DAILY-REBOOT-BOOTSTART：每日 05:00 重启电脑（仅 admin 实例注册，双实例同机只重启一次）。
if (-not $InstanceMode) {
    $T12 = "QMTF-Daily-Reboot"
    $rebootTr = ('"{0}" -NoProfile -Command "Restart-Computer -Force"' -f $PsExe)
    if (-not $Apply) {
        Write-Host ("WOULD_CREATE task={0} sch=DAILY run={1}" -f $T12, $rebootTr)
    } else {
        # §DAILY-REBOOT-BOOTSTART（2026-12-29 盒端实测）：schtasks /TR 的嵌套引号
        # 会被拆开并把 -Force 误判为 schtasks 选项（报错"无效参数 - '-Force'"），
        # 改用 ScheduledTasks 模块传 Action/Trigger/Principal 才能可靠注册。
        # "DAILY" 05:00 SYSTEM/HIGHEST, admin-only (one reboot for the shared box).
        $rebootAct = New-ScheduledTaskAction -Execute $PsExe -Argument '-NoProfile -Command "Restart-Computer -Force"'
        $rebootTrigger = New-ScheduledTaskTrigger -Daily -At "05:00"
        $rebootPrincipal = New-ScheduledTaskPrincipal -UserId "SYSTEM" -LogonType ServiceAccount -RunLevel Highest
        Register-ScheduledTask -TaskName $T12 -Action $rebootAct -Trigger $rebootTrigger -Principal $rebootPrincipal -Force | Out-Null
        Write-Host ("CREATED task={0}" -f $T12)
    }
}

# §FACAI-HISTORY-SYNC（2026-12-22 §10）：实例模式额外注册一条每日 08:00 的历史数据同步任务。
# admin 不注册（tasks=10 复读锚不变）；facai 卸载按同前缀清掉。
if ($InstanceMode) {
    $hTr = ('"{0}" -NoProfile -ExecutionPolicy Bypass -File "{1}"' -f `
        $PsExe, (HistoryEntry (Join-Path $ToolsDir "sync_qmt_history.ps1")))
    if (-not $Apply) {
        Write-Host ("WOULD_CREATE task={0} sch=DAILY run={1}" -f $TH, $hTr)
    } else {
        if (-not (Test-Path $HistoryScript)) {
            Write-Host "TASKS_RESULT=ABORT reason=no_history_sync_script path=$HistoryScript"
            exit 2
        }
        $hArgs = @("/Create", "/TN", $TH, "/TR", $hTr, "/SC", "DAILY", "/ST", "08:00")
        if ($RunAsSystem) { $hArgs += @("/RU", "SYSTEM", "/RL", "HIGHEST") }
        $hArgs += "/F"
        & schtasks @hArgs | Out-Null
        if ($LASTEXITCODE -ne 0) {
            Write-Host ("TASKS_RESULT=ABORT reason=create_failed task={0} exit={1}" -f $TH, $LASTEXITCODE)
            exit 2
        }
        Write-Host ("CREATED task={0}" -f $TH)
    }
}

# §UPLINK-CADENCE / §CLIENT-REVIVE-BOOT（2026-11-23）：注册后统一设置姿态。
# 为什么必须补这一段：schtasks 没有设置 StartWhenAvailable / 电池策略的开关，而
# 现网 XML 实读 StartWhenAvailable=false —— 重启窗口里错过的那一跳不会补跑（11-23 09:55
# 开机后客户端一直没起来）。这里用 ScheduledTasks 模块逐条改，BootTrigger 只给保活腿。
function Set-TaskPosture {
    param([string]$Name, [switch]$BootTrigger)
    $task = Get-ScheduledTask -TaskName $Name -ErrorAction Stop
    $settings = $task.Settings
    $settings.StartWhenAvailable = $true
    $settings.MultipleInstances = "IgnoreNew"
    $settings.DisallowStartIfOnBatteries = $false
    $settings.StopIfGoingOnBatteries = $false
    $triggers = @($task.Triggers)
    $hasBoot = @($triggers | Where-Object { $_.CimClass.CimClassName -eq "MSFT_TaskBootTrigger" }).Count -gt 0
    if ($BootTrigger -and -not $hasBoot) {
        $boot = New-ScheduledTaskTrigger -AtStartup
        $boot.Delay = "PT90S"   # 开机 90 秒后才试：太早会撞上客户端/网络的启动窗口
        $triggers += $boot
    }
    Set-ScheduledTask -TaskName $Name -Settings $settings -Trigger $triggers | Out-Null
    Write-Host ("TASK_POSTURE task={0} start_when_available=1 boot_trigger={1}" -f `
        $Name, $(if ($BootTrigger) { 1 } else { 0 }))
}

if ($Apply) {
    $posture = @(
        @{ N = $T1; Boot = $true },
        @{ N = $T2; Boot = $false },
        @{ N = $T3; Boot = $false },
        @{ N = $T4; Boot = $false },
        @{ N = $T5; Boot = $false },
        @{ N = $T6; Boot = $false },
        @{ N = $T7; Boot = $false },
        @{ N = $T8; Boot = $false },
        @{ N = $T9; Boot = $false },
        @{ N = $T10; Boot = $false },
        @{ N = $T11; Boot = $true }
    )
    foreach ($p in $posture) {
        try {
            Set-TaskPosture -Name $p.N -BootTrigger:$p.Boot
        } catch {
            Write-Host ("TASKS_RESULT=ABORT reason=posture_failed task={0}" -f $p.N)
            exit 2
        }
    }
    if ($InstanceMode) {
        try {
            Set-TaskPosture -Name $TH -BootTrigger:$false
        } catch {
            Write-Host ("TASKS_RESULT=ABORT reason=posture_failed task={0}" -f $TH)
            exit 2
        }
    }
    # §QMT-GUI-CWD（2026-12-14 现网实证）：QMT 是 GUI 客户端，`schtasks /TR` 只带 exe、
    # **不带工作目录**；以 SYSTEM 非交互启动时返回 0x80070002（找不到 bin.x64 依赖），
    # 于是"自动更新 → 重启客户端"这条腿一直拉不起 QMT（11:41 的 v491 就是失败后人工重启的）。
    # 补 WorkingDirectory 是"更新→重启→策略自启"整条链能自动闭合的唯一前提。
    try {
        $act = New-ScheduledTaskAction -Execute $QmtExe -WorkingDirectory (Split-Path -Parent $QmtExe)
        Set-ScheduledTask -TaskName $T2 -Action $act | Out-Null
        Write-Host ("TASK_CWD task={0} wd={1}" -f $T2, (Split-Path -Parent $QmtExe))
    } catch {
        Write-Host ("TASKS_RESULT=ABORT reason=cwd_failed task={0}" -f $T2)
        exit 2
    }
    # §QMT-GUI-SESSION（2026-12-14 现网实证）：QMT 是 GUI 客户端，SYSTEM 非交互启动会落到
    # **Session 0** —— 用户看不到窗口，进程也没有真实桌面/行情上下文（实测 pid 在 sess=0，
    # 用户桌面是 sess=5，看屏幕就是"客户端没起来"）。客户端任务必须跑在**登录用户桌面**，
    # 与 /IT 语义一致；`$RunAsSystem` 对它无效（SYSTEM 与 /IT 互斥）。
    try {
        $pr = New-ScheduledTaskPrincipal -UserId ("{0}\{1}" -f $env:COMPUTERNAME, $env:USERNAME) `
            -LogonType Interactive -RunLevel Highest
        Set-ScheduledTask -TaskName $T2 -Principal $pr | Out-Null
        Write-Host ("TASK_SESSION task={0} user={1} logon=Interactive" -f $T2, $env:USERNAME)
    } catch {
        Write-Host ("TASKS_RESULT=ABORT reason=principal_failed task={0}" -f $T2)
        exit 2
    }
}

# 注册后复读自证：十个名字必须在 schtasks 查询里逐个出现（写了不注册＝没有，§164 那批的"写了没跑"同形）
if ($Apply) {
    $missing = @()
    $rereadNames = @($T1, $T2, $T3, $T4, $T5, $T6, $T7, $T8, $T9, $T10, $T11)
    if (-not $InstanceMode) { $rereadNames += $T12 }
    if ($InstanceMode) { $rereadNames += $TH }
    foreach ($n in $rereadNames) {
        $found = schtasks /Query /TN $n 2>$null
        if (-not $found) { $missing += $n }
    }
    if ($missing.Count -gt 0) {
        Write-Host ("TASKS_RESULT=ABORT reason=reread_missing tasks={0}" -f ($missing -join ","))
        exit 2
    }
    if ($InstanceMode) { Write-Host "TASKS_REREAD_MATCH=1 tasks=11" } else { Write-Host "TASKS_REREAD_MATCH=1 tasks=12" }
}

Write-Host ("TASKS_RESULT={0}" -f $(if ($Apply) { "INSTALLED" } else { "DRYRUN" }))
