#!/bin/bash
# quant-disk-gc.sh — 广州云盘「可重建产物 + 日志」的日常回收腿（2026-11-30 owner 裁决）。
#
# 为什么需要它（不是"顺手优化"）：2026-11-30 15:30 的日备在根盘 97% 下写压缩包必 ENOSPC，
# 现场只能 `systemctl stop quant-backup` + 删 /tmp 快照才救回来。增长源全是**没人回收的产物**：
#   ① <DataDir>/carrier_build_out   每次热更烘一份 ~8.5MB 策略产物；11-27 一天 500 个（批量回填）
#   ② /opt/quant/friend-pkg/carrier ①的对内发布镜像（盒子按**精确版本名**拉取，只拉最新）
#   ③ /var/backups/quant/deploy-*   每次发版前的旧二进制/旧前端备份
#   ④ journald + rsyslog            默认无上限（实测 journal 1017MB、syslog.1 934MB）
#   ⑤ /tmp/gzdeploy、孤儿 /tmp/quant-backup.*   上传包与中断备份的残留
#
# 保留策略（每条都写清"为什么不是更激进 / 更保守"）：
#   · 产物保留 **60** 个版本 ≈ 最近 3 个交易日（交易日约 20 个/天）。盒子只按最新版本名拉取，
#     历史版本在盒上另有烘好的副本；60 是"三天内任何一次回滚都还找得到产物"的余量。
#   · deploy-* 保留最近 **3** 份（今天/昨天/前天各一次发版）。二进制回滚靠它，3 份足够。
#   · 日志保留 **14** 天（caddy 访问日志用于排障，两周以上的现场证据基本不再需要）。
#   · `*.bak_*` / `*.pre_*` 保留 **30** 天（它们是"改完立刻回滚"的取证件，30 天后已有日备覆盖）。
#
# 安全性纪律（改这一段前先读）：
#   · 只删**能重建**的东西；**绝不碰** live.db / trading.db / 日备 tar / accounts/ / restore_* 取证件。
#   · 日备正在跑时**不动** /tmp/quant-backup.*（那是它的在线快照）；孤儿目录要 12 小时以上才清。
#   · 任一步失败只记账、不让整条腿判红——磁盘回收失败不该连坐日备 timer（差一天回收不会写满盘）。
#   · 删除清单在 python 侧按显式白名单生成（不用 GNU `find -printf`/`stat -c`，那套在 macOS
#     上不存在，门禁就无法在本机真跑一遍；而"删文件的脚本只读字符串"不算验过）。
#   · `--dry-run` / `DISK_GC_DRY_RUN=1` 只打印将删项、一个字节都不动（上线自证与事后核对都靠它）。
set -uo pipefail
DATA_DIR="${QUANT_DATA_DIR:-/var/lib/quant-trading-v2}"
BACKUP_DIR="${BACKUP_OUT_DIR:-/var/backups/quant}"
CARRIER_KEEP="${DISK_GC_CARRIER_KEEP:-60}"
DEPLOY_KEEP="${DISK_GC_DEPLOY_KEEP:-3}"
LOG_DAYS="${DISK_GC_LOG_DAYS:-14}"
TMP_DAYS="${DISK_GC_TMP_DAYS:-7}"
EVIDENCE_DAYS="${DISK_GC_EVIDENCE_DAYS:-30}"
JOURNAL_MAX="${DISK_GC_JOURNAL_MAX:-300M}"
ORPHAN_MIN="${DISK_GC_ORPHAN_MIN:-720}"
# 以下五枚是**测试与排障用**的路径覆盖口（缺省就是生产路径，生产不传它们）。
PUB_DIR="${DISK_GC_PUB_DIR:-/opt/quant/friend-pkg/carrier}"
LOG_ROOT="${DISK_GC_LOG_ROOT:-/var/log}"
STAGE_DIR="${DISK_GC_STAGE_DIR:-/tmp/gzdeploy}"
TMP_ROOT="${DISK_GC_TMP_ROOT:-/tmp}"
EVIDENCE_DIRS="${DISK_GC_EVIDENCE_DIRS:-/opt/quant:$BACKUP_DIR}"
# journald / apt / systemctl 三件事在沙箱里没有意义（也会污染宿主），测试置 1 跳过。
SKIP_SYSTEM="${DISK_GC_SKIP_SYSTEM:-0}"
DRY_RUN="${DISK_GC_DRY_RUN:-0}"
for a in "$@"; do case "$a" in --dry-run) DRY_RUN=1 ;; esac; done

