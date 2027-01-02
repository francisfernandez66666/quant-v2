#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""qmt_gateway.store — 网关本地 SQLite 账本（AUTO_TRADING_PLAN M2）。

三表与首尔侧 Go store（real_positions/orders/fills）字段对齐，作为断线时的本地缓存与
幂等去重依据；联机后把增量事件（trade/order/positions/disconnect）经 outbox 推给首尔
POST /api/qmt/report。

线程安全：单连接 + 全部读写统一持 RLock（ThreadingHTTPServer 每连接一线程并发访问）。
§R1 幂等占位（G1/G2）：claim_order 以 signal_id UNIQUE 先插 pending 占位再下单——
原子抢占，杜绝 check→place→record 窗口内的重复真实下单与崩溃后重下；
首个非占位 order_id 一旦落库不再被覆盖（回调回报的交易所委托号只做一次替换）。
§G10 成交去重：fills 按 (order_id,side,price,qty) 在时间窗内判重，防通道重放导致持仓翻倍。
§CLAIMRELEASE（2026-09-22 晚批 N-8）幂等防线的两处收紧：
  ① orders.status 增加第三态「待核对」（UNRESOLVED_STATUS）——订单已交给通道而结算失败时
     占位**保留**而非删除，同 signal_id 的后续 claim 一律失败（宁可拒单不双卖）；
     所有超时清理路径只认 status='pending'，因此第三态永不被当作普通占位清掉；
  ② dispatch 表增加部分唯一索引 idx_dispatch_signal_active（在途 order 行按 signal_id 唯一），
     dispatch_enqueue_order 在"上层 claim 保证幂等"这句话失效的地方自己把关。
