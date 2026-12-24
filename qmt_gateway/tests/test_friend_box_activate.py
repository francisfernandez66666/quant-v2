#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§FRIEND-BOX-ACTIVATE（门禁段 §408）独立静态锁：零现场输入形态。

为什么独立成文件而不是塞进 test_friend_box_exe.py：
  旧文件被 §171/§407 锁成 12 例，往里面加例会迫使每次迭代改计数；本文件单独承载
  激活形态的静态边界，新增/调整断言不影响旧文件的用例数。

锁定清单（与计划 §7.2A 对齐，均为静态文本/字节断言，不联网、不读真实凭据）：
  1) install.ps1 profile 分支无 Read-Host、三枚新参数缺省空、profile allowlist/校验锚点齐；
  2) STEP6 tunnel sidecar 导入/幂等/ACL/删除源与 STEP9C 防火墙开关锚点齐；
  3) enroll.ps1 -ActivationFile 分支只打 Mask/不打印 ticket、请求体仅五个字段、https、删除时机；
  4) enroll.ps1 旧交互路径与 §168 锚点不丢，且不会命中禁止的注册/设备旧路由正则；
  5) install.ps1 仍保留两处 Read-Host -AsSecureString 旧路径且 profile 模式不可达；
  6) build_friend_package.sh deny 清单含 *.conf / *.ticket / friend-box*.json；
  7) auth.go 无明文票据字段（只存 sha256）、单次/短 TTL/绑定/吊销实现字面在册；
  8) box_activation.go 只读 StoredQMTConfigFor（不调 Get/SetQMTConfigFor）、响应无 password；
  9) 两条路由注册 + 匿名写白名单 + 契约台账两行都在册；
 10) 旧 12 例必需名仍在 test_friend_box_exe.py 中。
"""
import os
import re
import sys
import unittest

sys.dont_write_bytecode = True

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(os.path.dirname(HERE))


def _read(rel):
    with open(os.path.join(REPO, rel), "r", encoding="utf-8") as f:
        return f.read()


def _read_bytes(rel):
    with open(os.path.join(REPO, rel), "rb") as f:
        return f.read()


def _strip_comments(text, line_prefix=("#", "//"), block=True):
    """去掉注释便于只检查可执行代码（PS 的 # 注释 / Go 的 // 与 /* */）。"""
    s = text
    if block:
        s = re.sub(r"/\*.*?\*/", "", s, flags=re.S)
    out = []
    for line in s.splitlines():
        st = line.lstrip()
        if any(st.startswith(p) for p in line_prefix if p != "//"):
            continue
        if "//" in line and line_prefix == ("//",):
            line = line.split("//", 1)[0]
        out.append(line)
    return "\n".join(out)


