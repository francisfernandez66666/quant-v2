#!/bin/bash
# backup_offsite_win.sh - Guangzhou daily archive -> admin Windows offsite copy.
#
# Default OFF: when OFFSITE_SSH_HOST is empty this script prints
#   OFFSITE_RESULT=skipped reason=not_configured
# and exits 0 without touching network, state or metrics. Local backup_daily.sh
# behavior is unchanged unless the caller explicitly invokes this leg.
#
# Safety rules (see docs/REMAINING_SPLIT_HANDOFF_20261221.md section 11):
#   - dedicated key + known_hosts under /etc/quant (0600 root:root), BatchMode,
#     StrictHostKeyChecking=yes; never password auth, never no host key check;
#   - upload first to incoming/*.part, verify Windows SHA256 + byte size, then
#     atomically move to latest and rotate previous latest to prev;
#   - old latest/prev stay intact on any failure; incoming .part cleaned up;
#   - no secrets, credentials or file contents are printed;
#   - metrics via textfile collector; state preserves last success across
#     failed runs.
#
# Pure ASCII to stay portable across shell tooling.
set -uo pipefail

OUT="${BACKUP_OUT_DIR:-/var/backups/quant}"
SSH_HOST="${OFFSITE_SSH_HOST:-}"
WIN_ROOT="${OFFSITE_WIN_ROOT:-D:/backups/quant}"
KEY_FILE="${OFFSITE_SSH_KEY:-/etc/quant/win_backup_key}"
KNOWN_HOSTS="${OFFSITE_KNOWN_HOSTS:-/etc/quant/known_hosts_win_backup}"
PROM_FILE="${OFFSITE_PROM_FILE:-/var/lib/node_exporter/textfile_collector/quant_backup_offsite.prom}"
STATE_FILE="${OFFSITE_STATE_FILE:-/var/backups/quant/quant_backup_offsite.state}"
ARCHIVE="${OFFSITE_ARCHIVE:-}"
CHECK_MEMBERS="${OFFSITE_VERIFY_ARCHIVE:-1}"
MODE="${1:-run}"

log() {
  printf 'OFFSITE|%s|%s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*"
}

now_epoch() {
  date -u +%s
}

iso_now() {
  date -u +%Y-%m-%dT%H:%M:%SZ
}

read_state() {
  LAST_SUCCESS=0
  LAST_BYTES=0
  if [ -r "$STATE_FILE" ]; then
    # shellcheck disable=SC1090
    . "$STATE_FILE" 2>/dev/null || true
  fi
  case "${LAST_SUCCESS:-0}" in ''|*[!0-9]*) LAST_SUCCESS=0 ;; esac
  case "${LAST_BYTES:-0}" in ''|*[!0-9]*) LAST_BYTES=0 ;; esac
}

write_state() {
  local success="$1" bytes="$2" rc="$3"
  local tmp
  tmp="$(mktemp "${STATE_FILE}.tmp.XXXXXX" 2>/dev/null || true)"
  [ -n "$tmp" ] || return 0
  {
    printf 'LAST_SUCCESS=%s\n' "$success"
    printf 'LAST_BYTES=%s\n' "$bytes"
    printf 'LAST_EXIT_CODE=%s\n' "$rc"
    printf 'LAST_ATTEMPT_TS=%s\n' "$(iso_now)"
  } > "$tmp" 2>/dev/null || true
  chmod 0600 "$tmp" 2>/dev/null || true
  mv -f "$tmp" "$STATE_FILE" 2>/dev/null || rm -f "$tmp" 2>/dev/null || true
}

