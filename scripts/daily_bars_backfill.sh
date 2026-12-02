#!/usr/bin/env bash
# daily_bars_backfill.sh — 交易日收盘后的日线静默补齐（§LOCAL-DAILY-VOL，2026-12-03）。
#
# 为什么需要这条腿：20 日均量已改成读本地 daily 表（盘中零外呼），本地表就必须每天补齐，
# 否则第二天所有票的"20 日均量"都少一根，量比会系统性偏大。
#
# 取数策略（owner 裁决：tushare 主 + baostock 备，15:50）：
#   1) tushare 全市场按日拉一次（主源，快）；
#   2) 数当日行数与上一交易日比：为 0 或明显缺口 → 缺口清单交给 baostock 补（备源，慢但稳）；
#   3) 两源都补不上 → 保留旧数据并告警，绝不删除既有行（删了会让均量直接断层）。
#
# 纪律：
#   - 与 moneyflow(15:35) / dailybasic(15:45) 共用 quant-dataload.lock，串行不抢库；
#   - 只 append/upsert 当日行，不做区间重跑（那是 --backfill 工单的事）；
#   - 退出码：当日最终行数为 0 才非 0，其余一律 0（"部分缺口"是告警不是失败）。
set -uo pipefail

DB="${DAILY_BARS_DB:-/var/lib/quant-trading-v2/trading.db}"
AUTH="${DAILY_BARS_AUTH:-/var/lib/quant-trading-v2/auth.json}"
BIN="${DAILY_BARS_BIN:-/opt/quant/dataload}"
LOCK="${DAILY_BARS_LOCK:-/var/lib/quant-trading-v2/quant-dataload.lock}"
DAY="${DAILY_BARS_DAY:-$(date +%Y%m%d)}"
# 缺口判定阈值（百分比）：当日行数低于上一交易日的 98% 即认为有缺口。
MIN_KEEP_PCT="${DAILY_BARS_MIN_PCT:-98}"

log() { echo "DAILY_BARS $*"; }

# tushare 的 daily 子命令**不吃 --auth-path**，必须显式 --token（--auth-path 只服务 dailybasic）。
# auth.json 的 configs 是 [{key,value,user_id}] 列表，不是字典——按 key 取第一个非空值。
tushare_token() {
    python3 - "$AUTH" <<'PY' 2>/dev/null
import json, sys
try:
    doc = json.load(open(sys.argv[1], encoding="utf-8"))
except Exception:
    sys.exit(0)
for row in doc.get("configs") or []:
    if isinstance(row, dict) and row.get("key") == "tushare_token" and row.get("value"):
        print(row["value"])
        break
PY
}

[ -x "$BIN" ] || { log "FATAL bin_not_executable path=$BIN"; exit 1; }
[ -f "$DB" ] || { log "FATAL db_missing path=$DB"; exit 1; }

# 统计某日行数（读不到按 0，由后续分支决定告警）
count_day() {
    sqlite3 -readonly "$DB" "SELECT COUNT(*) FROM daily WHERE trade_date='$1';" 2>/dev/null || echo 0
}

PREV_DAY=$(sqlite3 -readonly "$DB" "SELECT MAX(trade_date) FROM daily WHERE trade_date<'$DAY';" 2>/dev/null || echo "")
PREV_CNT=0
[ -n "$PREV_DAY" ] && PREV_CNT=$(count_day "$PREV_DAY")

# ── 1) 主源：tushare 按日拉一次 ────────────────────────────────────────────────
TUSHARE_RC=0
TOKEN="$(tushare_token)"
if [ -n "$TOKEN" ]; then
    "$BIN" --db "$DB" --auth-path "$AUTH" --token "$TOKEN" --provider tushare \
        --start "$DAY" --end "$DAY" daily >>/dev/null 2>&1 || TUSHARE_RC=$?
else
    TUSHARE_RC=2
fi
TODAY_CNT=$(count_day "$DAY")
log "tushare rc=$TUSHARE_RC rows=$TODAY_CNT prev_day=$PREV_DAY prev=$PREV_CNT"

# ── 2) 备源：缺口清单交给 baostock 补 ─────────────────────────────────────────
BAOSTOCK_RC=0
GAP=0
if [ "$TODAY_CNT" -eq 0 ]; then
    # 主源整天没落行：全市场走一遍备源（慢，但今天必须有一份）。
    log "fallback=full reason=zero_rows"
    "$BIN" --db "$DB" --auth-path "$AUTH" --provider baostock --start "$DAY" --end "$DAY" daily \
        >>/dev/null 2>&1 || BAOSTOCK_RC=$?
    GAP=1
elif [ "$PREV_CNT" -gt 0 ]; then
    NEED=$(( PREV_CNT * MIN_KEEP_PCT / 100 ))
    if [ "$TODAY_CNT" -lt "$NEED" ]; then
        GAPFILE=$(mktemp)
        # 缺口 = 上一交易日有行、今天没有行的票（停牌/退市的今天本来就没有行，会被备源自然跳过）。
        sqlite3 -readonly "$DB" \
            "SELECT p.ts_code FROM daily p
              WHERE p.trade_date='$PREV_DAY'
                AND NOT EXISTS (SELECT 1 FROM daily t
                                 WHERE t.ts_code=p.ts_code AND t.trade_date='$DAY');" \
            >"$GAPFILE" 2>/dev/null || true
        GAP=$(wc -l <"$GAPFILE" | tr -d ' ')
        log "fallback=gap reason=below_threshold rows=$TODAY_CNT need=$NEED gap=$GAP"
        if [ "$GAP" -gt 0 ]; then
            "$BIN" --db "$DB" --auth-path "$AUTH" --provider baostock \
                --codes "$GAPFILE" --start "$DAY" --end "$DAY" daily >>/dev/null 2>&1 || BAOSTOCK_RC=$?
        fi
        rm -f "$GAPFILE"
    fi
fi

FINAL_CNT=$(count_day "$DAY")
log "baostock rc=$BAOSTOCK_RC final_rows=$FINAL_CNT"
# 计数级漂移告警：补完之后仍低于上一交易日的 98%，说明两源都没补齐（值级比对另案）。
if [ "$PREV_CNT" -gt 0 ]; then
    NEED=$(( PREV_CNT * MIN_KEEP_PCT / 100 ))
    if [ "$FINAL_CNT" -lt "$NEED" ]; then
        log "DAILY_BARS_DIVERGE day=$DAY final=$FINAL_CNT prev=$PREV_CNT need=$NEED gap=$GAP"
    fi
fi

if [ "$FINAL_CNT" -eq 0 ]; then
    log "FAIL day=$DAY no_rows_after_both_sources tushare_rc=$TUSHARE_RC baostock_rc=$BAOSTOCK_RC"
    exit 1
fi
log "OK day=$DAY final=$FINAL_CNT"
