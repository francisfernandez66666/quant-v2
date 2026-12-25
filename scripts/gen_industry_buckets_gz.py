#!/usr/bin/env python3
# gen_industry_buckets_gz.py — 载体集中度桶的行业/概念映射回填（§BUCKETS-20261112）。
#
# 背景：industry_map / concept_map 两个烘参键自 2026-11-10 装机以来**没有任何链生成**
# （恒空），载体集中度桶闸（PLAN_CARRIER_RISK_REBUILD §1.2 的 MUST-BAKE 项）对全部
# 买入 fail-closed —— 11-12 盒子实录 64 个买入意图全部 sector_bucket_unknown。
#
# 多源补齐（幂等，只补缺，已有行业的票不重查）：
#   源1 baostock query_stock_industry（申万，~5.2k 覆盖，主源）
#   源2 akshare 东财行业板块（IP 限流时整源跳过，不重试不阻塞）
#   源3 akshare 雪球/东财个股逐只（慢，只处理残余）
# 键写**双形态**：纯6位 + `.SZ|.SH` 后缀 + `SZ|SH` 前缀——监视池/precalc 的键形态
# 混杂（11-12 实录：precalc 92 只带后缀、27 只纯 6 位），单形态必然查空。
#
# 用法：/opt/quant/venv/bin/python3 scripts/gen_industry_buckets_gz.py [--build-dir D]
# 锚行：BUCKETS_RESULT covered=x/y entries=z sources=a,b,c
import argparse
import datetime
import json
import os
import sqlite3
import sys
import time

DEFAULT_BUILD_DIR = os.environ.get("CARRIER_BUILD_DIR", "/opt/quant/carrier_build")
DEFAULT_FUYAO_DB = os.environ.get("PREGEN_LOCAL_DB", "/var/lib/quant-trading-v2/trading.db")
TZ8 = datetime.timezone(datetime.timedelta(hours=8))


def symbol_base(c):
    """任意键形态归一到纯 6 位：裸码 / 000001.SZ / SZ000001 / 带空白。

    §BUCKETS-MULTITENANT（2026-12-14）：本脚本自己写出的双形态键里带前缀的那种
    必须自产自认，否则下一轮回填把 `SZ000001` 当垃圾丢掉，出现 covered=0/0 静默退 2。
    非纯 6 位数字（含 GARBAGE / None）一律返回空串，由调用方过滤。
    """
    s = str(c or "").strip()
    if s[:2].upper() in ("SH", "SZ"):      # 本脚本自己写出的前缀形态
        s = s[2:]
    return s[:6] if len(s) >= 6 and s[:6].isdigit() else ""


def suffix_shape(c):
    if len(c) == 6 and c.isdigit():
        return c + (".SH" if c.startswith(("6", "9")) else ".SZ")
    return None


def prefix_shape(c):
    if len(c) == 6 and c.isdigit():
        return ("SH" if c.startswith(("6", "9")) else "SZ") + c
    return None


def src_baostock():
    import baostock as bs
    lg = bs.login()
    try:
        rs = bs.query_stock_industry()
        rows = []
        while rs.error_code == "0" and rs.next():
            rows.append(rs.get_row_data())
    finally:
        bs.logout()
    out = {}
    for r in rows:
        if len(r) >= 4:
            code = r[1].split(".")[-1] if "." in r[1] else r[1]
            name = (r[3] or "").strip()
            if len(code) == 6 and code.isdigit() and name:
                out[code] = name
    return out, "baostock"


def src_em():
    import akshare as ak
    df = ak.stock_board_industry_name_em()
    out = {}
    for _, row in df.iterrows():
        board = str(row.get("板块名称") or "")
        try:
            cons = ak.stock_board_industry_cons_em(symbol=str(row.get("板块代码") or ""))
            for _, r in cons.iterrows():
                c = str(r.get("代码") or "")
                if len(c) == 6 and c.isdigit() and board:
                    out[c] = board
        except Exception:
            continue  # 单板块失败不拖整源
    return out, "em"