FREE_BEFORE_KB="$(df -kP / | awk 'NR==2{print $4}')"

# 日备状态：`systemctl is-active` 对 activating 返回非 0，**不能用** `|| echo unknown`
# （那会拼出 "activating\nunknown"，实测把读数和 printf 一起撑歪）。
# 显式覆盖口 DISK_GC_BK_STATE 让门禁能验"日备在跑时不动孤儿目录"这条负锁
# （沙箱里没有 quant-backup.service，只能把它当输入喂进来）。
BK_STATE="${DISK_GC_BK_STATE:-}"
if [ -z "$BK_STATE" ]; then
  if [ "$SKIP_SYSTEM" = "1" ]; then
    BK_STATE=skipped
  else
    BK_STATE="$(systemctl is-active quant-backup.service 2>/dev/null || true)"
    [ -n "${BK_STATE:-}" ] || BK_STATE=unknown
  fi
fi

if [ "$SKIP_SYSTEM" = "1" ]; then
  JOURNAL_MB=skipped
else
  JOURNAL_MB="$(journalctl --disk-usage 2>/dev/null | grep -oE '[0-9.]+[KMGT]' | head -1 || true)"
  [ -n "${JOURNAL_MB:-}" ] || JOURNAL_MB=unknown
fi

# ── 产物/备份/日志/临时件回收（python 侧，显式白名单 + 确定性字节统计）──
# 输出只含本脚本自己的 KEY=VALUE，bash 侧逐行 eval（词表固定，不做通用 eval）。
GC_OUT="$(DRY_RUN="$DRY_RUN" SKIP_SYSTEM="$SKIP_SYSTEM" BK_STATE="$BK_STATE" \
  DATA_DIR="$DATA_DIR" PUB_DIR="$PUB_DIR" BACKUP_DIR="$BACKUP_DIR" \
  STAGE_DIR="$STAGE_DIR" LOG_ROOT="$LOG_ROOT" TMP_ROOT="$TMP_ROOT" \
  EVIDENCE_DIRS="$EVIDENCE_DIRS" \
  CARRIER_KEEP="$CARRIER_KEEP" DEPLOY_KEEP="$DEPLOY_KEEP" LOG_DAYS="$LOG_DAYS" \
  TMP_DAYS="$TMP_DAYS" EVIDENCE_DAYS="$EVIDENCE_DAYS" ORPHAN_MIN="$ORPHAN_MIN" \
  python3 - <<'PY'
import os, sys, time

env = os.environ
dry = env.get("DRY_RUN") == "1"
now = time.time()
deleted_kb = 0
lines = []


