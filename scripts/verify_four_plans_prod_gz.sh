#!/usr/bin/env bash
# verify_four_plans_prod_gz.sh — 四份 2026-12-28 方案的生产只读业务读数核验。
# 只读：不修改远端任何文件、不写库、不重启服务；输出 PROD_CHECK_OK / PROD_CHECK_GAPS=<...>。
set -uo pipefail
HOST="${1:-gz}"

PY=$(cat <<'PY'
import glob, json, os, sqlite3
out = []
def emit(k, v):
    out.append("PROD|%s|%s" % (k, v))

# 1) adj-rerun 硬化批次状态
try:
    st = json.load(open("/var/log/adj-rerun/STATUS.json", encoding="utf-8"))
    steps = st.get("finished_steps") or []
    emit("adj_status", "status=%s batch=%s updated_at=%s steps=%d" % (
        st.get("status"), st.get("batch"), st.get("updated_at"), len(steps)))
except Exception as e:
    emit("adj_status", "READ_ERR:" + repr(e))

# 2) box_daily_bars 覆盖（问题 3 主源 qmt / 备份 hithink）
dbs = sorted(set(glob.glob("/var/lib/quant-trading-v2/*.db") +
                 glob.glob("/var/lib/quant-trading-v2/accounts/*/*.db")))
emit("db_paths", ",".join(dbs))
for db in dbs:
    try:
        con = sqlite3.connect("file:%s?mode=ro" % db, uri=True, timeout=5)
        cur = con.cursor()
        cols = [r[1] for r in cur.execute("PRAGMA table_info(box_daily_bars)").fetchall()]
        emit("box_daily_bars", "db=%s has_table=%d" % (db, 1 if cols else 0))
        if cols:
            for src, n, codes, dmin, dmax in cur.execute(
                "SELECT source, COUNT(*), COUNT(DISTINCT ts_code), MIN(trade_date), MAX(trade_date) "
                "FROM box_daily_bars GROUP BY source ORDER BY source"):
                emit("box_daily_bars", "db=%s source=%s rows=%d codes=%d min=%s max=%s" % (db, src, n, codes, dmin, dmax))
        con.close()
    except Exception as e:
        emit("box_daily_bars", "db=%s READ_ERR:%s" % (db, repr(e)))

# 3) pregen 状态（问题 3 质量闸）
for p in ("/opt/quant/carrier_build/qmt_gateway/precalc_status.json",
          "/opt/quant/carrier_build/scripts/precalc_status.json",
          "/var/lib/quant-trading-v2/precalc_status.json"):
    if os.path.exists(p):
        try:
            d = json.load(open(p, encoding="utf-8"))
            emit("precalc_status", "path=%s day=%s ok=%s bar_ok=%s bake_only=%s coverage=%s reason=%s bar_qmt=%s bar_mixed=%s bar_hithink=%s fail_kinds=%s" % (
                p, d.get("day"), d.get("ok"), d.get("bar_ok"), d.get("bake_only"),
                d.get("coverage"), d.get("reason"), d.get("bar_qmt"), d.get("bar_mixed"),
                d.get("bar_hithink"), d.get("fail_kinds")))
        except Exception as e:
            emit("precalc_status", "path=%s READ_ERR:%s" % (p, repr(e)))
        break
else:
    emit("precalc_status", "NOT_FOUND")

# 4) 问题 1 归因回填待修复读数 + 文档 A 证据任务读数（只读）
for db in dbs:
    try:
        con = sqlite3.connect("file:%s?mode=ro" % db, uri=True, timeout=5)
        cur = con.cursor()
        tables = set(r[0] for r in cur.execute("SELECT name FROM sqlite_master WHERE type='table'").fetchall())
        if "fills" in tables:
            fcols = set(r[1] for r in cur.execute("PRAGMA table_info(fills)").fetchall())
            rcol = "remark" if "remark" in fcols else ("note" if "note" in fcols else None)
            bad_t = cur.execute("SELECT COUNT(*) FROM fills WHERE signal_id LIKE 'buy:%:做T%'").fetchone()[0]
            empty_sell = cur.execute("SELECT COUNT(*) FROM fills WHERE signal_id='' AND side='卖出'").fetchone()[0]
            ident = -1
            if rcol:
                ident = cur.execute(
                    "SELECT COUNT(*) FROM fills WHERE signal_id='' AND side='卖出' AND "
                    "(" + " OR ".join("%s LIKE '%%%s%%'" % (rcol, c)
                                      for c in ("RD", "SL", "TP", "TT", "TS", "XB", "TC", "TB", "XS")) + ")"
                ).fetchone()[0]
            emit("fills_attrib", "db=%s bad_t_buy=%d empty_sell=%d identifiable_sell=%d rcol=%s" % (
                db, bad_t, empty_sell, ident, rcol))
        if "research_tasks" in tables:
            rows = cur.execute(
                "SELECT id, ref_id, result_num, substr(result_text,1,140) FROM research_tasks "
                "WHERE result_text LIKE '%t_oos%' ORDER BY id DESC LIMIT 10").fetchall()
            emit("evidence_tasks", "db=%s count=%d" % (db, len(rows)))
            for r in rows:
                emit("evidence_task", "db=%s id=%s ref=%s result_num=%s text=%s" % (
                    db, r[0], r[1], r[2], r[3]))
        con.close()
    except Exception as e:
        emit("db_read", "db=%s READ_ERR:%s" % (db, repr(e)))

# 6) 共享层运行态键
for p in glob.glob("/opt/quant/carrier_build/**/carrier_shared.json", recursive=True)[:3]:
    try:
        d = json.load(open(p, encoding="utf-8"))
        params = d.get("params") or {}
        need = params.get("daily_bars_need") or {}
        emit("shared_daily_need", "path=%s day=%s items=%s basis=%s volume_unit=%s" % (
            p, need.get("day"), len(need.get("items") or []), need.get("basis"), need.get("volume_unit")))
    except Exception as e:
        emit("shared_daily_need", "path=%s READ_ERR:%s" % (p, repr(e)))

# 7) admin 载体策略产物（ACK 版本）中的关键符号与日线运行态
sp = "/opt/quant/friend-pkg/carrier/u_1785377969825355000/qmt_internal_strategy_v2505-20261229.py"
if os.path.exists(sp):
    s = open(sp, encoding="utf-8").read()
    toks = ("_daily_bars_pump", "_limit_down_guard", "_apply_sell_hit_refresh", "more=",
            "bid_vol", "daily_bars_upload_enabled", "daily_bars_need", "limit_down_shadow")
    emit("carrier_strategy_v2505", "size=%d " % len(s) + " ".join("%s=%d" % (t, s.count(t)) for t in toks))
    for line in s.splitlines():
        if "daily_bars_upload_enabled" in line and "PARAMS" not in line[:25]:
            emit("carrier_upload_line", line.strip()[:180])
            break
else:
    emit("carrier_strategy_v2505", "NOT_FOUND")

for line in out:
    print(line)
print("PROD_CHECK_DONE")
PY
)
B64=$(printf '%s' "$PY" | base64 | tr -d '\n')
ssh -o BatchMode=yes -o ConnectTimeout=10 "$HOST" "sudo -n python3 -c \"import base64;exec(base64.b64decode('$B64'))\""
