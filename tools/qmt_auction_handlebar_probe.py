# qmt_auction_handlebar_probe.py - QMT box internal minimal read-only probe (ASCII only).
# Manual one-off research/simulation strategy template for 09:15-09:30 observation ONLY.
# Do NOT add to scheduled tasks, do NOT modify production strategy, no orders, no timer
# callbacks, no threads, no file or network access. Paste probe log lines back for review.
# Probe outputs: PROBE_INIT / PROBE_HANDLEBAR / PROBE_TICK / PROBE_TICK_SAMPLE / PROBE_SUM.

import time

PROBE_CODES = ["600519.SH", "000001.SZ"]
_PROBE_STATE = {
    "b15_25": 0,
    "b25_30": 0,
    "b30p": 0,
    "other": 0,
    "tick_seen": {},
}


def _bj_hm():
    t = time.gmtime(time.time() + 8 * 3600)
    return int(t.tm_hour) * 100 + int(t.tm_min), int(t.tm_sec)


def _bucket_of(hm):
    if 915 <= hm < 925:
        return "b15_25"
    if 925 <= hm < 930:
        return "b25_30"
    if hm >= 930:
        return "b30p"
    return "other"


def _fmt_tick_sample(code, snap):
    if not isinstance(snap, dict):
        return "type=%s" % type(snap).__name__
    parts = []
    for k in ("lastPrice", "open", "volume", "amount"):
        if k in snap:
            parts.append("%s=%s" % (k, snap.get(k)))
    return " ".join(parts) if parts else "fields=%s" % ",".join(sorted(str(x) for x in snap.keys()))


def init(ContextInfo):
    try:
        ContextInfo.set_universe(list(PROBE_CODES))
    except Exception as exc:
        print("PROBE_INIT set_universe_err=%s" % exc)
    try:
        ContextInfo.is_last_bar()
    except Exception:
        pass
    print("PROBE_INIT codes=%s" % ",".join(PROBE_CODES))


def handlebar(ContextInfo):
    hm, sec = _bj_hm()
    bkt = _bucket_of(hm)
    _PROBE_STATE[bkt] = _PROBE_STATE.get(bkt, 0) + 1
    cnt = _PROBE_STATE[bkt]
    if cnt <= 5 or cnt % 100 == 0:
        print("PROBE_HANDLEBAR bucket=%s time=%02d:%02d:%02d n=%d" % (bkt, hm // 100, hm % 100, sec, cnt))
    if bkt not in _PROBE_STATE["tick_seen"]:
        _PROBE_STATE["tick_seen"][bkt] = True
        try:
            ticks = ContextInfo.get_full_tick(list(PROBE_CODES))
            keys = sorted(str(k) for k in ticks.keys()) if isinstance(ticks, dict) else []
            print("PROBE_TICK bucket=%s nkeys=%d keys=%s" % (bkt, len(keys), ",".join(keys)))
            if isinstance(ticks, dict):
                for c in PROBE_CODES:
                    if c in ticks:
                        print("PROBE_TICK_SAMPLE bucket=%s code=%s %s" % (bkt, c, _fmt_tick_sample(c, ticks[c])))
        except Exception as exc:
            print("PROBE_TICK bucket=%s err=%s" % (bkt, exc))
    if bkt == "b30p" and (cnt == 1 or cnt % 100 == 0):
        print("PROBE_SUM b15_25=%d b25_30=%d b30p=%d other=%d" % (
            _PROBE_STATE["b15_25"], _PROBE_STATE["b25_30"],
            _PROBE_STATE["b30p"], _PROBE_STATE["other"]))
