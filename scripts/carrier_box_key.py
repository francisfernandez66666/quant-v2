#!/usr/bin/env python3
# carrier_box_key.py — §HUANGTAI §3.6（2026-12-07）「盒子 key 已分配」的单一判据。
#
# owner 裁决 #7：盒子相关的**计算与回传**只对"分配过盒子 key"的账号发生；
# 没分配 key 的账号**不下发、不回传**。此前两处判据都不够：
#   - carrier_bake_fanout_gz.accounts_with_carrier 用「qmt.enabled + 非环回网关/心跳」启发式；
#   - carrier_hot_reload_gz 的 SSH 兜底只看 BOX_SSH_HOST_<uid>（host 映射不是 key），
#     缺映射时是"跳过"而不是"排除"，下次有映射就自己跑回来。
#
# 本文件是那个单点：`accounts/<uid>/box_key.json` 存在、格式合法且未过期 ⇒ 已分配。
# 文件由分配 key 的安装动作写入（见 `--write`）；**文件内容不含任何 token**，
# key_id 只是分配标识，方便审计"这台盒子是哪一次装出来的"。
#
# 兼容期：没有该文件的账号一律按"未分配"处理（默认不下发、不回传），并打
# `CARRIER_NO_BOX_KEY uid=` 一次性告警，方便把漏分配的账号点出来。
#
# English: single source of truth for "this account was allocated a box key".
# The criteria is a small `accounts/<uid>/box_key.json` manifest (no secrets in it),
# not the old loopback/heartbeat heuristic and not the SSH host mapping.

import argparse
import datetime
import json
import os
import sys
import uuid

DEFAULT_DATA_DIR = "/var/lib/quant-trading-v2"


def _data_dir(data_dir=None):
    """每次调用现读，禁止在 import 期绑定（用例会打桩 QUANT_DATA_DIR）。"""
    if data_dir:
        return data_dir
    return os.environ.get("QUANT_DATA_DIR", DEFAULT_DATA_DIR)


def box_key_path(uid, data_dir=None):
    return os.path.join(_data_dir(data_dir), "accounts", str(uid), "box_key.json")


def _parse_ts(raw):
    text = str(raw or "").strip()
    if not text:
        return None
    try:
        # RFC3339；容忍结尾 Z（fromisoformat 在 3.7+ 认偏移）。
        return datetime.datetime.fromisoformat(text.replace("Z", "+00:00"))
    except ValueError:
        return None


def box_allocated_why(uid, data_dir=None, now=None):
    """返回 (bool, reason)。reason 只用于读数/告警，不参与业务判断。

    reason 取值：ok / no_uid / missing / bad_json / no_key_id / no_allocated_at / expired。
    """
    uid = str(uid or "").strip()
    if not uid:
        return False, "no_uid"
    path = box_key_path(uid, data_dir)
    try:
        with open(path, encoding="utf-8") as fh:
            doc = json.load(fh)
    except FileNotFoundError:
        return False, "missing"
    except (OSError, ValueError):
        return False, "bad_json"
    if not isinstance(doc, dict):
        return False, "bad_json"
    if not str(doc.get("key_id") or "").strip():
        return False, "no_key_id"
    if not str(doc.get("allocated_at") or "").strip():
        return False, "no_allocated_at"
    expires = _parse_ts(doc.get("expires_at"))
    if expires is not None:
        if expires.tzinfo is None:
            expires = expires.replace(tzinfo=datetime.timezone.utc)
        base = now or datetime.datetime.now(datetime.timezone.utc)
        if base.tzinfo is None:
            base = base.replace(tzinfo=datetime.timezone.utc)
        if base >= expires:
            return False, "expired"
    return True, "ok"


def box_allocated(uid, data_dir=None, now=None):
    """该账号是否被分配过盒子 key（扇出/烘焙/上行三处共用这一条判据）。"""
    ok, _why = box_allocated_why(uid, data_dir, now)
    return ok


def warn_if_missing(uid, data_dir=None, seen=None):
    """`CARRIER_NO_BOX_KEY uid=` 一次性告警（seen 传本轮已告警集合以免刷屏）。"""
    ok, why = box_allocated_why(uid, data_dir)
    if ok:
        return True
    tag = "%s:%s" % (uid, why)
    if seen is not None:
        if tag in seen:
            return False
        seen.add(tag)
    print("CARRIER_NO_BOX_KEY uid=%s reason=%s" % (uid, why))
    return False


def allocate(uid, data_dir=None, key_id=None, expires_at=None):
    """写一份分配记录（安装脚本在分配 key 时调用）。绝不写入 token。"""
    uid = str(uid or "").strip()
    if not uid:
        raise ValueError("uid required")
    path = box_key_path(uid, data_dir)
    os.makedirs(os.path.dirname(path), exist_ok=True)
    doc = {
        "uid": uid,
        "key_id": key_id or uuid.uuid4().hex,
        "allocated_at": datetime.datetime.now(datetime.timezone.utc)
        .isoformat(timespec="seconds")
        .replace("+00:00", "Z"),
    }
    if expires_at:
        doc["expires_at"] = str(expires_at)
    tmp = path + ".tmp"
    with open(tmp, "w", encoding="utf-8") as fh:
        json.dump(doc, fh, ensure_ascii=True, sort_keys=True, indent=2)
    os.replace(tmp, path)
    return path


def main(argv=None):
    ap = argparse.ArgumentParser(description="box key allocation manifest")
    ap.add_argument("--uid", required=True)
    ap.add_argument("--data-dir", default="")
    ap.add_argument("--key-id", default="")
    ap.add_argument("--expires-at", default="")
    ap.add_argument("--write", action="store_true", help="write the manifest (default: check only)")
    args = ap.parse_args(argv)
    if args.write:
        path = allocate(args.uid, args.data_dir or None, args.key_id or None,
                        args.expires_at or None)
        print("BOX_KEY_WRITTEN uid=%s path=%s" % (args.uid, path))
        return 0
    ok, why = box_allocated_why(args.uid, args.data_dir or None)
    print("BOX_KEY_ALLOCATED uid=%s allocated=%s reason=%s" % (args.uid, ok, why))
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(main())
