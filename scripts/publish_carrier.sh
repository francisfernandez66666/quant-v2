#!/usr/bin/env bash
# ─────────────────────────────────────────────────────────────────────────────
# publish_carrier.sh — 烘入式内置策略的**每日自动更新发布腿**（2026-11-09）。
#
# 一条命令保证三件事同源，缺一不同源盒子就会「如实失败」：
#   ① 用 scripts/build_local_executor.py --target sandbox 烘产物（9 道闸，含 g6 禁文件/网络、
#      g7 加载冒烟）；
#   ② 推到 /leg/carrier/（Caddy 静态直出，盒子 carrier_artifact_url 指向它）；
#   ③ 把期望态 {version, sha256, artifact_url, updated_at, request_state:pending}
#      写进决策机 <dataDir>/accounts/<uid>/carrier_manifest.json。
#
# 为什么必须原子：brain 侧 GET /api/qmt/carrier/manifest 是盒子唯一期望源，
# 盒子拿到后先比 installed_sha256、再下载字节、再与 strategy_sha256 比对，
# 只有全一致才允许 update_qmt_strategy.ps1 写盘。产物/清单/通道任一漂移 =
# 安静地「这一轮什么都不做」（本仓最忌讳的 degrade-and-report-success）。
#
# 用法：
#   scripts/publish_carrier.sh --version v04-20261109
#   scripts/publish_carrier.sh --version v90-20261109 --mode shadow --params <影子参数.json>
#   scripts/publish_carrier.sh --version v04-20261109 --dry-run     # 只烘不推不写
#
# 判读锚点：CARRIER_BAKE_OK / CARRIER_PUBLISH_OK / CARRIER_PUBLISH_ABORT reason=
# ─────────────────────────────────────────────────────────────────────────────
set -uo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

GZ_HOST="${GZ_HOST:-gz}"
GZ_CARRIER_DIR="${GZ_CARRIER_DIR:-/opt/quant/friend-pkg/carrier}"
DATA_DIR="${DATA_DIR:-/var/lib/quant-trading-v2}"
ACCOUNT_UID="${ACCOUNT_UID:-u_1785377969825355000}"
BASE_URL="${BASE_URL:-https://quant-trading.top}"
VERSION=""
PARAMS=""
MODE="live"
DRY=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --version) VERSION="$2"; shift 2 ;;
    --params)  PARAMS="$2"; shift 2 ;;
    --mode)    MODE="$2"; shift 2 ;;
    --dry-run) DRY=1; shift ;;
    *) echo "CARRIER_PUBLISH_ABORT reason=bad_argument arg=$1" >&2; exit 2 ;;
  esac
done

[[ -n "$VERSION" ]] || { echo "CARRIER_PUBLISH_ABORT reason=version_required" >&2; exit 2; }
# 版本宽度必须与 build_local_executor.VERSION_RE / test_local_executor_build_update.py 同源（2–6 位）。
# 热更计数器越过 v99、v999 后会出现 4 位以上版本；手工发布口若只认 2 位，就会出现
# "热更链能烘、手工发布拒绝"的两本账。该正则与另外两处由 §256 门禁逐字比对。
if ! [[ "$VERSION" =~ ^v[0-9]{2,6}-[0-9]{8}$ ]]; then
  echo "CARRIER_PUBLISH_ABORT reason=bad_version_shape want=vNN-YYYYMMDD got=$VERSION" >&2; exit 2
fi

PARAMS="${PARAMS:-qmt_gateway/local_executor_params.json}"
[[ -f "$PARAMS" ]] || { echo "CARRIER_PUBLISH_ABORT reason=params_absent path=$PARAMS" >&2; exit 2; }

OUT="$(mktemp -d)"
trap 'rm -rf "$OUT"' EXIT

# 1) 烘：版本由参数文件里的 strategy_version 决定，先核对它与 --version 一致（两把尺子）
P_VER=$(python3 -c "import json,sys;print(json.load(open(sys.argv[1],encoding='utf-8'))['strategy_version'])" "$PARAMS")
[[ "$P_VER" = "$VERSION" ]] || {
  echo "CARRIER_PUBLISH_ABORT reason=version_params_mismatch params=$P_VER want=$VERSION" >&2; exit 2; }

