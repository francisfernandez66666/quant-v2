#!/usr/bin/env bash
# §B08-20261220 前端构建指纹校验：web/dist/BUILD_COMMIT 必须存在、是短 SHA，
# 且为当前 HEAD 的祖先或与 HEAD 树等价（web/ 源码自该 commit 起无未构建差异）。
# 用法：bash scripts/check_web_build_commit.sh [--selftest]
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
if [ "${1:-}" = "--selftest" ]; then
  TD="$(mktemp -d)"
  trap 'rm -rf "$TD"' EXIT
  mkdir -p "$TD/repo/web/dist" "$TD/repo/web/src"
  git -C "$TD/repo" init -q
  git -C "$TD/repo" config user.email selftest@example.invalid
  git -C "$TD/repo" config user.name selftest
  printf 'x\n' > "$TD/repo/web/src/a.js"
  git -C "$TD/repo" add . && git -C "$TD/repo" commit -qm init
  sha="$(git -C "$TD/repo" rev-parse --short HEAD)"
  printf '%s\n' "$sha" > "$TD/repo/web/dist/BUILD_COMMIT"
  WEB_BUILD_ROOT="$TD/repo" bash "$ROOT/scripts/check_web_build_commit.sh" >/dev/null
  printf 'not-a-sha\n' > "$TD/repo/web/dist/BUILD_COMMIT"
  if WEB_BUILD_ROOT="$TD/repo" bash "$ROOT/scripts/check_web_build_commit.sh" >/dev/null 2>&1; then
    echo "WEB_BUILD_COMMIT_SELFTEST_FAIL bad_format_not_caught"; exit 1
  fi
  printf '%s\n' "$sha" > "$TD/repo/web/dist/BUILD_COMMIT"
  printf 'y\n' > "$TD/repo/web/src/a.js"
  git -C "$TD/repo" add . && git -C "$TD/repo" commit -qm change
  if WEB_BUILD_ROOT="$TD/repo" bash "$ROOT/scripts/check_web_build_commit.sh" >/dev/null 2>&1; then
    echo "WEB_BUILD_COMMIT_SELFTEST_FAIL stale_web_tree_not_caught"; exit 1
  fi
  echo "WEB_BUILD_COMMIT_SELFTEST_OK"
  exit 0
fi
REPO="${WEB_BUILD_ROOT:-$ROOT}"
BC_FILE="$REPO/web/dist/BUILD_COMMIT"
if [ ! -f "$BC_FILE" ]; then
  echo "WEB_BUILD_COMMIT_FAIL missing $BC_FILE (run rm -rf dist && env -u VITE_SANDBOX_BUILD npm run build in web/)"
  exit 1
fi
BC="$(tr -d '\r\n' < "$BC_FILE")"
if ! printf '%s' "$BC" | grep -Eq '^[0-9a-f]{7,40}$'; then
  echo "WEB_BUILD_COMMIT_FAIL format=$BC"
  exit 1
fi
if ! git -C "$REPO" merge-base --is-ancestor "$BC" HEAD 2>/dev/null; then
  echo "WEB_BUILD_COMMIT_FAIL not_ancestor=$BC"
  exit 1
fi
if ! git -C "$REPO" diff --quiet "$BC" HEAD -- web/src web/public web/vite.config.js web/package.json 2>/dev/null; then
  echo "WEB_BUILD_COMMIT_FAIL web_tree_changed_since=$BC"
  exit 1
fi
HEAD_SHA="$(git -C "$REPO" rev-parse --short HEAD)"
echo "WEB_BUILD_COMMIT=OK build=$BC head=$HEAD_SHA"