write_metrics() {
  local success="$1" bytes="$2" rc="$3"
  local dir tmp
  dir="$(dirname "$PROM_FILE")"
  mkdir -p "$dir" 2>/dev/null || return 0
  tmp="$(mktemp "${PROM_FILE}.tmp.XXXXXX" 2>/dev/null || true)"
  [ -n "$tmp" ] || return 0
  {
    printf '# HELP quant_backup_offsite_last_success_timestamp_seconds Unix time of the last verified offsite upload.\n'
    printf '# TYPE quant_backup_offsite_last_success_timestamp_seconds gauge\n'
    printf 'quant_backup_offsite_last_success_timestamp_seconds %s\n' "$success"
    printf '# HELP quant_backup_offsite_last_exit_code Last offsite upload exit code (0=ok 1=failed).\n'
    printf '# TYPE quant_backup_offsite_last_exit_code gauge\n'
    printf 'quant_backup_offsite_last_exit_code %s\n' "$rc"
    printf '# HELP quant_backup_offsite_bytes Bytes of the last successfully uploaded archive.\n'
    printf '# TYPE quant_backup_offsite_bytes gauge\n'
    printf 'quant_backup_offsite_bytes %s\n' "$bytes"
  } > "$tmp" 2>/dev/null || { rm -f "$tmp"; return 0; }
  chmod 0644 "$tmp" 2>/dev/null || true
  mv -f "$tmp" "$PROM_FILE" 2>/dev/null || rm -f "$tmp" 2>/dev/null || true
}

fail_result() {
  local reason="$1"
  local rc="${2:-1}"
  read_state
  write_state "$LAST_SUCCESS" "$LAST_BYTES" "$rc"
  write_metrics "$LAST_SUCCESS" "$LAST_BYTES" "$rc"
  log "result=fail reason=$reason"
  printf 'OFFSITE_RESULT=FAIL reason=%s\n' "$reason"
  exit "$rc"
}

ok_result() {
  local bytes="$1" success_ts="$2"
  write_state "$success_ts" "$bytes" 0
  write_metrics "$success_ts" "$bytes" 0
  printf 'OFFSITE_RESULT=synced bytes=%s ts=%s\n' "$bytes" "$success_ts"
}

# Offline self-test: verifies default-off behavior, prerequisite refusal and
# state/metrics helpers without network access or production paths.
selftest() {
  local tmp rc=0
  tmp="$(mktemp -d "${TMPDIR:-/tmp}/offsite_win_selftest.XXXXXX")" || return 1
  # 1) not configured: must print skipped and exit 0, no metrics written.
  OUT="$tmp/out" PROM_FILE="$tmp/textfile/offsite.prom" STATE_FILE="$tmp/out/state" \
    OFFSITE_SSH_HOST="" bash "$0" run > "$tmp/skip.out" 2>&1 || rc=1
  grep -q 'OFFSITE_RESULT=skipped reason=not_configured' "$tmp/skip.out" || rc=1
  [ ! -e "$tmp/textfile/offsite.prom" ] || rc=1
  # 2) configured without key/known_hosts: must fail closed without printing secrets.
  mkdir -p "$tmp/out"
  printf 'SNAPSHOT_OK' > "$tmp/out/SNAPSHOT_OK"
  printf '{}' > "$tmp/out/MANIFEST.json"
  printf 'fake-archive' > "$tmp/out/quant-20261221-000000.tar.gz"
  OUT="$tmp/out" PROM_FILE="$tmp/textfile/offsite.prom" STATE_FILE="$tmp/out/state" \
    OFFSITE_SSH_HOST="57516@10.77.0.2" OFFSITE_SSH_KEY="$tmp/no-key" \
    OFFSITE_KNOWN_HOSTS="$tmp/no-known" OFFSITE_ARCHIVE="$tmp/out/quant-20261221-000000.tar.gz" \
    OFFSITE_VERIFY_ARCHIVE=0 bash "$0" run > "$tmp/nokey.out" 2>&1 && rc=1
  grep -q 'OFFSITE_RESULT=FAIL reason=missing_ssh_prereq' "$tmp/nokey.out" || rc=1
  # 3) helpers preserve last success on failure and update on success.
  PROM_FILE="$tmp/textfile/offsite.prom"
  STATE_FILE="$tmp/out/state"
  mkdir -p "$tmp/textfile"
  write_state 1700000000 12345 0
  write_metrics 1700000000 12345 0
  grep -q 'quant_backup_offsite_last_success_timestamp_seconds 1700000000' "$PROM_FILE" || rc=1
  grep -q 'quant_backup_offsite_last_exit_code 0' "$PROM_FILE" || rc=1
  # simulate failure before success: read_state must keep 1700000000
  read_state
  write_state "$LAST_SUCCESS" "$LAST_BYTES" 1
  write_metrics "$LAST_SUCCESS" "$LAST_BYTES" 1
  grep -q 'quant_backup_offsite_last_success_timestamp_seconds 1700000000' "$PROM_FILE" || rc=1
  grep -q 'quant_backup_offsite_last_exit_code 1' "$PROM_FILE" || rc=1
  rm -rf "$tmp"
  if [ "$rc" = 0 ]; then
    echo "OFFSITE_WIN_SELFTEST_OK"
    return 0
  fi
  echo "OFFSITE_WIN_SELFTEST_FAIL"
  return 1
}

