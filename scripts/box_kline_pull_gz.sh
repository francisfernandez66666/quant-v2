#!/usr/bin/env bash
# box_kline_pull_gz.sh -- 514 BOX-KLINE-PRIMARY: pull a box kline export dir over WG (scp).
# Usage: scripts/box_kline_pull_gz.sh <export_id> [dest_dir]
# Env: BOX_HOST (default 57516@10.77.0.2), WIN_SSH_KEY (default /home/ubuntu/.ssh/win_admin)
set -euo pipefail

EXPORT_ID="${1:-}"
DEST="${2:-/tmp/box_kline/${EXPORT_ID}}"
BOX_HOST="${BOX_HOST:-57516@10.77.0.2}"
KEY="${WIN_SSH_KEY:-/home/ubuntu/.ssh/win_admin}"
REMOTE_DIR="C:/qmt/kline_export/${EXPORT_ID}"

if [ -z "$EXPORT_ID" ]; then
  echo "BOX_KLINE_PULL_FAIL reason=export_id_required" >&2
  exit 2
fi
if [ ! -f "$KEY" ]; then
  echo "BOX_KLINE_PULL_FAIL export=${EXPORT_ID} reason=ssh_key_missing key=${KEY}" >&2
  exit 2
fi
mkdir -p "$DEST"
if ! scp -q -o StrictHostKeyChecking=no -o ConnectTimeout=20 -i "$KEY" \
    "${BOX_HOST}:${REMOTE_DIR}/*" "${DEST}/" >/tmp/box_kline_pull_${EXPORT_ID}.log 2>&1; then
  echo "BOX_KLINE_PULL_FAIL export=${EXPORT_ID} reason=scp_failed log=/tmp/box_kline_pull_${EXPORT_ID}.log" >&2
  exit 1
fi
if [ ! -f "${DEST}/manifest.json" ]; then
  echo "BOX_KLINE_PULL_FAIL export=${EXPORT_ID} reason=manifest_missing" >&2
  exit 1
fi
NFILES=$(ls -1 "$DEST" | wc -l | tr -d ' ')
echo "BOX_KLINE_PULL_OK export=${EXPORT_ID} dest=${DEST} files=${NFILES}"
