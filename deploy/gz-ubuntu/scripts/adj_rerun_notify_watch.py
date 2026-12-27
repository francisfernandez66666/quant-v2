#!/usr/bin/env python3
"""§ADJ 全量重跑通知守卫（复用现有运维链条）。

监听 /var/log/adj-rerun/driver.log 与 STATUS.json，在关键百分比进度（25/50/75/90%）、
失败/中止、全部完成时，走两条既有通道通知：
  1. 邮件 + webhook 中继：POST Alertmanager /api/v2/alerts（既有 SMTP 配置 → 575160894@qq.com，
     同时落 /var/log/quant/alerts.jsonl）；
  2. 站内信：按 data.MessageItem 结构追加到 /var/lib/quant-trading-v2/messages.json，
     再向 quant.service 的 MainPID 发 SIGUSR1 触发 MessageStore.Reload() 热加载，
     不重启 quant.service（§ADJ-RERUN-NOTIFY / §434）。

异常判据（§ADJ-RERUN-CORE / A.3）：阶段化 STATUS.json 存在不等于完成，
systemd DBus 连续超时时以 STATUS.json/driver.log 新鲜度 + RESULT.json/journalctl 兜底判 OOM/失败。
"""
import json
import os
import re
import signal
import subprocess
import sys
import time
import urllib.request
from datetime import datetime, timedelta, timezone

DRIVER_LOG = "/var/log/adj-rerun/driver.log"
STATUS = "/var/log/adj-rerun/STATUS.json"
RESULT = "/var/log/adj-rerun/RESULT.json"
STATE = "/var/log/adj-rerun/notify_state.json"
LOG = "/var/log/adj-rerun/notify_watch.log"
MSGS = "/var/lib/quant-trading-v2/messages.json"
AM_URL = "http://127.0.0.1:9093/api/v2/alerts"
SERVICE = "quant.service"
DRIVER_SERVICE = "quant-adj-rerun-20261227.service"
BATCH = "adj-rerun-20261227-9c240a7e"
MILESTONES = (25, 50, 75, 90)
POLL = 60
STALE_SEC = 30 * 60

WATCH_ERRORS = 0
_PENDING_INBOX = []


def log(msg):
    line = "[%s] %s" % (datetime.now().strftime("%Y-%m-%d %H:%M:%S"), msg)
    with open(LOG, "a") as f:
        f.write(line + "\n")


def load_state():
    try:
        with open(STATE) as f:
            return json.load(f)
    except Exception:
        return {"sent": []}


def save_state(st):
    tmp = STATE + ".tmp"
    with open(tmp, "w") as f:
        json.dump(st, f, ensure_ascii=False, indent=2)
    os.replace(tmp, STATE)


def alertmanager(event_code, severity, title, body):
    now = datetime.now(timezone.utc)
    payload = [{
        "labels": {
            "alertname": "QuantAdjRerun" + event_code,
            "severity": severity,
            "instance": "quant-gz",
            "batch": BATCH,
        },
        "annotations": {"summary": title, "description": body},
        "startsAt": now.strftime("%Y-%m-%dT%H:%M:%SZ"),
        "endsAt": (now + timedelta(seconds=180)).strftime("%Y-%m-%dT%H:%M:%SZ"),
    }]
    data = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    req = urllib.request.Request(AM_URL, data=data, method="POST",
                                 headers={"Content-Type": "application/json"})
    with urllib.request.urlopen(req, timeout=10) as resp:
        if resp.status != 200:
            raise RuntimeError("alertmanager status=%d" % resp.status)
    log("EMAIL+RELAY sent event=%s severity=%s title=%s" % (event_code, severity, title))


def ctl(*args, timeout=60):
    return subprocess.run(["sudo", "-n"] + list(args), stdout=subprocess.PIPE,
                          stderr=subprocess.PIPE, text=True, timeout=timeout)