if [ "$MODE" = "--selftest" ]; then
  selftest
  exit $?
fi

read_state

if [ -z "$SSH_HOST" ]; then
  printf 'OFFSITE_RESULT=skipped reason=not_configured\n'
  exit 0
fi

# --- prerequisites -----------------------------------------------------------
command -v ssh >/dev/null 2>&1 || fail_result "missing_ssh_cmd"
command -v scp >/dev/null 2>&1 || fail_result "missing_scp_cmd"
command -v python3 >/dev/null 2>&1 || fail_result "missing_python3"
[ -f "$KEY_FILE" ] || fail_result "missing_ssh_prereq"
[ -f "$KNOWN_HOSTS" ] || fail_result "missing_ssh_prereq"
# refuse world-readable private key
kperm="$(stat -c %a "$KEY_FILE" 2>/dev/null || echo "")"
[ "$kperm" = "600" ] || [ "$kperm" = "400" ] || fail_result "bad_key_perms"
# guard against accidental insecure host key policy
case "$KNOWN_HOSTS" in
  '') fail_result "missing_ssh_prereq" ;;
esac
command -v sha256sum >/dev/null 2>&1 || fail_result "missing_sha256sum"

if [ -z "$ARCHIVE" ]; then
  ARCHIVE="$(ls -1t "$OUT"/quant-*.tar.gz 2>/dev/null | head -n 1 || true)"
fi
[ -n "$ARCHIVE" ] && [ -f "$ARCHIVE" ] || fail_result "archive_missing"
[ -f "$OUT/SNAPSHOT_OK" ] || fail_result "snapshot_ok_missing"
[ -f "$OUT/MANIFEST.json" ] || fail_result "manifest_missing"

# SNAPSHOT_OK must report ok=true and the manifest must be non-empty JSON.
python3 - "$OUT/SNAPSHOT_OK" "$OUT/MANIFEST.json" <<'PY'
import json, sys
try:
    ok = json.load(open(sys.argv[1], encoding="utf-8"))
    if ok.get("ok") is not True:
        raise SystemExit("snapshot_not_ok")
    m = json.load(open(sys.argv[2], encoding="utf-8"))
    if not isinstance(m, dict) or not m.get("files"):
        raise SystemExit("manifest_invalid")
except SystemExit:
    raise
except Exception as e:
    raise SystemExit("precheck_parse_failed:" + type(e).__name__)
PY
[ $? -eq 0 ] || fail_result "precheck_failed"

if [ "$CHECK_MEMBERS" != "0" ]; then
  # Lightweight member check: required members must be present.
  if ! tar -tzf "$ARCHIVE" 2>/dev/null | awk '
      $0=="snapshot/trading.db"{a=1} $0=="snapshot/live.db"{b=1}
      $0=="SNAPSHOT_OK"{c=1} $0=="MANIFEST.json"{d=1}
      END{exit !(a&&b&&c&&d)}'; then
    fail_result "archive_missing_members"
  fi
fi

NAME="$(basename "$ARCHIVE")"
BYTES="$(stat -c %s "$ARCHIVE" 2>/dev/null || echo 0)"
[ "$BYTES" -gt 0 ] 2>/dev/null || fail_result "archive_empty"
SHA256="$(sha256sum "$ARCHIVE" | awk '{print $1}')"
case "$SHA256" in
  *[!0-9a-f]*|'') fail_result "sha256_failed" ;;