def src_xq(miss):
    """逐只兜底（慢）：雪球个股资料的行业字段；东财个股接口作第二尝试。"""
    import akshare as ak
    out = {}
    errs = []
    for s in miss:
        sym = prefix_shape(s) or s
        name = ""
        for fn, arg in ((getattr(ak, "stock_individual_basic_info_xq", None), sym),
                        (getattr(ak, "stock_individual_info_em", None), s)):
            fn_name = getattr(fn, "__name__", "?")
            if fn is None:
                continue
            try:
                info = fn(arg)
                kv = {}
                if hasattr(info, "itertuples") or hasattr(info, "columns"):
                    cols = list(getattr(info, "columns", []) or [])
                    if cols and "item" in cols:
                        kv = {str(a): str(b) for a, b in zip(info.get("item") or [],
                                                             info.get("value") or [])}
                    else:
                        for _, r in info.iterrows():
                            kv[str(r.iloc[0])] = str(r.iloc[1])
                name = kv.get("行业") or kv.get("industry") or kv.get("所属行业") or ""
                if name:
                    break
            except Exception as exc:  # noqa: BLE001
                if len(errs) < 3:
                    errs.append("%s:%r" % (fn_name, exc))
                time.sleep(0.2)
        if name:
            out[s] = name.strip()
        time.sleep(0.3)
    if errs:
        print("BUCKETS_XQ_ERRS %s" % " | ".join(errs))
    return out, "xq"


def _parse_compact_day(s):
    """YYYYMMDD -> date；非法返回 None。"""
    s = str(s or "").strip()
    if len(s) != 8 or not s.isdigit():
        return None
    try:
        return datetime.date(int(s[:4]), int(s[4:6]), int(s[6:8]))
    except ValueError:
        return None


def _expand_dual(norm):
    """纯 6 位 base map -> 双形态（纯6位 + .SH/.SZ 后缀 + SH/SZ 前缀）。"""
    out = {}
    for c, v in norm.items():
        if not v:
            continue
        out[c] = v
        for k in (suffix_shape(c), prefix_shape(c)):
            if k:
                out[k] = v
    return out


