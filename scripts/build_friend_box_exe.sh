#!/usr/bin/env bash
# ─────────────────────────────────────────────────────────────────────────────
# build_friend_box_exe.sh — 朋友 QMT 盒子一键 exe 的**永久唯一构建入口**（§404 / §5.2 / §5.9）。
#
# 职责边界：
#   ① 只做「调既有包构建器 → 交叉编译裸 exe → 同源码 --wrap 追加 zip+footer → 自证」；
#      白名单、deny、MANIFEST、contract_fp、包内逐字节复现全部仍归 build_friend_package.sh，
#      本脚本不重抄任何一份清单/deny/哈希逻辑（单一真源）。
#   ② 产物只写仓库外目录（默认 ${PKG_OUT:-${TMPDIR:-/tmp}/qmt-friend-pkg}）；
#      sidecar（friend-box.json / friend-box.ticket / overlay.conf）永不生成/打包/读取。
#   ③ 默认允许脏树但必须诚实标注 DIRTY=0|1|unknown 并打 BOX_EXE_BUILD_WARN=dirty_tree；
#      正式交付加 --require-clean：DIRTY!=0 拒绝出 exe、不覆盖已有产物。
#   ④ 任一步失败删本次半成品 exe 与临时目录；只打纯 ASCII 锚点。
#
# 用法：
#   scripts/build_friend_box_exe.sh                         # 自动取 HEAD 短 SHA 出 exe
#   scripts/build_friend_box_exe.sh --require-clean         # 正式交付：脏树拒绝
#   scripts/build_friend_box_exe.sh --out /tmp/out --tag rc1
#   scripts/build_friend_box_exe.sh --wireguard <msi>       # 透传包构建器嵌入 overlay
#   scripts/build_friend_box_exe.sh -Preview                # 只打印 BOX_EXE_PLAN 并调包构建器 -Preview
#   scripts/build_friend_box_exe.sh --check <pkg.zip|dir>   # 透传既有只读校验，不产 exe
# 锚点：
#   BOX_EXE_BUILD_EXIT=0 COMMIT= PKG= PKG_SHA256= EXE= EXE_SHA256= EXE_BYTES= FILES= ARTIFACTS=2 REPRO_OK=1 DIRTY=
#   BOX_EXE_BUILD_EXIT=1 reason=<dirty_tree|missing_tool:...|build_output_invalid|go_build_failed|wrap_failed|inspect_failed|check_failed|tamper_check_failed>
# ─────────────────────────────────────────────────────────────────────────────
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
PKG_OUT="${PKG_OUT:-${TMPDIR:-/tmp}/qmt-friend-pkg}"
WG_MSI=""
COMMIT=""
TAG=""
MODE="build"
REQUIRE_CLEAN=0
CHECK_PATH=""

# 参数解析：只接受白名单参数；不提供绕过包构建直接嵌目录的入口。
while [ $# -gt 0 ]; do
	case "$1" in
		--wireguard)
			[ $# -ge 2 ] || { echo "BOX_EXE_BUILD_EXIT=1 reason=missing_arg_wireguard"; exit 1; }
			WG_MSI="${2:-}"; shift 2 ;;
		--out)
			[ $# -ge 2 ] || { echo "BOX_EXE_BUILD_EXIT=1 reason=missing_arg_out"; exit 1; }
			PKG_OUT="${2:-}"; shift 2 ;;
		--commit)
			[ $# -ge 2 ] || { echo "BOX_EXE_BUILD_EXIT=1 reason=missing_arg_commit"; exit 1; }
			COMMIT="${2:-}"; shift 2 ;;
		--tag)
			[ $# -ge 2 ] || { echo "BOX_EXE_BUILD_EXIT=1 reason=missing_arg_tag"; exit 1; }
			TAG="${2:-}"; shift 2 ;;
		-Preview | --preview) MODE="preview"; shift ;;
		--require-clean) REQUIRE_CLEAN=1; shift ;;
		--check)
			[ $# -ge 2 ] || { echo "BOX_EXE_BUILD_EXIT=1 reason=missing_arg_check"; exit 1; }
			CHECK_PATH="${2:-}"; shift 2 ;;
		*)
			echo "BOX_EXE_BUILD_EXIT=1 reason=unknown_arg:$1"
			exit 2 ;;
	esac
done

