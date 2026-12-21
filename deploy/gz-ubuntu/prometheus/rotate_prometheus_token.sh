#!/usr/bin/env bash
# EVAL01-20261221 Guangzhou prometheus-ops bearer token weekly rotation (root-only, ASCII).
#
# Flow: precheck (active session count from auth.json + consecutive failures state) ->
#       login (password read by python3 from 0600 PASS_FILE, never in argv/env/stdout) ->
#       verify new token GET /api/metrics/prometheus == 200 -> atomic replace TOKEN_FILE (0640) ->
#       reload (systemctl reload, fallback restart) -> poll Prometheus targets job=quant up ->
#       logout old token -> only then optionally roll TOKEN_PREV.
# Any failure after login: restore old token from private tmp copy (0600 workdir), reload/restart,
#       best-effort logout of the NEW token (failure counted + alerted), increment consecutive
#       failures + alert; NEVER write/roll TOKEN_PREV on failure paths.
# Never prints token/password values. Tokens reach curl only via 0600 -K config files in $TMPDIR.
#
# Env overrides (for offline selftest/fault injection; defaults are production paths):
#   API_BASE PROM_URL ALERT_URL TOKEN_USER_NAME PASS_FILE TOKEN_FILE TOKEN_PREV
#   STATE_FILE TEXTFILE ALERT_TOKEN_FILE AUTH_JSON SERVICE_NAME RELOAD_CMD RESTART_CMD
#   FORCE_RESTART (1 = skip reload, use restart) TOKEN_OWNER STATE_OWNER
#   FAIL_THRESHOLD SESSION_CAP TARGET_WAIT_SEC TARGET_POLL_SEC LOGOUT_RETRY_SLEEP
#   WRITE_TOKEN_PREV ROTATE_TMPDIR ROTATE_ALLOW_NONROOT
#
# Usage: bash rotate_prometheus_token.sh            # production run (requires root)
#        bash rotate_prometheus_token.sh --selftest # offline mock-server scenarios (no prod)
#
# Production prerequisites: /etc/quant/prometheus_ops.pass (0600 root:root),
# /etc/quant/prometheus.token (0640 root:prometheus), /etc/quant/alert_webhook.token readable,
# /var/lib/quant-trading-v2/auth.json readable, /var/backups/quant writable,
# /var/lib/node_exporter/textfile_collector writable; verify SIGHUP reload rereads
# credentials_file on the installed Prometheus build (else set FORCE_RESTART=1).
set -euo pipefail

SCRIPT_PATH="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/$(basename "${BASH_SOURCE[0]}")"
MODE="run"
for arg in "$@"; do
  case "$arg" in
    --selftest) MODE="selftest" ;;
    --help|-h) sed -n '2,26p' "$SCRIPT_PATH"; exit 0 ;;
    *) echo "PROM_TOKEN_ROTATE_REFUSED unknown_arg=$arg" >&2; exit 2 ;;
  esac
done

API_BASE="${API_BASE:-http://127.0.0.1:8081}"
PROM_URL="${PROM_URL:-http://127.0.0.1:9090}"
ALERT_URL="${ALERT_URL:-http://127.0.0.1:9095/quant-alerts}"
USER_NAME="${TOKEN_USER_NAME:-prometheus-ops}"
PASS_FILE="${PASS_FILE:-/etc/quant/prometheus_ops.pass}"
TOKEN_FILE="${TOKEN_FILE:-/etc/quant/prometheus.token}"
TOKEN_PREV="${TOKEN_PREV:-/var/backups/quant/prometheus.token.prev}"
STATE_FILE="${STATE_FILE:-/var/backups/quant/prometheus_token_rotate.state}"
TEXTFILE="${TEXTFILE:-/var/lib/node_exporter/textfile_collector/quant_prom_token.prom}"
ALERT_TOKEN_FILE="${ALERT_TOKEN_FILE:-/etc/quant/alert_webhook.token}"
AUTH_JSON="${AUTH_JSON:-/var/lib/quant-trading-v2/auth.json}"
SERVICE_NAME="${SERVICE_NAME:-prometheus.service}"
RELOAD_CMD="${RELOAD_CMD:-systemctl reload $SERVICE_NAME}"
RESTART_CMD="${RESTART_CMD:-systemctl restart $SERVICE_NAME}"
FORCE_RESTART="${FORCE_RESTART:-0}"
TOKEN_OWNER="${TOKEN_OWNER-root:prometheus}"
STATE_OWNER="${STATE_OWNER-root:root}"
FAIL_THRESHOLD="${FAIL_THRESHOLD:-3}"
SESSION_CAP="${SESSION_CAP:-6}"
TARGET_WAIT_SEC="${TARGET_WAIT_SEC:-60}"
TARGET_POLL_SEC="${TARGET_POLL_SEC:-5}"
LOGOUT_RETRY_SLEEP="${LOGOUT_RETRY_SLEEP:-1}"
WRITE_TOKEN_PREV="${WRITE_TOKEN_PREV:-1}"
CURL_BIN="${CURL_BIN:-curl}"
PYTHON_BIN="${PYTHON_BIN:-python3}"
ROTATE_TMPDIR="${ROTATE_TMPDIR:-${TMPDIR:-/tmp}}"
ROTATE_ALLOW_NONROOT="${ROTATE_ALLOW_NONROOT:-0}"

WORKDIR=""
FAIL_COUNT=0
LAST_SUCCESS=0
EXPIRES=0
LAST_ATTEMPT=0
LOGIN_HTTP="000"
LOGIN_REASON="unknown"
METRICS_HTTP="000"
LOGOUT_HTTP="000"

log_line() {
  local table
  table="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  printf 'PROM_TOKEN_ROTATE ts=%s %s\n' "$table" "$*"
}

file_mode() {
  stat -c %a "$1" 2>/dev/null || stat -f %Lp "$1" 2>/dev/null || echo "unknown"
}

set_owner() { # $1 path, $2 owner[:group] (empty = skip)
  [ -n "$2" ] || return 0
  if [ "$(id -u)" = "0" ]; then
    chown "$2" "$1" || return 1
  fi
  return 0
}

install_file_atomic() { # $1 src $2 dst $3 mode $4 owner
  local src="$1" dst="$2" mode="$3" owner="$4" d tmp
  d="$(dirname "$dst")"
  mkdir -p "$d" || return 1
  tmp="$(mktemp "$d/.prom-token.XXXXXX")" || return 1
  if ! cat "$src" > "$tmp"; then rm -f "$tmp"; return 1; fi
  chmod "$mode" "$tmp" || { rm -f "$tmp"; return 1; }
  set_owner "$tmp" "$owner" || { rm -f "$tmp"; return 1; }
  mv -f "$tmp" "$dst" || { rm -f "$tmp"; return 1; }
  return 0
}

