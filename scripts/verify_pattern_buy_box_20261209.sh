#!/usr/bin/env bash
# scripts/verify_pattern_buy_box_20261209.sh — 盒上「双凸能不能下买单」只读核验（2026-12-09，§325/§7.5）。
#
# 只读：不重启客户端、不写盘、不下单。判读锚点 PATTERN_BUY_BOX_RESULT=OK|FAIL。
# 为什么只 grep 盒上策略文件：武装态 rule_arm 与短码 signal_codes 都烘进 PARAMS，
# 云端配置改了但没重烘时，盒上这一份才是「会不会真下单」的唯一真值。
#
# 用法（在能 ssh gz、且 gz 能 ssh 盒子的机器上）：
#   bash scripts/verify_pattern_buy_box_20261209.sh
#   BOX_STRATEGY_FILE='D:/某目录/新建策略文件.py' bash scripts/verify_pattern_buy_box_20261209.sh
set -u
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
STRATEGY="${BOX_STRATEGY_FILE:-D:/东莞证券QMT实盘交易端/python/新建策略文件.py}"
STATE="${BOX_CARRIER_STATE:-C:/qmt/quant-trading-v2/qmt_gateway/carrier_state.json}"

FAILED=0
WHY=""
bad() { echo "  FAIL $1 ${*:2}"; FAILED=1; WHY="${WHY}${WHY:+,}$1"; }

# ① 盒上策略文件正文（判武装态与短码）。读不到就只报这一个原因，不猜。
SRC="$(bash "$ROOT/scripts/win_remote_exec.sh" exec \
  "if (Test-Path -LiteralPath '$STRATEGY') { Get-Content -LiteralPath '$STRATEGY' -Raw -Encoding UTF8 } else { 'BOX_FILE_MISSING' }")" \
  || SRC='BOX_UNREACHABLE'
case "$SRC" in
  BOX_UNREACHABLE) bad reason=box_unreachable "win_remote_exec 失败，先跑 win_remote_exec.sh test" ;;
  BOX_FILE_MISSING) bad reason=strategy_file_missing "path=$STRATEGY" ;;
  *)
    printf '%s\n' "$SRC" | grep -qF -- "'double_bump': 'live'" \
      || bad reason=double_bump_not_live "产物没烘到新武装态（查 rule_arm + 有没有跑 --refresh-source）"
    printf '%s\n' "$SRC" | grep -qF -- "'double_bump': 'DB'" \
      || bad reason=double_bump_short_code_missing "signal_codes 里没有 DB"
    # 负锁（owner 边界 B）：本批只放行双凸，龙回头必须仍是 shadow。
    if printf '%s\n' "$SRC" | grep -qF -- "'dragon_return': 'live'"; then
      bad reason=dragon_return_armed "越界：owner 只放行双凸，龙回头保持 shadow"
    fi
    ;;
esac

# ② 最后一条投递记录（判「盒上这份确实是当前版本且已被客户端接受」）。
RUN="$(bash "$ROOT/scripts/win_remote_exec.sh" exec \
  "if (Test-Path -LiteralPath '$STATE') { \$d = Get-Content -LiteralPath '$STATE' -Raw | ConvertFrom-Json; \$r = \$d.runs[-1]; Write-Output ('LAST_STATUS=' + \$r.status); Write-Output ('LAST_VERSION=' + \$r.version); Write-Output ('LAST_ACKED=' + \$r.acked); Write-Output ('LAST_AT=' + \$r.at) } else { 'STATE_MISSING' }")" \
  || RUN='STATE_UNREACHABLE'
case "$RUN" in
  STATE_UNREACHABLE) bad reason=carrier_state_unreachable "读不到 carrier_state.json" ;;
  STATE_MISSING) bad reason=carrier_state_missing "path=$STATE" ;;
  *)
    echo "$RUN" | sed 's/^/  /'
    printf '%s\n' "$RUN" | grep -qF -- 'LAST_STATUS=OK' || bad reason=last_run_not_ok "最后一次投递不是 OK"
    printf '%s\n' "$RUN" | grep -qF -- 'LAST_ACKED=True' || bad reason=last_run_not_acked "客户端没有 ACK"
    ;;
esac

if [ "$FAILED" = "0" ]; then
  echo "PATTERN_BUY_BOX_RESULT=OK double_bump=live short=DB dragon_return=shadow"
  exit 0
fi
echo "PATTERN_BUY_BOX_RESULT=FAIL reason=$WHY"
exit 1