python3 scripts/build_local_executor.py --target sandbox --params "$PARAMS" --out-dir "$OUT" >"$OUT/build.log" 2>&1 || {
  tail -5 "$OUT/build.log" >&2; echo "CARRIER_PUBLISH_ABORT reason=bake_failed" >&2; exit 1; }
ART="$OUT/qmt_internal_strategy_${VERSION}.py"
[[ -f "$ART" ]] || { echo "CARRIER_PUBLISH_ABORT reason=artifact_missing" >&2; exit 1; }
SHA=$(python3 -c "import hashlib,sys;print(hashlib.sha256(open(sys.argv[1],'rb').read()).hexdigest())" "$ART")
grep -q 'BUILD_GATES.*all_passed=1' "$OUT/build.log" || {
  echo "CARRIER_PUBLISH_ABORT reason=bake_gates_not_green" >&2; exit 1; }
echo "CARRIER_BAKE_OK version=$VERSION sha256=$SHA mode=$MODE"

if [[ "$DRY" -eq 1 ]]; then
  echo "CARRIER_PUBLISH_OK dryrun=1 sent=0"
  exit 0
fi

# 2) 推产物（先落地再改期望清单，顺序不能反：盒子可能随时来问）
scp -q "$ART" "$GZ_HOST:/tmp/" || { echo "CARRIER_PUBLISH_ABORT reason=scp_failed" >&2; exit 1; }
ssh "$GZ_HOST" "sudo mkdir -p $GZ_CARRIER_DIR && sudo cp /tmp/$(basename "$ART") $GZ_CARRIER_DIR/ && sudo chmod -R a+rX $GZ_CARRIER_DIR" || {
  echo "CARRIER_PUBLISH_ABORT reason=stage_failed" >&2; exit 1; }
URL="$BASE_URL/leg/carrier/$(basename "$ART")"
HTTP=$(curl -sS -o /tmp/_carrier_verify.py -w '%{http_code}' "$URL" || true)
[[ "$HTTP" = "200" ]] || { echo "CARRIER_PUBLISH_ABORT reason=url_not_live http=$HTTP" >&2; exit 1; }
GOT=$(python3 -c "import hashlib;print(hashlib.sha256(open('/tmp/_carrier_verify.py','rb').read()).hexdigest())")
[[ "$GOT" = "$SHA" ]] || { echo "CARRIER_PUBLISH_ABORT reason=served_bytes_sha_mismatch" >&2; exit 1; }

# 3) 写期望清单（§509 §CARRIER-MANIFEST-CAS）：不再本地拼整份覆盖式 manifest 再 sudo cp 直写
#    （旧双写口会把回执段 last_ack/requested_at/force_report 抹掉，且与 Go 回执腿无跨进程互斥）。
#    改为 ssh gz 本地调用统一合并 CLI（scripts/carrier_manifest_merged.py → carrier_hot_reload_gz.
#    publish_manifest_merged），持 PUBLISH_LOCK 合并发布：仅覆盖发布侧键、保留回执段、原子写。
REMOTE_CLI=/opt/quant/carrier_build/scripts/carrier_manifest_merged.py
ssh "$GZ_HOST" "sudo -n test -f $REMOTE_CLI" 2>/dev/null || {
  echo "CARRIER_PUBLISH_ABORT reason=merged_cli_missing remote=${REMOTE_CLI}（先跑 deploy/gz-ubuntu/rsync_carrier_build.sh 同步）" >&2; exit 1; }
MERGED_OUT=$(ssh "$GZ_HOST" "sudo -n env QUANT_DATA_DIR=$DATA_DIR python3 $REMOTE_CLI --uid $ACCOUNT_UID --version $VERSION --sha $SHA --url $URL --mode $MODE") || {
  echo "CARRIER_PUBLISH_ABORT reason=manifest_write_failed: $MERGED_OUT" >&2; exit 1; }
case "$MERGED_OUT" in
  CARRIER_MANIFEST_MERGED_OK*) echo "$MERGED_OUT" ;;
  *) echo "CARRIER_PUBLISH_ABORT reason=manifest_write_failed: $MERGED_OUT" >&2; exit 1 ;;
esac

echo "CARRIER_PUBLISH_OK version=$VERSION sha256=$SHA url=$URL uid=$ACCOUNT_UID"
