# -*- coding: utf-8 -*-
"""§FLOW-MONEY 资金流中继（flow_proxy + /flow/money 路由）行为锁（2026-11-19）。

为什么单独锁这一层：这是唯一一条"盒子上会主动出网取数"的新腿，而它同时又是一个
**能被我方决策机任意调用的 HTTP 端点**。两类错都会真出钱/真出事：
  ① 参数面失控（secid/fs/fields 能被拼成任意 URL）⇒ 盒子变成通用出网跳板；
  ② 缓存被摘掉 ⇒ 广州那场"每轮几百只票各取一次"的风暴原样搬到盒子，把盒子也一起打封。
所以本文件钉四件事：
  1. secid / fs / fields / klt / lmt / pn / pz 的白名单校验（非法一律 FlowProxyError）；
  2. 上游 body **原样透传**（广州侧复用既有解析器，两边不长第二份形状）；
  3. TTL 缓存命中时不打上游（fetch_upstream 只被调用一次）；
  4. 路由映射：参数非法→400、上游不可用→502、正常→200，且该路由排在 broker 连接闸之前。
"""
import io
import json
import os
import sys
import tempfile
import unittest
import urllib.error
from types import SimpleNamespace
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

import flow_proxy  # noqa: E402
import gateway  # noqa: E402

# 一条真实形状的 fflow 上游 body（节选两行，字段序与生产一致：日期+五档净额）。
_FFLOW_BODY = (
    '{"rc":0,"data":{"code":"000001","market":1,"name":"上证指数","klines":['
    '"2026-11-18,-3411456000.0,6336782336.0,-2925322240.0,-3832389632.0,420933632.0",'
    '"2026-11-19,-11811803136.0,14767779840.0,-2955976704.0,-6693154816.0,-5118648320.0"]}}'
)

# 一条真实形状的 clist 上游 body（板块列表，含成交额 f6 与主力净额 f62）。
_CLIST_BODY = (
    '{"rc":0,"data":{"total":1,"diff":[{"f12":"BK0420","f14":"汽车整车","f3":1.23,'
    '"f6":12345678900.0,"f62":-987654321.0,"f184":-2.34}]}}'
)


class _Handler:
    """最小 request_handler 桩：只提供 .path（_do_flow_money 只读这一个属性）。"""

    def __init__(self, path):
        self.path = path


def _route(query, method="GET", cfg=None):
    """以桩 self 调 Gateway._do_flow_money —— 该函数只读 self.cfg（flow_relay_enabled）。"""
    stub = SimpleNamespace()
    if cfg is not None:
        stub.cfg = cfg
    return gateway.Gateway._do_flow_money(stub, _Handler("/flow/money?" + query))


class TestSecidWhitelist(unittest.TestCase):
    def test_accepts_index_and_sector(self):
        for good in ("1.000001", "0.399001", "1.000300", "90.BK0420", "90.BK1234"):
            self.assertTrue(flow_proxy.valid_secid(good), good)

    def test_rejects_injection_shapes(self):
        # 任何能改写路径/参数的形状都必须被拒（& / ? / 多段点 / 非数字代码）。
        for bad in ("", "000001", "1.000001&x=1", "1.000001/../x", "2.000001",
                    "1.00000", "1.0000011", "90.0420", "90.BK", "90.BK04a2",
                    "1.000001.2", None, 1000001):
            self.assertFalse(flow_proxy.valid_secid(bad), bad)


class TestUrlBuilders(unittest.TestCase):
    def test_fflow_url_keeps_secid_explicit(self):
        # 今日腿（klt=1）走 push2 分时：实测回 240 根、末根=当日累计，指数与板块都可用。
        url = flow_proxy.build_fflow_url("1.000001", 1, 0)
        self.assertIn("secid=1.000001", url)
        self.assertIn("klt=1", url)
        self.assertIn("lmt=0", url)
        self.assertTrue(url.startswith("https://push2.eastmoney.com/api/qt/stock/fflow/kline/get?"))
        # 历史腿（klt=101）走 push2his 日K。
        daily = flow_proxy.build_fflow_url("1.000001", 101, 5)
        self.assertIn("klt=101", daily)
        self.assertIn("lmt=5", daily)
        self.assertTrue(daily.startswith("https://push2his.eastmoney.com/api/qt/stock/fflow/daykline/get?"))

    def test_fflow_rejects_bad_params(self):
        for klt in (0, 2, 60, 102, "1"):
            with self.assertRaises(flow_proxy.FlowProxyError):
                flow_proxy.build_fflow_url("1.000001", klt, 5)
        for lmt in (-1, 2001, "5"):
            with self.assertRaises(flow_proxy.FlowProxyError):
                flow_proxy.build_fflow_url("1.000001", 101, lmt)
        with self.assertRaises(flow_proxy.FlowProxyError):
            flow_proxy.build_fflow_url("0.000001;rm -rf", 101, 5)

    def test_clist_url_only_allowed_fields(self):
        url = flow_proxy.build_clist_url("m:90+t:2", "f12,f14,f6,f62", 1, 500)
        self.assertIn("fs=m:90+t:2", url)
        self.assertIn("fields=f12,f14,f6,f62", url)
        # 参数面必须与生产腿逐字同形：多一个 fltt=2 就会让 f3/f184 的量纲整体错 100 倍。
        for forbidden in ("fltt=", "invt=", "po=", "fid=", "np="):
            self.assertNotIn(forbidden, url)
        with self.assertRaises(flow_proxy.FlowProxyError):
            flow_proxy.build_clist_url("m:90+t:2", "f12,f999", 1, 500)
        with self.assertRaises(flow_proxy.FlowProxyError):
            flow_proxy.build_clist_url("m:0+t:6", "f12", 1, 500)   # 个股市场不在此通道
        with self.assertRaises(flow_proxy.FlowProxyError):
            flow_proxy.build_clist_url("m:90+t:2", "", 1, 500)
        for pn, pz in ((0, 500), (21, 500), (1, 0), (1, 501)):
            with self.assertRaises(flow_proxy.FlowProxyError):
                flow_proxy.build_clist_url("m:90+t:2", "f12", pn, pz)


