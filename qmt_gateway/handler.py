#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""qmt_gateway.handler — 回报处理（AUTO_TRADING_PLAN M2）。

从真实通道（xtquant on_stock_order / on_stock_trade / on_disconnected）或 mock 通道收取事件，
写本地 SQLite（store）→ 经 outbox 队列由后台专职线程推给首尔 POST /api/qmt/report
（Bearer 鉴权，超时+有限重试；失败滞留 outbox 无限重试，不丢事件）。

§G9 改造：回报推送不再跑在 xtquant 回调线程里（此前最长阻塞 ~37s 且失败即丢），
回调只入队，发送由独立线程按序完成。
§G5 改造：on_positions 空快照守卫——未连接/数据未同步时的空持仓不再触发对账清空，
连续 ≥2 次空快照且本地确有持仓时才接受"全平"语义。
§TZ（2026-09-22）：本模块产出的全部时间串改走 store._now_cn()（显式北京时区），
不再裸 strftime 本地钟面贴假 +08:00。
§REJECT（2026-09-22）：trade_id 与 order_id 皆空的成交回报在入库入口显式拒收
（不落库/不上报/error 留痕），与 §F5 缺 order_id 拒 400 同口径（详见 on_trade）。
§SIDE-AUTH-2（2026-09-23 夜间批）：带 side_unverified 标记（未命中派发行、方向仅为桥/柜台
推断）的成交走「待核对」通道落库——fills 保留可复核证据行（side 落 UNRESOLVED_STATUS），
但绝不改动持仓账；上报载荷保留推断方向 + 标记，由首尔侧留痕（详见 on_trade/store.apply_fill）。
§W7-C（2026-10-09 波 7）：委托状态码映射由 fail-open 改 fail-closed——读不懂的码不再冒充
「已报」（旧 `m.get(int(code or 0), "已报")`），而是返回「未知(<原始值)>」并计数+告警，
因为「已报」在引擎侧是三本资金账的入口谓词（详见 _status）。
（English: report handling — callbacks only enqueue; a dedicated sender thread drains the outbox
in order with bounded retries, so slow Seoul never blocks channel callbacks nor loses events.
Empty position snapshots are ignored (with warning) unless seen twice consecutively.）
"""
import logging
import threading
import time
import urllib.request
import urllib.error
from datetime import datetime, time as dtime, timedelta

# §TZ（2026-09-22 修复批）：回报时间串统一走 store._now_cn()（显式北京时区）——
# 旧裸 strftime 在本地钟面贴假 +08:00，非北京时区部署即偏移造假。
from store import _now_cn  # noqa: E402

# 北京时间解析（Python 3.9+ 内置 zoneinfo；降级到 UTC+8 估算）。
try:
    from zoneinfo import ZoneInfo
    _BJ = ZoneInfo("Asia/Shanghai")
except Exception:  # noqa: BLE001
    _BJ = None

log = logging.getLogger("qmt_gateway.handler")

RETRY_DELAYS = [1, 2, 4]  # 秒，指数退避
HEARTBEAT_SEC = 60        # §ROBUST 上行心跳间隔（尽力而为，不入持久化队列）

# §P1-8（2026-09-15）永久拒绝的状态码：首尔 /api/qmt/report 对非法方向/未知 type 回 400——
# 这类消息重发一万次也是 400，旧实现一律无限重试会永久卡死 outbox FIFO 队首（毒丸），
# 阻塞其后全部成交/委托回报。永久 4xx 落死信表留痕并继续消费；401/403/408/425/429
# 属瞬态（token 轮换窗口/限流/超时），保留重试。
# English: §P1-8 — permanently-rejected statuses (client errors other than auth/rate-limit) are
# dead-lettered instead of blocking the durable outbox FIFO forever.
RETRYABLE_4XX = {401, 403, 408, 425, 429}

# §W7-C（2026-10-09 波 7）：xtquant 委托状态码「读不懂」时的落点前缀（fail-closed 标记）。
# 为什么单列成常量：映射（_status）、可见化（on_stock_order 的计数+告警）、运维观察位
# （gateway._do_admin_status 的 unknown_status 段）三处都判同一个前缀，写三遍字面「未知」
# 的结局是改一处漏两处——计数悄悄归零，而告警看上去还在。
# English: §W7-C — the fail-closed marker prefix for status codes we cannot read; one constant
# because mapping, counting and the ops endpoint all key off the same string.
UNKNOWN_STATUS_PREFIX = "未知"

# xtquant 委托状态码登记表（§W7-C 起从 _status 函数体提到模块级，供映射与自证用例共用）。
# 255 是 xtquant 自带的「未知」原值，与前缀同串：柜台自己说未知时同样不冒充已报、同样计数。
# 逐码来源：本机东莞证券 XtMiniQmt 构建实录 + xtconstant 文档枚举空间。
XT_STATUS_CODES = {48: "未报", 49: "待报", 50: "已报", 51: "已报待撤", 52: "部成待撤",
                   53: "部撤", 54: "已撤", 55: "部成", 56: "已成", 57: "废单", 255: "未知"}


def _is_permanent_reject(status):
    """§P1-8 判定：4xx（除瞬态白名单）视为永久性拒绝。"""
    return status is not None and 400 <= status < 500 and status not in RETRYABLE_4XX


def _now_beijing():
    """返回当前北京时间（Asia/Shanghai）。zoneinfo 不可用时降级为 UTC+8 估算。"""
    if _BJ is not None:
        return datetime.now(_BJ)
    return datetime.utcnow() + timedelta(hours=8)


# §A5（2026-09-22 PM 批清扫）：接 Go 引擎落盘的真交易日历（trading_calendar.json）。
# 导入失败/文件缺失时 _CAL_OK=False，判定退回旧「周末口径」启发式——网关单独部署零破坏。
# English: §A5 — consume the Go engine's on-disk trading calendar; any import/load failure
# degrades to the legacy weekday-only heuristic (a standalone gateway is never broken).
try:
    from trading_calendar import is_trading_day as _is_trading_day  # noqa: E402

    _CAL_OK = True
except Exception:  # noqa: BLE001
    _is_trading_day = None
    _CAL_OK = False


def is_active_trading_session():
    """活跃交易窗口判定（与引擎 data.CurrentSession 对齐）：交易日 9:15~15:00。

    非交易时段（盘前/盘后/周末/节假日）返回 False——此时 MiniQMT 被 qmtctl 关闭属预期，
    断连不上报熔断，避免每天收盘刷 high 告警污染信号（见
    docs/MIGRATION_GUANGZHOU_ALLINONE.md §3.4）。
    §A5：节假日判定从「工作日即交易日」启发式升级为读 Go 日历 closed_days；
    日历不可得时保留旧口径（宁误宽松不误收紧——收紧会把真交易时段误判为休市，
    断连熔断静默化才是危险方向）。
    """
    now = _now_beijing()
    if _CAL_OK:
        try:
            if not _is_trading_day(now):  # 周末或节假日命中日历休市
                return False
        except Exception:  # noqa: BLE001 —— 日历模块异常绝不让主判定崩
            pass
    elif now.weekday() >= 5:  # 周六/周日（无日历兜底）
        return False
    t = now.time()
    return dtime(9, 15) <= t < dtime(15, 0)


def post_report_status(base_url, token, payload, retries=3):
    """§P1-8（2026-09-15）推送一条回报并返回 (ok, last_status)。

    last_status 为最后一次失败的 HTTP 状态码（网络层错误为 None）——供 _send_loop
    区分瞬态失败（重试）与永久性拒绝（4xx 死信）。成功时 status=200。
    English: §P1-8 — push one report and also surface the last HTTP status so the sender can
    dead-letter permanent client errors instead of retrying a poison message forever.
    """
    url = base_url.rstrip("/") + "/api/qmt/report"
    data = json_dumps(payload).encode("utf-8")
    last_err = None
    last_status = None
    for attempt in range(max(1, retries)):
        req = urllib.request.Request(url, data=data, method="POST")
        req.add_header("Content-Type", "application/json")
        req.add_header("Authorization", "Bearer " + token)
        try:
            with urllib.request.urlopen(req, timeout=10) as resp:
                if resp.status != 200:
                    last_err, last_status = "HTTP %s" % resp.status, resp.status
                else:
                    return True, 200
        except urllib.error.HTTPError as e:  # 4xx/5xx：先于 URLError 捕获（HTTPError 是其子类）
            last_err, last_status = str(e), e.code
            # 永久性拒绝立即短路：重发同一条坏 payload 不会变好，别浪费退避周期
            if _is_permanent_reject(e.code):
                log.warning("[handler] report permanently rejected HTTP %s: %s", e.code, last_err)
                return False, e.code
        except (urllib.error.URLError, OSError) as e:
            last_err, last_status = str(e), None
        if attempt + 1 < max(1, retries):
            time.sleep(RETRY_DELAYS[min(attempt, len(RETRY_DELAYS) - 1)])
    log.warning("[handler] report push failed after %d tries: %s", retries, last_err)
    return False, last_status


def post_report(base_url, token, payload, retries=3):
    """推送一条回报到首尔 /api/qmt/report。失败按退避重试。返回 bool。"""
    ok, _ = post_report_status(base_url, token, payload, retries=retries)
    return ok


def json_dumps(o):
    """将对象序列化为 JSON 字符串：ensure_ascii=False 保留中文，非标准类型走 str 兜底。"""
    import json
    return json.dumps(o, ensure_ascii=False, default=str)


class ReportHandler:
    """回报处理器：写库 + outbox 异步推送首尔。"""

    # §清算 Guard 阈值：账户持仓市值低于该值视为"事实上无持仓"允许清账本（元）。
    CLEAR_GUARD_MIN_MV = 1.0

    def __init__(self, store, report_url, report_token, user_id="", max_outbox=5000, token_for=None):
        """构造回报处理器。

        :param store: 本地 SQLite 账本（Store 实例）。
        :param report_url: 首尔回报接收地址（引擎 /api/qmt/report）。
        :param report_token: 回报鉴权 token（与首尔侧配置一致）。
        :param user_id: 多账号归属标识（§P1-9），回报/落库统一携带。
        :param token_for: 可选回调 `uid -> report token`（§TOKEN-PERAACCT）：出向按事件归属账号
            用那一把在册钥匙上报，让首尔侧"钥匙→账号"的既有归属逻辑天然分开；返回空=用默认钥匙。
        :param max_outbox: outbox 落库行数**告警水位**——§0926E2E-W2D 起超限只告警冻结、
            不自动删除（旧语义"裁剪最旧"会静默销毁最早的成交回报，资金事实不可再生）。
            人工收敛：python outbox_admin.py --store <db> --keep N --yes。
        English: builds the report handler — persists events to the local store and
        pushes them to the decision-side /api/qmt/report via a durable outbox.
        """
        self.store = store
        self.report_url = report_url
        self.report_token = report_token
        self.user_id = user_id
        # §TOKEN-PERAACCT（2026-10-30）出向钥匙按事件归属账号选取：`token_for(uid)` 由网关
        # 用入向同一把注册表反查提供。回退语义是硬要求——**找不到对应钥匙就照旧用默认那把发**，
        # 绝不因为"归属对不上"就把成交/委托回报扣在本地（那是把可观测的错变成静默的丢账）。
        self._token_for = token_for
        self._report_token_fallback = 0
        # §ORDER-ID-REUSE（2026-10-30）：委托事件落库失败累计次数（/health order_fail_total）。
        # 非零=终态回报曾写不进本地副本，必须去看网关日志；已推给决策端的事实不受影响。
        self._order_store_fail_total = 0
        # 断线标记：供首尔侧感知通道状态
        self.disconnected = False
        # §G5 连续空快照计数（对账清空守卫）
        self._empty_snaps = 0
        # §清算 Guard（2026-09-11 生产实录）：最近一次账户资产回报快照（asset dict，
        # 关键字段 market_value）。空持仓快照时若资产回报显示仍有持仓市值，
        # 绝不清空账本——防止 broker 会话未同步时把满仓账户对账清零（实录：
        # 账户总值 106k、可用资金 84.8，positions 快照空 → 09:17 全账本被清空）。
        self._last_asset = None
        # §ROBUST outbox 改为 store 持久化队列（崩溃/重启续发，不丢回报）；
        # _pending 仅作 sender 唤醒信号。max_outbox 是落库行数告警水位（§0926E2E-W2D：只吵不删）。
        self._outbox_cv = threading.Condition()
        self._pending = 0
        self._report_token_isolated = 0  # §P1-UPLINK-UID-TOKEN-FALLBACK 显式 uid 无钥匙隔离计数
        self._stop = threading.Event()
        self._sender_thread = None
        self._heartbeat_thread = None
        self._max_outbox = max_outbox
        # §0926E2E-W2D 告警节拍态：跨水位的瞬间报一条，之后每加深 50 行追一条，回到水位下复位
        # （每次入队都刷屏会把真告警淹死；一条不回则恢复后没人知道曾溢出过）。
        self._outbox_over = False
        # §W7-C 未识别状态码计数与最后一次原始值（repr 串，含类型便于分辨 None/""/字符串码）。
        # 这两个是「要人去看才知道」的资金面事实，走 /admin/status 观察位而不是另开告警通道。
        self.unknown_status_total = 0
        self.last_unknown_status = ""

    def start_sender(self):
        """启动后台回报发送线程 + 上行心跳线程（幂等，重复调用直接返回）。

        发送线程消费持久化 outbox；心跳线程在无交易时段也周期上报，
        用于刷新首尔侧 last_report_at 证明回程连通。
        English: starts the report-sender thread and the heartbeat thread (idempotent).
        """
        if self._sender_thread is not None:
            return
        self._sender_thread = threading.Thread(
            target=self._send_loop, name="report-sender", daemon=True)
        self._sender_thread.start()
        # §ROBUST 上行心跳：无交易时段也周期证明回程连通（首尔侧刷新 last_report_at）
        self._heartbeat_thread = threading.Thread(
            target=self._heartbeat_loop, name="report-heartbeat", daemon=True)
        self._heartbeat_thread.start()

    def stop_sender(self):
        """停止回报发送线程：置停止信号并唤醒发送协程使其退出。"""
        self._stop.set()
        with self._outbox_cv:
            self._outbox_cv.notify_all()

    def _send_loop(self):
        """持久化 outbox 消费循环：按序取最旧一条 → 发送 → 成功出队；失败指数退避无限重试。
        进程重启后自动从库里续发上次未完成的回报（配合首尔幂等，重发安全）。"""
        # backoff：失败重试退避基数，每失败一次翻倍（封顶 30s）
        backoff = 2
        while not self._stop.is_set():
            item = self.store.outbox_oldest()
            if item is None:
                with self._outbox_cv:
                    self._pending = 0
                    while not self._stop.is_set() and self._pending == 0 \
                            and self.store.outbox_count() == 0:
                        self._outbox_cv.wait(timeout=1)
                continue
            oid, payload = item
            if payload is None:  # 坏行（不可解析）：丢弃防卡队
                log.error("[handler] outbox row %s unparsable — dropped", oid)
                self.store.outbox_delete(oid)
                continue
            # §TOKEN-PERAACCT：出向钥匙按事件归属账号选（首尔侧仍只认"这把钥匙属于哪个账号"，
            # 回报体里的 user_id 继续一律不信——归属靠钥匙，不靠自报）。
            # 取不到对应钥匙就退回默认钥匙并计数：扣着不发是丢账，发错钥匙最多是被 401 后重试。
            # 计数只在"事件确实标了归属、但注册表里没有那把钥匙"时上涨；无归属事件走默认是常态。
            tok = self.report_token
            ev_uid = str(payload.get("user_id") or "")
            isolated = False
            try:
                if self._token_for is not None and ev_uid:
                    picked = self._token_for(ev_uid)
                    if picked:
                        tok = picked
                    else:
                        # §P1-UPLINK-UID-TOKEN-FALLBACK：显式 uid 在册无对应钥匙 ⇒ 隔离死信，
                        # 绝不回退默认钥匙把他人事件记到 owner 名下。
                        isolated = True
                        self._report_token_fallback += 1
                        self._report_token_isolated += 1
                        log.error("[handler] §TOKEN-PERAACCT 显式 uid=%s 无在册钥匙，隔离死信不回退默认钥匙: %s",
                                  ev_uid, json_dumps(payload)[:200])
                        self.store.outbox_dead_enqueue(payload, "uid_token_unmatched:" + ev_uid)
                        self.store.outbox_delete(oid)
            except Exception:  # noqa: BLE001 — 钥匙解析绝不允许卡死回报队列
                log.exception("[handler] §TOKEN-PERAACCT 出向钥匙解析失败，回退默认钥匙")
            if isolated:
                continue
            ok, status = post_report_status(self.report_url, tok, payload)
            if ok:
                self.store.outbox_delete(oid)
                backoff = 2
            elif _is_permanent_reject(status):
                # §P1-8（2026-09-15）毒丸防护：首尔永久性拒绝（如非法方向/未知 type 的 400）
                # 重发永不转好——旧实现滞留队首无限重试，单条毒丸卡死整个回报 FIFO，
                # 其后全部成交/委托回报永不落账（2026-09-11 broker 事件刷屏即此形态的一次复发）。
                # 现在移入 outbox_dead 死信表留痕（payload+reason），队列继续消费。
                log.error("[handler] outbox row %s permanently rejected HTTP %s — dead-lettered: %s",
                          oid, status, json_dumps(payload)[:200])
                self.store.outbox_dead_enqueue(payload, "HTTP %s" % status)
                self.store.outbox_delete(oid)
                backoff = 2
            else:
                # 瞬态失败（网络/5xx/401/429）：滞留队首退避重试——交易回报不允许静默丢失
                time.sleep(min(backoff, 30))
                backoff *= 2

    def _heartbeat_loop(self):
        """上行心跳：每 60s 尽力而为发一条 type=heartbeat（不入持久化队列，
        失败只告警——它承载的是「回程连通性」信号而非交易数据）。"""
        while not self._stop.is_set():
            if self._stop.wait(HEARTBEAT_SEC):
                return
            if not self.report_url:
                continue
            ok = post_report(self.report_url, self.report_token,
                             {"type": "heartbeat", "user_id": self.user_id}, retries=1)
            if not ok:
                log.warning("[handler] heartbeat push failed (uplink degraded)")

    # ── xtquant 回调 / mock 直调 ──
    def on_stock_order(self, order):
        """委托回报（xtquant order 对象）。at/created_at 双字段兼容首尔契约。

        §FIX-0921 拒因透传（2026-09-01 实录：沪市对手方最优价被柜台废单，XtMiniQmt 日志才见
        prctype=84/stat 57——xtquant 回调对象携带 status_msg/order_status_msg 被此处丢弃，
        引擎侧永远看不到柜台废单原因）。尽力提取原因字段透传给引擎（字段名跨构建不定，
        逐一探测，缺失为空串）。
        §W7-C：状态映射由 fail-open（读不懂一律「已报」）改为 fail-closed（「未知(原始值)」+ 计数
        告警），映射失败的单不再冒充资金账入口谓词（详见 _status）。
        """
        reason = ""
        for attr in ("order_status_msg", "status_msg", "strategy_name", "error_info", "msg"):
            v = getattr(order, attr, None)
            if v:
                reason = str(v)
                break
        ts = _now_cn()  # §TZ
        status = self._status(getattr(order, "order_status", ""))
        # §W7-C 可见化点：映射失败（未登记/缺失/非数字，含柜台自带的 255「未知」）不再静默伪装成
        # 已知态，但也不能只写进日志等人去翻——计数落到处理器上，由网关 /admin/status 回显
        # （gateway._do_admin_status 的 unknown_status 段），与 §P2-G 文件桥失败计数同姿势。
        if status.startswith(UNKNOWN_STATUS_PREFIX):
            self.unknown_status_total += 1
            self.last_unknown_status = repr(getattr(order, "order_status", None))
            log.warning("[handler] §W7-C 无法识别的委托状态码 order_status=%s → %s"
                        "（order_id=%s code=%s 累计第 %d 次；该串不进引擎侧冻结/跨日降废/在途卖量三本账，"
                        "需人工核对柜台）",
                        self.last_unknown_status, status,
                        getattr(order, "order_id", ""), getattr(order, "stock_code", ""),
                        self.unknown_status_total)
        self.on_order({
            "order_id": str(getattr(order, "order_id", "")),
            "signal_id": self._signal_of(order),
            "code": getattr(order, "stock_code", ""),
            "side": self._side_of(order),
            "status": status,
            "price": float(getattr(order, "price", 0) or 0),
            "qty": int(getattr(order, "order_volume", 0) or 0),
            "reason": reason,
            "created_at": ts,
            "at": ts,
        })

    def on_stock_trade(self, trade):
        """成交回报（xtquant trade 对象）。

        §SIDE-AUTH-2 补漏（2026-09-23 夜间批，主代理复核时发现的残余 fail-open）：现网实盘走的
        就是这条 xtquant 直连回调（broker.XtBroker.register_callback → 本方法），而方向权威化
        此前只装在 `gateway._apply_trade`（桥/HTTP `/api/trade` 那条入口）里——只补那条等于把
        603468.SH 那类事故留在主通道上。这里对**同一件事**（派发行＝我们下单时写下的物理事实）
        做同一套判定：查到且带方向 → 以派发行方向为准（与柜台反推不一致时留 warning）；
        查不到或派发行为空方向 → 打 `side_unverified`，由 on_trade → store.apply_fill 走
        「待核对」通道（保留证据行、绝不动持仓账）。
        xt 通道没有桥的 seq，故回查键为 交易所委托号 → signal_id 两级（与 _apply_trade 同源姿势）。
        English: the xtquant direct-callback path is the live trade source; it now applies the same
        dispatch-row vouching as the bridge entry, marking un-vouched fills side_unverified.
        """
        ev = {
            "order_id": str(getattr(trade, "order_id", "") or ""),
            "trade_id": str(getattr(trade, "trade_id", "") or getattr(trade, "order_sysid", "") or ""),
            "name": getattr(trade, "stock_name", "") or "",
            "code": getattr(trade, "stock_code", ""),
            "side": self._side_of(trade),
            "price": float(getattr(trade, "traded_price", 0) or 0),
            "qty": int(getattr(trade, "traded_volume", 0) or 0),
            "amount": float(getattr(trade, "traded_amount", 0) or 0),
            "traded_at": _now_cn(),  # §TZ
            "signal_id": self._signal_of(trade),
            # §P2-FEE 20260918：成交费用腿尽力透传（各 xtquant 构建字段名不一，缺省 0
            # 与旧"费用恒 0"口径字节兼容，绝不臆造费用）。
            "fee": self._fee_of(trade),
        }
        self.on_trade(self._vouch_trade_side(ev))

    def _vouch_trade_side(self, ev):
        """用派发行给成交方向作保（§SIDE-AUTH-2，xt 直连通道侧的同一道闸）。

        就地修改并返回 ev：
          - 命中派发行且其 side 非空 → `ev["side"]` 以派行为准（不匹配则 warning 留痕，与
            `gateway._apply_trade` 同口径），并尽力回填 code——空代码查不到持仓行，这笔卖出的
            **减仓**就不会发生（§SELLFILL-DECOUPLE 2026-10-06 波 2 之后，流水本身已经无条件落，
            旧文说的"卖出被判成无底仓 no-op 而静默漏账"只剩持仓这一半）；
          - 未命中 / 派发行方向为空 → `ev["side_unverified"]=True`。
        绝不"猜一个方向"充数：柜台枚举跨构建漂移过两次（2026-08-31、2026-09-14 实锤判反），
        猜错＝主动把卖出说成买入。
        """
        drow = None
        try:
            oid = str(ev.get("order_id", "") or "")
            if oid:
                drow = self.store.dispatch_by_order_id(oid)
            if drow is None and ev.get("signal_id"):
                drow = self.store.dispatch_by_signal_id(str(ev.get("signal_id")))
        except Exception as exc:  # 查库异常＝无从作证，按未证处理（fail-close，绝不当已证放行）
            log.warning("[handler] §SIDE-AUTH-2 派发行回查失败（本笔按方向未证处理）: %s", exc)
            drow = None
        auth = str((drow or {}).get("side", "") or "")
        if auth:
            inferred = str(ev.get("side", "") or "")
            if inferred and inferred != auth:
                log.warning("[handler] trade side mismatch: dispatch=%s inferred=%s code=%s oid=%s"
                            " — using dispatch side", auth, inferred,
                            (drow or {}).get("code", ""), ev.get("order_id", ""))
            ev["side"] = auth
            if not ev.get("code"):
                ev["code"] = str((drow or {}).get("code", "") or "")
        else:
            ev["side_unverified"] = True
            log.warning("[handler] §SIDE-AUTH-2 xt 成交未命中派发行，方向仅为柜台枚举推断（不可采信入库）"
                        " —— 转「待核对」通道: code=%s order_id=%s trade_id=%s inferred=%s",
                        ev.get("code"), ev.get("order_id", ""), ev.get("trade_id", ""),
                        ev.get("side", ""))
        return ev

    @staticmethod
    def _fee_of(obj):
        """尽力从成交对象取单笔费用（佣金+过户费），多字段名探测，全不命中返回 0。

        §P2-FEE 20260918：此前回报通道从不携带费用 → 三方对账费用差腿恒 0（费用类偏差
        无人观测）。xtquant 各构建费用字段命名不一（commission/fee/trade_fee/total_fee），
        逐一探测正数值；取不到即返回 0（保守：宁缺毋滥，不猜测费率）。
        English: best-effort per-fill fee with multi-name probing; 0 when nothing matches
        (never fabricate a rate).
        """
        for attr in ("commission", "fee", "trade_fee", "total_fee"):
            try:
                v = float(getattr(obj, attr, 0) or 0)
            except (TypeError, ValueError):
                continue
            if v > 0:
                return v
        return 0.0

    def on_disconnected(self):
        """断线：记录并（交易时段）推送首尔（首尔侧据此熔断暂停下单）。

        非交易时段（盘前/盘后/周末/节假日）不上报——此时 MiniQMT 被 qmtctl 关闭属预期，
        上报会每天触发引擎熔断误报（见 docs/MIGRATION_GUANGZHOU_ALLINONE.md §3.4）。
        """
        self.disconnected = True
        if is_active_trading_session():
            log.warning("[handler] channel disconnected during trading session — reporting to Seoul (triggers fuse)")
            self._push({"type": "disconnect", "at": _now_cn()})  # §TZ
        else:
            log.info("[handler] channel disconnected off-hours (MiniQMT killed by qmtctl) — silent, no fuse")

    @staticmethod
    def _side_of(obj):
        """§FIX 2026-08-31：买卖方向识别——本机东莞证券 xtconstant 构建 STOCK_BUY=23/STOCK_SELL=24，
        此前硬编码 `order_type == 1101`（主流文档枚举空间）恒不命中，导致一切回报被判"卖出"
        （实盘首两笔买入成交全被记成卖出，账本方向失真）。
        现按多字段多枚举空间探测：order_type(本构建 23/24，兼容主流 1101/1102)
        → offset_type(柜台回推口径 48=买/50=卖，已由实盘成交实证)。
        都不命中时记警告并返回空串。
        English: detect buy/sell across enum spaces (local build 23/24, legacy 1101/1102,
        counter offset 48/50); warn and return "" when nothing matches."""
        for attr, buys, sells in (("order_type", (23, 1101), (24, 1102)),
                                  ("offset_type", (48,), (50,))):
            v = getattr(obj, attr, None)
            if v is None:
                continue
            try:
                v = int(v)
            except (TypeError, ValueError):
                continue
            if v in buys:
                return "买入"
            if v in sells:
                return "卖出"
        log.warning("[handler] side detect failed: order_type=%r offset_type=%r",
                    getattr(obj, "order_type", None), getattr(obj, "offset_type", None))
        return ""

    @staticmethod
    def _signal_of(obj):
        """§FIX 2026-08-31：signal_id 归因——xtquant 回调对象的备注字段名为
        strategy_name/order_remark，此前读 `remark`（不存在）恒为空 → 委托/成交无法归因、
        orders 行被 skip、按战法盈亏统计断链（柜台回推 remark 实际带完整 signal_id，见
        XtMiniQmt 日志 `m_pRemark.m_strMsg`）。
        English: attribute signal_id from strategy_name/order_remark/remark (first non-empty)."""
        for attr in ("strategy_name", "order_remark", "remark"):
            v = str(getattr(obj, attr, "") or "").strip()
            if v:
                return v
        return ""

    @staticmethod
    def _status(code):
        """xtquant 委托状态码 → 中文（§W7-C：读不懂的码回「未知(<原始值>)」，不再冒充任何已知态）。

        缺陷原文（旧实现）：`return m.get(int(code or 0), "已报")` ——把**一切读不懂的状态**
        统一伪造成「已报」。这不是保守，是伪造，而且有三条真实后果链（按运行时取值链数）：
          ① 入口就是常态空值：`on_stock_order` 取码用的是 `getattr(order, "order_status", "")`，
             xtquant 跨构建字段名/枚举空间会变（本文件 _side_of 的同族事故就是硬编码 1101 恒不命中），
             属性缺失 → 空串 → `int("" or 0)=0` → 表里没有 0 → 「已报」；非数字串还会让 `int()`
             抛 ValueError 直冲回调线程。
          ② 「已报」不是显示串，而是引擎侧三本资金账的**入口谓词**
             （internal/store/real_positions.go 买入冻结 `status IN ('已报','部成','撤单中','已报待撤','部成待撤')`、
             跨日把仍停在在途态的买单降为废单、在途卖量同集合——§CANCEL-STATE 2026-10-28 起
             「撤单中」也在集合内：撤单未确认前交易所仍可能成交，剔出冻结账＝低估敞口）。
             于是一条柜台从未确认的回报会先占住
             当日买入预算，再在跨日时被写成终态「废单」——真实可能早已成交的单在本地账上被改成作废。
          ③ 全程没有可读信号：委托簿显示「已报」，人看不出它是映射失败的产物（§DEADGAUGE/§CAL-GATE
             一致的「未知不伪造」口径在这里被破坏）。
        现取向（fail-closed）：未登记/缺失/非数字一律返回带前缀 UNKNOWN_STATUS_PREFIX 的显式未知串，
        原始值留在串里便于回查是哪个构建；「未知…」串不匹配上述任何谓词 ⇒ 资金判定宁可少算一笔，
        由 on_stock_order 的计数 + 告警把这一笔变成**可见**事件（不进三本账 ≠ 不用管，而是必须有人看）。
        English: unregistered / absent / non-numeric status codes now yield an explicit
        未知(<raw>) marker instead of impersonating 已报, because 已报 is the entry predicate of
        three money ledgers on the decision side; visibility comes from the counter + warning.
        """
        raw = "" if code is None else str(code).strip()
        if not raw:
            # 属性缺失/空串：旧实现正是从这里滑进「已报」的常态路径
            return "%s(缺失)" % UNKNOWN_STATUS_PREFIX
        try:
            numeric = int(raw)
        except ValueError:
            # 非数字（枚举名字符串/带前缀的单号）：原样进标记串，绝不抛异常打断回调线程
            return "%s(%s)" % (UNKNOWN_STATUS_PREFIX, raw)
        mapped = XT_STATUS_CODES.get(numeric)
        if mapped is not None:
            return mapped
        return "%s(%s)" % (UNKNOWN_STATUS_PREFIX, raw)

    # ── 事件落库 + 推送 ──
    def _resolve_uid(self, signal_id="", order_id=""):
        """委托/成交事件的归属账号（§TOKEN-PERAACCT，2026-10-30）。

        顺序：网关自己的 orders 行（下单时由入向钥匙写下）→ dispatch 派发行（同一把钥匙写的）
        → 处理器级账号（owner）。
        为什么必须有兜底而不是留空：回报体的归属最终由"这把钥匙属于谁"决定，空归属会让
        首尔侧回退到 users 顺序里第一个命中者——那正是 10-30 双份账（下单方自己那行没人推进）的成因。
        English: resolves which app account an order/fill event belongs to, preferring the
        ledger rows written under that account's own inbound token, falling back to the
        ledger owner — never an empty attribution.
        """
        for name, arg in (("order_by_signal", signal_id),
                          ("dispatch_by_signal_id", signal_id),
                          ("dispatch_by_order_id", order_id)):
            if not arg:
                continue
            try:
                # 按名字取再调用：替身 store 可能没有这两个方法，方法名绑定不能写在 try 外
                fn = getattr(self.store, name)
                row = fn(arg)
            except Exception:  # noqa: BLE001 — 归属解析失败绝不影响事件本身
                log.warning("[handler] §TOKEN-PERAACCT 归属解析查询失败 %s arg=%s", name, arg)
                continue
            if row is None:
                continue
            try:
                uid = str((dict(row) if not isinstance(row, dict) else row).get("user_id") or "")
            except Exception:  # noqa: BLE001
                continue
            if uid:
                return uid
        return self.user_id

    def on_order(self, ev):
        """委托回报回调：落库并推送首尔。无 signal_id 的委托忽略（无法归因/幂等）。

        §修复 G3：回调体全程异常保护——落库/推送异常绝不应冒泡到 xtquant 回调线程，
        否则可能打断通道回调、丢失后续回报；异常仅记录并降级跳过本事件。
        English: order-report callback — persists the order and pushes it to the decision
        side; orders without a signal_id are ignored (no attribution/idempotency).
        """
        # §修复 G3（2026-08-29）：回调体全程异常保护——落库/推送异常绝不应冒泡到 xtquant
        # 回调线程（否则可能打断通道回调、丢失后续回报）。异常仅记录并降级跳过本事件。
        try:
            # 无 signal_id 的委托忽略（无法归因/幂等）；否则落库并推送首尔
            if not ev.get("signal_id"):
                log.info("[handler] order without signal_id, skip: %s", ev)
                return
            # §P1-9 落库携带归属账号 ID；§TOKEN-PERAACCT 起按下单账号解析（回退 owner）
            ev["user_id"] = self._resolve_uid(ev.get("signal_id", ""), ev.get("order_id", ""))
            # §ORDER-ID-REUSE（2026-10-30）：落库失败**不许拖累转发**。
            # 旧实现把 upsert_order 和 _push 包在同一个 try 里：一次 UNIQUE 撞键（跨日委托号
            # 复用）就把整个事件丢弃，终态永远到不了决策端——10-30 300502 的「废单」就是这样
            # 丢的，Go 停在「撤单中」并无限占用战略额度。状态是资金事实，落库只是本地副本。
            try:
                self.store.upsert_order(ev)
            except Exception:  # noqa: BLE001
                self._order_store_fail_total += 1
                log.exception("[handler] on_order 落库失败，仍继续上报（状态不得静默丢失）: %s", ev)
            self._push({"type": "order", **ev})
        except Exception:  # noqa: BLE001
            log.exception("[handler] on_order failed, event skipped: %s", ev)

    def on_trade(self, ev):
        """成交回报回调：落库 + 去重 + 推送首尔。重复重放不推送（避免持仓翻倍）。

        §修复 G3：回调异常保护（见 on_order 说明）。§P1-9 落库携带归属账号 ID。
        English: trade/fill callback — persists, de-duplicates and pushes to the decision
        side; replayed duplicates are dropped to avoid doubling positions.

        §REJECT（2026-09-22 修复批，LOW「trade_id 空且 order_id 空的回报拒收」）：
        trade_id 与 order_id 是成交回报仅有的两把身份锚——皆空则既无法幂等去重
        （store._fill_is_duplicate 两把键全落空 → 恒判"非重放"，通道抖动一次即多记一笔）、
        也无法与委托/派发项对账归因（/settlement serial 与 order_id 双列皆空，垃圾行）。
        现显式拒收：不落库、不推首尔、error 日志留痕，返回 False（调用方/网关 HTTP 路
        径据此回 4xx，见 gateway._apply_trade）。语义与 §F5 对齐：Go 侧 order 回报缺
        order_id 即 400 拒收留痕，trade 回报同样不允许无身份落账；仅缺 signal_id 不受影响
        （可经 ext:<order_id>/派发回填归因，不在此拒收面）。report_fields.json 契约字段
        集不变，只收紧"两键皆空"这一非法组合。返回 True=已受理。
        """
        # §REJECT 身份锚校验：trade_id/order_id 皆空 → 显式拒收（绝不静默落垃圾行）
        tid = str(ev.get("trade_id", "") or "").strip()
        oid = str(ev.get("order_id", "") or "").strip()
        if not tid and not oid:
            log.error("[handler] §REJECT trade 回报 trade_id 与 order_id 皆空——拒收（不落库/不上报）: "
                      "code=%s side=%s price=%s qty=%s signal_id=%s",
                      ev.get("code"), ev.get("side"), ev.get("price"), ev.get("qty"),
                      ev.get("signal_id"))
            return False
        # §修复 G3（2026-08-29）：回调异常保护（见 on_order 说明）。
        try:
            # 成交先落库并去重；重复重放不推送，避免持仓翻倍
            # §P1-9 落库携带归属账号 ID；§TOKEN-PERAACCT 起按这笔成交所属委托的账号解析
            ev["user_id"] = self._resolve_uid(ev.get("signal_id", ""), ev.get("order_id", ""))
            # §SIDE-AUTH-2（2026-09-23 夜间批）方向未经派发行证实的成交：本地账走
            # 「待核对」通道（store.apply_fill 落 fills 但不动 real_positions），
            # 上报载荷原样带 side_unverified 供首尔侧留痕拒入账本。为什么不能照常落账：
            # side 此时只是桥/柜台枚举猜测，一旦判反，持仓账/回款口径全线污染（实录事故）。
            # English: side-unverified fills are journaled to the unresolved (待核对) channel —
            # kept for reconciliation, never allowed to move the position book.
            if ev.get("side_unverified"):
                log.warning("[handler] §SIDE-AUTH-2 trade 方向未证实（side_unverified），"
                            "落「待核对」不动持仓账: code=%s side=%s price=%s qty=%s "
                            "order_id=%s trade_id=%s signal_id=%s",
                            ev.get("code"), ev.get("side"), ev.get("price"), ev.get("qty"),
                            ev.get("order_id"), ev.get("trade_id"), ev.get("signal_id"))
            pos, is_dup = self.store.apply_fill(ev)
            if is_dup:
                # §P1-FILL-OUTBOX-DUAL-WRITE：重复 DEAL 重放时检查是否因 fill/outbox
                # 双写间隙丢了上行事件；仅当本处理器确实走持久化 outbox 投递路径、
                # 且待发 outbox 与已发墓碑皆无该事件键时才补排。若 _push 被替换成
                # 非 outbox 通道（本地联调/桩），不做修复，保持"重放即判重忽略"语义。
                if self._durable_outbox_active() and self.store.repair_trade_outbox(ev):
                    log.warning("[handler] duplicate trade replay repaired outbox: %s %s %s@%s x%s",
                                ev.get("order_id"), ev.get("side"), ev.get("code"),
                                ev.get("price"), ev.get("qty"))
                    return True
                log.warning("[handler] duplicate trade replay ignored: %s %s %s@%s x%s",
                            ev.get("order_id"), ev.get("side"), ev.get("code"),
                            ev.get("price"), ev.get("qty"))
                return False
            self._push({"type": "trade", **ev})
            return True
        except Exception:  # noqa: BLE001
            log.exception("[handler] on_trade failed, event skipped: %s", ev)
            return False

    def on_positions(self, positions, synced=None, data_ts=None):
        """全量对账 + 推送。§G5：空快照守卫——只有连续两次空快照且本地有持仓才接受清空。

        §清算 Guard（2026-09-11）：接受清空前再校验最近账户资产回报——
        market_value（持仓市值）> 阈值说明账户事实上仍满仓，空 positions 快照只是
        broker 会话未同步（实录：总值 106k 账户被 full clear 清零账本）。
        资产回报存在且市值显著为正 → 不清账本；无资产回报（未同步）同样不清，
        保持保守（宁可保留本地持仓也不误清）。
        English: positions full reconcile + push. §clr-guard (2026-09-11 prod incident):
        before accepting an empty-snapshot full clear, cross-check the latest account
        asset snapshot — when market_value stays materially positive the account is in
        fact still holding, and an empty positions list only means the broker session
        has not synced yet; keep the ledger (conservative: never clear on unknown asset
        either) instead of wiping a fully-invested account.
        """
        # §修复 G3（2026-08-29）：回调异常保护（见 on_order 说明）。
        try:
            if not positions:
                # v3: forward an explicit unsynced marker so the engine can distinguish
                # "flat book" from "session not synced" without clearing anything.
                if synced is False:
                    self._push({"type": "positions", "positions": [], "synced": False,
                                "data_ts": data_ts or _now_cn()})
                    return
                held = len(self.store.list_positions())
                self._empty_snaps += 1
                if held == 0:
                    return  # 本来就无持仓，无事可做
                if self._empty_snaps < 2:
                    log.warning("[handler] empty positions snapshot #%d — reconcile skipped "
                                "(防通道异常清空账本)", self._empty_snaps)
                    return
                asset = self._last_asset or {}
                mv = float(asset.get("market_value") or 0.0)
                if mv > self.CLEAR_GUARD_MIN_MV:
                    log.warning(
                        "[handler] empty snapshot but account still holds ¥%.2f market value — "
                        "reconcile skipped (broker session likely not synced yet)", mv)
                    return
                if "market_value" not in asset:
                    log.warning("[handler] empty snapshot and no asset snapshot yet — "
                                "reconcile skipped (conservative: keep ledger)")
                    return
                log.warning("[handler] two consecutive empty snapshots — accepting full clear")
            else:
                self._empty_snaps = 0
            # §P1-9 对账持仓逐条补归属账号 ID（多账号隔离）
            for p in positions:
                p["user_id"] = self.user_id
            n = self.store.reconcile_positions(positions)
            log.info("[handler] reconciled %d positions", n)
            payload = {"type": "positions", "positions": list(positions)}
            if synced is not None:
                payload["synced"] = bool(synced)
            if data_ts:
                payload["data_ts"] = data_ts
            self._push(payload)
        except Exception:  # noqa: BLE001
            log.exception("[handler] on_positions failed, reconcile skipped")

    def on_account(self, asset, synced=None, data_ts=None):
        """账户资产回报（可用资金/冻结/总值/市值）。asset 为 None 时跳过（查询失败）。

        §清算 Guard：回报里的 market_value 是空持仓快照是否可信的最后仲裁依据，
        缓存最近一次非空资产快照供 on_positions 清空判定使用。
        English: account asset report; the market_value field arbitrates whether an
        empty positions snapshot may clear the ledger (§clr-guard)."""
        if not asset:
            return
        self._last_asset = dict(asset)
        payload = {"type": "account", "asset": dict(asset)}
        if synced is not None:
            payload["synced"] = bool(synced)
        if data_ts:
            payload["data_ts"] = data_ts
        self._push(payload)

    def push_disconnect(self):
        """对外封装断线回调（供外部调用方触发），等价于 on_disconnected。"""
        self.on_disconnected()

    def _durable_outbox_active(self):
        """§P1-FILL-OUTBOX-DUAL-WRITE：本实例是否确实经 _push 走持久化 outbox。

        只有 _push 仍是本类的真实实现且 report_url 已配置时，outbox 才是上报事实源；
        被替换的本地通道/桩不存在"双写间隙丢事件"，重复重放必须直接判重忽略。
        """
        push = getattr(self, "_push", None)
        return (bool(self.report_url)
                and getattr(push, "__self__", None) is self
                and getattr(push, "__func__", None) is ReportHandler._push)

    def _push(self, payload):
        """把回报入 outbox 持久化队列并唤醒发送线程（先落库后发送，崩溃/重启不丢回报）。

        未配置 report_url 时直接丢弃（本地联调场景）；超 max_outbox 上限**只告警不删除**
        （§0926E2E-W2D，2026-09-26 二波：旧实现溢出静默删最旧=断线期间最早的成交回报
        永久消失且无人知晓——决策端账本与柜台从此对不平。事件是资金事实，宁冻结不销毁；
        深度经 /health outbox_depth 暴露给日常核查，人工收敛走 outbox_admin.py --yes）。
        English: enqueues into the durable outbox and wakes the sender; dropped locally
        only when no report_url is configured; overflow is alert-only (freeze, never auto-delete).
        """
        # 未配置上报地址则直接丢弃（本地联调场景）
        if not self.report_url:
            return
        # 归属账号：事件装配方已按真实下单账号写明就保留（§TOKEN-PERAACCT），
        # 没有归属信息（持仓/资金这类账户级事实，或手动单）才落回处理器级账号。
        if not payload.get("user_id"):
            payload["user_id"] = self.user_id
        # §ROBUST 先落库后发送：崩溃/重启不丢回报
        self.store.outbox_enqueue(payload)
        # §0926E2E-W2D 冻结语义：超限只吵（跨阈值即时告警 + 每加深 50 行追一条），绝不删。
        depth = self.store.outbox_count()
        if depth > self._max_outbox:
            if not self._outbox_over:
                self._outbox_over = True
                log.error("[handler] durable outbox 超水位 depth=%d > cap=%d：冻结保留不删（§0926E2E-W2D），"
                          "请排查上报链路；确认可丢后用 outbox_admin.py --yes 人工收敛", depth, self._max_outbox)
            elif (depth - self._max_outbox) % 50 == 0:
                log.error("[handler] durable outbox 仍在加深 depth=%d（cap=%d，§0926E2E-W2D 冻结中）", depth, self._max_outbox)
        else:
            self._outbox_over = False
        with self._outbox_cv:
            self._pending += 1
            self._outbox_cv.notify_all()


def periodic_reconcile(handler, broker, interval_sec=60, stop=None):
    """周期全量对账：broker.query_positions() → handler.on_positions()；同时上报账户资产
    （可用资金/冻结/总值/市值）→ handler.on_account()。stop 事件可退出。

    broker 参数支持「通道实例」或「零参 callable 返回当前 active 通道」两种形态——
    §QMT-DUAL 双路径下 active 通道可运行时切换，网关传入 callable 保证对账源实时正确。
    """
    while not stop or not stop.is_set():
        # §UAT-D8：可被停止信号即时打断；旧 time.sleep(interval) 在测试 teardown 时
        # 让 Gateway.stop() 的 join 白等满整周期（默认 60s），泄漏活跃守护线程。
        if stop is not None:
            if stop.wait(interval_sec):
                break
        else:
            time.sleep(interval_sec)
        try:
            b = broker() if callable(broker) else broker
            if b.is_connected():
                poss = b.query_positions()
                handler.on_positions(poss, synced=bool(poss), data_ts=_now_cn())
                handler.on_account(b.query_asset(), synced=True, data_ts=_now_cn())
        except Exception as e:  # noqa: BLE001
            log.warning("[handler] periodic reconcile failed: %s", e)
