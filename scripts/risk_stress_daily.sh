#!/usr/bin/env bash
# §EVAL04-20261220 Daily read-only portfolio stress report wrapper (post-close timer).
# Reads QUANT_DATA_DIR accounts/*/t_rounds_live.json.funds + paper.json positions (read-only),
# writes runs/risk_reports/YYYYMMDD.{json,md} and optional alerts/textfile metrics. Never trades.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DATA_DIR="${QUANT_DATA_DIR:-/var/lib/quant-trading-v2}"
OUT_DIR="${RISK_REPORT_DIR:-$ROOT/runs/risk_reports}"
TEXTFILE_DIR="${RISK_STRESS_TEXTFILE_DIR:-${PROM_TEXTFILE_DIR:-/var/lib/node_exporter/textfile_collector}}"
THRESHOLD="${RISK_STRESS_ALERT_THRESHOLD_PCT:-10}"
DAY="${1:-$(TZ=Asia/Shanghai date +%Y%m%d)}"
if [ "${RISK_STRESS_SELFTEST:-0}" = "1" ]; then
  python3 "$ROOT/scripts/risk_stress_report.py" --selftest
  exit 0
fi
ARGS=(--data-dir "$DATA_DIR" --out-dir "$OUT_DIR" --date "$DAY" --alert-threshold-pct "$THRESHOLD")
if [ -n "$TEXTFILE_DIR" ]; then
  mkdir -p "$TEXTFILE_DIR"
  ARGS+=(--textfile-dir "$TEXTFILE_DIR")
fi
python3 "$ROOT/scripts/risk_stress_report.py" "${ARGS[@]}"
echo "RISK_STRESS_DAILY_OK date=$DAY out_dir=$OUT_DIR"