class TestRelayAndCache(unittest.TestCase):
    def setUp(self):
        flow_proxy.clear_cache()

    def test_body_passed_through_verbatim(self):
        with mock.patch.object(flow_proxy, "fetch_upstream", return_value=(200, _FFLOW_BODY)) as up:
            out = flow_proxy.relay_fflow("1.000001", 1, 0)
        self.assertTrue(out["ok"])
        self.assertEqual(out["upstream_body"], _FFLOW_BODY)   # 逐字节透传，不做任何再加工
        self.assertEqual(out["src"], "eastmoney_fflow")
        self.assertEqual(out["cache"], "miss")
        self.assertEqual(up.call_count, 1)
        # 广州侧靠既有解析器吃这份 body，形状必须仍是它认识的那个。
        self.assertIn("klines", flow_proxy.parse_body(out)["data"])

    def test_cache_prevents_upstream_storm(self):
        # 这条就是"别再打封一次"的结构性护栏：同一组参数第二次必须命中缓存。
        with mock.patch.object(flow_proxy, "fetch_upstream", return_value=(200, _FFLOW_BODY)) as up:
            first = flow_proxy.relay_fflow("1.000001", 101, 5)
            second = flow_proxy.relay_fflow("1.000001", 101, 5)
            other = flow_proxy.relay_fflow("1.000300", 101, 5)   # 不同 secid 不共享缓存
        self.assertEqual(first["cache"], "miss")
        self.assertEqual(second["cache"], "hit")
        self.assertEqual(other["cache"], "miss")
        self.assertEqual(up.call_count, 2)

    def test_upstream_failure_is_not_ok(self):
        with mock.patch.object(flow_proxy, "fetch_upstream", return_value=(502, "")):
            out = flow_proxy.relay_fflow("1.000001", 1, 0)
        self.assertFalse(out["ok"])
        self.assertEqual(out["upstream_status"], 502)

    def test_intraday_falls_back_to_daily(self):
        # 盒子上 push2his 是间歇性断连 ⇒ 今日腿必须"分时失败→日K兜底"，两条都试才算失败。
        # 这里按调用顺序给：第一次 502（分时），第二次 200（日K）。
        seq = [(502, ""), (200, _FFLOW_BODY)]
        with mock.patch.object(flow_proxy, "fetch_upstream", side_effect=seq) as up:
            out = flow_proxy.relay_fflow("1.000001", 1, 0)
        self.assertTrue(out["ok"])
        self.assertEqual(out["src"], "eastmoney_fflow_daily_fallback")
        self.assertEqual(up.call_count, 2)
        # 兜底那一刻打的必须是 push2his 日K，而不是把分时再打一遍。
        self.assertIn("push2his.eastmoney.com", up.call_args_list[1][0][0])

    def test_both_fflow_upstreams_fail(self):
        with mock.patch.object(flow_proxy, "fetch_upstream", return_value=(502, "")):
            out = flow_proxy.relay_fflow("1.000001", 1, 0)
        self.assertFalse(out["ok"])
        # 两条都试过（分时 + 日K），失败原因要能看出各自状态码。
        self.assertIn("intraday=502", out.get("err", ""))

    def test_daily_null_data_is_not_ok(self):
        # 200 但 data:null ⇒ 没数据，不许当成功（否则广州会拿到一份解析不了的空 body）。
        with mock.patch.object(flow_proxy, "fetch_upstream", return_value=(200, '{"rc":0,"data":null}')):
            out = flow_proxy.relay_fflow("1.000001", 1, 0)
        self.assertFalse(out["ok"])

    def test_clist_relay_shape(self):
        with mock.patch.object(flow_proxy, "fetch_upstream", return_value=(200, _CLIST_BODY)):
            out = flow_proxy.relay_clist("m:90+t:2", "f12,f14,f6,f62", 1, 500)
        self.assertTrue(out["ok"])
        diff = flow_proxy.parse_body(out)["data"]["diff"]
        self.assertEqual(diff[0]["f6"], 12345678900.0)
        self.assertEqual(diff[0]["f62"], -987654321.0)

    def test_clist_retry_after_sink_is_keyword(self):
        # 中文：ra_sink 必须按关键字传给 fetch_upstream；位置传参会被当成 timeout(dict)，
        # 2026-12-11 起 sector_map 因此 502 停更八天（clist 专用，fflow 写法本来就是关键字）。
        with mock.patch.object(flow_proxy, "fetch_upstream", return_value=(200, _CLIST_BODY)) as up:
            flow_proxy.relay_clist("m:90+t:2", "f12,f14", 1, 100)
        self.assertEqual(len(up.call_args.args), 1)
        self.assertIn("ra_sink", up.call_args.kwargs)