# --check：既有只读校验语义，不产 exe（直接委托包构建器）。
if [ -n "$CHECK_PATH" ]; then
	bash "$ROOT/scripts/build_friend_package.sh" --check "$CHECK_PATH"
	exit $?
fi

# 工具前置检查：缺任何一枚立即失败，不静默跳过、不产出半成品。
for tool in git python3 go unzip shasum; do
	if ! command -v "$tool" >/dev/null 2>&1; then
		echo "BOX_EXE_BUILD_EXIT=1 reason=missing_tool:$tool"
		exit 1
	fi
done

# 脏树诚实标注：只看会进入 zip 的源路径（见 §5.9.1）；unknown 表示 git 取不到。
DIRTY="unknown"
if DIRTY_OUT="$(git -C "$ROOT" status --porcelain -- qmt_gateway/ deploy/qmt-friend/ deploy/qmt-win/ scripts/ 2>/dev/null)"; then
	if [ -z "$DIRTY_OUT" ]; then
		DIRTY="0"
	else
		DIRTY="1"
	fi
fi
if [ "$DIRTY" != "0" ]; then
	echo "BOX_EXE_BUILD_WARN=dirty_tree"
fi
if [ "$REQUIRE_CLEAN" = "1" ] && [ "$DIRTY" != "0" ]; then
	echo "BOX_EXE_BUILD_EXIT=1 reason=dirty_tree"
	exit 1
fi

# 默认 commit 与包构建器同源（git rev-parse --short HEAD）；显式 --commit 仅供测试/受控覆盖。
if [ -z "$COMMIT" ]; then
	COMMIT="$(git -C "$ROOT" rev-parse --short HEAD 2>/dev/null || true)"
	[ -n "$COMMIT" ] || COMMIT="unknown"
fi
case "$COMMIT" in
	*[!A-Za-z0-9._-]*) echo "BOX_EXE_BUILD_EXIT=1 reason=bad_commit"; exit 1 ;;
esac
if [ -n "$TAG" ]; then
	case "$TAG" in
		*[!A-Za-z0-9._-]*) echo "BOX_EXE_BUILD_EXIT=1 reason=bad_tag"; exit 1 ;;
	esac
fi

OUT_EXE="$PKG_OUT/qmt-friend-setup-${COMMIT}${TAG:+-$TAG}.exe"
PKG_ARGS=(--commit "$COMMIT" --out "$PKG_OUT")
[ -n "$WG_MSI" ] && PKG_ARGS+=(--wireguard "$WG_MSI")

# -Preview：只输出计划并调用包构建器 -Preview，不落盘 exe。
if [ "$MODE" = "preview" ]; then
	echo "BOX_EXE_PLAN=commit=$COMMIT out=$PKG_OUT exe=$OUT_EXE dirty=$DIRTY require_clean=$REQUIRE_CLEAN"
	bash "$ROOT/scripts/build_friend_package.sh" -Preview "${PKG_ARGS[@]}"
	exit $?
fi

# 本次构建的临时目录：所有中间产物都放这里，结束即清理。
TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/qmt-box-exe-XXXXXX")" || { echo "BOX_EXE_BUILD_EXIT=1 reason=tmpdir_failed"; exit 1; }
WROTE_RAW=0
WROTE_EXE=0
cleanup_tmp() { rm -rf "$TMP_DIR" 2>/dev/null || true; }
fail_exit() {
	local reason="$1"
	if [ "$WROTE_EXE" = "1" ]; then rm -f "$OUT_EXE" 2>/dev/null || true; fi
	if [ "$WROTE_RAW" = "1" ]; then rm -f "$TMP_DIR/raw.exe" 2>/dev/null || true; fi
	cleanup_tmp
	echo "BOX_EXE_BUILD_EXIT=1 reason=$reason"
	exit 1
}

# ② 包构建：唯一白名单/deny/MANIFEST/复现来源，解析其全部输出锚点。
PACKAGE_LOG="$TMP_DIR/package.log"
( cd "$ROOT" && bash scripts/build_friend_package.sh "${PKG_ARGS[@]}" ) >"$PACKAGE_LOG" 2>&1
PKG_RC=$?
cat "$PACKAGE_LOG"
[ "$PKG_RC" = "0" ] || fail_exit "build_output_invalid"

