#!/usr/bin/env bash
# EVAL01-20261221 Guangzhou Alertmanager email notification renderer (owner decision #7).
# Default repo alertmanager.yml stays valid webhook-relay-only config; this script renders
# a production config that keeps both relay webhook receivers + inhibit_rules AND adds
# email_configs to 575160894@qq.com from root-only SMTP settings.
#
# SMTP prerequisites (NOT stored in this repo; owner supplies on the server):
#   /etc/quant/alert_smtp.env  0600 root:root (required keys, one KEY=VALUE per line):
#     SMTP_SMARTHOST=mail.example.com:587   (host:port, port 1-65535)
#     SMTP_FROM=ops-alerts@example.com
#     SMTP_USERNAME=ops-alerts@example.com
#     SMTP_PASSWORD=...                     (written to PASS_OUT_FILE 0600, never printed)
#   Optional comment lines start with '#'. Unknown keys are rejected.
#
# Apply flow (root only):
#   1. bash render_alertmanager_email.sh            # dry-run: render + validate only
#   2. bash render_alertmanager_email.sh --apply    # atomic write config + password file
#   3. bash render_alertmanager_email.sh --apply --restart  # also restart alertmanager
# Validation uses amtool check-config when available (AMTOOL_BIN override).
# Password file rendered as PASS_OUT_FILE (default /etc/quant/alertmanager_smtp.pass, mode 0600,
# owner PASS_OWNER default prometheus:prometheus so only root + the alertmanager service user
# can read it; the config references the path, never the secret value).
# Rendered output is deterministic/idempotent (unchanged files are not rewritten).
#
# Env overrides (for offline selftest/tests): TEMPLATE_FILE SMTP_ENV_FILE OUTPUT_FILE
#   PASS_OUT_FILE EMAIL_PASS_REF CONFIG_OWNER PASS_OWNER AMTOOL_BIN ALERT_RESTART_CMD
#   EMAIL_ALLOW_NONROOT RENDER_TMPDIR
#
# Usage: bash render_alertmanager_email.sh [--apply] [--restart] [--selftest]
#        bash render_alertmanager_email.sh --selftest
set -euo pipefail

SCRIPT_PATH="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/$(basename "${BASH_SOURCE[0]}")"
MODE="render"
APPLY=0
RESTART=0
for arg in "$@"; do
  case "$arg" in
    --apply) APPLY=1 ;;
    --restart) RESTART=1 ;;
    --selftest) MODE="selftest" ;;
    --help|-h) sed -n '2,29p' "$SCRIPT_PATH"; exit 0 ;;
    *) echo "EMAIL_RENDER_FAIL unknown_arg=$arg" >&2; exit 2 ;;
  esac
done

TEMPLATE_FILE="${TEMPLATE_FILE:-/opt/quant/deploy/gz-ubuntu/prometheus/alertmanager.yml}"
SMTP_ENV_FILE="${SMTP_ENV_FILE:-/etc/quant/alert_smtp.env}"
OUTPUT_FILE="${OUTPUT_FILE:-/etc/alertmanager/alertmanager.yml}"
PASS_OUT_FILE="${PASS_OUT_FILE:-/etc/quant/alertmanager_smtp.pass}"
EMAIL_PASS_REF="${EMAIL_PASS_REF:-/etc/quant/alertmanager_smtp.pass}"
CONFIG_OWNER="${CONFIG_OWNER-root:prometheus}"
PASS_OWNER="${PASS_OWNER-prometheus:prometheus}"
AMTOOL_BIN="${AMTOOL_BIN:-amtool}"
ALERT_RESTART_CMD="${ALERT_RESTART_CMD:-systemctl restart alertmanager.service}"
EMAIL_ALLOW_NONROOT="${EMAIL_ALLOW_NONROOT:-0}"
RENDER_TMPDIR="${RENDER_TMPDIR:-${TMPDIR:-/tmp}}"
RECIPIENT="575160894@qq.com"

file_mode() {
  stat -c %a "$1" 2>/dev/null || stat -f %Lp "$1" 2>/dev/null || echo "unknown"
}

