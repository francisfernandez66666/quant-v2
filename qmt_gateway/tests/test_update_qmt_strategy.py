# test_update_qmt_strategy.py — 内置策略投递腿（scripts/update_qmt_strategy.ps1）的行为锁（2026-11-04）。
#
# 载体定了之后，这条腿是"每日收盘后规则自动更新一次"唯一可能的形态：
# 内置策略自己不能读文件、不能联网 ⇒ 它无法更新自己、也无法回报；
# 能读能写能联网的是同机那个普通进程，投递就是它的活。
#
# 为什么必须用真 pwsh 跑（本机 /tmp/pwsh7/pwsh 在位）：
# 这条腿今天之前全仓只有静态判据，而 11-03 那次"用 pwsh 真跑一遍 -Apply"当场抓出四个
# 只有跑起来才现形的错（非法强转、漏一层目录、判据写在分支外、ABORT 后自己抛绑定错误）。
# 所以这里的每条断言都是**跑完看盘上的后态**，不是读脚本文字。
#
# 锁清单：
#   1. 缺省只预览：一个字节都不动，且打出 plan 与重启顺序锚；
#   2. -Apply 走完三段并落码：备份在位、目标字节与源一致、版本回读锚 OK；
#   3. 版本对不上 ⇒ ABORT + 还原旧文件 + 立 STOP_AUTO_UPDATE 牌（R6 那枚命门）；
#   4. 牌在位时下一次 -Apply 直接拒（不许在不明状态上继续投）；
#   5. 非 ASCII 源（GBK 终端会把策略撕碎）⇒ 进门就拒，不落半个字节；
#   6. 脚本体内**不许出现直起 QMT 客户端**的命令（10-29：会话内直起随会话被杀），
#      唯一启动路径是计划任务 schtasks /Run。
#
# English: behaviour tests for the strategy delivery leg, executed with a real pwsh
# against throwaway directories, including the rollback, the STOP marker and the
# "never launch the client from this session" negative lock.
import os
import shutil
import subprocess
import tempfile
import unittest

REPO = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
SCRIPT = os.path.join(REPO, "scripts", "update_qmt_strategy.ps1")
ARTIFACT = os.path.join(REPO, "qmt_gateway", "qmt_internal_strategy.py")
PWSH = "/tmp/pwsh7/pwsh" if os.path.exists("/tmp/pwsh7/pwsh") else shutil.which("pwsh")


def _sandbox_artifact():
    """用真构建器产出一份沙箱产物（不把手抄的文件当被测对象）。"""
    out = tempfile.mkdtemp()
    proc = subprocess.run(["python3", os.path.join(REPO, "scripts", "build_local_executor.py"),
                           "--target", "sandbox", "--out-dir", out],
                          capture_output=True, text=True, cwd=REPO)
    if proc.returncode != 0:
        raise AssertionError("sandbox build failed: %s" % (proc.stdout + proc.stderr)[-500:])
    for name in os.listdir(out):
        if name.startswith("qmt_internal_strategy_"):
            return os.path.join(out, name)
    raise AssertionError("artifact not published: %s" % out)


