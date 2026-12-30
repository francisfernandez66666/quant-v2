#!/usr/bin/env python3
# backup_sqlite_snapshot.py §TQ-BACKUP（2026-12-30）：广州 Ubuntu 在线一致性 SQLite 快照/恢复工具。
#
# 只用 Python 标准库 sqlite3.Connection.backup，绝不裸 cp、绝不手删 -wal/-shm；
# 参数 allowlist 只接 dataDir 下已登记 trading.db/live.db；备份目录权限 0700；
# 产出 SHA256 + PRAGMA integrity_check=ok 的 manifest。恢复必须先校验 manifest，
# 且显式 --force-after-freeze 确认写面已冻结，仍用 SQLite backup API 写目标。
# English: online-consistent SQLite snapshot/restore via sqlite3 backup API with manifest.
import argparse
import hashlib
import json
import os
import sqlite3
import sys
import tempfile
from datetime import datetime, timezone
from pathlib import Path

ALLOWED_DB_NAMES = frozenset({"trading.db", "live.db"})
MANIFEST_NAME = "snapshot_manifest.json"


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            h.update(chunk)
    return h.hexdigest()


def integrity_check(path: Path) -> str:
    con = sqlite3.connect(f"file:{path}?mode=ro", uri=True)
    try:
        row = con.execute("PRAGMA integrity_check").fetchone()
        return str(row[0]) if row else "unknown"
    finally:
        con.close()


def resolve_source(data_dir: Path, db_name: str) -> Path:
    if db_name not in ALLOWED_DB_NAMES:
        raise ValueError(f"db not in allowlist: {db_name}")
    root = data_dir.resolve()
    src = (root / db_name).resolve()
    if src.parent != root or src.name not in ALLOWED_DB_NAMES:
        raise ValueError("source escapes dataDir allowlist")
    if not src.is_file():
        raise FileNotFoundError(f"source db missing: {src}")
    return src


def backup_snapshot(data_dir: Path, db_name: str, out_dir: Path) -> dict:
    """在线一致性快照：sqlite3 backup API + 0700 目录 + SHA256/integrity manifest。"""
    src = resolve_source(data_dir, db_name)
    out_dir.mkdir(parents=True, exist_ok=True)
    os.chmod(out_dir, 0o700)
    # 快照名含 db 名与 UTC 时间戳（秒+微秒避免同秒覆盖）。
    stamp = datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%S%fZ")
    snap = out_dir / f"{src.stem}_{stamp}.db"
    manifest = out_dir / f"{src.stem}_{stamp}.{MANIFEST_NAME}"
    src_con = sqlite3.connect(f"file:{src}?mode=ro", uri=True)
    dst_con = sqlite3.connect(snap)
    try:
        src_con.backup(dst_con)
    finally:
        dst_con.close()
        src_con.close()
    check = integrity_check(snap)
    if check != "ok":
        snap.unlink(missing_ok=True)
        raise RuntimeError(f"snapshot integrity_check failed: {check}")
    info = {
        "db_name": src.name,
        "source_path": str(src),
        "source_sha256": sha256_file(src),
        "snapshot_path": str(snap.resolve()),
        "snapshot_sha256": sha256_file(snap),
        "snapshot_bytes": snap.stat().st_size,
        "integrity_check": check,
        "created_at_utc": datetime.now(timezone.utc).isoformat(),
        "method": "sqlite3.Connection.backup",
    }
    manifest.write_text(json.dumps(info, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    os.chmod(snap, 0o600)
    os.chmod(manifest, 0o600)
    return info


def verify_manifest(snapshot: Path, manifest: Path | None) -> dict:
    if manifest is None:
        manifest = snapshot.with_suffix("")
        manifest = Path(str(manifest) + "." + MANIFEST_NAME)
    if not manifest.is_file():
        raise ValueError(f"manifest missing: {manifest}")
    info = json.loads(manifest.read_text(encoding="utf-8"))
    if info.get("integrity_check") != "ok" or info.get("method") != "sqlite3.Connection.backup":
        raise ValueError("manifest not a verified sqlite3 backup snapshot")
    if Path(info.get("snapshot_path", "")).resolve() != snapshot.resolve():
        raise ValueError("manifest path mismatch")
    got = sha256_file(snapshot)
    if got != info.get("snapshot_sha256"):
        raise ValueError("snapshot sha256 mismatch")
    if integrity_check(snapshot) != "ok":
        raise ValueError("snapshot integrity_check failed")
    return info


def restore_snapshot(snapshot: Path, target: Path, manifest: Path | None, force_after_freeze: bool) -> dict:
    """恢复：先校验 manifest，再用 SQLite backup API 写入目标（先写临时库再原子替换）。"""
    info = verify_manifest(snapshot, manifest)
    if not force_after_freeze:
        raise ValueError("restore 需显式 --force-after-freeze（确认 quant/quant-research/pydata/sealed 已停写）")
    target = target.resolve()
    if target.parent != snapshot.parent and not target.parent.is_dir():
        raise ValueError("target parent missing")
    src_con = sqlite3.connect(f"file:{snapshot}?mode=ro", uri=True)
    fd, tmp_name = tempfile.mkstemp(prefix=".restore_", suffix=".db", dir=str(target.parent))
    os.close(fd)
    tmp = Path(tmp_name)
    dst_con = sqlite3.connect(tmp)
    try:
        src_con.backup(dst_con)
    finally:
        dst_con.close()
        src_con.close()
    if integrity_check(tmp) != "ok":
        tmp.unlink(missing_ok=True)
        raise RuntimeError("restored temp db integrity_check failed")
    # 仅替换目标文件本身；不手删 -wal/-shm（由 SQLite 在打开时自行处理）。
    os.replace(tmp, target)
    os.chmod(target, 0o600)
    return {"restored_to": str(target), "snapshot_sha256": info["snapshot_sha256"], "integrity_check": "ok"}


def main(argv=None) -> int:
    ap = argparse.ArgumentParser(description="SQLite online-consistent snapshot/restore (stdlib backup API)")
    ap.add_argument("--data-dir", help="数据目录（只允许 trading.db/live.db）")
    ap.add_argument("--db", default="trading.db", help="数据库名：trading.db | live.db")
    ap.add_argument("--out", help="备份输出目录（0700）")
    ap.add_argument("--restore", help="已校验的快照 .db 路径")
    ap.add_argument("--target", help="恢复目标 .db 路径")
    ap.add_argument("--manifest", help="恢复时显式指定 manifest.json（默认同目录同名）")
    ap.add_argument("--force-after-freeze", action="store_true", help="确认全部写者已冻结后才允许恢复")
    args = ap.parse_args(argv)
    try:
        if args.restore:
            if not args.target:
                ap.error("--restore 需要 --target")
            res = restore_snapshot(Path(args.restore), Path(args.target),
                                   Path(args.manifest) if args.manifest else None,
                                   args.force_after_freeze)
            print("RESTORE_OK " + json.dumps(res, ensure_ascii=False))
        else:
            if not args.data_dir or not args.out:
                ap.error("备份需要 --data-dir 与 --out")
            info = backup_snapshot(Path(args.data_dir), args.db, Path(args.out))
            print("BACKUP_OK " + json.dumps(info, ensure_ascii=False))
    except Exception as e:  # noqa: BLE001 - CLI 错误统一打印并给非零退出
        print("BACKUP_FAILED " + str(e), file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
