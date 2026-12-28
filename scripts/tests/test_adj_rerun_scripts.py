#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§440 §ADJ-RERUN-REMOTE-REPATRIATION 本地确定性测试。

只做本地静态/哈希/语法检查：不联网、不执行远端脚本、不改远端或本地运行态。
可用 pytest 或 python3 直接运行（unittest 风格）。
"""
import ast
import hashlib
import json
import os
import py_compile
import re
import subprocess
import tempfile
import unittest
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
DEPLOY_DIR = REPO_ROOT / "deploy" / "gz-ubuntu" / "scripts"
DRIVER = DEPLOY_DIR / "adj_full_rerun_20261227.py"
NOTIFY = DEPLOY_DIR / "adj_rerun_notify_watch.py"
MANIFEST = DEPLOY_DIR / "DEPLOY_MANIFEST.json"
DEPLOY_SCRIPT = REPO_ROOT / "scripts" / "deploy_adj_rerun_scripts_gz.sh"
VERIFY_SCRIPT = REPO_ROOT / "scripts" / "verify_adj_rerun_hardening_gz.sh"
PLAN_DOC = REPO_ROOT / "docs" / "ADJ_RERUN_HARDEN_PLAN_20261227.md"

EXPECTED_DSTS = {
    "adj_full_rerun_20261227.py": "/var/lib/quant-trading-v2/scripts/adj_full_rerun_20261227.py",
    "adj_rerun_notify_watch.py": "/var/lib/quant-trading-v2/scripts/adj_rerun_notify_watch.py",
}
SECRET_PATTERNS = [
    re.compile(r"sk-[A-Za-z0-9]{16,}"),
    re.compile(r"eyJ[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]+\."),
    re.compile(r"-----BEGIN [A-Z ]*PRIVATE KEY-----"),
]


def sha256_file(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


class TestAdjRerunScripts(unittest.TestCase):
    def test_files_exist_nonempty_utf8_and_parse(self):
        for path in (DRIVER, NOTIFY):
            self.assertTrue(path.is_file(), str(path))
            raw = path.read_bytes()
            self.assertGreater(len(raw), 0, str(path))
            text = raw.decode("utf-8")  # 必须是合法 UTF-8
            ast.parse(text, filename=str(path))
            # 用临时 pycache 目录做编译检查，避免污染仓库树
            with tempfile.TemporaryDirectory() as td:
                old = os.environ.get("PYTHONPYCACHEPREFIX")
                os.environ["PYTHONPYCACHEPREFIX"] = td
                try:
                    py_compile.compile(str(path), doraise=True)
                finally:
                    if old is None:
                        os.environ.pop("PYTHONPYCACHEPREFIX", None)
                    else:
                        os.environ["PYTHONPYCACHEPREFIX"] = old

    def test_driver_hardening_tokens(self):
        src = DRIVER.read_text(encoding="utf-8")
        for tok in (
            "GOMEMLIMIT",
            "GOGC",
            '"finished_steps"',
            "stderr=subprocess.STDOUT",
            "stdout=f",
            "--resume-from",
        ):
            self.assertIn(tok, src, "driver 缺少硬化 token: " + tok)
        # 远端探针同款守卫：只允许在 if capture 分支里访问 p.stderr[-1200:]
        self.assertIn("if capture", src)

    def test_driver_stderr_tail_only_in_capture_guard(self):
        src = DRIVER.read_text(encoding="utf-8")
        tree = ast.parse(src)
        guarded_flags = []
        for node in ast.walk(tree):
            if isinstance(node, ast.If) and isinstance(node.test, ast.Name) and node.test.id == "capture":
                seg = ast.get_source_segment(src, node) or ""
                guarded_flags.append("p.stderr[-1200:]" in seg)
        self.assertTrue(
            any(guarded_flags),
            'p.stderr[-1200:] 必须位于 "if capture" 分支内',
        )
        # 逐行核对：每个 p.stderr[-1200:] 所在行都必须落在某个 if capture 的源码行区间内
        guarded_lines = set()
        for node in ast.walk(tree):
            if isinstance(node, ast.If) and isinstance(node.test, ast.Name) and node.test.id == "capture":
                for ln in range(node.lineno, (node.end_lineno or node.lineno) + 1):
                    guarded_lines.add(ln)
        for idx, line in enumerate(src.splitlines(), start=1):
            if "p.stderr[-1200:]" in line:
                self.assertIn(idx, guarded_lines, "存在未受 if capture 保护的 p.stderr[-1200:] 行")

    def test_notify_sigusr1_and_no_service_restart(self):
        src = NOTIFY.read_text(encoding="utf-8")
        self.assertIn("signal.SIGUSR1", src)
        # §434 负锁：禁止对 SERVICE 做 stop/start/restart
        self.assertNotIn('ctl("systemctl", "stop", SERVICE)', src)
        self.assertNotIn('ctl("systemctl", "start", SERVICE)', src)
        self.assertIsNone(
            re.search(r'ctl\(\s*"systemctl"\s*,\s*"(?:stop|start|restart)"', src),
            "notify 不得再通过 ctl 停/启/重启服务",
        )
        self.assertIsNone(
            re.search(r'systemctl[\'"\s,]+(?:stop|start|restart)\b', src),
            "notify 不得出现 systemctl 启停/重启调用",
        )
        # 只读查询 service 状态与 SIGUSR1 热加载是允许的
        self.assertIn('"show"', src)

    def test_driver_proof_ok_accepts_any_same_dv_formal_full_ok_audit(self):
        """§5.17.1：同 data_version 多次正式审计时，候选的 b4_audit_run_id 命中任一 formal/full/ok 即可。"""
        import importlib.util
        import sqlite3

        spec = importlib.util.spec_from_file_location("adj_full_rerun_script", str(DRIVER))
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)

        dv = "adj-test-dv"
        tag = "hfq-forward-fill-2:dv=%s:ev=abcdef12" % dv
        latest_audit = "audit-2026-12-27 18:22:19-2"
        older_audit = "audit-2026-12-27 01:54:54-1"
        other_dv_audit = "audit-2026-12-26 00:00:00-0"

        def mkdb():
            c = sqlite3.connect(":memory:")
            c.row_factory = sqlite3.Row
            c.executescript(
                """
                CREATE TABLE research_candidates(
                    id INTEGER, adj_basis TEXT, b4_data_version TEXT, b4_audit_run_id TEXT,
                    b4_status TEXT, b4_bad_adj_stocks INTEGER, b4_skipped_events_bad_adj INTEGER,
                    rerun_batch_id TEXT, reason TEXT);
                CREATE TABLE ths_adj_audit_runs(
                    run_id TEXT, source TEXT, scope TEXT, verdict TEXT, data_version TEXT);
                """
            )
            c.execute(
                "INSERT INTO research_candidates VALUES (?,?,?,?,?,?,?,?,?)",
                (7, tag, dv, older_audit, "ok", 0, 0, "adj-rerun-20261227-9c240a7e", "ok reason"),
            )
            c.executemany(
                "INSERT INTO ths_adj_audit_runs VALUES (?,?,?,?,?)",
                [
                    (older_audit, "formal", "full", "ok", dv),
                    (latest_audit, "formal", "full", "ok", dv),
                    (other_dv_audit, "formal", "full", "ok", "adj-other"),
                    ("audit-stage-fail", "stage", "full", "ok", dv),
                    ("audit-formal-fail", "formal", "full", "fail", dv),
                ],
            )
            c.commit()
            return c

        old = mod.ro_db
        mod.ro_db = mkdb
        try:
            # 候选绑定较早的同版本正式 ok 审计：即便 latest_audit 已刷新，也应判新鲜。
            self.assertEqual(mod.proof_ok(7, dv, tag, latest_audit), "")
            # 绑定其它 data_version 的审计：必须拒绝。
            c = mkdb()
            c.execute("UPDATE research_candidates SET b4_audit_run_id=? WHERE id=7", (other_dv_audit,))
            c.commit()
            mod.ro_db = lambda: c
            self.assertEqual(mod.proof_ok(7, dv, tag, latest_audit), "audit_run_id_invalid")
            # 绑定 stage/non-ok 审计：必须拒绝。
            for bad in ("audit-stage-fail", "audit-formal-fail", "missing-run", ""):
                c = mkdb()
                c.execute("UPDATE research_candidates SET b4_audit_run_id=? WHERE id=7", (bad,))
                c.commit()
                mod.ro_db = lambda c=c: c
                self.assertEqual(mod.proof_ok(7, dv, tag, latest_audit), "audit_run_id_invalid")
        finally:
            mod.ro_db = old

    def test_driver_export_after_uses_real_research_candidates_columns(self):
        """export_after 必须按真实 research_candidates 列导出（不存在 name/updated_at）。"""
        import importlib.util
        import sqlite3

        spec = importlib.util.spec_from_file_location("adj_full_rerun_script", str(DRIVER))
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
        c = sqlite3.connect(":memory:")
        c.row_factory = sqlite3.Row
        c.executescript(
            """
            CREATE TABLE research_candidates(
                id INTEGER, created_at TEXT, kind TEXT, status TEXT, factors TEXT, weights TEXT,
                metric REAL, ic_mean REAL, ir REAL, avg_excess REAL, horizon INTEGER, reason TEXT,
                guard TEXT, params TEXT, fidelity TEXT, adj_basis TEXT, b4_data_version TEXT,
                b4_audit_run_id TEXT, b4_status TEXT, b4_bad_adj_stocks INTEGER,
                b4_skipped_events_bad_adj INTEGER, b4_horizon INTEGER, b4_completed_at TEXT,
                rerun_batch_id TEXT, decision_source TEXT, manual_decided_at TEXT,
                auto_decision TEXT, auto_decided_at TEXT, auto_decision_reason TEXT);
            INSERT INTO research_candidates(id, kind, status, avg_excess, factors)
            VALUES (7, 'factor', 'proposed', 0.0123, '["RDRatio"]');
            """
        )
        old_ro, old_after, old_log = mod.ro_db, mod.AFTER, mod.log
        with tempfile.TemporaryDirectory() as td:
            after = Path(td) / "after.json"
            mod.ro_db = lambda: c
            mod.AFTER = str(after)
            mod.log = lambda msg: None
            try:
                mod.export_after()
            finally:
                mod.ro_db, mod.AFTER, mod.log = old_ro, old_after, old_log
            rows = json.loads(after.read_text(encoding="utf-8"))
            self.assertEqual(len(rows), 1)
            self.assertEqual(rows[0]["id"], 7)
            self.assertEqual(rows[0]["factors"], '["RDRatio"]')
            self.assertIn("auto_decision_reason", rows[0])
            self.assertNotIn("name", rows[0])

    def test_driver_dry_run_bad_skips_allows_only_expected_cases(self):
        """dry-run 允许正常/幂等/人工锁定/既有 rejected；其它 ineligible 仍阻断。"""
        import importlib.util

        spec = importlib.util.spec_from_file_location("adj_full_rerun_script", str(DRIVER))
        mod = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(mod)
        items = [
            {"candidate_id": 1, "action": "skipped", "skip_reason": "idempotent", "reason": "already_decided"},
            {"candidate_id": 2, "action": "skipped", "skip_reason": "skipped_zero"},
            {"candidate_id": 3, "action": "skipped", "skip_reason": "skipped_no_metric"},
            {"candidate_id": 4, "action": "skipped", "skip_reason": "skipped_ineligible", "reason": "manual_locked"},
            {"candidate_id": 5, "action": "skipped", "skip_reason": "skipped_ineligible", "reason": "unexpected_status", "old_status": "rejected"},
            {"candidate_id": 6, "action": "skipped", "skip_reason": "skipped_ineligible", "reason": "unexpected_status", "old_status": "proposed"},
            {"candidate_id": 7, "action": "skipped", "skip_reason": "skipped_ineligible", "reason": "adj_basis_mismatch", "old_status": "proposed"},
            {"candidate_id": 8, "action": "applied", "planned": "approve"},
        ]
        bad = mod.dry_run_bad_skips({"items": items})
        self.assertEqual([it["candidate_id"] for it in bad], [6, 7])

    def test_no_known_secret_patterns(self):
        for path in (DRIVER, NOTIFY):
            text = path.read_text(encoding="utf-8")
            for pat in SECRET_PATTERNS:
                self.assertIsNone(
                    pat.search(text),
                    "%s 命中疑似秘密模式 %s" % (path.name, pat.pattern),
                )

    def test_manifest_matches_repo_bytes(self):
        data = json.loads(MANIFEST.read_text(encoding="utf-8"))
        files = data.get("files")
        self.assertIsInstance(files, list)
        self.assertEqual(len(files), 2)
        prov = data.get("provenance", {})
        self.assertEqual(prov.get("source_host"), "gz")
        self.assertEqual(prov.get("retrieval_date"), "2026-12-27")
        seen = set()
        for entry in files:
            src = entry["src"]
            seen.add(src)
            self.assertIn(src, EXPECTED_DSTS)
            self.assertEqual(entry["dst"], EXPECTED_DSTS[src])
            self.assertEqual(entry["mode"], "0755")
            self.assertEqual(entry["owner"], "root:root")
            self.assertRegex(entry["sha256"], r"^[0-9a-f]{64}$")
            # 回收入库要求：未修订的脚本仓库副本与远端原件逐字节一致；
            # 经授权的 post-recovery 热修（如 20261228 proof_ok 审计查找）保留原件哈希以供审计。
            self.assertRegex(entry.get("remote_original_sha256", ""), r"^[0-9a-f]{64}$")
            if entry.get("sha256_origin") == "remote_original_byte_identical":
                self.assertEqual(entry.get("remote_original_sha256"), entry["sha256"])
            repo_path = DEPLOY_DIR / src
            self.assertTrue(repo_path.is_file())
            self.assertEqual(
                sha256_file(repo_path),
                entry["sha256"],
                "manifest sha256 与仓库当前文件不一致: " + src,
            )
            # 文件权限需保留可执行位
            self.assertTrue(os.access(repo_path, os.X_OK), "仓库副本缺少可执行位: " + src)
            rs = entry.get("remote_stat", {})
            self.assertEqual(rs.get("mode"), "0755")
            self.assertEqual(rs.get("owner"), "root:root")
        self.assertEqual(seen, set(EXPECTED_DSTS))

    def test_deploy_script_syntax_and_static_locks(self):
        self.assertTrue(DEPLOY_SCRIPT.is_file())
        self.assertTrue(os.access(DEPLOY_SCRIPT, os.X_OK), "部署脚本需可执行")
        r = subprocess.run(["bash", "-n", str(DEPLOY_SCRIPT)], capture_output=True, text=True)
        self.assertEqual(r.returncode, 0, r.stderr)
        src = DEPLOY_SCRIPT.read_text(encoding="utf-8")
        # 必要能力 token
        for tok in (
            "DEPLOY_MANIFEST.json",
            "/var/backups/quant/adj-rerun-scripts-",
            "install -o root -g root -m 0755",
            "sha256sum",
            "--push",
            "--rollback",
            "sudo -n",
        ):
            self.assertIn(tok, src, "部署脚本缺少 token: " + tok)
        # 负锁：不得自动启停 systemd、不得触发续跑或直接调用驱动脚本
        self.assertIsNone(re.search(r"systemctl\s+(?:stop|start|restart)\b", src))
        self.assertIsNone(re.search(r"ctl\s*\(\s*[\"']systemctl[\"']\s*,\s*[\"'](?:stop|start|restart)", src))
        self.assertNotIn("adj_full_rerun_20261227.py", src)
        self.assertNotIn("--resume-from", src)

    def test_verify_script_upgraded_manifest_comparison(self):
        self.assertTrue(VERIFY_SCRIPT.is_file())
        r = subprocess.run(["bash", "-n", str(VERIFY_SCRIPT)], capture_output=True, text=True)
        self.assertEqual(r.returncode, 0, r.stderr)
        src = VERIFY_SCRIPT.read_text(encoding="utf-8")
        self.assertIn("DEPLOY_MANIFEST", src)
        self.assertIn("sha256sum", src)
        self.assertIn("ADJ_RERUN_HARDEN_GZ_OK=1", src)
        self.assertIn("ADJ_RERUN_HARDEN_GZ_BAD=", src)
        self.assertIn("if capture", src)
        self.assertIn("p.stderr[-1200:]", src)

    def test_docs_keep_existing_tokens(self):
        text = PLAN_DOC.read_text(encoding="utf-8")
        for tok in ("§ADJ-RERUN-CORE", "§ADJ-RERUN-NOTIFY", "当时不在 git"):
            self.assertIn(tok, text)


if __name__ == "__main__":
    unittest.main()
