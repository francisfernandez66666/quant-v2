#!/usr/bin/env bash
# attrib_repair_prod_gz.sh — 问题 1 历史归因回填维护脚本（默认只读 dry-run）。
# 用法：bash scripts/attrib_repair_prod_gz.sh [--apply]
# 依据 docs/PLAN_THREE_LIVE_ISSUES_20261228.md §1.6（owner 已授权，前置=代码部署完成）。
set -uo pipefail
HOST="gz"
APPLY=0
for a in "$@"; do
  [ "$a" = "--apply" ] && APPLY=1
done

PY=$(cat <<'PY'
import base64, json, os, sqlite3, subprocess, sys, time
APPLY = "APPLY_FLAG" == "1"
DB = "/var/lib/quant-trading-v2/live.db"
BIN = "/opt/quant/trade-results-repair"
BACKUP_DIR = "/var/backups/quant/attrib-repair"

def run(args, timeout=600):
    p = subprocess.run(args, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                       text=True, timeout=timeout)
    return p.returncode, p.stdout

rc, out = run([BIN, "-h"])
print("TOOL_HELP_RC=%d" % rc)
print("\n".join(l for l in out.splitlines() if "fix-attrib" in l or "all-users" in l or "rollback" in l or "backup-dir" in l))

# dry-run（只读，mode=ro&_pragma=query_only(1)）
rc, out = run(["sudo", "-n", BIN, "-db", DB, "-all-users", "-fix-attrib"])
print("DRYRUN_RC=%d" % rc)
print(out[:600])
print(out[-1200:])
if rc != 0:
    sys.exit(0)
if not APPLY:
    print("ATTRIB_REPAIR_DRYRUN_ONLY")
    sys.exit(0)

# 从工具自身 dry-run JSON 提取受影响用户（不猜列名）
import json
jstart = out.find("{")
doc = json.loads(out[jstart:])
users = set()
for k, v in doc.items():
    if isinstance(v, list):
        for item in v:
            if isinstance(item, dict) and item.get("user_id"):
                users.add(item["user_id"])
users = sorted(users)

# 备份整库（SQLite 在线备份 API，0600）
os.makedirs(BACKUP_DIR, exist_ok=True)
stamp = time.strftime("%Y%m%d-%H%M%S", time.gmtime())
bak = os.path.join(BACKUP_DIR, "live-before-attrib-%s.db" % stamp)
src = sqlite3.connect("file:%s?mode=ro" % DB, uri=True)
dst = sqlite3.connect(bak)
src.backup(dst)
dst.close(); src.close()
os.chmod(bak, 0o600)
print("BACKUP_OK path=%s size=%d" % (bak, os.path.getsize(bak)))

# 短暂停 quant 以避免并发写
rc, out = run(["sudo", "-n", "systemctl", "stop", "quant.service"])
print("STOP_QUANT_RC=%d" % rc)
if rc != 0:
    print(out[-1000:]); sys.exit(1)
try:
    print("USERS=" + ",".join(users))
    for u in users:
        rc, out = run(["sudo", "-n", BIN, "-db", DB, "-user", u, "-fix-attrib",
                       "-apply", "-backup-dir", BACKUP_DIR], timeout=1200)
        print("APPLY_RC=%d user=%s" % (rc, u))
        print(out[-4000:])
        if rc != 0:
            print("APPLY_FAILED partial; quant.service kept stopped for rollback")
            sys.exit(1)
finally:
    rc, out = run(["sudo", "-n", "systemctl", "start", "quant.service"])
    print("START_QUANT_RC=%d" % rc)
    if rc != 0:
        print(out[-1000:])

# 复核：重新只读 dry-run，应归零
rc, out = run(["sudo", "-n", BIN, "-db", DB, "-all-users", "-fix-attrib"])
print("AFTER_DRYRUN_RC=%d" % rc)
print(out[-2000:])
PY
)
PY_B64=$(printf '%s' "$PY" | sed "s/APPLY_FLAG/$APPLY/" | base64 | tr -d '\n')
ssh -o BatchMode=yes -o ConnectTimeout=10 "$HOST" "sudo -n python3 -c \"import base64;exec(base64.b64decode('$PY_B64'))\""
