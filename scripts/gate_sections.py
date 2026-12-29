#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""§P2-L（2026-10-07 修复批 波 4）门禁收集模式的段解析器。

为什么需要它（缺陷本体）：`scripts/verify_changes.sh` 在 `set -euo pipefail` 下顺序跑 108 段，
**第一条红就把整轮带走**，后面的段一行不跑。10-06 实录：§104 gofmt 判红 ⇒ §105–107 当轮零读数，
"改了 Go 文件但专项锁从没验过"这件事正是被这个机制埋掉的。`-collect` 要"跑完全部段、收集所有 FAIL、
末尾统一报数"，但把 108 段包成 108 个函数会动到每一段的退出契约（段内到处是 `exit 1`，
函数化后 `if ( set -e; sec ); then` 会把 errexit 关掉、`$1` 语义变掉、跨段变量交接断链），
风险远大于收益——所以这里只做**文本级装配**：把「前言 + 需要的 helper 定义 + 从某段起的尾体」
拼成一个临时脚本再执行，仓库里的门禁脚本一个字不改。

六个子命令（除 `emit` 写指定输出文件外全部只读）：

  sections <gate>                       段清单 + `TOTAL`（派生段数，任何等值锁的分母）
  helpers  <gate>                       跨段 helper 依赖（定义在前段、调用在后段的顶格函数）
  emit     <gate> <start> <out> <root>  生成"从段 start 跑到文件尾"的内层脚本
  classify <gate> <log> <rc>            按日志标记与退出码给本遍分类，输出机器可读键值
  summary  <gate> <work_dir>            汇总各遍 cls_*.txt，跑「四桶之和 == 派生总段数」
  check    <gate>                       前言副作用自检（emit 的正确性前提，见函数 docstring）

设计取舍（写下来免得下次被"顺手简化"掉）：
  * **heredoc 感知且引号感知**：门禁里有一行 `sed -n '/cat <<PSEOF/,/^PSEOF$/p'`，
    一把正则会把它当成真 heredoc 起点，于是从该行起全文被判成正文——段数只解析出 92、
    helper 依赖解析出 0，collect 会把"根本没跑到"读成"跑过了、全绿"。所以 `heredoc_opener()`
    逐字符跟踪引号，只认引号外的 `<<`。
  * **段边界靠注入标记，不靠 parse 日志里的 `==> N`**：段体内也会打印别的段号（镜像反证脚本、
    嵌套 fixture），按文本认必被污染。`emit` 在生成的尾体里每个段头前插一行
    `echo "GATE-SECTION-START <id>"`（只改生成物，不改仓库文件），classify 只认这个标记。
  * **尾体而不是单段**：一遍跑 start..EOF。全绿时 collect 与默认模式同成本（只跑一遍）；
    有 N 条红时才跑 N+1 遍。
  * **静默退出不算 PASS**：一段既不红、后面又没有别的段开始、日志里也没收尾标记 ⇒ SILENT（判红）。
    把「没验过」折算成「验过了」，正是本次改造要消灭的形态。
  * **读日志容错、读源码严格**（§P2-M，2026-10-07 整轮 -collect 第一轮实跑逼出来的）：
    段日志是别人写的字节（go test、pytest、ssh 回来的 PowerShell 读数、以及被 LC_CTYPE=C
    按字节截断的 echo），一个非法字节就把整遍分类打挂，汇总会读成「109 段全 MISSING」——
    那是把「全都验过」误报成「谁都没验」，与本枚改造的目标同形反了个方向。
    所以只有 `cmd_classify` 的日志入口用 errors=replace，源码入口保持严格（源文件坏了＝
    解析器读的不是人们以为在看的那份脚本，任何派生读数都不作数）。细节见 read_lines docstring。