class TestSectorConstituentWhitelist(unittest.TestCase):
    """§FLOW-SECTOR-JOIN（owner 2026-11-20 裁决 A）：白名单唯一新增面 `b:BKxxxx`。

    为什么这组锁不能省：这条中继是盒子上**唯一一条主动出网**的腿，fs 一旦从"两档板块列表"
    放宽成"任意字符串"，盒子立刻变成通用出网跳板（`fs=b:` 后面能接任何上游认识的选择器）。
    所以只放行 `b:BK` + 2~6 位数字，其余一律 400；字段面仍只认生产腿那九个。
    """

    def setUp(self):
        flow_proxy.clear_cache()

    def test_sector_constituents_are_allowed(self):
        for fs in ("b:BK0420", "b:BK0477", "b:BK10", "b:BK123456"):
            url = flow_proxy.build_clist_url(fs, "f12,f14", 1, 100)
            self.assertIn("fs=" + fs, url)
            self.assertIn("fields=f12,f14", url)
            # 参数面与生产腿逐字同形：多一个 np/fltt 就会把 diff 形状换掉。
            for forbidden in ("fltt=", "invt=", "po=", "fid=", "np="):
                self.assertNotIn(forbidden, url)

    def test_relay_through_the_member_selector(self):
        body = '{"rc":0,"data":{"total":1,"diff":[{"f12":"600519","f14":"贵州茅台"}]}}'
        with mock.patch.object(flow_proxy, "fetch_upstream", return_value=(200, body)):
            out = flow_proxy.relay_clist("b:BK0477", "f12,f14", 1, 100)
        self.assertTrue(out["ok"])
        self.assertEqual(flow_proxy.parse_body(out)["data"]["diff"][0]["f12"], "600519")

    def test_everything_else_is_still_rejected(self):
        # 负锁：个股市场 / 任意 b: 选择器 / 注入形态 / 空 BK 码，全部 400。
        for fs in ("m:0+t:6", "m:1+t:2", "b:BK", "b:BKX1", "b:BK0420;rm -rf",
                   "b:BK1234567", "b:90+t:2", "b:BK-0420", "BK0420", "b:bk0420"):
            with self.assertRaises(flow_proxy.FlowProxyError, msg=repr(fs)):
                flow_proxy.build_clist_url(fs, "f12,f14", 1, 100)
            status, payload = _route("kind=clist&fs=%s&fields=f12,f14" % fs)
            self.assertEqual(status, 400, fs)
            self.assertFalse(payload["ok"], fs)

    def test_member_query_rejects_unknown_fields(self):
        # 成分查询的字段面仍只认生产腿那一组（未知字段一律拒，绝不静默丢弃后照打）。
        with self.assertRaises(flow_proxy.FlowProxyError):
            flow_proxy.build_clist_url("b:BK0420", "f12,f999", 1, 100)
        with self.assertRaises(flow_proxy.FlowProxyError):
            flow_proxy.build_clist_url("b:BK0420", "", 1, 100)


class TestRouteMapping(unittest.TestCase):
    def setUp(self):
        flow_proxy.clear_cache()

    def test_ok_200(self):
        with mock.patch.object(flow_proxy, "fetch_upstream", return_value=(200, _FFLOW_BODY)):
            status, payload = _route("kind=fflow&secid=1.000001&klt=1&lmt=0")
        self.assertEqual(status, 200)
        self.assertTrue(payload["ok"])

    def test_flow_relay_enabled_default_true(self):
        self.assertIs(gateway.DEFAULT_CONFIG.get("flow_relay_enabled"), True)
        with mock.patch.object(flow_proxy, "fetch_upstream", return_value=(200, _FFLOW_BODY)) as up:
            status, payload = _route("kind=fflow&secid=1.000001&klt=1&lmt=0", cfg={})
        self.assertEqual(status, 200)
        self.assertTrue(payload["ok"])
        self.assertEqual(up.call_count, 1)

    def test_load_config_flow_relay_disabled_explicit(self):
        with tempfile.NamedTemporaryFile("w", suffix=".json", delete=False, encoding="utf-8") as f:
            json.dump({"flow_relay_enabled": False}, f)
            path = f.name
        try:
            cfg = gateway.load_config(path)
        finally:
            os.unlink(path)
        self.assertIs(cfg.get("flow_relay_enabled"), False)

    def test_flow_relay_disabled_403_without_calling_proxy(self):
        for q in ("kind=fflow&secid=1.000001&klt=1&lmt=0",
                  "kind=clist&fs=m:90+t:2&fields=f12,f14&pn=1&pz=100"):
            with mock.patch.object(flow_proxy, "relay_fflow") as relay_f, \
                    mock.patch.object(flow_proxy, "relay_clist") as relay_c, \
                    mock.patch.object(flow_proxy, "fetch_upstream") as up:
                status, payload = _route(q, cfg={"flow_relay_enabled": False})
            self.assertEqual(status, 403, q)
            self.assertFalse(payload["ok"], q)
            self.assertEqual(payload.get("err"), "flow_relay_disabled", q)
            relay_f.assert_not_called()
            relay_c.assert_not_called()
            up.assert_not_called()

    def test_route_flow_relay_disabled_via_handle(self):
        class _GatewayStub:
            _do_flow_money = gateway.Gateway._do_flow_money
            cfg = {"flow_relay_enabled": False}

        with mock.patch.object(flow_proxy, "relay_fflow") as relay_f, \
                mock.patch.object(flow_proxy, "fetch_upstream") as up:
            status, payload = gateway.Gateway.handle(
                _GatewayStub(), "GET", "/flow/money", None,
                _Handler("/flow/money?kind=fflow&secid=1.000001&klt=1&lmt=0"))
        self.assertEqual(status, 403)
        self.assertFalse(payload["ok"])
        relay_f.assert_not_called()
        up.assert_not_called()

    def test_bad_params_400(self):
        for query in ("kind=fflow&secid=000001",           # secid 缺市场前缀
                      "kind=fflow&secid=1.000001&klt=7",
                      "kind=fflow&secid=1.000001&klt=abc",
                      "kind=clist&fs=m:0+t:6&fields=f12",
                      "kind=clist&fs=m:90+t:2&fields=f999",
                      "kind=whatever"):
            status, payload = _route(query)
            self.assertEqual(status, 400, query)
            self.assertFalse(payload["ok"], query)

    def test_upstream_down_502(self):
        with mock.patch.object(flow_proxy, "fetch_upstream", return_value=(503, "")):
            status, payload = _route("kind=fflow&secid=1.000001&klt=1&lmt=0")
        self.assertEqual(status, 502)
        self.assertFalse(payload["ok"])

    def test_route_registered_before_broker_gate(self):
        # 结构锁：/flow/money 必须排在 active_broker.is_connected() 闸之前——
        # 盘前取历史、盘后取当日汇总都发生在 broker 未连时段，排在闸后等于整天读不到。
        # 桩必须是**类**而不是 SimpleNamespace：handle 里是 self._do_flow_money(...) 调用，
        # 挂在命名空间上的裸函数不会被绑定，request_handler 会错位成 self（首版就是这样假红的）。
        class _GatewayStub:
            _do_flow_money = gateway.Gateway._do_flow_money

        with mock.patch.object(flow_proxy, "fetch_upstream", return_value=(200, _FFLOW_BODY)):
            status, _ = gateway.Gateway.handle(
                _GatewayStub(), "GET", "/flow/money", None,
                _Handler("/flow/money?kind=fflow&secid=1.000001&klt=1&lmt=0"))
        self.assertEqual(status, 200)