class TestFriendBoxActivate(unittest.TestCase):

    def test_01_install_ps1_zero_input_params_and_profile_guards(self):
        """install.ps1 三枚零输入参数默认空；profile 分支无 Read-Host 且校验锚点在册。"""
        raw = _read_bytes("deploy/qmt-friend/install.ps1")
        self.assertEqual(raw[:3], b"\xef\xbb\xbf", "install.ps1 必须保留 UTF-8 BOM")
        s = raw.decode("utf-8-sig")
        for tok in ('[string]$ProfilePath = ""', '[string]$TunnelConfPath = ""',
                    '[string]$ActivationFile = ""', '[string]$LogPath = ""'):
            self.assertIn(tok, s, "缺零输入/日志参数：" + tok)
        # profile 处理段（首个 if ($ProfilePath) 到 APPLY= 日志）内绝不能出现 Read-Host。
        start = s.find("if ($ProfilePath) {")
        end = s.find('Log ("APPLY="', start)
        self.assertGreater(start, 0)
        self.assertGreater(end, start)
        profile_block = s[start:end]
        self.assertNotIn("Read-Host", profile_block, "profile 分支不得询问现场输入（Read-Host）")
        for tok in ("profile_bad", "profile_incomplete", "profile_path_bad",
                    "profile_unknown_key", "PROFILE result=OK", "activation_file_missing",
                    "Resolve-ProfileBasename", "65536"):
            self.assertIn(tok, profile_block, "profile 校验缺锚点：" + tok)
        for tok in ('"format"', '"account"', '"username"', '"overlay_ip"', '"decision_ip"',
                    '"base_url"', '"activation_file"', '"tunnel_conf"', '"instance"',
                    '"gateway_port"', '"task_prefix"', '"instance_name"', '"root"',
                    '"tools_dir"', '"qmt_root"', '"python_exe"', '"export_root"',
                    '"archive_root"', '"archive_script"', '"strategy_file"', '"bridge_dir"',
                    '"history_script"', '"source_datadir"', '"target_datadir"'):
            self.assertIn(tok, profile_block, "profile allowlist 缺键：" + tok)
        # profile 模式不得走到旧交互 Read-Host：OverlayIP 空时有 profile 早退，身份问询只在非 profile。
        self.assertIn('if ($ProfilePath) { Abort 7 "profile_incomplete" }', s)
        self.assertIn('if (-not $ProfilePath) {', s)
        # CLI 显式优先：profile 填值走 Set-ProfileParam 且只在参数未被绑定（$PSBoundParameters）时。
        self.assertIn("$script:BoundParams", s)
        self.assertIn("Set-ProfileParam", s)
        self.assertIn("if ($BaseUrl -notmatch '^https://')", s)

    def test_02_install_ps1_tunnel_and_firewall_anchors(self):
        """STEP6 隧道 sidecar 与 STEP9C 防火墙锚点/开关/幂等/ACL/删除时机齐全。"""
        s = _read("deploy/qmt-friend/install.ps1")
        for tok in ("STEP6_TUNNEL copied=1", "STEP6_TUNNEL exists_same=1",
                    "STEP6_TUNNEL would_copy_conf=1", "tunnel_conf_exists_differs",
                    "tunnel_conf_bad", "tunnel_conf_missing", "tunnel_conf_copy_failed",
                    "tunnel_conf_acl_failed", "C:\\ProgramData\\WireGuard\\Tunnels",
                    "icacls", "*S-1-5-32-544:F", "*S-1-5-18:F",
                    "[Interface]", "PrivateKey", "Address", "Move-Item",
                    "STEP9C_FIREWALL would_ensure=1", "STEP9C_FIREWALL rule=",
                    "firewall_rule_failed", "firewall_script_absent", "ensure_firewall_rule.ps1",
                    "Quant-Gateway-", "if ($EnsureFirewall)", "if ($Apply)"):
            self.assertIn(tok, s, "install.ps1 缺零输入锚点：" + tok)
        # 隧道只在 -Apply 时复制并删除源；预览不落盘。
        self.assertIn("if ($Apply -and $tcSrcFull -ne $tcDstFull)", s)
        self.assertIn("} elseif (-not $Apply) {", s)
        # 防火墙：仅 $Apply 且 $EnsureFirewall 同时成立才真加规则。
        self.assertIn("if ($EnsureFirewall) {", s)
        seg = s[s.find("if ($EnsureFirewall) {"):]
        self.assertIn("if ($Apply) {", seg)
        self.assertIn("-Apply *>&1", seg)
        # STEP7 预览带 activation_file=present|absent；apply 时传 -ActivationFile。
        self.assertIn('activation_file=" + $actFlag', s)
        self.assertIn('$enrollArgs["ActivationFile"] = $ActivationFile', s)
        # 日志路径：-LogPath 落盘且 PASS/ABORT 都有保存；旧 TEMP 日志/LOG= 锚点保留。
        self.assertIn("[System.IO.File]::WriteAllLines($LogPath, $logLines", s)
        self.assertIn("qmt-leg-install-", s)
        self.assertIn('Log ("LOG=" + $tail)', s)
        self.assertIn('Log ("LEG_INSTALL=ABORT step="', s)
        self.assertIn('Log ("LEG_INSTALL=PASS commit="', s)

    def test_03_enroll_activation_branch_static(self):
        """enroll.ps1 激活分支：HTTPS/五字段/不打印票据/删除时机/只打 Mask/不询口令。"""
        s = _read("deploy/qmt-friend/enroll.ps1")
        self.assertIn('[string]$ActivationFile = ""', s)
        a0 = s.find("if ($ActivationFile) {")
        a1 = s.find("} else {", a0)
        self.assertGreater(a0, 0)
        self.assertGreater(a1, a0)
        block = s[a0:a1]
        for tok in ("/api/qmt/box-activate", "Invoke-RestMethod", "-Method Post", "https://",
                    "ticket = $ticket", "account = $Account", "overlay_ip = $OverlayIP",
                    "username = $Username", "instance_name = $InstanceName",
                    "ticket", "activation_bad_response", "invalid_or_expired_ticket",
                    "no_live_perm", "token_not_provisioned", "ENROLL step=activation_failed"):
            self.assertIn(tok, block, "enroll 激活分支缺锚点：" + tok)
        # 请求体只能有五个字段（构造 hashatble 不能塞 password/user_id 等）。
        m = re.search(r"\$actBody = @\{(.*?)\}\s*\|\s*ConvertTo-Json", block, re.S)
        self.assertIsNotNone(m, "找不到激活请求体构造")
        keys = re.findall(r"^\s*([a-z_]+)\s*=", m.group(1), re.M)
        self.assertEqual(sorted(keys), sorted(["ticket", "account", "overlay_ip", "username",
                                               "instance_name"]),
                         "激活请求体只能含 ticket/account/overlay_ip/username/instance_name")
        # 绝不打印票据原文；只允许 Mask token（尾部 6 位）。
        for line in s.splitlines():
            if "Write-Host" in line or "Write-Output" in line:
                self.assertNotRegex(line, r"\bticket\b", "输出行不得包含 ticket：%s" % line)
        self.assertIn('Write-Host ("ENROLL step=token_read {0}" -f (Mask $token))', s)
        self.assertIn('Write-Host "ENROLL mode=activation result=OK"', s)
        # 响应成功或服务端拒绝（HTTP 状态码）都要删 sidecar 票据；仅传输失败保留。
        self.assertGreaterEqual(block.count("Remove-Item -LiteralPath $actPath -Force"), 2,
                                "激活响应成功与拒绝两路都必须删除票据 sidecar")
        self.assertIn("Transport failure only: keep the ticket sidecar", block)
        # 激活模式下不读交互口令/钥匙。
        self.assertNotIn("Read-Host", block)
        # 激活取到的 key 必须做长度/占位值校验，只从响应 gateway_token 读。
        self.assertIn("$activationToken = [string]$actResp.gateway_token", s)
        self.assertIn("placeholder|changeme|change_me|replace_me|your_token|example|dummy|xxxx", s)
        self.assertIn("$activationToken.Length -lt 16", s)

    def test_04_enroll_legacy_path_preserved_and_forbidden_regex_absent(self):
        """enroll.ps1 旧交互两处 SecureString、§168 錨点、禁用路由正则不命中且新代码 ASCII。"""
        s = _read("deploy/qmt-friend/enroll.ps1")
        self.assertEqual(len(re.findall(r"Read-Host\s+-Prompt\s+\"[^\"]+\"\s+-AsSecureString", s)), 2,
                         "enroll.ps1 旧交互口令/钥匙两处 Read-Host -AsSecureString 必须保留")
        for tok in ("/api/auth/login", "/api/qmt/state", "no_live_perm",
                    "account_tail_mismatch_two_registry", "Mask", "perm_ok",
                    "ENROLL_RESULT=OK", "ENROLL_RESULT=DRYRUN"):
            self.assertIn(tok, s, "enroll.ps1 丢 §168 旧锚点：" + tok)
        # 旧路由正则不得命中（新路由路径不含 enroll/device/register 子段）。
        self.assertIsNone(re.search(r"/api/[a-z-]+/(enroll|device|register)", s),
                          "enroll.ps1 命中 §168 禁止的 /api/.../(enroll|device|register) 路由")
        # 新增锚点/字符串纯 ASCII；旧中文注释允许存在，但带新路由/新锚点的行必须 ASCII。
        lines = s.splitlines()
        for i, line in enumerate(lines, 1):
            if any(k in line for k in ("box-activate", "activation_", "ENROLL mode=activation",
                                       "ActivationFile", "Mask $token")):
                self.assertTrue(all(ord(ch) < 128 for ch in line),
                                "enroll.ps1 新逻辑行必须是纯 ASCII（第 %d 行）" % i)

    def test_05_package_builder_deny_and_preview(self):
        """包构建器 deny 含新凭据扩展名且仍保持旧锚点；新文件在 -Preview 白名单末尾。"""
        s = _read("scripts/build_friend_package.sh")
        self.assertIn("*.conf", s)
        self.assertIn("*.ticket", s)
        self.assertIn("friend-box*.json", s)
        for tok in ("config.xt.json", "data.db", "auth.json", "*.pre-*", "*.token",
                    "*.pem", "*.key", "reason=deny_list_hit", "reason=missing_files",
                    "flow_proxy.py flow_collector.py box_liveness.py",
                    "ARTIFACTS_PLAN=2", "ARTIFACTS=$ART_N version=$ART_VER"):
            self.assertIn(tok, s, "build_friend_package.sh 丢旧锚点：" + tok)
        # 新文件只追加在 FRIEND_FILES 末尾，不破坏旧连续子串。
        m = re.search(r'FRIEND_FILES="(.*?)"', s, re.S)
        self.assertIsNotNone(m)
        files = m.group(1).split()
        self.assertEqual(files[-2:], ["ensure_firewall_rule.ps1", "README.txt"],
                         "新白名单文件必须追加在 FRIEND_FILES 末尾")

    def test_06_auth_activation_storage_hashed_single_use(self):
        """auth.go 无明文票据字段、仅存 sha256、单次/TTL/绑定/吊销/会话 TTL 字面在册。"""
        s = _read("internal/auth/auth.go") + "\n" + _read("internal/auth/box_activation.go")
        for tok in ("BoxActivations []BoxActivation",
                    'json:"box_activations,omitempty"',
                    'TicketSHA256 string `json:"ticket_sha256"`',
                    "TicketID string", "AccountSHA256", "AccountTail4",
                    "OverlayIP", "InstanceName", "CreatedAt", "ExpiresAt", "CreatedBy",
                    "RevokedAt", "RevokedBy", "UsedAt", "UsedByIP",
                    "BoxActivationDefaultTTL", "BoxActivationMaxTTL",
                    "BoxActivationSessionTTL",
                    "func (m *Manager) IssueBoxActivation",
                    "func (m *Manager) RevokeBoxActivation",
                    "func (m *Manager) ConsumeBoxActivation",
                    "ValidateBoxActivationUser",
                    "issueSessionAt", "subtle.ConstantTimeCompare",
                    "BoxActivationStoreError"):
            self.assertIn(tok, s, "auth.go 缺激活实现/字段锚点：" + tok)
        # 不得出现明文 ticket 落盘字段（json:"ticket" 或 Ticket string 业务字段）。
        self.assertNotRegex(s, r'Ticket\s+string\s+`json:"ticket"')
        self.assertNotRegex(s, r'json:"ticket"\s*`')
        # 旧 auth.json 兼容：omitempty（旧档无该字段）且 Init 不因缺字段失败。
        self.assertIn('json:"box_activations,omitempty"', s)
        # 单次消费：used_at 置位 + 失败回滚（不消费）字面。
        self.assertIn("UsedAt", s)
        self.assertIn("ErrBoxActivationInvalid", s)
        self.assertIn("ErrBoxActivationNoPerm", s)
        self.assertIn("ErrBoxActivationPersist", s)
        self.assertIn("ErrBoxActivationStore", s)

    def test_07_handler_reads_own_stored_token_only(self):
        """box_activation.go 只读 StoredQMTConfigFor、响应无 password、限流/缓存/审计边界齐全。"""
        s = _read("internal/server/box_activation.go")
        code = _strip_comments(s, line_prefix=("//",))
        self.assertIn("StoredQMTConfigFor", code)
        self.assertNotIn("SetQMTConfigFor", code, "激活 handler 不得写 rules.qmt")
        self.assertNotIn("GetQMTConfigFor", code, "激活 handler 不得走可回落读取")
        for tok in ('limiter.allow("boxact|"+clientIP(r)',
                    "boxActivateRateMax", "boxActivateRateWindow",
                    "Cache-Control", "no-store",
                    "invalid_or_expired_ticket", "no_live_perm", "token_not_provisioned",
                    "box_activation_unavailable", "handleQMTBoxActivate",
                    "handleAdminBoxActivation", "denyOutOfScope",
                    "BoxActivationHashForAudit", "AccountTail4", "decodeStrictJSON"):
            self.assertIn(tok, s, "box_activation.go 缺边界锚点：" + tok)
        # 响应结构绝无 password 字段；请求结构不含 user_id 字段（一律忽略）。
        m = re.search(r"type boxActivateResp struct \{(.*?)\}", s, re.S)
        self.assertIsNotNone(m)
        self.assertNotIn("password", m.group(1).lower())
        self.assertNotIn("Password", m.group(1))
        self.assertIn('json:"gateway_token"', m.group(1))
        self.assertIn('json:"session_token"', m.group(1))
        self.assertIn('json:"session_ttl_sec"', m.group(1))
        rq = re.search(r"type boxActivateReq struct \{(.*?)\}", s, re.S)
        self.assertIsNotNone(rq)
        self.assertNotIn("user_id", rq.group(1), "匿名激活请求结构不得有 user_id 字段")

    def test_08_routes_allowlist_ledger_and_old_tests(self):
        """两条路由注册/匿名写白名单/契约台账行/旧 12 例既有锚点都在册。"""
        srv = _read("internal/server/server.go")
        self.assertIn('POST /api/admin/users/{id}/box-activation', srv)
        self.assertIn('POST /api/qmt/box-activate', srv)
        line_admin = [l for l in srv.splitlines()
                      if "box-activation" in l and "HandleFunc" in l]
        self.assertEqual(len(line_admin), 1)
        self.assertIn("strictAllPermsMiddleware", line_admin[0])
        self.assertIn("auth.PermUserAdmin", line_admin[0])
        self.assertIn("auth.PermTradingAdmin", line_admin[0])
        wp = _read("internal/server/write_perms_test.go")
        self.assertIn('"POST /api/qmt/box-activate"', wp)
        m = re.search(r"writeBootstrapAllowlist\s*=\s*map\[string\]string\{(.*?)\}", wp, re.S)
        self.assertIsNotNone(m)
        self.assertIn("/api/qmt/box-activate", m.group(1))
        ledger = _read("scripts/contract_ledger.tsv")
        self.assertRegex(ledger, r"(?m)^POST\t/api/qmt/box-activate\t")
        self.assertRegex(ledger, r"(?m)^POST\t/api/admin/users/\{id\}/box-activation\t")
        # 台账行带真实 file:line:anchor evidence（不是空话）。
        self.assertRegex(ledger, r"(?m)^POST\t/api/qmt/box-activate\t[^\t]+\tdeploy/qmt-friend/enroll\.ps1:\d+:/api/qmt/box-activate\t")
        self.assertRegex(ledger, r"(?m)^POST\t/api/admin/users/\{id\}/box-activation\t[^\t]+\tinternal/server/server\.go:\d+:POST /api/admin/users/\{id\}/box-activation\t")
        # 旧 test_friend_box_exe.py 12 个必需名仍在（不因新增 activate 文件而改旧文件计数）。
        exe_test = _read("qmt_gateway/tests/test_friend_box_exe.py")
        for name in (
            "test_01_build_script_and_go_sources_present",
            "test_02_build_script_uses_package_builder_single_source",
            "test_03_go_exe_cross_compiles_for_windows",
            "test_04_wrap_inspect_extract_and_check_ok",
            "test_05_exe_and_go_never_handle_credentials",
            "test_06_install_ps1_new_params_default_off_and_bom",
            "test_07_firewall_script_ascii_and_restricted_remote",
            "test_08_firewall_preview_dry_run_and_idempotent_shape",
            "test_09_setup_txt_exe_guide_keeps_legacy_strings",
            "test_10_gate_manifest_registration",
            "test_11_launcher_stdin_stdout_not_captured_and_no_shell_concat",
            "test_12_preview_mode_is_dry_run_no_system_write",
        ):
            self.assertIn("def %s(" % name, exe_test, "旧 12 例必需名缺失：" + name)
        # Go 测试文件 10 个必需 TestBoxActivation* 命名用例在册。
        gt = _read("internal/server/box_activation_test.go")
        for name in (
            "TestBoxActivation01NormalAndSessionExpiry",
            "TestBoxActivation02InvalidTicketNoConsume",
            "TestBoxActivation03ConcurrentSingleUse",
            "TestBoxActivation04NoLivePermNoConsume",
            "TestBoxActivation05TokenNotProvisionedNoWrite",
            "TestBoxActivation06BodyUserIDIgnored",
            "TestBoxActivation07ResponseNoPassword",
            "TestBoxActivation08AdminAuthAndTenantScope",
            "TestBoxActivation09LogsNoSecrets",
            "TestBoxActivation10CorruptAuthFailClosed",
        ):
            self.assertIn("func %s(t *testing.T)" % name, gt, "缺必需 Go 用例：" + name)


if __name__ == "__main__":
    unittest.main()
