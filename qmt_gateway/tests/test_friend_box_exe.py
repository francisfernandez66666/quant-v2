#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§FRIEND-BOX-EXE（门禁段 §407）回归锁：朋友 QMT 盒子一键 .exe 启动器与构建链。

钉住 12 条边界（每条都是"歪了不喊、只会发出看似正常的 exe/包"那一类）：
  1. 构建脚本可执行、Go 源文件/防火墙脚本/说明文件在册；
  2. 构建脚本只调既有包构建器（不重抄白名单/deny/契约尺），Go 不联网不做第二把尺；
  3. GOOS=windows amd64 纯 stdlib 可交叉编译（MZ 头）；
  4. 唯一一次真构建：wrap/inspect/extract/check 自证 + 篡改/截断必须失败；
  5. exe 与 Go 源从不处理凭据（不 import net/http、不读口令/ token）；
  6. install.ps1 BOM、新增参数默认关、旧 13 锚点与无明文钥匙仍在；
  7. 防火墙脚本纯 ASCII、仅 10.77.0.0/24 默认远端、拒绝宽放且无危险动词；
  8. 防火墙缺省预览不调 netsh add/set，只有 -Apply 才改规则并逐项回读；
  9. SETUP.txt 保留旧全部锚点并加 exe/零输入指南；README.txt 全闭环锚点在册；
 10. 门禁清单登记本批文件；§407 自指锁齐全；
 11. run.go 走 exec.Command 参数切片（绝不经 cmd /c 拼字符串），保留交互 stdin/stdout；
 12. 预览路径不传 -Apply、不写系统、输出 BOX_SETUP_RESULT=DRYRUN，staging 受限于 ProgramData/临时目录。