（English: local SQLite book aligned with the Seoul-side Go store. Single connection guarded by an
RLock for ALL reads/writes. Claim-before-place idempotency on orders.signal_id UNIQUE prevents
duplicate real orders across concurrent retries and crashes; the first real order_id wins and is
never overwritten. Trade fills are de-duplicated in a sliding time window against channel replays.
§CLAIMRELEASE: an unresolved third status keeps the claim row alive when the order was already
handed to the broker, and a partial unique index on dispatch makes the enqueue idempotent on its
own instead of trusting the upper layer.）
"""
import json
import logging
import os
import sqlite3
import threading
import time
from datetime import datetime, timedelta, timezone

# 占位 order_id 前缀：pending:<signal_id>（下单前占位）；真实委托号落库后不可被占位值覆盖
CN_TZ = timezone(timedelta(hours=8))  # 北京时间（UTC+8），用于时间戳字段统一
FILL_DEDUP_WINDOW_SEC = 120  # 成交去重时间窗（秒）

log = logging.getLogger("qmt_gateway.store")

# §CLAIMRELEASE（2026-09-22 晚批 N-8）：orders.status 的**第三态**字面量「结果未知/待核对」。
# 用在哪儿：place_order 已经返回成功（订单已不可撤回地入队/报送）而随后的 settle 结算失败时，
# 占位行**不删**、由 pending 提升为本值——同一 signal_id 的后续 claim 依旧抢不到 → 恒 409
# （宁可拒单也绝不双卖），并要求人工/回报侧核对。
# 为什么用 status 取值、而不是加列或改 order_id 哨兵：
#   ① 幂等防线本体是 orders.signal_id 的 UNIQUE 约束，第三态只要「行还在」就同时满足
#      「挡住重试」与「超时清理不误删（清理只认 status='pending'）」两件事，无需改任何 SQL 谓词；
#   ② 零迁移：orders 表字段与首尔侧 Go store 对齐，加列会外溢到 /state 契约面；
#   ③ 收敛天然：任何后续回报（handler.on_order/_apply_order_result/§M16 收割）都经
#      upsert_order 直接改写 status → 自动回到正常终态，不需要额外的状态清除代码。
UNRESOLVED_STATUS = "待核对"


class DispatchDuplicateSignal(Exception):
    """§CLAIMRELEASE：同一 signal_id 已有在途 order 派发行，入队被纵深防线拒绝。

    为什么要有独立异常类型：`dispatch_enqueue_order` 的幂等原本"由上层 ids.claim 保证"
    （见其 docstring），而上层那道防线在 N-8 里被证实可被拆（占位被释放后 Go 重试直达此处）。
    DB 层拦下时必须给调用方一个**可识别**的错误（而非裸 sqlite3.IntegrityError），
    网关据此写清日志并回明确 err 文案，运维不会误判成"数据库故障"。
    """


def is_placeholder_order_id(oid):
    """空串/pending:/seq: 视为占位，允许被真实交易所委托号替换。"""
    if not oid:
        return True
    return oid.startswith("pending:") or oid.startswith("seq:")


def order_id_rank(oid):
    """§G4 委托引用等级：pending(0) < seq(1) < 交易所真实委托号(2)。只允许升级替换。"""
    if not oid:
        return 0
    if oid.startswith("pending:"):
        return 0
    if oid.startswith("seq:"):
        return 1
    return 2


# ── §MANUAL-SYNC 委托状态单调等级（2026-10-28）────────────────────────────────
# 为什么网关自己的 orders 表也要秩守卫：券商委托表快照（orders_snapshot）会每 10s
# 重放整本委托，迟到/乱序的低阶行不能把已成/已撤回退成已报，否则 Go 侧资金与可撤
# 判定会跟着回退。口径与 internal/store/real_positions.go orderStatusRank 对齐，
# 三个例外必须保留：
#   ① 已报 → 发送失败：柜台委托表连续缺失/未确认，是「其实没到券商」的新事实；
#   ② 发送失败 → 已报/部成：迟到的真实回报证明券商确实有这笔单（比停在发送失败更真）；
#   ③ §CANCEL-STATE（2026-10-28）撤单中 → 已报/部成：只有**显式**的 §CANCEL-REJECT
#      撤单被拒事件才允许回退（迟到的委托表快照不许把撤单中改回已报，否则会出现
#      "撤单请求还在飞 → 快照说还在途 → 系统以为没撤 → 再撤一次"的循环）。
_TERMINAL_STATUSES = ("已成", "已撤", "部撤", "废单", "已废")

# 终态集合的公开别名（gateway.py 的 /order 幂等分支要用它判「这单已经死了」）。
TERMINAL_STATUSES = _TERMINAL_STATUSES

# §CANCEL-STATE：撤单中（非终态）——撤单请求已发出、交易所尚未确认。
CANCEL_PENDING_STATUS = "撤单中"

# §CANCEL-STATE：撤单被交易所明确拒绝的事件前缀（唯一允许「撤单中 → 在途态」回退的钥匙）。
CANCEL_REJECT_PREFIX = "§CANCEL-REJECT"

# 仍在途（可被撤单请求命中）的委托状态集合。
IN_FLIGHT_STATUSES = ("已报", "部成", CANCEL_PENDING_STATUS, "已报待撤", "部成待撤")


def order_status_rank(status):
    """委托状态单调等级（越小越早，终态=7）。未登记值一律 0。"""
    s = str(status or "")
    if s in _TERMINAL_STATUSES:
        return 7
    if s == CANCEL_PENDING_STATUS:
        return 6
    if s == "部成":
        return 5
    if s == "部成待撤":
        return 4
    if s == "已报待撤":
        return 3
    if s == "已报":
        return 2
    if s in ("未报", "待报", "发送失败"):
        return 1
    return 0  # pending / 待核对 / 未知(...)


def order_status_advance(cur, new, reason=""):
    """新状态 new 是否允许覆盖当前 cur（同状态允许刷新价/量，但绝不回退终态）。

    §CANCEL-STATE：reason 携带 §CANCEL-REJECT 前缀时，「撤单中」允许回退到在途态；
    没有这个显式事件，任何快照/回报都不许把撤单中改回已报。
    """
    cur = str(cur or "")
    new = str(new or "")
    if not cur or cur == new:
        return True
    if cur == "pending":
        return True  # 占位是瞬态，任何回报都该推进它
    if cur == UNRESOLVED_STATUS:
        # §505 §INFLIGHT-UNKNOWN-STATE: 待核对只能凭后续可信 ORDER/DEAL 快照单向收敛；
        # 禁止直接降级为可重试的「发送失败」（否则同 signal 可被重发→重复下单）。
        return new != "发送失败" and not new.startswith("未知")
    if cur in _TERMINAL_STATUSES:
        return False  # 终态不再改写（含 已成 → 已撤 这类乱序）
    if new in _TERMINAL_STATUSES:
        return True
    if new == CANCEL_PENDING_STATUS and cur in IN_FLIGHT_STATUSES:
        return True  # 撤单请求已发出：进入「撤单中」等交易所确认
    if cur == CANCEL_PENDING_STATUS and new in ("已报", "部成"):
        return str(reason or "").startswith(CANCEL_REJECT_PREFIX)
    if cur == "已报" and new == "发送失败":
        return True
    if cur == "发送失败" and new in ("已报", "部成"):
        return True
    if new == "发送失败" or new.startswith("未知"):
        return False
    return order_status_rank(new) > order_status_rank(cur)


class Store:
    """SQLite 账本。"""

    def __init__(self, path):
        """初始化 SQLite 账本：打开数据库连接并建立线程安全锁。

        :param path: 数据库文件路径。库文件尚不存在时新建并建表，否则走迁移逻辑
                     （老库只补新列，保留既有数据）。启动后统一建 outbox 表
                     （§ROBUST 持久化回报队列，旧库也补建）。English: opens the SQLite
                     DB, creates schema on first run or migrates old DBs, guards all
                     access with an RLock for multi-thread safety, and ensures the
                     persistent outbox table exists.
        """
        self.path = path
        # 全部读写统一持 RLock，保证多线程并发安全
        self._lock = threading.RLock()
        # 已存在的库不再建表（保留数据）
        need_init = not os.path.exists(path)
        self._conn = sqlite3.connect(path, check_same_thread=False)
        self._conn.row_factory = sqlite3.Row
        with self._lock:
            if need_init:
                self._init_schema()
            else:
                self._migrate_schema()
            # §ROBUST 持久化 outbox：回报先落库再发送，崩溃/重启后自动续发（新老库都建）
            self._conn.execute(
                """CREATE TABLE IF NOT EXISTS outbox (
                    id         INTEGER PRIMARY KEY AUTOINCREMENT,
                    payload    TEXT NOT NULL,
                    created_at TEXT
                )""")
            # §P1-FILL-OUTBOX-DUAL-WRITE：已成功发出的回报事件键墓碑，与 outbox 队列
            # 共同构成「是否已上报」的唯一判据，供重复 DEAL 重放修补丢失的 outbox。
            self._conn.execute(
                """CREATE TABLE IF NOT EXISTS outbox_sent_events (
                    event_key  TEXT PRIMARY KEY,
                    created_at TEXT
                )""")
            self._conn.commit()
        # §CLAIMRELEASE：派发队列 signal_id 纵深唯一索引（新老库都尝试建立，独立容错）
        self.dispatch_signal_guard = self._ensure_dispatch_signal_guard()

    def _init_schema(self):
        """新建数据库时初始化全量表结构：持仓/委托/成交/幂等/outbox 等核心表。

        首次运行（库文件不存在）时调用，executescript 批量建表；含 real_positions、
        orders、fills、outbox、pending 等，索引一并建立。English: creates the full
        schema (positions/orders/fills/outbox/pending) on first run via executescript.
        """
        cur = self._conn.cursor()
        cur.executescript(
            """
            CREATE TABLE IF NOT EXISTS real_positions (
                ts_code       TEXT PRIMARY KEY,
                name          TEXT,
                qty           INTEGER,
                cost_price    REAL,
                amount        REAL,
                highest_price REAL,
                strategy      TEXT,
                signal_id     TEXT,
                updated_at    TEXT,
                user_id       TEXT           -- P1-9：多账号隔离归属
            );
            CREATE TABLE IF NOT EXISTS orders (
                order_id   TEXT PRIMARY KEY,
                signal_id  TEXT UNIQUE,
                code       TEXT,
                side       TEXT,
                status     TEXT,
                price      REAL,
                qty        INTEGER,
                created_at TEXT,
                user_id       TEXT,          -- P1-9：多账号隔离归属
                -- §ORDER-ID-REUSE（2026-10-30）：券商真实委托号的审计列。
                -- order_id 是主键且被跨日复用（撞键时保留占位号），真实号放这里，
                -- 撤单/对账/人工排障仍能对上；空串=从未拿到过真实号。
                broker_order_id TEXT DEFAULT ''
            );
            CREATE TABLE IF NOT EXISTS fills (
                id        INTEGER PRIMARY KEY AUTOINCREMENT,
                order_id  TEXT,
                code      TEXT,
                side      TEXT,
                price     REAL,
                qty       INTEGER,
                amount    REAL,
                traded_at TEXT,
                signal_id TEXT,
                user_id       TEXT,          -- P1-9：多账号隔离归属
                trade_id      TEXT DEFAULT '', -- §G1（2026-08-29）：唯一成交编号，部成去重
                fee           REAL DEFAULT 0,  -- §UAT-FIX 20260918：经手费/佣金（尽力透传，缺=0）
                stamp_tax     REAL DEFAULT 0   -- 印花税（卖方单边；缺=0）
            );
            -- §QMT-DUAL 派发队列（QueuedBroker + qmt_bridge.py 兜底路径）：
            -- 量仔下单先入此表，由 QMT 客户端内置策略桥消费执行；结果回填后按现有
            -- orders/fills 账本 + outbox 回报量仔，HTTP 契约不变。
            CREATE TABLE IF NOT EXISTS dispatch (
                id          INTEGER PRIMARY KEY AUTOINCREMENT,
                seq         TEXT UNIQUE,          -- "seq:<id>" 不透明引用（量仔撤单锚点）
                signal_id   TEXT DEFAULT '',
                kind        TEXT DEFAULT 'order', -- order | cancel
                code        TEXT DEFAULT '',
                side        TEXT DEFAULT '',
                price_type  TEXT DEFAULT '',
                price       REAL DEFAULT 0,
                qty         INTEGER DEFAULT 0,
                strategy    TEXT DEFAULT '',
                order_id    TEXT DEFAULT '',      -- 交易所委托号（order 结果回填，供撤单）
                status      TEXT DEFAULT 'pending', -- pending|inflight|done
                result      TEXT DEFAULT '',      -- JSON 结果（ok/err/order_id 等）
                created_at  TEXT DEFAULT '',
                inflight_at TEXT DEFAULT '',      -- §M16 取单转 inflight 时刻（超时收割龄判据）
                valid_until TEXT DEFAULT '',      -- §504 执行窗口截止时刻（RFC3339 北京时；桥执行前重验）
                user_id     TEXT DEFAULT ''
            );
            CREATE INDEX IF NOT EXISTS idx_dispatch_status ON dispatch(status);
            CREATE INDEX IF NOT EXISTS idx_dispatch_signal ON dispatch(signal_id);
            -- §QMT-DUAL 桥状态：心跳 + 持仓/资产快照（QueuedBroker 只读，桥只写）
            CREATE TABLE IF NOT EXISTS bridge_state (
                key         TEXT PRIMARY KEY,
                value       TEXT,
                updated_at  TEXT
            );
            -- §P1-8（2026-09-15）回报死信：被首尔侧永久拒绝（4xx，除 401/403/408/425/429）的
            -- outbox 消息不再无限重试卡队首——落死信表留痕供人工排查，队列继续消费。
            CREATE TABLE IF NOT EXISTS outbox_dead (
                id          INTEGER PRIMARY KEY AUTOINCREMENT,
                payload     TEXT,
                reason      TEXT,
                created_at  TEXT DEFAULT ''
            );
            """
        )
        self._conn.commit()

    def _migrate_schema(self):
        """P1-9：老库兼容——三表补加 user_id 列（多账号隔离）。

        SQLite ALTER TABLE 不支持 IF NOT EXISTS，故先查 PRAGMA 列信息再按需加列。
        """
        for t in ("real_positions", "orders", "fills"):
            cols = [r[1] for r in self._conn.execute(
                "PRAGMA table_info(%s)" % t).fetchall()]
            if "user_id" not in cols:
                self._conn.execute(
                    "ALTER TABLE %s ADD COLUMN user_id TEXT DEFAULT ''" % t)
            # §ORDER-ID-REUSE（2026-10-30）：老库补真实委托号审计列。
            # 撞键时 order_id 保留占位号，真实号写这里（撤单/对账/排障的唯一对账键）。
            if t == "orders" and "broker_order_id" not in cols:
                self._conn.execute(
                    "ALTER TABLE orders ADD COLUMN broker_order_id TEXT DEFAULT ''")
            if t == "fills" and "trade_id" not in cols:
                # §修复 G1（2026-08-29）：唯一成交编号列，用于去重（避免部成重复丢单）
                self._conn.execute(
                    "ALTER TABLE fills ADD COLUMN trade_id TEXT DEFAULT ''")
            if t == "fills" and "fee" not in cols:
                # §UAT-FIX 20260918（P2-FEE）：成交费用腿——此前 fills 无费用列，
                # 三方对账 fee_diff 恒 0。回报尽力携带则入库，缺省 0 与旧行为一致。
                self._conn.execute("ALTER TABLE fills ADD COLUMN fee REAL DEFAULT 0")
            if t == "fills" and "stamp_tax" not in cols:
                self._conn.execute("ALTER TABLE fills ADD COLUMN stamp_tax REAL DEFAULT 0")
        # §QMT-DUAL：老库补建派发队列与桥状态表（dispatch/bridge_state）
        self._conn.executescript(
            """
            CREATE TABLE IF NOT EXISTS dispatch (
                id          INTEGER PRIMARY KEY AUTOINCREMENT,
                seq         TEXT UNIQUE,
                signal_id   TEXT DEFAULT '',
                kind        TEXT DEFAULT 'order',
                code        TEXT DEFAULT '',
                side        TEXT DEFAULT '',
                price_type  TEXT DEFAULT '',
                price       REAL DEFAULT 0,
                qty         INTEGER DEFAULT 0,
                strategy    TEXT DEFAULT '',
                order_id    TEXT DEFAULT '',
                status      TEXT DEFAULT 'pending',
                result      TEXT DEFAULT '',
                created_at  TEXT DEFAULT '',
                inflight_at TEXT DEFAULT '',      -- §M16 取单转 inflight 时刻（超时收割龄判据）
                valid_until TEXT DEFAULT '',      -- §504 执行窗口截止时刻（RFC3339 北京时；桥执行前重验）
                user_id     TEXT DEFAULT ''
            );
            CREATE INDEX IF NOT EXISTS idx_dispatch_status ON dispatch(status);
            CREATE INDEX IF NOT EXISTS idx_dispatch_signal ON dispatch(signal_id);
            CREATE TABLE IF NOT EXISTS bridge_state (
                key         TEXT PRIMARY KEY,
                value       TEXT,
                updated_at  TEXT
            );
            -- §P1-8（2026-09-15）：老库同样补建死信表（永久 4xx 回报留痕，不卡队首）
            CREATE TABLE IF NOT EXISTS outbox_dead (
                id          INTEGER PRIMARY KEY AUTOINCREMENT,
                payload     TEXT,
                reason      TEXT,
                created_at  TEXT DEFAULT ''
            );
            """
        )
        # §M16（2026-09-22）：既有 dispatch 表（列建于更早版本）补 inflight_at 列——
        # inflight 超时收割的龄判据；SQLite ALTER 无 IF NOT EXISTS，先查 PRAGMA 再按需加。
        dcols = [r[1] for r in self._conn.execute("PRAGMA table_info(dispatch)").fetchall()]
        if dcols and "inflight_at" not in dcols:
            self._conn.execute("ALTER TABLE dispatch ADD COLUMN inflight_at TEXT DEFAULT ''")
        # §504 §ORDER-EXEC-WINDOW：老库 dispatch 表补 valid_until 列（PRAGMA + ALTER 幂等迁移）。
        if dcols and "valid_until" not in dcols:
            self._conn.execute("ALTER TABLE dispatch ADD COLUMN valid_until TEXT DEFAULT ''")
        self._conn.commit()

    # §CLAIMRELEASE（2026-09-22 晚批 N-8）：dispatch 侧 signal_id 纵深唯一索引。
    # 索引 SQL 单独成常量，便于单测/巡检直接断言其谓词。
    # 为什么谓词是 ('pending','inflight') 而不是审计原文的 ('pending','已报')：
    #   dispatch.status 的实际取值集是 pending|inflight|done（'已报' 属 orders 侧字面量，
    #   桥与派发路径永不写入 dispatch），桥一取单该行就离开 'pending' —— 只锁 pending
    #   等于给最常见的那一种（已被取走、正在真实下单）敞开重复入队的门。
    # 为什么排除空 signal_id：dispatch.signal_id DEFAULT ''，历史/运维行（diag 等）可能留空，
    #   空串之间不该互相排斥（否则会拦住与业务信号无关的行）。
    _DISPATCH_GUARD_NAME = "idx_dispatch_signal_active"
    _DISPATCH_GUARD_SQL = (
        "CREATE UNIQUE INDEX IF NOT EXISTS idx_dispatch_signal_active ON dispatch(signal_id) "
        "WHERE kind = 'order' AND status IN ('pending','inflight') AND signal_id <> ''")

    def _ensure_dispatch_signal_guard(self):
        """建立/确认 dispatch 的 signal_id 部分唯一索引，返回该纵深防线是否在位。

        老库里若已存在「同 signal_id 两条在途 order 行」（N-8 现场遗留），建索引会失败——
        此时**绝不自作主张删行**（那些行可能对应真实已报柜台委托），改为 loud log +
        返回 False（/admin/status 可见 `dispatch_signal_guard=false`），
        由人工核对后用 release_unresolved_pending / 显式清理收敛。
        English: creates the partial unique index that keeps a second in-flight order row
        for the same signal_id from ever being enqueued; never deletes legacy rows.
        """
        try:
            with self._lock:
                self._conn.execute(self._DISPATCH_GUARD_SQL)
                self._conn.commit()
            return True
        except sqlite3.IntegrityError as e:
            log.error("[store] §CLAIMRELEASE 派发队列 signal_id 唯一索引建立失败（库内存量重复在途行）："
                      "%s —— 纵深防线未生效，请人工核对 dispatch 表同 signal_id 的多条在途 order 行"
                      "（本方法不自动删任何派发行，那些行可能对应真实已报柜台的委托）", e)
            return False
        except sqlite3.Error as e:  # noqa: BLE001 — 建索引失败不能阻断网关启动（表结构异常另有日志）
            log.error("[store] §CLAIMRELEASE 派发队列 signal_id 唯一索引创建异常：%s", e)
            return False

    def dispatch_active_order_exists(self, signal_id):
        """§CLAIMRELEASE 查同 signal_id 是否已有在途（pending/inflight）order 派发行。

        仅用于观察/取证（运维查单、测试断言）——**入队判定不依赖它**：
        dispatch_enqueue_order 的判重写在同一条 INSERT…SELECT…WHERE NOT EXISTS 里，
        用"先查后写"来做幂等会把进程内锁之外的并发窗口留给第二笔（本方法本身就是这样
        一个危险的写法，所以把它挡在写路径之外）。
        """
        if not signal_id:
            return False
        with self._lock:
            row = self._conn.execute(
                "SELECT 1 FROM dispatch WHERE kind='order' AND signal_id = ? "
                "AND status IN ('pending','inflight') LIMIT 1",
                (str(signal_id),)).fetchone()
            return row is not None

    # ── orders ──
    def claim_order(self, draft):
        """§G1 原子占位：以 signal_id 抢占一个 pending 行。

        返回 (claimed:bool, existing:dict|None)。已存在时返回既有行（含 pending 占位），
        调用方据此实现幂等或拒绝进行中请求。崩溃残留的 pending 行会永久阻塞该 signal_id
        （安全侧失效：宁可拒绝也不重复真实下单），启动时由 Gateway 打警告日志。
        §CLAIMRELEASE：第三态「待核对」行同样落在这道 UNIQUE 之下——这正是保留那行的全部
        意义（同 sid 重试在这里 claim 失败 → 409），调用方按 existing.status 区分两种拒绝。
        """
        # 取出幂等键 signal_id，作为占位行的唯一约束
        sid = draft.get("signal_id", "")
        with self._lock:
            # 以 signal_id UNIQUE 做原子 INSERT；冲突则啥也不做（占位失败=已被抢占）
            cur = self._conn.execute(
                """INSERT INTO orders(order_id, signal_id, code, side, status, price, qty, created_at, user_id)
                   VALUES(?,?,?,?,?,?,?,?,?)
                   ON CONFLICT(signal_id) DO NOTHING""",
                (
                    # 占位行约定：order_id 前缀 "pending:" 标记未报单状态，
                    # 券商回执落地时由 upsert 覆盖为真实委托号。
                    "pending:" + sid,
                    sid,
                    draft.get("code", ""),
                    draft.get("side", ""),
                    "pending",
                    float(draft.get("price", 0) or 0),
                    int(draft.get("qty", 0) or 0),
                    draft.get("created_at", "") or _now_cn(),
                    draft.get("user_id", ""),
                ),
            )
            if cur.rowcount == 0:
                row = self._conn.execute(
                    "SELECT * FROM orders WHERE signal_id = ?", (sid,)
                ).fetchone()
                self._conn.commit()
                return False, (dict(row) if row else None)
            self._conn.commit()
            return True, None

    def release_pending(self, signal_id):
        """下单失败时释放 pending 占位，允许后续重试。仅删未结算的占位行。

        §CLAIMRELEASE 语义边界（此处**不**放宽）：谓词是 status='pending'，因此第三态
        「待核对」行不受影响——「已入队但结算失败」的信号绝不允许被这条路径静默解锁。
        """
        with self._lock:
            self._conn.execute(
                "DELETE FROM orders WHERE signal_id = ? AND status = 'pending'",
                (signal_id,),
            )
            self._conn.commit()

    def mark_pending_unresolved(self, signal_id):
        """§CLAIMRELEASE 把未结算占位提升为第三态「结果未知/待核对」（只动 pending 行）。

        用于「place_order 已返回成功（订单已不可撤回地入队/报送）而 settle 失败」这一路：
        保留占位行 = 保留 orders.signal_id UNIQUE 这道唯一幂等防线，后续重试一律 409。
        只认 status='pending' 是为了不覆盖任何已到达的回报（回报先到即已是正常态）。
        返回受影响行数（0 = 行已被 settle/别的路径推进，调用方只需留痕不必再报警）。
        English: promote the placeholder to the unresolved third state (row kept on purpose).
        """
        with self._lock:
            cur = self._conn.execute(
                "UPDATE orders SET status = ? WHERE signal_id = ? AND status = 'pending'",
                (UNRESOLVED_STATUS, signal_id),
            )
            self._conn.commit()
            return cur.rowcount

    def list_unresolved_pending(self):
        """§CLAIMRELEASE 第三态「待核对」占位清单（结果未知、需人工/对账核对的信号）。"""
        with self._lock:
            cur = self._conn.execute(
                "SELECT * FROM orders WHERE status = ? ORDER BY created_at", (UNRESOLVED_STATUS,))
            return [dict(r) for r in cur.fetchall()]

    def release_unresolved_pending(self, signal_id):
        """§CLAIMRELEASE 显式人工确认收敛：删除一条「待核对」占位，解锁该 signal_id。

        这是第三态唯一的**主动**出口（回报到达/upsert_order 推进是被动收敛）：
        运维在券商侧核实「这笔单确实没有到达柜台」后调用它放行重试。绝不自动调用，
        也不进任何超时清理路径 —— 否则等于把第三态又降级回普通 pending（N-8 原缺陷）。
        返回受影响行数（0 = 该 sid 不在第三态）。
        """
        with self._lock:
            cur = self._conn.execute(
                "DELETE FROM orders WHERE signal_id = ? AND status = ?",
                (signal_id, UNRESOLVED_STATUS),
            )
            self._conn.commit()
            return cur.rowcount

    def upsert_order(self, order):
        """插入/更新委托。返回是否新订单。

        §G2 语义：status/price/qty/created_at 随最新事件刷新；order_id 只在「存量是占位
        且新值是真实委托号」时替换一次（pending:→seq:→交易所委托号），真实委托号互不覆盖。

        §ORDER-ID-REUSE（2026-10-30 事故）：QMT 的交易所委托号**跨日会复用**，而本表
        order_id 是主键、历史行又长期保留，于是「占位号升级为真实号」的 UPDATE 会撞上
        另一天的旧行主键。旧实现在这里抛 sqlite3.IntegrityError，被 handler.on_order
        的 except 吞掉——**终态回报整条丢失**（10-30 300502 的「废单」就是这样丢的，
        Go 侧永久停在「撤单中」，锁死 3.6 万战略额度）。
        现在的语义：撞键**不是错误**，而是"这个号属于另一笔历史委托"：
          - 保留本行的占位/旧号（不升级），状态/价/量照常落库并返回成功；
          - 由上层把事件继续推给决策端——状态这条事实比委托号重要得多。
        真实券商号仍会写进事件与日志，人工排障能对上（本表暂不额外加列）。
        English: an order_id collision with an older day's row must not abort the event; keep the
        placeholder/old reference, persist the status, and let the caller push it downstream.
        """
        # 取 signal_id 与待写入的 order_id（可能是占位串或真实委托号）
        sid = order.get("signal_id", "")
        new_oid = str(order.get("order_id", "") or "")
        placeholder = "pending:" + sid
        with self._lock:
            # 查现存行：无则插入新订单，有则按等级规则升级 order_id
            row = self._conn.execute(
                "SELECT * FROM orders WHERE signal_id = ?", (sid,)
            ).fetchone()
            if row is None:
                broker_oid = new_oid if order_id_rank(new_oid) >= 2 else ""
                ins_sql = """INSERT INTO orders(order_id, signal_id, code, side, status, price, qty, created_at, user_id, broker_order_id)
                       VALUES(?,?,?,?,?,?,?,?,?,?)"""
                ins_args = (
                    new_oid or placeholder,
                    sid,
                    order.get("code", ""),
                    order.get("side", ""),
                    order.get("status", ""),
                    float(order.get("price", 0) or 0),
                    int(order.get("qty", 0) or 0),
                    order.get("created_at", ""),
                    order.get("user_id", ""),
                    broker_oid,
                )
                try:
                    self._conn.execute(ins_sql, ins_args)
                except sqlite3.IntegrityError:
                    # 新信号的「真实号」撞上历史行：降级为占位号落库（状态照落）
                    if not new_oid or new_oid == placeholder:
                        raise
                    log.warning(
                        "[store] §ORDER-ID-REUSE 新单真实委托号 %s 已被历史行占用（signal=%s），"
                        "改以占位号落库；状态=%s 照常记录",
                        new_oid, sid, order.get("status", ""))
                    self._conn.execute(ins_sql, (placeholder,) + ins_args[1:])
                self._conn.commit()
                return True
            # 仅在「新引用等级高于存量（占位→seq→真实号）」时才替换 order_id，真实号互不覆盖
            final_oid = row["order_id"]
            if order_id_rank(new_oid) > order_id_rank(final_oid):
                # 目标号是否已属于另一笔委托（跨日复用）——是则放弃升级，保留旧引用
                other = self._conn.execute(
                    "SELECT signal_id FROM orders WHERE order_id = ?", (new_oid,)
                ).fetchone()
                if other is not None and str(other["signal_id"] or "") != sid:
                    log.warning(
                        "[store] §ORDER-ID-REUSE 真实委托号 %s 已属于历史委托 signal=%s，"
                        "本行 signal=%s 保留旧引用 %s；状态=%s 照常推进",
                        new_oid, other["signal_id"], sid, final_oid, order.get("status", ""))
                else:
                    final_oid = new_oid
            # §MANUAL-SYNC：状态同样只升不降（同状态允许刷新价/量）。快照腿每 10s 重放
            # 整本委托表，没有这道守卫时一条迟到/乱序的低阶行会把已成/已撤改回已报。
            # §CANCEL-STATE：reason 一并传入——「撤单中 → 已报/部成」只有显式的
            # §CANCEL-REJECT 撤单被拒事件才放行（否则迟到的快照会把撤单中改回已报）。
            new_status = order.get("status") or row["status"]
            if not order_status_advance(row["status"], new_status, order.get("reason", "")):
                log.warning("[store] 委托状态回退已拦截 signal=%s：%s -> %s（保留原状态）",
                            sid, row["status"], new_status)
                new_status = row["status"]
            broker_oid = new_oid if order_id_rank(new_oid) >= 2 else ""
            upd_sql = """UPDATE orders SET order_id=?, status=?, price=?, qty=?, created_at=?, user_id=?,
                   broker_order_id=COALESCE(NULLIF(?, ''), broker_order_id)
                   WHERE signal_id=?"""
            upd_args = (
                final_oid,
                new_status,
                float(order.get("price", 0) or row["price"] or 0),
                int(order.get("qty", 0) or 0) or row["qty"] or 0,
                order.get("created_at", "") or row["created_at"],
                order.get("user_id", row["user_id"]),
                broker_oid,
                sid,
            )
            try:
                self._conn.execute(upd_sql, upd_args)
            except sqlite3.IntegrityError:
                # 兜底：即便上面的占用检查因并发/历史脏数据漏判，也绝不丢状态——
                # 回退为「保留原 order_id」再写一次（只更新状态/价/量）。
                log.warning(
                    "[store] §ORDER-ID-REUSE 升级 order_id=%s 撞主键（signal=%s），"
                    "回退为保留 %s 并照常落状态=%s",
                    final_oid, sid, row["order_id"], new_status)
                self._conn.execute(upd_sql, (row["order_id"],) + upd_args[1:])
            self._conn.commit()
            return False

    def stuck_cancel_stats(self, day=None):
        """§P1-4（2026-10-30）撤单中卡单观察位：返回 (笔数, 最久滞留秒数)。

        为什么网关也要有一份：决策端有 Go 账本口径，但网关本地账是"终态到没到"的第一现场；
        两边的卡单数对不上，恰恰说明事件在链路上丢了（这正是 10-30 事故的形态）。
        day 缺省=北京今日；created_at 缺失的行不计入（无法判龄）。
        English: observe how many local orders are stuck in 「撤单中」 and for how long.
        """
        day = str(day or _now_cn()[:10])
        n = 0
        oldest_sec = 0
        with self._lock:
            rows = self._conn.execute(
                "SELECT created_at FROM orders WHERE status IN ('撤单中','已报待撤','部成待撤') "
                "AND substr(created_at,1,10)=?", (day,)).fetchall()
        now = time.time()
        for r in rows:
            raw = str(r["created_at"] or "")
            if not raw:
                continue
            n += 1
            for fmt in ("%Y-%m-%d %H:%M:%S", "%Y-%m-%dT%H:%M:%S%z"):
                try:
                    t = datetime.strptime(raw, fmt)
                    if t.tzinfo is not None:
                        t = t.astimezone(CN_TZ).replace(tzinfo=None)
                    age = now - t.replace(tzinfo=CN_TZ).timestamp()
                    if age > oldest_sec:
                        oldest_sec = int(age)
                    break
                except ValueError:
                    continue
        return n, oldest_sec

    def purge_stale_orders(self, today, terminal_days=3, open_days=5,
                           broker_ids=None):
        """清理跨日历史委托行（§ORDER-ID-REUSE 配套，2026-10-30）。

        为什么必须清：order_id 是主键而 QMT 委托号跨日复用，历史行越多、撞键概率越高；
        今天 300502 就撞上了 9-22 的一条旧行。清理口径按状态分两档：
          - 终态行：早于 terminal_days 个自然日即可删（它们已无任何收敛/幂等价值）；
          - 非终态行：**只有在拿到可信的券商委托表快照时才清**（broker_ids 非 None），
            且必须"早于 open_days 个自然日 **且不在快照里**"（方案 §8.5）。
            为什么加这道门：非终态行可能对应真实在途单；启动时还没有快照，
            那时按日期一刀切等于"没核对柜台就删证据"，方向错了。
        删除前把被删的在途行 order_id 逐条写日志（最多 20 条），便于事后复核。
        English: purge cross-day rows; non-terminal rows are only purged against a trusted broker
        order-table snapshot (absent from it) — never by date alone at startup.
        """
        today = str(today or "")[:10]
        if len(today) != 10:
            return 0
        try:
            base = datetime.strptime(today, "%Y-%m-%d")
        except ValueError:
            return 0
        term_before = (base - timedelta(days=max(0, int(terminal_days)))).strftime("%Y-%m-%d")
        open_before = (base - timedelta(days=max(0, int(open_days)))).strftime("%Y-%m-%d")
        removed = 0
        with self._lock:
            term_ph = ",".join("?" for _ in _TERMINAL_STATUSES)
            cur = self._conn.execute(
                "DELETE FROM orders WHERE substr(created_at,1,10) <> '' "
                "AND substr(created_at,1,10) < ? AND status IN (%s)" % term_ph,
                (term_before,) + tuple(_TERMINAL_STATUSES),
            )
            removed += int(cur.rowcount or 0)
            stale_open = []
            if broker_ids is not None:
                # 只清「旧且不在柜台委托表里」的在途行；仍是活单的一律保留。
                for r in self._conn.execute(
                        "SELECT order_id, signal_id, code, status FROM orders "
                        "WHERE substr(created_at,1,10) <> '' AND substr(created_at,1,10) < ? "
                        "AND status NOT IN (%s)" % term_ph,
                        (open_before,) + tuple(_TERMINAL_STATUSES)).fetchall():
                    oid = str(r["order_id"] or "")
                    if oid in broker_ids:
                        continue
                    stale_open.append(oid)
                    self._conn.execute("DELETE FROM orders WHERE order_id=?", (oid,))
                    removed += 1
                    log.warning("[store] §ORDER-ID-REUSE 清理在途僵尸行 oid=%s signal=%s code=%s status=%s"
                                "（早于 %s 且不在券商委托表快照中）",
                                oid, r["signal_id"], r["code"], r["status"], open_before)
            self._conn.commit()
        if removed and not stale_open:
            log.warning("[store] §ORDER-ID-REUSE 清理历史委托行 %d 条（终态<%s）", removed, term_before)
        return removed

    def order_by_signal(self, signal_id):
        """按 signal_id 查委托（幂等键）。"""
        with self._lock:
            cur = self._conn.execute("SELECT * FROM orders WHERE signal_id = ?", (signal_id,))
            return cur.fetchone()

    def order_by_id(self, order_id):
        """按交易所/模拟委托号查委托（非幂等键，用于反向检索）。"""
        with self._lock:
            cur = self._conn.execute("SELECT * FROM orders WHERE order_id = ?", (order_id,))
            return cur.fetchone()

    def order_filled_qty(self, order_id):
        """该委托累计成交量（fills 求和，部成累计）。无成交返回 0。"""
        with self._lock:
            cur = self._conn.execute(
                "SELECT COALESCE(SUM(qty),0) AS q FROM fills WHERE order_id = ?",
                (str(order_id),))
            return int(cur.fetchone()["q"])

    def list_orders(self):
        """列出全部委托（按创建时间倒序），供 /state 端点返回。"""
        with self._lock:
            cur = self._conn.execute("SELECT * FROM orders ORDER BY created_at DESC")
            return [dict(r) for r in cur.fetchall()]

    def list_pending(self):
        """全部未结算占位行（进程重启后仍 pending = 经历过下单窗口 crash，需人工确认）。"""
        with self._lock:
            cur = self._conn.execute("SELECT * FROM orders WHERE status = 'pending'")
            return [dict(r) for r in cur.fetchall()]

    def release_stale_pending(self, max_age_sec):
        """§修复 T5（2026-08-29）：启动时清理崩溃残留的超时 pending 占位。

        claim 成功→settle 前崩溃会在 orders 表留下 status='pending' 行，进程重启后若只 warning
        不释放，该 signal_id 永久被 claim 占位阻塞（首尔重试恒得 409 'duplicate in-flight'），
        对应信号永不能再下单。此处删除「创建超过 max_age_sec 秒」的 pending 行，安全解锁。

        §CLAIMRELEASE（2026-09-22 晚批 N-8）不变式收紧：本方法**只**删 status='pending'，
        第三态「待核对」（订单已交给通道、结果未知）刻意不在清理范围内 —— 那条行代表的
        是"券商侧很可能已有委托"的既成事实，超时删掉它 = 放行同信号第二笔 = 双卖，
        正是本条缺陷的成因。它的滞留告警/收敛见 gateway._alert_unresolved_pending
        与 gateway._do_admin_order_confirm（独立阈值、只告警不删行）。
        """
        import time as _time  # noqa: PLC0415
        # 时间戳阈值（Unix 秒）：max_age_sec<=0 表示不限制，阈值取 0 → 一条都不删，
        # 留给下面的 DELETE 语句统一判断，避免两个分支各写一遍清理逻辑
        threshold = (_time.time() - max_age_sec) if max_age_sec > 0 else 0
        with self._lock:
            cur = self._conn.execute(
                "DELETE FROM orders WHERE status = 'pending' AND created_at <> '' "
                "AND CAST(strftime('%s', created_at) AS INTEGER) < ?",
                (threshold,),
            )
            self._conn.commit()
            return cur.rowcount

    # ── positions ──
    def upsert_position(self, p):
        """upsert 单条持仓，保持 highest_price 单调。"""
        with self._lock:
            row = self._conn.execute(
                "SELECT * FROM real_positions WHERE ts_code = ?", (p["ts_code"],)
            ).fetchone()
            highest = p.get("highest_price", 0) or 0
            if row and row["highest_price"] > highest:
                highest = row["highest_price"]
            self._conn.execute(
                """INSERT INTO real_positions
                     (ts_code, name, qty, cost_price, amount, highest_price, strategy, signal_id, updated_at, user_id)
                    VALUES(?,?,?,?,?,?,?,?,?,?)
                    ON CONFLICT(ts_code) DO UPDATE SET
                      name=excluded.name, qty=excluded.qty, cost_price=excluded.cost_price,
                      amount=excluded.amount, highest_price=excluded.highest_price,
                      strategy=excluded.strategy, signal_id=excluded.signal_id, updated_at=excluded.updated_at,
                      user_id=excluded.user_id""",
                (
                    p["ts_code"], p.get("name", ""), p.get("qty", 0), p.get("cost_price", 0.0),
                    p.get("amount", 0.0), highest, p.get("strategy", ""), p.get("signal_id", ""),
                    p.get("updated_at", ""), p.get("user_id", ""),
                ),
            )
            self._conn.commit()

    def _fill_is_duplicate(self, f, cutoff):
        """§修复 G1（2026-08-29）：优先用唯一成交编号 trade_id 去重——同一委托的多笔部成
        (order_id/side/price/qty 完全相同) 不会再被误判为重放而丢单；无 trade_id 时退回
        原 (order_id,side,price,qty,时间窗) 兼容逻辑。"""
        tid = str(f.get("trade_id", "") or "")
        if tid:
            cur = self._conn.execute(
                "SELECT 1 FROM fills WHERE trade_id = ? LIMIT 1", (tid,)
            )
            return cur.fetchone() is not None
        if not f.get("order_id"):
            return False
        cur = self._conn.execute(
            """SELECT 1 FROM fills
               WHERE order_id = ? AND side = ? AND price = ? AND qty = ? AND traded_at >= ?
               LIMIT 1""",
            (f["order_id"], f.get("side", ""), float(f.get("price", 0) or 0),
             int(f.get("qty", 0) or 0), cutoff),
        )
        return cur.fetchone() is not None

    def apply_fill(self, f):
        """成交应用到持仓（买=加仓加权成本；卖=减仓/清仓删行）。

        返回 (position_dict|None, is_duplicate:bool)。重复回报不改动持仓、不重复入 fills。

        §SELLFILL-DECOUPLE（2026-10-06 修复批 波 2）：**fills 流水无条件落**是本函数的第一职责。
        旧实现把"卖不出底仓"当成立即 return 的理由，让流水与成本核算耦合在一起——查不到持仓行时
        整笔卖出在账本上凭空消失（详见下方卖出分支注释）。现在持仓缺行只让本笔**不动持仓账**，
        流水照落，返回的 position 仍是 None（None＝"这个 code 当前无持仓"，不是"这笔没发生"）。
        English: the fills journal is unconditional — a missing position row now yields
        (None, False) *after* the trade has been journaled, never before.

        §SIDE-AUTH-2（2026-09-23 夜间批）：f 带 side_unverified（成交方向未获派发行证实，
        只是桥/柜台枚举猜测）时，本笔**绝不改动持仓账**——fills 行仍要落（可复核证据：
        代码/价格/数量/成交号/信号/时间/费用全保留），但 side 落第三态字面量 UNRESOLVED_STATUS
        （「待核对」），与 orders.status 的既成姿势同语义：行在、可查、等人工/对账收敛，
        任何按 side='买入'/'卖出' 聚合的下游账目（回款/盈亏/胜负）都不会把猜测值当真账。
        为什么不落推断方向入库：猜错=主动把卖出记成买入（2026-09-22 603468.SH 实录事故链），
        污染是双向且事后难以发现的；待核对行的代价只是一条人工核对项，可逆。
        English: a side-unverified fill is journaled with side=待核对 and never touches the
        position book — evidence preserved, aggregation by 买入/卖出 naturally excludes it.
        """
        # 取成交方向，并计算去重时间窗下界（早于该时间的重放允许）
        unverified = bool(f.get("side_unverified"))
        fill_side = UNRESOLVED_STATUS if unverified else f.get("side", "")
        cutoff = (datetime.now(CN_TZ) - timedelta(seconds=FILL_DEDUP_WINDOW_SEC)).strftime(
            "%Y-%m-%dT%H:%M:%S")
        # 判重口径与落库口径一致：待核对行存的是「待核对」字面量，重放也用同一 side 比对
        # （trade_id 主键判重不受影响；无 trade_id 的复合键路径若不归一会让重放漏判）。
        f_dedup = dict(f)
        f_dedup["side"] = fill_side
        with self._lock:
            # 先判重：窗口内相同 (order_id,side,price,qty) 视为通道重放，直接返回不改动
            if self._fill_is_duplicate(f_dedup, cutoff):
                row = self._conn.execute(
                    "SELECT * FROM real_positions WHERE ts_code = ?", (f["code"],)
                ).fetchone()
                return (dict(row) if row else None), True
            row = self._conn.execute(
                "SELECT * FROM real_positions WHERE ts_code = ?", (f["code"],)
            ).fetchone()
            if unverified:
                # 不动 real_positions：证据行（fills.side=待核对）在下方统一插入
                pass
            elif fill_side == "买入":
                uid = f.get("user_id", "")
                if row is None:
                    self._conn.execute(
                        """INSERT INTO real_positions
                             (ts_code, name, qty, cost_price, amount, highest_price, updated_at, user_id)
                            VALUES(?,?,?,?,?,?,?,?)""",
                        # 首笔建仓：成本价与最高价都用本笔成交价（没有历史价可比），
                        # amount 取回报给的成交额，user_id 决定这笔挂在哪个租户下
                        (f["code"], f.get("name", ""), f.get("qty", 0), f.get("price", 0.0),
                         f.get("amount", 0.0), f.get("price", 0.0), f.get("traded_at", ""), uid),
                    )
                else:
                    old_qty, old_cost = row["qty"], row["cost_price"]
                    new_qty = old_qty + f["qty"]
                    new_cost = (old_qty * old_cost + f["qty"] * f["price"]) / new_qty
                    highest = max(row["highest_price"], f["price"])
                    self._conn.execute(
                        """UPDATE real_positions
                            SET qty=?, cost_price=?, amount=?, highest_price=?, updated_at=?, user_id=?
                            WHERE ts_code=?""",
                        # 实参对齐 SET 子句：qty=加仓后总量，cost_price=按数量加权的
                        # 新成本，amount 用最新成交额，highest_price 单调不回退
                        (new_qty, new_cost, new_qty * f["price"], highest, f.get("traded_at", ""), uid, f["code"]),
                    )
            else:
                if row is None:
                    # §SELLFILL-DECOUPLE（2026-10-06 修复批 波 2 / P1-B）记账与成本核算解耦。
                    # 旧实现在这里 `return None, False`，而这个 return 位于下方 INSERT INTO fills
                    # **之前** ⇒「查不到持仓行」的卖出成交在网关账本上根本不存在——不是"成本算不出"，
                    # 是"流水没落"。触发条件不需要任何异常：重启后持仓空窗、柜台侧手动卖过而本地无行、
                    # 交割单补记路径。下游三条腿全指望这行流水：
                    #   · Go /settlement 三方对账——券商有、本地 fills 缺 ⇒ 资金事实悬空，而且这条
                    #     系统性缺行会把真差异淹没在同一条噪声里（对账变成"每次都有一堆差"）；
                    #   · SumSellFilledAmountByDay——少算回款 ⇒ 当日预算被占满后无法释放
                    #     （与 09-22 那笔"卖出记成买入 → 回款 0 → 预算占满"错账同族后果）；
                    #   · 已实现盈亏/胜率——行都不在，连"该不该计"都问不到。
                    # 现在持仓缺行只影响「本笔不动持仓账」这一件事（不建空仓行、不写幽灵成本），
                    # 流水照落。成本不可知态**不写 0、也不加第二本成本账**：fills 表本来就没有成本列，
                    # 成本的可知性由持仓行决定而不是由流水决定（Go 侧 costBasisFor＝无持仓且无当日
                    # 买入 ⇒ 该笔 fail-open 不计入 TodayRealizedPnl，这条口径一字未动）。把"没有成本"
                    # 翻译成一个 0 值字段＝下游把 0 当真实成本，比缺失更坏。
                    # English: journal the sell fill unconditionally — a missing position row now only
                    # means "don't mutate the position book", it no longer swallows the trade ledger.
                    # Cost stays unknowable-by-absence: there is no cost column to fake with 0, and the
                    # Go reader already fails open when cost is unanswerable.
                    log.warning("[store] §SELLFILL-DECOUPLE 卖出成交无底仓：流水照落、持仓不动 "
                                "code=%s qty=%s price=%s trade_id=%s",
                                f.get("code", ""), f.get("qty", 0), f.get("price", 0.0),
                                str(f.get("trade_id", "") or "") or "-")
                else:
                    remain = row["qty"] - f["qty"]
                    if remain <= 0:
                        self._conn.execute(
                            "DELETE FROM real_positions WHERE ts_code = ?", (f["code"],)
                        )
                    else:
                        self._conn.execute(
                            """UPDATE real_positions SET qty=?, amount=?, updated_at=?, user_id=?
                                WHERE ts_code=?""",
                            (remain, remain * f["price"], f.get("traded_at", ""), f.get("user_id", ""), f["code"]),
                        )
            # §P2-FEE 20260918：费用腿随成交同笔入账（回报缺费用字段时落 0，兼容旧通道）
            self._conn.execute(
                """INSERT INTO fills(order_id, code, side, price, qty, amount, traded_at, signal_id, user_id, trade_id, fee, stamp_tax)
                    VALUES(?,?,?,?,?,?,?,?,?,?,?,?)""",
                # 成交流水实参：side 用归一化后的 fill_side（"买入"/"卖出"，与量仔口径
                # 一致而非通道原值），trade_id 缺失落空串（旧通道无此字段，不参与判重）
                (f.get("order_id", ""), f["code"], fill_side, f["price"], f["qty"],
                 f.get("amount", 0.0), f.get("traded_at", ""), f.get("signal_id", ""), f.get("user_id", ""),
                 str(f.get("trade_id", "") or ""),
                 float(f.get("fee") or 0.0), float(f.get("stamp_tax") or 0.0)),
            )
            self._conn.commit()
            cur = self._conn.execute(
                "SELECT * FROM real_positions WHERE ts_code = ?", (f["code"],)
            )
            row = cur.fetchone()
            return (dict(row) if row else None), False

    def list_positions(self):
        """返回全部持仓（按市值降序）。返回 [{ts_code,name,qty,cost_price,amount,...}] 字典列表。

        供 /state 查询与对账使用；纯读操作，持 RLock 保证并发安全。可能返回空列表
        （未连接/无持仓——调用方必须按不可信快照处理）。English: returns all positions
        ordered by amount descending, for /state queries and reconciliation.
        """
        with self._lock:
            cur = self._conn.execute(
                "SELECT * FROM real_positions ORDER BY amount DESC"
            )
            return [dict(r) for r in cur.fetchall()]

    def reconcile_positions(self, positions):
        """全量对账：upsert 全部 + 删除不在集合内的持仓。返回新持仓数量。

        注意：空集合的删除语义由调用方（handler.on_positions）守卫——连续空快照才接受清空。
        """
        # 收集本次对账中的全部 ts_code，作为“应保留”集合
        codes = set()
        with self._lock:
            for p in positions:
                codes.add(p["ts_code"])
                # 逐条 upsert 持仓
                self.upsert_position(p)
            placeholders = ",".join("?" * len(codes))
            if placeholders:
                self._conn.execute(
                    "DELETE FROM real_positions WHERE ts_code NOT IN (%s)" % placeholders,
                    tuple(codes),
                )
            else:
                self._conn.execute("DELETE FROM real_positions")
            self._conn.commit()
        return len(codes)

    def settlement_trades(self, day):
        """§P0-1a（2026-09-15）按交易日查当日全部成交，供 GET /settlement 三方对账装配。

        day 为北京时 `YYYY-MM-DD`（fills.traded_at 落库口径 `_now_cn()` 即该前缀）。
        返回 [{ts_code,side,price,qty,amount,order_id,traded_at,serial,signal_id,fee,stamp_tax}]；
        serial 用 §G1 唯一成交编号 trade_id（真实网关的成交流水号，此前从不产出 serial
        导致 Go 侧对账关联键塌缩——见 docs/UAT_20260915_FINDINGS.md P0-1）。
        §UAT-FIX 20260918（P2-FEE）：fee/stamp_tax 自 fills 列尽力输出（回报通道未带费用时为 0，
        与旧"费用腿恒 0"口径一致，不构成回归）。
        English: §P0-1a — lists the day's fills for the settlement reconciliation endpoint,
        exposing trade_id as the broker serial and the best-effort fee/stamp_tax columns.
        """
        # 锁内一次性查当日全量：对账端点调用频度低（盘后），一致性优先于并发吞吐。
        # COALESCE 兜底旧格式回报落库时 fee/stamp_tax 为 NULL 的行。
        with self._lock:
            cur = self._conn.execute(
                "SELECT order_id, code, side, price, qty, amount, traded_at, signal_id, trade_id, "
                "COALESCE(fee,0) AS fee, COALESCE(stamp_tax,0) AS stamp_tax "
                "FROM fills WHERE substr(traded_at,1,10) = ? ORDER BY traded_at, order_id",
                (day,),
            )
            out = []
            for r in cur.fetchall():
                out.append({
                    "ts_code": r["code"], "side": r["side"], "price": r["price"],
                    "qty": r["qty"], "amount": r["amount"],
                    "order_id": r["order_id"] or "", "traded_at": r["traded_at"] or "",
                    "serial": r["trade_id"] or "", "signal_id": r["signal_id"] or "",
                    "fee": r["fee"] or 0.0, "stamp_tax": r["stamp_tax"] or 0.0,
                })
            return out

    def close(self):
        """关闭 SQLite 连接（进程退出时调用）。"""
        with self._lock:
            self._conn.close()

    # ── §ROBUST 持久化 outbox（回报队列）──
    # 事件先落库再发送：进程崩溃/重启后由 sender 续发，杜绝内存队列丢回报。
    # fills 表幂等 + 首尔 ApplyRealFill 幂等兜底，重发安全（重复投递被唯一键拦截）。

    def outbox_enqueue(self, payload):
        """回报事件入队，返回行 id。payload 为可 JSON 序列化 dict。"""
        with self._lock:
            cur = self._conn.execute(
                "INSERT INTO outbox(payload, created_at) VALUES(?,?)",
                (json.dumps(payload, ensure_ascii=False, default=json_default),
                 _now_cn()))  # §TZ 统一显式北京时区，不再裸 strftime 贴假 +08:00
            self._conn.commit()
            return cur.lastrowid

    def outbox_oldest(self):
        """取最旧一条待发回报。返回 (id, payload) 或 None（队空）。坏行返回 (id, None)。"""
        with self._lock:
            row = self._conn.execute(
                "SELECT id, payload FROM outbox ORDER BY id LIMIT 1").fetchone()
            if row is None:
                return None
            try:
                return row["id"], json.loads(row["payload"])
            except ValueError:
                return row["id"], None

    @staticmethod
    def outbox_event_key(payload):
        """回报事件稳定幂等键：(type, trade_id/order_id, code, account)。"""
        if not isinstance(payload, dict) or payload.get("type") != "trade":
            return ""
        ident = str(payload.get("trade_id") or payload.get("order_id") or "").strip()
        code = str(payload.get("code") or "").strip()
        uid = str(payload.get("user_id") or "").strip()
        if not ident or not code:
            return ""
        return "trade:%s:%s:%s" % (ident, code, uid)

    def outbox_delete(self, oid):
        """发送成功后出队；同事务记入已发事件键墓碑（§P1-FILL-OUTBOX-DUAL-WRITE）。"""
        with self._lock:
            row = self._conn.execute("SELECT payload FROM outbox WHERE id=?", (oid,)).fetchone()
            self._conn.execute("DELETE FROM outbox WHERE id=?", (oid,))
            if row is not None:
                try:
                    key = self.outbox_event_key(json.loads(row["payload"]))
                except (ValueError, TypeError):
                    key = ""
                if key:
                    self._conn.execute(
                        "INSERT OR IGNORE INTO outbox_sent_events(event_key, created_at) VALUES(?,?)",
                        (key, _now_cn()))
            self._conn.commit()

    def repair_trade_outbox(self, ev):
        """重复成交重放时修补丢失的 outbox：已排队/已发则 False，否则补排并返回 True。

        §P1-FILL-OUTBOX-DUAL-WRITE：fill commit 与 outbox_enqueue 之间崩溃时本地账已成事实，
        桥重报同一 DEAL 会被 apply_fill 判重丢弃而永久失去上行事件。这里以稳定事件键
        同时查待发 outbox 与已发墓碑；两者皆无才补排，绝不重复计仓或重复上报。
        """
        payload = {"type": "trade", **ev}
        key = self.outbox_event_key(payload)
        if not key:
            return False
        with self._lock:
            if self._conn.execute(
                    "SELECT 1 FROM outbox_sent_events WHERE event_key=?", (key,)).fetchone():
                return False
            for row in self._conn.execute("SELECT payload FROM outbox"):
                try:
                    if self.outbox_event_key(json.loads(row["payload"])) == key:
                        return False
                except (ValueError, TypeError):
                    continue
            self._conn.execute(
                "INSERT INTO outbox(payload, created_at) VALUES(?,?)",
                (json.dumps(payload, ensure_ascii=False, default=json_default), _now_cn()))
            self._conn.commit()
            return True

    def outbox_dead_enqueue(self, payload, reason):
        """§P1-8（2026-09-15）死信留痕：被首尔永久拒绝（4xx）的回报移入 outbox_dead。

        毒丸防护：首尔 /api/qmt/report 对非法方向/未知 type 返回 400（永久性拒绝），
        旧实现一律无限重试 → 单条毒丸永久卡死 FIFO 队首，阻塞后续全部回报。
        现按状态码分流：永久 4xx 落死信表（payload + reason 留痕供人工排查）继续消费。
        English: §P1-8 — permanently-rejected (4xx) reports are moved to the dead-letter table
        with the failure reason instead of blocking the FIFO head forever.
        """
        with self._lock:
            self._conn.execute(
                "INSERT INTO outbox_dead(payload, reason, created_at) VALUES(?,?,?)",
                (json.dumps(payload, ensure_ascii=False, default=json_default), reason,
                 _now_cn()))  # §TZ 统一显式北京时区
            self._conn.commit()

    def outbox_trim(self, cap):
        """按"保留最新 cap 行"删最旧，返回删除条数。
        ⚠ §0926E2E-W2D（2026-09-26）：运行时 _push 溢出路径**不再调用本方法**（旧"自动删最旧"
        会静默销毁最早的成交回报）。唯一合法调用方＝人工 CLI outbox_admin.py（带 --yes）。
        cap=20000 约两周量（positions 每 60s 一条）。English: keeps newest `cap` rows,
        deletes oldest; manual CLI only since §0926E2E-W2D."""
        with self._lock:
            n = self._conn.execute("SELECT COUNT(*) AS c FROM outbox").fetchone()["c"]
            if n <= cap:
                return 0
            self._conn.execute(
                "DELETE FROM outbox WHERE id IN "
                "(SELECT id FROM outbox ORDER BY id LIMIT ?)", (n - cap,))
            self._conn.commit()
            return n - cap

    def outbox_count(self):
        """返回 outbox 当前待发条数（用于 sender 空队列等待判断）。"""
        with self._lock:
            return self._conn.execute("SELECT COUNT(*) AS c FROM outbox").fetchone()["c"]

    # ── §QMT-DUAL 派发队列（QueuedBroker 兜底路径）──
    # 量仔 /order 在此入队，QMT 客户端内置策略桥（qmt_bridge.py）经 /dispatch/pending
    # 取单执行、/dispatch/result 回报；网关把结果按现有 handler 协议推量仔，契约不变。

    def dispatch_enqueue_order(self, req, user_id=""):
        """把一笔待执行单写入派发队列，返回 "seq:<id>" 不透明引用。

        §CLAIMRELEASE（2026-09-22 晚批 N-8）幂等口径修正 —— 旧 docstring 写「幂等由上层
        ids.claim（orders.signal_id UNIQUE）保证」，而那句话在 N-8 里被证实**不成立**：
        上层那道防线可以在「已入队 + settle 失败」这一路被 _release_order_claim 拆掉，
        拆掉后 Go 侧的有限重试（次数 = 重试配置 + 1）会再次走到这里，同 signal_id
        第二笔入队 = 双卖/双买。
        现在本函数自带纵深防线（不依赖调用方是否遗留占位），两道都在 **DB 层**：
          ① 写入语句本身是 `INSERT … SELECT … WHERE NOT EXISTS(同 sid 的在途 order 行)`——
             判重与写入是同一条 SQL，SQLite 单写者语义下不存在"读了没有→写之前被别人插了"的
             窗口（旧写法是先 SELECT 再 INSERT 的 check-then-write，进程内的 _lock 挡不住
             同库第二个连接）；影响 0 行即代表被拦，直接抛可识别异常；
          ② 部分唯一索引 idx_dispatch_signal_active（见 _ensure_dispatch_signal_guard）：
             在 ① 之外再钉一层约束，即使未来新增别的入队路径绕过 ① 也写不进去。
        两者命中都抛 DispatchDuplicateSignal（可识别异常，不是裸 sqlite3 报错），
        由 gateway._do_order 的 except 分支写清日志并回 500/拒单。
        索引建立失败时（老库存量重复行）self.dispatch_signal_guard=False，
        此时 ① 仍然完整生效（它是 SQL，不依赖索引）——启动日志会 error 留痕，
        /admin/status 的 dispatch_signal_guard 字段可见，须人工清重后重启。
        English: §CLAIMRELEASE — the enqueue enforces its own idempotency in SQL
        (conditional insert + partial unique index) instead of trusting the upper-layer
        claim, whose placeholder was provably releasable on the settle-failure path.
        """
        sid = str(req.get("signal_id", "") or "")
        in_flight_sql = ("SELECT 1 FROM dispatch WHERE kind = 'order' AND signal_id = ? "
                         "AND status IN ('pending','inflight')")
        with self._lock:
            try:
                if sid:
                    # 防线①：带 NOT EXISTS 的条件写入——判重与插入同一语句，无 check-then-write 窗口
                    cur = self._conn.execute(
                        """INSERT INTO dispatch(seq, signal_id, kind, code, side, price_type,
                                                price, qty, strategy, status, created_at, valid_until, user_id)
                           SELECT ?,?,?,?,?,?,?,?,?, 'pending', ?, ?, ?
                           WHERE NOT EXISTS (""" + in_flight_sql + """)""",
                        # 实参顺序与上面列名一一对应：seq 先落空串（拿到 rowid 后回填
                        # "seq:<id>"），status 固定 'pending' 由 SQL 常量给出，不进参数；
                        # 末尾一个 ? 给 NOT EXISTS 子查询的 signal_id
                        ("", sid, "order", req.get("code", ""),
                         req.get("side", ""), req.get("price_type", ""),
                         float(req.get("price", 0) or 0), int(req.get("qty", 0) or 0),
                         req.get("strategy", ""), req.get("created_at", "") or _now_cn(),
                         str(req.get("valid_until", "") or ""),
                         user_id, sid))
                    if cur.rowcount == 0:
                        # 同 sid 已有在途 order 行：一笔都没写进去（条件分支为假）
                        self._conn.rollback()
                        raise DispatchDuplicateSignal(
                            "signal_id %s 已有在途派发单（pending/inflight），拒绝重复入队（§CLAIMRELEASE）"
                            % sid)
                else:
                    # 无 signal_id 的派发行（运维/历史路径）：不参与幂等判定，按原语义直接入队
                    cur = self._conn.execute(
                        """INSERT INTO dispatch(seq, signal_id, kind, code, side, price_type,
                                                price, qty, strategy, status, created_at, valid_until, user_id)
                           VALUES(?,?,?,?,?,?,?,?,?, 'pending', ?, ?, ?)""",
                        ("", sid, "order", req.get("code", ""),
                         req.get("side", ""), req.get("price_type", ""),
                         float(req.get("price", 0) or 0), int(req.get("qty", 0) or 0),
                         req.get("strategy", ""), req.get("created_at", "") or _now_cn(),
                         str(req.get("valid_until", "") or ""), user_id))
            except sqlite3.IntegrityError as e:
                # 防线②：条件写入绕过去了（并发/旁路路径）→ 由部分唯一索引拦下，翻译成可识别异常。
                # 注意 seq 列的 UNIQUE 也可能抛 IntegrityError，但 seq 是先插空串再回填，
                # 空串只有一条、回填值由 rowid 派生恒唯一，故这里归因为 signal_id 重复。
                self._conn.rollback()
                raise DispatchDuplicateSignal(
                    "signal_id %s 重复入队被派发队列唯一索引拦下（§CLAIMRELEASE）：%s" % (sid, e)) from e
            rowid = cur.lastrowid
            seq = "seq:%d" % rowid
            self._conn.execute("UPDATE dispatch SET seq=? WHERE id=?", (seq, rowid))
            self._conn.commit()
            return seq

    def dispatch_enqueue_cancel(self, order_ref, exchange_order_id, signal_id="",
                                code="", side="", user_id=""):
        """写入撤单请求，返回 "seq:<id>" 引用。

        :param exchange_order_id: 要撤的交易所委托号（QueuedBroker 已解析，缺省则不可撤）。
        """
        with self._lock:
            cur = self._conn.execute(
                """INSERT INTO dispatch(seq, signal_id, kind, code, side, order_id,
                                        status, created_at, user_id)
                   VALUES(?,?,?,?,?,?, 'pending', ?, ?)""",
                ("", signal_id, "cancel", code, side, exchange_order_id, _now_cn(), user_id))
            rowid = cur.lastrowid
            seq = "seq:%d" % rowid
            self._conn.execute("UPDATE dispatch SET seq=? WHERE id=?", (seq, rowid))
            self._conn.commit()
            return seq

    def dispatch_enqueue_diag(self, signal_id="", user_id=""):
        """运维诊断项：让桥对交易明细表做一次原始 dump（无 code/qty 语义）。"""
        with self._lock:
            cur = self._conn.execute(
                """INSERT INTO dispatch(seq, signal_id, kind, status, created_at, user_id)
                   VALUES(?,?,?,?, ?, ?)""",
                ("", str(signal_id or ("DIAG-%d" % int(time.time()))), "diag",
                 "pending", _now_cn(), user_id))
            rowid = cur.lastrowid
            seq = "seq:%d" % rowid
            self._conn.execute("UPDATE dispatch SET seq=? WHERE id=?", (seq, rowid))
            self._conn.commit()
            return seq

    def dispatch_get(self, seq):
        """按 seq 查派发项（含结果）。不存在返回 None。"""
        with self._lock:
            cur = self._conn.execute("SELECT * FROM dispatch WHERE seq = ?", (seq,))
            row = cur.fetchone()
            return dict(row) if row else None

    def dispatch_by_order_id(self, exchange_order_id):
        """按交易所委托号反查派发项（桥回报成交归因用）。"""
        with self._lock:
            cur = self._conn.execute(
                "SELECT * FROM dispatch WHERE order_id = ? ORDER BY id DESC LIMIT 1",
                (str(exchange_order_id),))
            row = cur.fetchone()
            return dict(row) if row else None

    def dispatch_by_signal_prefix(self, prefix, code, day):
        """§SIGID-TRUNC 第四级归因：按 signal_id **前缀** 反查派发项（柜台只回 24 字符的
        线上传值，精确查必落空）。

        为什么前缀查不能像精确查那样"取最新一条"就完事：signal_id 是 25 字符
        （`buy:603468:fac_1:20260922`），被柜台截到 24 后**跨日会塌成同一个前缀**
        （`buy:603468:fac_1:2026092`，09-22 与 09-23 相同）。所以比对用 substr 而不是 LIKE
        （signal_id 里的 `_` 在 LIKE 里是单字符通配，会把 `fac_1` 与 `fail` 混为一谈），
        并在已知 code/day 时各加一条等值约束把候选面收窄到"同代码同交易日"。
        即便约束都满足，仍可能多行（同一信号重试换占位单号）：只有当候选行的
        (signal_id, side, code) 完全一致时才认最新一条——一致即归因无歧义；不一致则返回
        `ambiguous` 标记（由调用方 log 留痕、不猜），歧义本身也说明归因链有更深的问题。
        English: prefix lookup that repairs a counter-truncated signal reference. The candidate
        set is narrowed by code/day when they are known, and attribution is only accepted when all
        candidates agree on signal_id/side/code — ambiguity is reported, never guessed away.
        """
        if not prefix:
            return None, "empty"
        # 约束按需拼装：code/day 为空时**不加**该条 WHERE（而不是拿去等值比较——派发项的
        # code/日期非空，空值等值必落空，等于把一次本可归因的成交白白推回待核对通道）。
        # 安全性由后面的 (signal_id, side, code) 一致性检查兜住：少了日期约束时，跨日的
        # 两个真 signal_id 必然不相等 ⇒ 直接判 ambiguous，不猜。
        sql = ["kind = 'order'", "substr(signal_id, 1, length(?)) = ?"]
        args = [prefix, prefix]
        if code:
            sql.append("code = ?")
            args.append(str(code))
        if day:
            sql.append("substr(created_at, 1, 10) = ?")
            args.append(str(day))
        with self._lock:
            cur = self._conn.execute(
                "SELECT * FROM dispatch WHERE " + " AND ".join(sql) + " ORDER BY id DESC LIMIT 5",
                tuple(args))
            rows = [dict(r) for r in cur.fetchall()]
        if not rows:
            return None, "miss"
        if len({(r.get("signal_id", ""), r.get("side", ""), r.get("code", "")) for r in rows}) > 1:
            return None, "ambiguous"
        return rows[0], "ok"

    def dispatch_by_signal_id(self, signal_id):
        """按 signal_id 反查派发项（§P0 2026-09-18 方向权威化用）。

        为什么需要它：成交回报里 order_id 未必是交易所委托号——文件桥/xt 路径在 remark
        （即 signal_id）非空时会把 order_id 直接填成 remark，此时按委托号反查必然落空；
        signal_id 是本端下单时自己写入派发项的键，命中即说明「这笔成交是本端派的单」，
        其方向以派发项为准（零推断）。取最新一条（同 signal_id 因重试轮换占位单号可能多行）。
        English: §P0 — lookup by signal_id, needed because the fill's order_id field may carry
        the remark (signal_id) rather than the exchange order id, which makes the by-order-id
        lookup miss and silently voids the authoritative-side override.
        """
        if not signal_id:
            return None
        with self._lock:
            cur = self._conn.execute(
                "SELECT * FROM dispatch WHERE signal_id = ? ORDER BY id DESC LIMIT 1",
                (str(signal_id),))
            row = cur.fetchone()
            return dict(row) if row else None

    def dispatch_pending(self, limit=50):
        """原子取出 pending 派发项并标记 inflight（桥取单，防并发双执行）。返回 dict 列表。

        §M16：转 inflight 同时落 inflight_at 取单时刻——收割龄以「被取走的时间」计，
        而非入队时间（在 pending 排到阈值附近才被取走的单不该立刻被收割）。

        适用面（§P2-G 明确划线）：**只有"取走即交付"的通道能用它**——HTTP
        /dispatch/pending 把行放进响应体的同一刻就把单交给了对方，翻状态是对的。
        file 桥不是这种通道（它是"先写文件，写成功了才算交付"），必须走
        dispatch_pending_peek + dispatch_mark_inflight 两段式；沿用本函数就等于
        "写文件失败 = 丢单"（2026-10-05 审计 P2-G 的成因，细则见
        gateway._file_bridge_push_pending 头注释）。
        """
        with self._lock:
            rows = self._conn.execute(
                "SELECT * FROM dispatch WHERE status = 'pending' ORDER BY id LIMIT ?",
                (limit,)).fetchall()
            now = _now_cn()
            for r in rows:
                self._conn.execute(
                    "UPDATE dispatch SET status = 'inflight', inflight_at = ? WHERE id = ?",
                    (now, r["id"]))
            self._conn.commit()
            return [dict(r) for r in rows]

    def dispatch_pending_peek(self, limit=50):
        """只读取出 pending 派发项（**不改状态**）。§P2-G（2026-10-06 修复批 波 5）。

        与 dispatch_pending 的唯一区别就是不落 inflight，专供 file 桥
        「先把命令文件写成功、再翻状态」的顺序翻转：写文件失败时这些行仍是 pending，
        下一轮照常再推（旧顺序取单即翻 inflight ⇒ 写失败等于丢单，且 inflight
        要等 §M16 收割线（默认数十分钟）才判废，期间桥完全看不到这张单）。

        代价（如实记录）：peek 与 mark 之间不是同一临界区，若同期还有别的消费者走
        dispatch_pending（HTTP /dispatch/pending），理论上可能被两边各取一次。现网
        file 桥与 HTTP 桥是 bridge_mode 二选一、同一 store 只有一个消费者循环，
        而"写失败丢单"是每次写盘异常都会发生的确定性损失，"双消费者并发"是需要
        同时开两条下发通道才会出现的假设风险 ⇒ 取向是消除确定损失。
        English: read-only pending rows (no status flip) for the file bridge's
        write-then-mark ordering.
        """
        with self._lock:
            rows = self._conn.execute(
                "SELECT * FROM dispatch WHERE status = 'pending' ORDER BY id LIMIT ?",
                (limit,)).fetchall()
            return [dict(r) for r in rows]

    def dispatch_mark_inflight(self, seqs):
        """把指定 seq 的**仍为 pending** 行翻成 inflight 并落 inflight_at（§P2-G 第二腿）。

        只翻 status='pending' 的行：并发下若该行已被别的消费者取走（inflight/done），
        这里不会把它拖回 inflight，也不会覆盖别人的取单时刻。返回真正翻动的行数，
        调用方据此判断"这次写盘是否对应了状态推进"。seqs 为空时直接返回 0（不动事务）。
        English: flip the given seqs from pending to inflight (only rows still pending),
        returning how many rows actually moved.
        """
        ids = [str(s) for s in (seqs or []) if str(s) != ""]
        if not ids:
            return 0
        with self._lock:
            now = _now_cn()
            moved = 0
            for seq in ids:
                cur = self._conn.execute(
                    "UPDATE dispatch SET status = 'inflight', inflight_at = ? "
                    "WHERE seq = ? AND status = 'pending'",
                    (now, seq))
                moved += cur.rowcount or 0
            self._conn.commit()
            return moved

    def dispatch_inflight(self, limit=50):
        """inflight（已派发未结算）派发项快照（不改状态）。§2026-09-14 演练③：
        file 桥空推时把 cmd 文件同步为「仅 inflight」，done 残留即清，
        杜绝桥重启重放老单（重复下单），同时保留桥掉线期间未消费单的续跑能力。
        English: read-only inflight snapshot for cmd-file reconciliation.
        """
        with self._lock:
            rows = self._conn.execute(
                "SELECT * FROM dispatch WHERE status = 'inflight' ORDER BY id LIMIT ?",
                (limit,)).fetchall()
            return [dict(r) for r in rows]

    def dispatch_reap_stale_inflight(self, max_age_sec, reason="inflight 超时未回报，网关收割"):
        """§M16（2026-09-22）：收割超龄 inflight 派发项——inflight 永挂的兜底闭环。

        背景：/dispatch/pending 取单即置 inflight，此后完全依赖桥回报结算。HTTP 桥
        不识别 diag kind、unknown kind 只 warn 不回执、桥崩溃/重启丢回执——该行就永久
        停在 inflight：dispatch_stats 只增不减，orders 侧「已报」无人推进（与 §R4-1
        撤单闭环对真实委托的覆盖不对称）。此处把「取单时刻（inflight_at，老行回退
        created_at）超过 max_age_sec 仍未结算」的行统一判废落 done：
          - 不回 pending：桥可能已真实下单，重新排队 = 重复真实下单（策略桥 :989 同论），
            安全侧判废留痕，由人工/对账兜底；
          - result 落 {ok:false, err:reason, reaped:true}，与桥负回执同构，
            orders 回写「已废」由网关侧（gateway._reap_dispatch_inflight）完成。
        max_age_sec<=0 视为不收割（阈值置 0，一条不删）。返回被收割行的结算前快照列表。
        English: §M16 — reaps dispatch rows stuck in inflight past the timeout and settles
        them as rejected (never re-queued, since the bridge may already have ordered).
        """
        import time as _time  # noqa: PLC0415
        # 收割线：inflight 行 updated_at 早于 (now - max_age_sec) 即视为卡死；max_age_sec≤0 时阈值取 0（不收割）。
        threshold = (_time.time() - max_age_sec) if max_age_sec > 0 else 0
        with self._lock:
            rows = self._conn.execute(
                "SELECT * FROM dispatch WHERE status = 'inflight' "
                "AND COALESCE(NULLIF(inflight_at, ''), created_at) <> '' "
                "AND CAST(strftime('%s', COALESCE(NULLIF(inflight_at, ''), created_at)) AS INTEGER) < ?",
                (threshold,),
            ).fetchall()
            if not rows:
                return []
            for r in rows:
                merged = {}
                if r["result"]:
                    try:
                        merged.update(json.loads(r["result"]))
                    except ValueError:  # noqa: BLE001 — 脏 result 行直接覆盖
                        pass
                merged.update({"ok": False, "err": reason, "reaped": True})
                self._conn.execute(
                    "UPDATE dispatch SET status='done', result=? WHERE id=?",
                    (json.dumps(merged, ensure_ascii=False, default=json_default), r["id"]))
            self._conn.commit()
            return [dict(r) for r in rows]

    def dispatch_reap_stale_pending(self, max_age_sec, reason="pending 超时未下发，网关收割"):
        """§MANUAL-SYNC（2026-10-28）：收割从未被桥取走的 pending 派发项。

        缺陷：运行期只收割 inflight（§M16），`pending` 行没有任何超时出口——命令文件
        连续写失败（§P2-G）或桥长期离线时，这些单永远停在 pending，同 signal_id 的
        重试在 dispatch_enqueue_order 的 NOT EXISTS 判重上恒得 500，表现为「前端有单、
        券商没有、新买入发不下去」。此处按 created_at 超龄把它们判 done（不重排，
        绝不回到 pending），由网关调用方回写量仔「发送失败」（柜台确无此单）。
        返回被收割行的结算前快照列表。max_age_sec<=0 表示关闭。
        English: reaps dispatch rows stuck in `pending` (never consumed by the bridge);
        they are settled as failed, never re-queued, so the same signal can be retried
        and the stuck "accepted but the broker never saw it" row stops hanging.
        """
        import time as _time  # noqa: PLC0415
        # 收割线：created_at 早于 (now − max_age_sec) 的 pending 行才算卡死；<=0 时阈值取 0（一条不删）。
        # 用现网时钟而非本机时钟：部署机与网关机可能不同步，牌期/龄判据必须同源。
        threshold = (_time.time() - max_age_sec) if max_age_sec > 0 else 0
        with self._lock:
            rows = self._conn.execute(
                "SELECT * FROM dispatch WHERE status = 'pending' "
                "AND created_at <> '' "
                "AND CAST(strftime('%s', created_at) AS INTEGER) < ?",
                (threshold,),
            ).fetchall()
            if not rows:
                return []
            for r in rows:
                merged = {}
                if r["result"]:
                    try:
                        merged.update(json.loads(r["result"]))
                    except ValueError:  # noqa: BLE001 — 脏 result 行直接覆盖
                        pass
                merged.update({"ok": False, "err": reason, "reaped": True})
                self._conn.execute(
                    "UPDATE dispatch SET status='done', result=? WHERE id=?",
                    (json.dumps(merged, ensure_ascii=False, default=json_default), r["id"]))
            self._conn.commit()
            return [dict(r) for r in rows]

    def dispatch_set_result(self, seq, result):
        """结算派发项：status=done，result 合并写回，交易所委托号回填 order_id 列。"""
        with self._lock:
            row = self._conn.execute("SELECT * FROM dispatch WHERE seq = ?", (seq,)).fetchone()
            if row is None:
                return None
            merged = {}
            if row["result"]:
                try:
                    merged.update(json.loads(row["result"]))
                except ValueError:  # noqa: BLE001 — 脏 result 行直接覆盖
                    pass
            merged.update(result)
            oid = str(merged.get("order_id", "") or row["order_id"] or "")
            self._conn.execute(
                "UPDATE dispatch SET status='done', result=?, order_id=? WHERE id=?",
                (json.dumps(merged, ensure_ascii=False, default=json_default), oid, row["id"]))
            self._conn.commit()
            return dict(row)

    def dispatch_stats(self):
        """派发队列统计（/admin/status 观察用）：pending/inflight/done 计数。"""
        with self._lock:
            rows = self._conn.execute(
                "SELECT status, COUNT(*) AS c FROM dispatch GROUP BY status").fetchall()
            return {r["status"]: r["c"] for r in rows}

    # ── §QMT-DUAL 桥状态（心跳 + 快照）──

    def bridge_heartbeat(self):
        """桥心跳落库（epoch 秒，驱动 QueuedBroker.is_connected 新鲜度判定）。"""
        with self._lock:
            self._bridge_set("last_heartbeat", str(time.time()))

    def bridge_connected(self, timeout_sec):
        """桥是否在线：last_heartbeat 距今 ≤ timeout_sec。"""
        with self._lock:
            row = self._conn.execute(
                "SELECT value FROM bridge_state WHERE key='last_heartbeat'").fetchone()
            if row is None:
                return False
            try:
                ts = float(row["value"])
            except (TypeError, ValueError):  # noqa: BLE001
                return False
            return (time.time() - ts) <= float(timeout_sec or 0)

    def bridge_snapshot_set(self, key, value):
        """写桥快照（如 positions/asset 最新一次）。value 为可 JSON 序列化对象。"""
        with self._lock:
            self._bridge_set(key, json.dumps(value, ensure_ascii=False, default=json_default))

    def bridge_snapshot_get(self, key, default=None):
        """读桥快照；不存在/解析失败返回 default。"""
        with self._lock:
            row = self._conn.execute(
                "SELECT value FROM bridge_state WHERE key=?", (key,)).fetchone()
            if row is None:
                return default
            try:
                return json.loads(row["value"])
            except ValueError:  # noqa: BLE001
                return default

    def _bridge_set(self, key, value):
        """桥状态 upsert（调用方须持 _lock）。"""
        self._conn.execute(
            "INSERT INTO bridge_state(key, value, updated_at) VALUES(?,?,?) "
            "ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at",
            (key, value, _now_cn()))
        self._conn.commit()


def _now_cn():
    """返回当前北京时间 ISO 时间戳（东八区），如 "2026-09-01T09:30:00+08:00"。

    用于订单/成交时间落库的统一口径，保证本机（广州）时区语义一致。
    English: returns the current Beijing-time ISO timestamp for consistent order/fill timestamps.

    §TZ（2026-09-22 修复批，LOW「strftime 假 +08:00」根治）：旧实现用**本机钟面**的
    strftime 直接拼出带 +08:00 后缀的字符串 —— 展开的是本地墙钟却硬贴东八区标签，
    部署到非北京时区机器（如首尔 UAT/迁移机）即产出偏移造假的时间串。
    现改为显式北京时区（CN_TZ=UTC+8 定区，不依赖本机 TZ 与 tzdata）取值后再格式化，
    钟面与标签恒一致；本函数是全网关落库时间串的唯一收敛点（§M16 风格的延续）。
    """
    return datetime.now(CN_TZ).strftime("%Y-%m-%dT%H:%M:%S+08:00")


def json_default(o):
    """sqlite3.Row → dict 序列化兜底。"""
    if isinstance(o, sqlite3.Row):
        return dict(o)
    raise TypeError("not JSON serializable")


def to_json(obj):
    """将账本对象序列化为 JSON 字符串（ensure_ascii=False 保留中文，sqlite3.Row 走兜底）。"""
    return json.dumps(obj, ensure_ascii=False, default=json_default)