def flush_inbox():
    """把本轮所有待注入站内信合并为一次写文件 + 一次 SIGUSR1，绝不重启 quant.service。"""
    global _PENDING_INBOX
    pending, _PENDING_INBOX = _PENDING_INBOX, []
    if not pending:
        return
    with open(MSGS) as f:
        d = json.load(f)
    msgs = d.setdefault("messages", [])
    existing = set(m.get("id") for m in msgs)
    added = []
    now_local = datetime.now().astimezone()
    for msg_id, title, body, level in pending:
        if msg_id in existing:
            log("INBOX already present: " + msg_id)
            continue
        existing.add(msg_id)
        msgs.append({
            "id": msg_id,
            "code": "",
            "name": "",
            "level": level,
            "action": "ops_notice",
            "strategy": "",
            "time": now_local.strftime("%H:%M:%S"),
            "title": title,
            "body": body,
            "direction": "",
            "generated_at": now_local.isoformat(),
            "scope": "",
        })
        added.append(msg_id)
    if not added:
        return
    st_old = os.stat(MSGS)
    tmp = MSGS + ".tmp-notify"
    with open(tmp, "w") as f:
        json.dump(d, f, ensure_ascii=False, indent=2)
    os.chmod(tmp, st_old.st_mode & 0o777)
    os.chown(tmp, st_old.st_uid, st_old.st_gid)
    os.replace(tmp, MSGS)
    r = ctl("systemctl", "show", "-p", "MainPID", "--value", SERVICE, timeout=15)
    pid = int((r.stdout.strip() or "0"))
    if pid <= 1:
        raise RuntimeError("quant MainPID 不可用: " + r.stdout.strip() + " " + r.stderr[-200:])
    os.kill(pid, signal.SIGUSR1)
    log("INBOX sent ids=%s sigusr1_pid=%d" % (",".join(added), pid))


def inject_inbox(msg_id, title, body, level="提示"):
    _PENDING_INBOX.append((msg_id, title, body, level))


def send(key, event_code, severity, title, body, level="提示"):
    alertmanager(event_code, severity, title, body)
    inject_inbox("ops@adj-rerun-20261227@" + key, title, body, level)
    st = load_state()
    if key not in st["sent"]:
        st["sent"].append(key)
        save_state(st)


def file_mtime(path):
    try:
        return datetime.fromtimestamp(os.path.getmtime(path))
    except OSError:
        return None


def parse_iso(text):
    try:
        return datetime.fromisoformat(text)
    except Exception:
        return None


def oom_evidence():
    """返回 (is_oom_failed, detail)：从 RESULT.json / journalctl 取 oom-kill 与内存峰值。"""
    detail = ""
    try:
        with open(RESULT) as f:
            r = json.load(f)
        detail = "result=%s memory_peak=%s" % (r.get("result", ""), r.get("memory_peak", ""))
        if "oom" in str(r.get("result", "")).lower():
            return True, detail
    except Exception:
        pass
    try:
        r = ctl("journalctl", "-u", DRIVER_SERVICE, "--since", "-6 hours", "--no-pager", timeout=15)
        text = r.stdout or ""
        if "oom-kill" in text or "Out of memory" in text:
            m = re.search(r"memory peak.*", text)
            return True, (detail + " journal=" + (m.group(0) if m else "oom-kill")).strip()
    except Exception:
        pass
    return False, detail


def abnormal_exit_fallback():
    """systemd DBus 连续异常时的失败兜底判据（避免误报/漏报）。"""
    now = datetime.now()
    st = {}
    try:
        with open(STATUS) as f:
            st = json.load(f)
    except Exception:
        pass
    status_missing = not st
    status_stale = bool(st) and str(st.get("status")) != "completed" and (
        parse_iso(str(st.get("updated_at", ""))) is None
        or (now - parse_iso(str(st.get("updated_at", "")))).total_seconds() > STALE_SEC)
    driver_mtime = file_mtime(DRIVER_LOG)
    driver_stale = driver_mtime is None or (now - driver_mtime).total_seconds() > STALE_SEC
    is_oom, detail = oom_evidence()
    return (status_missing or status_stale) and driver_stale and is_oom, detail