set_owner() { # $1 path $2 owner[:group] (empty = skip)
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
  tmp="$(mktemp "$d/.alert-render.XXXXXX")" || return 1
  if ! cat "$src" > "$tmp"; then rm -f "$tmp"; return 1; fi
  chmod "$mode" "$tmp" || { rm -f "$tmp"; return 1; }
  set_owner "$tmp" "$owner" || { rm -f "$tmp"; return 1; }
  mv -f "$tmp" "$dst" || { rm -f "$tmp"; return 1; }
  return 0
}

files_equal() { # $1 $2
  [ -f "$1" ] && [ -f "$2" ] && cmp -s "$1" "$2"
}

render_files() { # $1 cfg_out $2 pass_out
  local cfg_out="$1" pass_out="$2"
  "$PYTHON_BIN_OR_PY3" - "$TEMPLATE_FILE" "$SMTP_ENV_FILE" "$cfg_out" "$pass_out" "$EMAIL_PASS_REF" "$RECIPIENT" <<'PY'
import re
import sys

tmpl_path, env_path, cfg_out, pass_out, pass_ref, recipient = sys.argv[1:7]
ALLOWED = {"SMTP_SMARTHOST", "SMTP_FROM", "SMTP_USERNAME", "SMTP_PASSWORD"}


def fail(reason):
    sys.stderr.write("EMAIL_RENDER_FAIL reason=" + reason + "\n")
    sys.exit(1)


try:
    with open(env_path, "r", encoding="utf-8") as fh:
        env_lines = fh.read().splitlines()
except Exception:
    fail("smtp_env_unreadable")

vals = {}
for raw in env_lines:
    line = raw.strip()
    if not line or line.startswith("#"):
        continue
    if "=" not in line:
        fail("smtp_env_line_format")
    key, val = line.split("=", 1)
    key = key.strip()
    val = val.strip()
    if key not in ALLOWED:
        fail("smtp_env_unknown_key")
    if key in vals:
        fail("smtp_env_duplicate_key")
    vals[key] = val

for req in ("SMTP_SMARTHOST", "SMTP_FROM", "SMTP_USERNAME", "SMTP_PASSWORD"):
    if not vals.get(req):
        fail("smtp_env_missing_" + req.lower())

smarthost = vals["SMTP_SMARTHOST"]
m_host = re.match(r"^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?:([0-9]{1,5})$", smarthost)
if not m_host:
    fail("smtp_smarthost_invalid")
port = int(m_host.group(2))
if port < 1 or port > 65535:
    fail("smtp_smarthost_port_invalid")

smtp_from = vals["SMTP_FROM"]
if not re.match(r"^[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$", smtp_from) or len(smtp_from) > 254:
    fail("smtp_from_invalid")

username = vals["SMTP_USERNAME"]
if not re.match(r"^[A-Za-z0-9._%+@-]{1,254}$", username):
    fail("smtp_username_invalid")

password = vals["SMTP_PASSWORD"]
if len(password) < 1 or len(password) > 512 or "\n" in password or "\r" in password or "\x00" in password:
    fail("smtp_password_invalid")

try:
    with open(tmpl_path, "r", encoding="utf-8") as fh:
        tmpl = fh.read()
except Exception:
    fail("template_unreadable")

lines = tmpl.splitlines()
if not any(re.match(r"^global:\s*$", l) for l in lines):
    fail("template_missing_global")
if not any(re.match(r"^inhibit_rules:\s*$", l) for l in lines):
    fail("template_missing_inhibit_rules")
if "http://127.0.0.1:9095/quant-alerts" not in tmpl:
    fail("template_missing_relay_webhook")

global_block = [
    "  smtp_smarthost: '%s'" % smarthost,
    "  smtp_from: '%s'" % smtp_from,
    "  smtp_auth_username: '%s'" % username,
    "  smtp_require_tls: true",
]

# Insert SMTP globals right after the global: line (before other global children is fine,
# YAML mapping order is irrelevant); keep existing global keys untouched.
out = []
i = 0
n = len(lines)
inserted_global = False
while i < n:
    line = lines[i]
    out.append(line)
    if not inserted_global and re.match(r"^global:\s*$", line):
        out.extend(global_block)
        inserted_global = True
    i += 1
lines = out
if not inserted_global:
    fail("template_global_insert_failed")

# Locate receivers section boundaries.
rec_start = None
rec_end = len(lines)
for idx, line in enumerate(lines):
    if re.match(r"^receivers:\s*$", line):
        rec_start = idx
        for j in range(idx + 1, len(lines)):
            if lines[j] and not lines[j].startswith(" ") and lines[j].rstrip().endswith(":"):
                rec_end = j
                break
        break
if rec_start is None:
    fail("template_missing_receivers")

# Find receiver entries within the receivers section.
entries = []
for idx in range(rec_start + 1, rec_end):
    m = re.match(r"^(\s*)-\s+name:\s*['\"]?([A-Za-z0-9_-]+)['\"]?\s*$", lines[idx])
    if m:
        entries.append((idx, len(m.group(1)), m.group(2)))
if not entries:
    fail("template_no_receivers")

email_block = [
    "    email_configs:",
    "      - to: '%s'" % recipient,
    "        send_resolved: true",
    "        auth_password_file: '%s'" % pass_ref,
    "        require_tls: true",
]

wanted = {"critical", "default"}
found = set()
new_lines = []
pos = 0
for k, (idx, indent, name) in enumerate(entries):
    block_end = entries[k + 1][0] if k + 1 < len(entries) else rec_end
    new_lines.extend(lines[pos:block_end])
    if name in wanted:
        if indent == 2:
            new_lines.extend(email_block)
            found.add(name)
        else:
            fail("receiver_indent_unexpected")
    pos = block_end
new_lines.extend(lines[pos:])
if found != wanted:
    fail("template_missing_critical_or_default_receiver")

rendered = "\n".join(new_lines) + "\n"
header = (
    "# Rendered by render_alertmanager_email.sh from repo template + root-only SMTP env.\n"
    "# Contains file references only (no secrets); regenerate atomically instead of editing.\n"
)
rendered = header + rendered
for need in (
    "email_configs:",
    "to: '%s'" % recipient,
    "auth_password_file: '%s'" % pass_ref,
    "require_tls: true",
    "smtp_require_tls: true",
    "inhibit_rules:",
    "http://127.0.0.1:9095/quant-alerts",
):
    if need not in rendered:
        fail("rendered_missing_expected_token")

try:
    with open(cfg_out, "w", encoding="utf-8") as fh:
        fh.write(rendered)
    with open(pass_out, "w", encoding="utf-8") as fh:
        fh.write(password)
except Exception:
    fail("render_write_failed")
PY
}

