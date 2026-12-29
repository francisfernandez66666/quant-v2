#!/usr/bin/env python3
# audit_gate_locks.py — 门禁判据的"元测试"：扫描 verify_changes.sh 里**退化模式**的假锁。
#
# 为什么需要它：2026-12-04 的三次复查每轮都靠人肉抓出一类假绿（go test 不存在用例恒绿、
# `if X in s else s` 退化成全文件扫描、`or ...` 恒真、`git diff` 提交后恒绿、
# `endswith("0.50")` 被 10.50 绕过、`find()` 未判 -1 空串恒真、`count()` 把注释算进去、
# 读门禁脚本自身的自指锁、切片无右边界）。把这些模式固化成规则，让"新假绿"能被自动发现，
# 而不是等下一轮人肉复查。
#
# 用法：`python3 scripts/audit_gate_locks.py [start_section] [end_section]`
#   缺省扫 §300–§304（本方案范围）；传 0 0 扫全脚本。
# 退出码：0=无命中；1=发现可疑假锁（逐条打印 段号:行号 模式 证据）；2=用法/解析错误。
# 只读：不改任何文件。
import re
import sys
from pathlib import Path

GATE = Path(__file__).resolve().parent / "verify_changes.sh"

# 规则表：每条 = (模式名, 正则, 说明)。按 here-doc 内的 python 源码逐行扫。
PY_RULES = [
    ("PY001", re.compile(r"if\s+[\"'][^\"']+[\"']\s+in\s+s\b[^:]*\belse\s+s\b"),
     "`if X in s else s` 退化：目标不存在时退化成全文件扫描，恒真"),
    ("PY002", re.compile(r"assert\s+[^\n]*\bor\b[^\n]*\bin\s+s\b"),
     "`assert ... or ... in s`：or 分支恒真风险（需人工确认不是有意的析取）"),
    ("PY003", re.compile(r"subprocess\.run\(\[\s*[\"']git[\"']\s*,\s*[\"']diff[\"']"),
     "`git diff` 断言：提交后工作区干净恒绿（且常看错文件）"),
    ("PY004", re.compile(r"\.endswith\(\s*[\"']\d+(\.\d+)?[\"']\s*\)"),
     "`endswith(数字串)`：10.50 会被 endswith('0.50') 绕过，须用数值比较"),
    ("PY005", re.compile(r"\.find\([^)]+\)\s*(?![<>]=?|\s*==|\s*!=)"),
     "`.find()` 结果未判 -1 就切片：-1 切片为空串，后续 not-in 断言恒真"),
    ("PY006", re.compile(r"\.count\([\"'][^\"']+[\"']\)\s*>=\s*\d"),
     "`.count(...)>=N`：注释行也算命中，调用被注释化仍绿"),
    ("PY007", re.compile(r"pathlib\.Path\([\"']scripts/verify_changes\.sh[\"']\)"),
     "自指锁：读门禁脚本自身，改掉被锁的段也发现不了"),
    ("PY008", re.compile(r"\.split\([^)]*,\s*1\)\s*\[1\]\s*(?!\.split)"),
     "切片无右边界：延伸到文件尾，别处出现目标字样即绿"),
    ("PY009", re.compile(r"assert\s+[\"'][^\"']+[\"']\s+in\s+s\s*(#.*)?$"),
     "裸 `assert 'X' in s`：字符串可能被函数定义/注释满足，须按函数体或剔注释判"),
]
# shell 行规则
SH_RULES = [
    ("SH001", re.compile(r"^go test\b(?![^\n]*-list)"),
     "`go test -run` 无 `-list` 存在性校验：用例删/改名时 `[no tests to run]` 返回 0 恒绿"),
]
# 例外：已知已修复或合理用法（文件路径片段匹配），不算命中
EXEMPT = []


def section_of(line_no, section_starts):
    cur = None
    for no, sid in section_starts:
        if no <= line_no:
            cur = sid
        else:
            break
    return cur or "-"