@unittest.skipUnless(PWSH, "no pwsh on this box -- the delivery leg is then UNVERIFIED")
class UpdateQmtStrategyTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.artifact = _sandbox_artifact()
        cls.version = cls._version_of(cls.artifact)

    @staticmethod
    def _version_of(path):
        for line in open(path, encoding="utf-8"):
            if line.startswith("STRATEGY_VERSION"):
                return line.split("=", 1)[1].strip().strip('"').strip("'")
        raise AssertionError("artifact carries no STRATEGY_VERSION")

    def setUp(self):
        self.dir = tempfile.mkdtemp()
        self.installed = os.path.join(self.dir, "local_strategy.py")

    def run_ps(self, *extra):
        cmd = [PWSH, "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", SCRIPT,
               "-Source", self.artifact, "-QmtPythonDir", self.dir] + list(extra)
        proc = subprocess.run(cmd, capture_output=True, text=True, cwd=self.dir)
        return proc.returncode, proc.stdout + proc.stderr

    # ---- 1. 缺省只预览 ----
    def test_default_is_preview_and_changes_nothing(self):
        rc, out = self.run_ps()
        self.assertEqual(rc, 0, out[-400:])
        self.assertIn("STRATEGY_UPDATE_RESULT=DRYRUN", out)
        self.assertIn("expected_version=%s" % self.version, out)
        self.assertFalse(os.path.exists(self.installed), "预览阶段就把策略文件写下去了")
        # 重启顺序必须在预览里就说清楚，值班的人不必猜
        self.assertIn("order=gateway_stop,ensure_stop,client_kill,task_run", out)

    # ---- 2. -Apply 三段自证 ----
    def test_apply_lands_the_file_with_all_three_stages(self):
        rc, out = self.run_ps("-Apply", "-SkipRestart")
        self.assertEqual(rc, 0, out[-500:])
        for anchor in ("STRATEGY_UPDATE_STAGE=BACKUP ok=1 path=absent_first_install",
                       "STRATEGY_UPDATE_STAGE=WRITE ok=1 sha256=",
                       "STRATEGY_UPDATE_STAGE=VERSION ok=1 version=%s" % self.version,
                       "STRATEGY_UPDATE_RESULT=OK"):
            self.assertIn(anchor, out)
        self.assertTrue(os.path.exists(self.installed))
        self.assertEqual(open(self.installed, "rb").read(), open(self.artifact, "rb").read())

    def test_second_apply_backs_up_the_previous_file(self):
        self.run_ps("-Apply", "-SkipRestart")
        rc, out = self.run_ps("-Apply", "-SkipRestart")
        self.assertEqual(rc, 0, out[-500:])
        self.assertIn("STRATEGY_UPDATE_STAGE=BACKUP ok=1 path=", out)
        self.assertNotIn("absent_first_install", out)
        backups = [n for n in os.listdir(self.dir) if ".pre-strategy-update-" in n]
        self.assertEqual(len(backups), 1, "第二次投递应留下一份旧文件：%s" % os.listdir(self.dir))

    # ---- 3+4. 版本回读失败：命门 ----
    def _tamper_to_force_version_mismatch(self):
        """先投一份，再把源里的版本号改掉投第二次 ⇒ 回读必须判红并还原。"""
        self.run_ps("-Apply", "-SkipRestart")
        broken = os.path.join(self.dir, "broken_source.py")
        text = open(self.artifact, encoding="utf-8").read().replace(
            'STRATEGY_VERSION = "%s"' % self.version, 'STRATEGY_VERSION = "v99-19700101"', 1)
        open(broken, "w", encoding="utf-8").write(text)
        cmd = [PWSH, "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", SCRIPT,
               "-Source", broken, "-QmtPythonDir", self.dir, "-Apply", "-SkipRestart",
               "-ExpectedVersion", self.version]
        proc = subprocess.run(cmd, capture_output=True, text=True, cwd=self.dir)
        return proc.returncode, proc.stdout + proc.stderr

    def test_failed_readback_aborts_rolls_back_and_marks(self):
        rc, out = self._tamper_to_force_version_mismatch()
        self.assertEqual(rc, 2, "回读失败却当成功退出：%s" % out[-500:])
        self.assertIn("STRATEGY_UPDATE_RESULT=ABORT", out)
        self.assertIn("STRATEGY_STOP_AUTO_UPDATE=1", out)
        self.assertTrue(os.path.exists(os.path.join(self.dir, "STOP_AUTO_UPDATE")),
                        "版本回读失败却没有立牌：下一次自动更新会在不明状态上继续投")
        # 盘上必须还是上一版（旧文件被还原）
        self.assertIn('STRATEGY_VERSION = "%s"' % self.version,
                      open(self.installed, encoding="utf-8").read())

    def test_marker_blocks_the_next_run(self):
        self._tamper_to_force_version_mismatch()
        rc, out = self.run_ps("-Apply", "-SkipRestart")
        self.assertEqual(rc, 2, out[-300:])
        self.assertIn("stop_auto_update_marker_present", out)

    # ---- 5. 非 ASCII 源进门就拒 ----
    def test_non_ascii_source_is_refused_before_any_write(self):
        bad = os.path.join(self.dir, "cjk_source.py")
        text = open(self.artifact, encoding="utf-8").read().replace(
            "def _pick(", u"def _pick(\n    # 中文注释会撕裂 GBK 终端\n    ", 1)
        open(bad, "w", encoding="utf-8").write(text)
        cmd = [PWSH, "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", SCRIPT,
               "-Source", bad, "-QmtPythonDir", self.dir, "-Apply", "-SkipRestart"]
        proc = subprocess.run(cmd, capture_output=True, text=True, cwd=self.dir)
        self.assertEqual(proc.returncode, 2, (proc.stdout + proc.stderr)[-300:])
        self.assertIn("artifact_not_pure_ascii", proc.stdout + proc.stderr)
        self.assertFalse(os.path.exists(self.installed), "被拒的源仍然落了盘")

    # ---- 6. 不许在脚本里直起客户端（10-29 教训） ----
    def test_script_never_launches_the_client_directly(self):
        body = open(SCRIPT, encoding="utf-8").read()
        lowered = body.lower()
        # 允许：停客户端进程、走计划任务；禁止：Start-Process/直接调用可执行文件
        for forbidden in ("start-process", "start-mp", "xtitclient.exe", "invoke-expression"):
            self.assertNotIn(forbidden, lowered,
                             "脚本里出现了 %r：会话内直起客户端会随会话被杀（10-29 实录）" % forbidden)
        self.assertIn("schtasks /run", lowered, "唯一合法的启动路径（计划任务）不在脚本里")
        self.assertIn("stop-process", lowered, "客户端没有先停就投新策略＝旧代码还在跑")