config_validate() { # $1 rendered config path
  local cfg="$1"
  if [ -n "$AMTOOL_BIN" ] && command -v "$AMTOOL_BIN" >/dev/null 2>&1; then
    if ! "$AMTOOL_BIN" check-config "$cfg" >/dev/null 2>&1; then
      echo "EMAIL_RENDER_FAIL reason=amtool_check_config_failed" >&2
      return 1
    fi
    echo "EMAIL_RENDER_AMTOOL=OK"
  else
    echo "EMAIL_RENDER_AMTOOL=SKIP"
  fi
  return 0
}

PYTHON_BIN_OR_PY3="${PYTHON_BIN:-python3}"
RENDER_TMPD=""

render_main() {
  umask 077
  if [ "$(id -u)" != "0" ] && [ "$EMAIL_ALLOW_NONROOT" != "1" ]; then
    echo "EMAIL_RENDER_FAIL reason=not_root" >&2
    exit 2
  fi
  if [ ! -f "$TEMPLATE_FILE" ] || [ ! -s "$TEMPLATE_FILE" ]; then
    echo "EMAIL_RENDER_FAIL reason=template_missing" >&2
    exit 1
  fi
  if [ ! -f "$SMTP_ENV_FILE" ] || [ ! -s "$SMTP_ENV_FILE" ]; then
    echo "EMAIL_RENDER_FAIL reason=smtp_env_missing" >&2
    exit 1
  fi
  local emode
  emode="$(file_mode "$SMTP_ENV_FILE")"
  if [ "$emode" != "600" ]; then
    echo "EMAIL_RENDER_FAIL reason=smtp_env_mode_not_0600" >&2
    exit 1
  fi
  local tmpd cfg_tmp pass_tmp
  if ! tmpd="$(mktemp -d "$RENDER_TMPDIR/alert-email-render.XXXXXX")"; then
    echo "EMAIL_RENDER_FAIL reason=mktemp_failed" >&2
    exit 1
  fi
  RENDER_TMPD="$tmpd"
  trap 'rm -rf "$RENDER_TMPD"' EXIT
  chmod 700 "$tmpd" || true
  cfg_tmp="$tmpd/alertmanager.yml"
  pass_tmp="$tmpd/alertmanager_smtp.pass"
  if ! render_files "$cfg_tmp" "$pass_tmp"; then
    exit 1
  fi
  chmod 0600 "$pass_tmp" "$cfg_tmp" 2>/dev/null || true
  if ! config_validate "$cfg_tmp"; then
    exit 1
  fi
  if [ "$APPLY" != "1" ]; then
    echo "EMAIL_RENDER_DRY_RUN=OK template=$TEMPLATE_FILE smtp_env=$SMTP_ENV_FILE output=$OUTPUT_FILE recipient=$RECIPIENT"
    exit 0
  fi
  local pass_changed=1 cfg_changed=1
  if files_equal "$pass_tmp" "$PASS_OUT_FILE"; then pass_changed=0; fi
  if files_equal "$cfg_tmp" "$OUTPUT_FILE"; then cfg_changed=0; fi
  if [ "$pass_changed" = "1" ]; then
    if ! install_file_atomic "$pass_tmp" "$PASS_OUT_FILE" 0600 "$PASS_OWNER"; then
      echo "EMAIL_RENDER_FAIL reason=pass_write_failed" >&2
      exit 1
    fi
  fi
  if [ "$cfg_changed" = "1" ]; then
    if ! install_file_atomic "$cfg_tmp" "$OUTPUT_FILE" 0640 "$CONFIG_OWNER"; then
      echo "EMAIL_RENDER_FAIL reason=config_write_failed" >&2
      exit 1
    fi
  fi
  if [ "$RESTART" = "1" ]; then
    if sh -c "$ALERT_RESTART_CMD" >/dev/null 2>&1; then
      echo "EMAIL_RENDER_RESTART=OK"
    else
      echo "EMAIL_RENDER_FAIL reason=alertmanager_restart_failed" >&2
      exit 1
    fi
  fi
  echo "EMAIL_RENDER_OK recipient=$RECIPIENT webhook_preserved=1 email_configs_added=2 pass_changed=$pass_changed config_changed=$cfg_changed"
}