write_atomic_stdin() { # $1 dst $2 mode $3 owner (content on stdin)
  local dst="$1" mode="$2" owner="$3" d tmp
  d="$(dirname "$dst")"
  mkdir -p "$d" || return 1
  tmp="$(mktemp "$d/.prom-state.XXXXXX")" || return 1
  if ! cat > "$tmp"; then rm -f "$tmp"; return 1; fi
  chmod "$mode" "$tmp" || { rm -f "$tmp"; return 1; }
  set_owner "$tmp" "$owner" || { rm -f "$tmp"; return 1; }
  mv -f "$tmp" "$dst" || { rm -f "$tmp"; return 1; }
  return 0
}

state_get_num() { # $1 key $2 default
  local key="$1" def="$2" v=""
  if [ -f "$STATE_FILE" ]; then
    v="$(sed -n "s/^${key}=\\([0-9][0-9]*\\)\$/\\1/p" "$STATE_FILE" 2>/dev/null | head -n 1 || true)"
  fi
  if [ -n "$v" ]; then printf '%s' "$v"; else printf '%s' "$def"; fi
}

load_state() {
  FAIL_COUNT="$(state_get_num consecutive_failures 0)"
  LAST_SUCCESS="$(state_get_num last_success_epoch 0)"
  EXPIRES="$(state_get_num token_expires_epoch 0)"
}

write_state() { # $1 result $2 reason
  LAST_ATTEMPT="$(date +%s)"
  write_atomic_stdin "$STATE_FILE" 0640 "$STATE_OWNER" <<EOF
consecutive_failures=${FAIL_COUNT}
last_success_epoch=${LAST_SUCCESS}
token_expires_epoch=${EXPIRES}
last_attempt_epoch=${LAST_ATTEMPT}
last_result=${1}
last_reason=${2}
EOF
}

emit_metrics() {
  write_atomic_stdin "$TEXTFILE" 0644 "" <<EOF
# HELP quant_prom_token_rotate_last_success_timestamp_seconds Unix timestamp of last successful prometheus-ops token rotation
# TYPE quant_prom_token_rotate_last_success_timestamp_seconds gauge
quant_prom_token_rotate_last_success_timestamp_seconds ${LAST_SUCCESS}
# HELP quant_prom_token_expires_timestamp_seconds Unix timestamp when the current prometheus-ops bearer token session expires
# TYPE quant_prom_token_expires_timestamp_seconds gauge
quant_prom_token_expires_timestamp_seconds ${EXPIRES}
# HELP quant_prom_token_rotate_consecutive_failures Consecutive failed or refused prometheus-ops token rotation attempts
# TYPE quant_prom_token_rotate_consecutive_failures gauge
quant_prom_token_rotate_consecutive_failures ${FAIL_COUNT}
EOF
}

make_curl_auth_cfg() { # $1 token_file $2 cfg_out (0600)
  local src="$1" out="$2"
  [ -s "$src" ] || return 1
  (
    umask 077
    {
      printf 'header = "Authorization: Bearer '
      tr -d '\r\n' < "$src"
      printf '"\n'
    } > "$out"
  ) || return 1
  chmod 0600 "$out" 2>/dev/null || return 1
  return 0
}

send_alert() { # $1 alertname $2 reason $3 summary
  local alertname="$1" reason="$2" summary="$3" adir code
  if [ -z "$WORKDIR" ] || [ ! -d "$WORKDIR" ]; then return 0; fi
  adir="$WORKDIR/alert"
  mkdir -p "$adir" || return 0
  chmod 700 "$adir" || true
  if [ ! -r "$ALERT_TOKEN_FILE" ] || [ ! -s "$ALERT_TOKEN_FILE" ]; then
    log_line "step=alert alertname=$alertname sent=0 reason=alert_token_unreadable"
    return 0
  fi
  if ! "$PYTHON_BIN" - "$alertname" "$reason" "$summary" "$adir/payload.json" <<'PY'
import datetime
import json
import sys

alertname, reason, summary, out = sys.argv[1:5]
now = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
labels = {
    "alertname": alertname,
    "severity": "warning",
    "component": "quant-prom-token-rotate",
    "runbook": "docs/OBSERVABILITY_GZ_20261220.md#prom-token",
}
annotations = {
    "summary": summary,
    "description": "reason=" + reason + "; inspect journalctl -u quant-prometheus-token-rotate.service and /var/backups/quant/prometheus_token_rotate.state",
}
alert = {
    "status": "firing",
    "labels": labels,
    "annotations": annotations,
    "startsAt": now,
    "endsAt": "0001-01-01T00:00:00Z",
    "generatorURL": "",
}
payload = {
    "receiver": "quant-prom-token-rotate",
    "status": "firing",
    "alerts": [alert],
    "groupLabels": {"alertname": alertname},
    "commonLabels": labels,
    "commonAnnotations": annotations,
    "externalURL": "http://127.0.0.1:9093",
    "version": "4",
    "groupKey": "{}:{" + alertname + "}",
    "truncatedAlerts": 0,
}
with open(out, "w", encoding="utf-8") as fh:
    json.dump(payload, fh, ensure_ascii=True)
PY
  then
    log_line "step=alert alertname=$alertname sent=0 reason=payload_build_failed"
    return 0
  fi
  if ! make_curl_auth_cfg "$ALERT_TOKEN_FILE" "$adir/curl.cfg"; then
    log_line "step=alert alertname=$alertname sent=0 reason=curl_cfg_failed"
    return 0
  fi
  code="$("$CURL_BIN" -sS -o /dev/null -w '%{http_code}' --max-time 10 -K "$adir/curl.cfg" \
    -H 'Content-Type: application/json' --data-binary "@$adir/payload.json" "$ALERT_URL" 2>/dev/null)" || code="000"
  if [ "$code" = "200" ]; then
    log_line "step=alert alertname=$alertname sent=1 http=200"
  else
    log_line "step=alert alertname=$alertname sent=0 http=$code"
  fi
  return 0
}

record_failure() { # $1 reason $2 alertname $3 summary
  FAIL_COUNT=$((FAIL_COUNT + 1))
  LAST_RESULT="fail"
  LAST_REASON="$1"
  if ! write_state "$LAST_RESULT" "$LAST_REASON"; then log_line "step=state_write ok=0"; fi
  if ! emit_metrics; then log_line "step=metrics_write ok=0"; fi
  send_alert "$2" "$1" "$3"
  return 0
}

count_sessions() {
  "$PYTHON_BIN" - "$AUTH_JSON" "$USER_NAME" <<'PY'
import json
import sys
import time

path, user = sys.argv[1], sys.argv[2]
try:
    with open(path, encoding="utf-8") as fh:
        db = json.load(fh)
except Exception:
    sys.exit(1)
users = db.get("users") if isinstance(db, dict) else None
if not isinstance(users, list):
    sys.exit(1)
entry = None
for u in users:
    if isinstance(u, dict) and u.get("username") == user:
        entry = u
        break
if entry is None:
    sys.exit(2)
if entry.get("enabled") is False:
    sys.exit(3)
acct_exp = entry.get("expires_at") or 0
now = time.time()
if isinstance(acct_exp, (int, float)) and acct_exp > 0 and acct_exp <= now:
    sys.exit(4)
sessions = entry.get("sessions") or []
count = 0
if isinstance(sessions, list):
    for s in sessions:
        if not isinstance(s, dict):
            continue
        exp = s.get("exp", 0)
        if not isinstance(exp, (int, float)):
            continue
        if exp == 0 or exp > now:
            count += 1
print(count)
PY
}

