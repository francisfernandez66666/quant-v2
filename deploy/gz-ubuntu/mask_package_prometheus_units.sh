#!/usr/bin/env bash
# EVAL01-20261221 Guangzhou: mask package-default Prometheus units (owner decision #9, ASCII).
#
# Purpose: prevent accidental start of Debian/Ubuntu package units that duplicate our
# self-installed units in /etc/systemd/system. Only package-exclusive units are masked:
#   prometheus-alertmanager.service
#   prometheus-node-exporter.service
#   prometheus-node-exporter-{apt,ipmitool-sensor,mellanox-hca-temp,nvme,smartmon}.service
#   prometheus-node-exporter-{apt,ipmitool-sensor,mellanox-hca-temp,nvme,smartmon}.timer
#
# NEVER masked (self-installed in /etc/systemd/system):
#   prometheus.service, alertmanager.service, node_exporter.service
# NEVER masked (distro package unit + Quant drop-in under /etc/systemd/system/*.d,
# active FragmentPath stays /usr/lib/systemd/system/):
#   prometheus-blackbox-exporter.service
# Note: the distro package also ships /usr/lib/systemd/system/prometheus.service with the
# SAME name as our /etc/systemd/system/prometheus.service override; mask only creates
# /etc/systemd/system/<unit> -> /dev/null so touching prometheus.service here would destroy
# the active self-installed unit. Safety: before any mask, this script verifies each
# self-installed unit's FragmentPath == /etc/systemd/system/<unit> (via systemctl show),
# and for the package-owned blackbox unit that it is not masked and resolves to a real
# unit file; any mismatch aborts with no changes. A candidate unit that already exists as a real file
# under /etc/systemd/system is skipped (collision), never overwritten/masked.
#
# Repo-side sync (no docs edit): copy this file next to the other units under
# /opt/quant/deploy/gz-ubuntu/ and run from there on Guangzhou:
#   sudo bash /opt/quant/deploy/gz-ubuntu/mask_package_prometheus_units.sh --dry-run
#   sudo bash /opt/quant/deploy/gz-ubuntu/mask_package_prometheus_units.sh
# Idempotent: already-masked units are skipped. Then confirm:
#   systemctl show -p FragmentPath --value prometheus.service
#   systemctl is-enabled prometheus-alertmanager.service prometheus-node-exporter.service
#   -> expected "masked" for package units; active self-installed units unaffected.
#
# Env overrides (selftest/tests): SYSTEMD_ETC_DIR SYSTEMD_LIB_DIR SYSTEMCTL_BIN
#   MASK_ALLOW_NONROOT NEGATIVE_CASES_DISABLED (unused; reserved)
# Usage: bash mask_package_prometheus_units.sh [--dry-run] [--selftest]
set -euo pipefail

SCRIPT_PATH="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/$(basename "${BASH_SOURCE[0]}")"
DRY_RUN=0
MODE="apply"
for arg in "$@"; do
  case "$arg" in
    --dry-run) DRY_RUN=1 ;;
    --apply) DRY_RUN=0 ;;
    --selftest) MODE="selftest" ;;
    --help|-h) sed -n '2,34p' "$SCRIPT_PATH"; exit 0 ;;
    *) echo "MASK_REFUSED unknown_arg=$arg" >&2; exit 2 ;;
  esac
done

SYSTEMD_ETC_DIR="${SYSTEMD_ETC_DIR:-/etc/systemd/system}"
SYSTEMD_LIB_DIR="${SYSTEMD_LIB_DIR:-/usr/lib/systemd/system}"
SYSTEMCTL_BIN="${SYSTEMCTL_BIN:-systemctl}"
MASK_ALLOW_NONROOT="${MASK_ALLOW_NONROOT:-0}"

RESERVED_UNITS="
prometheus.service
alertmanager.service
node_exporter.service
prometheus-blackbox-exporter.service
"

