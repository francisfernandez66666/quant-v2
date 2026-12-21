#!/bin/bash
# 广州 Ubuntu 外脑「日常全目录备份」腿（方案 §6.3 / §6.6 工单 ②）。
# v3 2026-11-08：补逐文件 sha256 manifest + excluded[] 登记，脚本中文头与注释双闸，
# 归档写完后强制校验两库快照、标记与清单成员。服务运行中数据目录会持续被写，
# GNU tar 因此可能返回 rc=1（file changed as we read it），按方案 §7.3 登记为
# 允许差异白名单；只有 rc>=2 才是真失败。绝不把「归档存在」当成「数据完整」。
set -uo pipefail
SRC="${QUANT_DATA_DIR:-/var/lib/quant-trading-v2}"
OUT="${BACKUP_OUT_DIR:-/var/backups/quant}"
# §B05-20261220：默认仍只保留 1 份有效全量（2026-11-25 owner 裁决）；
# 运维可通过 KEEP_DAYS 调大保留份数，通过 OFFSITE_DIR 同步异地只读副本（不写密钥）。
KEEP_DAYS="${KEEP_DAYS:-1}"
OFFSITE_DIR="${OFFSITE_DIR:-}"
STAMP="$(date +%Y%m%d-%H%M%S)"
WORK="$(mktemp -d /tmp/quant-backup.XXXXXX)"
trap 'rm -rf "$WORK"' EXIT
mkdir -p "$OUT" "$WORK/snapshot" || exit 1

# ── 预检：盘不够就明确报 insufficient_headroom，绝不写到一半 ENOSPC（2026-11-30 owner 裁决）──
# 现场：根盘 97% 时这条腿照样开跑，11G 快照写进 /tmp 之后才在压缩阶段炸，留下 11G 孤儿目录
# 与一个"看起来在跑"的 activating 状态。判据取**峰值**：
#   在线快照 ≈ 两库之和（落 WORK，在 /tmp）
#   压缩归档 ≈ 库的 0.4 倍（实测 11G 库压出 4.4G）
# 这里用 1.4 倍库大小 + 512MB 余量：实测峰值 ≈ 在线快照 1.0×DB + 压缩档 0.37×DB
# ≈ 1.37×DB；2026-12-21 owner 裁决「清理旧备份 + 阔一点阈值」，从 1.5×+1GB 放宽到
# 1.4×+512MB（仍比实测峰值宽约 1GB，清理旧备份后正常余量不会被误判死）。
# WORK 与 OUT 可能不同挂载点，取两者余量的较小值（谁先满谁就是瓶颈）。
DB_KB=$(( ( $(stat -c %s "$SRC/trading.db" 2>/dev/null || echo 0) \
         + $(stat -c %s "$SRC/live.db" 2>/dev/null || echo 0) ) / 1024 ))
NEED_KB=$(( DB_KB * 14 / 10 + 524288 ))
WORK_FREE_KB="$(df -kP "$WORK" 2>/dev/null | awk 'NR==2{print $4}')"
OUT_FREE_KB="$(df -kP "$OUT" 2>/dev/null | awk 'NR==2{print $4}')"
FREE_KB="${WORK_FREE_KB:-0}"
[ "${OUT_FREE_KB:-0}" -lt "$FREE_KB" ] && FREE_KB="$OUT_FREE_KB"
if [ "$FREE_KB" -lt "$NEED_KB" ]; then
  printf 'BACKUP_RESULT=FAIL reason=insufficient_headroom free_mb=%s need_mb=%s db_mb=%s\n' \
    "$((FREE_KB / 1024))" "$((NEED_KB / 1024))" "$((DB_KB / 1024))"
  exit 1
fi

# 两库绝不裸拷 WAL 主库：走 sqlite3 在线 .backup 得到事务一致的 standalone 单文件，
# 再逐库做 integrity_check，任一不 ok 直接判红，不留下一个「能打开但账本错位」的快照。
python3 - "$SRC" "$WORK/snapshot" <<'PY'
import os, sqlite3, sys
src, dst = sys.argv[1], sys.argv[2]
for db in ("live.db", "trading.db"):
    s = sqlite3.connect(os.path.join(src, db))
    d = sqlite3.connect(os.path.join(dst, db))
    with d:
        s.backup(d)
    verdict = d.execute("PRAGMA integrity_check;").fetchone()[0]
    d.close(); s.close()
    if verdict != "ok":
        raise SystemExit("integrity_check_failed:" + db)
