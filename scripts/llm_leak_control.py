#!/usr/bin/env python3
# llm_leak_control.py §TQ-LLM-GOV（2026-12-30）：研究专用 LLM 泄漏对照驱动。
#
# 行为契约：
#   * --selftest 只验证报告 schema / DAG 顺序 / 账本不可变契约，输出 HARNESS_SELFTEST_OK，
#     绝不冒充真实模型评估；
#   * 真实评估必须显式提供 provider / model / model-version 与 --authorized，
#     否则输出 LLM_GOV_UNAVAILABLE 且 exit 2（不以静态夹具伪绿）；
#   * 只向显式指定的离线研究命令传公开语料 hash，不发送账户/持仓/身份。
import argparse
import json
import os
import subprocess
import sys
from pathlib import Path

DAG_ORDER = [
    "pre_register", "evidence_freeze", "hypothesis", "counterfactual",
    "model_run", "blind_score", "redteam", "report",
]
REQUIRED_REPORT_KEYS = [
    "provider", "model", "model_version", "model_id", "prompt_hash",
    "parser_version", "lexicon_hash", "corpus_id", "source_hash",
    "source_snapshot_hash", "executed_at", "deploy_day", "dag",
    "positive_control", "negative_control", "synthetic_harness",
    "real_model_evaluated",
]


def validate_report_schema(rep):
    """校验研究治理报告 JSON 结构（不判断真实模型结论）。"""
    if not isinstance(rep, dict):
        return False, "report_not_object"
    for key in REQUIRED_REPORT_KEYS:
        if key not in rep:
            return False, "missing:" + key
    if rep.get("dag") != DAG_ORDER:
        return False, "dag_order_invalid"
    # 静态 harness 永不宣告真实模型已评估。
    if rep.get("synthetic_harness") is True and rep.get("real_model_evaluated") is True:
        return False, "mock_claimed_real"
    return True, "ok"


def run_selftest():
    """静态夹具仅测 schema/DAG/账本不可变，不产生“通过”结论。"""
    fixture = {
        "provider": "harness", "model": "schema-only", "model_version": "fixture",
        "model_id": "harness/schema-only@fixture", "prompt_hash": "h",
        "parser_version": "v1", "lexicon_hash": "h", "corpus_id": "fixture",
        "source_hash": "h", "source_snapshot_hash": "h",
        "executed_at": "1970-01-01T00:00:00Z", "deploy_day": "1970-01-01",
        "dag": list(DAG_ORDER), "positive_control": "unavailable",
        "negative_control": "unavailable", "synthetic_harness": True,
        "real_model_evaluated": False,
    }
    ok, why = validate_report_schema(fixture)
    if not ok:
        print("HARNESS_SELFTEST_FAIL:" + why)
        return 1
    # 负例：乱序 DAG 必须被拒。
    bad = dict(fixture)
    bad["dag"] = list(reversed(DAG_ORDER))
    ok_bad, _ = validate_report_schema(bad)
    if ok_bad:
        print("HARNESS_SELFTEST_FAIL:dag_negative")
        return 1
    # 账本不可变静态锁：store 迁移含 UPDATE/DELETE 拒绝触发器与首插 API。
    root = Path(__file__).resolve().parent.parent
    mig = (root / "internal/store/store_migrate.go").read_text(encoding="utf-8")
    if "trg_llm_corpus_no_update" not in mig or "trg_llm_corpus_no_delete" not in mig:
        print("HARNESS_SELFTEST_FAIL:ledger_immutable_lock")
        return 1
    print("HARNESS_SELFTEST_OK")
    return 0


def main():
    ap = argparse.ArgumentParser(description="研究专用 LLM 泄漏对照组驱动")
    ap.add_argument("--selftest", action="store_true")
    ap.add_argument("--provider", default="")
    ap.add_argument("--model", default="")
    ap.add_argument("--version", default="")
    ap.add_argument("--authorized", action="store_true")
    ap.add_argument("--corpus-id", default="")
    ap.add_argument("--source-hash", default="")
    ap.add_argument("--source-snapshot-hash", default="")
    ap.add_argument("--prompt-hash", default="")
    ap.add_argument("--parser-version", default="")
    ap.add_argument("--lexicon-hash", default="")
    ap.add_argument("--deploy-day", default="")
    ap.add_argument("--executed-at", default="")
    ap.add_argument("--db", default=os.path.expanduser("~/.quant-trading-v2/trading.db"))
    ap.add_argument("--research-bin", default=os.environ.get("RESEARCH_BIN", "research"))
    ap.add_argument("--out", default="")
    args = ap.parse_args()
    if args.selftest:
        return run_selftest()
    if not (args.provider and args.model and args.version and args.authorized):
        print("LLM_GOV_UNAVAILABLE")
        return 2
    cmd = [
        args.research_bin, "--db", args.db, "llm-governance",
        "--provider", args.provider, "--model", args.model,
        "--model-version", args.version, "--authorized=true",
        "--corpus-id", args.corpus_id, "--source-hash", args.source_hash,
        "--source-snapshot-hash", args.source_snapshot_hash,
        "--prompt-hash", args.prompt_hash, "--parser-version", args.parser_version,
        "--lexicon-hash", args.lexicon_hash, "--deploy-day", args.deploy_day,
        "--executed-at", args.executed_at,
    ]
    if args.out:
        cmd += ["--out", args.out]
    try:
        proc = subprocess.run(cmd, capture_output=True, text=True, timeout=180)
    except FileNotFoundError:
        print("LLM_GOV_UNAVAILABLE")
        return 2
    if proc.returncode != 0:
        if "LLM_GOV_UNAVAILABLE" in (proc.stdout + proc.stderr):
            print("LLM_GOV_UNAVAILABLE")
            return 2
        sys.stderr.write(proc.stderr)
        return proc.returncode
    if args.out:
        rep = json.loads(Path(args.out).read_text(encoding="utf-8"))
        ok, why = validate_report_schema(rep)
        if not ok:
            print("REPORT_SCHEMA_BAD:" + why)
            return 1
    print(proc.stdout.strip())
    return 0


if __name__ == "__main__":
    sys.exit(main())