CANDIDATE_UNITS="
prometheus-alertmanager.service
prometheus-node-exporter.service
prometheus-node-exporter-apt.service
prometheus-node-exporter-apt.timer
prometheus-node-exporter-ipmitool-sensor.service
prometheus-node-exporter-ipmitool-sensor.timer
prometheus-node-exporter-mellanox-hca-temp.service
prometheus-node-exporter-mellanox-hca-temp.timer
prometheus-node-exporter-nvme.service
prometheus-node-exporter-nvme.timer
prometheus-node-exporter-smartmon.service
prometheus-node-exporter-smartmon.timer
"

list_has() { # $1 newline list $2 token
  local list="$1" tok="$2" item
  for item in $list; do
    if [ "$item" = "$tok" ]; then return 0; fi
  done
  return 1
}

is_masked_link() { # $1 unit
  local p="$SYSTEMD_ETC_DIR/$1"
  [ -L "$p" ] && [ "$(readlink "$p" 2>/dev/null || true)" = "/dev/null" ]
}

fragment_path() { # $1 unit
  "$SYSTEMCTL_BIN" show -p FragmentPath --value "$1" 2>/dev/null | head -n 1 | tr -d '\r'
}

verify_self_installed() {
  local unit p frag expected bad=0
  for unit in $RESERVED_UNITS; do
    p="$SYSTEMD_ETC_DIR/$unit"
    if [ "$unit" = "prometheus-blackbox-exporter.service" ]; then
      if [ -L "$p" ]; then
        echo "MASK_ERROR unit=$unit reason=reserved_unit_symlink path=$p" >&2
        bad=1
        continue
      fi
      frag="$(fragment_path "$unit")"
      if [ -z "$frag" ] || [ "$frag" = "/dev/null" ]; then
        echo "MASK_ERROR unit=$unit reason=reserved_unit_unresolved fragment=${frag:-empty}" >&2
        bad=1
        continue
      fi
      if [ -e "$p" ] && [ "$frag" != "$p" ]; then
        echo "MASK_ERROR unit=$unit reason=self_installed_fragment_mismatch fragment=$frag expected=$p" >&2
        bad=1
      fi
      continue
    fi
    expected="$SYSTEMD_ETC_DIR/$unit"
    if [ ! -f "$p" ] || [ -L "$p" ]; then
      echo "MASK_ERROR unit=$unit reason=self_installed_missing_or_symlink path=$p" >&2
      bad=1
      continue
    fi
    frag="$(fragment_path "$unit")"
    if [ "$frag" != "$expected" ]; then
      echo "MASK_ERROR unit=$unit reason=self_installed_fragment_mismatch fragment=$frag expected=$expected" >&2
      bad=1
    fi
  done
  if [ "$bad" != "0" ]; then
    echo "MASK_RESULT=FAIL reason=self_installed_fragment"
    return 1
  fi
  return 0
}

