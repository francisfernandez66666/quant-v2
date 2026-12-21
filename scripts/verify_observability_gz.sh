#!/usr/bin/env bash
# §EVAL01-20261220 只读校验 Prometheus/Alertmanager 部署件（不连生产、不打印任何凭据）。
# 用法：
#   bash scripts/verify_observability_gz.sh              # 校验仓库配置 + 语法工具（若有）
#   bash scripts/verify_observability_gz.sh --selftest    # 负向反证：删规则/塞明文 token 必须判红
set -uo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MODE="${1:-check}"

check_dir() {
  local dir="$1"
  python3 - "$dir" <<'PY'
import re, sys
from pathlib import Path
d = Path(sys.argv[1])
req = {
    "prometheus.yml": ["/api/metrics/prometheus", "credentials_file", "127.0.0.1:8081"],
    "alerts.yml": ["QuantDown", "QuantReadyzFail", "QuantHigh5xx", "QuantDiskHeadroomLow",
                   "QuantBackupTimerFailed", "QuantDataStale", "QuantDataSourceDegraded",
                   "QuantLogin429Spike", "QuantSSEDrop", "QuantResearchMemoryHigh",
                   "QuantPromTokenRotateStale", "QuantPromTokenExpiringSoon",
                   "QuantBackupOffsiteFailed", "QuantBackupOffsiteStale", "severity", "runbook"],
    "alertmanager.yml": ["route:", "receivers:", "credentials_file", "inhibit_rules"],
    "prometheus.service": ["MemoryMax=512M", "CPUQuota=50%", "Nice=10", "NoNewPrivileges=true",
                           "ProtectSystem=strict", "ExecReload"],
    "alertmanager.service": ["MemoryMax=512M", "CPUQuota=50%", "Nice=10", "NoNewPrivileges=true", "ProtectSystem=strict"],
    "rotate_prometheus_token.sh": ["PROM_TOKEN_ROTATE", "--selftest", "quant_prom_token_rotate_last_success_timestamp_seconds",
                                   "PROM_TOKEN_ROTATE_RESULT", "consecutive_failures"],
    "render_alertmanager_email.sh": ["EMAIL_RENDER", "575160894@qq.com", "auth_password_file",
                                     "--apply", "--selftest", "amtool"],
}
bad = []
for fn, toks in req.items():
    p = d / fn
    if not p.is_file() or p.stat().st_size == 0:
        bad.append("missing:" + fn); continue
    text = p.read_text(encoding="utf-8", errors="replace")
    for tok in toks:
        if tok not in text:
            bad.append(f"{fn} missing {tok}")
# 明文凭据负锁：注释说明除外（只查非注释行）
for p in sorted(d.glob("*")):
    if not p.is_file():
        continue
    for i, line in enumerate(p.read_text(encoding="utf-8", errors="replace").splitlines(), 1):
        if line.lstrip().startswith("#"):
            continue
        if re.search(r"(Bearer\s+[A-Za-z0-9._-]{16,}|password\s*:\s*[A-Za-z0-9]|token\s*:\s*[A-Za-z0-9])", line):
            bad.append(f"plaintext credential: {p.name}:{i}")
# systemd 文件不得出现真实 token 字面值
for fn in ("prometheus.service", "alertmanager.service"):
    t = (d / fn).read_text(encoding="utf-8", errors="replace")
    if "Environment=" in t and ("TOKEN=" in t or "PASSWORD=" in t):
        bad.append(fn + " embeds credential env")
if bad:
    for b in bad:
        print("OBS_BAD:", b)
    print(f"OBS_CHECK=FAIL bad={len(bad)}")
    sys.exit(1)
print("OBS_CHECK=OK files=%d" % len(req))
PY
}

