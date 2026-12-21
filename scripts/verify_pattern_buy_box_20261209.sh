#!/usr/bin/env bash
# scripts/verify_pattern_buy_box_20261209.sh — 盒上「双凸 live / 龙回头生产关闭态」只读核验（2026-12-21 §1.5 重开 double_bump）。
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
    # 2026-12-21 owner 裁决重开 double_bump（白名单在册 + rule_arm=live）；
    # dragon_return 继续生产关闭（白名单外 + rule_arm=off）。
    printf '%s\n' "$SRC" | grep -qF -- "'double_bump': 'live'" \
      || bad reason=double_bump_not_live "双凸未烘到 live（查 rule_arm + 有没有跑 --refresh-source）"
    printf '%s\n' "$SRC" | grep -qF -- "'dragon_return': 'off'" \
      || bad reason=dragon_return_not_off "龙回头必须生产关闭（rule_arm=off）"
    printf '%s\n' "$SRC" | grep -qF -- "'double_bump': 'DB'" \
      || bad reason=double_bump_short_code_missing "signal_codes 里没有 DB（历史归因保留）"
    if ! printf '%s\n' "$SRC" | grep -E "^[[:space:]]*'enabled_strategies':" \
        | grep -qF -- "'double_bump'"; then
      bad reason=double_bump_missing_whitelist "双凸重开期不在 enabled_strategies 白名单里"
    fi
    if printf '%s\n' "$SRC" | grep -E "^[[:space:]]*'enabled_strategies':" \
        | grep -qF -- "'dragon_return'"; then
      bad reason=dragon_return_in_whitelist "龙回头生产关闭期仍在 enabled_strategies 白名单里"
    fi
    if printf '%s\n' "$SRC" | grep -qF -- "'double_bump': 'off'"; then
      bad reason=double_bump_still_off "双凸重开期不得为 off"
    fi
    if printf '%s\n' "$SRC" | grep -qF -- "'dragon_return': 'live'"; then
      bad reason=dragon_return_armed "龙回头生产关闭期不得为 live"
    fi
    ;;
esac

# ② 投递记录（判「盒上这份确实是当前版本且已被客户端接受」）。
# 2026-12-09 实跑修正：最后一条可能是同版本同 sha 的 `up_to_date` 空跑（acked=False），
# 不能拿它冒充「客户端没 ACK」；只有同版本同 sha 的上一笔真投递 ACK 才算接受。
# 2026-12-10 实跑修正：盘中自动轮询在 intraday_priority 未命中时是**设计性不投递**
# （reason=intraday_skip_no_priority，一次投递＝客户端一次有序重启）：盒上此刻跑的是
# 上一笔已 ACK 的版本，新版等 15:40 日常拉取。判据因此取「最近一笔真正被接受的投递」，
# 并强制它与盒上策略文件 STRATEGY_VERSION 逐字一致（state 与文件漂移必须当场红）。
RUN="$(bash "$ROOT/scripts/win_remote_exec.sh" exec \
  "if (Test-Path -LiteralPath '$STATE') { \$d = Get-Content -LiteralPath '$STATE' -Raw | ConvertFrom-Json; \$r = \$d.runs[-1]; Write-Output ('LAST_STATUS=' + \$r.status); Write-Output ('LAST_VERSION=' + \$r.version); Write-Output ('LAST_ACKED=' + \$r.acked); Write-Output ('LAST_REASON=' + \$r.reason); Write-Output ('LAST_AT=' + \$r.at); \$a = \$null; \$mode = 'none'; if (\$r.acked -eq \$true -and \$r.status -eq 'OK') { \$a = \$r; \$mode = 'self' } elseif (\$r.reason -eq 'up_to_date') { for (\$i = \$d.runs.Count - 2; \$i -ge 0; \$i--) { \$q = \$d.runs[\$i]; if (\$q.acked -eq \$true -and \$q.status -eq 'OK' -and \$q.version -eq \$r.version -and \$q.sha256 -eq \$r.sha256) { \$a = \$q; \$mode = 'up_to_date'; break } } } elseif (\$r.reason -eq 'intraday_skip_no_priority') { for (\$i = \$d.runs.Count - 1; \$i -ge 0; \$i--) { \$q = \$d.runs[\$i]; if (\$q.acked -eq \$true -and \$q.status -eq 'OK') { \$a = \$q; \$mode = 'intraday_deferred'; break } } }; Write-Output ('ACKED_MODE=' + \$mode); if (\$null -eq \$a) { Write-Output 'ACKED_STATUS=-' } else { Write-Output ('ACKED_STATUS=' + \$a.status); Write-Output ('ACKED_VERSION=' + \$a.version); Write-Output ('ACKED_AT=' + \$a.at) } } else { 'STATE_MISSING' }")" \
  || RUN='STATE_UNREACHABLE'