def remove(path, is_dir=False):
    """删除一项并把大小记进 deleted_kb（dry-run 只打印）。"""
    global deleted_kb
    size = 0
    try:
        if is_dir:
            for root, _dirs, names in os.walk(path):
                for name in names:
                    try:
                        size += os.lstat(os.path.join(root, name)).st_size
                    except OSError:
                        pass
        else:
            size = os.lstat(path).st_size
    except OSError:
        size = 0
    deleted_kb += size // 1024
    if dry:
        print("DRY_DEL %s %s kb=%d" % ("dir" if is_dir else "file", path, size // 1024))
        return
    try:
        if is_dir:
            import shutil
            shutil.rmtree(path, ignore_errors=True)
        else:
            os.unlink(path)
    except OSError:
        pass


def keep_newest(directory, keep, prefix, suffix):
    """目录内按 mtime 倒序留前 keep 个（文件名必须同时满足前缀/后缀白名单）。"""
    if not os.path.isdir(directory):
        return 0
    items = []
    for name in os.listdir(directory):
        if not (name.startswith(prefix) and name.endswith(suffix)):
            continue
        path = os.path.join(directory, name)
        if not os.path.isfile(path):
            continue
        items.append((os.lstat(path).st_mtime, path))
    items.sort(reverse=True)
    pruned = items[keep:]
    for _mt, path in pruned:
        remove(path)
    return len(pruned)


def keep_newest_by_uid(directory, keep, prefix, suffix):
    """§POSITION-LAYER A4-4（§286 ⑦）：发布面按**账号**保留，不是全局 60 ÷ N。

    1:N 之后 `PUB_DIR` 是 `carrier/<uid>/qmt_internal_strategy_vNNN-*.py` 的树。
    全局只留 60 份会让 8 个账号各剩 7 份（≈3 个交易日的发布历史一下就没了，
    而盒子按**精确版本名**拉取，回滚要的就是那几份）。这里按第一层目录分组，
    **每组**各留 `keep` 份；根目录的扁平件（运营账号迁移期的旧副本）自成一组，
    行为与旧 `keep_newest` 完全一致。
    """
    if not os.path.isdir(directory):
        return 0
    groups = {}
    for name in os.listdir(directory):
        path = os.path.join(directory, name)
        if os.path.isdir(path):
            for inner in os.listdir(path):
                ipath = os.path.join(path, inner)
                if not (inner.startswith(prefix) and inner.endswith(suffix)):
                    continue
                if not os.path.isfile(ipath):
                    continue
                groups.setdefault(name, []).append((os.lstat(ipath).st_mtime, ipath))
        elif name.startswith(prefix) and name.endswith(suffix):
            groups.setdefault("", []).append((os.lstat(path).st_mtime, path))
    pruned = 0
    for _uid, items in groups.items():
        items.sort(reverse=True)
        for _mt, path in items[keep:]:
            remove(path)
            pruned += 1
    return pruned


def prune_old_dirs(directory, days):
    """删掉超过 days 天的**第一层目录**（账号 staging 树；被删账号留下的孤儿）。"""
    if not os.path.isdir(directory):
        return 0
    limit = now - days * 86400
    count = 0
    for name in os.listdir(directory):
        path = os.path.join(directory, name)
        try:
            st = os.lstat(path)
        except OSError:
            continue
        if not os.path.isdir(path) or st.st_mtime >= limit:
            continue
        remove(path, is_dir=True)
        count += 1
    return count


def prune_old_files(root, suffixes, days, max_depth=3, extra=None):
    """递归删「已轮转的旧日志」：后缀白名单 + 年龄闸（不做任何通配泛化）。"""
    if not os.path.isdir(root):
        return 0
    limit = now - days * 86400
    base_depth = root.rstrip("/").count("/")
    count = 0
    for cur, dirs, names in os.walk(root):
        depth = cur.rstrip("/").count("/") - base_depth
        if depth + 1 >= max_depth:
            dirs[:] = []
        for name in names:
            if not any(name.endswith(s) for s in suffixes):
                continue
            path = os.path.join(cur, name)
            try:
                st = os.lstat(path)
            except OSError:
                continue
            if not os.path.isfile(path) or st.st_mtime >= limit:
                continue
            if extra and not extra(name):
                continue
            remove(path)
            count += 1
    return count


def prune_dirs(parent, keep, prefix):
    if not os.path.isdir(parent):
        return 0
    items = []
    for name in os.listdir(parent):
        if not name.startswith(prefix):
            continue
        path = os.path.join(parent, name)
        if os.path.isdir(path) and not os.path.islink(path):
            items.append((os.lstat(path).st_mtime, path))
    items.sort(reverse=True)
    pruned = items[keep:]
    for _mt, path in pruned:
        remove(path, is_dir=True)
    return len(pruned)


def prune_evidence(directory, days):
    """过期取证件：bak_/bak-/pre_/pre- 四种命名，显式排除两库与 restore_*。"""
    if not os.path.isdir(directory):
        return 0
    limit = now - days * 86400
    count = 0
    for name in os.listdir(directory):
        if name.startswith(("live.db", "trading.db")):
            continue  # 两库的任何衍生件一律不碰
        if "restore" in name:
            continue
        if not any(tag in name for tag in (".bak_", ".bak-", ".pre_", ".pre-")):
            continue
        path = os.path.join(directory, name)
        try:
            st = os.lstat(path)
        except OSError:
            continue
        if not os.path.isfile(path) or st.st_mtime >= limit:
            continue
        remove(path)
        count += 1
    return count


def prune_orphan_tmp(parent, days_minutes, bk_state):
    """中断备份留下的孤儿快照：日备在跑时一律不动。"""
    if bk_state in ("active", "activating") or not os.path.isdir(parent):
        return 0
    limit = now - days_minutes * 60
    count = 0
    for name in os.listdir(parent):
        if not name.startswith("quant-backup."):
            continue
        path = os.path.join(parent, name)
        try:
            st = os.lstat(path)
        except OSError:
            continue
        if not os.path.isdir(path) or st.st_mtime >= limit:
            continue
        remove(path, is_dir=True)
        count += 1
    return count


counts = {}
counts["PRUNED_BUILD"] = keep_newest(os.path.join(env["DATA_DIR"], "carrier_build_out"),
                                     int(env["CARRIER_KEEP"]), "qmt_internal_strategy_v", ".py")
counts["PRUNED_PUB"] = keep_newest_by_uid(env["PUB_DIR"], int(env["CARRIER_KEEP"]),
                                          "qmt_internal_strategy_v", ".py")
# §POSITION-LAYER：每账号 staging 树（carrier_work/<uid>）——被删账号留下的孤儿按年龄清，
# 活账号的树每轮 rmtree 重建，mtime 永远是新的，所以这里碰不到它们。
counts["PRUNED_WORK"] = prune_old_dirs(os.path.join(env["DATA_DIR"], "carrier_work"),
                                       int(env["TMP_DAYS"]))
counts["PRUNED_DEPLOY"] = prune_dirs(env["BACKUP_DIR"], int(env["DEPLOY_KEEP"]), "deploy-")
counts["PRUNED_LOG"] = prune_old_files(env["LOG_ROOT"],
                                       (".gz", ".1", ".2", ".3", ".old"), int(env["LOG_DAYS"]))
counts["PRUNED_STAGE"] = prune_old_files(env["STAGE_DIR"], ("",), int(env["TMP_DAYS"]),
                                         max_depth=1)
counts["PRUNED_ORPHAN"] = prune_orphan_tmp(env["TMP_ROOT"], int(env["ORPHAN_MIN"]),
                                           env.get("BK_STATE", "unknown"))
counts["PRUNED_EVIDENCE"] = sum(
    prune_evidence(d, int(env["EVIDENCE_DAYS"]))
    for d in env["EVIDENCE_DIRS"].split(":") if d
)
counts["DELETED_KB"] = deleted_kb

for key, value in counts.items():
    print("%s=%d" % (key, value))
PY
)" || true

# 逐行只接受白名单键（不 eval 任意文本）
for kv in $GC_OUT; do
  case "$kv" in
    PRUNED_BUILD=*|PRUNED_PUB=*|PRUNED_WORK=*|PRUNED_DEPLOY=*|PRUNED_LOG=*|PRUNED_STAGE=*|PRUNED_ORPHAN=*|PRUNED_EVIDENCE=*|DELETED_KB=*)
      eval "export $kv" ;;
  esac
