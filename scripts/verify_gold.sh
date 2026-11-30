#!/bin/bash
# verify_gold.sh — 黄金 ETF 合入的一键自动化验证（§GOLD-LINKAGE，2026-11-30）。
# 覆盖：Go 包测试 / 并发安全 / 门禁 §274–§276 / 前端代码校验。
# 只新增脚本，不改任何既有自动化程序；在仓库根目录或任意目录均可执行。
set -u
cd "$(dirname "$0")/.." || exit 1
FAIL=0

echo "==> [1/4] Go 包测试（cmd/quant + 五个改动包）"
go test ./cmd/quant ./internal/assetclass ./internal/goldsignal ./internal/engine ./internal/config ./internal/paper -count=1 || FAIL=1

echo "==> [2/4] 并发安全（-race）"
go test -race ./internal/assetclass ./internal/goldsignal -count=1 || FAIL=1

echo "==> [3/4] 门禁 §274 / §275 / §276 单段执行"
python3 - <<'PY'
from pathlib import Path
s = Path("scripts/verify_changes.sh").read_text()
spans = [
    ("274", "# ── §274 §GOLD-NO-LIVE", "# ── §275 §GOLD-LINKAGE"),
    ("275", "# ── §275 §GOLD-LINKAGE", "# ── §276 §GOLD-DAILY-K-SHAPE"),
    # §276 之后又追加了 §277/§278/§279；必须截到 §277 段头，否则“黄金单段”会把
    # 侧策略/磁盘回收段一起跑进来，绿了也说不清是哪段绿（2026-11-30 复核发现）。
    ("276", "# ── §276 §GOLD-DAILY-K-SHAPE", "# ── §277"),
]
for tag, marker, nxt in spans:
    i = s.find(marker)
    assert i > 0, "missing gate section " + tag
    j = s.find(nxt, i + 10) if nxt else len(s)
    Path("/tmp/verify_gold_" + tag + ".sh").write_text("#!/bin/sh\nFAIL=0\n" + s[i:j])
PY
if [ "$?" != "0" ]; then
  FAIL=1
else
  for t in 274 275 276; do
    bash "/tmp/verify_gold_${t}.sh" || FAIL=1
  done
fi

echo "==> [4/4] 前端代码校验测试"
( cd web && npx vitest run src/__tests__/stock_code_validation.test.js ) || FAIL=1

[ "$FAIL" = "0" ] || exit 1
echo "==> 黄金自动化验证全部通过"