selftest_fail() {
  echo "EMAIL_RENDER_SELFTEST_FAIL scenario=$1 reason=$2"
  exit 1
}

selftest_main() {
  local ST
  ST="$(mktemp -d "$RENDER_TMPDIR/alert-email-selftest.XXXXXX")" || { echo "EMAIL_RENDER_SELFTEST_FAIL scenario=setup reason=mktemp"; exit 1; }
  trap 'rm -rf "$ST"' EXIT
  cp "$SCRIPT_PATH" "$ST/render.sh"
  local tmpl="${TEMPLATE_FILE_OVERRIDE:-}"
  if [ -z "$tmpl" ]; then
    local here
    here="$(cd "$(dirname "$SCRIPT_PATH")" && pwd)"
    tmpl="$here/alertmanager.yml"
  fi
  if [ ! -f "$tmpl" ]; then
    selftest_fail "setup" "template_missing"
  fi
  local PW="SelftestSmtpPass-Only-1"
  local scenarios=0

  selftest_env() { # $1 smarthost $2 from $3 user $4 pass
    printf 'SMTP_SMARTHOST=%s\nSMTP_FROM=%s\nSMTP_USERNAME=%s\nSMTP_PASSWORD=%s\n' "$1" "$2" "$3" "$4" > "$ST/smtp.env"
    chmod 600 "$ST/smtp.env"
  }

  selftest_run() { # uses local env exported by caller
    local out rc
    out="$(bash "$SCRIPT_PATH" "$@" 2>&1)" && rc=0 || rc=$?
    SELFTEST_OUT="$out"
    SELFTEST_RC="$rc"
    scenarios=$((scenarios + 1))
  }

  export EMAIL_ALLOW_NONROOT=1 CONFIG_OWNER="" PASS_OWNER="" AMTOOL_BIN=""
  export TEMPLATE_FILE="$tmpl"
  export SMTP_ENV_FILE="$ST/smtp.env"
  export OUTPUT_FILE="$ST/out/alertmanager.yml"
  export PASS_OUT_FILE="$ST/out/alertmanager_smtp.pass"
  export EMAIL_PASS_REF="$ST/out/alertmanager_smtp.pass"

  # 1) dry-run: renders + validates but writes nothing
  selftest_env "smtp.example.com:587" "ops@example.com" "ops@example.com" "$PW"
  selftest_run
  if [ "$SELFTEST_RC" != "0" ]; then selftest_fail "dry_run" "rc_${SELFTEST_RC}"; fi
  case "$SELFTEST_OUT" in *"EMAIL_RENDER_DRY_RUN=OK"*) : ;; *) selftest_fail "dry_run" "missing_dry_run_marker" ;; esac
  if [ -e "$OUTPUT_FILE" ] || [ -e "$PASS_OUT_FILE" ]; then selftest_fail "dry_run" "wrote_files_in_dry_run"; fi
  case "$SELFTEST_OUT" in *"$PW"*) selftest_fail "dry_run" "password_leaked" ;; esac

  # 2) apply: writes config + 0600 password, keeps relay/inhibit, adds recipient twice
  selftest_run --apply
  if [ "$SELFTEST_RC" != "0" ]; then selftest_fail "apply" "rc_${SELFTEST_RC}"; fi
  case "$SELFTEST_OUT" in *"EMAIL_RENDER_OK"*) : ;; *) selftest_fail "apply" "missing_ok_marker" ;; esac
  case "$SELFTEST_OUT" in *"$PW"*) selftest_fail "apply" "password_leaked" ;; esac
  if [ "$(file_mode "$PASS_OUT_FILE")" != "600" ]; then selftest_fail "apply" "pass_mode"; fi
  if [ "$(file_mode "$OUTPUT_FILE")" != "640" ]; then selftest_fail "apply" "config_mode"; fi
  if [ "$(cat "$PASS_OUT_FILE")" != "$PW" ]; then selftest_fail "apply" "pass_content"; fi
  local count_to count_email count_webhook
  count_to="$(grep -c -F "to: '575160894@qq.com'" "$OUTPUT_FILE" || true)"
  if [ "$count_to" != "2" ]; then selftest_fail "apply" "recipient_count_${count_to}"; fi
  count_email="$(grep -c -F "email_configs:" "$OUTPUT_FILE" || true)"
  if [ "$count_email" != "2" ]; then selftest_fail "apply" "email_configs_count_${count_email}"; fi
  count_webhook="$(grep -c -F "credentials_file: /etc/quant/alert_webhook.token" "$OUTPUT_FILE" || true)"
  if [ "$count_webhook" != "2" ]; then selftest_fail "apply" "webhook_receivers_lost"; fi
  if grep -Fq "$PW" "$OUTPUT_FILE"; then selftest_fail "apply" "password_in_config"; fi
  for tok in "inhibit_rules:" "require_tls: true" "smtp_require_tls: true" "auth_password_file: '"; do
    if ! grep -Fq -- "$tok" "$OUTPUT_FILE"; then selftest_fail "apply" "missing_${tok}"; fi
  done

  # 3) idempotent second apply reports unchanged for both files
  selftest_run --apply
  if [ "$SELFTEST_RC" != "0" ]; then selftest_fail "idempotent" "rc_${SELFTEST_RC}"; fi
  case "$SELFTEST_OUT" in *"pass_changed=0 config_changed=0"*) : ;; *) selftest_fail "idempotent" "files_rewritten" ;; esac

  # 4) env file mode not 0600 refused
  selftest_env "smtp.example.com:587" "ops@example.com" "ops@example.com" "$PW"
  chmod 644 "$SMTP_ENV_FILE"
  rm -rf "$ST/out"
  selftest_run --apply
  if [ "$SELFTEST_RC" = "0" ]; then selftest_fail "env_mode" "rc_zero"; fi
  if [ -e "$OUTPUT_FILE" ]; then selftest_fail "env_mode" "wrote_output"; fi
  chmod 600 "$SMTP_ENV_FILE"

  # 5) invalid smarthost refused without leaking password
  selftest_env "bad host" "ops@example.com" "ops@example.com" "$PW"
  rm -rf "$ST/out"
  selftest_run --apply
  if [ "$SELFTEST_RC" = "0" ]; then selftest_fail "bad_smarthost" "rc_zero"; fi
  if [ -e "$OUTPUT_FILE" ]; then selftest_fail "bad_smarthost" "wrote_output"; fi
  case "$SELFTEST_OUT" in *"$PW"*) selftest_fail "bad_smarthost" "password_leaked" ;; esac

  # 6) missing password key refused
  printf 'SMTP_SMARTHOST=smtp.example.com:587\nSMTP_FROM=ops@example.com\nSMTP_USERNAME=ops@example.com\n' > "$SMTP_ENV_FILE"
  chmod 600 "$SMTP_ENV_FILE"
  rm -rf "$ST/out"
  selftest_run --apply
  if [ "$SELFTEST_RC" = "0" ]; then selftest_fail "missing_key" "rc_zero"; fi
  if [ -e "$OUTPUT_FILE" ]; then selftest_fail "missing_key" "wrote_output"; fi

  # 7) unknown key rejected; 8) amtool failure blocks apply; 9) amtool success + restart hook
  selftest_env "smtp.example.com:587" "ops@example.com" "ops@example.com" "$PW"
  printf 'EXTRA_SECRET=1\n' >> "$SMTP_ENV_FILE"
  rm -rf "$ST/out"
  selftest_run --apply
  if [ "$SELFTEST_RC" = "0" ]; then selftest_fail "unknown_key" "rc_zero"; fi
  selftest_env "smtp.example.com:587" "ops@example.com" "ops@example.com" "$PW"
  cat > "$ST/amtool_fail.sh" <<'AM'