# Windows PowerShell 回的是 CRLF，`$r.version` 会带尾随 \r：不统一剥掉，
# 「state 已应用版本 == 盒上文件版本」会拿 \r 去比而假红（2026-12-10 实跑踩到）。
RUN="$(printf '%s' "$RUN" | tr -d '\r')"
case "$RUN" in
  STATE_UNREACHABLE) bad reason=carrier_state_unreachable "读不到 carrier_state.json" ;;
  STATE_MISSING) bad reason=carrier_state_missing "path=$STATE" ;;
  *)
    echo "$RUN" | sed 's/^/  /'
    printf '%s\n' "$RUN" | grep -qF -- 'LAST_STATUS=OK' || bad reason=last_run_not_ok "最后一次投递不是 OK"
    printf '%s\n' "$RUN" | grep -qF -- 'ACKED_STATUS=OK' \
      || bad reason=last_run_not_acked "找不到一笔已 ACK 的投递（同版本同 sha 或上一笔已应用版本）"
    LAST_V="$(printf '%s\n' "$RUN" | sed -n 's/^LAST_VERSION=//p' | tail -1)"
    ACK_V="$(printf '%s\n' "$RUN" | sed -n 's/^ACKED_VERSION=//p' | tail -1)"
    MODE="$(printf '%s\n' "$RUN" | sed -n 's/^ACKED_MODE=//p' | tail -1)"
    case "$MODE" in
      self|up_to_date)
        { test -n "$LAST_V" && test "$LAST_V" = "$ACK_V"; } \
          || bad reason=acked_version_mismatch "ACK 版本与最新投递不同（LAST=${LAST_V} ACKED=${ACK_V}）"
        ;;
      intraday_deferred)
        : # 新版待 15:40 日常拉取；真值交给下面「state 已应用版本 == 盒上文件版本」判
        ;;
      *) bad reason=acked_mode_unknown "ACKED_MODE=$MODE" ;;
    esac
    # state 说「已应用」的版本必须与盒上策略文件实际版本逐字一致（防两本账）。
    BOX_VER="$(printf '%s\n' "$SRC" | tr -d '\r' | sed -n 's/^STRATEGY_VERSION *= *"\([^"]*\)"$/\1/p' | head -1)"
    if [ -z "$BOX_VER" ]; then
      bad reason=box_strategy_version_unreadable "策略文件里没有 STRATEGY_VERSION 行"
    else
      { test -n "$ACK_V" && test "$ACK_V" = "$BOX_VER"; } \
        || bad reason=applied_version_mismatch "state 已应用=${ACK_V} 盒上文件=${BOX_VER}"
    fi
    ;;
esac

if [ "$FAILED" = "0" ]; then
  echo "PATTERN_BUY_BOX_RESULT=OK double_bump=live short=DB dragon_return=off"
  exit 0
fi
echo "PATTERN_BUY_BOX_RESULT=FAIL reason=$WHY"
exit 1
