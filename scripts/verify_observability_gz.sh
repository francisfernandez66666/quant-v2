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
                   "QuantLogin429Spike", "QuantSSEDrop", "QuantResearchMemoryHigh", "severity", "runbook"],
    "alertmanager.yml": ["route:", "receivers:", "credentials_file", "inhibit_rules"],
    "prometheus.service": ["MemoryMax=512M", "CPUQuota=50%", "Nice=10", "NoNewPrivileges=true", "ProtectSystem=strict"],
    "alertmanager.service": ["MemoryMax=512M", "CPUQuota=50%", "Nice=10", "NoNewPrivileges=true", "ProtectSystem=strict"],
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
        if re.search(r'(Bearer\s+[A-Za-z0-9._-]{16,}|password\s*:|token\s*:\s*[A-Za-z0-9])', line):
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
print("OBS_CHECK=OK files=5")
PY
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