done

# ── 系统级两项（journald 真空 / apt 缓存），沙箱里跳过 ──
if [ "$DRY_RUN" != "1" ] && [ "$SKIP_SYSTEM" != "1" ]; then
  journalctl --vacuum-size="$JOURNAL_MAX" >/dev/null 2>&1 || true
  apt-get clean >/dev/null 2>&1 || true
fi

FREE_AFTER_KB="$(df -kP / | awk 'NR==2{print $4}')"
FREE_DELTA_KB=$(( ${FREE_AFTER_KB:-0} - ${FREE_BEFORE_KB:-0} ))

# 读面口径：reclaimed_kb 是**本脚本删掉的字节数**（确定性），free_delta_kb 是 df 前后差
# （日备/引擎随时在写盘，差值会被别人的写入抵消甚至变负——那是环境读数，不是回收读数）。
printf 'DISK_GC_RESULT=%s reclaimed_kb=%s free_delta_kb=%s free_after_kb=%s carrier_build_pruned=%s carrier_pub_pruned=%s work_pruned=%s deploy_pruned=%s logs_pruned=%s stage_pruned=%s orphan_pruned=%s evidence_pruned=%s journal_before=%s journal_max=%s backup_state=%s dry_run=%s\n' \
  "$([ "$DRY_RUN" = "1" ] && echo DRY || echo OK)" \
  "${DELETED_KB:-0}" "$FREE_DELTA_KB" "${FREE_AFTER_KB:-0}" \
  "${PRUNED_BUILD:-0}" "${PRUNED_PUB:-0}" "${PRUNED_WORK:-0}" "${PRUNED_DEPLOY:-0}" "${PRUNED_LOG:-0}" \
  "${PRUNED_STAGE:-0}" "${PRUNED_ORPHAN:-0}" "${PRUNED_EVIDENCE:-0}" \
  "${JOURNAL_MB:-unknown}" "$JOURNAL_MAX" "$BK_STATE" "$DRY_RUN"