class DeliveryAnchorStaticTest(unittest.TestCase):
    """P1-1 (2026-11-17): delivery anchors must reach stdout, not the host console.

    Static so it runs even without pwsh (the pwsh behaviour class above skips
    on this box). Write-Host writes the host console -- invisible to
    subprocess(capture_output=True) -- so carrier_updater saw rc=0 with no
    STRATEGY_UPDATE_RESULT and reported a false updater_rc_0 failure even when
    the file had landed.
    """

    def test_result_anchors_go_to_stdout_not_the_host(self):
        body = open(SCRIPT, encoding="utf-8").read()
        self.assertIn("function Say($line) { Write-Output $line }", body,
                      "Say 必须用 Write-Output，否则投递结果锚进不了 stdout")
        self.assertNotIn("Write-Host", body,
                         "脚本里任何 Write-Host 都会把投递锚从 stdout 吞掉（P1-1 假红根因）")


class PathIsolationStaticTest(unittest.TestCase):
    """§FACAI-ISOLATION (2026-12-22): instance path isolation + legacy defaults."""

    @classmethod
    def setUpClass(cls):
        cls.body = open(SCRIPT, encoding="utf-8").read()
        cls.low = cls.body.lower()

    def test_default_admin_literals_and_flags_preserved(self):
        for anchor in (
            '[string]$EnsureTaskName = "QMTF-Client-Ensure",',
            '[string]$GatewayProcessName = "python",',
            '[string]$GatewayScriptMatch = "gateway.py",',
            '[string]$GatewayDir = "",',
            '[string]$QmtExe = "",',
            'STRATEGY_UPDATE_RESTART=order=gateway_stop,ensure_stop,client_kill,task_run({0}),gateway_start',
            "$gwDirResolved = \"C:\\qmt\\quant-trading-v2\\qmt_gateway\"",
            "$gwScriptFull = Join-Path $gwDirResolved \"gateway.py\"",
            "if ($cfgDoc.carrier_client_exe) { $qmtExeResolved = [string]$cfgDoc.carrier_client_exe }",
            "schtasks /Change /TN $EnsureTaskName /ENABLE",
            "schtasks /Run /TN $EnsureTaskName",
        ):
            self.assertIn(anchor, self.body, "update_qmt_strategy 缺旧默认/重启锚：" + anchor)
        self.assertLess(self.body.index("schtasks /Change /TN $EnsureTaskName /ENABLE"),
                        self.body.index("schtasks /Run /TN $EnsureTaskName"))

    def test_never_launches_client_and_no_name_wide_kill(self):
        for forbidden in ("start-process", "start-mp", "xtitclient.exe", "invoke-expression"):
            self.assertNotIn(forbidden, self.low,
                             "脚本里出现了 %r：会话内直起客户端会随会话被杀（10-29 实录）" % forbidden)
        self.assertIn("schtasks /run", self.low)
        self.assertIn("stop-process", self.low)
        code = "\n".join(l for l in self.low.splitlines() if not l.lstrip().startswith("#"))
        self.assertNotIn("stop-process -name", code, "禁止按镜像名全局杀进程")
        self.assertNotIn("get-process -name", code, "禁止按进程名匹配")
        self.assertIn("function Say($line) { Write-Output $line }", self.body)

    def test_gateway_kill_only_matches_instance_full_path_ambiguous_warn_only(self):
        gw = self.body[self.body.index("$gwPids = @"):
                       self.body.index("schtasks /Change /TN $EnsureTaskName /ENABLE")]
        self.assertIn("Get-CimInstance Win32_Process -Filter \"Name='python.exe'\"", gw)
        self.assertIn("$cl = [string]$proc.CommandLine", gw)
        self.assertIn("$cl -notmatch \"gateway\\.py\"", gw)
        self.assertIn("$cl.ToLowerInvariant().Contains($gwScriptFull.ToLowerInvariant())", gw)
        self.assertIn("$gwPids += $proc.ProcessId", gw)
        self.assertIn("} else {", gw)
        else_seg = gw[gw.index("} else {"):gw.index("foreach ($gwPid in $gwPids)")]
        self.assertIn("$gwUnclassified++", else_seg)
        self.assertNotIn("Stop-Process", else_seg, "无法判定归属的 gateway.py 只告警绝不杀")
        self.assertIn("Stop-Process -Id $gwPid -Force", gw)
        self.assertIn("gateway_unclassified=", gw)

    def test_client_kill_only_matches_instance_exe_full_path(self):
        cl = self.body[self.body.index("# §FACAI-ISOLATION：客户端只按本实例"):
                       self.body.index("Start-Sleep -Milliseconds 800")]
        self.assertIn("Get-CimInstance Win32_Process", cl)
        self.assertIn("$ep = [string]$proc.ExecutablePath", cl)
        self.assertIn("$ep -and ($ep.ToLowerInvariant() -eq $qmtNorm)", cl)
        self.assertIn("$clientPids += $proc.ProcessId", cl)
        self.assertIn("Stop-Process -Id $clientPid -Force", cl)
        self.assertIn("client_kill=skipped reason=no_qmt_exe", cl)
        self.assertNotIn("Where-Object { $_.CommandLine -match", cl)

    def test_stop_marker_and_version_readback_unchanged(self):
        for anchor in ("$stopMarker = Join-Path $QmtPythonDir \"STOP_AUTO_UPDATE\"",
                       "function Stop-AutoUpdate($reason) {",
                       "Set-Content -Path $stopMarker",
                       "STRATEGY_STOP_AUTO_UPDATE=1",
                       "STRATEGY_UPDATE_STAGE=BACKUP ok=1 path=",
                       "STRATEGY_UPDATE_STAGE=WRITE ok=1 sha256=",
                       "STRATEGY_UPDATE_STAGE=VERSION ok=1 version=",
                       "STRATEGY_UPDATE_RESULT=OK"):
            self.assertIn(anchor, self.body)


if __name__ == "__main__":
    unittest.main()
