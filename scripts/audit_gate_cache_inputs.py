#!/usr/bin/env python3
"""门禁段级缓存输入完整性审计（只读，2026-12-29 门禁提速 P1-3）。

背景：P1 把缓存键从「整份 verify_changes.sh/manifest 摘要」改成「段体 + 本段依赖
helper + 本段 manifest 条目 + 段输入文件摘要」。缓存是否可信因此取决于每段
manifest.sections[sid] 是否覆盖了段体实际引用的全部仓库文件；漏声明会让该段在
上游文件变化后错误命中旧缓存（假绿）。

本脚本静态扫描每段体（非 heredoc、非注释代码行）中的仓库文件路径 token，与
manifest.sections[sid] ∪ manifest.global_globs 比对：
  - 输出 UNCOVERED\t<sid>\t<path>
  - 收尾输出 AUDIT_CACHE_INPUTS OK FOUND=0 或 AUDIT_CACHE_INPUTS FOUND=<n>
凡存在 UNCOVERED 的段不得进缓存（manifest pats 置 ["**"] 触发 wildcard_all 跳过分支）。
"""
import importlib.util
import os
import sys

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(HERE)
SPEC = importlib.util.spec_from_file_location("gate_sections", os.path.join(HERE, "gate_sections.py"))
gs = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(gs)

# 只认仓库顶层目录/文件前缀，避免把 URL 片段、日志文案里的路径误当输入依赖
ROOT_PREFIXES = (
    "cmd/", "internal/", "scripts/", "qmt_gateway/", "web/", "deploy/",
    "tools/", "docs/", "mobile/", "dist-guangzhou/", "runs/",
    "export_daily_bars_need", "go.mod", "go.sum", "AGENTS.md", "start.sh", ".gitignore",
)


def main():
    gate = os.path.join(HERE, "verify_changes.sh")
    lines = gs.read_lines(gate)
    mask = gs.heredoc_mask(lines)
    sections, _pe, _funcs = gs.parse(lines)
    manifest = gs.load_gate_manifest(ROOT)
    if manifest is None:
        print("AUDIT_CACHE_INPUTS FAIL manifest_missing")
        return 1
    smap = manifest.get("sections") or {}
    always = set(manifest.get("always_sections") or [])
    globs = list(manifest.get("global_globs") or [])
    repo_files = set(gs._iter_repo_files(ROOT))
    uncovered = []
    for sid, start, end, _title in sections:
        pats = list(smap.get(sid) or []) if sid in smap else []
        if sid in always or not pats or any("**" in p for p in pats):
            continue  # always_sections / 全通配段本来就不进内容缓存
        checks = pats + globs
        toks = set()
        for i in range(start, end):
            if mask[i]:
                continue
            line = lines[i].strip()
            if not line or line.startswith("#"):
                continue
            for raw in gs.PATH_TOKEN_RE.findall(line):
                tok = gs._norm_rel(raw).rstrip(".,;:)]}\"'")
                if not tok.startswith(ROOT_PREFIXES):
                    continue
                if tok not in repo_files:
                    continue
                toks.add(tok)
        for tok in sorted(toks):
            if not any(gs._glob_match(tok, p) for p in checks):
                uncovered.append((sid, tok))
    for sid, tok in uncovered:
        print("UNCOVERED\t%s\t%s" % (sid, tok))
    if uncovered:
        print("AUDIT_CACHE_INPUTS FOUND=%d" % len(uncovered))
    else:
        print("AUDIT_CACHE_INPUTS OK FOUND=0")
    return 0


if __name__ == "__main__":
    sys.exit(main())