do_login() { # uses PASS_FILE; writes WORKDIR/new.token + WORKDIR/new.exp
  LOGIN_HTTP="000"
  LOGIN_REASON="unknown"
  if ! "$PYTHON_BIN" - "$PASS_FILE" "$USER_NAME" "$WORKDIR/login.json" <<'PY'
import json
import sys

passfile, user, out = sys.argv[1], sys.argv[2], sys.argv[3]
try:
    with open(passfile, "r", encoding="utf-8") as fh:
        pw = fh.read().rstrip("\r\n")
except Exception:
    sys.exit(1)
if not pw:
    sys.exit(2)
with open(out, "w", encoding="utf-8") as fh:
    json.dump({"username": user, "password": pw}, fh)
PY
  then
    LOGIN_REASON="request_build_failed"
    log_line "step=login ok=0 reason=request_build_failed"
    return 1
  fi
  local code
  code="$("$CURL_BIN" -sS -o "$WORKDIR/login.resp" -w '%{http_code}' --max-time 20 \
    -H 'Content-Type: application/json' --data-binary "@$WORKDIR/login.json" \
    "$API_BASE/api/auth/login" 2>/dev/null)" || code="000"
  LOGIN_HTTP="$code"
  if [ "$code" != "200" ]; then
    LOGIN_REASON="http_${code}"
    log_line "step=login http=$code ok=0"
    return 1
  fi
  if ! "$PYTHON_BIN" - "$WORKDIR/login.resp" "$WORKDIR/new.token" "$WORKDIR/new.exp" <<'PY'
import datetime
import json
import sys

resp, tok_out, exp_out = sys.argv[1], sys.argv[2], sys.argv[3]
try:
    with open(resp, encoding="utf-8") as fh:
        data = json.load(fh)
except Exception:
    sys.exit(1)
tok = data.get("token")
if not isinstance(tok, str) or not tok or len(tok) > 256 or "\n" in tok or "\r" in tok:
    sys.exit(2)
with open(tok_out, "w", encoding="utf-8") as fh:
    fh.write(tok)
exp = 0
raw = data.get("expires_at")
if isinstance(raw, str) and raw:
    try:
        t = datetime.datetime.fromisoformat(raw.replace("Z", "+00:00"))
        if t.tzinfo is None:
            t = t.replace(tzinfo=datetime.timezone.utc)
        exp = int(t.timestamp())
    except Exception:
        exp = 0
with open(exp_out, "w", encoding="utf-8") as fh:
    fh.write(str(exp))
PY
  then
    LOGIN_REASON="response_invalid"
    log_line "step=login http=$code ok=0 reason=response_invalid"
    return 1
  fi
  chmod 0600 "$WORKDIR/new.token" "$WORKDIR/new.exp" "$WORKDIR/login.resp" "$WORKDIR/login.json" 2>/dev/null || true
  log_line "step=login http=$code ok=1"
  return 0
}

check_metrics_endpoint() { # $1 token_file; HTTP 200 expected
  local cfg="$WORKDIR/req.cfg" code
  METRICS_HTTP="000"
  make_curl_auth_cfg "$1" "$cfg" || return 1
  code="$("$CURL_BIN" -sS -o /dev/null -w '%{http_code}' --max-time 20 -K "$cfg" \
    "$API_BASE/api/metrics/prometheus" 2>/dev/null)" || code="000"
  METRICS_HTTP="$code"
  [ "$code" = "200" ]
}

logout_token() { # $1 token_file; short retry; 0 if HTTP 200
  local tokf="$1" cfg="$WORKDIR/logout.cfg" code attempt=1
  LOGOUT_HTTP="000"
  [ -s "$tokf" ] || return 1
  make_curl_auth_cfg "$tokf" "$cfg" || return 1
  while [ "$attempt" -le 2 ]; do
    code="$("$CURL_BIN" -sS -o /dev/null -w '%{http_code}' --max-time 20 -X POST \
      -K "$cfg" "$API_BASE/api/auth/logout" 2>/dev/null)" || code="000"
    LOGOUT_HTTP="$code"
    if [ "$code" = "200" ]; then return 0; fi
    attempt=$((attempt + 1))
    if [ "$attempt" -le 2 ]; then sleep "$LOGOUT_RETRY_SLEEP" || true; fi
  done
  return 1
}

prom_target_quant_up() {
  local out="$WORKDIR/targets.json"
  "$CURL_BIN" -fsS --max-time 10 -o "$out" "$PROM_URL/api/v1/targets" >/dev/null 2>&1 || return 1
  "$PYTHON_BIN" - "$out" <<'PY'
import json
import sys

try:
    with open(sys.argv[1], encoding="utf-8") as fh:
        data = json.load(fh)
except Exception:
    sys.exit(1)
root = data.get("data") if isinstance(data, dict) else None
targets = root.get("activeTargets") if isinstance(root, dict) else None
if not isinstance(targets, list):
    sys.exit(1)
for t in targets:
    if not isinstance(t, dict):
        continue
    labels = t.get("labels") or {}
    if isinstance(labels, dict) and labels.get("job") == "quant" and t.get("health") == "up":
        sys.exit(0)
sys.exit(1)
PY
}

wait_targets_up() {
  local deadline now
  deadline=$(( $(date +%s) + TARGET_WAIT_SEC ))
  while :; do
    if prom_target_quant_up; then return 0; fi
    now="$(date +%s)"
    if [ "$now" -ge "$deadline" ]; then return 1; fi
    sleep "$TARGET_POLL_SEC" || true
  done
}

reload_prometheus() {
  if [ "$FORCE_RESTART" != "1" ]; then
    if sh -c "$RELOAD_CMD" >/dev/null 2>&1; then
      log_line "step=reload via=reload ok=1"
      return 0
    fi
    log_line "step=reload via=reload ok=0"
  else
    log_line "step=reload via=reload skipped=force_restart"
  fi
  if sh -c "$RESTART_CMD" >/dev/null 2>&1; then
    log_line "step=reload via=restart ok=1"
    return 0
  fi
  log_line "step=reload via=restart ok=0"
  return 1
}

cleanup_workdir() {
  if [ -n "$WORKDIR" ] && [ -d "$WORKDIR" ]; then
    rm -rf "$WORKDIR"
  fi
  WORKDIR=""
}
trap cleanup_workdir EXIT

