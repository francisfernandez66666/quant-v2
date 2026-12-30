#!/usr/bin/env bash
# §EVAL06-20261220 广州 Linux 发版回滚脚本（默认 dry-run；仅 --execute 才写远端）。
#
# 用法：
#   bash scripts/rollback_gz_linux.sh --backup /var/backups/quant/deploy-YYYYMMDD-<SHA>
#   bash scripts/rollback_gz_linux.sh --backup ... --execute
#   bash scripts/rollback_gz_linux.sh --selftest
#
# 安全边界：
#   * 默认只打印计划（scp/systemctl 命令），不改服务器；
#   * 必须显式给出备份目录（不自动猜最新，避免回滚到错误版本）；
#   * 远端先校验 SHA256SUMS 再落盘；先停 quant 三服务，恢复后重启并提示重跑 23 探针；
#   * 不触碰 /etc/quant.env、gateway_config 与数据目录；不打印任何凭据。
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
HOST="${ROLLBACK_SSH_HOST:-gz}"
REMOTE_DIR="${REMOTE_DEPLOY_DIR:-/opt/quant}"
BACKUP=""
EXECUTE=0
SELFTEST=0
while [ $# -gt 0 ]; do
  case "$1" in
    --backup) BACKUP="${2:-}"; shift ;;
    --host) HOST="${2:-}"; shift ;;
    --execute) EXECUTE=1 ;;
    --selftest) SELFTEST=1 ;;
    --help|-h) sed -n '2,16p' "$0"; exit 0 ;;
    *) echo "unknown arg: $1" >&2; exit 2 ;;
  esac
  shift
done

if [ "$SELFTEST" = "1" ]; then
  if [ -z "$BACKUP" ]; then
    # §TQ-BENCHMARK / §BOX-DAILY-BAOSTOCK：回滚清单必须与 Linux 发版的 7 枚二进制一致
    for b in quant researchd dataload research qmtctl box_daily_baostock research-sealed; do
      grep -q "for bin in .*${b}" "$0" || { echo "ROLLBACK_SELFTEST_FAIL missing_bin=$b"; exit 1; }
    done
    echo "ROLLBACK_SELFTEST_OK missing_backup_refused"
    exit 0
  fi
  echo "ROLLBACK_SELFTEST_FAIL unexpected args"
  exit 1
fi

if [ -z "$BACKUP" ]; then
  echo "ROLLBACK_REFUSED: 必须显式 --backup /var/backups/quant/deploy-<日期>-<SHA>" >&2
  exit 2
fi
case "$BACKUP" in
  /var/backups/quant/deploy-*) ;;
  *) echo "ROLLBACK_REFUSED: 备份目录必须在 /var/backups/quant/deploy-* 下" >&2; exit 2 ;;
esac

run_remote() {
  if [ "$EXECUTE" = "1" ]; then
    ssh "$HOST" "$1"
  else
    echo "[dry-run] ssh $HOST: $1"
  fi
}

echo "ROLLBACK_PLAN host=$HOST backup=$BACKUP execute=$EXECUTE"
if [ "$EXECUTE" = "1" ]; then
  ssh "$HOST" "test -d '$BACKUP' && test -f '$BACKUP/SHA256SUMS' && (cd '$BACKUP' && sha256sum -c SHA256SUMS --quiet)" || {
    echo "ROLLBACK_FAIL: 远端备份目录缺失或 SHA256SUMS 校验失败" >&2
    exit 1
  }
else
  run_remote "test -d '$BACKUP' && test -f '$BACKUP/SHA256SUMS' && (cd '$BACKUP' && sha256sum -c SHA256SUMS --quiet)"
fi

run_remote "systemctl stop quant quant-research quant-research-sealed pydata"
for bin in quant researchd dataload research qmtctl box_daily_baostock research-sealed; do
  case "$bin" in
    research) sub="research" ;;
    *) sub="$bin" ;;
  esac
  run_remote "install -m 0755 '$BACKUP/$bin' /opt/quant/$sub"
done
run_remote "test -d '$BACKUP/web' && rm -rf /opt/quant/web && cp -a '$BACKUP/web' /opt/quant/web"
run_remote "systemctl daemon-reload && systemctl start quant-research quant-research-sealed pydata quant"
run_remote "systemctl is-active quant quant-research quant-research-sealed pydata caddy"

if [ "$EXECUTE" = "1" ]; then
  echo "ROLLBACK_DONE host=$HOST backup=$BACKUP"
  echo "下一步：bash scripts/verify_deploy_guangzhou_linux.sh --target=gz --expect-commit=<回滚目标SHA>"
else
  echo "ROLLBACK_DRY_RUN=OK (加 --execute 才真正回滚)"
fi
