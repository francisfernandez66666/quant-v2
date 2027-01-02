# -*- coding: utf-8 -*-
# 盒子侧两份 PowerShell 交付物（2026-11-23 §BOX-FIX-20261123 第 4/6/7 条）的静态用例。
#
# 为什么要有这一份：`archive_exports.ps1` 与 `install_tasks.ps1` 的改动落在 Windows 计划任务
# 与文件搬运面上，本机没有 pwsh（`NO_PWSH`），仓里也没有能在 CI 里真跑 schtasks 的环境。
# 门禁 §236 用的是 shell 侧 grep 锁；这里补一层**可执行**的 Python 断言，把"必须成立的口径"
# 钉成用例——任何一次重构把近端窗口、/ET 旧形状、3 分钟节拍或归档护栏改回去，都会在这里红。
#
# 断言的都是脚本里的**判据字面量**（不是风格）：硬编码根、$keepFrom 的算法、$KeepDays 缺省、
# WhatIf 的两处守卫、T1/T8/T9 的触发器形状、Set-TaskPosture 的 StartWhenAvailable 与 BootTrigger。
# 真机执行（-WhatIf 清单 / -Apply 重注册）在盒上做，读数记在 docs/PLAN_BOX_FIX_20261123.md §11。

import io
import os
import re
import unittest

_HERE = os.path.dirname(os.path.abspath(__file__))
_REPO = os.path.dirname(os.path.dirname(_HERE))


def _read(rel):
    """读仓库里的 UTF-8 文本（两个 ps1 都带 BOM，按 utf-8-sig 剥掉）。"""
    with io.open(os.path.join(_REPO, rel), encoding="utf-8-sig") as fh:
        return fh.read()


def _job_block(src, var):
    """取出 `@{ Name = $T8; ... }` 这一段（跨行，到第一个 `}` 为止）。

    只用于静态断言"这一条任务没写 /ET、必须是 DAILY + /RI + /DU"这类形状问题；
    不解析 PowerShell 语法（那要 pwsh，本机没有）。
    """
    # 收尾锚是"行首只有 }"的那一行（`"{0}"` 里的 `}` 不是任务块的结尾）。
    m = re.search(r"@\{\s*Name\s*=\s*\$" + var + r";.*?\n\s*\}", src, re.S)
    if not m:
        raise AssertionError("找不到 %s 的任务定义块" % var)
    return m.group(0)


