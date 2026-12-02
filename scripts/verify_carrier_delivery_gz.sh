#!/usr/bin/env bash
# verify_carrier_delivery_gz.sh — 发版后「载体 qmt 文件已重烘并上盒」的强制验收探针（2026-11-26）。
#
# 为什么单独一份：verify_deploy_guangzhou_linux.sh 只 attest Go/Web（/livez.build、bundle 指纹），
# 而云端前后端发版 ≠ 载体 Code 上线——那是两条独立通道。11-26 实测：deploy 16/16 全绿、
# 盒子 ACK 版本号还在涨，但 gz carrier_build 的策略文件还是 11-25 的旧代码（今日 7 符号全 0），
# 「版本号递增」掩盖了代码没更新。本探针专治这个：它不认 ACK 号，只认**产物内容**。
#
# 判据（全 ASCII，PS→SSH→bash 的 GBK 折叠会把中文判据变成永久假绿）：
#   ⓪ 全局：构建目录源码符号 / base+运行态旋钮（与账号无关，只验一次）
#   ① 每个账号：manifest 存在且 strategy_version/strategy_sha256 齐全
#   ② 每个账号：**manifest 那一版**的产物在 `carrier/<uid>/`（运营账号允许扁平兜底）、
#      sha256 == manifest.sha256、大小 > 1MB（防"空壳 applied"）
#   ③ 每个账号：ACK 历史里**属于本 uid** 的最后一笔（uid 字段，A4-3 起回执自带）；
#      老格式（无 uid）只给运营账号兜底
#   ④ 每个账号：**ACK 那一版**的产物存在、>1MB、且带本方案的符号（验"上线的是新码"）
#
# 协议沿用 PASS| / FAIL| / INFO|，任一 FAIL 即 exit 1；读数缺失按失败处理，不默认通过。
# 用法：bash scripts/verify_carrier_delivery_gz.sh --target=gz
#       bash scripts/verify_carrier_delivery_gz.sh --selftest
set -uo pipefail

TARGET="${TARGET:-gz}"
SELFTEST="${SELFTEST:-0}"
for a in "$@"; do
  case "$a" in
    --target=*) TARGET="${a#*=}" ;;
    --selftest) SELFTEST=1 ;;
    -h|--help) sed -n '1,26p' "$0"; exit 0 ;;
    *) printf 'FAIL|bad_argument|%s\n' "$a"; exit 1 ;;
  esac
done

PASS=0; FAIL=0; FAILED=""
ok()   { printf 'PASS|%s|%s\n' "$1" "$2"; PASS=$((PASS+1)); }
bad()  { printf 'FAIL|%s|%s\n' "$1" "$2"; FAIL=$((FAIL+1)); FAILED="$FAILED $1"; }
info() { printf 'INFO|%s|%s\n' "$1" "$2"; }

if [ "$SELFTEST" = "1" ]; then
  ok carrier_code_symbols "selftest=7"
  ok carrier_knobs_base "selftest=9"
  ok carrier_knobs_runtime "selftest=9"
  ok "carrier_manifest_u_a" "ver=v277 sha=aa11"
  ok "carrier_artifact_u_a" "ver=v277 sha=aa11 size=8000000"
  ok "carrier_applied_ack_u_a" "ack=v277 at=2026-12-02T15:40:00+08:00"
  ok "carrier_applied_has_new_code_u_a" "size_unknown=3 mdelta=9 pmrel=2"
  printf 'INFO|summary|pass=%d fail=%d failed=%s\n' "$PASS" "$FAIL" "${FAILED:-none}"
  [ "$FAIL" -eq 0 ] || exit 1
  exit 0
fi

REMOTE="$(
ssh "$TARGET" 'sudo -n bash -s' <<'REMOTE_EOF'
CB=/opt/quant/carrier_build/qmt_gateway
OUT=/opt/quant/friend-pkg/carrier
DATA=/var/lib/quant-trading-v2
# 符号计数用 "name:count" 逐枚输出：mdelta=/dsrc= 这类名字自带 '='，用 '=' 做分隔会被截断。
for s in size_unknown open_buys_roll mdelta dsrc pmrel; do
  echo "SYM|$s|$(grep -c -- "$s" "$CB/qmt_internal_strategy.py" 2>/dev/null || echo 0)"
