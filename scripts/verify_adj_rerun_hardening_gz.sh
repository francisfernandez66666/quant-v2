#!/usr/bin/env bash
# §ADJ-RERUN-CORE（§433 判定点③）远端硬化只读验证。
# 只通过 SSH 在 gz 上做只读检查，不修改任何远端文件、不触发重启、不触发批次续跑。
set -uo pipefail

HOST="${1:-gz}"
FAILED=0
fail() { echo "--- FAIL: verify_adj_rerun_hardening_gz $*"; FAILED=1; }

PY=$(cat <<'PY'
import json, subprocess, sys, urllib.request
DRV = "/var/lib/quant-trading-v2/scripts/adj_full_rerun_20261227.py"
STATUS = "/var/log/adj-rerun/STATUS.json"
BATCH = "adj-rerun-20261227-9c240a7e"
bad = []
def chk(cond, label):
    if not cond:
        bad.append(label)
try:
    src = open(DRV, encoding="utf-8").read()
except OSError as e:
    print("READ_BAD:" + str(e))
    sys.exit(1)
for tok in ("GOMEMLIMIT", "GOGC", '"finished_steps"', "stderr=subprocess.STDOUT", "stdout=f", "--resume-from"):
    chk(tok in src, "drv:" + tok)
chk("p.stderr[-1200:]" not in src or "if capture" in src, "drv:stderr_none_guard")
try:
    with open(STATUS, encoding="utf-8") as f:
        st = json.load(f)
    chk(st.get("status") in ("in_progress", "completed", "failed", "aborted"),
        "status:enum:" + str(st.get("status")))
    chk(bool(st.get("stage")) and isinstance(st.get("finished_steps"), list), "status:stage_shape")
except Exception as e:
    chk(False, "status:readable:" + str(e))
r = subprocess.run(["systemctl", "is-active",
                    "quant.service", "quant-research.service",
                    "quant-adj-audit.timer", "quant-adj-audit-full.timer"],
                   stdout=subprocess.PIPE, text=True, timeout=20)
active = r.stdout.strip().splitlines()
chk(len(active) == 4 and all(x == "active" for x in active), "units:" + ",".join(active))
def get_json(path):
    with urllib.request.urlopen("http://127.0.0.1:8081" + path, timeout=5) as resp:
        return json.loads(resp.read().decode("utf-8"))
try:
    # /api/status 需鉴权；BUILD_COMMIT 与 /api/status.build_commit 三处同源（AGENTS.md）。
    build = open("/opt/quant/web/BUILD_COMMIT", encoding="utf-8").read().strip()
    ok_live = 0
    live_build = None
    for _ in range(10):
        d = get_json("/livez")
        if d.get("ok") is True:
            ok_live += 1
            live_build = d.get("build")
    chk(ok_live == 10, "livez:10/200=" + str(ok_live))
    chk(bool(build) and live_build == build, "livez:build_commit_match")
except Exception as e:
    chk(False, "http:" + str(e))
print("ADJ_RERUN_HARDEN_GZ_OK=1" if not bad else "ADJ_RERUN_HARDEN_GZ_BAD=" + ",".join(bad))
PY
)
B64=$(printf '%s' "$PY" | base64 | tr -d '\n')
REMOTE=$(ssh -o BatchMode=yes -o ConnectTimeout=10 "$HOST" \
    "python3 -c \"import base64;exec(base64.b64decode('$B64'))\"" 2>&1)
if [ $? -ne 0 ]; then
    fail "SSH 或远端只读检查异常：${REMOTE}"
elif ! printf '%s\n' "$REMOTE" | grep -q '^ADJ_RERUN_HARDEN_GZ_OK=1$'; then
    fail "${REMOTE}"
fi

if [ "${FAILED:-0}" = "0" ]; then
    echo "ok - verify_adj_rerun_hardening_gz 远端只读检查通过"
fi
exit "${FAILED:-0}"