class ArchiveExportsScriptTests(unittest.TestCase):
    """§EXPORT-ARCHIVE：只搬旧导出、近端窗口（今天+昨天）一个都不碰。"""

    @classmethod
    def setUpClass(cls):
        cls.src = _read("deploy/qmt-win/archive_exports.ps1")

    def test_root_is_hardcoded_and_mismatch_refuses(self):
        # 护栏一：参数可以传，但与硬编码根不逐字相等就拒跑（防止被改成 C:\ 之类）。
        self.assertIn('$FixedRoot = "D:\\qmt"', self.src)
        self.assertIn('$rootFull -ne $FixedRoot', self.src)
        self.assertIn("ARCHIVE_RESULT=ABORT reason=root_mismatch", self.src)

    def test_archive_root_outside_the_box_tree(self):
        # 护栏二：归档根在 D:\qmt 内 ⇒ 下一轮发现层还会遍历它。
        self.assertIn("$archFull.StartsWith($FixedRoot + '\\')", self.src)
        self.assertIn("ARCHIVE_RESULT=ABORT reason=archive_inside_root", self.src)

    def test_keep_active_window_is_today_plus_yesterday(self):
        # 今天与昨天留在原地：上行腿的候选窗口是 uplink_export_max_age_days=2。
        self.assertIn("[int]$KeepActiveDays = 1", self.src)
        self.assertIn("$keepActive = [math]::Max(1, $KeepActiveDays)", self.src)
        self.assertIn("$keepFrom = $today.AddDays(-1 * $keepActive)", self.src)
        # 判定必须对 $keepFrom，不许写成对 $today（那会把昨天的导出也搬走）。
        self.assertIn("if ($day -ge $keepFrom)", self.src)
        self.assertNotIn("if ($day -ge $today)", self.src)

    def test_undated_file_is_left_alone(self):
        # 解析不出日期 ⇒ fail-closed 留在原地（不拿"证明不了它旧"当"它旧"）。
        self.assertIn("$skippedUndated++", self.src)
        self.assertIn("skipped_undated={6}", self.src)

    def test_keep_days_default_is_three(self):
        self.assertIn("[int]$KeepDays = 3", self.src)
        self.assertIn("if ($ageDays -le $KeepDays) { continue }", self.src)

    def test_never_moves_ledgers_or_python(self):
        # 移动面只有导出 CSV：账本/配置/策略/库一个都不许出现在脚本里。
        for banned in ("data.db", "uplink_state.json", "local_executor_params", ".py"):
            self.assertNotIn(banned, self.src, "archive_exports.ps1 不该持有 %r" % banned)

    def test_whatif_guards_both_move_and_purge(self):
        # -WhatIf 零写入：两处写动作都必须排在 WhatIf 分支之后。
        move = self.src.index("Move-Item -LiteralPath $f.FullName")
        purge = self.src.index("Remove-Item -LiteralPath $d.FullName")
        whatif_marks = [m.start() for m in re.finditer(r"(?m)^[ \t]*if \(\$WhatIf\)", self.src)]
        self.assertEqual(len(whatif_marks), 2, "WhatIf 必须同时守住搬移与清理两段")
        self.assertLess(whatif_marks[0], move)
        self.assertLess(whatif_marks[1], purge)

    def test_facai_branch_is_explicit_and_whitelisted(self):
        # §FACAI-ISOLATION：默认档仍只认 D:\qmt；只有 -Instance facai 且根/归档根
        # 都精确等于登记常量才放行；facai 档仍不许把归档根放进导出根内。
        self.assertIn('[string]$Instance = ""', self.src)
        self.assertIn('$FacaiFixedRoot = "C:\\qmt\\facai\\Stock"', self.src)
        self.assertIn('$FacaiArchiveRoot = "C:\\qmt\\facai-archive"', self.src)
        self.assertIn('($Instance -eq "facai") -and ($rootFull -eq $FacaiFixedRoot)', self.src)
        self.assertIn('if ($archFull -ne $FacaiArchiveRoot)', self.src)
        self.assertIn("ARCHIVE_RESULT=ABORT reason=archive_root_mismatch", self.src)
        self.assertIn("$archFull.StartsWith($FacaiFixedRoot + '\\')", self.src)
        # 默认档那句护栏原样保留（测试/门禁字面锁）。
        self.assertIn('$FixedRoot = "D:\\qmt"', self.src)
        self.assertIn('$rootFull -ne $FixedRoot', self.src)
        # facai 档不得借道默认 D 盘根；未知实例名也拒（fail-closed）。
        self.assertIn('($Instance -eq "facai") -and ($rootFull -ne $FacaiFixedRoot)', self.src)
        self.assertIn("ARCHIVE_RESULT=ABORT reason=bad_instance instance={0}", self.src)