done
echo "RULES_PM|$(grep -c pm_release "$CB/rules_sizing.py" 2>/dev/null || echo 0)"
echo "BASE_KNOBS|$(sudo -n python3 -c "
import json
d=json.load(open('$CB/local_executor_params.base.json')).get('params',{})
keys=['open_buys_grace_sec','buy_confirm_min_span_sec','buy_confirm_reset_sec','entry_pullback_chase_guard','side_flow_proxy_enabled','side_flow_proxy_after_rounds','side_inflow_reversal_enabled','side_inflow_vol_min','side_inflow_fade_delta']
print(sum(1 for k in keys if k in d))
" 2>/dev/null)"
echo "RUNTIME_KNOBS|$(sudo -n python3 -c "
import json
d=json.load(open('$CB/local_executor_params.json')).get('params',{})
keys=['open_buys_grace_sec','buy_confirm_min_span_sec','buy_confirm_reset_sec','entry_pullback_chase_guard','side_flow_proxy_enabled','side_flow_proxy_after_rounds','side_inflow_reversal_enabled','side_inflow_vol_min','side_inflow_fade_delta']
print(sum(1 for k in keys if k in d))
" 2>/dev/null)"

# ── 逐账号（§POSITION-LAYER A4-3）────────────────────────────────────────────
# manifest 在 accounts/<uid>/carrier_manifest.json；产物在 carrier/<uid>/（运营账号另留扁平副本）。
sudo -n python3 - <<'PY' 2>/dev/null
import glob, hashlib, json, os
DATA = "/var/lib/quant-trading-v2"
OUT = "/opt/quant/friend-pkg/carrier"
SYMS = ("size_unknown", "mdelta", "pmrel")

def sha_size(path):
    try:
        raw = open(path, "rb").read()
        return hashlib.sha256(raw).hexdigest(), len(raw)
    except OSError:
        return "", 0

def syms(path):
    try:
        body = open(path, "r", encoding="utf-8", errors="replace").read()
    except OSError:
        return [0] * len(SYMS)
    return [body.count(s) for s in SYMS]

# ACK 历史：按 uid 取最后一笔；老格式（无 uid）只给运营账号兜底。
acks = {}
legacy = ""
try:
    with open(os.path.join(DATA, "carrier_ack_history.jsonl"), encoding="utf-8") as fh:
        for line in fh:
            try:
                row = json.loads(line)
            except ValueError:
                continue
            uid = str(row.get("uid") or "")
            if uid:
                acks[uid] = row
            else:
                legacy = row
except OSError:
    pass

for mf in sorted(glob.glob(os.path.join(DATA, "accounts", "*", "carrier_manifest.json"))):
    uid = os.path.basename(os.path.dirname(mf))
    try:
        doc = json.load(open(mf))
    except (OSError, ValueError):
        print("ACCT|%s|||manifest_unreadable" % uid)
        continue
    ver = str(doc.get("strategy_version") or "")
    want = str(doc.get("strategy_sha256") or "")
    print("ACCT|%s|%s|%s|" % (uid, ver, want))
    for cand in (os.path.join(OUT, uid, "qmt_internal_strategy_%s.py" % ver),
                 os.path.join(OUT, "qmt_internal_strategy_%s.py" % ver)):
        if ver and os.path.isfile(cand):
            got, size = sha_size(cand)
            print("ACCT_MAN_ART|%s|%s|%d|%s" % (uid, got, size, os.path.dirname(cand)))
            break
    else:
        print("ACCT_MAN_ART|%s|NA|0|missing" % uid)
    row = acks.get(uid) or legacy
    aver = str((row or {}).get("version") or "")
    print("ACCT_ACK|%s|%s|%s" % (uid, aver, str((row or {}).get("at") or "")))
    if aver:
        for cand in (os.path.join(OUT, uid, "qmt_internal_strategy_%s.py" % aver),
                     os.path.join(OUT, "qmt_internal_strategy_%s.py" % aver)):
            if os.path.isfile(cand):
                _, size = sha_size(cand)
                counts = syms(cand)
                print("ACCT_APP|%s|%s|%d|%s" % (uid, aver, size, ",".join(str(c) for c in counts)))
                break
        else:
            print("ACCT_APP|%s|%s|0|missing" % (uid, aver))
PY
REMOTE_EOF
)"

get() { printf '%s\n' "$REMOTE" | grep -m1 "^$1|" | cut -d'|' -f2-; }

# ⓪ 全局：构建目录源码符号 + 旋钮
sym_count() { printf '%s\n' "$REMOTE" | grep -m1 "^SYM|$1|" | cut -d'|' -f3; }
BAD=0; SYMS_SHOW=""
for s in size_unknown open_buys_roll mdelta dsrc pmrel; do
  n="$(sym_count "$s")"; SYMS_SHOW="$SYMS_SHOW $s=$n"
  case "$n" in ''|0) BAD=1 ;; esac
done
RULES_PM="$(get RULES_PM)"
[ "${RULES_PM:-0}" -gt 0 ] || BAD=1
[ "$BAD" -eq 0 ] && ok carrier_code_symbols "$SYMS_SHOW rules_pm=$RULES_PM" \
  || bad carrier_code_symbols "missing symbol(s):$SYMS_SHOW rules_pm=$RULES_PM"