class _FakeResp:
    """urlopen 响应桩：上下文管理器 + status/read（只给 fetch_upstream 用到的两件事）。"""

    def __init__(self, status, body):
        self.status = status
        self._body = body

    def read(self):
        return self._body

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc, tb):
        return False


def _http_error(code, body):
    """构造真 HTTPError（带可读 body）——fetch_upstream 要能原样回状态码与 body。"""
    return urllib.error.HTTPError(
        "https://upstream.test/x", code, "err", {}, io.BytesIO(body.encode("utf-8")))


class TestUpstreamRetry(unittest.TestCase):
    """§FLOW-MONEY-RETRY（2026-12-09）：连接级瞬断有界重试。

    现场形态（盒上实测）：同一端点连续 5 次里 0~4 次成功，失败一律是
    `RemoteDisconnected: Remote end closed connection without response`
    （连接级，没有 HTTP 状态码）。没有重试时它直穿成 502，下游当天弃权。
    四条判据：连接级失败要重试且能成功 / 重试耗尽如实抛 / HTTP 状态码不重试 / 预算封顶。
    """

    URL = "https://upstream.test/x"

    def test_connection_reset_retried_then_success(self):
        import http.client as http_client  # noqa: PLC0415 — 与生产同一异常类型
        seq = [http_client.RemoteDisconnected("closed"), _FakeResp(200, b'{"rc":0,"data":{}}')]
        with mock.patch.object(flow_proxy.urllib.request, "urlopen", side_effect=seq) as up, \
                mock.patch.object(flow_proxy, "RETRY_SLEEPS", (0.0, 0.0)):
            status, body = flow_proxy.fetch_upstream(self.URL)
        self.assertEqual(status, 200)
        self.assertEqual(body, '{"rc":0,"data":{}}')
        self.assertEqual(up.call_count, 2)          # 一次失败 + 一次成功，多一次都不该有

    def test_retry_exhausted_raises_original_exception(self):
        import http.client as http_client  # noqa: PLC0415
        with mock.patch.object(flow_proxy.urllib.request, "urlopen",
                               side_effect=http_client.RemoteDisconnected("closed")) as up, \
                mock.patch.object(flow_proxy, "RETRY_SLEEPS", (0.0, 0.0)):
            with self.assertRaises(http_client.RemoteDisconnected):
                flow_proxy.fetch_upstream(self.URL)
        self.assertEqual(up.call_count, flow_proxy.RETRY_ATTEMPTS)

    def test_http_status_is_not_retried(self):
        # 403/404/500 是上游明确答复（被封 / 参数错），重试只会放大压力。
        with mock.patch.object(flow_proxy.urllib.request, "urlopen",
                               side_effect=_http_error(403, '{"rc":403}')) as up:
            status, body = flow_proxy.fetch_upstream(self.URL)
        self.assertEqual(status, 403)
        self.assertEqual(body, '{"rc":403}')
        self.assertEqual(up.call_count, 1)

    def test_retry_budget_caps_total_attempts(self):
        # 预算 0 ⇒ 首次连接级失败后不再重试（防止网关自己把 12s 的 Go 客户端拖超时）。
        import http.client as http_client  # noqa: PLC0415
        with mock.patch.object(flow_proxy.urllib.request, "urlopen",
                               side_effect=http_client.RemoteDisconnected("closed")) as up, \
                mock.patch.object(flow_proxy, "RETRY_BUDGET_SEC", 0.0):
            with self.assertRaises(http_client.RemoteDisconnected):
                flow_proxy.fetch_upstream(self.URL)
        self.assertEqual(up.call_count, 1)

    def test_retry_sleeps_between_attempts(self):
        # 结构性判据：必须留间隔重试（"立即重试"对 clist m:90+t:2 实测 0/4），
        # 且次数 = attempts-1（最后一次失败后不再空等）。
        import http.client as http_client  # noqa: PLC0415
        with mock.patch.object(flow_proxy.urllib.request, "urlopen",
                               side_effect=http_client.RemoteDisconnected("closed")), \
                mock.patch.object(flow_proxy, "RETRY_BUDGET_SEC", 60.0), \
                mock.patch.object(flow_proxy.time, "sleep") as sl:
            with self.assertRaises(http_client.RemoteDisconnected):
                flow_proxy.fetch_upstream(self.URL)
        self.assertEqual(sl.call_count, flow_proxy.RETRY_ATTEMPTS - 1)
        self.assertTrue(all(c[0][0] > 0 for c in sl.call_args_list))

    def test_env_overrides_are_sanitised(self):
        # 环境变量非法/越界一律回落出厂档：网关起不来比慢更糟。
        with mock.patch.dict(os.environ, {"FLOW_PROXY_RETRY_ATTEMPTS": "abc",
                                          "FLOW_PROXY_RETRY_SLEEP_MS": "x,y",
                                          "FLOW_PROXY_RETRY_BUDGET_SEC": "-1"}):
            self.assertEqual(flow_proxy._env_num("FLOW_PROXY_RETRY_ATTEMPTS", 3, 1, 6), 3)
            self.assertEqual(flow_proxy._env_sleeps("FLOW_PROXY_RETRY_SLEEP_MS", (1500, 3000)),
                             (1.5, 3.0))
            self.assertEqual(flow_proxy._env_num("FLOW_PROXY_RETRY_BUDGET_SEC", 5.0, 0.0, 60.0), 5.0)
        with mock.patch.dict(os.environ, {"FLOW_PROXY_RETRY_SLEEP_MS": "500, 2500"}):
            self.assertEqual(flow_proxy._env_sleeps("FLOW_PROXY_RETRY_SLEEP_MS", (1500, 3000)),
                             (0.5, 2.5))