class InstallTasksShapeTests(unittest.TestCase):
    """§UPLINK-CADENCE / §CLIENT-REVIVE-BOOT：任务触发器与设置补丁的形状。"""

    @classmethod
    def setUpClass(cls):
        cls.src = _read("deploy/qmt-friend/install_tasks.ps1")

    def test_client_ensure_runs_every_three_minutes(self):
        # owner 2026-11-23 裁决：10 → 3 分钟（每轮只是 Get-Process 一次）。
        block = _job_block(self.src, "T1")
        self.assertIn('Sc = "MINUTE"; Mn = 3; St = "08:25"', block)

    def test_client_ensure_has_boot_trigger(self):
        # 11-23 09:55 开机后没人拉起客户端：开机 90 秒补一跳，且只给保活腿。
        self.assertIn('$boot.Delay = "PT90S"', self.src)
        self.assertIn("@{ N = $T1; Boot = $true }", self.src)
        others = re.findall(r"@\{ N = \$T(\d+); Boot = \$true \}", self.src)
        self.assertEqual(others, ["1", "11"], "BootTrigger 给 T1（保活腿）与 T11（开机启动客户端）")

    def test_uplink_is_daily_repetition_not_end_boundary(self):
        # /ET 会把 EndBoundary 钉在注册当天（T7 于 11-18 踩过），T8 必须 DAILY + /RI + /DU。
        block = _job_block(self.src, "T8")
        self.assertIn('Sc = "DAILY"', block)
        self.assertIn("Ri = 1; Du = \"06:50\"", block)
        self.assertNotIn("Et =", block)
        # 旧形状（MINUTE 每分钟 + /ET）不许回潮。
        self.assertNotIn('@{ Name = $T8; Sc = "MINUTE"', self.src)

    def test_intraday_carrier_task_runs_every_thirty_minutes(self):
        # 2026-12-30 owner 裁决：T7 盘中载体下发 10 → 30 分钟（PT30M）；T10 Uplink-Hot 保持 10 分钟。
        t7 = self.src.split("@{ Name = $T7;", 1)[1].split("@{ Name = $T8;", 1)[0]
        self.assertIn('Sc = "DAILY"; St = "09:30"; Ri = 30; Du = "05:30"', t7)
        self.assertIn("-Intraday", t7)
        self.assertNotIn("Ri = 10", t7)
        t10 = self.src.split("@{ Name = $T10;", 1)[1].split("@{ Name = $T11;", 1)[0]
        self.assertIn('Sc = "DAILY"; St = "09:30"; Ri = 10; Du = "06:00"', t10)
        self.assertIn("report_run_hot.ps1", t10)
        readme = _read("deploy/qmt-friend/README.txt")
        self.assertIn("每日 09:30 起每 30 分钟（持续 5 小时 30 分到 15:00）", readme)
        self.assertIn("每日 09:30 起每 10 分钟（持续 6 小时到 15:30）", readme)

    def test_export_archive_task_at_0710(self):
        # 07:10 早于 08:35 pregen、晚于收盘导出全部落盘。
        block = _job_block(self.src, "T9")
        self.assertIn('Sc = "DAILY"; St = "07:10"', block)
        self.assertIn("$ArchiveScript", block)
        self.assertIn('$T9 = "QMTF-Export-Archive"', self.src)

    def test_every_task_gets_start_when_available_and_ignore_new(self):
        # 重启窗口里错过的一跳必须补跑；重叠轮次仍按 IgnoreNew（互斥另有 .uplink.lock）。
        self.assertIn("$settings.StartWhenAvailable = $true", self.src)
        self.assertIn('$settings.MultipleInstances = "IgnoreNew"', self.src)
        self.assertIn("Set-ScheduledTask -TaskName $Name -Settings $settings -Trigger $triggers", self.src)
        # 十条任务全部进姿态补丁表（少一条＝那条的 StartWhenAvailable 还是 false；
        # T10 是 §HUANGTAI P4 的 10s 观测热腿，12-07 入册）。
        posture_names = re.findall(r"@\{ N = \$T(\d+); Boot = \$", self.src)
        self.assertEqual(sorted(posture_names, key=int),
                         ["1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11"])

    def test_admin_default_task_literals_stay_unchanged(self):
        # admin 不传 -TaskPrefix/-ToolsDir：十条旧字面任务名一个字节都不改；
        # 默认 Tr 动作仍把 -GatewayDir 直接带到 watchdog。
        for name in ("QMTF-Client-Ensure", "QMTF-Client-Start", "QMTF-Gateway-Ensure",
                     "QMTF-Close", "QMTF-Carrier-Update", "QMTF-Gateway-Start",
                     "QMTF-Carrier-Update-Intraday", "QMTF-Uplink",
                     "QMTF-Export-Archive", "QMTF-Uplink-Hot"):
            self.assertIn('"%s"' % name, self.src)
        self.assertIn('-Mode {2} -GatewayDir "{3}"', self.src)
        self.assertIn("$T1 = \"${TaskPrefix}Client-Ensure\"", self.src)
        self.assertIn('$TH = "${TaskPrefix}History-Sync"', self.src)
        self.assertIn("TASKS_REREAD_MATCH=1 tasks=12", self.src)

    def test_facai_prefix_overrides_ten_names_and_wrappers(self):
        # facai：QMTFF- 前缀覆盖十条主任务，额外 $TH 历史同步；薄 wrapper 内嵌九个实例参数。
        self.assertIn('[string]$TaskPrefix = ""', self.src)
        self.assertIn('[string]$InstanceName = ""', self.src)
        self.assertIn("$InstanceMode = ($TaskPrefix -ne \"\" -and $TaskPrefix -ne \"QMTF-\")", self.src)
        for suffix in ("Client-Ensure", "Client-Start", "Gateway-Ensure", "Close",
                       "Carrier-Update", "Gateway-Start", "Carrier-Update-Intraday",
                       "Uplink", "Export-Archive", "Uplink-Hot"):
            self.assertIn('"${TaskPrefix}%s"' % suffix, self.src)
        self.assertIn('$TH = "${TaskPrefix}History-Sync"', self.src)
        self.assertIn("if ($WrapperMode)", self.src)
        for key in ("INSTANCE_NAME={0}", "QMT_EXE={1}", "QMT_ROOT={2}", "GATEWAY_DIR={3}",
                    "GATEWAY_PORT={4}", "TASK_PREFIX={5}", "EXPORT_ROOT={6}",
                    "ARCHIVE_ROOT={7}", "BRIDGE_DIR={8}"):
            self.assertIn(key, self.src)
        for wrapper in ("watchdog_instance.ps1", "start_gateway_instance.ps1",
                        "archive_instance.ps1", "history_sync_instance.ps1"):
            self.assertIn(wrapper, self.src)
        # 不生成 instance.env（方案 B：参数内嵌在 wrapper 里）。
        for line in self.src.splitlines():
            if "instance.env" in line:
                self.assertTrue(line.lstrip().startswith("#"),
                                "只允许注释提及 instance.env: " + line)

    def test_facai_missing_params_fail_closed(self):
        for anchor in ("TASKS_RESULT=ABORT reason=missing_instance_params",
                       "TASKS_RESULT=ABORT reason=missing_qmt_exe",
                       "TASKS_RESULT=ABORT reason=missing_bridge_dir",
                       "TASKS_RESULT=ABORT reason=missing_history_sync_params",
                       "TASKS_RESULT=ABORT reason=no_tools_dir"):
            self.assertIn(anchor, self.src)

    def test_wrappers_only_written_under_apply_dry_run_zero_write(self):
        # dry-run 零写盘：wrapper 经 Write-Entry，非 -Apply 只打 WOULD_WRITE。
        self.assertIn("function Write-Entry([string]$path, [string]$content) {", self.src)
        self.assertIn("if (-not $Apply) {", self.src)
        self.assertIn('Write-Host ("WOULD_WRITE script={0}" -f $path)', self.src)
        self.assertIn("if ($WrapperMode -and $Apply -and -not (Test-Path $ToolsDir)) {", self.src)
        # 历史同步任务：仅实例模式注册；DAILY 08:00；admin 不注册（tasks=10 锚不变）。
        self.assertIn("if ($InstanceMode) {", self.src)
        self.assertIn('"/SC", "DAILY", "/ST", "08:00"', self.src)
        self.assertIn("reason=no_history_sync_script", self.src)
        # T9 归档入口：有实例走 wrapper，无实例仍用 $ArchiveScript。
        self.assertIn("function ArchiveEntry([string]$defaultPath) {", self.src)
        self.assertIn("if ($InstanceMode) { return (Join-Path $ToolsDir \"archive_instance.ps1\") }", self.src)

    def test_uninstall_uses_same_prefix(self):
        blk = self.src[self.src.index("if ($Uninstall) {"):self.src.index("# 九条注册。")]
        self.assertIn("$uninstallNames = @($T1, $T2, $T3, $T4, $T5, $T6, $T7, $T8, $T9, $T10, $T11)", blk)
        self.assertIn("if (-not $InstanceMode) { $uninstallNames += $T12 }", blk)
        self.assertIn("if ($InstanceMode) { $uninstallNames += $TH }", blk)
        self.assertIn("WOULD_DELETE task={0}", blk)
        self.assertIn("schtasks /Delete /TN $t /F", blk)

    def test_daily_reboot_task_registered_once_for_admin_only(self):
        # §DAILY-REBOOT-BOOTSTART：admin 唯一 QMTF-Daily-Reboot DAILY 05:00；facai 不注册。
        self.assertIn('$T12 = "QMTF-Daily-Reboot"', self.src)
        self.assertEqual(self.src.count('$T12 = "QMTF-Daily-Reboot"'), 1)
        guard = self.src.index("if (-not $InstanceMode) {", self.src.index("QMTF-Daily-Reboot") - 200)
        blk = self.src[guard:self.src.index("# §FACAI-HISTORY-SYNC", guard)]
        self.assertIn('$T12 = "QMTF-Daily-Reboot"', blk)
        self.assertIn('Restart-Computer -Force', blk)
        self.assertIn('"DAILY"', blk)
        self.assertIn('"05:00"', blk)
        # BootStart 任务带 wrapper 模式下的 Tr "BootStart" 且入姿态表 Boot=true
        self.assertIn('Tr = (Tr "BootStart")', self.src)
        self.assertIn("@{ N = $T11; Boot = $true }", self.src)
        self.assertIn('$T11 = "QMTF-Client-BootStart"', self.src)