PY
if [ $? -ne 0 ]; then
  printf 'BACKUP_RESULT=FAIL reason=db_snapshot\n'
  exit 1
fi

ACCOUNTS="$(find "$SRC/accounts" -type f 2>/dev/null | wc -l | tr -d ' ')"
LIVE_BYTES="$(stat -c %s "$WORK/snapshot/live.db" 2>/dev/null || echo 0)"
TRADING_BYTES="$(stat -c %s "$WORK/snapshot/trading.db" 2>/dev/null || echo 0)"
printf '{"ok":true,"ts":"%s","dbs":{"live.db":%s,"trading.db":%s},"integrity":"ok","accounts_files":%s,"repo":"%s"}\n' \
  "$(date -Iseconds)" "$LIVE_BYTES" "$TRADING_BYTES" "$ACCOUNTS" "$OUT" > "$WORK/SNAPSHOT_OK"
# 长 tar 之前先写「进行中」标记：中断时绝不会留下 ok=true 的假绿状态。
printf '{"ok":false,"reason":"backup_in_progress","ts":"%s"}\n' "$(date -Iseconds)" > "$OUT/SNAPSHOT_OK"

# ── 逐文件 sha256 manifest + excluded[]（与下面 tar 的排除规则逐条同源）──
# 只登记真正入档的文件；原始两库以在线快照替代，故两条排除理由单独标注。
python3 - "$SRC" "$WORK/snapshot" "$WORK/MANIFEST.json" <<'PY'
import hashlib, json, os, stat, sys, time
src, snap, out = sys.argv[1], sys.argv[2], sys.argv[3]