fail_after_login() { # $1 reason; old token private copy restored, new token best-effort logout
  local reason="$1" logout_ok=1
  log_line "step=fail_after_login reason=$reason"
  if install_file_atomic "$WORKDIR/old.token" "$TOKEN_FILE" 0640 "$TOKEN_OWNER"; then
    log_line "step=rollback restored=1"
  else
    log_line "step=rollback restored=0"
  fi
  if reload_prometheus; then
    if wait_targets_up; then
      log_line "step=rollback_target health=up"
    else
      log_line "step=rollback_target health=down"
    fi
  else
    log_line "step=rollback_target health=unknown reason=reload_failed"
  fi
  if logout_token "$WORKDIR/new.token"; then
    log_line "step=logout_new http=${LOGOUT_HTTP:-000} ok=1"
  else
    logout_ok=0
    log_line "step=logout_new http=${LOGOUT_HTTP:-000} ok=0"
  fi
  record_failure "$reason" "QuantPromTokenRotateFailed" "prometheus-ops token rotation failed; old token restored"
  if [ "$logout_ok" != "1" ]; then
    record_failure "new_token_logout_failed_after_${reason}" "QuantPromTokenLogoutFailed" "new prometheus-ops token logout failed; session may remain active"
  fi
  printf 'PROM_TOKEN_ROTATE_RESULT=FAIL reason=%s old_restored=1 new_logout=%s\n' "$reason" "$logout_ok"
}

main_run() {
  umask 077
  if [ "$(id -u)" != "0" ] && [ "$ROTATE_ALLOW_NONROOT" != "1" ]; then
    echo "PROM_TOKEN_ROTATE_REFUSED reason=not_root" >&2
    exit 2
  fi
  if ! WORKDIR="$(mktemp -d "$ROTATE_TMPDIR/quant-prom-rotate.XXXXXX")"; then
    echo "PROM_TOKEN_ROTATE_REFUSED reason=mktemp_failed" >&2
    exit 2
  fi
  chmod 700 "$WORKDIR" || true
  load_state

  if [ ! -f "$PASS_FILE" ] || [ ! -s "$PASS_FILE" ]; then
    log_line "step=precheck pass_file=missing_or_empty"
    record_failure "pass_file_missing" "QuantPromTokenRotateFailed" "prometheus-ops password file missing or empty"
    printf 'PROM_TOKEN_ROTATE_RESULT=FAIL reason=pass_file_missing\n'
    exit 1
  fi
  local pmode
  pmode="$(file_mode "$PASS_FILE")"
  if [ "$pmode" != "600" ]; then
    log_line "step=precheck pass_file_mode=$pmode ok=0"
    record_failure "pass_file_perm_${pmode}" "QuantPromTokenRotateFailed" "prometheus-ops password file mode is not 0600"
    printf 'PROM_TOKEN_ROTATE_RESULT=FAIL reason=pass_file_perm\n'
    exit 1
  fi

  local sessions="" src=0
  sessions="$(count_sessions)" || src=$?
  if [ "$src" != "0" ]; then
    log_line "step=precheck auth_json_read ok=0 rc=$src"
    record_failure "auth_json_unreadable_${src}" "QuantPromTokenRotateFailed" "cannot count prometheus-ops active sessions from auth.json"
    printf 'PROM_TOKEN_ROTATE_RESULT=FAIL reason=auth_json_unreadable\n'
    exit 1
  fi
  case "$sessions" in ''|*[!0-9]*) sessions=0 ;; esac
  log_line "step=precheck sessions=$sessions consecutive_failures=$FAIL_COUNT"

  local over_fail=0 over_cap=0 reason=""
  if [ "$FAIL_COUNT" -ge "$FAIL_THRESHOLD" ]; then over_fail=1; fi
  if [ "$sessions" -ge "$SESSION_CAP" ]; then over_cap=1; fi
  if [ "$over_fail" = "1" ] || [ "$over_cap" = "1" ]; then
    if [ "$over_fail" = "1" ]; then reason="consecutive_failures"; fi
    if [ "$over_cap" = "1" ]; then
      if [ -n "$reason" ]; then reason="${reason}_sessions_cap"; else reason="sessions_cap"; fi
    fi
    LAST_RESULT="refused"
    LAST_REASON="$reason"
    if ! write_state "$LAST_RESULT" "$LAST_REASON"; then log_line "step=state_write ok=0"; fi
    send_alert "QuantPromTokenRotateRefused" "$reason" "prometheus-ops token rotation paused by precheck"
    log_line "step=refuse reason=$reason sessions=$sessions consecutive_failures=$FAIL_COUNT"
    printf 'PROM_TOKEN_ROTATE_RESULT=REFUSED reason=%s\n' "$reason"
    exit 3
  fi

  if ! cat "$TOKEN_FILE" > "$WORKDIR/old.token" 2>/dev/null || [ ! -s "$WORKDIR/old.token" ]; then
    log_line "step=precheck token_file_read ok=0"
    record_failure "token_file_unreadable" "QuantPromTokenRotateFailed" "current prometheus token file missing or unreadable"
    printf 'PROM_TOKEN_ROTATE_RESULT=FAIL reason=token_file_unreadable\n'
    exit 1
  fi
  chmod 0600 "$WORKDIR/old.token" || true

  if ! do_login; then
    record_failure "login_failed_${LOGIN_REASON}" "QuantPromTokenRotateFailed" "prometheus-ops login failed; token file unchanged"
    printf 'PROM_TOKEN_ROTATE_RESULT=FAIL reason=login_failed_%s\n' "$LOGIN_REASON"
    exit 1
  fi

  if ! check_metrics_endpoint "$WORKDIR/new.token"; then
    log_line "step=verify_new http=${METRICS_HTTP:-000} ok=0"
    fail_after_login "new_token_verify_http_${METRICS_HTTP:-000}"
    exit 1
  fi
  log_line "step=verify_new http=${METRICS_HTTP:-000} ok=1"

  if ! install_file_atomic "$WORKDIR/new.token" "$TOKEN_FILE" 0640 "$TOKEN_OWNER"; then
    log_line "step=replace ok=0"
    fail_after_login "token_replace_failed"
    exit 1
  fi
  log_line "step=replace mode=0640 ok=1"

  if ! reload_prometheus; then
    fail_after_login "reload_failed"
    exit 1
  fi
  if ! wait_targets_up; then
    log_line "step=targets job=quant health=down"
    fail_after_login "target_not_up"
    exit 1
  fi
  log_line "step=targets job=quant health=up"

  local new_exp old_diff=1
  new_exp="$(cat "$WORKDIR/new.exp" 2>/dev/null || echo 0)"
  case "$new_exp" in ''|*[!0-9]*) new_exp=0 ;; esac
  if cmp -s "$WORKDIR/old.token" "$WORKDIR/new.token"; then old_diff=0; fi

  if [ "$old_diff" = "1" ]; then
    if ! logout_token "$WORKDIR/old.token"; then
      log_line "step=logout_old http=${LOGOUT_HTTP:-000} ok=0"
      EXPIRES="$new_exp"
      record_failure "old_token_logout_failed" "QuantPromTokenLogoutFailed" "old prometheus-ops token logout failed; new token is active; inspect active sessions"
      printf 'PROM_TOKEN_ROTATE_RESULT=FAIL reason=old_token_logout_failed new_token_active=1\n'
      exit 1
    fi
    log_line "step=logout_old http=${LOGOUT_HTTP:-000} ok=1"
  else
    log_line "step=logout_old skipped=token_unchanged"
  fi

  if [ "$WRITE_TOKEN_PREV" = "1" ] && [ "$old_diff" = "1" ]; then
    if install_file_atomic "$WORKDIR/old.token" "$TOKEN_PREV" 0640 "$TOKEN_OWNER"; then
      log_line "step=token_prev rotated=1 note=already_revoked"
    else
      log_line "step=token_prev rotated=0 reason=write_failed"
    fi
  fi

  FAIL_COUNT=0
  LAST_SUCCESS="$(date +%s)"
  EXPIRES="$new_exp"
  LAST_RESULT="ok"
  LAST_REASON="none"
  if ! write_state "$LAST_RESULT" "$LAST_REASON"; then log_line "step=state_write ok=0"; fi
  if ! emit_metrics; then log_line "step=metrics_write ok=0"; fi
  log_line "step=done sessions_before=$sessions expires_epoch=$EXPIRES"
  printf 'PROM_TOKEN_ROTATE_RESULT=OK sessions_before=%s\n' "$sessions"
  exit 0
}