"""

import fnmatch
import glob
import hashlib
import json
import os
import re
import subprocess
import sys
import time

# 段头：顶格 `echo "==> <编号> ...`（收尾的 `echo "==> 全部通过"` 没有编号，天然被排除）。
# §GATE-SELFACC（2026-10-15 批）：编号允许带小写字母后缀（`34b`／`34c` 这一形是本仓历史上
#   往老段后面追加新段时留下的），并且**整个编号串就是段的身份**。为什么不能只取数字：
#   `==> 34` / `==> 34b` / `==> 34c` 三行按旧口径解析出同一个 id 34，于是
#     ① `TOTAL_SECTIONS=len(ids)`=119 与四桶之和（按 id 去重只能到 117）天生对不上＝本批
#        PROGRESS 记的「TOTAL=116 vs 判数 114」那笔账；
#     ② 更要命的是 collect 的推进逻辑：红发生在第二个 34 时 classify 的 NEXT 仍是 34，
#        而 emit 的 `body_start` 按 `[s for s in sections if s[0]==start_id][0]` 取**第一处**，
#        下一遍从同一个红点重跑同样一段——直到 GATE_COLLECT_MAX_PASSES=60 用尽，
#        后面的段一条读数都没有，还烧满 60 遍尾体（2026-10-15 用 /tmp 最小夹具实测复现：
#        STARTED=1,2 / FAIL=2 / NEXT=2，emit 2 的尾体第一行落在 §甲）。
#   ⇒ 编号带后缀、身份唯一、重复即炸（见 parse() 的 uniqueness 守卫），三处坏法一起断根。
HEADER_RE = re.compile(r'^echo "==> (\d+[a-z]?)([^"]*)"')
DONE_TEXT = "==> 全部通过"
MARK_RE = re.compile(r'^GATE-SECTION-START ([0-9]+[a-z]?)$')
SKIP_RE = re.compile(r'^GATE-SKIP ([0-9]+[a-z]?) · (.*)$')
FUNC_RE = re.compile(r'^([A-Za-z_][A-Za-z0-9_]*)\s*\(\)\s*\{')
CD_RE = re.compile(r'^cd "\$\(dirname "\$0"\)/\.\."$')
DRIVER_BEGIN = "# >>> GATE-COLLECT-DRIVER"
DRIVER_END = "# <<< GATE-COLLECT-DRIVER"


def read_lines(path, errors=None):
    """按行读文本。

    **默认严格（errors=None＝utf-8 严格解码），只有读段日志时调用点显式给 errors="replace"。**
    两套口径不是洁癖，是 §P2-M（2026-10-07）那轮真实事故逼出来的：

      * 门禁**源文件**必须严格。源文件里出现非法 UTF-8 字节＝这个解析器读的根本不是人们
        以为在看的那份脚本，此时任何"派生段数 / helper 依赖"都不作数，宁可在解码处炸掉。
      * **段日志**必须容错。日志是别人（go test、pytest、ssh 回来的 PS 侧读数、被 LC_CTYPE=C
        按字节截断的 echo）写的字节，门禁不拥有它的编码质量。04:39 那轮整轮 -collect 的真实
        形态是：109 段全绿跑完、日志里只有一个被截成半截的中文标点（position 162180 一个
        0xe6），严格解码当场抛 UnicodeDecodeError ⇒ 分类器没有输出 ⇒ 汇总读成
        `BALANCE=MISSING:1,2,…,111`，把"一个字节不可读"放大成"整轮没有结论"。
        这恰好是 P2-L 要消灭的形状（"没验过"穿着"验过了"的衣服出场）的反面同族——
        "验过了"被读成"谁都没验"。所以日志侧按 replace 解码：坏字节换成 U+FFFD，
        段标记、GATE-SKIP 标记、收尾标记这些**判据依赖的 ASCII 结构**一个都不会因此改变。
    """
    with open(path, encoding="utf-8", errors=errors) as fh:
        return fh.read().split("\n")


def heredoc_opener(line):
    """找出本行**引号之外**的 heredoc 重定向，返回 (delimiter, 是否 <<-) 或 None。

    逐字符而不是正则：见模块 docstring 第一条取舍。行内注释之后的内容一律不看。
    """
    in_s = in_d = False
    i = 0
    found = None
    n = len(line)
    apos = chr(39)
    quot = chr(34)
    while i < n:
        c = line[i]
        if in_s:
            if c == apos:
                in_s = False
            i += 1
            continue
        if in_d:
            if c == "\\":
                i += 2
                continue
            if c == quot:
                in_d = False
            i += 1
            continue
        if c == apos:
            in_s = True
            i += 1
            continue
        if c == quot:
            in_d = True
            i += 1
            continue
        if c == "#":
            return found
        if c == "\\":
            i += 2
            continue
        if line.startswith("<<", i):
            if line.startswith("<<<", i):
                i += 3
                continue
            j = i + 2
            dash = False
            if j < n and line[j] == "-":
                dash = True
                j += 1
            while j < n and line[j] in " \t":
                j += 1
            quote = ""
            if j < n and line[j] in (apos, quot):
                quote = line[j]
                j += 1
            mm = re.match(r"[A-Za-z_][A-Za-z0-9_]*", line[j:])
            if mm:
                found = (mm.group(0), dash)
                i = j + len(mm.group(0))
                if quote and i < n and line[i] == quote:
                    i += 1
                continue
        i += 1
    return found


def heredoc_mask(lines):
    """in_heredoc[i]：第 i 行是否是 heredoc **正文**（起始行与结束行算 False）。

    结束定界符按 bash 语义只认顶格（`<<-` 允许制表缩进后顶格）。误判方向是安全的：
    少屏蔽一行 ⇒ 抽到的是普通文本，`bash -n` 立刻炸；多屏蔽一段 ⇒ 段数变少，
    由 `check` 的"派生段数过短即红"正锁接住。
    """
    mask = [False] * len(lines)
    delim = None
    allow_tabs = False
    for i, line in enumerate(lines):
        if delim is not None:
            body = line.lstrip("\t") if allow_tabs else line
            if body == delim:
                delim = None
                continue
            mask[i] = True
            continue
        opener = heredoc_opener(line)
        if opener is not None:
            delim, allow_tabs = opener
    return mask


def heredoc_openers(lines, mask):
    """opener_of[i]：若第 i 行是 heredoc **正文**（即 mask[i] 为 True），记它所属 opener 的行号；否则 -1。

    与 heredoc_mask 同一次 O(n) 扫描顺手算出，供 _heredoc_complete 把「回退到 opener」从
    O(body_start) 降到 O(1)：每段的单元装配不再从文件头重扫到段头（173 段累计 O(n²) 正是
    selftest / parallel_units 单段装配卡死的元凶）。
    """
    opener_of = [-1] * len(lines)
    delim = None
    allow_tabs = False
    start = -1
    for i, line in enumerate(lines):
        if delim is not None:
            body = line.lstrip("\t") if allow_tabs else line
            if body == delim:
                delim = None
                start = -1
                continue
            if start != -1:
                opener_of[i] = start
            continue
        opener = heredoc_opener(line)
        if opener is not None:
            delim, allow_tabs = opener
            start = i
    return opener_of


def section_of(sections, idx):
    for sid, start, end, _title in sections:
        if start <= idx < end:
            return sid
    return None


def parse(lines):
    """返回 (sections, prologue_end, funcs)；索引 0-based，区间左闭右开。

    段的身份是**编号整串**（`"34"`、`"34b"`），不是数字：见 HEADER_RE 上面那段成因。
    编号重复＝三段共用一个身份，classify/emit/summary 会把"跑过三段"折成"跑过一段"，
    还会让 collect 在第二个同id 段上原地打转（NEXT 指回同一个起点、emit 永远取第一处）。
    与其让汇总安静地少一段，不如解析当场炸：谁在同一天撞两个编号，谁就得当场改名。
    """
    mask = heredoc_mask(lines)
    heads = []
    for i, line in enumerate(lines):
        if mask[i]:
            continue
        m = HEADER_RE.match(line)
        if m:
            heads.append((m.group(1), i, m.group(2).strip().rstrip(".").strip()))
    if not heads:
        raise SystemExit('gate-parse: 没解析出任何段头（^echo "==> <编号>），先确认门禁脚本格式没被改坏')
    seen = {}
    for sid, start, _title in heads:
        seen.setdefault(sid, []).append(start + 1)
    for sid, rows in sorted(seen.items()):
        if len(rows) > 1:
            raise SystemExit(
                "gate-parse: 段编号 %s 重复出现在第 %s 行——collect 的推进按编号定位，同编号的多段会被折成一段"
                "（汇总少一段），红在第二段时下一遍还会从第一段重跑（最多烧满 GATE_COLLECT_MAX_PASSES 遍）。"
                "追加段请写成 %sb／%sc 这样的带后缀唯一编号，或直接用下一个新号" % (sid, ",".join(str(r) for r in rows), sid, sid))
    prologue_end = heads[0][1]
    sections = []
    for k, (sid, start, title) in enumerate(heads):
        end = heads[k + 1][1] if k + 1 < len(heads) else len(lines)
        sections.append((sid, start, end, title))
    funcs = []
    for i, line in enumerate(lines):
        # §P2-L 反证锤出来的一条：这里**不能**跳过前言（i < prologue_end）。
        # 前言里的 `py_tests()` 是十余段 Python 用例的唯一入口，把它当"非函数副作用语句"排除掉，
        # 后果不是报错而是**内层脚本安静地少搬一个函数**——collect 跑到调用它的那段时报
        # `py_tests: command not found`，读数是"段判红"而不是"装配坏了"，正是本枚改造要防的形态。
        # 正确姿势是全部收集，靠 `section_of()` 返回 None 来区分"前言定义"与"段内定义"。
        if mask[i]:
            continue
        fm = FUNC_RE.match(line)
        if not fm:
            continue
        name = fm.group(1)
        closer = None
        j = i + 1
        while j < len(lines):
            if not mask[j] and lines[j].rstrip() == "}":
                closer = j
                break
            j += 1
        if closer is None:
            raise SystemExit("gate-parse: 函数 %s（第 %d 行）找不到顶格 `}`，helper 抽取无法继续" % (name, i + 1))
        if line.count("{") > 1 and closer == i + 1:
            # 定义行内还有别的 `{` 却次行就顶格 `}` ⇒ 多半是被截断的假结尾（宁可炸也不静默少搬）。
            raise SystemExit("gate-parse: 函数 %s（第 %d 行）的结尾可疑（定义行内含多个 `{`）" % (name, i + 1))
        funcs.append((name, i, closer + 1, section_of(sections, i)))
    return sections, prologue_end, funcs


def word_re(name):
    return re.compile(r'(?<![\w])' + re.escape(name) + r'(?![\w])')


_CSH_CACHE = {}


def cross_section_helpers(sections, funcs, lines, mask):
    """定义在某段、被更晚的段**调用**（注释与 heredoc 正文里的提及不算调用）的顶格函数。

    纯函数（只依赖传入的 lines/mask/sections/funcs），故按 id(lines) 记忆化：_assemble 在
    selftest / parallel_units 里对 173 段各调一次，若不缓存就是 173 × O(funcs×sections×lines)
    的 O(n³) 量级——实测单段装配卡死的真凶。缓存后整轮只算一次。
    """
    key = id(lines)
    if key in _CSH_CACHE:
        return _CSH_CACHE[key]
    first_by_name = {}
    for name, start, end, sid in funcs:
        if name not in first_by_name:
            first_by_name[name] = (start, end, sid)
    out = []
    for name, (pstart, _e, producer) in sorted(first_by_name.items()):
        if producer is None:
            continue  # 前言里的定义本来就会搬，不属于"跨段搬运"
        own_sections = {sid for _n, _a, _b, sid in funcs if _n == name}
        consumers = []
        pat = word_re(name)
        for cs, cstart, cend, _t in sections:
            # "被更晚的段调用"按**文件位置**判，不按编号比大小：编号自 §GATE-SELFACC 起是字符串
            #   （`34b` 与 `34` 比大小会当场 TypeError），而段的先后本来就以行序为准。
            if cstart <= pstart or cs in own_sections:
                continue
            hit = False
            for i in range(cstart, cend):
                if mask[i] or lines[i].lstrip().startswith("#"):
                    continue
                if FUNC_RE.match(lines[i]) and lines[i].startswith(name + "()"):
                    continue  # 重定义行本身不算调用
                if pat.search(lines[i]):
                    hit = True
                    break
            if hit:
                consumers.append(cs)
        if consumers:
            out.append((name, producer, consumers, len(own_sections) > 1))
    _CSH_CACHE[key] = out
    return out


def cmd_sections(gate):
    lines = read_lines(gate)
    sections, prologue_end, _funcs = parse(lines)
    for sid, start, end, title in sections:
        print("%s\t%d\t%d\t%s" % (sid, start + 1, end + 1, title[:70]))
    print("TOTAL\t%d\tPROLOGUE\t%d" % (len(sections), prologue_end))


def cmd_helpers(gate):
    lines = read_lines(gate)
    mask = heredoc_mask(lines)
    sections, _pe, funcs = parse(lines)
    deps = cross_section_helpers(sections, funcs, lines, mask)
    for name, producer, consumers, dup in deps:
        print("%s\tdef@%s\tuse@%s%s" % (name, producer, ",".join(str(c) for c in consumers),
                                        "\t(同名重复定义)" if dup else ""))
    print("HELPDERIVED\t%d" % len(deps))


def build_inner(gate, start_id, end_id, root):
    """内层脚本文本：前言（set/cd + 顶格函数定义）+ 跨段 helper 搬运 + 带标记的尾体。

    `end_id=None` 表示跑到文件尾（旧 `emit` 尾体语义）；`end_id=<某段号>` 表示只跑到该段
    **之前**（即「单段单元」或任意区间）。并行收集模式用后者把每一段装配成自包含独立脚本，
    跨段变量/helper 依赖靠「把更早段定义的 helper 一并搬进前言」消除——消费段自带所需 helper，
    不需要运行时串行。
    """
    lines = read_lines(gate)
    mask = heredoc_mask(lines)
    sections, _pe, funcs = parse(lines)
    return _assemble(lines, mask, sections, funcs, gate, start_id, end_id, root)


def _heredoc_complete(lines, mask, opener_of, body_start, body_end):
    """把区间 [body_start, body_end) 调整到最近的 heredoc 边界，保证单元内 heredoc 全部闭合。

    为什么必须：emit-one 取 [某段头, 下一段头) 时，若该段尾有个 heredoc 开在下段才闭合（或上段
    开的 heredoc在本段头仍未闭），直接切会得到"未闭合 heredoc"——bash 解析卡 stdin 等终止符，
    bash -n 都挂。延伸到 opener / terminator 即可。延伸到 terminator 可能把下一段头也带进来
    （那一段头在 heredoc 体内＝数据、不会被执行，无害）；延伸到 opener 可能把上一段尾带进来
    （同理是 heredoc 数据）。两种情况都不影响被装配段的判据，只保证语法完整不自锁。

    opener_of[i] 是 heredoc_openers() 预计算的「逐行 opener 行号」（-1 表示不在 heredoc 体内），
    把原实现「从文件头重扫到 body_start」的 O(body_start)（173 段累计 O(n²)）降到 O(1)；
    向前延伸到闭合则直接读 mask（已编码整份文件的 heredoc 结构），O(段长)。
    """
    n = len(lines)
    # body_start 落在未闭合 heredoc 体内 ⇒ 回退到该 heredoc 的 opener（O(1)）。
    if body_start < n and opener_of[body_start] != -1:
        body_start = opener_of[body_start]
    # body_end 若落在 heredoc 体内 ⇒ 向前延伸到闭合行（mask 已含整份结构，O(段长)）。
    while body_end < n and mask[body_end]:
        body_end += 1
    return body_start, body_end


def _assemble(lines, mask, sections, funcs, gate, start_id, end_id, root, deps=None, opener_of=None,
              exports=None, producer_vars=None, work=None):
    """build_inner 的无重解析内核：接收已解析的 lines/mask/sections，产出内层脚本文本。

    emit-one / selftest / parallel_units 各自只解析一次门禁文件，再对 173 段反复调用本函数，
    避免每段重跑 heredoc_mask 的逐字符扫描（21k 行 × 173 段会拖垮自检与调度）。

    `deps` / `opener_of` 是预计算的跨段 helper 依赖与 heredoc opener 数组；173 段循环调用时由
    调用方算一次传入，避免每段重算（cross_section_helpers 是 O(funcs×sections×lines) 的纯函数，
    已按 id(lines) 记忆化兜底；opener_of 同理用 heredoc_openers 一次 O(n) 算出）。两个参数都缺省
    None ⇒ 函数内惰性补全，保持 build_inner / cmd_emit_one 旧调用形态不破。
    """
    ids = [s[0] for s in sections]
    if start_id not in ids:
        raise SystemExit("gate-emit: 段号 %s 不在派生段清单里（共 %d 段）" % (start_id, len(ids)))
    body_start = [s for s in sections if s[0] == start_id][0][1]
    # 段的"先后"一律按文件位置比，不按编号比大小：编号是字符串（`34b`），而且历史上确有
    #   带后缀的编号排在纯数字编号后面（§GATE-SELFACC）。order 就是派生段清单的下标。
    order = {sid: k for k, sid in enumerate(ids)}
    start_pos = order[start_id]
    if end_id is None:
        body_end = len(lines)
    else:
        if end_id not in order:
            raise SystemExit("gate-emit: 结束段号 %s 不在派生段清单里" % end_id)
        body_end = [s for s in sections if s[0] == end_id][0][1]
    # 不允许在 heredoc 体内截断：emit-one 的区间 [start, next) 可能把"开头在本段、结束在下段"的
    # heredoc 腰斩 ⇒ 单元里出现未闭合 heredoc ⇒ bash 解析时卡 stdin 等终止符（bash -n 也会挂）。
    # 把区间两端都延伸到最近的 heredoc 边界，保证单元里的 heredoc 全部完整闭合。
    if opener_of is None:
        opener_of = heredoc_openers(lines, mask)
    body_start, body_end = _heredoc_complete(lines, mask, opener_of, body_start, body_end)

    prelude = []
    prelude_names = []
    for name, s, e, sid in funcs:
        if sid is not None:
            continue
        prelude.append("\n".join(lines[s:e]))
        prelude_names.append(name)

    if deps is None:
        deps = cross_section_helpers(sections, funcs, lines, mask)
    for name, producer, consumers, _dup in deps:
        if not any(order[c] >= start_pos for c in consumers if c in order):
            continue
        if name in prelude_names:
            continue
        for n2, s2, e2, sid2 in funcs:
            if n2 == name and (sid2 is None or order.get(sid2, -1) < start_pos):
                prelude_names.append(name)
                prelude.append("# helper %s：原定义在第 %d 行（段 %s），collect 前置搬运" % (name, s2 + 1, sid2))
                prelude.append("\n".join(lines[s2:e2]))
                break

    tail = []
    for i in range(body_start, body_end):
        if not mask[i]:
            m = HEADER_RE.match(lines[i])
            if m:
                tail.append('echo "GATE-SECTION-START %s"' % m.group(1))
        tail.append(lines[i])

    # 并行跨进程变量桥接（gate_need 语义保真）：消费段在段体之前 source 各生产者段导出的环境变量文件。
    # 串行尾体模式下，生产者段与消费段跑在同一个 bash 作用域，IP_HITS 这类"前段派生的读数"天然可见；
    # 孤立单元里消费段的进程读不到，gate_need 会把消费段永远判成 SKIP（假信号）。用文件桥接复刻串行语义：
    # 生产者成功退出时把流动变量 declare -p 落盘，消费段启动即 source；生产者失败（文件不写）⇒ 消费段
    # 读不到 ⇒ 也 SKIP，与串行 collect「前段红⇒本遍尾体死在那段、下一遍从其后起重跑、消费段同样读不到 SKIP」同形。
    if exports and start_id in exports and work:
        for _p in exports[start_id]:
            # §P2-LP：`set -e` 下 `source 缺失文件 || true` 仍会整脚本退出（bash 实测怪癖），
            # 必须用 if 判存在。生产者段红 ⇒ 不写导出文件 ⇒ 消费段读不到变量但能继续跑
            # （它自己的判定/未绑定变量会给出它自己的读数，而不是装配级静默死）。
            tail.insert(0, 'if [ -f "%s/gate_exports_%s.sh" ]; then source "%s/gate_exports_%s.sh"; fi'
                       % (work, _p, work, _p))

    # 生产者侧：成功退出时把流动变量落盘（见上面 source 注释）。仅 exit 0 才写，失败不写。
    extra = []
    if producer_vars and start_id in producer_vars and work:
        evars = " ".join(sorted(set(producer_vars[start_id])))
        extra.append('GATE_EXPORTS_FILE="%s/gate_exports_%s.sh"' % (work, start_id))
        # §P2-LP（2026-12-01）：EXIT trap 的返回值会覆盖脚本退出码——生产者段绿着跑完，
        # 却因 `declare -p` 撞到未绑定变量被 trap 拉成 rc=1（§23/§93/§106/§110 假红实录）。
        # trap 内部必须自吞错误；源文件缺失同理（消费段侧 source 前判存在）。
        extra.append(
            "trap 'if [ \"$?\" = \"0\" ]; then declare -p %s >> \"$GATE_EXPORTS_FILE\" 2>/dev/null || true; fi' EXIT" % evars)

    parts = [
        "#!/usr/bin/env bash",
        "# §P2-L collect 内层脚本：由 scripts/gate_sections.py 装配，只跑段 %s%s。" % (
            start_id, " 起到文件尾" if end_id is None else " 单段（含全部更早 helper）"),
        "# 仓库里的段体一字未改；变的只有 cd 目标（相对 $0 会指向 /tmp）与前置 helper 搬运。",
        "set -euo pipefail",
        'cd "%s"' % root,
        # §GZ-UBUNTU（11-07 批起）文件尾总闸被 emit 带进段尾（emit 本就「跑到文件尾」）；它的
        # 注释自述「段体被搬进临时脚本执行时也指得回仓内 scripts/」——所以这里必须把主脚本的
        # GATE_SELF_ABS 等值定义补进内层前言。11-07→11-10 三个批次里任何一段 single-emit 都以
        # 「GATE_SELF_ABS: unbound variable」收尾＝不是判据红、是装配器漏写定义（§173 的假红即此）。
        "GATE_SELF_ABS=\"%s\"" % os.path.abspath(gate),
        "\n".join(extra),
        "\n".join(prelude),
        "\n".join(tail).rstrip("\n"),
    ]
    if end_id is not None:
        # 单段单元（-collect-parallel / emit-one）：classify 以 DONE 标记区分
        # "跑完没结论"与"正常收尾"。单段单元天然不会打印文件尾的 `==> 全部通过`，
        # 不补一行就会 273 段全被判 SILENT（2026-12-01 smoke 实测）。
        tail_joined = "\n".join(tail).rstrip("\n")
        if not tail_joined.endswith(DONE_TEXT):
            parts.append('echo "%s"' % DONE_TEXT)
    text = "\n".join(p for p in parts if p != "") + "\n"
    return text, prelude_names


def prologue_assignments(gate):
    """前言里的标量赋值（GATE_ROOT_ABS / GATE_SECTIONS_PY / GATE_COLLECT_MAX_PASSES…）。

    内层脚本只搬「函数定义」；但这些前言标量被很多段直接读（§112 镜像复制用
    GATE_ROOT_ABS），单段单元里就成了 unbound variable——串行 collect 不炸是因为
    尾体模式整段顺序执行时它们恰好还在。并行单段必须显式带上。
    """
    lines = read_lines(gate)
    mask = heredoc_mask(lines)
    sections, prologue_end, funcs = parse(lines)
    func_lines = set()
    for _n, s, e, _sid in funcs:
        for i in range(s, e):
            func_lines.add(i)
    driver_zone = [False] * len(lines)
    inside = False
    for i, line in enumerate(lines):
        if line.startswith(DRIVER_BEGIN):
            inside = True
        if i < prologue_end:
            driver_zone[i] = inside
        if line.startswith(DRIVER_END):
            inside = False
    out = []
    seen = set()
    for i in range(prologue_end):
        if mask[i] or i in func_lines:
            continue
        # 注意：不排除 driver 区——GATE_ROOT_ABS / GATE_SECTIONS_PY 等前言标量定义在
        # DRIVER 标记之间，单段单元同样需要它们（§112 镜像复制、§P2-LP 自身都读）。
        m = re.match(r'^([A-Za-z_][A-Za-z0-9_]*)="(.*)"$', lines[i].rstrip("\n"))
        if m and m.group(1) not in seen:
            seen.add(m.group(1))
            out.append((m.group(1), m.group(2)))
    return out


def cmd_emit(gate, start_id, out_path, root):
    # start_id 原样传（字符串编号，可能是 `34b`）；旧口径的 int() 会把带后缀的编号当场炸掉。
    # end_id=None ⇒ 跑到文件尾（旧尾体语义，串行 -collect 仍用这条）。
    text, prelude_names = build_inner(gate, start_id, None, root)
    with open(out_path, "w", encoding="utf-8") as fh:
        fh.write(text)
    os.chmod(out_path, 0o755)
    sys.stderr.write("gate-emit: %s start=§%s lines=%d prelude=%s\n" % (
        out_path, start_id, text.count("\n"), ",".join(prelude_names) or "-"))


def next_section_id(sections, sid):
    """返回 sid 在派生段清单里的下一编号；sid 是最后一段时返回 None。"""
    ids = [s[0] for s in sections]
    k = ids.index(sid)
    return ids[k + 1] if k + 1 < len(ids) else None


def cmd_emit_one(gate, sid, out_path, root):
    """把**单段**装配成自包含独立脚本（带 GATE-SECTION-START 标记，含全部更早 helper）。

    区间取 [sid, 下一编号)：最后一段则 [sid, 文件尾)（含 §GZ-UBUNTU 终端总闸，与串行尾体一致）。
    """
    lines = read_lines(gate)
    mask = heredoc_mask(lines)
    sections, _pe, funcs = parse(lines)
    ids = [s[0] for s in sections]
    if sid not in ids:
        raise SystemExit("gate-emit-one: 段号 %s 不在派生段清单里（共 %d 段）" % (sid, len(ids)))
    nxt = next_section_id(sections, sid)
    text, prelude_names = _assemble(lines, mask, sections, funcs, gate, sid, nxt, root)
    with open(out_path, "w", encoding="utf-8") as fh:
        fh.write(text)
    os.chmod(out_path, 0o755)
    sys.stderr.write("gate-emit-one: %s end=%s out=%s prelude=%s\n" % (
        sid, nxt or "EOF", out_path, ",".join(prelude_names) or "-"))


def derive_edges(gate):
    """派生跨段产物依赖边（producer → consumer），供并行调度保序。来源：

    ① `gate_need <段号> "$VAR"` 声明里被校验的 `$VAR` 在更早单一段赋值 ⇒ 边。这是门禁作者声明
       跨段依赖的正式通道；未来新增的「直接变量」依赖会自动被抓到。
    ② KNOWN_SEMANTIC_EDGES：gate_need 用**本地代理变量**间接表达、自动检测看不见的依赖。
       目前只有一条：§107 → §110——§110 读 §107 派生扫描的 IP_HITS / IP_SCAN_N 读数
       （注释明写「§110 不再自己写第二遍扫描」），但 gate_need 校验的是段内据 IP_HITS 算出的
       本地 IP110_HAS，自动检测只能看到 IP110_HAS 在 §110 自己段里赋值，看不到真正的跨段链路
       ——故显式点名。

    为什么不扫「跨段变量读」做通用推断：串行尾体模式下所有段跑在同一个 bash 作用域，单字母/短变量
    （$g/$b/$_/$V/$bad/$fn…）会"顺带"从更早段泄漏到更晚段，但并不是真依赖；并行模式下每段是独立
    进程，这些泄漏本就不存在。把这种泄漏误判成依赖会过度串行化，且无助于正确性。真·跨段依赖请走
    gate_need（或直接加进 KNOWN_SEMANTIC_EDGES）。
    """
    lines = read_lines(gate)
    mask = heredoc_mask(lines)
    sections, _pe, funcs = parse(lines)
    ids = [s[0] for s in sections]
    order = {sid: k for k, sid in enumerate(ids)}
    sec_of_line = {}
    for sid, start, end, _t in sections:
        for i in range(start, end):
            sec_of_line[i] = sid
    # 不只认行首赋值：`then VAR=`、`; VAR=`、缩进后的 `VAR=$( )` 都要抓到。左侧锚「非单词字符
    # 且非 =」、右侧排除 `==`，避免误吞比较表达式。
    assign_re = re.compile(r'(?<![\w=])([A-Za-z_][A-Za-z0-9_]*)=(?!=)')
    var_assigners = {}      # var -> 赋值它的段集合
    for i, line in enumerate(lines):
        if mask[i] or i not in sec_of_line:
            continue
        for m in assign_re.finditer(line):
            var_assigners.setdefault(m.group(1), set()).add(sec_of_line[i])
    edges = []
    seen = set()

    def add_edge(p, c):
        if p not in order or c not in order or order[p] >= order[c]:
            return
        e = (p, c)
        if e not in seen:
            seen.add(e)
            edges.append(e)

    # ① gate_need 声明边
    need_re = re.compile(r'^\s*gate_need\s+(\d+[a-z]?)\s+"?\$\{?([A-Za-z_][A-Za-z0-9_]*)\}?')
    for i, line in enumerate(lines):
        if mask[i] or i not in sec_of_line:
            continue
        m = need_re.match(line)
        if not m:
            continue
        consumer = sec_of_line[i]
        producers = [a for a in var_assigners.get(m.group(2), set()) if order[a] < order[consumer]]
        if len(producers) == 1:
            add_edge(producers[0], consumer)
    # ② 显式已知语义边（gate_need 用代理变量表达、自动检测看不见的跨段链路）
    KNOWN_SEMANTIC_EDGES = [("107", "110")]
    for p, c in KNOWN_SEMANTIC_EDGES:
        add_edge(p, c)
    return edges, ids, order


def cmd_deps(gate):
    edges, ids, _order = derive_edges(gate)
    for p, c in edges:
        print("%s>%s" % (p, c))
    print("DEPS_EDGES\t%d" % len(edges))


CACHE_TOOL_VERSION = "20261229-cache-v2"
MANIFEST_REL = "scripts/gate_sections_manifest.json"
# 段级缓存的环境指纹：取 run_unit 注入 --basetemp 之前的 os.environ，
# 因此不含每次运行都变的临时工作目录（GATE_COLLECT_INNER 亦不纳入，避免割裂两套入口）。
ENV_CACHE_KEYS = ("TZ", "NS", "PYTEST_ADDOPTS", "VITEST_MAX_WORKERS", "CGO_ENABLED",
                  "GOOS", "GOARCH", "CI", "GATE_RELEASE")
PATH_TOKEN_RE = re.compile(r'[A-Za-z0-9_./-]+\.(?:go|py|js|jsx|mjs|sh|yml|yaml|json|jsonl|txt|tsv|md|csv|ps1|html|css)')


def _norm_rel(p):
    p = p.replace("\\", "/")
    while p.startswith("./"):
        p = p[2:]
    return p


def _glob_match(rel, pat):
    rel = _norm_rel(rel)
    pat = _norm_rel(pat)
    if not pat:
        return False
    if any(c in pat for c in "*?["):
        return fnmatch.fnmatchcase(rel, pat)
    return rel == pat or rel.startswith(pat.rstrip("/") + "/")


def _iter_repo_files(root):
    skip = {".git", "node_modules", ".gate-cache", ".pytest-tmp", ".tmp", ".uat-data", "runs"}
    out = []
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = [d for d in dirnames if d not in skip]
        for fn in filenames:
            rel = os.path.relpath(os.path.join(dirpath, fn), root).replace(os.sep, "/")
            out.append(rel)
    return out


def load_gate_manifest(root):
    path = os.path.join(root, MANIFEST_REL)
    try:
        with open(path, encoding="utf-8") as fh:
            data = json.load(fh)
        return data if isinstance(data, dict) else None
    except Exception:
        return None


def section_input_patterns(manifest, sid, section_body):
    if manifest is not None:
        sections_map = manifest.get("sections") or {}
        if sid in sections_map:
            pats = sections_map.get(sid) or []
            if isinstance(pats, str):
                pats = [pats]
            return list(pats)
        if sid in set(manifest.get("always_sections") or []):
            return []
    found = []
    for tok in PATH_TOKEN_RE.findall(section_body or ""):
        tok = _norm_rel(tok).rstrip(".,;:)]}\"'")
        if tok and tok not in found and "/" in tok:
            found.append(tok)
    return found


def changed_files_since(root, base):
    files = set()
    if base:
        r = subprocess.run(["git", "-C", root, "diff", "--name-only", "%s...HEAD" % base],
                           stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
        if r.returncode != 0:
            return None
        files.update(x.strip() for x in r.stdout.splitlines() if x.strip())
    for args in (["git", "-C", root, "diff", "--name-only"],
                 ["git", "-C", root, "ls-files", "--others", "--exclude-standard"]):
        r = subprocess.run(args, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
        if r.returncode == 0:
            files.update(x.strip() for x in r.stdout.splitlines() if x.strip())
    return files


def affected_sections(root, manifest, sections, lines, base):
    changed = changed_files_since(root, base)
    if changed is None:
        changed = set()
        base_unknown = True
    else:
        base_unknown = False
    if manifest is None:
        base_unknown = True
        globals_ = []
    else:
        globals_ = list(manifest.get("global_globs") or [])
    global_hit = base_unknown or any(_glob_match(f, g) for f in changed for g in globals_)
    affected = set()
    always = set()
    for sid, start, end, _title in sections:
        body = "\n".join(lines[start:end])
        pats = section_input_patterns(manifest, sid, body)
        if not pats:
            affected.add(sid)
            always.add(sid)
            continue
        if global_hit:
            affected.add(sid)
            continue
        if any(_glob_match(f, p) for f in changed for p in pats):
            affected.add(sid)
    return affected, always, changed, base_unknown


def _file_digest(path):
    h = hashlib.sha256()
    try:
        with open(path, "rb") as fh:
            while True:
                b = fh.read(1 << 20)
                if not b:
                    break
                h.update(b)
    except OSError:
        h.update(b"<missing>")
    return h.hexdigest()


def _cache_context_digests(lines, mask, sections, funcs, prologue_end, gate, manifest):
    """段级缓存上下文摘要：(前言摘要, sid->依赖 helper 摘要, sid->manifest 条目摘要)。

    前言变动才影响所有段；helper 只在段实际依赖它时才让该段失效；manifest 只取本段自己的条目。
    不新增 read_lines(gate) 调用（§111 的 13 入口等值锁不动）。
    """
    driver_zone = [False] * len(lines)
    inside = False
    for i, line in enumerate(lines):
        if line.startswith(DRIVER_BEGIN):
            inside = True
        if i < prologue_end:
            driver_zone[i] = inside
        if line.startswith(DRIVER_END):
            inside = False
    ph = hashlib.sha256()
    for k, v in prologue_assignments(gate):
        ph.update(("%s=%s\n" % (k, v)).encode("utf-8"))
    for name, s, e, _sid in funcs:
        if s < prologue_end and not driver_zone[s]:
            ph.update((name + "\n" + "\n".join(lines[s:e])).encode("utf-8"))
    helper_src = {}
    for name, s, e, _sid in funcs:
        helper_src.setdefault(name, []).append("\n".join(lines[s:e]))
    helper_digest = {}
    for name, _producer, consumers, _multi in cross_section_helpers(sections, funcs, lines, mask):
        src = hashlib.sha256("\n".join(helper_src.get(name, [])).encode("utf-8")).hexdigest()
        for c in consumers:
            helper_digest.setdefault(c, []).append("%s:%s" % (name, src))
    for sid in helper_digest:
        helper_digest[sid] = "|".join(sorted(helper_digest[sid]))
    manifest_digest = {}
    if manifest is not None:
        smap = manifest.get("sections") or {}
        always = set(manifest.get("always_sections") or [])
        for sid, _s, _e, _t in sections:
            if sid in smap:
                manifest_digest[sid] = json.dumps(smap[sid], sort_keys=True, ensure_ascii=False)
            elif sid in always:
                manifest_digest[sid] = "ALWAYS"
            else:
                manifest_digest[sid] = "MISSING"
    return ph.hexdigest(), helper_digest, manifest_digest


def section_cache_key(root, gate, manifest_path, sid, section_body, patterns,
                      prologue_digest=None, helper_digest=None, manifest_entry_digest=None):
    h = hashlib.sha256()
    h.update(CACHE_TOOL_VERSION.encode("utf-8"))
    h.update(b"\n")
    h.update(section_body.encode("utf-8", errors="replace"))
    # 装配器本身语义变化应全废缓存；整份 verify_changes.sh / manifest 摘要不再混入每段 key，
    # 否则发版新增任意一段会让全部段落缓存一次性失效（R3）。
    h.update(b"ASSEMBLER\t")
    h.update(_file_digest(os.path.abspath(__file__)).encode("ascii"))
    h.update(b"\n")
    if prologue_digest is not None:
        h.update(b"PROLOGUE\t")
        h.update(prologue_digest.encode("ascii"))
        h.update(b"\n")
    if helper_digest is not None:
        h.update(b"HELPERS\t")
        h.update(helper_digest.encode("utf-8", errors="replace"))
        h.update(b"\n")
    if manifest_entry_digest is not None:
        h.update(b"MANIFEST_ENTRY\t")
        h.update(manifest_entry_digest.encode("utf-8", errors="replace"))
        h.update(b"\n")
    for k in ENV_CACHE_KEYS:
        h.update(("ENV:%s=%s\n" % (k, os.environ.get(k, ""))).encode("utf-8", errors="replace"))
    for cmd in (["go", "version"], ["python3", "-V"], ["node", "-v"]):
        try:
            out = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                                 text=True, timeout=5).stdout.strip()
        except Exception:  # noqa: BLE001 - 工具链缺失记 <missing>，不抛异常
            out = "<missing>"
        h.update(("TOOL:%s=%s\n" % (cmd[0], out)).encode("utf-8", errors="replace"))
    repo_files = None
    for pat in patterns:
        h.update(("PAT:" + pat + "\n").encode("utf-8"))
        if any(c in pat for c in "*?["):
            if repo_files is None:
                repo_files = _iter_repo_files(root)
            matches = [rel for rel in repo_files if _glob_match(rel, pat)]
        else:
            matches = [pat] if os.path.exists(os.path.join(root, pat)) else []
        for rel in sorted(matches):
            h.update(rel.encode("utf-8"))
            h.update(_file_digest(os.path.join(root, rel)).encode("ascii"))
    return h.hexdigest()


def cache_read(cache_dir, sid, key):
    path = os.path.join(cache_dir, "%s.json" % sid)
    try:
        with open(path, encoding="utf-8") as fh:
            obj = json.load(fh)
        return obj.get("key") == key and obj.get("status") == "PASS"
    except Exception:
        return False


def cache_write(cache_dir, sid, key):
    os.makedirs(cache_dir, exist_ok=True)
    path = os.path.join(cache_dir, "%s.json" % sid)
    tmp = path + ".tmp.%d" % os.getpid()
    with open(tmp, "w", encoding="utf-8") as fh:
        json.dump({"sid": sid, "key": key, "status": "PASS"}, fh, ensure_ascii=False)
    os.replace(tmp, path)


def _write_pass_cls(path, sid):
    with open(path, "w", encoding="utf-8") as fh:
        fh.write("STARTED\t%s\n" % sid)
        fh.write("PASS\t%s\n" % sid)
        fh.write("FAIL\t\nSKIP\t\nSILENT\t\nDONE\t1\nNEXT\t\nEMPTY\t0\n")


def cmd_changed(gate, root, base):
    lines = read_lines(gate)
    sections, _pe, _funcs = parse(lines)
    manifest = load_gate_manifest(root)
    affected, always, changed, base_unknown = affected_sections(root, manifest, sections, lines, base)
    ids = [s[0] for s in sections]
    print("ATTACHED_MANIFEST\t%d" % (1 if manifest is not None else 0))
    print("CHANGED_FILES\t%d" % len(changed))
    print("CHANGED_BASE_UNKNOWN\t%d" % (1 if base_unknown else 0))
    print("AFFECTED\t%s" % ",".join(sid for sid in ids if sid in affected))
    print("UNAFFECTED\t%s" % ",".join(sid for sid in ids if sid not in affected))
    print("ALWAYS_RUN\t%s" % ",".join(sid for sid in ids if sid in always))


def cmd_selftest_cache(gate):
    import tempfile
    lines = read_lines(gate)
    sections, _pe, _funcs = parse(lines)
    manifest = load_gate_manifest(os.path.dirname(os.path.abspath(gate)) + "/..")
    with tempfile.TemporaryDirectory() as td:
        os.makedirs(os.path.join(td, "scripts"), exist_ok=True)
        f1 = os.path.join(td, "internal", "a.go")
        os.makedirs(os.path.dirname(f1), exist_ok=True)
        with open(f1, "w", encoding="utf-8") as fh:
            fh.write("package a\n")
        mpath = os.path.join(td, "scripts", "gate_sections_manifest.json")
        with open(mpath, "w", encoding="utf-8") as fh:
            json.dump({"version": 1, "sections": {"369": ["internal/a.go"]}}, fh)
        with open(gate, encoding="utf-8") as src:
            dst = os.path.join(td, "scripts", "verify_changes.sh")
            with open(dst, "w", encoding="utf-8") as out:
                out.write(src.read())
        # 段级上下文：前言 / 本段依赖 helper / 本段 manifest 条目，均在真实副本上派生
        dlines = read_lines(dst)
        dmask = heredoc_mask(dlines)
        dsections, dpe, dfuncs = parse(dlines)
        dman = {"sections": {"369": ["internal/a.go"]}}
        pro_d, help_d, man_d = _cache_context_digests(dlines, dmask, dsections, dfuncs, dpe, dst, dman)
        ctx369 = (pro_d, help_d.get("369", ""), man_d.get("369", "MISSING"))
        k1 = section_cache_key(td, dst, mpath, "369", "body", ["internal/a.go"], *ctx369)
        k2 = section_cache_key(td, dst, mpath, "369", "body", ["internal/a.go"], *ctx369)
        if k1 != k2:
            print("GATE_CACHE_SELFTEST_FAIL unstable_key")
            return 1
        with open(f1, "a", encoding="utf-8") as fh:
            fh.write("// changed\n")
        k3 = section_cache_key(td, dst, mpath, "369", "body", ["internal/a.go"], *ctx369)
        if k3 == k1:
            print("GATE_CACHE_SELFTEST_FAIL input_change_not_detected")
            return 1
        # 隔离腿：改副本里另一段的段体或 manifest 另一段条目，§369 的 key 必须不变；
        # 改本段段体 / 本段 manifest 条目 / 环境指纹之一，key 必须变。
        other = next(((sid, s, e) for sid, s, e, _t in dsections if sid != "369" and e - s > 1), None)
        if other is None:
            print("GATE_CACHE_SELFTEST_FAIL isolation_fixture")
            return 1
        osid, os_, oe = other
        other_lines = list(dlines)
        other_lines[os_ + 1] = other_lines[os_ + 1].rstrip("\n") + " # other-section-isolation\n"
        omask = heredoc_mask(other_lines)
        osections, ope, ofuncs = parse(other_lines)
        opro, ohelp, oman = _cache_context_digests(other_lines, omask, osections, ofuncs, ope, dst, dman)
        k_other = section_cache_key(td, dst, mpath, "369", "body", ["internal/a.go"],
                                    opro, ohelp.get("369", ""), oman.get("369", "MISSING"))
        # 此刻内部/a.go 已在上一步追加内容，基线应取 k3（同一输入文件摘要口径）
        if k_other != k3:
            print("GATE_CACHE_SELFTEST_FAIL isolation_other_section")
            return 1
        k_self = section_cache_key(td, dst, mpath, "369", "body-isolation", ["internal/a.go"], *ctx369)
        k_man = section_cache_key(td, dst, mpath, "369", "body", ["internal/a.go"],
                                  pro_d, help_d.get("369", ""), "isolation-entry")
        saved_tz = os.environ.get("TZ")
        try:
            os.environ["TZ"] = "UTC+8-cache-selftest"
            k_env = section_cache_key(td, dst, mpath, "369", "body", ["internal/a.go"], *ctx369)
        finally:
            if saved_tz is None:
                os.environ.pop("TZ", None)
            else:
                os.environ["TZ"] = saved_tz
        if k_self == k3 or k_man == k3 or k_env == k3:
            print("GATE_CACHE_SELFTEST_FAIL isolation_self_or_env")
            return 1
        # helper 腿：改本段依赖的 helper 函数体必变；改非依赖 helper 不变。
        csh_selftest = cross_section_helpers(dsections, dfuncs, dlines, dmask)
        if csh_selftest:
            hname, hprod, consumers, _multi = csh_selftest[0]
            cid = consumers[0]
            body_of = {sid: "\n".join(dlines[s:e]) for sid, s, e, _t in dsections}
            cctx = (pro_d, help_d.get(cid, ""), man_d.get(cid, "MISSING"))
            kc1 = section_cache_key(td, dst, mpath, cid, body_of[cid], [], *cctx)
            hrange = next(((s, e) for n, s, e, sid in dfuncs if n == hname and sid == hprod), None)
            cid_helpers = set(x.split(":", 1)[0] for x in help_d.get(cid, "").split("|") if ":" in x)
            untouched = next((n for n, _s, _e, sid in dfuncs
                              if sid is not None and n not in cid_helpers and n != hname), None)
            if hrange is not None and untouched is not None:
                hs, he = hrange
                hlines = list(dlines)
                hlines[he - 1] = hlines[he - 1].rstrip("\n") + " # helper-change\n"
                hmask = heredoc_mask(hlines)
                hsections, hpe, hfuncs = parse(hlines)
                hpro, hhelp, hman = _cache_context_digests(hlines, hmask, hsections, hfuncs, hpe, dst, dman)
                kc2 = section_cache_key(td, dst, mpath, cid, body_of[cid], [],
                                        hpro, hhelp.get(cid, ""), hman.get(cid, "MISSING"))
                if kc2 == kc1:
                    print("GATE_CACHE_SELFTEST_FAIL helper_dependency_not_detected")
                    return 1
            urange = next(((s, e) for n, s, e, sid in dfuncs if n == untouched and sid is not None), None)
            if urange is not None:
                us, ue = urange
                ulines = list(dlines)
                ulines[ue - 1] = ulines[ue - 1].rstrip("\n") + " # unrelated-helper-change\n"
                umask = heredoc_mask(ulines)
                usections, upe, ufuncs = parse(ulines)
                upro, uhelp, uman = _cache_context_digests(ulines, umask, usections, ufuncs, upe, dst, dman)
                kc3 = section_cache_key(td, dst, mpath, cid, body_of[cid], [],
                                        upro, uhelp.get(cid, ""), uman.get(cid, "MISSING"))
                if kc3 != kc1:
                    print("GATE_CACHE_SELFTEST_FAIL helper_unrelated_invalidation")
                    return 1
        cdir = os.path.join(td, ".gate-cache")
        if cache_read(cdir, "369", k1):
            print("GATE_CACHE_SELFTEST_FAIL empty_cache_hit")
            return 1
        cache_write(cdir, "369", k1)
        if not cache_read(cdir, "369", k1) or cache_read(cdir, "369", k3):
            print("GATE_CACHE_SELFTEST_FAIL cache_roundtrip")
            return 1
        if manifest is None or not manifest.get("sections"):
            print("GATE_CACHE_SELFTEST_FAIL manifest_missing")
            return 1
        # changed-only 筛选腿：临时 git 仓里改一个无关文件，映射到 internal/a.go 的段必须不受影响。
        if _glob_match("internal/a.go", "internal/**") is not True or _glob_match("web/a.js", "internal/**") is not False:
            print("GATE_CACHE_SELFTEST_FAIL glob_match")
            return 1
        try:
            subprocess.run(["git", "-C", td, "init", "-q"], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            subprocess.run(["git", "-C", td, "config", "user.email", "selftest@example.com"], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            subprocess.run(["git", "-C", td, "config", "user.name", "selftest"], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            subprocess.run(["git", "-C", td, "add", "-A"], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            subprocess.run(["git", "-C", td, "commit", "-q", "-m", "base"], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            doc = os.path.join(td, "docs_note.txt")
            with open(doc, "w", encoding="utf-8") as fh:
                fh.write("unrelated\n")
            man = {"sections": {"369": ["internal/a.go"]}, "always_sections": ["370"], "global_globs": ["scripts/verify_changes.sh"]}
            fake_sections = [("369", 0, 1, "a"), ("370", 1, 2, "b")]
            fake_lines = ["body369", "body370"]
            aff, always, changed, unknown = affected_sections(td, man, fake_sections, fake_lines, "")
            if unknown or "369" in aff or "370" not in aff or "370" not in always or "docs_note.txt" not in changed:
                print("GATE_CACHE_SELFTEST_FAIL changed_only_unrelated (%s)" % sorted(aff))
                return 1
            with open(f1, "a", encoding="utf-8") as fh:
                fh.write("// changed again\n")
            aff2, _a2, _c2, _u2 = affected_sections(td, man, fake_sections, fake_lines, "")
            if "369" not in aff2:
                print("GATE_CACHE_SELFTEST_FAIL changed_only_related")
                return 1
        except Exception as e:  # noqa: BLE001
            print("GATE_CACHE_SELFTEST_FAIL git_changed %s" % e)
            return 1
        if gate_cache_policy({"CI": "true", "GATE_CHANGED_ONLY": "1"}) != (False, False):
            print("GATE_CACHE_SELFTEST_FAIL ci_policy")
            return 1
        if gate_cache_policy({"GATE_RELEASE": "1", "GATE_CHANGED_ONLY": "1"}) != (False, False):
            print("GATE_CACHE_SELFTEST_FAIL release_policy")
            return 1
        if gate_cache_policy({"CI": "true"}) != (False, False):
            print("GATE_CACHE_SELFTEST_FAIL ci_changed_only_policy")
            return 1
        if gate_cache_policy({"GATE_NO_CACHE": "1", "GATE_CHANGED_ONLY": "1"}) != (False, True):
            print("GATE_CACHE_SELFTEST_FAIL no_cache_policy")
            return 1
        if gate_cache_policy({"GATE_CHANGED_ONLY": "1"}) != (True, False):
            print("GATE_CACHE_SELFTEST_FAIL changed_only_policy")
            return 1
    print("GATE_CACHE_SELFTEST_OK")
    return 0


def gate_cache_policy(env):
    """返回 (changed_only, no_cache)。

    CI/发版仍强制全段读数（changed_only=False），但允许内容寻址缓存命中；
    仅显式 GATE_NO_CACHE=1 才强制全跑（每周/夜间全量复核用）。
    """
    ci = str(env.get("CI", "")).strip().lower()
    no_cache = env.get("GATE_NO_CACHE") == "1"
    changed_only = (env.get("GATE_CHANGED_ONLY") == "1"
                    and not no_cache and ci not in ("1", "true", "yes")
                    and env.get("GATE_RELEASE") != "1")
    return changed_only, no_cache


def cmd_parallel_units(gate, root, jobs, work, inner_args):
    """预发射全部单段单元 + 按依赖边有界并发执行 + 逐段 classify，产出 cls_*.txt 供汇总。

    * 每段一个独立 bash 进程（只读仓库树，各写各自 log_/cls_ 文件，互不踩）。
    * 依赖边（§107→§110）用有界 DAG 调度：消费者段等生产者段完成后才起。
    * 调度器返回 0 只表示"全部单元已执行并分类"，段自身的 PASS/FAIL/SKIP/SILENT 由 cls 汇总判定；
      发射失败的段不写 cls ⇒ 汇总记 MISSING（不当绿）。
    """
    import concurrent.futures as _cf
    import subprocess as _sp
    lines = read_lines(gate)
    mask = heredoc_mask(lines)
    sections, _pe, funcs = parse(lines)
    ids = [s[0] for s in sections]
    edges, _ids, _order = derive_edges(gate)
    deps = {sid: [] for sid in ids}
    for p, c in edges:
        if c in deps:
            deps[c].append(p)
    py = sys.executable
    os.makedirs(work, exist_ok=True)
    # 跨进程变量桥接：每条 gate_need 边（producer→consumer）需要把生产者"流动变量"喂给消费段。
    # 流动变量 = 生产者段顶层赋值 ∩ 消费段顶层读取（且消费段自己不赋值、不 for-绑定）。单字符／下划线
    # 前缀／rc（$? 约定）一律排除——它们是循环或瞬时量，跨进程传递只会制造噪声，真实跨段读数（如
    # IP_HITS／IP_SCAN_N）都是多字符语义变量，照常导出。
    assign_re = re.compile(r'(?<![\w=])([A-Za-z_][A-Za-z0-9_]*)=(?!=)')
    read_re = re.compile(r'\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)\b')
    for_re = re.compile(r'\bfor\s+([A-Za-z_][A-Za-z0-9_]*)\s+in\b')
    func_lines = set()
    for _n, s, e, _sid in funcs:
        for i in range(s, e):
            func_lines.add(i)
    sec_of_line = {}
    for sid, start, end, _t in sections:
        for i in range(start, end):
            sec_of_line[i] = sid
    assigned_top = {}
    loopbind = {}
    for i, line in enumerate(lines):
        if mask[i] or i in func_lines or i not in sec_of_line or i < _pe:
            continue
        for m in assign_re.finditer(line):
            assigned_top.setdefault(sec_of_line[i], set()).add(m.group(1))
        for m in for_re.finditer(line):
            loopbind.setdefault(sec_of_line[i], set()).add(m.group(1))
    read_top = {}
    for i, line in enumerate(lines):
        if mask[i] or i in func_lines or i not in sec_of_line or i < _pe:
            continue
        for m in read_re.finditer(line):
            v = m.group(1) or m.group(2)
            read_top.setdefault(sec_of_line[i], set()).add(v)
    exports = {}        # consumer -> [producer]
    producer_vars = {}  # producer -> [流动变量]
    for (p, c) in edges:
        exports.setdefault(c, []).append(p)
        flow = (assigned_top.get(p, set()) & read_top.get(c, set())) \
            - assigned_top.get(c, set()) - loopbind.get(c, set())
        for v in flow:
            if len(v) <= 1 or v.startswith("_") or v == "rc":
                continue
            producer_vars.setdefault(p, []).append(v)
    # ②b 数据流边（2026-12-01 §P2-LP）：gate_need 只声明了"语义依赖"，还有大量
    # 「消费段读了某个只在前段赋值的变量（CNT246 / DYS113_N / SNAP112 …）」的隐式依赖。
    # 串行模式下前段恰好已经在同一个 shell 里赋过值所以从不炸；并行单段不建边就是
    # `unbound variable`（§246 实录）。规则：消费段读、自己不赋、for 不绑定的变量，
    # 依赖**最近的更早赋值段**（与串行"前面那段刚赋过"的语义一致），并照常导出。
    # 命名避开 §120 自账锁的整串锚（order = {...}）：同形行会把锁值撑高。
    sec_pos = dict((sid, k) for k, sid in enumerate(ids))
    for c in ids:
        reads = read_top.get(c, set()) - assigned_top.get(c, set()) - loopbind.get(c, set())
        for v in sorted(reads):
            if len(v) <= 1 or v.startswith("_") or v == "rc" or v.startswith("GATE_ARG"):
                continue
            prior = [p for p in assigned_top if v in assigned_top[p]
                     and sec_pos[p] < sec_pos[c]]
            if not prior:
                continue
            p = max(prior, key=lambda x: sec_pos[x])
            if p not in deps[c]:
                deps[c].append(p)
                if p not in exports.get(c, []):
                    exports.setdefault(c, []).append(p)
                if v not in producer_vars.get(p, []):
                    producer_vars.setdefault(p, []).append(v)
    # 173 段装配共享一份跨段 helper 依赖与 heredoc opener 数组，避免每段重算（见 _assemble docstring）。
    csh = cross_section_helpers(sections, funcs, lines, mask)
    opener_of = heredoc_openers(lines, mask)
    unit_paths = {}
    unit_texts = {}
    emit_fail = []
    # 前言标量（GATE_ROOT_ABS 等）：并行单段里没有"前面的段执行过它们"，必须显式带上。
    pro_assigns = prologue_assignments(gate)
    for sid in ids:
        nxt = next_section_id(sections, sid)
        out = os.path.join(work, "unit_%s.sh" % sid)
        try:
            text, _ = _assemble(lines, mask, sections, funcs, gate, sid, nxt, root,
                               deps=csh, opener_of=opener_of,
                               exports=exports, producer_vars=producer_vars, work=work)
            if pro_assigns:
                # 原样回填：前言行本身就是合法 bash（值里可以含 "$( )" 与内嵌引号），
                # 不能再加转义——加了就把命令替换变成字面量（smoke 实测 273 段全 SILENT 的成因）。
                inject = "\n".join('%s="%s"' % (k, v)
                                   for k, v in pro_assigns if k != "GATE_SELF_ABS")
                anchor = 'GATE_SELF_ABS="%s"' % os.path.abspath(gate)
                if inject and anchor in text:
                    text = text.replace(anchor, anchor + "\n" + inject, 1)
            with open(out, "w", encoding="utf-8") as fh:
                fh.write(text)
            os.chmod(out, 0o755)
            unit_paths[sid] = out
            unit_texts[sid] = text
        except SystemExit as e:
            emit_fail.append((sid, str(e)))
            sys.stderr.write("gate-parallel: 发射 §%s 失败：%s\n" % (sid, e))
    if emit_fail:
        print("PARALLEL_EMIT_FAIL\t%d" % len(emit_fail))

    manifest = load_gate_manifest(root)
    manifest_path = os.path.join(root, MANIFEST_REL)
    pro_digest, helper_digest, manifest_digest = _cache_context_digests(
        lines, mask, sections, funcs, _pe, gate, manifest)
    changed_only, no_cache = gate_cache_policy(os.environ)
    cache_dir = os.environ.get("GATE_CACHE_DIR") or os.path.join(root, ".gate-cache")
    base_ref = os.environ.get("GATE_DIFF_BASE", "")
    affected = set(ids)
    why_unknown = False
    if changed_only:
        affected, _always, _changed, why_unknown = affected_sections(root, manifest, sections, lines, base_ref)
        print("CHANGED_ONLY\t1\tBASE_UNKNOWN\t%d\tAFFECTED\t%d" % (1 if why_unknown else 0, len(affected)))
    print("GATE_CACHE\t%s" % ("disabled" if no_cache else cache_dir))
    cache_keys = {}
    pre_done = set()
    cached_ids = []
    unchanged_ids = []
    timing_rows = []
    for sid, s0, e0, _t in sections:
        cls = os.path.join(work, "cls_%s.txt" % sid)
        if changed_only and sid not in affected:
            _write_pass_cls(cls, sid)
            with open(os.path.join(work, "unchanged_%s.txt" % sid), "w", encoding="utf-8") as fh:
                fh.write("unchanged\n")
            unchanged_ids.append(sid)
            timing_rows.append((sid, 0, 0, "unchanged"))
            print("UNCHANGED\t%s" % sid)
            pre_done.add(sid)
            continue
        body = "\n".join(lines[s0:e0])
        pats = section_input_patterns(manifest, sid, body)
        wildcard_all = any(p in ("**", "**/*", "*", "**/*.*", "**") for p in pats)
        if no_cache or not pats or wildcard_all:
            continue
        key = section_cache_key(root, gate, manifest_path, sid, body, pats,
                                pro_digest, helper_digest.get(sid, ""),
                                manifest_digest.get(sid, "MISSING"))
        cache_keys[sid] = key
        if cache_read(cache_dir, sid, key):
            _write_pass_cls(cls, sid)
            with open(os.path.join(work, "cached_%s.txt" % sid), "w", encoding="utf-8") as fh:
                fh.write("cached\n")
            cached_ids.append(sid)
            timing_rows.append((sid, 0, 0, "cached"))
            print("CACHED\t%s" % sid)
            pre_done.add(sid)

    def run_unit(sid):
        out = unit_paths.get(sid)
        if out is None:
            timing_rows.append((sid, 0, 127, "exec"))
            return (sid, 127, "emit-failed")
        t0 = time.monotonic()
        log = os.path.join(work, "log_%s.txt" % sid)
        cls = os.path.join(work, "cls_%s.txt" % sid)
        env = dict(os.environ)
        # §P2-LP ①（2026-12-01）：pytest 并发共用同一 `pytest-of-<user>` 基目录，
        # 两个会话同时 mkdir 就 EEXIST（§215 实录：6 条 ERROR 全是目录撞车，
        # 不是用例红）。按段隔离 basetemp，pytest 会自己清建。
        env["PYTEST_ADDOPTS"] = (env.get("PYTEST_ADDOPTS", "") + " " +
                                 "--basetemp=%s/pytest-%s" % (work, sid)).strip()
        with open(log, "w", encoding="utf-8") as lf:
            rc = _sp.run(["bash", out] + list(inner_args),
                         stdout=lf, stderr=_sp.STDOUT, env=env).returncode
        with open(cls, "w", encoding="utf-8") as cf2:
            # 2026-12-01 修复：classify 的模块路径必须是 gate_sections.py 自己，
            # 不能把 verify_changes.sh（bash）当 Python 入口喂进去——那是
            # "SyntaxError: unmatched ')'"×273、cls 全空的直接成因（本基建此前
            # 从未被整轮用过，缺陷静默到第一次真跑才现形）。
            _sections_py = os.path.join(os.path.dirname(os.path.abspath(gate)),
                                        "gate_sections.py")
            _sp.run([py, _sections_py, "classify", gate, log, str(rc)], stdout=cf2)
        ms = int(round((time.monotonic() - t0) * 1000))
        timing_rows.append((sid, ms, rc, "exec"))
        return (sid, rc, "ok")

    jobs = max(1, min(int(jobs), 16))
    # §P2-LP ②：变异段独占。塞雷反证会临时改仓库文件再复原；注释闸/静态闸（§186/§262…）
    # 并发读仓库时会读到变异中间态（§262 实录：两条注释闸红，树复原后自愈）。
    # manifest.mutator_sections 是真正在原地改工作树的段号显式白名单；缺失时回退严格化
    # 静态判定（只认执行行 + 仓库相对路径字面量，排除 heredoc / 注释 / 断言锚 / /tmp 清理）。
    # 名单只影响并行度、不影响判定——漏配一个最多是偶发假红，不会假绿。
    MUTATOR_TOKENS = ("cp -a ", "cp -r ", "sed -i ", "git stash", "git checkout",
                      "git apply", "shutil.copy", "shutil.move", "os.replace",
                      "mv ", "rm -rf ")
    MUT_CMD_RE = re.compile(r'(?:^|[;&|]\s*)(rm\s+-rf|cp\s+-[aRr]|mv|sed\s+-i)\s+(?:"|\')?([A-Za-z0-9_./-]+)')
    MUT_PY_RE = re.compile(r'(os\.replace|shutil\.copy|shutil\.move|write_text)\s*\(')
    QUOTED_REPO_RE = re.compile(r'["\'][A-Za-z0-9_./-]+/[A-Za-z0-9_./-]+["\']')

    def _repo_literal(path):
        return "/" in path and not path.startswith(("/", "$", "~", "."))

    def _is_real_mutator(s0, e0):
        for i in range(s0, e0):
            if mask[i]:
                continue
            s = lines[i].strip()
            if not s or s.startswith("#"):
                continue
            if s.startswith(("echo ", "fail", "grep_q ", "grep ", "printf ", "assert ")):
                continue
            if " in s" in s or "assert " in s:
                continue  # 断言锚字符串，不是执行态写操作
            m = MUT_CMD_RE.search(s)
            if m and _repo_literal(m.group(2)):
                return True
            if MUT_PY_RE.search(s) and QUOTED_REPO_RE.search(s):
                return True
        return False

    sec_body = {}
    for sid, s0, e0, _t in sections:
        sec_body[sid] = "".join(lines[s0:e0])
    manifest_mutators = (manifest or {}).get("mutator_sections")
    if isinstance(manifest_mutators, list):
        mutators = {str(x) for x in manifest_mutators if str(x) in set(ids)}
    else:
        mutators = {sid for sid, s0, e0, _t in sections
                    if any(t in sec_body[sid] for t in MUTATOR_TOKENS)
                    and _is_real_mutator(s0, e0)}
    print("MUTATOR_SECTIONS\t%d" % len(mutators))
    sys.stderr.write("gate-parallel: mutators=%d jobs=%d\n" % (len(mutators), jobs))
    done = set(pre_done)
    running = {}
    pending = [sid for sid in ids if sid not in pre_done]
    _sec_index = {sid: k for k, sid in enumerate(ids)}

    def _weight(sid):
        txt = unit_texts.get(sid, "")
        return (txt.count("go test ") * 3 + txt.count("python3 -m pytest") * 3
                + txt.count("npm test") * 4 + txt.count("npx vitest") * 4
                + txt.count("playwright") * 5 + txt.count("scripts/verify_changes.sh") * 2)

    with _cf.ThreadPoolExecutor(max_workers=jobs) as ex:
        while pending or running:
            # 独占约束：有变异段在跑时不放新段；放变异段前等在场段清空。
            block_new = any(s in mutators for s in running.values())
            ready = [s for s in pending if all(d in done for d in deps[s])]
            # 重段优先（LPT 近似）：先填满 8 路槽的重测试段，短文本锁段在尾部填隙。
            ready.sort(key=lambda s: (-_weight(s), _sec_index[s]))
            for s in ready:
                if len(running) >= jobs:
                    break
                if block_new or (s in mutators and running):
                    continue  # 只跳过独占段，继续派发后面的普通段（原为 break，会饿死 ready 队列）
                pending.remove(s)
                if s in mutators:
                    block_new = True
                running[ex.submit(run_unit, s)] = s
            if not running:
                break
            done_futs, _ = _cf.wait(list(running.keys()), return_when=_cf.FIRST_COMPLETED)
            for f in done_futs:
                s = running.pop(f)
                try:
                    _sid, rc, _status = f.result()
                    if rc == 0 and s in cache_keys:
                        cls = os.path.join(work, "cls_%s.txt" % s)
                        try:
                            with open(cls, encoding="utf-8") as cfh:
                                txt = cfh.read()
                            if ("PASS\t" in txt) and (("\nPASS\t" in txt) or txt.startswith("PASS\t")):
                                cache_write(cache_dir, s, cache_keys[s])
                        except OSError:
                            pass
                except Exception as e:  # noqa: BLE001 - 调度异常必须现形，不能静默少一段
                    sys.stderr.write("gate-parallel: §%s 调度异常：%s\n" % (s, e))
                done.add(s)
    for _sid, _ms, _rc, _st in sorted(timing_rows, key=lambda r: _sec_index.get(r[0], 99999)):
        print("TIMING\t%s\t%d\t%d\t%s" % (_sid, _ms, _rc, _st))
    print("PARALLEL_DONE\t%d\tEMIT_FAIL\t%d\tCACHED\t%d\tUNCHANGED\t%d" % (
        len(done), len(emit_fail), len(cached_ids), len(unchanged_ids)))
    return 0


def cmd_selftest(gate):
    """装配器自检：emit-one 产出的全部单段单元必须 bash -n 通过，且跨段 helper 正确捆绑。

    这是 `-collect-parallel` 的可回归前提：一旦 build_inner 把某段装配成语法坏脚本或漏搬 helper，
    读数归属就不可信。bash -n 覆盖「语法坏」；helper 捆绑抽查覆盖「漏搬跨段定义」（§108 消费
    §100 的 gw_code_hits、§111 消费 §110 的 legnote110）。两者都不过＝装配器坏，整轮并行直接判红。
    """
    import subprocess as _sp
    import tempfile as _tf
    lines = read_lines(gate)
    mask = heredoc_mask(lines)
    sections, _pe, funcs = parse(lines)
    ids = [s[0] for s in sections]
    # 173 段装配共享一份跨段 helper 依赖与 heredoc opener 数组，避免每段重算（见 _assemble docstring）。
    csh = cross_section_helpers(sections, funcs, lines, mask)
    opener_of = heredoc_openers(lines, mask)
    root = os.path.dirname(os.path.abspath(gate)) + "/.."
    bad = []          # bash -n 不过（含未闭合 heredoc）的单元
    nomark = []       # 单元里找不到自己段号的 GATE-SECTION-START 标记（heredoc 跨越段头致标记被吞）
    for sid in ids:
        nxt = next_section_id(sections, sid)
        text, _ = _assemble(lines, mask, sections, funcs, gate, sid, nxt, root,
                           deps=csh, opener_of=opener_of)
        fd, path = _tf.mkstemp(suffix=".sh")
        try:
            with os.fdopen(fd, "w", encoding="utf-8") as fh:
                fh.write(text)
            # stdin 重定向 /dev/null：万一仍有未闭合 heredoc，bash -n 会立刻遇 EOF 报错而非卡 stdin 挂死。
            if _sp.run(["bash", "-n", path], stdin=_sp.DEVNULL).returncode != 0:
                bad.append(sid)
        finally:
            os.unlink(path)
        # 标记完整性：单元里必须出现本段自己的 GATE-SECTION-START 标记（说明段头没被 heredoc 当成数据吞掉）。
        if ('GATE-SECTION-START %s' % sid) not in text:
            nomark.append(sid)
    if bad:
        print("SELFTEST\tFAIL bash -n 不过的单元：%s" % ",".join(bad))
        return 1
    if nomark:
        print("SELFTEST\tFAIL 缺本段标记的单元（heredoc 跨越段头致段头被当数据）：%s" % ",".join(nomark))
        return 1
    expect = {
        "108": "gw_code_hits",   # §100 定义、§108 消费
        "111": "legnote110",     # §110 定义、§111 消费
    }
    miss = []
    for sid, helper in expect.items():
        if sid not in ids:
            continue
        nxt = next_section_id(sections, sid)
        text, _ = _assemble(lines, mask, sections, funcs, gate, sid, nxt, root,
                           deps=csh, opener_of=opener_of)
        if ("%s()" % helper) not in text:
            miss.append("%s:%s" % (sid, helper))
    if miss:
        print("SELFTEST\tFAIL 跨段 helper 未捆绑：%s" % ",".join(miss))
        return 1
    print("SELFTEST\tOK sections=%d bash_n_ok=1 helper_bundle_ok=1" % len(ids))
    return 0


def cmd_classify(gate, log_path, rc):
    lines = read_lines(gate)
    sections, _pe, _funcs = parse(lines)
    ids = [s[0] for s in sections]
    # 唯一的"读别人写的字节"的地方 ⇒ 容错解码（§P2-M，理由见 read_lines docstring）。
    log = read_lines(log_path, errors="replace")
    started = []
    skipped = {}
    for line in log:
        m = MARK_RE.match(line)
        if m:
            sid = m.group(1)
            if sid in ids and sid not in started:
                started.append(sid)
            continue
        sm = SKIP_RE.match(line)
        if sm and sm.group(1) in ids:
            skipped[sm.group(1)] = sm.group(2)
    done = any(line.startswith(DONE_TEXT) for line in log)
    rc = int(rc)
    fail_id = ""
    silent_id = ""
    pass_ids = [x for x in started if x not in skipped]
    if started:
        if rc != 0:
            fail_id = started[-1]
        elif started[-1] in skipped:
            # 本遍是 gate_need 主动止步（打的是 GATE-SKIP 标记 + exit 0），不是"跑完没结论"：
            # 这段既不能算 PASS（它自己的判据一条没验），也不能算 SILENT（SILENT 的含义是
            # "脚本没报错却什么结论都没有"，那是装配/段体坏了，成因完全不同、修法也不同）。
            pass
        elif not done:
            silent_id = started[-1]
        pass_ids = [x for x in pass_ids if x not in (fail_id, silent_id)]
    nxt = ""
    need_tail = bool(fail_id or silent_id) or (bool(started) and not done)
    if need_tail and started:
        pos = ids.index(started[-1])
        if pos + 1 < len(ids):
            nxt = ids[pos + 1]
    out = {
        "STARTED": ",".join(str(x) for x in started),
        "PASS": ",".join(str(x) for x in pass_ids),
        "FAIL": str(fail_id),
        "SKIP": ";".join("%s·%s" % (k, v) for k, v in sorted(skipped.items())),
        "SILENT": str(silent_id),
        "DONE": "1" if done else "0",
        "NEXT": str(nxt),
        # 一遍连一个段标记都没有＝内层脚本前言/装配坏了。这种"零段绿"必须单独可辨，
        # 否则 collect 最坏的失效形态（什么都没跑却报全绿）就又回来了。
        "EMPTY": "1" if not started else "0",
    }
    for k in ("STARTED", "PASS", "FAIL", "SKIP", "SILENT", "DONE", "NEXT", "EMPTY"):
        print("%s\t%s" % (k, out[k]))


def cmd_summary(gate, work_dir):
    """汇总各遍 cls_*.txt：桶间互斥 + 四桶之和 == 派生总段数，缺一段/重一段都判红。"""
    lines = read_lines(gate)
    sections, _pe, _funcs = parse(lines)
    ids = [s[0] for s in sections]
    id_set = set(ids)
    order = {sid: k for k, sid in enumerate(ids)}
    buckets = {"PASS": [], "FAIL": [], "SKIP": [], "SILENT": []}
    skip_reason = {}
    bogus = []
    empties = []
    for path in sorted(glob.glob(os.path.join(work_dir, "cls_*.txt"))):
        kv = {}
        with open(path, encoding="utf-8") as fh:
            for raw in fh.read().split("\n"):
                if "\t" not in raw:
                    continue
                k, v = raw.split("\t", 1)
                kv[k] = v
        for key in ("PASS", "FAIL", "SILENT"):
            # 这三桶是裸段编号，逗号分隔。
            #   §GATE-SELFACC：认段的尺子从 `isdigit()` 换成「在不在派生段清单里」。按数字认，
            #   `34b` 这种带后缀的编号会被**安静丢掉**——四桶之和凭空少一段，而少了的那段
            #   正是"没人验过"的那段；把「没验过」折算成「验过了」是本枚改造要消灭的形状，
            #   反过来把「验过了」折算成「没验过」同样是假结论（会逼人去改无关的段）。
            #   清单是 parse() 派生的唯一真相，落在清单外的一律进 bogus 点名，不折进任何桶。
            for tok in (kv.get(key, "") or "").split(","):
                t = tok.strip()
                if not t:
                    continue
                if t in id_set:
                    buckets[key].append(t)
                else:
                    bogus.append("%s:%s" % (os.path.basename(path), t))
        # SKIP 桶单独解：classify 输出的是 `编号·原因` 用分号串起来的形态，
        # 拿逗号去切它会得到 "4·fixture：…" 这种非数字串，`isdigit()` 一律为假 ⇒
        # 四桶之和凭空少一段，等值锁以 MISSING 判红（2026-10-07 夹具第一轮实跑就是这个形状）。
        for chunk in (kv.get("SKIP", "") or "").split(";"):
            if "·" in chunk:
                sid, reason = chunk.split("·", 1)
                if sid.strip() in id_set:
                    buckets["SKIP"].append(sid.strip())
                    skip_reason[sid.strip()] = reason
                elif sid.strip():
                    bogus.append("%s:%s" % (os.path.basename(path), sid.strip()))
            elif chunk.strip() in id_set:
                buckets["SKIP"].append(chunk.strip())
            elif chunk.strip():
                bogus.append("%s:%s" % (os.path.basename(path), chunk.strip()))
        if kv.get("EMPTY") == "1":
            empties.append(os.path.basename(path))
    allids = buckets["PASS"] + buckets["FAIL"] + buckets["SKIP"] + buckets["SILENT"]
    dup = sorted({x for x in allids if allids.count(x) > 1}, key=lambda x: order[x])
    missing = sorted(set(ids) - set(allids), key=lambda x: order[x])
    balance = "OK"
    if dup:
        balance = "DUPLICATE:" + ",".join(str(x) for x in dup)
    elif missing:
        balance = "MISSING:" + ",".join(str(x) for x in missing)
    elif bogus:
        # 桶里出现清单外的编号＝分类器与解析器对"什么是一段"的看法分叉了，读数不可归属。
        balance = "BOGUS_ID:" + ",".join(bogus)
    print("PASS_SECTIONS\t%d" % len(buckets["PASS"]))
    print("FAIL_SECTIONS\t%d" % len(buckets["FAIL"]))
    print("SKIP_SECTIONS\t%d" % len(buckets["SKIP"]))
    print("SILENT_SECTIONS\t%d" % len(buckets["SILENT"]))
    print("TOTAL_SECTIONS\t%d" % len(ids))
    print("BALANCE\t%s" % balance)
    # PASS_IDS 也点名（只有四个计数不够用：H3 要断"消费段记在 SKIP、没记在 PASS"，
    # 光看 PASS_SECTIONS 的数字看不出一个段是不是两边都挂着——DUPLICATE 只抓同桶外的重复）。
    print("PASS_IDS\t%s" % ",".join(sorted(set(buckets["PASS"]), key=lambda x: order[x])))
    print("FAIL_IDS\t%s" % ",".join(sorted(set(buckets["FAIL"]), key=lambda x: order[x])))
    print("SKIP_IDS\t%s" % ",".join(sorted(set(buckets["SKIP"]), key=lambda x: order[x])))
    print("SILENT_IDS\t%s" % ",".join(sorted(set(buckets["SILENT"]), key=lambda x: order[x])))
    print("EMPTY_PASSES\t%s" % ",".join(empties))
    cached_ids = [os.path.basename(p)[len("cached_"):-4] for p in glob.glob(os.path.join(work_dir, "cached_*.txt"))]
    unchanged_ids = [os.path.basename(p)[len("unchanged_"):-4] for p in glob.glob(os.path.join(work_dir, "unchanged_*.txt"))]
    print("CACHED_SECTIONS\t%d" % len(cached_ids))
    print("UNCHANGED_SECTIONS\t%d" % len(unchanged_ids))
    if cached_ids:
        print("CACHED_IDS\t%s" % ",".join(sorted(cached_ids, key=lambda x: order.get(x, 99999))))
    if unchanged_ids:
        print("UNCHANGED_IDS\t%s" % ",".join(sorted(unchanged_ids, key=lambda x: order.get(x, 99999))))
    for sid in sorted(skip_reason, key=lambda x: order[x]):
        print("SKIP_REASON\t%s·%s" % (sid, skip_reason[sid]))
    # P4-2：全绿时写机器留痕（不参与 §111 判据，仅供发版脚本核对 commit 与四桶读数）。
    # 写盘失败不影响 summary 结论；路径跟随 GATE_CACHE_DIR（缺省仓库根 .gate-cache/，已在 .gitignore）。
    if (balance == "OK" and ids and len(buckets["PASS"]) == len(ids)
            and not buckets["FAIL"] and not buckets["SKIP"] and not buckets["SILENT"]):
        root = os.path.dirname(os.path.dirname(os.path.abspath(gate)))
        cache_dir = os.environ.get("GATE_CACHE_DIR") or os.path.join(root, ".gate-cache")
        try:
            commit = subprocess.check_output(
                ["git", "-C", root, "rev-parse", "HEAD"], stderr=subprocess.DEVNULL,
                text=True).strip()
        except Exception:
            commit = ""
        try:
            os.makedirs(cache_dir, exist_ok=True)
            with open(os.path.join(cache_dir, "last_green.json"), "w", encoding="utf-8") as fh:
                json.dump({
                    "commit": commit,
                    "pass": len(buckets["PASS"]),
                    "fail": 0,
                    "skip": 0,
                    "silent": 0,
                    "total": len(ids),
                    "balance": balance,
                    "rc": 0,
                    "ts": int(time.time()),
                }, fh, ensure_ascii=False, sort_keys=True)
                fh.write("\n")
        except Exception:
            pass


def cmd_check(gate):
    """emit 的正确性前提：前言（第一段之前）除 `set`/`cd`/驱动标记区/顶格函数定义外不许有副作用。

    为什么必须钉住：内层脚本只搬「前言里的函数定义」，不搬前言里的普通语句。今天前言恰好只有
    set/cd/py_tests，所以搬运等价；哪天有人往前言加一句 `FOO=$(...)` 或 `mkdir`，
    collect 的内层脚本会**安静地少做那件事**，读数就不属于那段了——"少搬一步"没人会看见。
    """
    lines = read_lines(gate)
    mask = heredoc_mask(lines)
    sections, prologue_end, funcs = parse(lines)
    func_lines = set()
    for _n, s, e, _sid in funcs:
        for i in range(s, e):
            func_lines.add(i)
    driver_zone = [False] * len(lines)
    inside = False
    for i, line in enumerate(lines):
        if line.startswith(DRIVER_BEGIN):
            inside = True
        if i < prologue_end:
            driver_zone[i] = inside
        if line.startswith(DRIVER_END):
            inside = False
    bad = []
    for i in range(prologue_end):
        if mask[i] or i in func_lines or driver_zone[i]:
            continue
        raw = lines[i]
        stripped = raw.strip()
        if not stripped or stripped.startswith("#"):
            continue
        if raw == "set -euo pipefail" or CD_RE.match(raw):
            continue
        bad.append((i + 1, raw[:70]))
    # §382 manifest 覆盖校验：每段都要有输入 glob 声明（或显式 always_sections），且键不能重复。
    # 只在 manifest 存在时校验（仓库主树一定存在；临时夹具的独立小门禁不强制带 manifest）。
    root = os.path.dirname(os.path.abspath(gate)) + "/.."
    mpath = os.path.join(root, MANIFEST_REL)
    manifest_bad = 0
    if os.path.exists(mpath):
        class _Pairs(list):
            pass
        try:
            with open(mpath, encoding="utf-8") as fh:
                raw = json.load(fh, object_pairs_hook=_Pairs)
            top = {}
            for k, v in raw:
                if k in top:
                    bad.append((0, "manifest duplicate top key %s" % k))
                    manifest_bad += 1
                top[k] = v
            sec_pairs = top.get("sections")
            declared = {}
            if isinstance(sec_pairs, _Pairs):
                for k, v in sec_pairs:
                    if k in declared:
                        bad.append((0, "manifest duplicate section key %s" % k))
                        manifest_bad += 1
                    declared[k] = v
            else:
                bad.append((0, "manifest invalid sections object"))
                manifest_bad += 1
            always = set(top.get("always_sections") or [])
            sec_ids = [s[0] for s in sections]
            for sid in sec_ids:
                if sid not in declared and sid not in always:
                    bad.append((0, "manifest missing section %s" % sid))
                    manifest_bad += 1
            known = set(sec_ids)
            for sid in sorted(set(declared) | always):
                if sid not in known:
                    bad.append((0, "manifest unknown section %s" % sid))
                    manifest_bad += 1
            if set(declared) & always:
                bad.append((0, "manifest section in both sections and always_sections"))
                manifest_bad += 1
            mut_decl = top.get("mutator_sections")
            if "mutator_sections" in top:
                if not isinstance(mut_decl, list) or any(str(x) not in known for x in mut_decl):
                    bad.append((0, "manifest mutator_sections must be a list of known section ids"))
                    manifest_bad += 1
        except Exception as e:  # noqa: BLE001
            bad.append((0, "manifest invalid: %s" % e))
            manifest_bad = 1
    print("CHECK_MANIFEST_BAD\t%d" % manifest_bad)
    print("CHECK_SECTIONS\t%d" % len(sections))
    print("CHECK_PROLOGUE_SIDE_EFFECTS\t%d" % len(bad))
    for ln, raw in bad:
        print("OFFENDER\t%d\t%s" % (ln, raw))
    if len(sections) < 50:
        print("CHECK\tFAIL 派生段数 %d 过短（本仓门禁应为 100+ 段）＝解析与脚本格式脱节，collect 读数无意义" % len(sections))
        return 1
    if bad:
        print("CHECK\tFAIL 前言里有 %d 处非函数副作用语句，collect 装配不会搬运它们（见 OFFENDER 行）" % len(bad))
        return 1
    print("CHECK\tOK")
    return 0


def main(argv):
    if len(argv) < 3:
        raise SystemExit(__doc__)
    cmd = argv[1]
    if cmd == "sections":
        cmd_sections(argv[2])
    elif cmd == "helpers":
        cmd_helpers(argv[2])
    elif cmd == "emit":
        cmd_emit(argv[2], argv[3], argv[4], argv[5])
    elif cmd == "emit-one":
        cmd_emit_one(argv[2], argv[3], argv[4], argv[5])
    elif cmd == "deps":
        cmd_deps(argv[2])
    elif cmd == "parallel_units":
        cmd_parallel_units(argv[2], argv[3], argv[4], argv[5], argv[6:])
    elif cmd == "selftest":
        return cmd_selftest(argv[2])
    elif cmd == "classify":
        cmd_classify(argv[2], argv[3], argv[4])
    elif cmd == "summary":
        cmd_summary(argv[2], argv[3])
    elif cmd == "check":
        return cmd_check(argv[2])
    elif cmd == "changed":
        base = argv[3] if len(argv) > 3 else os.environ.get("GATE_DIFF_BASE", "")
        root = argv[4] if len(argv) > 4 else os.getcwd()
        cmd_changed(argv[2], root, base)
    elif cmd == "selftest-cache":
        return cmd_selftest_cache(argv[2])
    else:
        raise SystemExit("gate_sections: 未知子命令 %r" % cmd)
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