esac
case "$NAME" in
  *[!A-Za-z0-9._-]*|'') fail_result "invalid_archive_name" ;;
esac

SSH_OPTS=(-i "$KEY_FILE" -o BatchMode=yes -o UserKnownHostsFile="$KNOWN_HOSTS"
          -o StrictHostKeyChecking=yes -o ConnectTimeout=20 -o ServerAliveInterval=15)
SCP_OPTS=("${SSH_OPTS[@]}")

WIN_ROOT_TRIM="${WIN_ROOT%/}"
INC="${WIN_ROOT_TRIM}/incoming"
LATEST="${WIN_ROOT_TRIM}/latest"
PREV="${WIN_ROOT_TRIM}/prev"

# PowerShell snippets are encoded UTF-16LE base64 to avoid shell quoting drift.
ps_encode() {
  python3 -c 'import base64,sys; print(base64.b64encode(sys.argv[1].encode("utf-16le")).decode())' "$1"
}

run_ps() {
  local script="$1"
  local enc
  enc="$(ps_encode "$script")" || return 1
  ssh "${SSH_OPTS[@]}" "$SSH_HOST" "powershell -NoProfile -NonInteractive -EncodedCommand $enc"
}

TMP="$(mktemp -d "${TMPDIR:-/tmp}/offsite-win.XXXXXX")" || fail_result "mktemp_failed"
cleanup_local() { rm -rf "$TMP" 2>/dev/null || true; }
trap cleanup_local EXIT

OFFSITE_OK_FILE="$TMP/OFFSITE_OK.json"
python3 - "$OFFSITE_OK_FILE" "$NAME" "$BYTES" "$SHA256" <<'PY'
import json, sys, time
json.dump({"ts": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
           "name": sys.argv[2], "bytes": int(sys.argv[3]), "sha256": sys.argv[4]},
          open(sys.argv[1], "w", encoding="utf-8"), sort_keys=True)
PY

cleanup_remote() {
  local ps
  ps="\$ErrorActionPreference='SilentlyContinue'; foreach(\$p in @('$INC/$NAME.part','$INC/SNAPSHOT_OK.part','$INC/MANIFEST.json.part','$INC/OFFSITE_OK.json.part')){ if(Test-Path -LiteralPath \$p){ Remove-Item -LiteralPath \$p -Force } }"
  run_ps "$ps" >/dev/null 2>&1 || true
}

# Ensure target directories exist.
PS_PREP="\$ErrorActionPreference='Stop'; New-Item -ItemType Directory -Force -Path @('$INC','$LATEST','$PREV') | Out-Null; Write-Output 'OFFSITE_PREP_OK'"
if ! run_ps "$PS_PREP" | grep -q 'OFFSITE_PREP_OK'; then
  fail_result "remote_prepare_failed"
fi

# Upload archive + metadata to incoming/*.part.
if ! scp "${SCP_OPTS[@]}" "$ARCHIVE" "$SSH_HOST:$INC/$NAME.part" >/dev/null 2>&1; then
  cleanup_remote
  fail_result "scp_archive_failed"
fi
if ! scp "${SCP_OPTS[@]}" "$OUT/SNAPSHOT_OK" "$SSH_HOST:$INC/SNAPSHOT_OK.part" >/dev/null 2>&1; then
  cleanup_remote
  fail_result "scp_snapshot_failed"
fi
if ! scp "${SCP_OPTS[@]}" "$OUT/MANIFEST.json" "$SSH_HOST:$INC/MANIFEST.json.part" >/dev/null 2>&1; then
  cleanup_remote
  fail_result "scp_manifest_failed"
fi
if ! scp "${SCP_OPTS[@]}" "$OFFSITE_OK_FILE" "$SSH_HOST:$INC/OFFSITE_OK.json.part" >/dev/null 2>&1; then
  cleanup_remote
  fail_result "scp_okfile_failed"
fi