# ---------------------------------------------------------------------------
# Offline selftest: temp dirs + local python3 mock server (no production paths).
# ---------------------------------------------------------------------------
selftest_fail() {
  echo "ROTATE_SELFTEST_FAIL scenario=$1 reason=$2"
  exit 1
}

selftest_assert_eq() { # $1 scenario $2 label $3 actual $4 expected
  if [ "$3" != "$4" ]; then
    selftest_fail "$1" "${2}_mismatch_got_${3}_want_${4}"
  fi
}

selftest_assert_file_contains() { # $1 scenario $2 label $3 file $4 needle
  if ! grep -Fq -- "$4" "$3" 2>/dev/null; then
    selftest_fail "$1" "${2}_missing"
  fi
}

selftest_assert_no_secret() { # $1 scenario $2 text $3.. secrets
  local sc="$1" text="$2" secret
  shift 2
  for secret in "$@"; do
    case "$text" in
      *"$secret"*) selftest_fail "$sc" "secret_leaked_in_output" ;;
    esac
  done
}

selftest_write_mock() { # $1 target path
  cat > "$1" <<'MOCKPY'
import argparse
import json
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

parser = argparse.ArgumentParser()
parser.add_argument("--port-file", required=True)
parser.add_argument("--config-file", required=True)
parser.add_argument("--event-log", required=True)
args = parser.parse_args()

STATE = {"sessions": set(), "labels": {}, "issued": [], "seq": 0}
EVENTS = []


def load_cfg():
    with open(args.config_file, encoding="utf-8") as fh:
        return json.load(fh)


def record(ev):
    ev = dict(ev)
    with open(args.event_log, "a", encoding="utf-8") as fh:
        fh.write(json.dumps(ev) + "\n")


def label_for(tok, cfg):
    if tok in cfg.get("seed_tokens", []):
        return "seed-" + str(cfg.get("seed_tokens", []).index(tok) + 1)
    if tok in STATE["labels"]:
        return STATE["labels"][tok]
    return "unknown"


class Handler(BaseHTTPRequestHandler):
    server_version = "rotate-selftest-mock"

    def log_message(self, fmt, *a):
        return

    def _json(self, code, payload):
        body = json.dumps(payload).encode("utf-8")
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def _bearer(self):
        auth = self.headers.get("Authorization", "")
        if auth.startswith("Bearer "):
            return auth[len("Bearer "):].strip()
        return ""

    def _event(self, code, extra=None):
        ev = {"method": self.command, "path": self.path.split("?")[0], "status": code}
        if extra:
            ev.update(extra)
        record(ev)

    def do_GET(self):
        path = self.path.split("?")[0]
        cfg = load_cfg()
        if path == "/api/metrics/prometheus":
            tok = self._bearer()
            lbl = label_for(tok, cfg)
            if int(cfg.get("verify_status", 200)) != 200:
                code = int(cfg.get("verify_status", 500))
                self._event(code, {"token_label": lbl})
                self._json(code, {"error": "forced"})
                return
            if tok and tok in STATE["sessions"]:
                self._event(200, {"token_label": lbl})
                self._json(200, {"ok": True})
            else:
                self._event(401, {"token_label": lbl})
                self._json(401, {"error": "unauthorized"})
            return
        if path == "/api/v1/targets":
            health = "down"
            if not cfg.get("targets_force_down", False):
                try:
                    loaded = Path(cfg["loaded_token_file"]).read_text(encoding="utf-8").strip()
                except Exception:
                    loaded = ""
                if loaded and loaded in STATE["sessions"]:
                    health = "up"
            self._event(200, {"health": health})
            self._json(200, {"status": "success", "data": {"activeTargets": [
                {"labels": {"job": "quant", "instance": "127.0.0.1:8081"},
                 "health": health, "scrapeUrl": "http://127.0.0.1:8081/api/metrics/prometheus",
                 "lastError": ""}
            ]}})
            return
        self._event(404)
        self._json(404, {"error": "not_found"})

    def do_POST(self):
        path = self.path.split("?")[0]
        cfg = load_cfg()
        length = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(length) if 0 < length <= 2 * 1024 * 1024 else b""
        if path == "/api/auth/login":
            status = int(cfg.get("login_status", 200))
            if status != 200:
                self._event(status)
                self._json(status, {"error": "forced"})
                return
            try:
                body = json.loads(raw.decode("utf-8"))
            except Exception:
                self._event(400)
                self._json(400, {"error": "bad_json"})
                return
            if body.get("username") != "prometheus-ops" or body.get("password") != cfg.get("password"):
                self._event(401)
                self._json(401, {"error": "invalid credentials"})
                return
            toks = cfg.get("new_tokens") or []
            STATE["seq"] += 1
            if STATE["seq"] - 1 < len(toks):
                tok = toks[STATE["seq"] - 1]
            else:
                tok = "newselftesttoken%04d" % STATE["seq"]
            STATE["labels"][tok] = "issued-%d" % STATE["seq"]
            STATE["issued"].append(tok)
            STATE["sessions"].add(tok)
            self._event(200)
            self._json(200, {"token": tok, "id": "u_selftest", "account": "prometheus-ops",
                             "role": "user", "perms": ["ops_admin"],
                             "expires_at": cfg.get("expires_at", "2027-01-20T12:12:17+08:00")})
            return
        if path == "/api/auth/logout":
            tok = self._bearer()
            lbl = label_for(tok, cfg)
            if lbl.startswith("issued-") and int(cfg.get("logout_new_status", 200)) != 200:
                code = int(cfg.get("logout_new_status", 500))
                self._event(code, {"token_label": lbl})
                self._json(code, {"error": "forced"})
                return
            if lbl.startswith("seed-") and int(cfg.get("logout_old_status", 200)) != 200:
                code = int(cfg.get("logout_old_status", 500))
                self._event(code, {"token_label": lbl})
                self._json(code, {"error": "forced"})
                return
            revoked = tok in STATE["sessions"]
            if revoked:
                STATE["sessions"].discard(tok)
            self._event(200, {"token_label": lbl, "revoked": revoked})
            self._json(200, {"revoked": revoked})
            return
        if path == "/quant-alerts":
            if self.headers.get("Authorization", "") != ("Bearer " + "selftest-alert-webhook-token"):
                self._event(401)
                self._json(401, {"error": "unauthorized"})
                return
            try:
                body = json.loads(raw.decode("utf-8"))
                alerts = body.get("alerts") or []
                names = [str((a.get("labels") or {}).get("alertname", "")) for a in alerts if isinstance(a, dict)]
            except Exception:
                self._event(400)
                self._json(400, {"error": "bad_json"})
                return
            self._event(200, {"alertnames": names, "status": body.get("status")})
            self._json(200, {"ok": True, "alerts": len(alerts)})
            return
        self._event(404)
        self._json(404, {"error": "not_found"})


srv = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
Path(args.port_file).write_text(str(srv.server_address[1]), encoding="utf-8")
srv.serve_forever()
MOCKPY
}