class HistorySyncScriptTests(unittest.TestCase):
    """§FACAI-HISTORY-SYNC（2026-12-22 §10）：admin -> facai 历史数据同步脚本静态锁。"""

    @classmethod
    def setUpClass(cls):
        with open(os.path.join(_REPO, "deploy", "qmt-friend", "sync_qmt_history.ps1"), "rb") as fh:
            cls.raw = fh.read()
        cls.src = cls.raw.decode("utf-8-sig")

    def test_script_is_pure_ascii_and_has_char_code_defaults(self):
        bad = [b for b in self.raw if b > 127]
        self.assertEqual(bad, [], "sync_qmt_history.ps1 必须纯 ASCII: %r" % bad[:8])
        self.assertIn("[string]$SourceDataDir = \"\"", self.src)
        self.assertIn("[string]$TargetDataDir = \"\"", self.src)
        self.assertIn('[string]$Markets = "SH,SZ,BJ"', self.src)
        self.assertIn("[switch]$WhatIf", self.src)
        self.assertIn("$qmtDir = -join [char[]]@(0x4E1C, 0x839E, 0x8BC1, 0x5238", self.src)
        self.assertIn('"D:\\" + $qmtDir + "\\datadir"', self.src)
        self.assertIn('"C:\\" + $qmtDir + "\\datadir"', self.src)

    def test_market_whitelist_only(self):
        self.assertIn('$allowed = @("SH", "SZ", "BJ")', self.src)
        self.assertIn('HISTORY-SYNC RESULT=SKIP copied=0 skipped=0 reason=bad_market market=', self.src)
        self.assertIn("HISTORY-SYNC RESULT=SKIP copied=0 skipped=0 reason=no_markets", self.src)
        self.assertIn("foreach ($mk in $wanted) {", self.src)
        self.assertIn("$srcRoot = Join-Path $SourceDataDir $mk", self.src)
        # 不碰 userdata/config/token/下载队列（代码行里没有任何这类子目录拼法），也不删除目标。
        code = "\n".join(l for l in self.src.splitlines() if not l.lstrip().startswith("#"))
        for banned in ("userdata", "download", "token", "config"):
            self.assertNotIn(banned, code.lower(), "历史同步脚本不应触及 %r" % banned)
        self.assertNotIn("Remove-Item", code)
        self.assertNotIn("Move-Item", code)

    def test_newer_only_copy_and_skip_failures_no_delete(self):
        self.assertIn("$f.LastWriteTimeUtc -gt $cur.LastWriteTimeUtc", self.src)
        self.assertIn("$skipped++", self.src)
        self.assertIn('reason=copy_failed', self.src)
        self.assertIn("if ($WhatIf) {", self.src)
        self.assertIn("HISTORY-SYNC WOULD_COPY rel=", self.src)
        self.assertIn("HISTORY-SYNC RESULT=SKIP copied=0 skipped=0 would_copy=", self.src)
        self.assertIn("reason=whatif", self.src)
        self.assertIn('HISTORY-SYNC RESULT=OK copied=', self.src)
        self.assertIn("copy_failed", self.src)
        self.assertNotIn("Delete", self.src)