def main():
    global WATCH_ERRORS
    st = load_state()
    sent = set(st["sent"])
    try:
        with open(DRIVER_LOG, encoding="utf-8") as f:
            lines = f.read().splitlines()
    except OSError:
        lines = []

    # 关键百分比进度（站内信 + 邮件）
    pct_re = re.compile(r"PROGRESS (\d+)/(\d+) failed=(\d+)")
    for line in lines:
        m = pct_re.search(line)
        if not m:
            continue
        done, total, failed = int(m.group(1)), int(m.group(2)), int(m.group(3))
        if total <= 0:
            continue
        pct = done * 100 // total
        for ms in MILESTONES:
            key = "progress_%d" % ms
            if pct >= ms and key not in sent:
                title = "复权全量回测进度 %d%%" % ms
                body = ("批次 %s：已完成 %d/%d（%d%%），失败 %d；完成后将自动执行审批并推送结果。"
                        % (BATCH, done, total, pct, failed))
                send(key, "Progress%d" % ms, "warning", title, body)
                sent.add(key)

    # 失败 / 中止
    for line in lines:
        if ("ABORT:" in line or "EXCEPTION:" in line) and "failed" not in sent:
            title = "复权全量回测中止（需人工处理）"
            body = "批次 %s 触发门禁失败，自动审批未开启；详情见 /var/log/adj-rerun/driver.log：%s" % (
                BATCH, line.strip()[-300:])
            send("failed", "Failed", "critical", title, body, level="告警")
            sent.add("failed")
            break

    # 全部完成
    if os.path.exists(STATUS) and "done" not in sent:
        try:
            with open(STATUS) as f:
                s = json.load(f)
        except Exception:
            s = {}
        if s.get("status") == "completed":
            fin = s.get("final") or {}
            title = "复权全量回测与自动审批已完成"
            body = ("批次 %s；版本 %s；通过/应用 %d/%d，驳回 %d，跳过 %d，错误 %d。"
                    "报表与明细见 /var/lib/quant-trading-v2/reports/adj-rerun-20261227/。"
                    % (BATCH, s.get("dv", ""), fin.get("approved", 0), fin.get("applied", 0),
                       fin.get("rejected", 0), fin.get("skipped", 0), fin.get("errors", 0)))
            send("done", "Completed", "warning", title, body)
            sent.add("done")

    # 服务异常退出且无完成标记（阶段化 STATUS.json 下要判新鲜度，不能只判文件缺失）
    if "failed" not in sent and lines and "START batch=" in "\n".join(lines[:5]):
        try:
            r = subprocess.run(["systemctl", "is-active", DRIVER_SERVICE],
                               stdout=subprocess.PIPE, text=True, timeout=10)
            active = r.stdout.strip() == "active"
        except Exception:
            active = False
            WATCH_ERRORS += 1
        if not active:
            fallback, detail = abnormal_exit_fallback()
            st_now = {}
            try:
                with open(STATUS) as f:
                    st_now = json.load(f)
            except Exception:
                pass
            status_stale = (not st_now) or (
                str(st_now.get("status")) != "completed"
                and (parse_iso(str(st_now.get("updated_at", ""))) is None
                     or (datetime.now() - parse_iso(str(st_now.get("updated_at", "")))).total_seconds() > STALE_SEC))
            if (not os.path.exists(STATUS)) or (WATCH_ERRORS >= 3 and status_stale and fallback):
                _oom, edetail = oom_evidence()
                title = "复权全量回测服务异常退出"
                body = ("批次 %s 的驱动服务已停止且无有效完成标记，请检查 /var/log/adj-rerun/driver.log。"
                        " %s" % (BATCH, (detail or edetail)).strip())
                send("failed", "Failed", "critical", title, body, level="告警")
                sent.add("failed")

    flush_inbox()


if __name__ == "__main__":
    interval = int(sys.argv[1]) if len(sys.argv) > 1 else POLL
    while True:
        try:
            main()
            WATCH_ERRORS = 0
        except Exception as e:
            WATCH_ERRORS += 1
            log("WATCH_ERROR %r" % e)
        time.sleep(interval)
