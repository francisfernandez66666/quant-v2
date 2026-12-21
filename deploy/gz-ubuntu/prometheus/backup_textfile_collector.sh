#!/usr/bin/env bash
# §EVAL01-20261220 backup freshness textfile metric (no secrets).
# Run after quant-backup.service (ExecStartPost=) or from a 1-minute timer;
# writes to node_exporter textfile collector directory so QuantBackupTimerFailed can fire.
set -euo pipefail
STATE_DIR="${QUANT_BACKUP_STATE_DIR:-/var/backups/quant}"
OUT="${PROM_TEXTFILE_DIR:-/var/lib/node_exporter/textfile_collector}/quant_backup.prom"
ts=0
if [ -f "$STATE_DIR/SNAPSHOT_OK" ]; then
  ts="$(stat -c %Y "$STATE_DIR/SNAPSHOT_OK" 2>/dev/null || echo 0)"
fi
mkdir -p "$(dirname "$OUT")"
tmp="$(mktemp "$(dirname "$OUT")/.quant_backup.XXXXXX")"
cat > "$tmp" <<METRIC
# HELP quant_backup_last_success_timestamp_seconds Unix timestamp of latest successful daily backup
# TYPE quant_backup_last_success_timestamp_seconds gauge
quant_backup_last_success_timestamp_seconds ${ts}
METRIC
chmod 0644 "$tmp"
mv "$tmp" "$OUT"