def _fuyao_official(db_path, target_day, symbols, max_age_days, min_cov_pct):
    """从 ths_index_members 当日/最新快照生成官方行业/概念映射（纯 6 位 base map）。

    返回 dict 或 None：
      {"day": snap_day, "industry": {...}, "concept": {...},
       "industry_ok": bool, "concept_ok": bool}
    覆盖率分母是 symbols（池内票）；0=拒用由调用方保证（这里再兜一次）。
    """
    if max_age_days <= 0 or min_cov_pct <= 0 or not os.path.exists(db_path):
        print("BUCKETS_FUYAO_SKIP reason=%s db=%s" % (
            "disabled_or_zero" if max_age_days <= 0 or min_cov_pct <= 0 else "db_missing",
            db_path))
        return None
    tday = _parse_compact_day(target_day)
    if tday is None:
        print("BUCKETS_FUYAO_SKIP reason=bad_target_day target_day=%r" % (target_day,))
        return None
    try:
        conn = sqlite3.connect("file:%s?mode=ro" % db_path, uri=True)
    except sqlite3.Error as exc:
        print("BUCKETS_FUYAO_SKIP reason=db_open_failed err=%r" % (exc,))
        return None
    try:
        row = conn.execute("SELECT MAX(day) FROM ths_index_members").fetchone()
        snap_day = str(row[0] or "") if row else ""
        sday = _parse_compact_day(snap_day)
        if sday is None:
            print("BUCKETS_FUYAO_SKIP reason=no_snapshot")
            return None
        age_days = (tday - sday).days
        if age_days < 0 or age_days > max_age_days:
            print("BUCKETS_FUYAO_SKIP reason=stale snap_day=%s target_day=%s age_days=%d max_age_days=%d"
                  % (snap_day, target_day, age_days, max_age_days))
            return None
        rows = conn.execute(
            "SELECT index_code, index_name, tag, stock_code FROM ths_index_members WHERE day=?",
            (snap_day,)).fetchall()
    except sqlite3.Error as exc:
        print("BUCKETS_FUYAO_SKIP reason=query_failed err=%r" % (exc,))
        return None
    finally:
        conn.close()
    # 分 tag 分概念名/成员数；同一指数可能因名称缺失跳过。
    tag_members = {"industry": {}, "cn_concept": {}}
    for idx_code, idx_name, tag, stock_code in rows:
        tag = str(tag or "")
        if tag not in tag_members:
            continue
        base = symbol_base(stock_code)
        name = str(idx_name or "").strip()
        if not base or not name:
            continue
        idx_code = str(idx_code or "")
        ent = tag_members[tag].setdefault(idx_code, {"name": name, "stock": set()})
        ent["stock"].add(base)
    out = {}
    for tag in ("industry", "cn_concept"):
        counts = {code: len(ent["stock"]) for code, ent in tag_members[tag].items()}
        # 一股多概念/行业：成员数升序（最具体），再按概念/指数 thscode 升序打破平局。
        cand = {}
        for code, ent in tag_members[tag].items():
            for base in ent["stock"]:
                cand.setdefault(base, []).append((counts[code], code, ent["name"]))
        chosen = {}
        for base, items in cand.items():
            items.sort(key=lambda x: (x[0], x[1]))
            chosen[base] = items[0][2]
        out[tag] = chosen
    denom = len(symbols)
    ind_ok = False
    con_ok = False
    if denom > 0:
        ind_cov = sum(1 for s in symbols if s in out["industry"]) * 100.0 / denom
        con_cov = sum(1 for s in symbols if s in out["cn_concept"]) * 100.0 / denom
        ind_ok = ind_cov >= min_cov_pct and bool(out["industry"])
        con_ok = con_cov >= min_cov_pct and bool(out["cn_concept"])
    else:
        ind_cov = con_cov = 0.0
    print("BUCKETS_FUYAO_READ snap_day=%s age_days=%d ind_cov=%.2f con_cov=%.2f "
          "min_cov=%.2f ind_ok=%s con_ok=%s"
          % (snap_day, (tday - sday).days, ind_cov, con_cov, min_cov_pct, ind_ok, con_ok))
    return {"day": snap_day, "industry": out["industry"], "concept": out["cn_concept"],
            "industry_ok": ind_ok, "concept_ok": con_ok}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--build-dir", default=DEFAULT_BUILD_DIR)
    # §FUYAO-BUCKETS（2026-12-25）：官方行业/概念成分只读源库；静态开关仍在 params 里。
    ap.add_argument("--fuyao-db", default=DEFAULT_FUYAO_DB)
    ap.add_argument("--target-day", default="")
    args = ap.parse_args()
    target_day = args.target_day.strip() or datetime.datetime.now(TZ8).strftime("%Y%m%d")
    params_path = os.path.join(args.build_dir, "qmt_gateway", "local_executor_params.json")
    with open(params_path, "r", encoding="utf-8") as fh:
        doc = json.load(fh)
    params = doc.get("params") or {}
    # 池里的键形态混杂（纯 6 位 / 带后缀 / 带前缀），先归一再去重；
    # 否则三种形态会被当成三只票重复查源，覆盖率读数也会失真。
    symbols = []
    for raw in (params.get("symbols") or []):
        base = symbol_base(raw)
        if base and base not in symbols:
            symbols.append(base)

    im = dict(params.get("industry_map") or {})
    # 已有映射的键同样可能带前后缀，必须按归一键判断是否"已覆盖"。
    have = set()
    for k in im:
        base = symbol_base(k)
        if base:
            have.add(base)
    miss = [s for s in symbols if s not in have]
    sources = []
    for src_fn in (src_baostock, src_em):
        try:
            data, tag = src_fn()
            sources.append(tag)
            for s in miss:
                if s not in im and s in data:
                    im[s] = data[s]
        except Exception as exc:  # noqa: BLE001 — 单源失败跳过不阻塞
            print("BUCKETS_SRC_FAIL %s %r" % (src_fn.__name__, exc))
    # 兜底源之后仍按归一键判残余，避免把已覆盖的票重复送进慢速逐只接口。
    have_now = set()
    for k in im:
        base = symbol_base(k)
        if base:
            have_now.add(base)
    still = [s for s in symbols if s not in have_now]
    if still:
        try:
            data, tag = src_xq(still)
            sources.append(tag)
            im.update({k: v for k, v in data.items() if k in still and v})
        except Exception as exc:  # noqa: BLE001
            print("BUCKETS_SRC_FAIL xq %r" % (exc,))

    # 双形态展开（只有纯 6 位键才展开；来源键可能已带后缀，先归一到纯 6 位）
    norm = {}
    for k, v in im.items():
        base = symbol_base(k)
        if base and v:
            norm[base] = v
    # §FUYAO-BUCKETS（2026-12-25）：官方行业/概念快照优先；开关关/无快照/超龄/行业覆盖不足
    # 逐字节走旧多源结果。官方行业达标但概念覆盖不足时保留旧概念兼容值并打日志。
    fuyao_day = None
    if params.get("fuyao_buckets_enabled"):
        max_age = int(params.get("fuyao_buckets_max_age_days") or 0)
        min_cov = float(params.get("fuyao_buckets_min_coverage_pct") or 0.0)
        off = _fuyao_official(args.fuyao_db, target_day, symbols, max_age, min_cov)
        if off and off["industry_ok"]:
            fuyao_day = off["day"]
            # 行业：官方全表 + 旧多源只补官方缺失票（池内 symbols）。
            ind_base = dict(off["industry"])
            for s in symbols:
                if s not in ind_base and s in norm:
                    ind_base[s] = norm[s]
            if off["concept_ok"]:
                con_base = dict(off["concept"])
                for s in symbols:
                    if s not in con_base and s in norm:
                        con_base[s] = norm[s]
            else:
                con_base = dict(norm)
                print("BUCKETS_CONCEPT_FALLBACK reason=coverage_below_min min_cov=%s" % min_cov)
            out_industry = _expand_dual(ind_base)
            out_concept = _expand_dual(con_base)
            sources = ["fuyao"] + sources
        else:
            print("BUCKETS_FUYAO_FALLBACK reason=%s" % (
                "no_valid_snapshot" if not off else "industry_coverage_below_min"))
            out_industry = _expand_dual(norm)
            out_concept = dict(out_industry)
    else:
        out_industry = _expand_dual(norm)
        out_concept = dict(out_industry)
    params["industry_map"] = out_industry
    params["concept_map"] = out_concept
    # §BUCKETS-MULTITENANT：市场级共享产物。扇出白名单会把 qmt_gateway/*.json
    # 原样带进每棵 staging；烘焙器读它注入 PARAMS，账号运行态空不再致命。
    buckets_path = os.path.join(os.path.dirname(params_path),
                                "local_executor_buckets.json")
    if out_industry or out_concept:
        # 只有查到行才覆盖共享产物：某次数据源全挂时保留上一版好表，
        # 绝不让一次失败把全部账号送进空桶 ABORT。
        buckets_doc = {
            "generated_at": datetime.datetime.now(TZ8).isoformat(timespec="seconds"),
            "industry_map": out_industry,
            "concept_map": out_concept,
        }
        # fuyao_buckets_day 只在官方快照被采用时写顶层；旧路径不写=（覆盖即清除）。
        # 绝不进静态 local_executor_params.json（运行态键规则）。
        if fuyao_day:
            buckets_doc["fuyao_buckets_day"] = fuyao_day
        tmp_path = buckets_path + ".tmp"
        with open(tmp_path, "w", encoding="utf-8") as fh:
            json.dump(buckets_doc, fh, ensure_ascii=True, indent=2)
        os.replace(tmp_path, buckets_path)
        print("BUCKETS_SHARED_WRITTEN path=%s entries=%d fuyao_day=%s"
              % (buckets_path, len(out_industry),
                 buckets_doc.get("fuyao_buckets_day") or "none"))
    else:
        print("BUCKETS_SHARED_SKIP reason=no_rows keep_previous=1")
    json.dump(doc, open(params_path, "w", encoding="utf-8", newline=""),
              ensure_ascii=True, indent=2)
    covered = sum(1 for s in symbols if s in out_industry)
    print("BUCKETS_RESULT covered=%d/%d entries=%d sources=%s"
          % (covered, len(symbols), len(out_industry), ",".join(sources) or "none"))
    return 0 if covered else 2


if __name__ == "__main__":
    sys.exit(main())
