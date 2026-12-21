#!/usr/bin/env bash
# §B05-20261220 Heavy research job wrapper (off-hours timer only).
# Runs the given command under nice/ionice, records wall duration + exit code +
# child CPU seconds into the node_exporter textfile collector (no secrets).
# Usage: research_heavy_job.sh <command> [args...]
set -uo pipefail
METRICS_DIR="${PROM_TEXTFILE_DIR:-/var/lib/node_exporter/textfile_collector}"
OUT="$METRICS_DIR/quant_research_job.prom"
mkdir -p "$METRICS_DIR"
if [ "$#" -eq 0 ]; then
  echo "usage: research_heavy_job.sh <command> [args...]" >&2
  exit 2
fi
start=$(date +%s)
cpu_before=$(awk '{print $14+$15}' "/proc/$$/stat" 2>/dev/null || echo 0)
nice -n 10 ionice -c 3 "$@"
rc=$?
end=$(date +%s)
cpu_after=$(awk '{print $14+$15}' "/proc/$$/stat" 2>/dev/null || echo 0)
dur=$((end - start))
cpu_ticks=$((cpu_after - cpu_before))
cpu_sec=$(awk -v t="$cpu_ticks" 'BEGIN { printf "%.2f", t/100.0 }')
tmp="$(mktemp "$METRICS_DIR/.quant_research.XXXXXX")"
cat > "$tmp" <<METRIC
# HELP quant_research_job_duration_seconds Wall duration of the last heavy research job
# TYPE quant_research_job_duration_seconds gauge
quant_research_job_duration_seconds ${dur}
# HELP quant_research_job_cpu_seconds CPU seconds consumed by the last heavy research job
# TYPE quant_research_job_cpu_seconds gauge
quant_research_job_cpu_seconds ${cpu_sec}
# HELP quant_research_job_last_exit_code Exit code of the last heavy research job
# TYPE quant_research_job_last_exit_code gauge
quant_research_job_last_exit_code ${rc}
# HELP quant_research_job_last_run_timestamp_seconds Unix timestamp of the last heavy research job
# TYPE quant_research_job_last_run_timestamp_seconds gauge
quant_research_job_last_run_timestamp_seconds ${end}
METRIC
chmod 0644 "$tmp"
mv "$tmp" "$OUT"
echo "RESEARCH_HEAVY_JOB rc=${rc} duration_sec=${dur} cpu_sec=${cpu_sec}"
exit "$rc"
