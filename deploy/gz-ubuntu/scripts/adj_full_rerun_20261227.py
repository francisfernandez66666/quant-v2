#!/usr/bin/env python3
"""§ADJ 全量重跑 + 自动审批驱动（2026-12-27，adj-rerun-20261227-9c240a7e）。

串行/低并发（2 worker）按当前完整动态 tag 重跑全部 factor 候选 B4，
逐条检查质量计数；随后做 applied 战法排摸、前后对比报表、dry-run 审阅、
开启自动审批开关并正式执行 auto-adjudicate，最后恢复夜间研究调度。
任何前置/质量门禁失败即中止，不开启自动审批、不恢复夜间任务。

§ADJ-RERUN-CORE 硬化（2026-12-27）：
  - 子进程 GOMEMLIMIT=2800MiB / GOGC=50，避免 strategy-survey 触 cgroup OOM；
  - 除需要解析 stdout 的 auto-adjudicate 之外全部流式落盘（OOM 后仍有日志）；
  - 阶段化原子写 STATUS.json + --resume-from=<stage> 断点续跑；
  - 异常/退出写 RESULT.json（systemd Result / MemoryPeak）供 notify_watch 诊断。
"""
import concurrent.futures
import json
import os
import sqlite3
import subprocess
import sys
import threading
import time
from datetime import datetime

DATA_DIR = "/var/lib/quant-trading-v2"
DB = os.path.join(DATA_DIR, "trading.db")
BATCH = "adj-rerun-20261227-9c240a7e"
REPORT_DIR = os.path.join(DATA_DIR, "reports", "adj-rerun-20261227")
LOG_DIR = "/var/log/adj-rerun"
BEFORE = os.path.join(DATA_DIR, "backups", "pre-adj-fix-20261226", "research_candidates_before.json")
AFTER = os.path.join(REPORT_DIR, "research_candidates_after.json")
STATUS = os.path.join(LOG_DIR, "STATUS.json")
RESULT = os.path.join(LOG_DIR, "RESULT.json")
RESEARCH = "/opt/quant/research"
START = "20230801"
WORKERS = 2

ENV = os.environ.copy()
ENV["QUANT_DATA_DIR"] = DATA_DIR
ENV["QUANT_RERUN_BATCH_ID"] = BATCH
ENV["GOMEMLIMIT"] = "2800MiB"
ENV["GOGC"] = "50"

STAGES = ("backtests", "strategy-survey", "export_after", "rerun-compare",
          "dry-run", "final", "restore")
RESUME_FROM = "backtests"

# 不维护硬编码列名：research_candidates 实际列随迁移演进（没有 name/updated_at），
# export_after 用 SELECT * 输出当前真实列，与 before 快照同为候选行数组供 rerun-compare 解析。


def log(msg):
    line = "[%s] %s" % (datetime.now().strftime("%Y-%m-%d %H:%M:%S"), msg)
    print(line, flush=True)
    with open(os.path.join(LOG_DIR, "driver.log"), "a") as f:
        f.write(line + "\n")


def atomic_json(path, obj):
    tmp = path + ".tmp-rerun"
    with open(tmp, "w") as f:
        json.dump(obj, f, ensure_ascii=False, indent=2)
        f.flush()
        os.fsync(f.fileno())
    os.replace(tmp, path)


def write_status(stage, status, **extra):
    try:
        with open(STATUS) as f:
            old = json.load(f)
    except Exception:
        old = {}
    steps = list(old.get("finished_steps") or [])
    if stage not in steps:
        steps.append(stage)
    obj = {
        "status": status,
        "stage": stage,
        "batch": BATCH,
        "finished_steps": steps,
        "updated_at": datetime.now().isoformat(),
    }
    obj.update(extra)
    atomic_json(STATUS, obj)
    return obj


def write_result(stage, note=""):
    try:
        r = subprocess.run(
            ["systemctl", "show", "-p", "Result", "-p", "MemoryPeak", "-p", "MemorySwapPeak",
             "quant-adj-rerun-20261227.service"],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, timeout=15)
        props = {}
        for line in r.stdout.splitlines():
            if "=" in line:
                k, v = line.split("=", 1)
                props[k] = v
    except Exception as e:
        props = {"error": repr(e)}
    atomic_json(RESULT, {
        "batch": BATCH,
        "stage": stage,
        "result": props.get("Result", ""),
        "memory_peak": props.get("MemoryPeak", ""),
        "memory_swap_peak": props.get("MemorySwapPeak", ""),
        "note": note,
        "updated_at": datetime.now().isoformat(),
    })


