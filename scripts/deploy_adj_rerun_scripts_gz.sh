#!/usr/bin/env bash
# §ADJ-RERUN-REMOTE-REPATRIATION（§440）：复权重跑/通知脚本的 gz 部署与校验工具。
# 真源：deploy/gz-ubuntu/scripts/DEPLOY_MANIFEST.json + 同目录两份脚本副本。
# 默认（无参数）：仅本地校验 manifest+sha256，并通过 ssh 只读比较远端 sha256；不写远端。
# --push：先远端备份旧文件并校验非空，scp 到远端临时目录，sudo -n install 原子覆盖，
#         回验远端 sha256 与 manifest 一致；失败保留备份，不启停任何服务、不触发续跑。
# --rollback <backup_dir>：从指定远端备份目录还原两份脚本并校验 sha256。
set -uo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd "$SCRIPT_DIR/.." && pwd)
REPO_DIR="$REPO_ROOT/deploy/gz-ubuntu/scripts"
MANIFEST="$REPO_DIR/DEPLOY_MANIFEST.json"
HOST="${ADJ_RERUN_HOST:-gz}"
SSH_OPTS=(-o BatchMode=yes -o ConnectTimeout=10)

ACTION="verify"
ROLLBACK_DIR=""

usage() {
  cat <<'EOF'
用法：
  scripts/deploy_adj_rerun_scripts_gz.sh                 默认只读校验（本地 + 远端 sha256）
  scripts/deploy_adj_rerun_scripts_gz.sh --push          备份后覆盖远端两份脚本并回验 sha256
  scripts/deploy_adj_rerun_scripts_gz.sh --rollback DIR  从远端备份目录还原并校验 sha256
环境变量：
  ADJ_RERUN_HOST   SSH 目标主机，默认 gz
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    --push)
      ACTION="push"
      shift
      ;;
    --rollback)
      if [ $# -lt 2 ] || [ -z "${2:-}" ]; then
        echo "ERROR: --rollback 需要 <backup_dir>" >&2
        exit 2
      fi
      ACTION="rollback"
      ROLLBACK_DIR="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "ERROR: 未知参数：$1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

die() {
  echo "ERROR: $*" >&2
  exit 1
}

# 本地 sha256（兼容 Linux sha256sum 与 macOS shasum）。
sha256_file() {
  local f="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$f" | awk '{print $1}'
  else
    shasum -a 256 "$f" | awk '{print $1}'
  fi
}

# 读取 manifest 并校验结构，输出 TSV：src<TAB>dst<TAB>mode<TAB>owner<TAB>sha256。
load_manifest() {
  python3 - "$MANIFEST" <<'PY'
import json
import sys

path = sys.argv[1]
with open(path, encoding="utf-8") as f:
    data = json.load(f)
files = data.get("files")
if not isinstance(files, list) or len(files) != 2:
    raise SystemExit("ERROR: manifest.files 必须恰有 2 项")
for item in files:
    for key in ("src", "dst", "mode", "owner", "sha256"):
        if not isinstance(item.get(key), str) or not item.get(key):
            raise SystemExit("ERROR: manifest 项缺字段 " + key)
    if "/" in item["src"] or item["src"].startswith("."):
        raise SystemExit("ERROR: manifest src 非法: " + item["src"])
    if not item["dst"].startswith("/var/lib/quant-trading-v2/scripts/"):
        raise SystemExit("ERROR: manifest dst 不在预期目录: " + item["dst"])
    if item["mode"] != "0755" or item["owner"] != "root:root":
        raise SystemExit("ERROR: manifest mode/owner 必须为 0755 root:root")
    if len(item["sha256"]) != 64:
        raise SystemExit("ERROR: manifest sha256 长度异常")
    print("\t".join([item["src"], item["dst"], item["mode"], item["owner"], item["sha256"]]))
PY
}

# 本地只读校验：文件存在、非空、可执行位、sha256 与 manifest 一致。
local_verify() {
  local failed=0
  local src dst mode owner want path got entries
  entries=$(load_manifest) || return 1
  while IFS=$'\t' read -r src dst mode owner want; do
    path="$REPO_DIR/$src"
    if [ ! -f "$path" ]; then
      echo "DRIFT(local): 缺文件 $path" >&2
      failed=1
      continue
    fi
    if [ ! -s "$path" ]; then
      echo "DRIFT(local): 文件为空 $path" >&2
      failed=1
      continue
    fi
    if [ ! -x "$path" ]; then
      echo "DRIFT(local): 缺少可执行位 $path" >&2
      failed=1
      continue
    fi
    got=$(sha256_file "$path")
    if [ "$got" != "$want" ]; then
      echo "DRIFT(local): $src manifest=$want repo=$got" >&2
      failed=1
    else
      echo "OK(local): $src sha256=$got mode_target=$mode owner_target=$owner"
    fi
  done <<< "$entries"
  return "$failed"
}

# 远端只读 sha256 比较；不一致输出显式 drift 诊断。
remote_verify() {
  local failed=0
  local src dst mode owner want out got
  local -a dsts=()
  local entries
  entries=$(load_manifest) || return 1
  while IFS=$'\t' read -r src dst mode owner want; do
    dsts+=("$dst")
  done <<< "$entries"
  local cmd="sha256sum --"
  local d
  for d in "${dsts[@]}"; do
    cmd="$cmd '$d'"
  done
  if ! out=$(ssh "${SSH_OPTS[@]}" "$HOST" "$cmd" 2>&1); then
    echo "ERROR: ssh 只读 sha256 失败（${HOST}）：$out" >&2
    return 1
  fi
  while IFS=$'\t' read -r src dst mode owner want; do
    got=$(printf '%s\n' "$out" | awk -v p="$dst" '$2==p {print $1; exit}')
    if [ -z "$got" ]; then
      echo "DRIFT(remote): $dst 未取到 sha256（可能缺失或不可读）" >&2
      failed=1
    elif [ "$got" != "$want" ]; then
      echo "DRIFT(remote): $dst manifest=$want remote=${got}（远端与仓库真源漂移，需人工确认后再 --push）" >&2
      failed=1
    else
      echo "OK(remote): $dst sha256=$got"
    fi
  done <<< "$entries"
  return "$failed"
}

do_push() {
  local entries
  entries=$(load_manifest) || die "manifest 读取失败"
  local failed=0
  local src dst mode owner want base
  local -a srcs=() dsts=() bases=() wants=()
  while IFS=$'\t' read -r src dst mode owner want; do
    srcs+=("$src")
    dsts+=("$dst")
    bases+=("$(basename "$dst")")
    wants+=("$want")
  done <<< "$entries"

  local ts bak tmpd
  ts=$(date -u +%Y%m%d-%H%M%S)
  bak="/var/backups/quant/adj-rerun-scripts-$ts"

  # 1) 远端备份与备份非空校验（先备份，后覆盖；任何一步失败都不触碰目标文件）。
  ssh "${SSH_OPTS[@]}" "$HOST" "sudo -n mkdir -p '$bak'" \
    || die "无法创建远端备份目录 $bak"
  local i
  local backup_has_file=0
  for i in "${!srcs[@]}"; do
    dst="${dsts[$i]}"
    base="${bases[$i]}"
    if ssh "${SSH_OPTS[@]}" "$HOST" "sudo -n test -f '$dst'"; then
      ssh "${SSH_OPTS[@]}" "$HOST" "sudo -n cp -a '$dst' '$bak/$base'" \
        || die "备份失败：$dst -> $bak/${base}（未修改远端目标）"
      ssh "${SSH_OPTS[@]}" "$HOST" "sudo -n test -s '$bak/$base'" \
        || die "备份文件为空或缺失：$bak/${base}（未修改远端目标）"
      backup_has_file=1
    else
      echo "WARN: 远端原文件不存在，跳过备份：$dst"
    fi
  done
  if [ "$backup_has_file" = "1" ]; then
    ssh "${SSH_OPTS[@]}" "$HOST" \
      "cd '$bak' && sudo -n sha256sum -- ${bases[*]} | sudo -n tee SHA256SUMS >/dev/null" \
      || die "写入备份校验和失败：$bak/SHA256SUMS（未修改远端目标）"
    echo "BACKUP_OK: $bak"
  else
    echo "BACKUP_EMPTY: 远端无旧文件可备份（${bak}）"
  fi

  # 2) scp 到远端临时目录。
  tmpd=$(ssh "${SSH_OPTS[@]}" "$HOST" "mktemp -d /tmp/adj-rerun-push.XXXXXX" 2>/dev/null) \
    || die "无法创建远端临时目录（备份保留在 ${bak}）"
  if [ -z "$tmpd" ]; then
    die "远端临时目录为空（备份保留在 ${bak}）"
  fi
  for i in "${!srcs[@]}"; do
    src="${srcs[$i]}"
    scp -q "${SSH_OPTS[@]}" "$REPO_DIR/$src" "$HOST:$tmpd/$src" \
      || { ssh "${SSH_OPTS[@]}" "$HOST" "rm -rf '$tmpd'" >/dev/null 2>&1 || true; \
           die "scp 上传失败：${src}（备份保留在 ${bak}）"; }
  done

  # 3) sudo -n install 原子覆盖。
  for i in "${!srcs[@]}"; do
    src="${srcs[$i]}"
    dst="${dsts[$i]}"
    ssh "${SSH_OPTS[@]}" "$HOST" \
      "sudo -n install -o root -g root -m 0755 '$tmpd/$src' '$dst'" \
      || { ssh "${SSH_OPTS[@]}" "$HOST" "rm -rf '$tmpd'" >/dev/null 2>&1 || true; \
           echo "ERROR: install 失败：${dst}（备份保留：${bak}；可用 --rollback '$bak' 还原）" >&2; \
           exit 1; }
  done

  # 4) 清理临时文件（非致命）并回验远端 sha256 等于 manifest。
  ssh "${SSH_OPTS[@]}" "$HOST" "rm -rf '$tmpd'" >/dev/null 2>&1 || true
  if ! remote_verify; then
    echo "ERROR: --push 后远端 sha256 回验失败；备份保留：${bak}；可执行 --rollback '$bak'" >&2
    exit 1
  fi
  echo "PUSH_OK: 已部署两份脚本并回验 sha256；备份目录 $bak"
  echo "NOTE: 本工具未启停任何服务、未触发批次续跑；运行态验收需另行按文档手工进行。"
}

do_rollback() {
  local bak="$ROLLBACK_DIR"
  case "$bak" in
    /var/backups/quant/adj-rerun-scripts-*) ;;
    *) die "--rollback 备份目录必须位于 /var/backups/quant/adj-rerun-scripts-* 下：$bak" ;;
  esac
  local entries
  entries=$(load_manifest) || die "manifest 读取失败"
  local failed=0
  local src dst mode owner want base
  while IFS=$'\t' read -r src dst mode owner want; do
    base=$(basename "$dst")
    if ! ssh "${SSH_OPTS[@]}" "$HOST" "sudo -n test -s '$bak/$base'"; then
      echo "ERROR: 备份缺失或为空：$bak/$base" >&2
      failed=1
      continue
    fi
    if ssh "${SSH_OPTS[@]}" "$HOST" "sudo -n install -o root -g root -m 0755 '$bak/$base' '$dst'"; then
      local got rec
      got=$(ssh "${SSH_OPTS[@]}" "$HOST" "sha256sum -- '$dst'" | awk '{print $1}')
      rec=$(ssh "${SSH_OPTS[@]}" "$HOST" "sudo -n cat '$bak/SHA256SUMS' 2>/dev/null" | awk -v p="$base" '$2==p {print $1; exit}')
      if [ -n "$rec" ] && [ "$got" != "$rec" ]; then
        echo "DRIFT(rollback): $dst 回滚后 sha256=$got 与备份记录=$rec 不一致" >&2
        failed=1
      elif [ -z "$rec" ] && [ "$got" != "$want" ]; then
        echo "DRIFT(rollback): $dst 回滚后 sha256=$got 与 manifest=$want 不一致（且无备份校验和记录）" >&2
        failed=1
      else
        if [ "$got" = "$want" ]; then
          echo "OK(rollback): $dst sha256=${got}（与 manifest 一致）"
        else
          echo "OK(rollback): $dst sha256=${got}（与备份校验和一致）"
        fi
      fi
    else
      echo "ERROR: 回滚安装失败：$dst" >&2
      failed=1
    fi
  done <<< "$entries"
  if [ "$failed" != "0" ]; then
    die "--rollback 未完全成功（备份目录保留：${bak}）"
  fi
  echo "ROLLBACK_OK: 已从 $bak 还原并校验 sha256"
}

case "$ACTION" in
  verify)
    local_verify || die "本地 manifest/仓库文件校验失败"
    remote_verify || die "远端 sha256 与 manifest 不一致或无法读取"
    echo "DEPLOY_VERIFY_OK: 本地与远端 sha256 均与 manifest 一致（只读，未写远端）"
    ;;
  push)
    local_verify || die "本地 manifest/仓库文件校验失败，未执行 --push"
    do_push
    ;;
  rollback)
    do_rollback
    ;;
esac