class FriendInstanceStaticTests(unittest.TestCase):
    """§FACAI-ISOLATION 其余脚本的静态隔离锁（无 pwsh 环境仍可判红）。"""

    def test_start_gateway_port_default_and_override(self):
        src = _read("deploy/qmt-friend/start_gateway.ps1")
        self.assertIn("[int]$GatewayPort   = 8789", src)
        self.assertIn("$port = $GatewayPort", src)
        self.assertNotIn("$port = 8789", src)

    def test_watchdog_path_scoped_client_and_probe_host(self):
        src = _read("deploy/qmt-friend/watchdog.ps1")
        self.assertIn("function Get-ClientProcesses {", src)
        self.assertIn("$want = [IO.Path]::GetFullPath($QmtExe).ToLowerInvariant()", src)
        self.assertIn("$ep = [string]$p.ExecutablePath", src)
        self.assertIn("if ($norm -eq $want) { $hits += $p }", src)
        self.assertIn("function Resolve-ProbeHost([string]$gwDir) {", src)
        self.assertIn("QUANT_GATEWAY_BIND=(.+)$", src)
        self.assertIn("$probeHost = Resolve-ProbeHost $GatewayDir", src)
        self.assertIn("Stop-Process -Id $cp.ProcessId -Force", src)
        self.assertNotIn("Get-Process -Name", src)
        # 既有字面锁保留
        self.assertEqual(sum(1 for l in src.splitlines()
                             if re.search(r"DayOfWeek|Saturday|Sunday", l)), 4)
        self.assertIn("$winEnd   = $now.Date.AddHours(15).AddMinutes(25)", src)
        self.assertIn("$first = (Get-Date).Date.AddHours(15).AddMinutes(30)", src)
        self.assertEqual(src.count("outside_ensure_window"), 1)

    def test_watchdog_listener_identity_judge_order(self):
        """§511 §WATCHDOG-LISTENER-IDENTITY：监听者身份/健康判据（无 pwsh 仍可静态判红）。"""
        wd = _read("deploy/qmt-friend/watchdog.ps1")
        sg = _read("deploy/qmt-friend/start_gateway.ps1")
        # 判据锚点：身份不匹配/未证实两个 abort reason 各恰 1（watchdog）
        self.assertEqual(wd.count("listener_identity_mismatch"), 1)
        self.assertGreaterEqual(wd.count("listener_identity_unknown"), 1)
        self.assertIn("Test-ListenerIsOurs $identWd $GatewayDir", wd)
        self.assertIn("/health", wd)
        # 旧裸 already port_listening 直退必须清零（身份+健康判据取代）
        self.assertNotIn('Anchor "already" "port_listening"', wd)
        self.assertIn('Anchor "already" "port_listening_health_ok"', wd)
        # /health 不 ok 时只停本实例 PID（身份已证实才允许自愈）
        self.assertIn("Stop-Process -Id $identWd.Pid -Force", wd)
        # start_gateway 快路径同判据（>=1 个身份判据 + /health + 裸 ALREADY 清零）
        self.assertGreaterEqual(sg.count("listener_identity_mismatch"), 1)
        self.assertGreaterEqual(sg.count("listener_identity_unknown"), 1)
        self.assertIn("/health", sg)
        self.assertNotIn('Anchor "ALREADY" "port_listening"', sg)
        self.assertIn('Anchor "ALREADY" "port_listening_health_ok"', sg)

    def test_stop_leg_path_scoped_gateway_and_ambiguous_warn_only(self):
        src = _read("deploy/qmt-friend/stop_leg.ps1")
        self.assertIn("$gwTarget = [System.IO.Path]::GetFullPath((Join-Path $GatewayDir \"gateway.py\"))", src)
        self.assertIn("$cl.IndexOf($gwTarget, [System.StringComparison]::OrdinalIgnoreCase) -ge 0", src)
        self.assertIn("STOPLEG step=skip_ambiguous pid={0} reason=gateway_path_not_instance", src)
        self.assertNotIn("Where-Object { $_.CommandLine -match", src)
        # 顺序锁保留：DISABLE -> Stop-Process -> stop-cmd
        self.assertLess(src.index("schtasks /Change /TN $t /DISABLE"),
                        src.index("Stop-Process -Id $p.ProcessId -Force"))
        self.assertLess(src.index("Stop-Process -Id $p.ProcessId -Force"),
                        src.index("stop-cmd --cmd $cmd --db $db"))

    def test_ensure_config_full_instance_keys_and_acl_fail_closed(self):
        src = _read("deploy/qmt-friend/ensure_friend_gateway_config.ps1")
        for k in ("carrier_gateway_port", "carrier_gateway_start_task", "carrier_client_start_task",
                  "carrier_client_exe", "carrier_gateway_dir", "uplink_export_roots",
                  "uplink_strategy_file", "carrier_strategy_file", "carrier_ensure_task",
                  "carrier_updater_script", "carrier_state_dir", "carrier_temp_dir",
                  "bridge_report_dir"):
            self.assertIn(k, src, "ensure 缺配置键：" + k)
        self.assertIn("[int]$GatewayPort = 8789", src)
        self.assertIn('$cfg.listen       = "${OverlayIP}:${GatewayPort}"', src)
        self.assertIn('$cfg | Add-Member -Force -NotePropertyName "db" -NotePropertyValue (Join-Path $GatewayDir "data.db")', src)
        self.assertIn('"FRIENDCFG_RESULT=ABORT reason=$code"', src)
        self.assertIn('Fail "instance $InstanceName missing $rk" ("missing_" + $rk.ToLowerInvariant())', src)
        self.assertIn("existing_config_unparseable", src)
        self.assertIn("icacls $backup /inheritance:r", src)
        self.assertIn("icacls $envPath /inheritance:r", src)
        self.assertIn("$checks += ($back.carrier_gateway_port -eq $GatewayPort)", src)
        self.assertIn("($back.db -eq (Join-Path $GatewayDir \"data.db\"))", src)

    def test_enroll_temp_token_acl_and_finally(self):
        src = _read("deploy/qmt-friend/enroll.ps1")
        self.assertIn("icacls $tmpTok /inheritance:r", src)
        self.assertIn("try {", src)
        self.assertIn("} finally {", src)
        self.assertIn("Remove-Item $tmpTok -Force -ErrorAction SilentlyContinue", src)
        self.assertLess(src.index("icacls $tmpTok"), src.index("cmd /c $cmd"))
        self.assertIn("GatewayPort = $GatewayPort", src)
        self.assertIn('$gwStartTask = "${TaskPrefix}Gateway-Start"', src)
        self.assertIn("QUANT_GATEWAY_BIND=(.+)$", src)

    def test_install_local_executor_probe_host_regex_clean(self):
        src = _read("deploy/qmt-friend/install_local_executor.ps1")
        self.assertIn("$probeHost = \"127.0.0.1\"", src)
        self.assertIn("$probePort = $GatewayPort", src)
        self.assertIn('if ($bindV -match "^(.+):(\\d+)$")', src)
        self.assertNotIn("(\\\\d+)", src)
        self.assertIn('("http://${probeHost}:${probePort}/health")', src)

    def test_switch_and_uninstall_executor_path_scoped(self):
        sw = _read("deploy/qmt-friend/switch_execution_mode.ps1")
        self.assertIn("$execTarget = [System.IO.Path]::GetFullPath((Join-Path $ExecutorDir \"local_executor.py\"))", sw)
        self.assertIn("$venvPrefix = [System.IO.Path]::GetFullPath((Join-Path $ExecutorDir \".venv\"))", sw)
        self.assertIn("STOPPING skip_ambiguous pid={0} reason=path_not_instance", sw)
        self.assertIn("$cl.IndexOf($execTarget, [System.StringComparison]::OrdinalIgnoreCase) -ge 0", sw)
        un = _read("deploy/qmt-friend/uninstall.ps1")
        self.assertIn("[string]$TaskPrefix  = \"QMTF-\"", un)
        self.assertIn("if (-not $GatewayTask) { $GatewayTask = $TaskPrefix + \"Gateway-Ensure\" }", un)
        self.assertIn("if (-not $CloseTask) { $CloseTask = $TaskPrefix + \"Close\" }", un)
        self.assertIn('$execTarget = [System.IO.Path]::GetFullPath((Join-Path $ExecutorDir "local_executor.py"))', un)
        self.assertIn("UNINSTALL step=executor_unclassified pid={0}", un)
        self.assertIn("@taskArgsX", un)
        self.assertIn("PURGE-{0}-{1}", un)

    def test_update_local_executor_path_scoped_and_ascii(self):
        with open(os.path.join(_REPO, "scripts", "update_local_executor.ps1"), "rb") as fh:
            raw = fh.read()
        self.assertEqual([b for b in raw if b > 127], [], "update_local_executor.ps1 必须纯 ASCII")
        src = raw.decode("utf-8-sig")
        self.assertIn("[string]$ExecutorDir = \"\"", src)
        self.assertIn("$venvTarget = Join-Path $ExecutorDir \".venv\\Scripts\\python.exe\"", src)
        self.assertIn("if ($epNorm -eq $venvNorm) { $matched = $true }", src)
        self.assertIn("reason=unclassified_process", src)
        self.assertIn('$ProcessName = "local_executor"', src)
        self.assertIn("scope=local_executor_only", src)
        for banned in ("xtitclient", "qmtf-client", "qmtf-gateway-ensure", "sendkeys", "uiautomation"):
            self.assertNotIn(banned, src.lower(), "update_local_executor.ps1 禁词 " + banned)

    def test_place_bridges_parametrized_with_bom(self):
        with open(os.path.join(_REPO, "scripts", "place_bridges.ps1"), "rb") as fh:
            raw = fh.read()
        self.assertEqual(raw[:3], b"\xef\xbb\xbf", "place_bridges.ps1 丢了 BOM")
        src = raw.decode("utf-8-sig")
        self.assertIn('[string]$GatewayDir = "C:\\qmt\\quant-trading-v2\\qmt_gateway"', src)
        self.assertIn('[string]$QmtRoot = ""', src)
        self.assertIn("Copy-Item (Join-Path $GatewayDir 'qmt_bridge_strategy.py')", src)

    def test_flow_collector_instance_prefix_and_abort(self):
        start = _read("deploy/qmt-friend/start_flow_collector.ps1")
        self.assertIn("[switch]$RequireInstancePython", start)
        self.assertIn('Anchor "ABORT" "no_instance_python"', start)
        self.assertIn('$PythonExe = "C:\\Python312\\python.exe"', start)
        tasks = _read("deploy/qmt-friend/install_flow_collector_tasks.ps1")
        self.assertIn('[string]$TaskPrefix = "QMTF-"', tasks)
        self.assertIn('$j.Name = $TaskPrefix + $suffix', tasks)
        self.assertIn("-RequireInstancePython", tasks)
        self.assertIn("-GatewayDir \"{2}\"", tasks)
        self.assertIn('Write-Host ("DELETED task=" + $j.Name)', tasks)
        # 默认三条任务字面仍在源文本中。
        for nm in ("QMTF-Flow-Collector-Start-0925", "QMTF-Flow-Collector-Start-1255",
                   "QMTF-Flow-Collector-Start-1535"):
            self.assertIn(nm, tasks)


if __name__ == "__main__":
    unittest.main()