def ro_db():
    d = sqlite3.connect("file:%s?mode=ro" % DB, uri=True, timeout=30)
    d.row_factory = sqlite3.Row
    return d


def current_basis():
    d = ro_db()
    try:
        r = d.execute("select version, events_hash from data_versions where scope='ths_adj_factor'").fetchone()
        if not r:
            raise RuntimeError("data_versions 缺 ths_adj_factor")
        dv = r["version"]
        tag = "hfq-forward-fill-2:dv=%s:ev=%s" % (dv, r["events_hash"][:8])
        audit = d.execute("select run_id from ths_adj_audit_runs where source='formal' and scope='full' "
                          "and verdict='ok' and data_version=? order by finished_at desc, rowid desc limit 1",
                          (dv,)).fetchone()
        return dv, tag, (audit["run_id"] if audit else "")
    finally:
        d.close()


def run_cmd(name, args, log_path=None, capture=False):
    log("RUN %s: %s" % (name, " ".join(args)))
    if capture:
        p = subprocess.run(args, env=ENV, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        if log_path:
            with open(log_path, "w") as f:
                f.write(p.stdout)
                f.write("\n--- STDERR ---\n")
                f.write(p.stderr)
        if p.returncode != 0:
            log("FAIL %s exit=%d stderr_tail=%s" % (name, p.returncode, p.stderr[-1200:]))
        else:
            log("OK %s" % name)
        return p
    if not log_path:
        raise ValueError("streaming run_cmd requires log_path: " + name)
    with open(log_path, "w") as f:
        p = subprocess.run(args, env=ENV, stdout=f, stderr=subprocess.STDOUT, text=True)
    if p.returncode != 0:
        tail = ""
        try:
            with open(log_path, "r", errors="replace") as f:
                tail = f.read()[-1200:]
        except OSError:
            pass
        log("FAIL %s exit=%d stderr_tail=%s" % (name, p.returncode, tail))
    else:
        log("OK %s" % name)
    return p


def reason_counter_nonzero(reason, key):
    idx = reason.find(key)
    if idx < 0:
        return False
    rest = reason[idx + len(key):]
    i = 0
    while i < len(rest) and rest[i].isdigit():
        i += 1
    if i == 0:
        return False
    return int(rest[:i]) != 0


def proof_ok(cid, dv, tag, audit_id):
    d = ro_db()
    try:
        r = d.execute("select * from research_candidates where id=?", (cid,)).fetchone()
        if not r:
            return "candidate_missing"
        # 同一 data_version 可能有多条正式 full ok 审计（§5.17.1 允许）；
        # 候选 B4 证明绑定其中任一条同版本正式 ok 审计即有效，不要求等于最新一条。
        cand_audit = r["b4_audit_run_id"] or ""
        cand_audit_ok = False
        if cand_audit:
            cand_audit_ok = d.execute(
                "select 1 from ths_adj_audit_runs where run_id=? and source='formal' and scope='full' "
                "and verdict='ok' and data_version=?",
                (cand_audit, dv)).fetchone() is not None
        checks = [
            (r["adj_basis"] == tag, "adj_basis_mismatch"),
            (r["b4_data_version"] == dv, "data_version_mismatch"),
            (cand_audit_ok, "audit_run_id_invalid"),
            (r["b4_status"] == "ok", "b4_status_not_ok"),
            (r["b4_bad_adj_stocks"] == 0, "bad_adj_stocks_nonzero"),
            (r["b4_skipped_events_bad_adj"] == 0, "skipped_events_bad_adj_nonzero"),
            (r["rerun_batch_id"] == BATCH, "batch_mismatch"),
            (not reason_counter_nonzero(r["reason"] or "", "反推坏复权股="), "reason_bad_adj_nonzero"),
            (not reason_counter_nonzero(r["reason"] or "", "反推未验证行="), "reason_unverified_nonzero"),
        ]
        for ok, why in checks:
            if not ok:
                return why
        return ""
    finally:
        d.close()


def backtest_one(cid, dv, tag, audit_id):
    lp = os.path.join(LOG_DIR, "cand_%d.log" % cid)
    t0 = time.time()
    p = run_cmd("backtest #%d" % cid,
                [RESEARCH, "--db", DB, "backtest", "--start", START, "--id", str(cid), "--rerun-batch", BATCH],
                lp)
    if p.returncode != 0:
        return cid, "backtest_exit_%d" % p.returncode
    why = proof_ok(cid, dv, tag, audit_id)
    dt = int(time.time() - t0)
    log("PROOF #%d %s %ds" % (cid, ("ok" if not why else why), dt))
    return cid, why


def parse_json_stdout(text):
    s = text.strip()
    i = s.find("{")
    if i < 0:
        raise ValueError("no JSON object in stdout: " + s[:400])
    return json.loads(s[i:])


def dry_run_bad_skips(dry):
    """返回 dry-run 中非预期的 skipped 项。

    允许：正常跳过（skipped_no_metric/skipped_zero）、幂等跳过（idempotent）、
    人工锁定（manual_locked）、以及此前已 rejected 的候选（资格层按
    unexpected_status 保持原状态，不构成异常跳过）。其余 skipped_ineligible
    （如 adj_basis_mismatch/data_version_mismatch/audit 等）仍视为异常阻断。
    """
    allowed_skips = {"skipped_no_metric", "skipped_zero", "idempotent"}
    bad = []
    for it in dry.get("items", []):
        if it.get("action") != "skipped":
            continue
        if it.get("skip_reason") in allowed_skips:
            continue
        if it.get("reason") == "manual_locked":
            continue
        if (it.get("skip_reason") == "skipped_ineligible"
                and it.get("reason") == "unexpected_status"
                and it.get("old_status") == "rejected"):
            continue
        bad.append(it)
    return bad


def set_auto_switch(enabled):
    p = os.path.join(DATA_DIR, "config.json")
    with open(p) as f:
        d = json.load(f)
    d.setdefault("rules", {}).setdefault("research", {})["auto_adjudicate_enabled"] = bool(enabled)
    tmp = p + ".tmp-rerun"
    with open(tmp, "w") as f:
        json.dump(d, f, ensure_ascii=False, indent=2)
        f.flush()
        os.fsync(f.fileno())
    os.replace(tmp, p)
    log("CONFIG auto_adjudicate_enabled=%s" % enabled)


def export_after():
    d = ro_db()
    try:
        rows = [dict(r) for r in d.execute("SELECT * FROM research_candidates ORDER BY id")]
    finally:
        d.close()
    with open(AFTER, "w") as f:
        json.dump(rows, f, ensure_ascii=False, indent=2)
    log("EXPORT after snapshot=%d rows" % len(rows))


def parse_resume_from(argv):
    for a in argv:
        if a.startswith("--resume-from="):
            stage = a.split("=", 1)[1].strip()
            if stage not in STAGES:
                raise ValueError("unknown --resume-from stage: " + stage)
            return stage
    return "backtests"


def main():
    global RESUME_FROM
    RESUME_FROM = parse_resume_from(sys.argv[1:])
    os.makedirs(REPORT_DIR, exist_ok=True)
    os.makedirs(LOG_DIR, exist_ok=True)
    dv, tag, audit_id = current_basis()
    log("START batch=%s dv=%s tag=%s audit=%s resume_from=%s" % (BATCH, dv, tag, audit_id, RESUME_FROM))
    write_status("start", "in_progress", dv=dv, tag=tag, audit_run_id=audit_id, resume_from=RESUME_FROM)
    if not audit_id:
        log("ABORT: 缺少当前数据版本 formal full ok 审计")
        return 2

    d = ro_db()
    try:
        rows = d.execute("select id, kind, status from research_candidates order by id").fetchall()
    finally:
        d.close()
    cands = [r["id"] for r in rows if r["kind"] == "factor"]
    # 批次顺序：A(#213/#214) → B(#200-#212,#192-#199) → C(其余)
    ordered = [213, 214] + list(range(212, 199, -1)) + list(range(199, 191, -1))
    ordered += [c for c in sorted(cands, reverse=True) if c not in ordered]
    ordered = [c for c in ordered if c in cands]
    pending = [c for c in ordered if proof_ok(c, dv, tag, audit_id) != ""]
    log("CANDIDATES total=%d factor=%d already_fresh=%d pending=%d" %
        (len(rows), len(cands), len(cands) - len(pending), len(pending)))

    abort_reason = ""
    done = 0
    failed = []
    lock = threading.Lock()
    stop = threading.Event()

    def worker(cid):
        nonlocal done
        if stop.is_set():
            return cid, "aborted"
        c, why = backtest_one(cid, dv, tag, audit_id)
        with lock:
            done += 1
            if why:
                failed.append((c, why))
                stop.set()
            if done % 10 == 0 or why:
                log("PROGRESS %d/%d failed=%d" % (done, len(pending), len(failed)))
        return c, why

    if RESUME_FROM == "backtests":
        with concurrent.futures.ThreadPoolExecutor(max_workers=WORKERS) as ex:
            futs = [ex.submit(worker, c) for c in pending]
            for f in concurrent.futures.as_completed(futs):
                cid, why = f.result()
                if why and why != "aborted":
                    abort_reason = "候选 #%d 门禁失败: %s" % (cid, why)
        if abort_reason:
            log("ABORT: " + abort_reason)
            write_status("backtests", "failed", abort_reason=abort_reason)
            return 3
    else:
        if pending:
            abort_reason = "续跑前复核发现 %d 个候选未达 proof_ok，不能跳过 backtests" % len(pending)
            log("ABORT: " + abort_reason)
            write_status("backtests", "failed", abort_reason=abort_reason)
            return 3
        log("RESUME proof_ok 复核通过：%d/%d factor 全部同批次新鲜，跳过 backtests" % (len(cands), len(cands)))
    write_status("backtests", "in_progress", factor_candidates=len(cands), rerun_count=len(pending))

    if STAGES.index(RESUME_FROM) <= STAGES.index("strategy-survey"):
        # 批次 D：applied 因子/形态/战法排摸（只读）
        p = run_cmd("strategy-survey",
                    [RESEARCH, "--db", DB, "strategy-survey", "--start", START,
                     "--out", REPORT_DIR],
                    os.path.join(REPORT_DIR, "strategy_survey.log"))
        if p.returncode != 0:
            abort_reason = "strategy-survey 失败"
            log("ABORT: " + abort_reason)
            write_status("strategy-survey", "failed", abort_reason=abort_reason)
            return 4
        write_status("strategy-survey", "in_progress")

    if STAGES.index(RESUME_FROM) <= STAGES.index("export_after"):
        export_after()
        write_status("export_after", "in_progress")

    if STAGES.index(RESUME_FROM) <= STAGES.index("rerun-compare"):
        p = run_cmd("rerun-compare",
                    [RESEARCH, "--db", DB, "rerun-compare", "--before", BEFORE, "--after", AFTER,
                     "--out-dir", REPORT_DIR, "--format", "json,csv,md", "--batch", BATCH],
                    os.path.join(REPORT_DIR, "rerun_compare.log"))
        if p.returncode != 0:
            abort_reason = "rerun-compare 失败"
            log("ABORT: " + abort_reason)
            write_status("rerun-compare", "failed", abort_reason=abort_reason)
            return 5
        write_status("rerun-compare", "in_progress")

    dry = {}
    final = {}
    if STAGES.index(RESUME_FROM) <= STAGES.index("dry-run"):
        # 自动审批 dry-run 审阅（capture=True：需解析 stdout JSON）
        dry_path = os.path.join(REPORT_DIR, "auto_adjudicate_dryrun.json")
        p = run_cmd("auto-adjudicate --dry-run",
                    [RESEARCH, "--db", DB, "auto-adjudicate", "--batch", BATCH,
                     "--data-dir", DATA_DIR, "--dry-run", "--json"],
                    os.path.join(REPORT_DIR, "auto_adjudicate_dryrun.log"), capture=True)
        if p.returncode != 0:
            abort_reason = "auto-adjudicate dry-run 失败"
            log("ABORT: " + abort_reason)
            write_status("dry-run", "failed", abort_reason=abort_reason)
            return 6
        with open(dry_path, "w") as f:
            f.write(p.stdout)
        dry = parse_json_stdout(p.stdout)
        bad_skips = dry_run_bad_skips(dry)
        log("DRY-RUN approved=%d applied=%d rejected=%d skipped=%d errors=%d bad_skips=%d" %
            (dry.get("approved", 0), dry.get("applied", 0), dry.get("rejected", 0),
             dry.get("skipped", 0), dry.get("errors", 0), len(bad_skips)))
        if dry.get("errors", 0) > 0 or bad_skips:
            abort_reason = "dry-run 有 errors 或非预期 skip: %s" % (
                [(it.get("candidate_id"), it.get("skip_reason")) for it in bad_skips[:10]])
            log("ABORT: " + abort_reason)
            write_status("dry-run", "failed", abort_reason=abort_reason)
            return 7
        write_status("dry-run", "in_progress", dry_run={k: dry.get(k) for k in
                     ("approved", "applied", "rejected", "skipped", "errors")})

    if STAGES.index(RESUME_FROM) <= STAGES.index("final"):
        set_auto_switch(True)
        final_path = os.path.join(REPORT_DIR, "auto_adjudicate_final.json")
        p = run_cmd("auto-adjudicate FINAL",
                    [RESEARCH, "--db", DB, "auto-adjudicate", "--batch", BATCH,
                     "--data-dir", DATA_DIR, "--json"],
                    os.path.join(REPORT_DIR, "auto_adjudicate_final.log"), capture=True)
        if p.returncode != 0:
            abort_reason = "正式 auto-adjudicate 失败（开关已开，请人工检查）"
            log("ABORT: " + abort_reason)
            write_status("final", "failed", abort_reason=abort_reason)
            return 8
        with open(final_path, "w") as f:
            f.write(p.stdout)
        final = parse_json_stdout(p.stdout)
        log("FINAL approved=%d applied=%d rejected=%d skipped=%d errors=%d idempotent=%d" %
            (final.get("approved", 0), final.get("applied", 0), final.get("rejected", 0),
             final.get("skipped", 0), final.get("errors", 0), final.get("idempotent", 0)))
        write_status("final", "in_progress", final={k: final.get(k) for k in
                     ("approved", "applied", "rejected", "skipped", "errors", "idempotent")})

        # 旧断点清理 dry-run 留档（NoBaseline 时预期拒绝，不阻断）
        p = run_cmd("prune-stale-checkpoints dry-run",
                    [RESEARCH, "--db", DB, "prune-stale-checkpoints"],
                    os.path.join(REPORT_DIR, "prune_stale_checkpoints.log"))

    if STAGES.index(RESUME_FROM) <= STAGES.index("restore"):
        # 恢复夜间研究调度与复权审计 timer
        for args in [["systemctl", "start", "quant-research.service"],
                     ["systemctl", "enable", "--now", "quant-adj-audit.timer", "quant-adj-audit-full.timer"]]:
            r = subprocess.run(["sudo", "-n"] + args, env=ENV, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
            log("RESTORE %s exit=%d %s" % (" ".join(args), r.returncode, (r.stderr or r.stdout).strip()[-300:]))
        write_status("restore", "in_progress")

    write_status("completed", "completed", dv=dv, tag=tag, audit_run_id=audit_id,
                 factor_candidates=len(cands), rerun_count=len(pending),
                 dry_run={k: dry.get(k) for k in ("approved", "applied", "rejected", "skipped", "errors")},
                 final={k: final.get(k) for k in
                        ("approved", "applied", "rejected", "skipped", "errors", "idempotent")},
                 finished_at=datetime.now().isoformat())
    log("ALL_DONE")
    return 0


if __name__ == "__main__":
    rc = 9
    try:
        rc = main()
    except Exception as e:
        log("EXCEPTION: %r" % e)
    finally:
        try:
            write_result("completed" if rc == 0 else "aborted", "exit=%d" % rc)
        except Exception:
            pass
    sys.exit(rc)