field() { awk -v k="$1" 'index($0,k"=")==1{print substr($0, length(k)+2)}' "$PACKAGE_LOG" | tail -1; }
is_field() { awk -v want="$1" '$0==want{f=1} END{exit(f?0:1)}' "$PACKAGE_LOG"; }
has_prefix() { awk -v p="$1" 'index($0,p)==1{f=1} END{exit(f?0:1)}' "$PACKAGE_LOG"; }

ZIP="$(field PKG)"
BUILD_COMMIT="$(field BUILD_COMMIT)"
FILES_N="$(field FILES)"
PKG_SHA256="$(field PKG_SHA256)"
CONTRACT_FP="$(field CONTRACT_FP)"
if [ -z "$ZIP" ] || [ ! -f "$ZIP" ] || [ -z "$FILES_N" ] || [ -z "$PKG_SHA256" ] || [ -z "$BUILD_COMMIT" ] || [ -z "$CONTRACT_FP" ]; then
	fail_exit "build_output_invalid"
fi
[ "$BUILD_COMMIT" = "$COMMIT" ] || fail_exit "build_output_invalid"
is_field "BUILD_EXIT=0" || fail_exit "build_output_invalid"
is_field "REPRO_OK=1" || fail_exit "build_output_invalid"
is_field "DENIED_HIT=0" || fail_exit "build_output_invalid"
has_prefix "ARTIFACTS=2 version=" || fail_exit "build_output_invalid"
ART_VER_LINE="$(awk 'index($0,"ARTIFACTS=2 version=")==1{print; exit}' "$PACKAGE_LOG")"
[ -n "${ART_VER_LINE#ARTIFACTS=2 version=}" ] || fail_exit "build_output_invalid"

# ③ 交叉编译裸 exe（Windows amd64；不改 go.mod；commit 从 -X main.buildCommit 注入）。
RAW_EXE="$TMP_DIR/raw.exe"
WROTE_RAW=1
if ! ( cd "$ROOT" && CGO_ENABLED=0 GOOS=windows GOARCH=amd64 GOFLAGS=-mod=mod \
	go build -trimpath -buildvcs=false -ldflags "-s -w -X main.buildCommit=$COMMIT" \
	-o "$RAW_EXE" ./cmd/friend_box_setup ) >"$TMP_DIR/go-build.log" 2>&1; then
	cat "$TMP_DIR/go-build.log"
	fail_exit "go_build_failed"
fi

# ④ 同源码 --wrap：footer 规范只有 cmd/friend_box_setup 一处实现，构建脚本不重抄 magic/字节序。
mkdir -p "$PKG_OUT" 2>/dev/null || fail_exit "wrap_failed"
WRAP_OUT="$TMP_DIR/wrap.log"
( cd "$ROOT" && go run ./cmd/friend_box_setup --wrap --zip "$ZIP" --in "$RAW_EXE" --out "$OUT_EXE" ) >"$WRAP_OUT" 2>&1
WRAP_RC=$?
cat "$WRAP_OUT"
WROTE_EXE=1
if [ "$WRAP_RC" != "0" ] || ! grep -qF 'BOX_WRAP_OK' "$WRAP_OUT"; then
	fail_exit "wrap_failed"
fi

# ⑤-1 只读自证：--inspect 必须打 BOX_INSPECT_OK 且 commit/contract_fp 与包构建一致。
INSPECT_OUT="$TMP_DIR/inspect.log"
( cd "$ROOT" && go run ./cmd/friend_box_setup --inspect "$OUT_EXE" ) >"$INSPECT_OUT" 2>&1
INSPECT_RC=$?
cat "$INSPECT_OUT"
if [ "$INSPECT_RC" != "0" ] || ! grep -qF "BOX_INSPECT_OK commit=$COMMIT files=" "$INSPECT_OUT" \
	|| ! grep -qF "contract_fp=$CONTRACT_FP " "$INSPECT_OUT"; then
	fail_exit "inspect_failed"
fi

# ⑤-2 解包 + 既有 --check（逐文件 SHA / artifacts=2）+ zip 与目录逐字节比对。
TMP_EXTRACT="$TMP_DIR/extract"
EXTRACT_OUT="$TMP_DIR/extract.log"
( cd "$ROOT" && go run ./cmd/friend_box_setup --extract "$OUT_EXE" --out "$TMP_EXTRACT" ) >"$EXTRACT_OUT" 2>&1
EXTRACT_RC=$?
cat "$EXTRACT_OUT"
if [ "$EXTRACT_RC" != "0" ] || ! grep -qF 'BOX_EXTRACT_OK' "$EXTRACT_OUT"; then
	fail_exit "check_failed"