selftest_main() {
  local ST=""
  ST="$(mktemp -d "$ROTATE_TMPDIR/rotate-selftest.XXXXXX")" || { echo "ROTATE_SELFTEST_FAIL scenario=setup reason=mktemp"; exit 1; }
  trap 'rm -rf "$ST"' EXIT
  selftest_write_mock "$ST/mock_server.py"

  local OLD="selftestoldtoken00000000000000000000000000000000000000000000000001"
  local NEW="selftestnewtoken00000000000000000000000000000000000000000000000002"
  local PW="Selftest-Passw0rd-Only"
  local ALERTTOK="selftest-alert-webhook-token"
  local scenarios=0

  cat > "$ST/reload_ok.sh" <<'RELOAD'
#!/usr/bin/env bash
set -eu
if [ "${RELOAD_FAIL:-0}" = "1" ]; then exit 1; fi
cp "$TOKEN_FILE" "$MOCK_LOADED_FILE"
exit 0
RELOAD
  cat > "$ST/restart_fail.sh" <<'RESTART'
#!/usr/bin/env bash
exit 1
RESTART
  cat > "$ST/restart_ok.sh" <<'RESTART'
#!/usr/bin/env bash
set -eu
if [ "${RESTART_FAIL:-0}" = "1" ]; then exit 1; fi
cp "$TOKEN_FILE" "$MOCK_LOADED_FILE"
exit 0
RESTART
  chmod +x "$ST/reload_ok.sh" "$ST/restart_fail.sh" "$ST/restart_ok.sh"

  # common child env
  export ROTATE_ALLOW_NONROOT=1 TOKEN_OWNER="" STATE_OWNER=""
  export TOKEN_USER_NAME="prometheus-ops"
  export FAIL_THRESHOLD=3 SESSION_CAP=6 TARGET_WAIT_SEC=0 TARGET_POLL_SEC=1 LOGOUT_RETRY_SLEEP=0
  export WRITE_TOKEN_PREV=1 FORCE_RESTART=0
  export RESTART_CMD="bash $ST/restart_fail.sh"
  export ALERT_TOKEN_FILE="$ST/alert.token"
  printf '%s\n' "$ALERTTOK" > "$ST/alert.token"
  chmod 600 "$ST/alert.token"

  local sc=""
  local port="" mock_pid="" rc="" out="" i="" cfg=""

  # helper via variables (bash 3.2: no nameref); define run_scenario in subshell style below
  selftest_run_scenario() { # uses globals set by caller: sc, cfg json written to $ST/cfg.json and fixture files prepared
    printf '%s' "$SC_CFG" > "$ST/cfg.json"
    rm -f "$ST/port" "$ST/events.jsonl"
    "$PYTHON_BIN" "$ST/mock_server.py" --port-file "$ST/port" --config-file "$ST/cfg.json" \
      --event-log "$ST/events.jsonl" >/dev/null 2>&1 &
    mock_pid=$!
    i=0
    while [ ! -s "$ST/port" ] && [ "$i" -lt 200 ]; do
      sleep 0.05
      i=$((i + 1))
    done
    if [ ! -s "$ST/port" ]; then
      kill "$mock_pid" 2>/dev/null || true
      selftest_fail "$sc" "mock_server_no_port"
    fi
    port="$(cat "$ST/port")"
    export API_BASE="http://127.0.0.1:$port"
    export PROM_URL="http://127.0.0.1:$port"
    export ALERT_URL="http://127.0.0.1:$port/quant-alerts"
    export PASS_FILE="$ST/pass" TOKEN_FILE="$ST/prometheus.token"
    export TOKEN_PREV="$ST/backup/prometheus.token.prev"
    export STATE_FILE="$ST/state/prometheus_token_rotate.state"
    export TEXTFILE="$ST/textfile/quant_prom_token.prom"
    export AUTH_JSON="$ST/auth.json"
    export MOCK_LOADED_FILE="$ST/loaded.token"
    export RELOAD_CMD="bash $ST/reload_ok.sh"
    out="$(bash "$SCRIPT_PATH" 2>&1)" && rc=0 || rc=$?
    kill "$mock_pid" 2>/dev/null || true
    wait "$mock_pid" 2>/dev/null || true
    mock_pid=""
    scenarios=$((scenarios + 1))
  }

  selftest_fixture() { # $1 auth_session_count $2 token value $3 password value $4 state_file_body
    rm -rf "$ST/backup" "$ST/state" "$ST/textfile"
    mkdir -p "$ST/backup" "$ST/state" "$ST/textfile"
    printf '%s' "$2" > "$ST/prometheus.token"
    chmod 640 "$ST/prometheus.token"
    printf '%s\n' "$3" > "$ST/pass"
    chmod 600 "$ST/pass"
    printf '%s' "$2" > "$ST/loaded.token"
    chmod 600 "$ST/loaded.token"
    "$PYTHON_BIN" - "$ST/auth.json" "$1" <<'PY'
import json
import sys

out, count = sys.argv[1], int(sys.argv[2])
sessions = []
for i in range(count):
    sessions.append({"token": "hash-%d" % i, "exp": 4102444800, "created_at": 1700000000})
sessions.append({"token": "hash-expired", "exp": 1000000000, "created_at": 1600000000})
users = [
    {"id": "u_other", "username": "other-user", "enabled": True, "sessions": [{"token": "h", "exp": 4102444800}]},
    {"id": "u_selftest", "username": "prometheus-ops", "role": "user", "perms": ["ops_admin"],
     "enabled": True, "sessions": sessions},
]
with open(out, "w", encoding="utf-8") as fh:
    json.dump({"users": users}, fh)
PY
    if [ -n "${4:-}" ]; then
      printf '%s\n' "$4" > "$ST/state/prometheus_token_rotate.state"
      chmod 640 "$ST/state/prometheus_token_rotate.state"
    fi
  }

  selftest_count_events() { # $1 method $2 path [$3 substring]
    "$PYTHON_BIN" - "$ST/events.jsonl" "$1" "$2" "${3:-}" <<'PY'
import json
import sys

path, method, url, needle = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4]
n = 0
try:
    with open(path, encoding="utf-8") as fh:
        for line in fh:
            line = line.strip()
            if not line:
                continue
            ev = json.loads(line)
            if ev.get("method") == method and ev.get("path") == url:
                if not needle or needle in json.dumps(ev):
                    n += 1
except OSError:
    pass
print(n)
PY
  }

  local failures_metric="" last_success="" events=""

  # --- Scenario 1: success path ---
  sc="success"
  selftest_fixture 2 "$OLD" "$PW" ""
  SC_CFG="{\"seed_tokens\":[\"$OLD\"],\"password\":\"$PW\",\"new_tokens\":[\"$NEW\"],\"loaded_token_file\":\"$ST/loaded.token\"}"
  selftest_run_scenario
  selftest_assert_eq "$sc" "rc" "$rc" "0"
  selftest_assert_eq "$sc" "token_file" "$(cat "$ST/prometheus.token")" "$NEW"
  selftest_assert_eq "$sc" "token_mode" "$(file_mode "$ST/prometheus.token")" "640"
  selftest_assert_eq "$sc" "prev_file" "$(cat "$TOKEN_PREV")" "$OLD"
  selftest_assert_eq "$sc" "loaded" "$(cat "$ST/loaded.token")" "$NEW"
  selftest_assert_file_contains "$sc" "state_result" "$STATE_FILE" "last_result=ok"
  selftest_assert_file_contains "$sc" "state_zero_fail" "$STATE_FILE" "consecutive_failures=0"
  selftest_assert_file_contains "$sc" "metric_success" "$TEXTFILE" "quant_prom_token_rotate_last_success_timestamp_seconds "
  selftest_assert_file_contains "$sc" "metric_failures" "$TEXTFILE" "quant_prom_token_rotate_consecutive_failures 0"
  selftest_assert_eq "$sc" "logout_seed" "$(selftest_count_events POST /api/auth/logout seed-1)" "1"
  selftest_assert_eq "$sc" "alert_count" "$(selftest_count_events POST /quant-alerts)" "0"
  selftest_assert_no_secret "$sc" "$out" "$OLD" "$NEW" "$PW" "$ALERTTOK"

  # --- Scenario 2: login failure leaves token untouched ---
  sc="login_fail"
  selftest_fixture 2 "$OLD" "$PW" ""
  printf '%s\n' "Wrong-Passw0rd" > "$ST/pass"
  chmod 600 "$ST/pass"
  SC_CFG="{\"seed_tokens\":[\"$OLD\"],\"password\":\"$PW\",\"new_tokens\":[\"$NEW\"],\"loaded_token_file\":\"$ST/loaded.token\"}"
  selftest_run_scenario
  if [ "$rc" = "0" ]; then selftest_fail "$sc" "rc_zero"; fi
  selftest_assert_eq "$sc" "token_unchanged" "$(cat "$ST/prometheus.token")" "$OLD"
  if [ -e "$TOKEN_PREV" ]; then selftest_fail "$sc" "prev_written_on_failure"; fi
  selftest_assert_file_contains "$sc" "state_fail1" "$STATE_FILE" "consecutive_failures=1"
  selftest_assert_file_contains "$sc" "metric_fail1" "$TEXTFILE" "quant_prom_token_rotate_consecutive_failures 1"
  selftest_assert_eq "$sc" "alert_failed" "$(selftest_count_events POST /quant-alerts QuantPromTokenRotateFailed)" "1"
  selftest_assert_eq "$sc" "no_logout" "$(selftest_count_events POST /api/auth/logout)" "0"
  selftest_assert_no_secret "$sc" "$out" "$OLD" "$NEW" "$PW" "Wrong-Passw0rd" "$ALERTTOK"

  # --- Scenario 3: post-login verify failure -> rollback + logout new + no prev ---
  sc="verify_fail_rollback"
  selftest_fixture 2 "$OLD" "$PW" ""
  SC_CFG="{\"seed_tokens\":[\"$OLD\"],\"password\":\"$PW\",\"new_tokens\":[\"$NEW\"],\"loaded_token_file\":\"$ST/loaded.token\",\"verify_status\":500}"
  selftest_run_scenario
  if [ "$rc" = "0" ]; then selftest_fail "$sc" "rc_zero"; fi
  selftest_assert_eq "$sc" "old_restored" "$(cat "$ST/prometheus.token")" "$OLD"
  if [ -e "$TOKEN_PREV" ]; then selftest_fail "$sc" "prev_written_on_failure"; fi
  selftest_assert_eq "$sc" "new_logged_out" "$(selftest_count_events POST /api/auth/logout issued-1)" "1"
  selftest_assert_file_contains "$sc" "state_fail1" "$STATE_FILE" "consecutive_failures=1"
  selftest_assert_eq "$sc" "alert_failed" "$(selftest_count_events POST /quant-alerts QuantPromTokenRotateFailed)" "1"
  selftest_assert_no_secret "$sc" "$out" "$OLD" "$NEW" "$PW" "$ALERTTOK"

  # --- Scenario 4: post-login target not up -> rollback + logout new ---
  sc="target_down_rollback"
  selftest_fixture 2 "$OLD" "$PW" ""
  SC_CFG="{\"seed_tokens\":[\"$OLD\"],\"password\":\"$PW\",\"new_tokens\":[\"$NEW\"],\"loaded_token_file\":\"$ST/loaded.token\",\"targets_force_down\":true}"
  selftest_run_scenario
  if [ "$rc" = "0" ]; then selftest_fail "$sc" "rc_zero"; fi
  selftest_assert_eq "$sc" "old_restored" "$(cat "$ST/prometheus.token")" "$OLD"
  if [ -e "$TOKEN_PREV" ]; then selftest_fail "$sc" "prev_written_on_failure"; fi
  selftest_assert_eq "$sc" "new_logged_out" "$(selftest_count_events POST /api/auth/logout issued-1)" "1"
  selftest_assert_file_contains "$sc" "state_fail1" "$STATE_FILE" "consecutive_failures=1"
  selftest_assert_no_secret "$sc" "$out" "$OLD" "$NEW" "$PW" "$ALERTTOK"

  # --- Scenario 5: logout-new failure counted twice + alert ---
  sc="logout_new_fail"
  selftest_fixture 2 "$OLD" "$PW" ""
  SC_CFG="{\"seed_tokens\":[\"$OLD\"],\"password\":\"$PW\",\"new_tokens\":[\"$NEW\"],\"loaded_token_file\":\"$ST/loaded.token\",\"verify_status\":500,\"logout_new_status\":500}"
  selftest_run_scenario
  if [ "$rc" = "0" ]; then selftest_fail "$sc" "rc_zero"; fi
  selftest_assert_eq "$sc" "old_restored" "$(cat "$ST/prometheus.token")" "$OLD"
  if [ -e "$TOKEN_PREV" ]; then selftest_fail "$sc" "prev_written_on_failure"; fi
  selftest_assert_file_contains "$sc" "state_fail2" "$STATE_FILE" "consecutive_failures=2"
  selftest_assert_file_contains "$sc" "metric_fail2" "$TEXTFILE" "quant_prom_token_rotate_consecutive_failures 2"
  selftest_assert_eq "$sc" "alert_logout_failed" "$(selftest_count_events POST /quant-alerts QuantPromTokenLogoutFailed)" "1"
  selftest_assert_eq "$sc" "logout_attempts" "$(selftest_count_events POST /api/auth/logout issued-1)" "2"
  selftest_assert_no_secret "$sc" "$out" "$OLD" "$NEW" "$PW" "$ALERTTOK"

  # --- Scenario 6: old-token logout failure -> new token stays active, no prev ---
  sc="logout_old_fail"
  selftest_fixture 2 "$OLD" "$PW" ""
  SC_CFG="{\"seed_tokens\":[\"$OLD\"],\"password\":\"$PW\",\"new_tokens\":[\"$NEW\"],\"loaded_token_file\":\"$ST/loaded.token\",\"logout_old_status\":500}"
  selftest_run_scenario
  if [ "$rc" = "0" ]; then selftest_fail "$sc" "rc_zero"; fi
  selftest_assert_eq "$sc" "new_active" "$(cat "$ST/prometheus.token")" "$NEW"
  if [ -e "$TOKEN_PREV" ]; then selftest_fail "$sc" "prev_written_before_old_logout"; fi
  selftest_assert_file_contains "$sc" "state_fail1" "$STATE_FILE" "consecutive_failures=1"
  selftest_assert_eq "$sc" "alert_logout_failed" "$(selftest_count_events POST /quant-alerts QuantPromTokenLogoutFailed)" "1"

  # --- Scenario 7: refusal on consecutive failures >= 3 (no login) ---
  sc="refuse_failures"
  selftest_fixture 2 "$OLD" "$PW" "consecutive_failures=3