# Remote verify + atomic rotate. Old latest is moved to prev only after the
# uploaded archive hash/length and all metadata parts verify. Old prev is
# moved aside into a stage dir first and restored on any commit failure, so
# both latest and prev stay intact unless the whole commit succeeds.
PS_COMMIT="\$ErrorActionPreference='Stop'; \
\$part='$INC/$NAME.part'; \
if(-not (Test-Path -LiteralPath \$part)){ throw 'part_missing' }; \
\$got=(Get-FileHash -Algorithm SHA256 -LiteralPath \$part).Hash.ToLower(); \
\$len=(Get-Item -LiteralPath \$part).Length; \
if(\$got -ne '$SHA256' -or \$len -ne [int64]$BYTES){ Remove-Item -LiteralPath \$part -Force -ErrorAction SilentlyContinue; throw ('verify_failed len=' + \$len) }; \
\$meta=@('SNAPSHOT_OK','MANIFEST.json','OFFSITE_OK.json'); \
foreach(\$m in \$meta){ if(-not (Test-Path -LiteralPath (Join-Path '$INC' (\$m + '.part')))){ throw ('meta_missing:' + \$m) } }; \
\$stage='$WIN_ROOT_TRIM/prev.stage'; \
if(Test-Path -LiteralPath \$stage){ Remove-Item -LiteralPath \$stage -Recurse -Force }; \
New-Item -ItemType Directory -Force -Path \$stage | Out-Null; \
\$moved=@(); \$newLatest=@(); \$prevMoved=@(); \
try { \
  if(Test-Path -LiteralPath '$PREV'){ Get-ChildItem -LiteralPath '$PREV' -File -ErrorAction SilentlyContinue | ForEach-Object { Move-Item -LiteralPath \$_.FullName -Destination (Join-Path \$stage \$_.Name) -Force; \$prevMoved += \$_.Name } }; \
  Get-ChildItem -LiteralPath '$LATEST' -File -ErrorAction SilentlyContinue | ForEach-Object { Move-Item -LiteralPath \$_.FullName -Destination (Join-Path '$PREV' \$_.Name) -Force; \$moved += \$_.Name }; \
  Move-Item -LiteralPath \$part -Destination (Join-Path '$LATEST' '$NAME') -Force; \$newLatest += '$NAME'; \
  foreach(\$m in \$meta){ Move-Item -LiteralPath (Join-Path '$INC' (\$m + '.part')) -Destination (Join-Path '$LATEST' \$m) -Force; \$newLatest += \$m }; \
  Remove-Item -LiteralPath \$stage -Recurse -Force -ErrorAction SilentlyContinue \
} catch { \
  foreach(\$n in \$newLatest){ \$p=Join-Path '$LATEST' \$n; if(Test-Path -LiteralPath \$p){ Remove-Item -LiteralPath \$p -Force -ErrorAction SilentlyContinue } }; \
  foreach(\$n in \$moved){ \$p=Join-Path '$PREV' \$n; if(Test-Path -LiteralPath \$p){ Move-Item -LiteralPath \$p -Destination (Join-Path '$LATEST' \$n) -Force } }; \
  foreach(\$n in \$prevMoved){ \$p=Join-Path \$stage \$n; if(Test-Path -LiteralPath \$p){ Move-Item -LiteralPath \$p -Destination (Join-Path '$PREV' \$n) -Force } }; \
  Remove-Item -LiteralPath \$stage -Recurse -Force -ErrorAction SilentlyContinue; \
  throw \
}; \
Write-Output 'OFFSITE_REMOTE_OK'"

REMOTE_OUT="$(run_ps "$PS_COMMIT" 2>/dev/null | tr -d '\r' | grep -m1 '^OFFSITE_REMOTE_OK$' || true)"
if [ "$REMOTE_OUT" != "OFFSITE_REMOTE_OK" ]; then
  cleanup_remote
  fail_result "remote_verify_or_commit_failed"
fi

TS="$(now_epoch)"
read_state
log "result=ok name=$NAME bytes=$BYTES sha256_prefix=${SHA256:0:8}"
ok_result "$BYTES" "$TS"