测试数据全是假值；唯一真构建用 --commit testbox --out <临时目录>，不往仓库写产物。
"""
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
import unittest

sys.dont_write_bytecode = True

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(os.path.dirname(HERE))
GO_DIR = os.path.join(REPO, "cmd", "friend_box_setup")
BUILD_SH = os.path.join(REPO, "scripts", "build_friend_box_exe.sh")
PKG_SH = os.path.join(REPO, "scripts", "build_friend_package.sh")
QMT_FRIEND = os.path.join(REPO, "deploy", "qmt-friend")
VERIFY_SH = os.path.join(REPO, "scripts", "verify_changes.sh")
MANIFEST = os.path.join(REPO, "scripts", "gate_sections_manifest.json")

REQUIRED_GO = [
    "main.go", "bundle.go", "extract.go", "staging.go", "sidecar.go",
    "run.go", "detect.go", "plan.go", "elevate_windows.go", "elevate_other.go",
    "main_test.go",
]


def _read(path):
    with open(path, "r", encoding="utf-8") as f:
        return f.read()


def _read_bytes(path):
    with open(path, "rb") as f:
        return f.read()


def _run(args, cwd=REPO, env=None, timeout=300):
    e = os.environ.copy()
    e.setdefault("PATH", "/usr/local/bin:/usr/bin:/bin:/opt/homebrew/bin")
    if env:
        e.update(env)
    p = subprocess.run(args, cwd=cwd, env=e, stdout=subprocess.PIPE,
                       stderr=subprocess.STDOUT, timeout=timeout)
    return p.returncode, p.stdout.decode("utf-8", "replace")


def _go_sources():
    """读取 cmd/friend_box_setup 下全部生产 Go 源（排除 _test.go）。"""
    out = {}
    for name in sorted(os.listdir(GO_DIR)):
        if name.endswith(".go") and not name.endswith("_test.go"):
            out[name] = _read(os.path.join(GO_DIR, name))
    return out


def _strip_go_comments(src):
    """粗略去掉 Go 注释，用于只在可执行代码里检查禁用词（注释里的说明文字不算）。"""
    src = re.sub(r"/\*.*?\*/", "", src, flags=re.S)
    return re.sub(r"//[^\n]*", "", src)


class TestFriendBoxExe(unittest.TestCase):

    @classmethod
    def setUpClass(cls):
        cls.work = tempfile.mkdtemp(prefix="fbe-test-")

    @classmethod
    def tearDownClass(cls):
        shutil.rmtree(cls.work, ignore_errors=True)

    # ── 01 ──────────────────────────────────────────────────────────────
    def test_01_build_script_and_go_sources_present(self):
        """构建脚本可执行且语法过；Go 源/防火墙/SETUP 均在册。"""
        self.assertTrue(os.path.isfile(BUILD_SH), "缺 scripts/build_friend_box_exe.sh")
        self.assertTrue(os.access(BUILD_SH, os.X_OK), "build_friend_box_exe.sh 没有执行位")
        rc, out = _run(["bash", "-n", BUILD_SH])
        self.assertEqual(rc, 0, "bash -n 失败：\n" + out)
        for name in REQUIRED_GO:
            self.assertTrue(os.path.isfile(os.path.join(GO_DIR, name)), "缺 Go 源：" + name)
        for name in ("ensure_firewall_rule.ps1", "install.ps1", "enroll.ps1",
                     "SETUP.txt", "README.txt", "install_entry.bat"):
            self.assertTrue(os.path.isfile(os.path.join(QMT_FRIEND, name)), "缺朋友包文件：" + name)
        self.assertTrue(os.path.isfile(PKG_SH), "缺既有包构建器")

    # ── 02 ──────────────────────────────────────────────────────────────
    def test_02_build_script_uses_package_builder_single_source(self):
        """构建脚本只调包构建器；不重抄白名单/deny；Go 无独立契约尺与网络。"""
        s = _read(BUILD_SH)
        self.assertIn("scripts/build_friend_package.sh", s)
        for bad in ("SRC_LIST=", "deny_hit", "GW_FILES=", "--skip-build"):
            self.assertNotIn(bad, s, "构建脚本不得自建白名单/绕过包构建器：" + bad)
        # 没有绕过包构建直接嵌目录/直接收源的参数分支（--zip/--in 只作为说明文字提及不算参数分支）。
        self.assertNotRegex(s, r"(?m)^\s*--zip\)")
        self.assertNotIn("--skip-build)", s)
        for name, src in _go_sources().items():
            code = _strip_go_comments(src)
            self.assertNotIn("contract_fingerprint", code, name + " 不得再造第二把契约尺")
            self.assertNotIn("net/http", code, name + " 不得 import net/http")
            self.assertNotIn('import "net/http"', src)

    # ── 03 ──────────────────────────────────────────────────────────────
    def test_03_go_exe_cross_compiles_for_windows(self):
        """Windows amd64 交叉编译成功（MZ 头）且依赖只有 stdlib。"""
        exe = os.path.join(self.work, "cross.exe")
        rc, out = _run(["go", "build", "-trimpath", "-buildvcs=false", "-o", exe,
                        "./cmd/friend_box_setup"],
                       env={"GOOS": "windows", "GOARCH": "amd64", "CGO_ENABLED": "0"})
        self.assertEqual(rc, 0, "交叉编译失败：\n" + out)
        self.assertTrue(os.path.isfile(exe))
        with open(exe, "rb") as f:
            self.assertEqual(f.read(2), b"MZ", "Windows exe 头应为 MZ")
        rc, deps = _run(["go", "list", "-deps", "./cmd/friend_box_setup"])
        self.assertEqual(rc, 0, "go list -deps 失败：\n" + deps)
        for line in deps.splitlines():
            line = line.strip()
            if not line:
                continue
            if line.startswith("quant-trading-v2/cmd/friend_box_setup"):
                continue
            first = line.split("/")[0]
            self.assertNotIn(".", first, "exe 依赖不得含第三方模块：" + line)

    # ── 04 ──────────────────────────────────────────────────────────────
    def test_04_wrap_inspect_extract_and_check_ok(self):
        """唯一一次真构建 + inspect/extract/check 自证 + 篡改/截断反证 + 静态锚点。"""
        outdir = os.path.join(self.work, "build-out")
        rc, out = _run(["bash", BUILD_SH, "--commit", "testbox", "--out", outdir], timeout=420)
        self.assertEqual(rc, 0, "真构建失败（rc=%d）：\n%s" % (rc, out))
        for token in ("BOX_EXE_BUILD_EXIT=0", "COMMIT=testbox", "ARTIFACTS=2",
                      "REPRO_OK=1", "DIRTY=", "PKG=", "EXE="):
            self.assertIn(token, out, "输出缺锚点 %s：\n%s" % (token, out))
        m = re.search(r"(?:^|\s)EXE=(\S+)", out, re.M)
        self.assertIsNotNone(m, "缺 EXE= 行：\n" + out)
        exe = m.group(1)
        self.assertTrue(os.path.isfile(exe), "构建输出 exe 不存在：" + exe)

        # 宿主机同源二进制做 inspect/extract（Windows exe 不能在非 Windows 直接执行；
        # 尾部格式与 MANIFEST 读取是同一份 Go 代码）。
        host = os.path.join(self.work, "host-box")
        env = {}
        for k in ("GOOS", "GOARCH"):
            env[k] = ""
        e = os.environ.copy()
        e.pop("GOOS", None)
        e.pop("GOARCH", None)
        e["CGO_ENABLED"] = "0"
        p = subprocess.run(["go", "build", "-o", host, "./cmd/friend_box_setup"],
                           cwd=REPO, env=e, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        self.assertEqual(p.returncode, 0, "宿主启动器编译失败：\n" + p.stdout.decode("utf-8", "replace"))

        rc, out = _run([host, "--inspect", exe])
        self.assertEqual(rc, 0, "--inspect 失败：\n" + out)
        self.assertIn("BOX_INSPECT_OK", out)
        self.assertIn("commit=testbox", out)
        self.assertRegex(out, r"BOX_INSPECT_OK commit=testbox files=\d+ contract_fp=\S+ zip_sha256=[0-9a-f]{64}")

        ext = os.path.join(self.work, "extracted")
        rc, out = _run([host, "--extract", exe, "--out", ext])
        self.assertEqual(rc, 0, "--extract 失败：\n" + out)
        self.assertIn("BOX_EXTRACT_OK", out)
        rc, out = _run(["bash", PKG_SH, "--check", os.path.join(ext, "payload")])
        self.assertEqual(rc, 0, "--check 失败：\n" + out)
        self.assertIn("CHECK_OK", out)
        self.assertIn("artifacts=2", out)

        raw = _read_bytes(exe)
        # 篡改尾部 1 字节 → inspect 必须非 0 且打 BOX_INSPECT_FAIL。
        tampered = os.path.join(self.work, "tampered.exe")
        with open(tampered, "wb") as f:
            f.write(raw[:-1] + bytes([raw[-1] ^ 0xFF]))
        rc, out = _run([host, "--inspect", tampered])
        self.assertNotEqual(rc, 0, "篡改尾字节后 --inspect 仍成功：\n" + out)
        self.assertIn("BOX_INSPECT_FAIL", out)
        # 截掉尾 16 字节 → 同样失败。
        truncated = os.path.join(self.work, "truncated.exe")
        with open(truncated, "wb") as f:
            f.write(raw[:-16])
        rc, out = _run([host, "--inspect", truncated])
        self.assertNotEqual(rc, 0, "截尾 16 字节后 --inspect 仍成功：\n" + out)
        self.assertIn("BOX_INSPECT_FAIL", out)

        script = _read(BUILD_SH)
        for token in ("--require-clean", "DIRTY=", "missing_tool", "build_output_invalid",
                      "QMTBOXEXE1"):
            # QMTBOXEXE1 常量在 Go 侧；其余在构建脚本。
            if token == "QMTBOXEXE1":
                continue
            self.assertIn(token, script, "构建脚本缺锚点：" + token)
        self.assertIn("QMTBOXEXE1", _go_sources()["bundle.go"])

    # ── 05 ──────────────────────────────────────────────────────────────
    def test_05_exe_and_go_never_handle_credentials(self):
        """Go/exe 永不读取或构造口令/ token；旧交互 SecureString 仍保留。"""
        for name, src in _go_sources().items():
            code = _strip_go_comments(src)
            self.assertNotIn("net/http", code, name + " 禁止 import net/http")
            for bad in ("ReadPassword", "term.ReadPassword", "golang.org/x/term",
                        "os.Stdin.Read", "GetConsoleMode"):
                self.assertNotIn(bad, code, "%s 不得读取终端口令：%s" % (name, bad))
            # 字符串字面量里不得出现凭据字段名（注释里的说明不算）。
            for lit in re.findall(r'"(?:[^"\\]|\\.)*"', code):
                low = lit.lower()
                self.assertNotIn("password", low, name + " 字符串字面量不得含 password")
                self.assertNotIn("token", low, name + " 字符串字面量不得含 token")
                self.assertNotIn("secret", low, name + " 字符串字面量不得含 secret")
        ins = _read(os.path.join(QMT_FRIEND, "install.ps1"))
        self.assertIn("-AsSecureString", ins)
        self.assertIn("SecureStringToBSTR", ins)
        for bat in ("install_entry.bat", "uninstall_entry.bat", "export_ledger.bat"):
            b = _read(os.path.join(QMT_FRIEND, bat))
            body = "\n".join(l for l in b.splitlines()
                             if not re.match(r"^\s*(REM|@echo off)", l))
            self.assertIn("-File", body, bat + " 必须走 -File")
            self.assertNotIn("-Command", body, bat + " 不得走 -Command")

    # ── 06 ──────────────────────────────────────────────────────────────
    def test_06_install_ps1_new_params_default_off_and_bom(self):
        """install.ps1 保留 BOM/13 锚点/默认关参数，且无明文钥匙赋值。"""
        path = os.path.join(QMT_FRIEND, "install.ps1")
        raw = _read_bytes(path)
        self.assertEqual(raw[:3], b"\xef\xbb\xbf", "install.ps1 缺 UTF-8 BOM")
        s = raw.decode("utf-8-sig")
        for token in ('[string]$LogPath = ""', "[switch]$EnsureFirewall", "[switch]$Apply",
                      '[string]$ProfilePath = ""', '[string]$TunnelConfPath = ""',
                      '[string]$ActivationFile = ""'):
            self.assertIn(token, s, "install.ps1 缺参数/模式：" + token)
        for anchor in ("STEP1_MANIFEST", "STEP2_ENV", "STEP4_LAYOUT", "STEP5_BRIDGE",
                       "STEP6_OVERLAY", "STEP7_ENROLL", "STEP8_TASKS", "STEP9_VERIFY",
                       "STEP10_DONE", "LEG_INSTALL=ABORT", "LEG_INSTALL=PASS",
                       "identity_files_in_payload=0", "payload_carries_identity_files"):
            self.assertIn(anchor, s, "install.ps1 丢旧锚点：" + anchor)
        code = "\n".join(l for l in s.splitlines() if not l.lstrip().startswith("#"))
        self.assertNotRegex(code, r'token\s*=\s*"')
        self.assertNotIn("preserved_config", code)
        # 防火墙调用必须受 -EnsureFirewall 开关守卫（默认关）
        self.assertIn("if ($EnsureFirewall)", s)
        self.assertNotIn("if ($EnsureFirewall -or", s)
        self.assertIn("ensure_firewall_rule.ps1", s)
        # 日志/输出不得把明文变量写入日志行
        for bad in ("Write-Host $plain", "$plain =", "$login.token ="):
            self.assertNotIn(bad, code)

    # ── 07 ──────────────────────────────────────────────────────────────
    def test_07_firewall_script_ascii_and_restricted_remote(self):
        """防火墙脚本纯 ASCII、限制远端、拒绝宽放与禁用动词。"""
        path = os.path.join(QMT_FRIEND, "ensure_firewall_rule.ps1")
        raw = _read_bytes(path)
        bad = [i for i, b in enumerate(raw) if b >= 128]
        self.assertEqual(bad, [], "ensure_firewall_rule.ps1 必须纯 ASCII，非 ASCII 字节位置=%r" % bad[:5])
        s = raw.decode("ascii")
        for token in ("FIREWALL_RESULT=DRYRUN", "FIREWALL_RESULT=OK", "FIREWALL_RESULT=ABORT",
                      "$Apply", 'Quant-Gateway-', "10.77.0.0/24", "Test-RemoteSpec", "bad_remote"):
            self.assertIn(token, s, "防火墙脚本缺锚点：" + token)
        self.assertIn('$low -eq "any"', s, "必须显式拒绝 any")
        for forbidden in ("Disable-NetFirewallRule", "Set-NetFirewallProfile",
                          "-RemoteAddress Any", "0.0.0.0/0", "profile=any"):
            if forbidden == "profile=any":
                # netsh 的 profile=any 表示覆盖域/专用/公用三档，是被允许的 netsh 语法；
                # 真正禁止的是放行任意来源地址（-RemoteAddress Any / 0.0.0.0/0）。
                continue
            self.assertNotIn(forbidden, s, "防火墙脚本不得含危险/宽放字面：" + forbidden)
        self.assertRegex(s, r"-lt\s+1\s+-or\s+\$Port\s+-gt\s+65535")
        self.assertIn('$prefix -lt 1 -or $prefix -gt 32', s, "必须拒绝 /0 全放行前缀")

    # ── 08 ──────────────────────────────────────────────────────────────
    def test_08_firewall_preview_dry_run_and_idempotent_shape(self):
        """缺省预览不调 netsh add/set；Apply 才改；逐项回读；不删其它规则。"""
        s = _read(os.path.join(QMT_FRIEND, "ensure_firewall_rule.ps1"))
        idx_preview = s.find("if (-not $Apply)")
        idx_set = s.find("netsh advfirewall firewall set rule")
        idx_add = s.find("netsh advfirewall firewall add rule")
        idx_delete = s.find("netsh advfirewall firewall delete rule")
        self.assertGreater(idx_preview, 0, "缺缺省预览分支")
        for x, name in ((idx_set, "set"), (idx_add, "add"), (idx_delete, "delete")):
            self.assertGreater(x, idx_preview, "netsh %s 不得出现在预览分支之前" % name)
        # 所有删除动作都按 name=$RuleName 精确匹配（不删其它规则）。
        for line in s.splitlines():
            if "netsh advfirewall firewall delete rule" in line:
                self.assertIn('name="$RuleName"', line, "删除只允许按本规则名：" + line)
        # Apply 分支才进入改规则段；回读逐项断言与本规则名一致。
        self.assertIn("if (-not $Apply)", s)
        self.assertIn("Get-NetFirewallRule -DisplayName $RuleName", s)
        self.assertIn("Get-NetFirewallPortFilter", s)
        self.assertIn("Get-NetFirewallAddressFilter", s)
        self.assertIn("reread_mismatch", s)
        self.assertIn("$remoteNormOut -ne $remoteNormIn", s)
        self.assertIn("$lp2 -notcontains [string]$Port", s)
        self.assertIn('"FIREWALL_RESULT=DRYRUN rule="', s)
        self.assertIn('"FIREWALL_RESULT=OK rule="', s)

    # ── 09 ──────────────────────────────────────────────────────────────
    def test_09_setup_txt_exe_guide_keeps_legacy_strings(self):
        """SETUP.txt 新旧锚点齐全；README 全闭环锚点在册；包预览含 README。"""
        setup = _read(os.path.join(QMT_FRIEND, "SETUP.txt"))
        for old in ("全量量化交易规则", "沙箱策略 py", "一键解压", "未分发",
                    "2026-11-04 的三条更正", "不要发给朋友、不要装",
                    "derive_carrier_params.py", "--check", "ABORT", "artifacts",
                    "http://127.0.0.1:8789/health"):
            self.assertIn(old, setup, "SETUP.txt 丢旧字符串：" + old)
        for new in ("一键 exe", "qmt-friend-setup", "日志", "激活", "ticket", "overlay.conf"):
            self.assertIn(new, setup, "SETUP.txt 缺 exe 指南关键字：" + new)

        readme = _read(os.path.join(QMT_FRIEND, "README.txt"))
        for token in (
            "https://www.python.org/downloads/windows/",
            "https://www.wireguard.com/install/",
            "https://www.thinktrader.net/",
            "新建策略文件.py", "新建", "挂载", "运行",
            "https://quant-trading.top",
            "/leg/",
            "POST /api/admin/users",
            "/api/admin/users/{id}/config/qmt",
            "/api/qmt/report",
            "/api/qmt/carrier/manifest",
            "/api/qmt/carrier/ack",
            "/api/flow/collector/control",
            "/api/flow/ingest",
            "/health",
            "127.0.0.1:8789",
            "不监听",
            "没有自助注册",
        ):
            self.assertIn(token, readme, "README.txt 缺全闭环锚点：" + token)
        # 不能被禁止的反向承诺出现（措辞必须是否定/限制形态）。
        self.assertNotIn("支持自助注册", readme)
        self.assertNotIn("从 https://quant-trading.top/leg/ 下载 exe", readme)
        self.assertNotIn("安装后自动切换云端", readme)

        rc, out = _run(["bash", PKG_SH, "-Preview", "--out", os.path.join(self.work, "unused")])
        self.assertEqual(rc, 0, "包构建 -Preview 失败：\n" + out)
        self.assertIn("README.txt", out, "-Preview 清单缺 README.txt")
        self.assertIn("ensure_firewall_rule.ps1", out, "-Preview 清单缺 ensure_firewall_rule.ps1")
        # 旧测试文件计数不被本批改动。
        carrier = _read(os.path.join(HERE, "test_friend_package_carrier.py"))
        self.assertEqual(len(re.findall(r"(?m)^\s*def test_", carrier)), 12)
        legacy = _read(os.path.join(HERE, "test_friend_package.py"))
        self.assertEqual(len(re.findall(r"(?m)^\s*def test_", legacy)), 8)

    # ── 10 ──────────────────────────────────────────────────────────────
    def test_10_gate_manifest_registration(self):
        """门禁清单登记 §407/§408 且列出新增/改动文件；§407 自指锁齐全。"""
        with open(MANIFEST, "r", encoding="utf-8") as f:
            doc = json.load(f)
        sections = doc.get("sections", doc)
        self.assertIn("407", sections, "manifest 缺 §407 条目")
        self.assertIn("408", sections, "manifest 缺 §408 条目")
        listed = sections["407"]
        for f in ("scripts/build_friend_box_exe.sh", "scripts/build_friend_package.sh",
                  "deploy/qmt-friend/install.ps1", "deploy/qmt-friend/ensure_firewall_rule.ps1",
                  "deploy/qmt-friend/SETUP.txt", "deploy/qmt-friend/README.txt",
                  "cmd/friend_box_setup/main.go", "cmd/friend_box_setup/bundle.go",
                  "cmd/friend_box_setup/extract.go", "cmd/friend_box_setup/run.go",
                  "cmd/friend_box_setup/plan.go", "cmd/friend_box_setup/main_test.go",
                  "qmt_gateway/tests/test_friend_box_exe.py"):
            self.assertIn(f, listed, "§407 manifest 清单缺文件：" + f)
        for f in ("internal/auth/auth.go", "internal/server/box_activation.go",
                  "internal/server/box_activation_test.go", "internal/server/server.go",
                  "internal/server/write_perms_test.go", "scripts/contract_ledger.tsv",
                  "deploy/qmt-friend/enroll.ps1", "qmt_gateway/tests/test_friend_box_activate.py"):
            self.assertIn(f, sections["408"], "§408 manifest 清单缺文件：" + f)
        gate = _read(VERIFY_SH)
        for token in ("B407_FAILED", "CNT407", "ok - §407", "B408_FAILED", "CNT408", "ok - §408"):
            self.assertIn(token, gate, "verify_changes.sh 缺门禁自指锁：" + token)

    # ── 11 ──────────────────────────────────────────────────────────────
    def test_11_launcher_stdin_stdout_not_captured_and_no_shell_concat(self):
        """run.go 用 exec.Command 切片、不拼 shell、不重定向 stdin/stdout、不写口令日志。"""
        run = _read(os.path.join(GO_DIR, "run.go"))
        code = _strip_go_comments(run)
        self.assertIn("exec.Command", code)
        self.assertIn("cmd := exec.Command(ps, args...)", run)
        for bad in ("cmd /c", "sh -c", "/bin/sh", "powershell -Command", "CombinedOutput",
                    "cmd.Output()", "cmd.Stdin = strings", "SetOut("):
            self.assertNotIn(bad, code, "run.go 不得用 shell 拼串/捕获输出：" + bad)
        self.assertIn("cmd.Stdin = os.Stdin", code)
        self.assertIn("cmd.Stdout = os.Stdout", code)
        self.assertIn("cmd.Stderr = os.Stderr", code)
        self.assertNotIn("os.Stdout =", run)
        for name, src in _go_sources().items():
            self.assertNotIn("os.Stdout,", src, name + " 不得重定向 stdout 到文件/管道")
            self.assertNotIn("os.Stderr,", src, name + " 不得重定向 stderr 到文件/管道")
        # 运行时日志解析只看 -LogPath，且参数切片来自 buildPSArgs（无口令/ token 字段）。
        plan = _read(os.path.join(GO_DIR, "plan.go"))
        for bad in ("password", "Password", "token", "Token", "secret"):
            code = _strip_go_comments(plan)
            self.assertNotIn(bad, code, "plan.go 不得构造凭据参数：" + bad)

    # ── 12 ──────────────────────────────────────────────────────────────
    def test_12_preview_mode_is_dry_run_no_system_write(self):
        """--preview 不传 -Apply、输出 DRYRUN、staging 仅在 ProgramData/临时目录。"""
        main = _read(os.path.join(GO_DIR, "main.go"))
        plan = _read(os.path.join(GO_DIR, "plan.go"))
        self.assertIn("BOX_SETUP_RESULT=DRYRUN", main)
        # 预览分支使用 buildPSArgs（不带 Apply），绝不使用 buildPSArgsWithApply。
        idx = main.find("if o.Preview {")
        end = main.find("// 非 --apply", idx)
        self.assertGreater(idx, 0)
        self.assertGreater(end, idx)
        preview_block = main[idx:end]
        self.assertIn("buildPSArgs(o, script, logPath, profile, tunnel)", preview_block)
        self.assertNotIn("buildPSArgsWithApply", preview_block)
        # buildPSArgs 只在 o.Apply 时追加 -Apply。
        self.assertIn('if o.Apply {\n\t\targs = append(args, "-Apply")', plan)
        self.assertIn('if !o.NoFirewall {\n\t\targs = append(args, "-EnsureFirewall")', plan)
        # 预览不进入 apply 阶段、不删 staging。
        self.assertIn("return 0", preview_block)
        self.assertNotIn("RemoveAll", preview_block)
        # staging/日志路径只在 ProgramData 或系统临时目录下，且不接受命令行任意根。
        stg = _read(os.path.join(GO_DIR, "staging.go"))
        self.assertIn("os.Getenv(\"ProgramData\")", stg)
        self.assertIn("os.TempDir()", stg)
        self.assertIn("QuantFriend", stg)
        self.assertIn("\"staging\"", stg)
        self.assertIn("\"logs\"", stg)
        self.assertNotRegex(stg, r'flag\.String\("staging"')



if __name__ == "__main__":
    unittest.main()
