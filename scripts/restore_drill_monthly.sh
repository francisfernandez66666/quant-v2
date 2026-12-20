#!/usr/bin/env bash
# §B05-20261220 月度恢复演练包装器（只读/隔离目录，绝不指向生产 QUANT_DATA_DIR）。
# 用法：
#   bash scripts/restore_drill_monthly.sh --dry-run                 # 只打印将要执行的命令
#   bash scripts/restore_drill_monthly.sh --backup /var/backups/quant/20261201-153000
#   bash scripts/restore_drill_monthly.sh                           # 自动取最新备份目录
# 环境：DRILL_RECORD 默认 /var/backups/quant/drill-$(date +%Y%m%d).json
# 纪律：REQUIRE_SQLITE=1 / REQUIRE_NONEMPTY=1 固定打开；不在交易时段跑；不覆盖生产数据。
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BACKUP_ROOT="${BACKUP_ROOT:-/var/backups/quant}"
BACKUP_DIR=""
DRY_RUN=0
while [ $# -gt 0 ]; do
  case "$1" in
    --dry-run) DRY_RUN=1 ;;
    --backup) shift; BACKUP_DIR="${1:-}" ;;
    --help|-h) sed -n '2,12p' "$0"; exit 0 ;;
    *) echo "unknown arg: $1" >&2; exit 2 ;;
  esac
  shift
done
if [ -z "$BACKUP_DIR" ]; then
  BACKUP_DIR="$(find "$BACKUP_ROOT" -maxdepth 1 -mindepth 1 -type d -name '20*' -printf '%T@ %p\n' 2>/dev/null | sort -nr | head -1 | cut -d' ' -f2- || true)"
fi
[ -n "$BACKUP_DIR" ] && [ -d "$BACKUP_DIR" ] || { echo "RESTORE_DRILL_FAIL no backup dir (use --backup)" >&2; exit 1; }
DRILL_RECORD="${DRILL_RECORD:-$BACKUP_ROOT/drill-$(date +%Y%m%d).json}"
CMD=(env REQUIRE_SQLITE=1 REQUIRE_NONEMPTY=1 DRILL_RECORD="$DRILL_RECORD" bash "$ROOT/scripts/restore_drill.sh" "$BACKUP_DIR")
printf 'RESTORE_DRILL_PLAN backup=%s record=%s dry_run=%s\n' "$BACKUP_DIR" "$DRILL_RECORD" "$DRY_RUN"
printf '  %q' "${CMD[@]}"; printf '\n'
if [ "$DRY_RUN" = "1" ]; then
  echo "RESTORE_DRILL_DRY_RUN=OK"
  exit 0
fi
"${CMD[@]}"
echo "RESTORE_DRILL_RESULT=OK record=$DRILL_RECORD"
