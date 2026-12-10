#!/usr/bin/env bash
# scripts/verify_tpleg_box_20261209.sh — 盒上「卖腿整轮异常」只读核验（2026-12-09，§327/§7.5）。
#
# 只读：不重启客户端、不写盘。判读锚点 TPLEG_BOX_RESULT=OK|FAIL|PENDING。
#   OK      —— 本批版本已装载 + 该版本之后零 `round error swallowed` + `round_errors total=0`
#   PENDING —— 版本已装载、异常为 0，但小时读数 `round_errors total=` 还没到打印点
#   FAIL    —— 版本没装载 / 有异常 / 未支持读数丢了 / 未支持读数又把 n_shape 列回来了
# 用法（版本号必须显式点名，不许用「最新那版」代替）：
#   BOX_EXPECT_VERSION=v2315-20261209 bash scripts/verify_tpleg_box_20261209.sh
# §12 G7 修正：carrier_unsupported 必须是独立行，不能拼进 init 回执行。
set -u
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
: "${BOX_EXPECT_VERSION:?必须显式传本次发版版本（BOX_EXPECT_VERSION=v2315-20261209）}"
LOG_DIR="${BOX_LOG_DIR:-D:/东莞证券QMT实盘交易端/userdata/log}"
DAY="${BOX_LOG_DAY:-$(TZ=Asia/Shanghai date +%Y%m%d)}"
LOG="$LOG_DIR/XtClient_FormulaOutput_$DAY.log"

FAILED=0
PENDING=0
WHY=""
bad() { echo "  FAIL $1 ${*:2}"; FAILED=1; WHY="${WHY}${WHY:+,}$1"; }

OUT="$(bash "$ROOT/scripts/win_remote_exec.sh" exec "
\$log = '$LOG'; \$ver = '$BOX_EXPECT_VERSION'
if (-not (Test-Path -LiteralPath \$log)) { Write-Output 'LOG_MISSING'; exit 0 }
\$lines = @(Get-Content -LiteralPath \$log)
\$idx = -1
for (\$i = \$lines.Count - 1; \$i -ge 0; \$i--) { if (\$lines[\$i] -like ('*init version=' + \$ver + '*')) { \$idx = \$i; break } }
if (\$idx -lt 0) {
  Write-Output 'INIT_FOUND=0'
  @(\$lines | Select-String -SimpleMatch 'init version=') | Select-Object -Last 1 | ForEach-Object { Write-Output ('LAST_INIT=' + \$_.Line) }
  exit 0
}
Write-Output 'INIT_FOUND=1'
\$tail = @(\$lines[\$idx..(\$lines.Count - 1)])
\$sw = @(\$tail | Select-String -SimpleMatch 'round error swallowed')
Write-Output ('SWALLOWED=' + \$sw.Count)
if (\$sw.Count -gt 0) { Write-Output ('SWALLOWED_LAST=' + \$sw[-1].Line) }
\$re = @(\$tail | Select-String -SimpleMatch 'round_errors total=')
if (\$re.Count -gt 0) { Write-Output ('ROUND_ERRORS=' + \$re[-1].Line) } else { Write-Output 'ROUND_ERRORS=-' }
\$un = @(\$tail | Select-String -SimpleMatch 'carrier_unsupported=')
# G7 实跑修正：载体 _log 会给行加 '[local_strategy]' 前缀，判据不能钉行首；
# 但必须是独立行，绝不能拼进 'init version=' 回执行。
# 2026-12-10 实跑修正：这两行在双引号里，原文用反引号会被 *本地* bash 当命令替换执行
# （实测真跑了 [local_strategy] 与 init），改用单引号——注释只解释，不许变成可执行面。
\$mixed = @(\$un | Where-Object { \$_.Line.Contains('carrier_unsupported=') -and \$_.Line.Contains('init version=') })
# §CLOUD-BOX-UNIFY ITEM-10（2026-12-10）：n_shape 已有载体执行腿，未支持集合已空，
# 读数行实际打 `carrier_unsupported=`（空值）。判据从「点名 n_shape」改成「独立行存在」，
# 「又把 n_shape 列回来」由下面 bash 段的反向锁判红。
\$standalone = @(\$un | Where-Object { -not \$_.Line.Contains('init version=') })
if (\$standalone.Count -gt 0 -and \$mixed.Count -eq 0) { Write-Output 'UNSUPPORTED=standalone' }
elseif (\$un.Count -gt 0) { Write-Output ('UNSUPPORTED=' + \$un[-1].Line) }
else { Write-Output 'UNSUPPORTED=-' }
")" || OUT='BOX_UNREACHABLE'

case "$OUT" in
  BOX_UNREACHABLE) bad reason=box_unreachable "win_remote_exec 失败" ;;
  LOG_MISSING) bad reason=log_missing "path=${LOG}（BOX_LOG_DAY / BOX_LOG_DIR 可覆盖）" ;;
  *)
    echo "$OUT" | sed 's/^/  /'
    printf '%s\n' "$OUT" | grep -qF -- 'INIT_FOUND=1' \
      || bad reason=version_not_loaded "盒上还没装载 ${BOX_EXPECT_VERSION}（看 LAST_INIT）"
    printf '%s\n' "$OUT" | grep -qF -- 'SWALLOWED=0' \
      || bad reason=round_error_swallowed "该版本之后仍有整轮异常（看 SWALLOWED_LAST）"
    # G7：carrier_unsupported 必须是独立行（UNSUPPORTED 行不含 init version）。
    if printf '%s\n' "$OUT" | grep -qF -- 'UNSUPPORTED=standalone'; then
      :
    else
      bad reason=unsupported_readout_missing "init 读数里没有独立的 carrier_unsupported 行"
    fi
    # 反向锁（ITEM-10）：n_shape 已有执行腿，读数里若又列出它，说明有人把它打回未支持。
    if printf '%s\n' "$OUT" | grep -qF -- 'carrier_unsupported=n_shape'; then
      bad reason=unsupported_still_lists_nshape "未支持读数又把 n_shape 列回来了（ITEM-10 已接线）"
    fi
    if printf '%s\n' "$OUT" | grep -qF -- 'ROUND_ERRORS=-'; then
      PENDING=1
    elif printf '%s\n' "$OUT" | grep -qF -- 'round_errors total=0'; then
      :
    else
      bad reason=round_errors_nonzero "小时读数不是 0（看 ROUND_ERRORS）"
    fi
    ;;
esac

if [ "$FAILED" != "0" ]; then echo "TPLEG_BOX_RESULT=FAIL reason=$WHY"; exit 1; fi
if [ "$PENDING" != "0" ]; then
  echo "TPLEG_BOX_RESULT=PENDING reason=round_errors_not_yet_printed（日级判据仍是 SWALLOWED=0；满一小时再跑一次）"
  exit 2
fi
echo "TPLEG_BOX_RESULT=OK version=$BOX_EXPECT_VERSION swallowed=0 round_errors=0 unsupported=standalone_empty"
exit 0