run_apply() {
  if [ "$(id -u)" != "0" ] && [ "$MASK_ALLOW_NONROOT" != "1" ]; then
    echo "MASK_REFUSED reason=not_root" >&2
    exit 2
  fi
  local unit san
  for san in $CANDIDATE_UNITS; do
    if list_has "$RESERVED_UNITS" "$san"; then
      echo "MASK_RESULT=FAIL reason=internal_reserved_in_candidates unit=$san"
      exit 1
    fi
  done
  if ! verify_self_installed; then
    exit 1
  fi
  local applied=0 already=0 skipped=0 planned=0 failed=0
  local plan_units=""
  for unit in $CANDIDATE_UNITS; do
    if is_masked_link "$unit"; then
      echo "MASK_ACTION unit=$unit action=already_masked"
      already=$((already + 1))
      continue
    fi
    if [ -e "$SYSTEMD_ETC_DIR/$unit" ]; then
      echo "MASK_ACTION unit=$unit action=skip_collision reason=exists_in_etc"
      skipped=$((skipped + 1))
      continue
    fi
    if [ ! -f "$SYSTEMD_LIB_DIR/$unit" ]; then
      echo "MASK_ACTION unit=$unit action=skip_absent"
      skipped=$((skipped + 1))
      continue
    fi
    if [ "$DRY_RUN" = "1" ]; then
      echo "MASK_ACTION unit=$unit action=would_mask source=$SYSTEMD_LIB_DIR/$unit"
      planned=$((planned + 1))
    else
      plan_units="$plan_units $unit"
    fi
  done
  if [ "$DRY_RUN" = "1" ]; then
    echo "MASK_DRY_RUN=OK planned=$planned already_masked=$already skipped=$skipped"
    exit 0
  fi
  for unit in $plan_units; do
    if "$SYSTEMCTL_BIN" mask "$unit" >/dev/null 2>&1 && is_masked_link "$unit"; then
      echo "MASK_ACTION unit=$unit action=masked"
      applied=$((applied + 1))
    else
      echo "MASK_ACTION unit=$unit action=mask_failed"
      failed=$((failed + 1))
    fi
  done
  if [ "$applied" -gt 0 ] || [ "$already" -gt 0 ]; then
    if ! "$SYSTEMCTL_BIN" daemon-reload >/dev/null 2>&1; then
      echo "MASK_ERROR reason=daemon_reload_failed"
      failed=$((failed + 1))
    fi
  fi
  if [ "$failed" != "0" ]; then
    echo "MASK_RESULT=FAIL reason=mask_or_reload_failed applied=$applied failed=$failed"
    exit 1
  fi
  echo "MASK_RESULT=OK applied=$applied already_masked=$already skipped=$skipped dry_run=0"
  exit 0
}

selftest_fail() {
  echo "MASK_SELFTEST_FAIL scenario=$1 reason=$2"
  exit 1
}

selftest_main() {
  local ST
  ST="$(mktemp -d "${TMPDIR:-/tmp}/mask-selftest.XXXXXX")" || { echo "MASK_SELFTEST_FAIL scenario=setup reason=mktemp"; exit 1; }
  trap 'rm -rf "$ST"' EXIT

  cat > "$ST/systemctl_stub.sh" <<'STUB'
#!/usr/bin/env bash
set -eu
cmd="${1:-}"
shift || true
case "$cmd" in
  show)
    unit=""
    for a in "$@"; do
      case "$a" in
        -p|--property|--value) ;;
        *) unit="$a" ;;
      esac
    done
    if [ -n "${STUB_FRAGMENT_OVERRIDE_FILE:-}" ] && [ -f "$STUB_FRAGMENT_OVERRIDE_FILE" ]; then
      line="$(grep -E "^${unit}=" "$STUB_FRAGMENT_OVERRIDE_FILE" | head -n 1 || true)"
      if [ -n "$line" ]; then
        printf '%s\n' "${line#*=}"
        exit 0
      fi
    fi
    etc="${SYSTEMD_ETC_DIR:?}"
    lib="${SYSTEMD_LIB_DIR:?}"
    if [ -L "$etc/$unit" ]; then
      printf '/dev/null\n'
    elif [ -e "$etc/$unit" ]; then
      printf '%s\n' "$etc/$unit"
    elif [ -f "$lib/$unit" ]; then
      printf '%s\n' "$lib/$unit"
    else
      printf '\n'
    fi
    ;;
  mask)
    for unit in "$@"; do
      if [ -e "$SYSTEMD_ETC_DIR/$unit" ] && [ ! -L "$SYSTEMD_ETC_DIR/$unit" ]; then
        echo "mask stub: exists $unit" >&2
        exit 1
      fi
      ln -sfn /dev/null "$SYSTEMD_ETC_DIR/$unit"
      printf '%s\n' "$unit" >> "${STUB_MASK_LOG:?}"
    done
    ;;
  daemon-reload)
    printf 'daemon-reload\n' >> "${STUB_MASK_LOG:?}"
    ;;
  *)
    echo "mask stub: unsupported $cmd" >&2
    exit 2
    ;;