class TestUpstreamQuotaPassthrough(unittest.TestCase):
    """§ADAPTIVE-THROTTLE（方案 §5.4 下一批落地，2026-12-12）：429/503 限流头透传。

    四条判据（每条都对应一处现场风险）：
      1. Retry-After 两种形态（delta-seconds / HTTP-date）折成非负毫秒，非法/过去/负数一律 0；
      2. 429/503 打**独立日志行** FLOW_PROXY_UPSTREAM_429（不拼进 FLOW_PROXY_FAIL）；
      3. **不重试**——HTTP 状态码是上游明确答复，重试只会放大压力；
      4. retry_after_ms 透传进 payload 给云端调用方，但**不记状态**（两次调用互不串味）。
    """

    URL = "https://upstream.test/x"

    def setUp(self):
        flow_proxy.clear_cache()

    def test_parse_retry_after_ms_two_forms_and_nonnegative(self):
        p = flow_proxy.parse_retry_after_ms
        self.assertEqual(p("30"), 30000)
        self.assertEqual(p("0.5"), 500)
        self.assertEqual(p("-1"), 0)          # 负数在 time.After 里等于立即重拨
        self.assertEqual(p("junk"), 0)
        self.assertEqual(p(""), 0)
        self.assertEqual(p(None), 0)
        import email.utils
        import datetime
        # HTTP-date 只有秒精度，format/parse 之间有亚秒漂移：给 ±1s 容差。
        future = datetime.datetime.now(datetime.timezone.utc) + datetime.timedelta(seconds=45)
        got = p(email.utils.format_datetime(future))
        self.assertTrue(44000 <= got <= 45000, got)
        past = datetime.datetime.now(datetime.timezone.utc) - datetime.timedelta(seconds=30)
        self.assertEqual(p(email.utils.format_datetime(past)), 0)

    def _quota_error(self, code, retry_after=None):
        headers = {"Retry-After": retry_after} if retry_after is not None else {}
        exc = urllib.error.HTTPError(self.URL, code, "err", headers, io.BytesIO(b"slow down"))
        return exc

    def test_429_logs_independent_anchor_and_passthrough(self):
        with mock.patch.object(flow_proxy.urllib.request, "urlopen",
                               side_effect=self._quota_error(429, "30")) as up, \
                mock.patch.object(flow_proxy.log, "warning") as warn:
            sink = {}
            status, body = flow_proxy.fetch_upstream(self.URL, ra_sink=sink)
        self.assertEqual(status, 429)
        self.assertEqual(body, "slow down")
        self.assertEqual(sink["retry_after_ms"], 30000)
        self.assertEqual(up.call_count, 1)          # HTTP 状态码不重试
        # 独立锚点行：status 与 retry_after_ms 两栏都在，且不混入 FLOW_PROXY_FAIL。
        anchor = [c for c in warn.call_args_list
                  if len(c[0]) >= 2 and str(c[0][0]).startswith("FLOW_PROXY_UPSTREAM_429 ")]
        self.assertEqual(len(anchor), 1)
        self.assertIn("status=429", anchor[0][0][0] % anchor[0][0][1:])
        self.assertIn("retry_after_ms=30000", anchor[0][0][0] % anchor[0][0][1:])

    def test_503_also_passthrough_but_no_header_yields_zero(self):
        for code in (429, 503):
            with self.subTest(code=code), \
                    mock.patch.object(flow_proxy.urllib.request, "urlopen",
                                      side_effect=self._quota_error(code)), \
                    mock.patch.object(flow_proxy.log, "warning"):
                sink = {}
                status, _ = flow_proxy.fetch_upstream(self.URL, ra_sink=sink)
                self.assertEqual(status, code)
                self.assertEqual(sink["retry_after_ms"], 0)

    def test_non_quota_http_status_has_no_anchor_no_sink(self):
        # 403 是"被封"不是"限流"：不打 429 锚点行、不写 sink（处置方向不同）。
        with mock.patch.object(flow_proxy.urllib.request, "urlopen",
                               side_effect=self._quota_error(403, "30")), \
                mock.patch.object(flow_proxy.log, "warning") as warn:
            sink = {}
            status, _ = flow_proxy.fetch_upstream(self.URL, ra_sink=sink)
        self.assertEqual(status, 403)
        self.assertNotIn("retry_after_ms", sink)
        for c in warn.call_args_list:
            self.assertFalse(str(c[0][0] if c[0] else "").startswith("FLOW_PROXY_UPSTREAM_429"))

    def test_payload_carries_retry_after_ms_without_state(self):
        # 透传进 payload；且两次独立调用互不串味（不记状态）。
        def quota(code, ra):
            return urllib.error.HTTPError(self.URL, code, "err", {"Retry-After": ra},
                                          io.BytesIO(b"slow"))
        with mock.patch.object(flow_proxy.urllib.request, "urlopen",
                               side_effect=[quota(429, "30"), quota(429, "5")]), \
                mock.patch.object(flow_proxy.log, "warning"):
            first = flow_proxy.relay_fflow("1.000001", 101, 5)
            second = flow_proxy.relay_fflow("0.399001", 101, 5)
        self.assertEqual(first["upstream_status"], 429)
        self.assertEqual(first["retry_after_ms"], 30000)
        self.assertEqual(second["retry_after_ms"], 5000)   # 第二次没被第一次的 30s 串味

    def test_success_payload_has_no_retry_after_key(self):
        # 200 成功不许加 retry_after_ms=0——0 会被调用方误读成"限流 0ms"。
        with mock.patch.object(flow_proxy, "fetch_upstream", return_value=(200, _FFLOW_BODY)):
            out = flow_proxy.relay_fflow("1.000001", 1, 0)
        self.assertTrue(out["ok"])
        self.assertNotIn("retry_after_ms", out)