last_success_epoch=1700000000
token_expires_epoch=1800000000
last_attempt_epoch=1700000100
last_result=fail
last_reason=x"
  SC_CFG="{\"seed_tokens\":[\"$OLD\"],\"password\":\"$PW\",\"new_tokens\":[\"$NEW\"],\"loaded_token_file\":\"$ST/loaded.token\"}"
  selftest_run_scenario
  selftest_assert_eq "$sc" "rc" "$rc" "3"
  selftest_assert_eq "$sc" "token_unchanged" "$(cat "$ST/prometheus.token")" "$OLD"
  selftest_assert_eq "$sc" "no_login" "$(selftest_count_events POST /api/auth/login)" "0"
  selftest_assert_eq "$sc" "alert_refused" "$(selftest_count_events POST /quant-alerts QuantPromTokenRotateRefused)" "1"
  selftest_assert_file_contains "$sc" "state_refused" "$STATE_FILE" "last_result=refused"
  case "$out" in *"PROM_TOKEN_ROTATE_RESULT=REFUSED"*) : ;; *) selftest_fail "$sc" "missing_refused_output" ;; esac
  if [ -e "$TOKEN_PREV" ]; then selftest_fail "$sc" "prev_written_on_refusal"; fi

  # --- Scenario 8: refusal when active sessions >= 6 ---
  sc="refuse_sessions"
  selftest_fixture 6 "$OLD" "$PW" ""
  SC_CFG="{\"seed_tokens\":[\"$OLD\"],\"password\":\"$PW\",\"new_tokens\":[\"$NEW\"],\"loaded_token_file\":\"$ST/loaded.token\"}"
  selftest_run_scenario
  selftest_assert_eq "$sc" "rc" "$rc" "3"
  selftest_assert_eq "$sc" "token_unchanged" "$(cat "$ST/prometheus.token")" "$OLD"
  selftest_assert_eq "$sc" "no_login" "$(selftest_count_events POST /api/auth/login)" "0"
  selftest_assert_eq "$sc" "alert_refused" "$(selftest_count_events POST /quant-alerts QuantPromTokenRotateRefused)" "1"
  case "$out" in *"reason=sessions_cap"*) : ;; *) selftest_fail "$sc" "missing_sessions_cap_reason" ;; esac

  # --- Scenario 9: bad password file mode refused ---
  sc="pass_perm"
  selftest_fixture 2 "$OLD" "$PW" ""
  chmod 644 "$ST/pass"
  SC_CFG="{\"seed_tokens\":[\"$OLD\"],\"password\":\"$PW\",\"new_tokens\":[\"$NEW\"],\"loaded_token_file\":\"$ST/loaded.token\"}"
  selftest_run_scenario
  if [ "$rc" = "0" ]; then selftest_fail "$sc" "rc_zero"; fi
  selftest_assert_eq "$sc" "token_unchanged" "$(cat "$ST/prometheus.token")" "$OLD"
  selftest_assert_eq "$sc" "no_login" "$(selftest_count_events POST /api/auth/login)" "0"
  selftest_assert_file_contains "$sc" "state_fail1" "$STATE_FILE" "consecutive_failures=1"
  selftest_assert_no_secret "$sc" "$out" "$OLD" "$NEW" "$PW" "$ALERTTOK"

  # --- Scenario 10: reload failed falls back to restart ---
  sc="reload_fallback_restart"
  selftest_fixture 2 "$OLD" "$PW" ""
  SC_CFG="{\"seed_tokens\":[\"$OLD\"],\"password\":\"$PW\",\"new_tokens\":[\"$NEW\"],\"loaded_token_file\":\"$ST/loaded.token\"}"
  export RELOAD_FAIL=1
  export RESTART_CMD="bash $ST/restart_ok.sh"
  selftest_run_scenario
  unset RELOAD_FAIL
  export RESTART_CMD="bash $ST/restart_fail.sh"
  selftest_assert_eq "$sc" "rc" "$rc" "0"
  selftest_assert_eq "$sc" "token_file" "$(cat "$ST/prometheus.token")" "$NEW"
  case "$out" in *"step=reload via=restart ok=1"*) : ;; *) selftest_fail "$sc" "restart_fallback_missing" ;; esac

  echo "ROTATE_SELFTEST_OK scenarios=${scenarios}"
  exit 0
}

if [ "$MODE" = "selftest" ]; then
  selftest_main
fi
main_run