esac
STUB
  chmod +x "$ST/systemctl_stub.sh"

  local etc lib log over
  etc="$ST/etc-systemd"
  lib="$ST/lib-systemd"
  log="$ST/actions.log"
  over="$ST/fragment_override.txt"
  OPEN="$ST/unit-file-open"
  printf '[Unit]\nDescription=fixture\n' > "$OPEN"

  selftest_fixture() {
    rm -rf "$etc" "$lib" "$log" "$over"
    mkdir -p "$etc" "$lib"
    : > "$log"
    printf '%s' "$OPEN" > "$lib/prometheus.service"
    printf '%s' "$OPEN" > "$lib/prometheus-alertmanager.service"
    printf '%s' "$OPEN" > "$lib/alertmanager.service"
    printf '%s' "$OPEN" > "$lib/prometheus-node-exporter.service"
    printf '%s' "$OPEN" > "$lib/node_exporter.service"
    printf '%s' "$OPEN" > "$lib/prometheus-blackbox-exporter.service"
    local u
    for u in prometheus.service alertmanager.service node_exporter.service; do
      printf '# self-installed %s\n' "$u" > "$etc/$u"
    done
    # Production blackbox is package-owned (/usr/lib) with a Quant drop-in, not an /etc unit file.
    for u in prometheus-node-exporter-apt.service prometheus-node-exporter-apt.timer \
             prometheus-node-exporter-ipmitool-sensor.service prometheus-node-exporter-ipmitool-sensor.timer \
             prometheus-node-exporter-mellanox-hca-temp.service prometheus-node-exporter-mellanox-hca-temp.timer \
             prometheus-node-exporter-nvme.service prometheus-node-exporter-nvme.timer \
             prometheus-node-exporter-smartmon.service prometheus-node-exporter-smartmon.timer; do
      printf '%s' "$OPEN" > "$lib/$u"
    done
  }

  export MASK_ALLOW_NONROOT=1 SYSTEMD_ETC_DIR="$etc" SYSTEMD_LIB_DIR="$lib"
  export SYSTEMCTL_BIN="$ST/systemctl_stub.sh" STUB_MASK_LOG="$log"
  export STUB_FRAGMENT_OVERRIDE_FILE="$over"

  local out rc scenarios=0

  run_args() {
    out="$(bash "$SCRIPT_PATH" "$@" 2>&1)" && rc=0 || rc=$?
    scenarios=$((scenarios + 1))
  }

  # 1) dry-run plans all 12 package units, writes no symlink
  selftest_fixture
  run_args --dry-run
  if [ "$rc" != "0" ]; then selftest_fail "dry_run" "rc_${rc}"; fi
  case "$out" in *"MASK_DRY_RUN=OK planned=12"*) : ;; *) selftest_fail "dry_run" "planned_not_12" ;; esac
  if [ -e "$etc/prometheus-alertmanager.service" ]; then selftest_fail "dry_run" "masked_in_dry_run"; fi
  if [ -s "$log" ]; then selftest_fail "dry_run" "systemctl_mutated_in_dry_run"; fi

  # 2) apply masks only package-exclusive units; reserved self-installed untouched
  selftest_fixture
  run_args
  if [ "$rc" != "0" ]; then selftest_fail "apply" "rc_${rc}"; fi
  case "$out" in *"MASK_RESULT=OK applied=12 already_masked=0"*) : ;; *) selftest_fail "apply" "unexpected_summary" ;; esac
  local u
  for u in prometheus.service alertmanager.service node_exporter.service; do
    if [ -L "$etc/$u" ]; then selftest_fail "apply" "reserved_masked_${u}"; fi
    if [ ! -f "$etc/$u" ]; then selftest_fail "apply" "reserved_file_lost_${u}"; fi
  done
  if [ -L "$etc/prometheus-blackbox-exporter.service" ]; then selftest_fail "apply" "blackbox_masked_link"; fi
  if [ ! -f "$lib/prometheus-blackbox-exporter.service" ]; then selftest_fail "apply" "blackbox_lib_unit_lost"; fi
  for u in prometheus-alertmanager.service prometheus-node-exporter.service \
           prometheus-node-exporter-apt.service prometheus-node-exporter-apt.timer \
           prometheus-node-exporter-smartmon.service prometheus-node-exporter-smartmon.timer; do
    if ! { [ -L "$etc/$u" ] && [ "$(readlink "$etc/$u")" = "/dev/null" ]; }; then
      selftest_fail "apply" "not_masked_${u}"
    fi
  done
  if ! grep -Fq "daemon-reload" "$log"; then selftest_fail "apply" "no_daemon_reload"; fi

  # 3) idempotent second run: nothing new applied
  run_args
  if [ "$rc" != "0" ]; then selftest_fail "idempotent" "rc_${rc}"; fi
  case "$out" in *"MASK_RESULT=OK applied=0 already_masked=12"*) : ;; *) selftest_fail "idempotent" "second_run_reapplied" ;; esac

  # 4) negative: FragmentPath of prometheus.service resolves to package path -> abort, no changes
  selftest_fixture
  printf 'prometheus.service=%s\n' "$lib/prometheus.service" > "$over"
  run_args
  if [ "$rc" = "0" ]; then selftest_fail "fragment_mismatch" "rc_zero"; fi
  case "$out" in *"MASK_RESULT=FAIL reason=self_installed_fragment"*) : ;; *) selftest_fail "fragment_mismatch" "missing_fail_marker" ;; esac
  if [ -s "$log" ]; then selftest_fail "fragment_mismatch" "masked_after_mismatch"; fi
  if [ -e "$etc/prometheus-alertmanager.service" ] || [ -L "$etc/prometheus-alertmanager.service" ]; then
    selftest_fail "fragment_mismatch" "symlink_created_after_mismatch"
  fi

  # 5) collision: /etc unit with same name as candidate is skipped, never masked
  selftest_fixture
  printf '# self-installed shadow\n' > "$etc/prometheus-alertmanager.service"
  run_args
  if [ "$rc" != "0" ]; then selftest_fail "collision" "rc_${rc}"; fi
  case "$out" in *"MASK_ACTION unit=prometheus-alertmanager.service action=skip_collision"*) : ;; *) selftest_fail "collision" "not_skipped" ;; esac
  if [ -L "$etc/prometheus-alertmanager.service" ]; then selftest_fail "collision" "overwrote_collision"; fi
  case "$out" in *"MASK_RESULT=OK applied=11"*) : ;; *) selftest_fail "collision" "unexpected_applied_count" ;; esac

  # 6) absent package sub-unit is skipped safely
  selftest_fixture
  rm -f "$lib/prometheus-node-exporter-ipmitool-sensor.timer"
  run_args
  if [ "$rc" != "0" ]; then selftest_fail "absent" "rc_${rc}"; fi
  case "$out" in *"MASK_ACTION unit=prometheus-node-exporter-ipmitool-sensor.timer action=skip_absent"*) : ;; *) selftest_fail "absent" "not_skipped" ;; esac
  case "$out" in *"MASK_RESULT=OK applied=11"*) : ;; *) selftest_fail "absent" "unexpected_applied_count" ;; esac

  # 7) missing self-installed prometheus.service aborts before masking
  selftest_fixture
  rm -f "$etc/prometheus.service"
  run_args
  if [ "$rc" = "0" ]; then selftest_fail "missing_self_unit" "rc_zero"; fi
  if [ -s "$log" ]; then selftest_fail "missing_self_unit" "masked_after_abort"; fi

  echo "MASK_SELFTEST_OK scenarios=${scenarios}"
  exit 0
}

if [ "$MODE" = "selftest" ]; then
  selftest_main
fi
run_apply