check_ops_tree() {
  local root="$1"
  python3 - "$root" <<'PYOPS'
import re, sys
from pathlib import Path
root = Path(sys.argv[1])
req = {
    "deploy/gz-ubuntu/mask_package_prometheus_units.sh": [
        "RESERVED_UNITS", "CANDIDATE_UNITS", "MASK_SELFTEST_OK", "--selftest",
        "MASK_RESULT=FAIL reason=self_installed_fragment"],
    "deploy/gz-ubuntu/quant-prometheus-token-rotate.service": [
        "ExecStart=/bin/bash /opt/quant/deploy/gz-ubuntu/prometheus/rotate_prometheus_token.sh",
        "User=root", "ProtectSystem=strict", "ReadWritePaths"],
    "deploy/gz-ubuntu/quant-prometheus-token-rotate.timer": [
        "OnCalendar=Sun *-*-* 04:30:00", "Persistent=true", "Unit=quant-prometheus-token-rotate.service"],
    "deploy/gz-ubuntu/quant-backup.service": [
        "backup_daily.sh", "RESTIC_REPO=/var/lib/quant-restic-repo",
        "RESTIC_PASSWORD_FILE=/etc/quant/restic-repo-pass", "RESTIC_KEEP_LAST=2"],
    "scripts/backup_offsite_win.sh": [
        "OFFSITE_RESULT=skipped reason=not_configured", "StrictHostKeyChecking=yes",
        "BatchMode=yes", "sha256sum", "OFFSITE_WIN_SELFTEST_OK", ".part"],
    "deploy/gz-ubuntu/quant-offsite-win-backup.service": [
        "backup_offsite_win.sh run", "OFFSITE_SSH_HOST=57516@10.77.0.2",
        "OFFSITE_SSH_KEY=/etc/quant/win_backup_key", "OFFSITE_KNOWN_HOSTS=/etc/quant/known_hosts_win_backup"],
    "deploy/gz-ubuntu/quant-offsite-win-backup.timer": [
        "OnCalendar=*-*-* 16:30:00", "Unit=quant-offsite-win-backup.service"],
    "deploy/win/setup_offsite_backup_dir.ps1": ["incoming", "latest", "prev"],
}
bad = []
for rel, toks in req.items():
    p = root / rel
    if not p.is_file() or p.stat().st_size == 0:
        bad.append("missing:" + rel); continue
    text = p.read_text(encoding="utf-8", errors="replace")
    for tok in toks:
        if tok not in text:
            bad.append(f"{rel} missing {tok}")
mask = (root / "deploy/gz-ubuntu/mask_package_prometheus_units.sh").read_text(encoding="utf-8")
m = re.search(r'RESERVED_UNITS="\n(.*?)\n"', mask, re.S)
if not m:
    bad.append("mask reserved units block missing")
else:
    reserved = set(x.strip() for x in m.group(1).splitlines() if x.strip())
    for u in ("prometheus.service", "alertmanager.service", "node_exporter.service"):
        if u not in reserved:
            bad.append("mask reserved unit missing " + u)
c = re.search(r'CANDIDATE_UNITS="\n(.*?)\n"', mask, re.S)
if not c:
    bad.append("mask candidate units block missing")
else:
    cand = set(x.strip() for x in c.group(1).splitlines() if x.strip())
    for u in ("prometheus.service", "alertmanager.service", "node_exporter.service",
              "prometheus-blackbox-exporter.service"):
        if u in cand:
            bad.append("mask must never candidate " + u)
    if "prometheus-alertmanager.service" not in cand:
        bad.append("mask missing package candidate prometheus-alertmanager.service")
b = (root / "deploy/gz-ubuntu/backup_daily.sh").read_text(encoding="utf-8")
for tok in ("RESTIC_BACKUP_ENABLED", "--password-file \"$RESTIC_PASSWORD_FILE\"", "forget --keep-last",
            "RESTIC_KEEP_LAST", "restic-stage", "restic_password_perms"):
    if tok not in b:
        bad.append("backup_daily.sh missing " + tok)
if bad:
    for x in bad:
        print("OPS_BAD:", x)
    print("OPS_CHECK=FAIL bad=%d" % len(bad))
    sys.exit(1)
print("OPS_CHECK=OK files=%d" % len(req))
PYOPS
}

if [ "$MODE" = "--selftest" ]; then
  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  cp -R "$ROOT/deploy/gz-ubuntu/prometheus/." "$tmp/"
  check_dir "$tmp" >/dev/null || { echo "SELFTEST_SETUP_FAIL"; exit 1; }
  # 反证 1：删掉 QuantDown 规则
  python3 - "$tmp/alerts.yml" <<'PY'
import sys
p=sys.argv[1]; s=open(p,encoding='utf-8').read(); s=s.replace('alert: QuantDown','alert: RemovedDown'); open(p,'w',encoding='utf-8').write(s)
PY
  if check_dir "$tmp" >/dev/null 2>&1; then echo "SELFTEST_FAIL missing_rule_not_caught"; exit 1; fi
  cp -R "$ROOT/deploy/gz-ubuntu/prometheus/." "$tmp/"
  # 反证 2：塞入疑似明文 bearer token
  printf '\n# test\n    url: "http://127.0.0.1:9095/x"\n    Bearer abcdef0123456789abcdef\n' >> "$tmp/prometheus.yml"
  if check_dir "$tmp" >/dev/null 2>&1; then echo "SELFTEST_FAIL plaintext_token_not_caught"; exit 1; fi
  echo "SELFTEST_OK negative_cases=2"
  exit 0
fi

check_dir "$ROOT/deploy/gz-ubuntu/prometheus" || exit 1
check_ops_tree "$ROOT" || exit 1
if command -v promtool >/dev/null 2>&1; then
  promtool check config "$ROOT/deploy/gz-ubuntu/prometheus/prometheus.yml" || exit 1
  promtool check rules "$ROOT/deploy/gz-ubuntu/prometheus/alerts.yml" || exit 1
else
  echo "OBS_PROMTOOL=SKIP"
fi
if command -v amtool >/dev/null 2>&1; then
  amtool check-config "$ROOT/deploy/gz-ubuntu/prometheus/alertmanager.yml" || exit 1
else
  echo "OBS_AMTOOL=SKIP"
fi
echo "OBS_VERIFY=OK"
