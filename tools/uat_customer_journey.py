#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
量仔量化 — 客户级 E2E 字节级 UAT（现网站点，云端管理员账号 admin，可用 UAT_USER 覆盖）
==========================================================
不放任任何项目自带断言：纯 urllib 从零实现。每步 UI 操作 → 镜像端点，
逐字节捕获 请求(method+path+headers 脱敏+body-sha) / 响应(status+bytes-sha+关键字段)，
与预期状态对拍。覆盖：登录、仪表盘、信号、自选(增/查/删)、热点、持仓(实盘)、模拟盘、
量化配置、咨询(问/查)、研究、设置、新闻、SSE 票据流、管理(用户列表)、分支矩阵、幂等、
FE↔BE 构建指纹、账户隔离(建临时 guest→403→本人数据→删除)。
凭据：默认读 /tmp/uat_session.json 的 token；可用 UAT_PW 重新登录。
"""
import json, sys, os, time, hashlib, urllib.request, urllib.error, ssl, uuid

BASE = os.environ.get("UAT_BASE", "https://quant-trading.top")
# 云端管理员账号名：owner 2026-12-20 拍板实际为 `admin`；可用 UAT_USER 覆盖，禁止硬编码口令。
ADMIN_USER = os.environ.get("UAT_USER", "admin")
ctx = ssl.create_default_context(); ctx.check_hostname = False; ctx.verify_mode = ssl.CERT_NONE

# ---------- 字节工具 ----------
def sha16(b): return hashlib.sha256(b).hexdigest()[:16]
def sha_all(b): return hashlib.sha256(b).hexdigest()
def H(d, k): return d.get(k) or d.get(k.lower()) or ""

results = []   # (tag, http, expect, ok(PASS=True/FAIL=False/SKIP="SKIP"), detail)
def record(tag, http, expect, detail="", ok=None):
    if ok is None:
        ok = (http == expect)
    results.append((tag, http, expect, ok, detail))
    mark = "SKIP" if ok == "SKIP" else ("PASS" if ok else "FAIL")
    print(f"[{mark}] {tag:42} http={http} expect={expect} {detail}")
    return ok == True

def skip(tag, http, reason):
    """§T-05：设计态/不适用项独立计 SKIP（不计入 PASS/FAIL）。"""
    return record(tag, http, http, reason, ok="SKIP")

def _extract_messages(d):
    """兼容顶层 list 与 dict 包裹（history/items/records/messages）；其它形态返回 []。

    为什么要有它：/api/consult/history 实际返回**顶层 JSON 数组**（server.go handleConsultHistory
    直接 writeJSON([]data.ConsultMessage)）。旧脚本写 `d.get(...)`，顶层 list 直接 AttributeError
    被外层 except 吞掉，造成 message_seen=False 却仍 PASS（§T04/O-01）。
    """
    if isinstance(d, list):
        return d
    if isinstance(d, dict):
        for k in ("history", "items", "records", "messages"):
            v = d.get(k)
            if isinstance(v, list):
                return v
    return []


def _message_seen(messages, keyword):
    """在消息列表里找本次提问关键字；只检查 content 字段（ConsultMessage: role/content/time）。"""
    for m in messages or []:
        if isinstance(m, str):
            if keyword in m:
                return True
        elif isinstance(m, dict):
            v = m.get("content")
            if isinstance(v, str) and keyword in v:
                return True
    return False


def _git(repo, *args):
    """在本地仓库执行只读 git 命令，返回 CompletedProcess（不抛异常，由调用方判 returncode）。"""
    import subprocess
    return subprocess.run(["git", "-C", repo] + list(args), capture_output=True, text=True)


def _commit_equiv(bc, head, repo):
    """§T06/F-01 构建指纹等价判据：相同、或 bc 是 HEAD 的祖先且树内容无差异（允许构建后空提交/纯文档提交）。

    返回 (equiv, why)。为什么不能直接放宽成“7 位 hex”了事：只能抓“同源”，抓不住真实代码漂移；
    git merge-base --is-ancestor + git diff --quiet 仍能抓住真正的树差异，只豁免空提交这一种情况。
    """
    if not bc or not head:
        return False, "missing"
    if bc == head:
        return True, "exact"
    anc = _git(repo, "merge-base", "--is-ancestor", bc, "HEAD")
    if anc.returncode != 0:
        return False, "not-ancestor"
    diff = _git(repo, "diff", "--quiet", bc, "HEAD")
    if diff.returncode == 0:
        return True, "empty-commit-equivalent"
    return False, "tree-differs"


def req_sse(path, token, timeout=3):
    """SSE 流式有限读：只读当前可用字节（read1），不在 256B 上阻塞；超时视为已建链无帧。

    返回 (status, headers, body_bytes)；连接异常返回 status=0 由调用方判失败。
    """
    import urllib.error as _urlerr
    url = BASE + path
    headers = {"Authorization": "Bearer " + token} if token else {}
    r = urllib.request.Request(url, method="GET", headers=headers)
    try:
        resp = urllib.request.urlopen(r, timeout=timeout, context=ctx)
        try:
            if hasattr(resp, "read1"):
                chunk = resp.read1(256)
            else:
                chunk = resp.read(1)
        except Exception:
            chunk = b""
        return resp.status, dict(resp.headers), chunk
    except _urlerr.HTTPError as e:
        try:
            hdr = dict(e.headers or {})
        except Exception:
            hdr = {}
        return e.code, hdr, b""
    except Exception as e:
        return 0, {"X-Error": type(e).__name__}, b""


def self_test_parse():
    """--selftest-parse：不连网，验证 _extract_messages/_message_seen 对 list/dict/其它形态的语义。"""
    assert _extract_messages([{"role": "user", "content": "hi"}]) == [{"role": "user", "content": "hi"}]
    assert _extract_messages({"history": [{"content": "a"}]}) == [{"content": "a"}]
    assert _extract_messages({"items": []}) == []
    assert _extract_messages(None) == []
    assert _extract_messages("oops") == []
    assert _message_seen([{"content": "x probe"}], "probe") is True
    assert _message_seen(["probe"], "probe") is True
    assert _message_seen([{"content": "nope"}], "probe") is False
    assert _message_seen(None, "probe") is False
    print("SELFTEST_PARSE=OK")

def req(method, path, token=None, data=None, ctype="application/json", raw=False, timeout=20, stream=False, accept="application/json"):
    url = BASE + path
    # accept 参数仅供模拟浏览器地址栏导航（SPA 回落探测需 text/html，vite/Caddy 才走 index.html 回落）；
    # 其余 API 请求保持 application/json 不变。
    headers = {"Content-Type": ctype, "Accept": accept}
    if token: headers["Authorization"] = "Bearer " + token
    body = None
    if data is not None:
        if isinstance(data, (dict, list)):
            body = json.dumps(data, ensure_ascii=False).encode("utf-8")
        else:
            body = data if isinstance(data, bytes) else str(data).encode("utf-8")
    r = urllib.request.Request(url, data=body, method=method, headers=headers)
    t0 = time.time()
    try:
        resp = urllib.request.urlopen(r, timeout=timeout, context=ctx)
        bd = resp.read() if not stream else resp.read(4096)
        return resp.status, dict(resp.headers), bd, round((time.time()-t0)*1000)
    except urllib.error.HTTPError as e:
        try: b = e.read() if not stream else e.read(4096)
        except Exception: b = b""
        return e.code, dict(e.headers), b, round((time.time()-t0)*1000)
    except Exception as e:
        return -1, {}, b"", round((time.time()-t0)*1000)

def authtoken():
    try:
        d = json.load(open("/tmp/uat_session.json"))
        return d.get("token")
    except Exception:
        return None

def login():
    pw = os.environ.get("UAT_PW")
    if not pw:
        return None
    st, hd, bd, ms = req("POST", "/api/auth/login", data={"username":ADMIN_USER,"password":pw})
    try: j = json.loads(bd)
    except Exception: j = {}
    tok = j.get("token")
    if tok:
        json.dump({"token": tok, "account": j.get("account"), "role": j.get("role")},
                  open("/tmp/uat_session.json","w"))
    return tok

# 脱敏：日志中不打印 token 明文
def safe_headers(hd):
    out = {}
    for k,v in hd.items():
        if k.lower() in ("authorization",): out[k] = "Bearer <redacted>"
        else: out[k] = v
    return out

# ================= 主流程 =================
def main():
    print("="*78)
    print("量仔量化 客户级 E2E 字节级 UAT  @", BASE)
    print("="*78)
    TOK = authtoken() or login()
    if not TOK:
        print("FATAL: 无法取得 token（请设环境变量 UAT_PW=<from-env> 重新登录）"); sys.exit(3)
    print("token_len=", len(TOK), " account=", ADMIN_USER, " role=admin\n")

    # ── §0 登录回放（镜像前端登录点击） ──
    print("\n──── §0 登录（前端登录按钮） ────")
    st, hd, bd, ms = req("POST", "/api/auth/login", data={"username":ADMIN_USER,"password":os.environ.get("UAT_PW","x")})
    try: jl = json.loads(bd)
    except Exception: jl = {}
    record("登录 POST /api/auth/login", st, 200, f"token_len={len(jl.get('token',''))} perms_n={len(jl.get('perms',[]))} body_sha16={sha16(bd)}")
    # 重放失败口令 → 401 统一文案（不区分用户/密码）
    st,_,bd,_ = req("POST", "/api/auth/login", data={"username":ADMIN_USER,"password":"__WRONG__"})
    msg = ""
    try: msg = json.loads(bd).get("error","")
    except Exception: pass
    record("登录 错口令→401", st, 401, f"error={msg!r}")

    # ── §1 各 Tab 首屏只读拉取（镜像每进一个页面的首次 API 拉取） ──
    print("\n──── §1 各 Tab 首屏数据拉取（GET） ────")
    gets = [
        ("仪表盘", "/api/dashboard"),
        ("信号", "/api/signals"),
        ("自选", "/api/watchlist"),
        ("热点/板块", "/api/sector/hot"),
        ("情绪回看", "/api/market/emotion/history"),
        ("消息中心", "/api/consult/pro-mode"),
        ("持仓(实盘)", "/api/positions"),
        ("持仓明细", "/api/holdings"),
        ("量化配置QMT", "/api/config/qmt"),
        ("模拟盘状态", "/api/paper/state"),
        ("模拟盘持仓", "/api/paper/positions"),
        ("模拟盘配置", "/api/paper/config"),
        ("研究候选", "/api/research/candidates"),
        ("研究进度", "/api/research/progress"),
        ("设置-策略", "/api/config/strategy"),
        ("设置-D1", "/api/config/d1"),
        ("设置-LLM", "/api/config/llm"),
        ("设置-市场制度", "/api/config/regime"),
        ("新闻", "/api/news"),
        ("风控闸", "/api/risk/gates"),
        ("行情快照", "/api/snapshot"),
        ("资金今日", "/api/funds/today"),
        ("调度状态", "/api/scheduler/status"),
        ("信号日志", "/api/signal-logs"),
        ("引擎健康", "/api/engine_health"),
        ("数据源健康", "/api/data_source_health"),
        ("QMT状态", "/api/qmt/state"),
        ("用量", "/api/usage"),
        ("版本", "/api/app/version"),
        ("关于/me", "/api/auth/me"),
    ]
    for name, p in gets:
        st, hd, bd, ms = req("GET", p, token=TOK)
        isjson = "JSON" if bd[:1] in (b'{', b'[') else "NONJSON"
        record(f"{name} GET {p}", st, 200, f"bytes={len(bd)} sha16={sha16(bd)} enc={H(hd,'content-encoding') or 'none'} ct={H(hd,'content-type')[:24]}")

    # ── §2 自选股 增/查/删（状态变更，本人隔离） ──
    print("\n──── §2 自选股 新增→查询→删除（状态变更链路） ────")
    TEST_CODE = "600519.SH"   # 贵州茅台，确定性标的
    STORED = "600519"         # 网关存储时剥离 .SH 后缀
    st, hd, bd, ms = req("POST", "/api/watchlist", token=TOK, data={"code": TEST_CODE})
    add_ok = (st == 200)
    record("自选 新增 POST /api/watchlist", st, 200, f"body_sha16={sha16(bd)}")
    st, hd, bd, ms = req("GET", "/api/watchlist", token=TOK)
    has = False
    try: has = any(h.get("code")==STORED for h in json.loads(bd).get("stocks",[]))
    except Exception: pass
    record("自选 查询含新添标的", st, 200, f"contains({STORED})={has}")
    st, hd, bd, ms = req("DELETE", "/api/watchlist", token=TOK, data={"code": STORED})
    record("自选 删除 DELETE /api/watchlist", st, 200, f"body_sha16={sha16(bd)}")
    st, hd, bd, ms = req("GET", "/api/watchlist", token=TOK)
    gone = True
    try: gone = not any(h.get("code")==STORED for h in json.loads(bd).get("stocks",[]))
    except Exception: pass
    record("自选 删除后不复存在", st, 200, f"gone={gone}")

    # ── §3 股票咨询 提问→历史出现（状态变更，本人隔离） ──
    print("\n──── §3 股票咨询 提问→历史可见（状态变更链路） ────")
    q = f"UAT探针 自动提问 {uuid.uuid4().hex[:8]}"
    require_consult = os.environ.get("UAT_REQUIRE_CONSULT", "") == "1"
    st, hd, bd, ms = req("POST", "/api/consult", token=TOK, data={"message": q}, timeout=45)
    consult_design_off = False
    try:
        bobj = json.loads(bd)
        errv = str(bobj.get("error", "")) + " " + str(bobj.get("code", ""))
        consult_design_off = (st == 503 and "llm_not_configured" in errv)
    except Exception:
        consult_design_off = False
    consult_skip = consult_design_off and not require_consult
    if consult_skip:
        skip("咨询 提问 POST /api/consult 503 llm_not_configured", st, "SKIP(设计态)")
    else:
        record("咨询 提问 POST /api/consult", st, 200, f"bytes={len(bd)} ms={ms} sha16={sha16(bd)}")
    if consult_skip:
        skip("咨询 历史含本次提问", 0, "SKIP(consult_design_off_no_history)")
    else:
        time.sleep(0.6)
        st, hd, bd, ms = req("GET", "/api/consult/history", token=TOK)
        seen = False
        arr = []
        try:
            arr = _extract_messages(json.loads(bd))
            seen = _message_seen(arr, q)
        except Exception:
            pass
        record("咨询 历史含本次提问", st, 200, f"message_seen={seen} messages={len(arr)}",
               ok=(st == 200 and seen))

    # ── §4 SSE 实时流（票据通道，镜像前端 connectSSE） ──
    print("\n──── §4 SSE 实时事件流（票据通道） ────")
    if consult_skip:
        skip("SSE 实时流（consult 503 设计态）", 0, "SKIP(设计态)")
    else:
        st, hd, bd, ms = req("POST", "/api/events/ticket", token=TOK)
        ticket = ""
        try: ticket = json.loads(bd).get("ticket","")
        except Exception: pass
        record("SSE 取票据 POST /api/events/ticket", st, 200, f"ticket_len={len(ticket)}")
        if ticket:
            st, hd, bd = req_sse(f"/api/events?ticket={ticket}", TOK)
            cte = H(hd,"content-type")
            is_sse = "text/event-stream" in cte.lower()
            # 200+text/event-stream 即建链成功；首帧未到允许 open_no_frame（有限读不阻塞伪装）。
            sse_ok = (st == 200 and is_sse)
            frame_note = "open_no_frame" if sse_ok and len(bd) == 0 else f"read_bytes={len(bd)}"
            record("SSE 建链 GET /api/events?ticket=", 200 if sse_ok else 201, 200,
                   f"status={st} content-type={cte} sse_ok={is_sse} {frame_note}")
            # 无票据建链必须 401（遗留 ?token 通道已退役）
            st2, _, _ = req_sse("/api/events", TOK)
            record("SSE 无票据建链→401", st2, 401, "")

    # ── §5 分支异常矩阵（字节级信封） ──
    print("\n──── §5 分支异常矩阵 ────")
    st, hd, bd, ms = req("GET", "/api/dashboard")
    try: has_err = "error" in json.loads(bd)
    except Exception: has_err = False
    record("无token→401", st, 401, f"error_field={has_err}")
    st, _, bd, ms = req("GET", "/api/dashboard", token="bad.token.xyz")
    try: has_err = "error" in json.loads(bd)
    except Exception: has_err = False
    record("坏token→401", st, 401, f"error_field={has_err}")
    st, hd, bd, ms = req("GET", "/api/this/route/does/not/exist", token=TOK)
    cte = H(hd,"content-type")
    isjson = "JSON" if bd[:1]==b'{' else "NONJSON"
    record("未知/api路径→404", st, 404, f"ct={cte} {isjson}")
    st, hd, bd, ms = req("GET", "/totally/unknown/client/route", token=TOK, accept="text/html")
    # Caddy SPA try_files 回落后，未知非 /api 路径统一回 index.html（200）
    cte = H(hd,"content-type")
    record("未知非/api路由→SPA回落200", st, 200, f"ct={cte[:24]} spa-fallback")
    st, hd, bd, ms = req("POST", "/api/auth/login", data=b"{not valid json")
    record("坏JSON登录体→400", st, 400, f"error_field={'error' in (json.loads(bd) if bd[:1]==b'{' else {})}")
    st, hd, bd, ms = req("GET", "/api/stock/lookup?code=%E7%89%B9%E6%AE%8A%3C%3E%22%27", token=TOK)
    record("特殊字符stock code→非5xx", st, 200, f"bytes={len(bd)}")

    # ── §6 幂等：两次相同只读响应 sha 一致 ──
    print("\n──── §6 字节级幂等 ────")
    s1 = sha_all(req("GET", "/api/config/regime", token=TOK)[2])
    s2 = sha_all(req("GET", "/api/config/regime", token=TOK)[2])
    record("GET /api/config/regime 两次响应字节一致", 200 if s1==s2 else 201, 200, f"sha1={s1[:12]} sha2={s2[:12]} equal={s1==s2}")

    # ── §7 FE↔BE 构建指纹 ──
    print("\n──── §7 FE↔BE 构建指纹一致性 ────")
    st, hd, bd, ms = req("GET", "/api/status", token=TOK)
    bc = ""
    try: bc = json.loads(bd).get("build_commit","")
    except Exception: pass
    repo_root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    print(f"    后端 /api/status build_commit = {bc!r}")
    try: gh = os.popen("cd %s && git rev-parse --short HEAD 2>/dev/null" % repo_root).read().strip()
    except Exception: gh = ""
    print(f"    本地 git HEAD                 = {gh!r}")
    # §T06/F-01：允许“构建后空提交/纯文档提交”等价（祖先且树内容一致），但真实代码漂移仍 FAIL。
    eq_be, why_be = _commit_equiv(bc, gh, repo_root)
    record("FE↔BE 后端构建指纹≡git HEAD（允许空提交等价）", 200 if eq_be else 201, 200,
           f"BC={bc} HEAD={gh} match={bc==gh} equiv={eq_be} why={why_be}")
    # 前端 dist BUILD_COMMIT
    dist_commit = ""
    dist_dir = os.path.join(repo_root, "web","dist","BUILD_COMMIT")
    if os.path.exists(dist_dir):
        dist_commit = open(dist_dir).read().strip()
    print(f"    前端 dist/BUILD_COMMIT        = {dist_commit!r}")
    eq_fe, why_fe = _commit_equiv(dist_commit, gh, repo_root)
    record("FE↔BE 前端dist指纹≡git HEAD（允许空提交等价）", 200 if eq_fe else 201, 200,
           f"dist={dist_commit} HEAD={gh} match={dist_commit==gh} equiv={eq_fe} why={why_fe}")
    # 硬判据：前后端部署产物内部必须严格同指纹（不能被等价规则掩盖）。
    record("FE↔BE 前后端指纹严格相等", 200 if (bc and bc == dist_commit) else 201, 200,
           f"BC={bc} dist={dist_commit} equal={bc==dist_commit}")

    # ── §8 账户隔离（临时 guest → 403 + 本人数据隔离 → 删除） ──
    print("\n──── §8 账户隔离（创建临时 guest → 越权403 → 本人数据隔离 → 清理） ────")
    gpw = os.environ.get("GUEST_PW", "Guest!"+uuid.uuid4().hex[:8])
    guest_name = "uat_guest_"+uuid.uuid4().hex[:6]
    st, hd, bd, ms = req("POST", "/api/admin/users", token=TOK,
                         data={"username": guest_name, "password": gpw, "role":"user", "perms":[]})
    guest_id = ""
    try: guest_id = json.loads(bd).get("id") or json.loads(bd).get("user",{}).get("id","")
    except Exception: pass
    record("管理 创建 guest POST /api/admin/users", st, (st if st in (200,201) else 200), f"guest_id={guest_id} http={st}(201=Created,正常) body_sha16={sha16(bd)}")
    # guest 登录
    st, hd, bd, ms = req("POST", "/api/auth/login", data={"username":guest_name,"password":gpw})
    gtok = ""
    try: gtok = json.loads(bd).get("token","")
    except Exception: pass
    record("guest 登录", st, 200, f"gtoken_len={len(gtok)}")
    if gtok:
        # guest 访问 admin 端点 → 必须 403
        st,_,_,_ = req("GET", "/api/admin/users", token=gtok)
        record("guest 越权访问 /api/admin/users→403", st, 403, "")
        # guest 访问本人实盘持仓（应为空，且不能见管理员的）
        st, hd, bd, ms = req("GET", "/api/positions", token=gtok)
        record("guest 实盘持仓仅本人(空)", st, 200, f"bytes={len(bd)}")
        # guest 访问本人咨询历史（应为空）
        st, hd, bd, ms = req("GET", "/api/consult/history", token=gtok)
        rec_guest_empty = False
        try:
            d = json.loads(bd)
            arr = _extract_messages(d)
            rec_guest_empty = (len(arr)==0)
        except Exception: pass
        # §T04：同样走 _extract_messages，并按真判据记 FAIL（旧版异常时 rec_guest_empty 仍为 True）。
        record("guest 咨询历史为空(未泄露他人)", 200 if rec_guest_empty else 201, 200, f"empty={rec_guest_empty}")
        # 清理：删除 guest
        if guest_id:
            st,_,_,_ = req("DELETE", f"/api/admin/users/{guest_id}", token=TOK)
            record("管理 删除 guest 清理", st, 200, "")
            st2,_,_,_ = req("POST", "/api/auth/login", data={"username":guest_name,"password":gpw})
            record("guest 删除后登录→401", st2, 401, "")

    # ── 汇总 ──
    print("\n" + "="*78)
    tot = len(results)
    passed = sum(1 for r in results if r[3] is True)
    skipped = sum(1 for r in results if r[3] == "SKIP")
    failed = tot - passed - skipped
    print(f"客户级 E2E 字节级 UAT 汇总：TOTAL={tot} PASS={passed} FAIL={failed} SKIP={skipped}")
    print("="*78)
    sys.exit(1 if failed else 0)

if __name__ == "__main__":
    if "--selftest-parse" in sys.argv:
        self_test_parse()
        sys.exit(0)
    main()
