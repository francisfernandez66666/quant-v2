#!/usr/bin/env bash
# §EVAL07-20261220 密钥轮换脚本（默认 dry-run；不打印/不落盘明文到日志）。
# 覆盖：gateway token、邀请码、LLM key、备份加密密钥（通过 --kind 标识；真实值只进 0600 目标文件）。
# 用法：
#   bash scripts/rotate_secret_gz.sh --kind gateway_token --target-file /etc/quant/gateway_token --dry-run
#   bash scripts/rotate_secret_gz.sh --kind llm_api_key --target-file /etc/quant/llm.key --execute --confirm
# 流程：备份旧值（0600, .bak-<ts>）→ 生成新值（>=32 字节随机 hex）→ 原子替换（0600）→ 校验长度/权限；
#       不调用外部服务、不删除旧备份，吊销旧值由调用方按手册在双写/灰度窗口后执行。
set -euo pipefail
KIND=""; TARGET=""; EXECUTE=0; CONFIRM=0; SELFTEST=0
while [ $# -gt 0 ]; do
  case "$1" in
    --kind) shift; KIND="${1:-}" ;;
    --target-file) shift; TARGET="${1:-}" ;;
    --execute) EXECUTE=1 ;;
    --confirm) CONFIRM=1 ;;
    --dry-run) EXECUTE=0 ;;
    --selftest) SELFTEST=1 ;;
    --help|-h) sed -n '2,12p' "$0"; exit 0 ;;
    *) echo "unknown arg: $1" >&2; exit 2 ;;
  esac
  shift
done
if [ "$SELFTEST" = "1" ]; then
  TD="$(mktemp -d)"; trap 'rm -rf "$TD"' EXIT
  printf 'old-secret-value\n' > "$TD/secret"
  chmod 600 "$TD/secret"
  OUT="$(bash "$0" --kind gateway_token --target-file "$TD/secret" --execute --confirm 2>&1)"
  printf '%s' "$OUT" | grep -q 'ROTATE_OK' || { echo "ROTATE_SELFTEST_FAIL no ROTATE_OK: $OUT"; exit 1; }
  NEW="$(cat "$TD/secret")"
  [ "$NEW" != "old-secret-value" ] || { echo "ROTATE_SELFTEST_FAIL value_unchanged"; exit 1; }
  [ "${#NEW}" -ge 64 ] || { echo "ROTATE_SELFTEST_FAIL value_too_short"; exit 1; }
  [ "$(stat -c %a "$TD/secret" 2>/dev/null || stat -f %Lp "$TD/secret")" = "600" ] || { echo "ROTATE_SELFTEST_FAIL perm"; exit 1; }
  case "$OUT" in *"$NEW"*) echo "ROTATE_SELFTEST_FAIL leaked_secret"; exit 1 ;; esac
  ls "$TD"/secret.bak-* >/dev/null 2>&1 || { echo "ROTATE_SELFTEST_FAIL missing_backup"; exit 1; }
  echo "ROTATE_SELFTEST_OK"
  exit 0
fi
case "$KIND" in
  gateway_token|invite_code|llm_api_key|backup_encryption_key) ;;
  *) echo "ROTATE_FAIL unknown_or_missing_kind=$KIND" >&2; exit 2 ;;
esac
gen_secret() {
  python3 - <<'PY'
import secrets
print(secrets.token_hex(32))
PY
}
if [ -z "$TARGET" ]; then
  echo "ROTATE_FAIL missing_target" >&2; exit 2
fi
if [ "$EXECUTE" = "1" ] && [ "$CONFIRM" != "1" ]; then
  echo "ROTATE_REFUSED --execute requires --confirm" >&2; exit 2
fi
TS="$(date -u +%Y%m%d-%H%M%S)"
echo "ROTATE_PLAN kind=$KIND target=$TARGET backup=${TARGET}.bak-${TS} mode=0600 execute=$EXECUTE"
if [ "$EXECUTE" != "1" ]; then
  echo "ROTATE_DRY_RUN=OK"
  exit 0
fi
mkdir -p "$(dirname "$TARGET")"
if [ -f "$TARGET" ]; then
  cp -p "$TARGET" "${TARGET}.bak-${TS}"
  chmod 600 "${TARGET}.bak-${TS}"
fi
TMP="$(mktemp "$(dirname "$TARGET")/.rotate.XXXXXX")"
trap 'rm -f "$TMP"' EXIT
umask 077
gen_secret > "$TMP"
chmod 600 "$TMP"
mv "$TMP" "$TARGET"
trap - EXIT
echo "ROTATE_OK kind=$KIND target=$TARGET backup=${TARGET}.bak-${TS} bytes=$(wc -c < "$TARGET" | tr -d ' ')"