fi
CHECK_OUT="$TMP_DIR/check.log"
( cd "$ROOT" && bash scripts/build_friend_package.sh --check "$TMP_EXTRACT/payload" ) >"$CHECK_OUT" 2>&1
CHECK_RC=$?
cat "$CHECK_OUT"
if [ "$CHECK_RC" != "0" ] || ! grep -qF 'CHECK_OK' "$CHECK_OUT" || ! grep -qF 'artifacts=2' "$CHECK_OUT"; then
	fail_exit "check_failed"
fi
if ! python3 - "$ZIP" "$TMP_EXTRACT" <<'PY'
import os, sys, zipfile
zp, out = sys.argv[1], sys.argv[2]
z = zipfile.ZipFile(zp)
seen = set()
for info in z.infolist():
    name = info.filename
    if name.endswith('/'):
        continue
    if not (name.startswith('payload/') or name == 'payload'):
        print('EXTRA_ZIP_ENTRY=' + name)
        sys.exit(1)
    rel = name[len('payload/'):] if name.startswith('payload/') else ''
    p = os.path.join(out, 'payload', *rel.split('/'))
    if not os.path.isfile(p):
        print('MISSING_EXTRACTED=' + name)
        sys.exit(1)
    with open(p, 'rb') as f:
        b = f.read()
    if b != z.read(info):
        print('BYTE_DIFF=' + name)
        sys.exit(1)
    seen.add(os.path.relpath(p, out).replace(os.sep, '/'))
actual = set()
root = os.path.join(out, 'payload')
for base, _, ns in os.walk(root):
    for n in ns:
        p = os.path.join(base, n)
        actual.add(os.path.relpath(p, out).replace(os.sep, '/'))
if actual != seen:
    print('DIR_ENTRY_DIFF')
    sys.exit(1)
print('EXTRACT_MATCH_OK entries=%d' % len(seen))
PY
then
	fail_exit "check_failed"
fi

# ⑤-3 反证：篡改尾 1 字节与截尾 16 字节都必须被 --inspect 拒绝（校验腿有牙才允许产出）。
python3 - "$OUT_EXE" "$TMP_DIR/tamper1.exe" "$TMP_DIR/trunc.exe" <<'PY'
import sys
src, t1, tr = sys.argv[1], sys.argv[2], sys.argv[3]
data = bytearray(open(src, 'rb').read())
open(t1, 'wb').write(data[:-1] + bytes([data[-1] ^ 0xFF]))
open(tr, 'wb').write(data[:-16])
PY
for bad in "$TMP_DIR/tamper1.exe" "$TMP_DIR/trunc.exe"; do
	BAD_OUT="$TMP_DIR/bad-inspect.log"
	( cd "$ROOT" && go run ./cmd/friend_box_setup --inspect "$bad" ) >"$BAD_OUT" 2>&1
	BAD_RC=$?
	if [ "$BAD_RC" = "0" ] || ! grep -qF 'BOX_INSPECT_FAIL' "$BAD_OUT"; then
		cat "$BAD_OUT"
		fail_exit "tamper_check_failed"
	fi
done

# ⑥ 成功锚点（唯一一行；EXE_SHA256/EXE_BYTES 由产物现算）。
EXE_SHA256="$(shasum -a 256 "$OUT_EXE" | awk '{print $1}')"
EXE_BYTES="$(wc -c <"$OUT_EXE" | tr -d ' ')"
[ -n "$EXE_SHA256" ] || fail_exit "check_failed"
cleanup_tmp
printf 'BOX_EXE_BUILD_EXIT=0 COMMIT=%s PKG=%s PKG_SHA256=%s EXE=%s EXE_SHA256=%s EXE_BYTES=%s FILES=%s ARTIFACTS=2 REPRO_OK=1 DIRTY=%s\n' \
	"$COMMIT" "$ZIP" "$PKG_SHA256" "$OUT_EXE" "$EXE_SHA256" "$EXE_BYTES" "$FILES_N" "$DIRTY"
exit 0