#!/usr/bin/env bash
exit 1
AM
  cat > "$ST/amtool_ok.sh" <<'AM'
#!/usr/bin/env bash
if [ "$1" != "check-config" ]; then exit 2; fi
grep -Fq "email_configs:" "$2" || exit 3
grep -Fq "575160894@qq.com" "$2" || exit 4
exit 0
AM
  cat > "$ST/restart_mark.sh" <<'AM'
#!/usr/bin/env bash
echo restarted >> "$RESTART_MARK_FILE"
exit 0
AM
  chmod +x "$ST/amtool_fail.sh" "$ST/amtool_ok.sh" "$ST/restart_mark.sh"
  export AMTOOL_BIN="$ST/amtool_fail.sh"
  rm -rf "$ST/out"
  selftest_run --apply
  if [ "$SELFTEST_RC" = "0" ]; then selftest_fail "amtool_fail" "rc_zero"; fi
  if [ -e "$OUTPUT_FILE" ]; then selftest_fail "amtool_fail" "wrote_output"; fi
  export AMTOOL_BIN="$ST/amtool_ok.sh"
  export ALERT_RESTART_CMD="bash $ST/restart_mark.sh"
  export RESTART_MARK_FILE="$ST/restart.mark"
  selftest_run --apply --restart
  if [ "$SELFTEST_RC" != "0" ]; then selftest_fail "amtool_ok" "rc_${SELFTEST_RC}"; fi
  case "$SELFTEST_OUT" in *"EMAIL_RENDER_AMTOOL=OK"*"EMAIL_RENDER_RESTART=OK"*) : ;; *) selftest_fail "amtool_ok" "missing_markers" ;; esac
  if [ ! -f "$ST/restart.mark" ]; then selftest_fail "amtool_ok" "restart_not_called"; fi

  echo "EMAIL_RENDER_SELFTEST_OK scenarios=${scenarios}"
  exit 0
}

if [ "$MODE" = "selftest" ]; then
  selftest_main
fi
render_main