class TestClistFallback(unittest.TestCase):
    """§CLIST-FALLBACK（2026-12-30）：push2 clist 连接级断连时的替代上游。

    现场：盒子到 push2 `clist/get` 持续 RemoteDisconnected，而 datacenter-web 的
    `RPT_BOARD_CONSTITUENT` 与 push2 `ulist.np/get` 均可达。本组锁住：
      1. 仅在连接级异常时落回，合成既有 clist 形状（data.total + data.diff 索引 map）；
      2. 板块列表/成分/字段量纲（f3/f184 为基点，不除 100）完整；
      3. 主路失败后短时冷却，避免几百个板块请求逐个白等重试预算；
      4. 替代上游失败/声明总数不齐仍如实失败，绝不交残表。
    """

    def setUp(self):
        flow_proxy.clear_cache()

    @staticmethod
    def _dc_body(rows, pages=1, count=None):
        return json.dumps({"success": True, "code": 0, "result": {
            "pages": pages,
            "count": len(rows) if count is None else count,
            "data": rows,
        }}, ensure_ascii=False)

    @staticmethod
    def _ulist_body(rows):
        return json.dumps({"rc": 0, "data": {"total": len(rows), "diff": rows}},
                          ensure_ascii=False)

    def _fake_upstream(self, dc_rows_by_tier, quotes):
        """按 URL 分派的假上游：clist 永远连接级断连，datacenter/ulist 回合成表。"""
        import http.client as http_client
        import urllib.parse as urlparse
        calls = []

        # 假上游按 URL 分派：clist 模拟连接级断连，datacenter/ulist 回合成表并记录调用。
        def fake(url, timeout=8.0, ra_sink=None):
            calls.append(url)
            if "clist/get" in url:
                raise http_client.RemoteDisconnected("closed")
            parsed = urlparse.urlsplit(url)
            query = urlparse.parse_qs(parsed.query)
            if "datacenter-web.eastmoney.com" in parsed.netloc:
                filt = (query.get("filter") or [""])[0]
                if "BOARD_TYPE_NEW" in filt:
                    tier = "2" if '"2"' in filt else "3"
                    return 200, self._dc_body(dc_rows_by_tier.get(tier, []))
                import re as _re
                match = _re.search(r'BOARD_CODE_BK="(BK\d+)"', filt)
                bk = match.group(1) if match else ""
                rows = []
                for tier_rows in dc_rows_by_tier.values():
                    for row in tier_rows:
                        if row.get("BOARD_CODE_BK") == bk:
                            rows.append({
                                "SECURITY_CODE": row.get("SECURITY_CODE"),
                                "SECUCODE": row.get("SECUCODE"),
                            })
                return 200, self._dc_body(rows)
            if "ulist.np/get" in parsed.path:
                secids = (query.get("secids") or [""])[0].split(",")
                fields = (query.get("fields") or [""])[0].split(",")
                rows = []
                for secid in secids:
                    code = secid.split(".", 1)[1]
                    data = quotes.get(code) or {"f12": code, "f14": "未知"}
                    rows.append({name: data[name] for name in fields if name in data})
                return 200, self._ulist_body(rows)
            raise AssertionError("unexpected fallback url: " + url)

        return fake, calls

    def _board_rows(self):
        return {
            "2": [
                {"BOARD_CODE_BK": "BK0420", "BOARD_NAME": "航空机场",
                 "SECURITY_CODE": "601111", "SECUCODE": "601111.SH"},
                {"BOARD_CODE_BK": "BK0420", "BOARD_NAME": "航空机场",
                 "SECURITY_CODE": "601111", "SECUCODE": "601111.SH"},
                {"BOARD_CODE_BK": "BK0421", "BOARD_NAME": "铁路公路",
                 "SECURITY_CODE": "601006", "SECUCODE": "601006.SH"},
            ],
            "3": [
                {"BOARD_CODE_BK": "BK0425", "BOARD_NAME": "白酒概念",
                 "SECURITY_CODE": "000001", "SECUCODE": "000001.SZ"},
            ],
        }

    def _quotes(self):
        return {
            "BK0420": {"f12": "BK0420", "f14": "航空机场", "f3": -212,
                       "f6": 4011402514.0, "f20": 532961392000, "f62": -276516560.0,
                       "f184": -689, "f104": 1, "f105": 13},
            "BK0421": {"f12": "BK0421", "f14": "铁路公路", "f3": -19,
                       "f6": 3426260879.0, "f20": 832236544000, "f62": -66011680.0,
                       "f184": -193, "f104": 11, "f105": 22},
            "601111": {"f12": "601111", "f14": "中国国航", "f3": 85, "f62": 123.0},
            "601006": {"f12": "601006", "f14": "大秦铁路", "f3": -12, "f62": -45.0},
            "000001": {"f12": "000001", "f14": "平安银行", "f3": 10, "f62": 5.0},
        }

    def test_board_list_fallback_shape_fields_and_raw_units(self):
        fake, calls = self._fake_upstream(self._board_rows(), self._quotes())
        fields = "f12,f14,f3,f6,f20,f62,f184,f104,f105"
        with mock.patch.object(flow_proxy, "fetch_upstream", side_effect=fake):
            out = flow_proxy.relay_clist("m:90+t:2", fields, 1, 10)
        self.assertTrue(out["ok"])
        self.assertEqual(out["upstream_status"], 200)
        self.assertEqual(out["src"], "eastmoney_clist_fallback")
        self.assertEqual(out["cache"], "miss")
        body = flow_proxy.parse_body(out)
        data = body["data"]
        self.assertEqual(data["total"], 2)          # 重复成分行去重后 = 板块数
        self.assertIsInstance(data["diff"], dict)   # Go parseSectorList 只认 map 形态
        first = data["diff"]["0"]
        self.assertEqual(first["f12"], "BK0420")
        self.assertEqual(first["f14"], "航空机场")
        self.assertEqual(first["f3"], -212)         # 原始基点，绝不 ÷100 或 ×100
        self.assertEqual(first["f184"], -689)
        self.assertEqual(first["f6"], 4011402514.0)
        self.assertEqual(first["f20"], 532961392000)
        self.assertEqual(first["f62"], -276516560.0)
        self.assertEqual(data["diff"]["1"]["f12"], "BK0421")
        # 主路失败后第二轮走外层 TTL 缓存，且冷却窗内不再撞 push2。
        with mock.patch.object(flow_proxy, "fetch_upstream", side_effect=fake):
            again = flow_proxy.relay_clist("m:90+t:2", fields, 1, 10)
        self.assertEqual(again["cache"], "hit")
        self.assertEqual(sum(1 for u in calls if "clist/get" in u), 1)

    def test_board_list_paging_and_cooldown_skip_primary(self):
        fake, calls = self._fake_upstream(self._board_rows(), self._quotes())
        with mock.patch.object(flow_proxy, "fetch_upstream", side_effect=fake):
            first = flow_proxy.relay_clist("m:90+t:2", "f12,f14", 1, 1)
            second = flow_proxy.relay_clist("m:90+t:2", "f12,f14", 2, 1)
        self.assertTrue(first["ok"] and second["ok"])
        self.assertEqual(flow_proxy.parse_body(first)["data"]["total"], 2)
        self.assertEqual(flow_proxy.parse_body(first)["data"]["diff"]["0"]["f12"], "BK0420")
        self.assertEqual(flow_proxy.parse_body(second)["data"]["diff"]["0"]["f12"], "BK0421")
        # 只需 f12/f14 时不应调用 ulist 取行情。
        self.assertFalse(any("ulist.np/get" in u for u in calls))
        # 冷却窗内只撞过一次 push2 clist（第二个分页直接走替代上游）。
        self.assertEqual(sum(1 for u in calls if "clist/get" in u), 1)

    def test_member_list_fallback_with_names_and_dedup(self):
        fake, calls = self._fake_upstream(self._board_rows(), self._quotes())
        with mock.patch.object(flow_proxy, "fetch_upstream", side_effect=fake):
            out = flow_proxy.relay_clist("b:BK0420", "f12,f14", 1, 100)
        self.assertTrue(out["ok"])
        body = flow_proxy.parse_body(out)
        self.assertEqual(body["data"]["total"], 1)   # BK0420 只有 601111 一只成分
        self.assertIsInstance(body["data"]["diff"], dict)
        row = body["data"]["diff"]["0"]
        self.assertEqual(row["f12"], "601111")
        self.assertEqual(row["f14"], "中国国航")
        # 成分查询按板块直查成分表（不是把整张全市场成分表拖下来过滤）。
        dc_calls = [u for u in calls if "datacenter-web" in u]
        self.assertEqual(len(dc_calls), 1)
        self.assertIn("BOARD_CODE_BK", dc_calls[0])
        self.assertIn("BK0420", dc_calls[0])

    def test_member_list_fallback_numeric_fields(self):
        fake, _ = self._fake_upstream(self._board_rows(), self._quotes())
        with mock.patch.object(flow_proxy, "fetch_upstream", side_effect=fake):
            out = flow_proxy.relay_clist("b:BK0421", "f12,f3,f62", 1, 100)
        self.assertTrue(out["ok"])
        row = flow_proxy.parse_body(out)["data"]["diff"]["0"]
        self.assertEqual(row["f12"], "601006")
        self.assertEqual(row["f3"], -12)
        self.assertEqual(row["f62"], -45.0)
        self.assertNotIn("f14", row)

    def test_fetch_clist_now_fallback_does_not_touch_main_cache(self):
        fake, calls = self._fake_upstream(self._board_rows(), self._quotes())
        with mock.patch.object(flow_proxy, "fetch_upstream", side_effect=fake):
            out = flow_proxy.fetch_clist_now("m:90+t:2", "f12,f14", 1, 100)
        self.assertTrue(out["ok"])
        self.assertEqual(out["src"], "eastmoney_clist_fallback")
        self.assertEqual(flow_proxy.parse_body(out)["data"]["total"], 2)
        self.assertEqual(flow_proxy._cache, {})
        self.assertEqual(sum(1 for u in calls if "clist/get" in u), 1)

    def test_fallback_incomplete_table_fails_closed(self):
        import http.client as http_client
        calls = []

        def fake(url, timeout=8.0, ra_sink=None):
            calls.append(url)
            if "clist/get" in url:
                raise http_client.RemoteDisconnected("closed")
            # 声明 count=3 却只回 2 行：必须判失败，绝不合成残表。
            return 200, self._dc_body(
                self._board_rows()["2"][:2], count=3)

        with mock.patch.object(flow_proxy, "fetch_upstream", side_effect=fake):
            out = flow_proxy.relay_clist("m:90+t:2", "f12,f14", 1, 100)
        self.assertFalse(out["ok"])
        self.assertEqual(out["upstream_status"], 502)
        self.assertEqual(out["src"], "eastmoney_clist_fallback_failed")
        self.assertIn("fallback_dc_incomplete", out.get("err", ""))

    def test_fallback_upstream_error_is_502_not_fake_success(self):
        import http.client as http_client

        def fake(url, timeout=8.0, ra_sink=None):
            if "clist/get" in url:
                raise http_client.RemoteDisconnected("closed")
            raise urllib.error.URLError("datacenter down")

        with mock.patch.object(flow_proxy, "fetch_upstream", side_effect=fake):
            out = flow_proxy.relay_clist("b:BK0420", "f12,f14", 1, 100)
        self.assertFalse(out["ok"])
        self.assertEqual(out["upstream_status"], 502)

    def test_primary_429_does_not_fall_back(self):
        with mock.patch.object(flow_proxy, "fetch_upstream",
                              return_value=(429, '{"rc":429}')) as up:
            out = flow_proxy.relay_clist("m:90+t:2", "f12,f14", 1, 100)
        self.assertFalse(out["ok"])
        self.assertEqual(out["upstream_status"], 429)
        self.assertEqual(out["src"], "eastmoney_clist")
        self.assertEqual(up.call_count, 1)

    def test_primary_503_does_not_fall_back(self):
        with mock.patch.object(flow_proxy, "fetch_upstream",
                              return_value=(503, '{"rc":503}')) as up:
            out = flow_proxy.relay_clist("m:90+t:2", "f12,f14", 1, 100)
        self.assertFalse(out["ok"])
        self.assertEqual(out["upstream_status"], 503)
        self.assertEqual(out["src"], "eastmoney_clist")
        self.assertEqual(up.call_count, 1)

    def test_primary_502_falls_back(self):
        fake, _ = self._fake_upstream(self._board_rows(), self._quotes())
        calls = []

        def fake_502(url, timeout=8.0, ra_sink=None):
            if "clist/get" in url:
                calls.append(url)
                return 502, "Bad Gateway"
            return fake(url, timeout=timeout, ra_sink=ra_sink)

        with mock.patch.object(flow_proxy, "fetch_upstream", side_effect=fake_502):
            out = flow_proxy.relay_clist("m:90+t:2", "f12,f14", 1, 100)
        self.assertTrue(out["ok"])
        self.assertEqual(out["src"], "eastmoney_clist_fallback")
        self.assertEqual(out["primary_status"], 502)
        self.assertEqual(len(calls), 1)
        self.assertEqual(flow_proxy.parse_body(out)["data"]["total"], 2)


if __name__ == "__main__":
    unittest.main()