def main(argv):
    if len(argv) not in (1, 3):
        print("用法: audit_gate_locks.py [start_section] [end_section]  (例: 300 304 / 0 0=全脚本)")
        return 2
    lo, hi = (300, 313) if len(argv) == 1 else (int(argv[1]), int(argv[2]))
    text = GATE.read_text(encoding="utf-8")
    lines = text.splitlines()
    # 段头：echo "==> NNN ..."
    starts = []
    for i, l in enumerate(lines, 1):
        m = re.match(r'echo "==>\s+(\d+)\s', l)
        if m:
            starts.append((i, m.group(1)))
    in_py = False
    findings = []
    # §GATE-SPEEDUP P2：gate_go_session() 函数体内的存在性校验（-list + grep -c）
    # 是整个 helper 的不变量；函数体内的 -run 不再按「裸 go test -run」报假锁。
    go_session_lines = set()
    go_session_ok = False
    for idx, l in enumerate(lines, 1):
        if l.startswith("gate_go_session() {"):
            end = idx + 1
            while end <= len(lines) and lines[end - 1] != "}":
                end += 1
            body = lines[idx - 1:end]
            # 先登记函数体行号，再判它是否仍带 -list + grep -c：否则一旦有人删掉校验，
            # 行号集合会变空，反而把 helper 从扫描面里放走（假绿）。
            go_session_lines.update(range(idx, end + 1))
            if any("-list" in q for q in body) and any("grep -c" in q for q in body):
                go_session_ok = True
            break
    # SH001 的「存在性校验」以**同一段内前 8 行**有 -list 为准：门禁普遍写成
    # `go test -list ...` 紧接下一行 `go test -run ...`，按单行判会把成对写法误报成假锁。
    for i, l in enumerate(lines, 1):
        if l.startswith("python3 - <<'PY'"):
            in_py = True
            continue
        if in_py and l.strip() == "PY":
            in_py = False
            continue
        sid = section_of(i, starts)
        # gate_go_session 在驱动前言（不在任何编号段内），但它是 P2 合并测试调用的唯一入口；
        # 把它纳入每次范围扫描，才能让「helper 的 -list 被删」在任何改动段范围都新增 SUSPECT。
        in_go_session = i in go_session_lines
        if lo and not in_go_session:
            try:
                if not (lo <= int(sid) <= hi):
                    continue
            except ValueError:
                continue
        # gate_go_session 的函数体：不按段边界裁剪（它在驱动前言，不在任何编号段内）。
        # 函数体完好（同时含 -list 与 grep -c）时整段免报；一旦被删改，把其中
        # `go test ... -run` 行直接报 SH001，确保任何范围扫描都能看出 helper 退化。
        if in_go_session:
            if go_session_ok:
                continue
            if "go test" in l and "-run" in l:
                findings.append(("helper", i, "SH001",
                                 "`go test -run` 无 `-list` 存在性校验：用例删/改名时 `[no tests to run]` 返回 0 恒绿",
                                 l.strip()[:140]))
            continue
        rules = PY_RULES if in_py else SH_RULES
        for code, pat, desc in rules:
            if not pat.search(l):
                continue
            if any(x in l for x in EXEMPT):
                continue
            # SH001 例外：
            #  ① **同一段内**前 8 行已有 `-list` + `grep -c` 的存在性校验，属成对写法；
            #  ② 前 8 行有 `gate_go_session` 调用（helper 内部自带 `-list` 数量校验）。
            # 窗口取 8 行是因为门禁常写成「-list 检查 / 计数自增 / 注释 / 空行 / 复合 -run」
            # 这样的多行块；段边界不可跨（否则「删掉本段的 -list 检查」会被上一段的
            # -list 顶掉、锁就变哑了）。
            if code == "SH001":
                sec_start = max([no for no, _ in starts if no <= i] or [1])
                prev = lines[max(sec_start - 1, i - 9):i - 1]
                if any("go test" in q and "-list" in q and "grep -c" in q for q in prev):
                    continue
                if any("gate_go_session" in q and not q.lstrip().startswith("#") for q in prev):
                    continue
            findings.append((sid, i, code, desc, l.strip()[:140]))
    if not findings:
        print("AUDIT_OK: §%d–§%d 未发现退化模式假锁" % (lo, hi))
        return 0
    for sid, i, code, desc, src in findings:
        print("SUSPECT §%s line %d [%s] %s\n    %s" % (sid, i, code, desc, src))
    print("AUDIT_FOUND=%d  (需人工确认每一条是真假锁还是合理用法)" % len(findings))
    return 1


if __name__ == "__main__":
    sys.exit(main(sys.argv))