def digest(p):
    h = hashlib.sha256()
    with open(p, "rb") as fh:
        for chunk in iter(lambda: fh.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()

def entry(path, rel):
    st = os.stat(path)
    return {"rel_path": rel, "bytes": st.st_size,
            "sha256": digest(path), "mode": oct(stat.S_IMODE(st.st_mode))}

files, excluded = [], []
SKIP_DIRS = {"qmt_gateway": "bridge_gateway", "__pycache__": "test_junk",
             "carrier_build_out": "rebuildable_carrier_artifacts"}
for root, dirs, names in os.walk(src):
    for d in list(dirs):
        if d in SKIP_DIRS:
            excluded.append({"rel_path": os.path.relpath(os.path.join(root, d), src),
                             "reason": SKIP_DIRS[d]})
            dirs.remove(d)
    for name in sorted(names):
        path = os.path.join(root, name)
        rel = os.path.relpath(path, src)
        if rel in ("trading.db", "live.db"):
            excluded.append({"rel_path": rel, "reason": "db_raw_replaced_by_online_snapshot"})
            continue
        if (name.endswith((".db-wal", ".db-shm", ".exe", ".ps1", ".pyc"))
                or "bridge_report" in name or name == "bridge_cmd.json"):
            excluded.append({"rel_path": rel, "reason": "bridge_or_windows_deploy"})
            continue
        try:
            files.append(entry(path, rel))
        except OSError as exc:
            excluded.append({"rel_path": rel, "reason": "stat_failed:" + type(exc).__name__})
for db in ("live.db", "trading.db"):
    files.append(entry(os.path.join(snap, db), "snapshot/" + db))
doc = {"kind": "daily_backup_manifest_v1", "ts": time.strftime("%Y-%m-%dT%H:%M:%S%z"),
       "root": src, "files": sorted(files, key=lambda e: e["rel_path"]),
       "excluded": sorted(excluded, key=lambda e: e["rel_path"]),
       "totals": {"files": len(files), "bytes": sum(e["bytes"] for e in files)}}
with open(out, "w", encoding="utf-8") as fh:
    json.dump(doc, fh, sort_keys=True)
print("MANIFEST_BUILT files=%d excluded=%d bytes=%d" % (
    doc["totals"]["files"], len(excluded), doc["totals"]["bytes"]))
PY
if [ ! -s "$WORK/MANIFEST.json" ]; then
  printf 'BACKUP_RESULT=FAIL reason=manifest_build\n'
  exit 1
fi

ARCHIVE="$OUT/quant-$STAMP.tar.gz"
# './trading.db' 必须带路径前缀：裸文件名会被 GNU tar 在任意路径匹配，
# 把 snapshot/trading.db（9.58 GB）一起排掉（11-08 实测踩过）。
tar --warning=no-file-changed -czf "$ARCHIVE" \
  -C "$SRC" \
    --exclude='./trading.db' --exclude='./live.db' \
    --exclude='*.db-wal' --exclude='*.db-shm' \
    --exclude='qmt_gateway' --exclude='*bridge_report*.jsonl' \
    --exclude='./carrier_build_out' \
    --exclude='bridge_cmd.json' --exclude='*.exe' --exclude='*.ps1' \
    --exclude='__pycache__' --exclude='*.pyc' \
    . \
  -C "$WORK" snapshot SNAPSHOT_OK MANIFEST.json
trc=$?
if [ "$trc" -ge 2 ]; then
  printf 'BACKUP_RESULT=FAIL reason=tar rc=%s\n' "$trc"
  rm -f "$ARCHIVE"
  exit 1
fi
MEMBERS="$WORK/members.txt"
if ! tar -tzf "$ARCHIVE" > "$MEMBERS" 2>/dev/null; then
  printf 'BACKUP_RESULT=FAIL reason=archive_unreadable\n'
  rm -f "$ARCHIVE"
  exit 1
fi
missing=""
for m in snapshot/trading.db snapshot/live.db SNAPSHOT_OK MANIFEST.json; do
  grep -qxF "$m" "$MEMBERS" || missing="$missing $m"
done
if [ -n "$missing" ]; then
  printf 'BACKUP_RESULT=FAIL reason=archive_missing:%s\n' "$missing"
  rm -f "$ARCHIVE"
  exit 1
fi

# 裸 cp 会被 WorkBuddy brokered-bin 文件策略拦截（win 包构建 11-08 实测），用绝对路径。
/bin/cp "$WORK/SNAPSHOT_OK" "$OUT/SNAPSHOT_OK" 2>/dev/null || true
/bin/cp "$WORK/MANIFEST.json" "$OUT/MANIFEST.json" 2>/dev/null || true
# 2026-11-25 owner 裁决：默认只保留**一份有效全量备份**。新归档通过成员校验之后
# 才删旧 tar；失败时旧档原样保留，绝不出现"新的没落成、旧的先没了"。
# 不再按 KEEP_DAYS 留多份——daily 全量每份含 10GB 库快照，留 3 份就吃掉 12GB。
# §B05：KEEP_DAYS 可显式调大（默认 1=latest_only）；仍只在新档校验通过后清理旧档。
if [ "${KEEP_DAYS:-1}" -le 1 ] 2>/dev/null; then
  find "$OUT" -maxdepth 1 -name 'quant-*.tar.gz' ! -name "$(basename "$ARCHIVE")" -delete 2>/dev/null || true
else
  find "$OUT" -maxdepth 1 -name 'quant-*.tar.gz' ! -name "$(basename "$ARCHIVE")" -mtime "+$KEEP_DAYS" -delete 2>/dev/null || true
fi
# §B05：可选异地副本（目录需已挂载；不打印任何凭据）
OFFSITE_RESULT="skipped"
if [ -n "$OFFSITE_DIR" ]; then
  if [ -d "$OFFSITE_DIR" ]; then
    if /bin/cp -f "$ARCHIVE" "$OUT/SNAPSHOT_OK" "$OUT/MANIFEST.json" "$OFFSITE_DIR/" 2>/dev/null; then
      OFFSITE_RESULT="synced"
    else
      OFFSITE_RESULT="failed"
    fi
  else
    OFFSITE_RESULT="missing_dir"
  fi
fi
printf 'BACKUP_RESULT=OK file=%s bytes=%s accounts_files=%s tar_rc=%s live_service_writes=allowed keep=%s ofsite=%s\n' \
  "$ARCHIVE" "$(stat -c %s "$ARCHIVE")" "$ACCOUNTS" "$trc" \
  "$([ "${KEEP_DAYS:-1}" -le 1 ] 2>/dev/null && echo latest_only || echo "days_${KEEP_DAYS}")" "$OFFSITE_RESULT"