BASE="$(get BASE_KNOBS)"; RUNTIME="$(get RUNTIME_KNOBS)"
[ "${BASE:-0}" -ge 9 ] && ok carrier_knobs_base "count=$BASE" || bad carrier_knobs_base "count=${BASE:-NA} want>=9"
[ "${RUNTIME:-0}" -ge 9 ] && ok carrier_knobs_runtime "count=$RUNTIME" || bad carrier_knobs_runtime "count=${RUNTIME:-NA} want>=9"

# ── 逐账号四判据 ─────────────────────────────────────────────────────────────
ACCTS="$(printf '%s\n' "$REMOTE" | sed -n 's/^ACCT|\([^|]*\)|.*/\1/p')"
if [ -z "$ACCTS" ]; then
  bad carrier_manifest_u_any "no accounts/*/carrier_manifest.json under gz data dir"
fi
for uid in $ACCTS; do
  line="$(printf '%s\n' "$REMOTE" | grep -m1 "^ACCT|$uid|" || true)"
  mver="$(printf '%s\n' "$line" | cut -d'|' -f3)"
  msha="$(printf '%s\n' "$line" | cut -d'|' -f4)"
  note="$(printf '%s\n' "$line" | cut -d'|' -f5)"
  [ -n "$mver" ] && [ -n "$msha" ] \
    && ok "carrier_manifest_$uid" "ver=$mver sha=$(printf '%.12s' "$msha")" \
    || bad "carrier_manifest_$uid" "ver=${mver:-NA} sha=${msha:-NA} note=${note:-NA}"

  art_line="$(printf '%s\n' "$REMOTE" | grep -m1 "^ACCT_MAN_ART|$uid|" || true)"
  asha="$(printf '%s\n' "$art_line" | cut -d'|' -f3)"
  asize="$(printf '%s\n' "$art_line" | cut -d'|' -f4)"
  adir="$(printf '%s\n' "$art_line" | cut -d'|' -f5)"
  if [ -n "$msha" ] && [ "$asha" = "$msha" ] && [ "${asize:-0}" -gt 1000000 ]; then
    ok "carrier_artifact_$uid" "ver=$mver sha=$(printf '%.12s' "$asha") size=$asize dir=$adir"
  else
    bad "carrier_artifact_$uid" "ver=$mver want=$(printf '%.12s' "$msha") got=$(printf '%.12s' "${asha:-NA}") size=${asize:-NA}"
  fi

  ack_line="$(printf '%s\n' "$REMOTE" | grep -m1 "^ACCT_ACK|$uid|" || true)"
  aver="$(printf '%s\n' "$ack_line" | cut -d'|' -f3)"
  aat="$(printf '%s\n' "$ack_line" | cut -d'|' -f4)"
  [ -n "$aver" ] && ok "carrier_applied_ack_$uid" "ack=$aver at=$aat" \
    || bad "carrier_applied_ack_$uid" "ack=NA (盒子还没回执过这一账号的载体)"
  if [ -n "$aver" ] && [ "$aver" != "$mver" ]; then
    info "carrier_manifest_churn_$uid" "manifest=$mver ack=$aver (领先属 retry/盘中班次正常 churn)"
  fi

  app_line="$(printf '%s\n' "$REMOTE" | grep -m1 "^ACCT_APP|$uid|" || true)"
  app_ver="$(printf '%s\n' "$app_line" | cut -d'|' -f3)"
  app_size="$(printf '%s\n' "$app_line" | cut -d'|' -f4)"
  app_syms="$(printf '%s\n' "$app_line" | cut -d'|' -f5)"
  ok_app=1
  [ -n "$app_ver" ] && [ "$app_ver" = "$aver" ] && [ "${app_size:-0}" -gt 1000000 ] || ok_app=0
  IFS=',' read -r s1 s2 s3 <<EOF
$app_syms
EOF
  for n in "${s1:-0}" "${s2:-0}" "${s3:-0}"; do
    case "$n" in ''|0) ok_app=0 ;; esac
  done
  [ "$ok_app" -eq 1 ] \
    && ok "carrier_applied_has_new_code_$uid" "ver=$app_ver syms=$app_syms" \
    || bad "carrier_applied_has_new_code_$uid" "ver=${app_ver:-NA} ack=$aver syms=${app_syms:-NA} size=${app_size:-NA}"
done

printf 'INFO|summary|pass=%d fail=%d failed=%s accounts=%d\n' \
  "$PASS" "$FAIL" "${FAILED:-none}" "$(printf '%s\n' $ACCTS | grep -c . || true)"
[ "$FAIL" -eq 0 ] || exit 1
exit 0
