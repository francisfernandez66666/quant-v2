// Package store — SQLite 历史数据存储层。
// manual_book.go：§2.12（2026-11-04 外脑化）「手动维护账」——桥 11-05 断后持仓/可用资金不再由柜台
// 自动上报，owner 在量仔里手工维护这一本账，量仔据此出可执行的买卖信号卡。
//
// 为什么是**新表**而不是给 real_positions / real_account 加一个 source 列（本批现场读码后的结论）：
//   - 这两张表是**硬闸的输入**，而读它们的代码不在本批改动边界内：
//     `internal/trading/controller.go` 的 `AvailableCash`（§M12-A 资金三态：按 real_account.updated_at
//     与 30 分钟窗口判新鲜，过期即 fail-close 不自动买）、`internal/risk/gate.go`（T+1 可卖量、
//     集中度、买入纪律的可用资金）、以及打分循环/收盘对账的持仓取数。
//     手动行一旦落进这两张表，**不必改任何调用方就已经把钱放了**：updated_at 就是"刚写的"，
//     三态判据立刻判成新鲜——而那个"新鲜"其实是一个人敲的数字，不是券商回报。
//     这条与 owner 2026-11-06 裁决 1（手动账喂买卖硬闸）**不冲突**：进闸走 resolver 显式选源并带
//     asof/接管两条可用性判据，靠的是"读数知道自己是谁给的"，不是靠伪造柜台回报时间戳。
//   - 加列本身不被 schemaVersion 断言拦（本包先例：can_use_qty / anchor_price / anchor_source 都是
//     惰性 ALTER，schemaVersion 恒 2，见 schema_version_bump_test.go 的 E3），
//     但"带 source 列的柜台表"要求**每一个既有读者都会判这个列**——判漏一处就是假账。
//   - 新表是**结构性**满足：硬闸的取数 SQL 一个字都不改，也不可能**读到**手动行——
//     手动值参与硬闸走的是 `ManualBookViewFor` + 上层 resolver 的**显式选源**（owner 2026-11-06 裁决 1），
//     不是靠把行灌进柜台输入表。代价是"同一账户两本账"，所以读数面必须把来源与时刻如实标出来
//     （见 ManualSourceLabel / ManualAsOf / ManualBookView）。
//   - 为什么"经 resolver 进闸"仍然要求"永不写进 real_*"：柜台为准这条判据的前提是柜台账干净。
//     手动行一旦混进去，`updated_at` 就同时可能是"刚回报"和"刚手敲"，两把尺（§M12-A 30 分钟、
//     §A1-FRESH 当前交易日）都会把后者读成前者，于是"柜台恢复后自动让位"这件事失去依据。
//
// English: a *separate* manual book rather than a source column on real_positions/real_account.
// Hard gates may still consume manual values, but only through the explicit source-selection in
// ManualBookViewFor and the engine resolver — never by writing rows into the counter tables,
// which is what keeps "counter wins" decidable at all.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
)

// ManualSourceLabel 手动账的来源标记：落库与读数面共用同一个字面量。
// 为什么不给 UI 拼字符串：这五个字是判据——前端按它决定要不要挂"柜台真值"的样式，
// 运维也按它在库里区分两本账。
const ManualSourceLabel = "manual"

// ManualAnchorSource 手动账首买锚点的来源档位（§MANUAL-ANCHOR-HIGH，2026-12-04）。
//
// 为什么**不**复用柜台那四档（first_lot / first_buy_order / cost_fallback / counter_snapshot）：
// 那四档的语义是"券商侧可证"，人敲的锚点混进去，日后任何一个 AnchorTicket 消费者
// （T 腿资格、风控线）都会把"某个人在页面上填的数"当成"柜台证据"。本档刻意不在
// store.anchorTicketSources 清单里，手动账因此天然拿不到 T 腿资格——本批也不需要。
// English: provenance for a hand-entered anchor; deliberately NOT one of the counter-proven
// sources, so a hand-typed number can never masquerade as broker evidence.
const ManualAnchorSource = "manual_entry"

// ErrInvalidManualPosition 手动行字段级校验失败的哨兵错误：**整批拒收**，语义与 §F2 的柜台快照同源。
// 为什么手动面也要整批拒收而不是跳过坏行：手敲清单出错（多一位、后缀写错）时，
// "坏行被跳过"会让页面显示成"这份账本来就少一只"，而 owner 以为已经录进去了——
// 两本账对不上时必须有一边响亮地失败。
var ErrInvalidManualPosition = errors.New("手动持仓行校验失败")

// ManualPosition 一行手动持仓（用户声称，不是柜台证据）。
type ManualPosition struct {
	TsCode    string  `json:"ts_code"`    // 6 位数字 + .SH/.SZ/.BJ（与柜台持仓同一格式判据）
	Name      string  `json:"name"`       // 股票名（可空，读数面按代码兜底）
	Qty       int     `json:"qty"`        // 持有股数（必须 >0；要清仓请把这一行从清单里删掉）
	CostPrice float64 `json:"cost_price"` // 成本价（可选，0=未填；不参与任何判定）
	// AnchorPrice 首买锚点（0=未填）。列名与 real_positions 逐字相同，语义也相同：
	// 它是止损/减仓线的分母之一，加仓**绝不改写**（§ANCHOR-FIRST 建仓即冻结）。
	AnchorPrice float64 `json:"anchor_price"`
	// HighestPrice 期间最高价（0=未填）。只增不减，由云端每轮的行情腿抬高
	// （RaiseManualPositionHigh），关掉开关就停在最后一次写到的值。
	HighestPrice float64 `json:"highest_price"`
	// AnchorSource 锚点来源（读面用）。写入侧只认 ManualAnchorSource 或空串，
	// 请求体带来的值一律被忽略（它是判据不是数据）。
	AnchorSource string `json:"anchor_source,omitempty"`
	Source       string `json:"source"`     // 恒为 ManualSourceLabel：由本包写入，调用方无权改写
	AsOf         string `json:"asof"`       // 用户声称"这份账是几点的数据"
	UpdatedAt    string `json:"updated_at"` // 服务端落库时刻（北京时间墙钟）
	// TakenOverAt §MANUAL-BOOK-UNIFY（2026-11-06 裁决 5）：柜台恢复回报的时刻。
	// 非空且 asof ≤ 它 ⇒ 这本账已被柜台接管过，下次桥断**不许**自动复活（人敲的账停在接管那一刻，
	// 而柜台已经证明自己能报数了）；行本身保留，作为"我改过哪些"的证据。
	TakenOverAt string `json:"taken_over_at,omitempty"`
	UserID      string `json:"user_id,omitempty"`
}

// ManualAccount 一行手动资金（账户级：可用资金可选填、总资产可选）。
type ManualAccount struct {
	UserID        string  `json:"user_id"`
	AvailableCash float64 `json:"available_cash"` // 可用资金（元）
	TotalAsset    float64 `json:"total_asset"`    // 总资产（元；0=未填）
	Source        string  `json:"source"`         // 恒为 ManualSourceLabel
	AsOf          string  `json:"asof"`           // 用户声称的数据时刻
	UpdatedAt     string  `json:"updated_at"`     // 服务端落库时刻
	// TakenOverAt 同 ManualPosition：柜台恢复回报的时刻（§MANUAL-BOOK-UNIFY 裁决 5）。
	TakenOverAt string `json:"taken_over_at,omitempty"`
}

// ManualFlow 一行改账流水（§MANUAL-BOOK-UNIFY 2026-11-06）。
//
// 为什么增量改账要另记流水，而不是只 UPDATE 当前值：
//  1. T+1 本地推算要扣"当日买入"，而桥断期间人工在券商 App 下的单不进 orders 表——
//     改账买入是这条链上唯一有据可查的当日增量，没有它，手动态的可卖量会算成"昨天全量"（偏松）；
//  2. 资金联动（买扣卖加）必须能从"当前值"回看到"是怎么变成这个数的"，
//     否则一次手滑改错资金只能靠猜，而两本账对不上时最需要的是过程；
//  3. 柜台接管后人工核对"我改过哪些"靠它。
//
// 按北京时间交易日 day-keyed：新交易日不复活、不累计（与 signal_decisions / t_rounds 同纪律）。
type ManualFlow struct {
	ID          int64   `json:"id"`
	UserID      string  `json:"user_id"`
	Day         string  `json:"day"`          // 北京交易日 YYYY-MM-DD
	TsCode      string  `json:"ts_code"`      // set_cash 时为空串
	Op          string  `json:"op"`           // new|add|reduce|tp|close|set_cash
	Side        string  `json:"side"`         // 买入|卖出|资金
	Qty         int     `json:"qty"`          // 本笔数量（资金笔为 0）
	Price       float64 `json:"price"`        // 本笔成交价（资金笔为 0）
	AmountDelta float64 `json:"amount_delta"` // 对可用资金的影响（买为负、卖为正）
	CashAfter   float64 `json:"cash_after"`   // 本笔之后的可用资金读数
	SeededFrom  string  `json:"seeded_from"`  // counter|manual|none：本笔基线从哪本账来
	AsOf        string  `json:"asof"`         // 用户声称时刻（缺省＝服务端当前时刻）
	CreatedAt   string  `json:"created_at"`   // 服务端落库时刻
	// FlowKind 仅 set_cash 的资金用途分类：""(未分类)/external/dividend/fee。
	FlowKind string `json:"flow_kind,omitempty"`
}

// ManualAccountState 手动资金读数（带"有没有这一行"的三态）。
// 为什么不能只返回结构体：零值 ManualAccount{AvailableCash:0} 与"从没手动过资金"在两本账里
// 长得一模一样，而下游要区分"owner 说我真的没钱"（Filled=true，0 就是真值）与
// "owner 还没录"（Present=false，保持今天的柜台口径不变）——与 §M12-A「真 0 与不可得不得混写」同一条纪律。
type ManualAccountState struct {
	Account ManualAccount `json:"account"`
	Present bool          `json:"present"` // false=没有任何手动资金行
	Filled  bool          `json:"filled"`  // true=显式填过可用资金（含真 0）
}

// ensureManualBook 幂等建表（首次使用即创建）。姿势与本包 ensureRealAccountTable 同族：
// 惰性 DDL、不进集中迁移清单、不动 schemaVersion（版本号只用来拒绝"旧二进制开新库"，
// 新增一张**独立**表不改变任何既有行的读法，因此不需要抬版本）。
func (d *DB) ensureManualBook() error {
	if _, err := d.db.Exec(`CREATE TABLE IF NOT EXISTS manual_positions (
		ts_code     TEXT NOT NULL,
		name        TEXT NOT NULL DEFAULT '',
		qty         INTEGER NOT NULL,
		cost_price  REAL NOT NULL DEFAULT 0,
		source      TEXT NOT NULL DEFAULT 'manual',
		asof        TEXT NOT NULL DEFAULT '',
		updated_at  TEXT NOT NULL,
		user_id     TEXT NOT NULL DEFAULT '',
		taken_over_at TEXT NOT NULL DEFAULT '',
		anchor_price  REAL NOT NULL DEFAULT 0,
		highest_price REAL NOT NULL DEFAULT 0,
		anchor_source TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (ts_code, user_id)
	)`); err != nil {
		return fmt.Errorf("store migrate manual_positions create: %w", err)
	}
	if _, err := d.db.Exec(`CREATE TABLE IF NOT EXISTS manual_account (
		user_id        TEXT PRIMARY KEY,
		available_cash REAL NOT NULL DEFAULT 0,
		total_asset    REAL NOT NULL DEFAULT 0,
		cash_filled    INTEGER NOT NULL DEFAULT 0,
		source         TEXT NOT NULL DEFAULT 'manual',
		asof           TEXT NOT NULL DEFAULT '',
		updated_at     TEXT NOT NULL,
		taken_over_at  TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		return fmt.Errorf("store migrate manual_account create: %w", err)
	}
	// §MANUAL-BOOK-UNIFY（2026-11-06）接管指针列：存量库惰性补列（姿势与本包 can_use_qty 同族，
	// 不进集中迁移清单、不动 schemaVersion——新增列不改变任何既有行的读法）。
	// 列型必须跟着走：老实现把 DDL 写死成 TEXT，本批两列是 REAL
	// （anchor_price / highest_price，判据是 `AnchorPrice > 0`）——塞进 TEXT 列会存成 "0"，
	// 读侧的比较行为不可控。所以结构体多一个 ddl 字段，逐列带完整定义。
	for _, col := range []struct{ table, name, ddl string }{
		{"manual_positions", "taken_over_at", "TEXT NOT NULL DEFAULT ''"},
		{"manual_account", "taken_over_at", "TEXT NOT NULL DEFAULT ''"},
		{"manual_positions", "anchor_price", "REAL NOT NULL DEFAULT 0"},
		{"manual_positions", "highest_price", "REAL NOT NULL DEFAULT 0"},
		{"manual_positions", "anchor_source", "TEXT NOT NULL DEFAULT ''"},
	} {
		has, err := d.hasColumn(col.table, col.name)
		if err != nil {
			return err
		}
		if !has {
			if _, err := d.db.Exec(`ALTER TABLE ` + col.table + ` ADD COLUMN ` + col.name + ` ` + col.ddl); err != nil {
				return fmt.Errorf("store migrate %s add %s: %w", col.table, col.name, err)
			}
		}
	}
	if _, err := d.db.Exec(`CREATE TABLE IF NOT EXISTS manual_flows (
		id           INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id      TEXT NOT NULL,
		day          TEXT NOT NULL,
		ts_code      TEXT NOT NULL DEFAULT '',
		op           TEXT NOT NULL,
		side         TEXT NOT NULL DEFAULT '',
		qty          INTEGER NOT NULL DEFAULT 0,
		price        REAL NOT NULL DEFAULT 0,
		amount_delta REAL NOT NULL DEFAULT 0,
		cash_after   REAL NOT NULL DEFAULT 0,
		seeded_from  TEXT NOT NULL DEFAULT '',
		asof         TEXT NOT NULL DEFAULT '',
		created_at   TEXT NOT NULL,
		flow_kind    TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		return fmt.Errorf("store migrate manual_flows create: %w", err)
	}
	// flow_kind 惰性补列必须在 manual_flows 建表之后（旧库可能完全没有该表）。
	if has, err := d.hasColumn("manual_flows", "flow_kind"); err != nil {
		return err
	} else if !has {
		if _, err := d.db.Exec(`ALTER TABLE manual_flows ADD COLUMN flow_kind TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("store migrate manual_flows add flow_kind: %w", err)
		}
	}
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_manual_flows_day ON manual_flows(user_id, day, ts_code)`); err != nil {
		return fmt.Errorf("store migrate manual_flows index: %w", err)
	}
	// §L2 2026-11-13 owner: per-account DAILY snapshot so a "positions vanished"
	// 独立快照表：事故时一条命令即可恢复，不用手工补 asof。
	// 新建独立表不改任何已有行，故无需提升 schemaVersion。
	// incident is a one-command restore instead of a manual asof patch. An
	// independent table needs no schemaVersion bump (no existing row changes).
	if _, err := d.db.Exec(`CREATE TABLE IF NOT EXISTS manual_position_snapshot (
		user_id     TEXT NOT NULL,
		day         TEXT NOT NULL,
		ts_code     TEXT NOT NULL,
		name        TEXT NOT NULL DEFAULT '',
		qty         INTEGER NOT NULL,
		cost_price  REAL NOT NULL DEFAULT 0,
		cash        REAL NOT NULL DEFAULT 0,
		total_asset REAL NOT NULL DEFAULT 0,
		asof        TEXT NOT NULL DEFAULT '',
		captured_at TEXT NOT NULL,
		PRIMARY KEY (user_id, day, ts_code)
	)`); err != nil {
		return fmt.Errorf("store migrate manual_position_snapshot create: %w", err)
	}
	if _, err := d.db.Exec(`CREATE INDEX IF NOT EXISTS idx_manual_snapshot_day ON manual_position_snapshot(user_id, day)`); err != nil {
		return fmt.Errorf("store migrate manual_position_snapshot index: %w", err)
	}
	return nil
}

// validManualTsCode 手动行的代码判据：**复用**柜台持仓那条正则 realTsCodeRe（§F2）。
// 为什么复用而不是"手动面宽松一点"：同一份代码格式在两本账里必须同判据，否则手动账能写
// `600000`（无后缀）而柜台账永远写不进，两边对账时永远配不上——那正是 §BUG-INDEX 那族坑的形状。
func validManualTsCode(tsCode string) bool {
	return realTsCodeRe.MatchString(strings.TrimSpace(tsCode))
}

// PutManualPositions 账号级**全量** upsert（H2）：按 ts_code 幂等写入本批清单，
// 并删掉该账号手动账里不在清单中的行（"全量"的字面语义——手工维护的是一张清单，不是流水）。
//   - rows 为 nil 表示"本次不动持仓"（只改资金），与"空清单＝清仓"区分开：
//     只改可用资金的那次提交不该把持仓抹平（这是本函数唯一会删行的两个分支之一）。
//   - 空清单（非 nil）＝该账号当前没有手动持仓，全删。
//   - 返回 (写入行数, 删除行数)。
//
// English: account-level full upsert keyed by ts_code; nil = leave positions untouched,
// empty slice = clear them (a cash-only edit must not flatten the holdings).
func (d *DB) PutManualPositions(userID string, rows []ManualPosition, asof string) (int, int, error) {
	if err := d.ensureManualBook(); err != nil {
		return 0, 0, err
	}
	if rows == nil {
		return 0, 0, nil
	}
	// 整批校验前置（格式 / 重复代码 / 数量 / 成本）：任一坏行 ⇒ 一条都不写。
	seen := make(map[string]bool, len(rows))
	for i := range rows {
		code := strings.TrimSpace(rows[i].TsCode)
		if !validManualTsCode(code) {
			return 0, 0, fmt.Errorf("%w: 第 %d 行 ts_code=%q 为空或非法格式（应为 6位数字+.SH/.SZ/.BJ）",
				ErrInvalidManualPosition, i, rows[i].TsCode)
		}
		if seen[code] {
			return 0, 0, fmt.Errorf("%w: 第 %d 行 %s 在同一份清单里出现两次（手动账是清单不是流水，请合并成一行）",
				ErrInvalidManualPosition, i, code)
		}
		seen[code] = true
		if rows[i].Qty <= 0 {
			return 0, 0, fmt.Errorf("%w: %s 的 qty=%d 必须为正整数（清仓请把这一行从清单里删除）",
				ErrInvalidManualPosition, code, rows[i].Qty)
		}
		if rows[i].CostPrice < 0 {
			return 0, 0, fmt.Errorf("%w: %s 的成本价为负（未填请留空）", ErrInvalidManualPosition, code)
		}
	}
	tx, err := d.db.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	now := ManualNow()
	written := 0
	for _, p := range rows {
		code := strings.TrimSpace(p.TsCode)
		// 幂等主体：ON CONFLICT(ts_code,user_id) DO UPDATE——同一份清单提交两次，
		// 第二次的读数与第一次逐字节相同（重放既不长行，也不把 asof 洗成空）。
		// 锚点来源只由本包决定：请求体带了 anchor_source 也不采信（它是判据不是数据）。
		anchorSrc := ""
		if p.AnchorPrice > 0 {
			anchorSrc = ManualAnchorSource
		}
		_, err := tx.Exec(`INSERT INTO manual_positions
			(ts_code, name, qty, cost_price, source, asof, updated_at, user_id, anchor_price, highest_price, anchor_source)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(ts_code, user_id) DO UPDATE SET
				name=COALESCE(NULLIF(excluded.name,''), manual_positions.name),
				qty=excluded.qty,
				cost_price=excluded.cost_price,
				-- source 有意**不**出现在 SET 列表：这列的值由这张表本身定义（手动账只有 manual 这一档），
				-- 允许它被覆盖等于给"把手动行标成柜台真值"留一个写入口。
				asof=excluded.asof,
				updated_at=excluded.updated_at,
				-- §MANUAL-ANCHOR-HIGH：全量清单重提**不许**把锚点洗成 0（§ANCHOR-FIRST 建仓即冻结）。
				-- COALESCE(NULLIF(new,0), old) 就是"新值没给就保持旧值"；写成 anchor_price=excluded.anchor_price
				-- 会让每次全量提交都清空锚点，手动加仓的票永远显示「—」。
				anchor_price=COALESCE(NULLIF(excluded.anchor_price, 0), manual_positions.anchor_price),
				-- 来源跟随"最终留下的那个锚点"：本次给了新锚点就写本包档位，否则沿用旧来源。
				anchor_source=CASE WHEN COALESCE(NULLIF(excluded.anchor_price, 0), 0) > 0
					THEN excluded.anchor_source ELSE manual_positions.anchor_source END,
				-- 最高价只增不减（与 real_positions 的 CASE 守卫同一条规则）。
				highest_price=CASE WHEN excluded.highest_price > manual_positions.highest_price
					THEN excluded.highest_price ELSE manual_positions.highest_price END`,
			code, strings.TrimSpace(p.Name), p.Qty, p.CostPrice, ManualSourceLabel, asof, now, userID,
			p.AnchorPrice, p.HighestPrice, anchorSrc)
		if err != nil {
			return 0, 0, fmt.Errorf("upsert manual position %s: %w", code, err)
		}
		written++
	}
	// 全量语义的删腿：只删该账号、且不在本次清单里的行。
	// 这里不需要柜台那套"空快照不推进/通道在线才清账"的守卫（那是 ReconcilePositionsForUser
	// 防假快照的边界）：手动账不存在"通道断了返回空列表"，空清单只可能是 owner 亲手提交的清仓。
	deleted := 0
	if len(rows) == 0 {
		res, err := tx.Exec(`DELETE FROM manual_positions WHERE user_id = ?`, userID)
		if err != nil {
			return 0, 0, err
		}
		n, _ := res.RowsAffected()
		deleted = int(n)
	} else {
		ph := strings.TrimSuffix(strings.Repeat("?,", len(rows)), ",")
		args := make([]any, 0, len(rows)+1)
		args = append(args, userID)
		for _, p := range rows {
			args = append(args, strings.TrimSpace(p.TsCode))
		}
		res, err := tx.Exec(`DELETE FROM manual_positions WHERE user_id = ? AND ts_code NOT IN (`+ph+`)`, args...)
		if err != nil {
			return 0, 0, err
		}
		n, _ := res.RowsAffected()
		deleted = int(n)
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return written, deleted, nil
}

// RaiseManualPositionHigh 按现价抬高手动账某码的最高价（**只增不减**）。
//
// 为什么与 RaiseRealPositionHigh 并列却**不共用表**：手动账不是柜台账。写串了就是两本账
// 互相污染——手动行一旦落进 real_positions，风险闸会把它当成柜台证据（见本文件头"为什么是新表"）。
//
// WHERE 里的 `highest_price < ?` 就是只增守卫本体：并发/重放下都不会把高点拉回；
// 返回值表示是否真的写了一行（调用方据此决定留痕，不做无变更写盘）。
// English: monotonic high-water raise on the manual book only; the WHERE clause is the only-up guard.
func (d *DB) RaiseManualPositionHigh(userID, tsCode string, price float64) (bool, error) {
	if price <= 0 {
		return false, nil // 无有效价绝不写 0：0 会让 DrawdownPct / 移动止盈整条线失明
	}
	res, err := d.db.Exec(`UPDATE manual_positions
		SET highest_price = ?, updated_at = ?
		WHERE ts_code = ? AND user_id = ? AND highest_price < ?`,
		price, ManualNow(), tsCode, userID, price)
	if err != nil {
		return false, fmt.Errorf("raise manual position high %s: %w", tsCode, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("raise manual position high rows affected %s: %w", tsCode, err)
	}
	return n > 0, nil
}

// PutManualAccount 账号级手动资金 upsert（按 user_id 幂等）。
// cashFilled=false 表示这份清单**没填**可用资金（区别于"填了 0"），见 ManualAccountState 的三态。
func (d *DB) PutManualAccount(userID string, cash float64, cashFilled bool, totalAsset float64, asof string) error {
	if err := d.ensureManualBook(); err != nil {
		return err
	}
	if cash < 0 {
		return fmt.Errorf("%w: 可用资金为负（%.2f）", ErrInvalidManualPosition, cash)
	}
	if totalAsset < 0 {
		return fmt.Errorf("%w: 总资产为负（%.2f）", ErrInvalidManualPosition, totalAsset)
	}
	_, err := d.db.Exec(`INSERT INTO manual_account
		(user_id, available_cash, total_asset, cash_filled, source, asof, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(user_id) DO UPDATE SET
			available_cash=excluded.available_cash,
			total_asset=excluded.total_asset,
			cash_filled=excluded.cash_filled,
			-- 与 manual_positions 同一条纪律：source 不进 SET（这张表里没有第二档来源）。
			asof=excluded.asof,
			updated_at=excluded.updated_at`,
		userID, cash, totalAsset, b2i(cashFilled), ManualSourceLabel, asof, ManualNow())
	return err
}

// ManualPositionsForUser 读某账号的手动持仓清单（无行=空表，不报错）。
// 作用域刻意**不**含 user_id=”（与柜台账的遗留全局兜底相反）：
// 手动账是"某个人手敲的声称"，把它当公共行让别的账号看见，等于让 A 的声称冒充 B 的持仓。
func (d *DB) ManualPositionsForUser(userID string) ([]ManualPosition, error) {
	if err := d.ensureManualBook(); err != nil {
		return nil, err
	}
	rows, err := d.db.Query(`SELECT ts_code, name, qty, cost_price, source, asof, updated_at, user_id, taken_over_at,
		anchor_price, highest_price, anchor_source
		FROM manual_positions WHERE user_id = ? ORDER BY ts_code`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ManualPosition
	for rows.Next() {
		var p ManualPosition
		if err := rows.Scan(&p.TsCode, &p.Name, &p.Qty, &p.CostPrice, &p.Source, &p.AsOf, &p.UpdatedAt, &p.UserID, &p.TakenOverAt,
			&p.AnchorPrice, &p.HighestPrice, &p.AnchorSource); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ManualAccountForUser 读某账号的手动资金行（见 ManualAccountState 的三态说明）。
func (d *DB) ManualAccountForUser(userID string) (ManualAccountState, error) {
	var st ManualAccountState
	if err := d.ensureManualBook(); err != nil {
		return st, err
	}
	var cashFilled int
	err := d.db.QueryRow(`SELECT available_cash, total_asset, cash_filled, source, asof, updated_at, taken_over_at
		FROM manual_account WHERE user_id = ?`, userID).
		Scan(&st.Account.AvailableCash, &st.Account.TotalAsset, &cashFilled,
			&st.Account.Source, &st.Account.AsOf, &st.Account.UpdatedAt, &st.Account.TakenOverAt)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil // 没有手动行：Present=false（不等于"金额为 0"）
	}
	if err != nil {
		return st, err
	}
	st.Account.UserID = userID
	st.Present = true
	st.Filled = cashFilled != 0
	return st, nil
}

// ManualAsOf 返回该账号手动账的最新时刻（持仓行与资金行取较新者）；没有任何行时返回空串。
// 读数面用它拼「手动维护，更新于 <asof>」——这句话的数据源只有一个，不在各组件里各算一遍
// （两处算法必然漂，漂成"页面说更新于 10:00、库里有行是 09:30"就是撒谎）。
func (d *DB) ManualAsOf(userID string) (string, error) {
	if err := d.ensureManualBook(); err != nil {
		return "", err
	}
	var asof string
	err := d.db.QueryRow(`SELECT COALESCE(MAX(asof),'') FROM (
		SELECT asof FROM manual_positions WHERE user_id = ?
		UNION ALL
		SELECT asof FROM manual_account WHERE user_id = ?
	)`, userID, userID).Scan(&asof)
	if err != nil {
		// 读数失败按"没有手动账"处理（调用方据此不渲染标注），但绝不留痕为零：
		// 本函数唯一的产品后果是"这行字要不要出现"，静默失败＝手动账冒充柜台账。
		log.Printf("[store] 手动账时刻读取失败（按无手动账处理，不冒充柜台）user=%s: %v", userID, err)
		return "", nil
	}
	return asof, nil
}

// ManualNow 当前北京时间墙钟（手动账 asof 的缺省值）。
// 单独一个函数是为了让"这份账按哪个钟记"只有一个口径（cntime.Loc 是全系统唯一时区源）；
// 测试造数也走它，避免用例里各写一遍 layout。
func ManualNow() string { return cntime.Now().Format("2006-01-02 15:04:05") }

// manualAsofLayouts 手动账 asof 允许的两种既有形态（与 orders.created_at 的存量口径一致：
// 前 10 位都是北京日，字典序即时间序）。
var manualAsofLayouts = []string{"2006-01-02 15:04:05", time.RFC3339}

// NormalizeManualAsOf 把用户提交的时刻归一成 "2006-01-02 15:04:05"（北京墙钟）。
// 空串＝缺省为服务端当前时刻（H2：asof 取系统时间）。
// 无法解析的一律拒收，**不**退回当前时刻：把打错的时刻悄悄换成"现在"就是伪造新鲜度，
// 而这正是手动账唯一还能伤到人的地方。
func NormalizeManualAsOf(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return ManualNow(), nil
	}
	for _, layout := range manualAsofLayouts {
		if t, err := time.ParseInLocation(layout, s, cntime.Loc); err == nil {
			return t.Format("2006-01-02 15:04:05"), nil
		}
	}
	return "", fmt.Errorf("%w: asof=%q 无法识别（期望 2006-01-02 15:04:05 或 RFC3339）", ErrInvalidManualPosition, s)
}

// SnapshotBelongsToDay §MANUAL-BOOK-UNIFY（2026-11-06）：**全仓唯一**的"快照是否属于当前交易日"判据。
//
// 为什么收在 store 而不是留在 risk 包：同一把尺现在有三处要吃——
// risk.Gate 的 T+1 柜台可卖量信任、引擎 resolver 的持仓维度选源、trading 控制器的资金维度选源。
// 三处各抄一份必然漂（§165 段序单点那条教训同形：按开关推算的那份会漏掉一段）。
// 本包不 import risk，risk import store，所以真源只能落在这里。
//
// 语义与改前的 risk.positionSnapshotFresh 逐字一致：空串/短串/无法解析一律返回 true
// （保守维持"可信"，不扩大回归面）；早于 day 返回 false。
// English: the single canonical "does this snapshot belong to today" test, moved down to store
// so the risk gate, the engine resolver and the controller all read one ruler instead of three copies.
func SnapshotBelongsToDay(updatedAt, day string) bool {
	if updatedAt == "" {
		return true
	}
	ds := updatedAt
	if len(ds) > 10 {
		ds = ds[:10]
	}
	if len(ds) != 10 {
		return true
	}
	pt, err1 := time.Parse("2006-01-02", ds)
	tt, err2 := time.Parse("2006-01-02", day)
	if err1 != nil || err2 != nil {
		return true
	}
	return !pt.Before(tt)
}

// manualAsofMaxCarryDays 手动账跨日携带的最大自然日数（含边界日之外即判过期）。
//
// 为什么不是"当日"也不是"永远"：owner 2026-11-18 裁决撤掉的是"过零点就失效"那条——
// 前夜手敲的账第二天开盘就该能用，否则没物理机的账号每个交易日都要重新录一遍。
// 但一本**没人再碰过**的账不能无限期当买入依据：这类账号（没有柜台回报）也没有接管指针
// 来把它顶掉。14 天覆盖最长的连续休市（春节/国庆 8–9 个自然日）还有余量，
// 又能在"上个月的手工账"这种形态上停住。
// 过期时不是静默失效：ManualBookView 仍把它算出来，读数面据此写「非今日 / 已 N 天未更新」，
// 前端在过期时明确提示需要重新核对（见 Positions.jsx 的 carried/stale 文案）。
const manualAsofMaxCarryDays = 14

// manualAsofUsable 手动读数今天还能不能当输入用。
//
// owner 2026-11-18 裁决（覆盖 11-06 那版"asof 必须正好等于今天"）：**手动账跨日不失效，
// 且优先级高于柜台账**。原判据在 11-18 早上真实伤人：facai2026 前夜 20:45–20:50 手敲的
// 11 只票，一过零点全被判"过期"，而该账号没有物理机、柜台也从不回报 ⇒ 两维都回落到
// 那张 11-16 冻住的旧柜台行，屏上只剩 5 只、国脉/合百看起来"被删了"（其实一行没删）。
//
// 五条判据（少一条都会往"放钱"的方向错）：
//  1. asof 非空且可读——空串/短串一律不可用（没有时刻的账不许参与决策）；
//  2. **未来时刻拒**：把日期敲成明天就解锁资金闸，方向是放钱，必须响亮地拒；
//  3. **超过 manualAsofMaxCarryDays 拒**：没人再碰过的旧账不许无限期当买入依据；
//  4. 已被柜台接管（taken_over_at 非空）且 asof 不晚于接管时刻 ⇒ 停在被接管那一刻，不许复活。
//     接管之后 owner 又改了一笔（asof 更新）自然重新可用——判据只看时刻先后；
//  5. 其余一律可用（含昨天、上周、上个交易周）。
//
// 「这本账是哪天的」不再是"是不是今天"的判据，但仍是一个**必须上屏**的事实——
// 见 manualAsofCarried + ManualBookView 的两个 Carried 位：跨日可用的代价是"数字可能是
// 昨收前的"，所以屏上要写明「非今日」，绝不靠静默失效来"保守"。
func manualAsofUsable(asof, takenOverAt, day string) bool {
	if asof == "" || day == "" {
		return false
	}
	if len(asof) < 10 || len(day) < 10 {
		return false
	}
	asOfDate, err1 := time.Parse("2006-01-02", asof[:10])
	dayDate, err2 := time.Parse("2006-01-02", day[:10])
	if err1 != nil || err2 != nil {
		// 日期读不懂 ⇒ 判不可用（宁可让人重新核一遍，也不拿一串乱七八糟的字符放行买入）。
		return false
	}
	// 未来一律拒（只拒未来、不拒过去）。
	if asOfDate.After(dayDate) {
		return false
	}
	if dayDate.Sub(asOfDate) > manualAsofMaxCarryDays*24*time.Hour {
		return false
	}
	if takenOverAt != "" && asof <= takenOverAt {
		return false
	}
	return true
}

// manualAsofCarried 该读数是"今天记的"还是"从前一天带过来的"。
//
// 只用于读数面文案（「手动维护，更新于 X（非今日）」）：可用性判据不按日，但呈现必须
// 分得清——否则一本 11-17 的账会看起来像今早刚核对过的，而那正是这笔账唯一还能伤到人的地方。
func manualAsofCarried(asof, day string) bool {
	if len(asof) < 10 || len(day) < 10 {
		return false
	}
	return asof[:10] < day[:10]
}

// ManualBookView 手动账在某个交易日的可用性读数（两维独立）。
//
// 为什么分两维而不是一个"手动模式"总开关：柜台可能资金回报新鲜而持仓快照停在昨天（或反过来），
// 一个全局开关会把"哪个数是谁给的"重新糊掉——而这两个数一个决定买多少、一个决定能不能卖。
type ManualBookView struct {
	Day             string
	Cash            ManualAccountState
	CashUsable      bool
	Positions       []ManualPosition // 只含"可用"的行（逐行判 asof）
	PositionsUsable bool
	PositionsAsOf   string // 可用行里最新的 asof
	CashAsOf        string
	TakenOverAt     string // 持仓行与资金行里最新的接管时刻（读数面显示"已被柜台接管"）
	// 跨日携带标记：可用但记的不是今天的账。owner 2026-11-18 裁决撤销了"必须当日"这条可用性判据，
	// 代价是数字可能是昨收前的——所以必须在读数面如实说出来（「非今日」），不许靠静默失效装保守。
	CashCarried      bool
	PositionsCarried bool
}

// ManualBookViewFor 装配该账号在 day 这一天的手动账可用性。
// 读失败一律把错误原样带回（调用方 fail-closed）——把手动账读不到折成"没有手动账"，
// 与折成"零仓位"是同一族错误：三个不同的事实（读不到 / 没录 / 录了但过期）在下游必须可分。
func (d *DB) ManualBookViewFor(userID, day string) (ManualBookView, error) {
	var v ManualBookView
	v.Day = day
	if err := d.ensureManualBook(); err != nil {
		return v, err
	}
	rows, err := d.ManualPositionsForUser(userID)
	if err != nil {
		return v, err
	}
	acc, err := d.ManualAccountForUser(userID)
	if err != nil {
		return v, err
	}
	v.Cash = acc
	v.CashAsOf = acc.Account.AsOf
	v.CashUsable = acc.Present && acc.Filled && manualAsofUsable(acc.Account.AsOf, acc.Account.TakenOverAt, day)
	v.CashCarried = manualAsofCarried(acc.Account.AsOf, day)
	if acc.Account.TakenOverAt != "" {
		v.TakenOverAt = acc.Account.TakenOverAt
	}
	for _, p := range rows {
		if !manualAsofUsable(p.AsOf, p.TakenOverAt, day) {
			continue
		}
		v.Positions = append(v.Positions, p)
		if p.AsOf > v.PositionsAsOf {
			v.PositionsAsOf = p.AsOf
		}
		if p.TakenOverAt > v.TakenOverAt {
			v.TakenOverAt = p.TakenOverAt
		}
	}
	v.PositionsUsable = len(v.Positions) > 0
	v.PositionsCarried = len(v.Positions) > 0 && manualAsofCarried(v.PositionsAsOf, day)
	// 2026-11-11 owner 实锤：把最后一只持仓「清仓」后 manual_positions 变空表，旧判据
	// len>0 ⇒ PositionsUsable=false ⇒ 读面回落旧柜台行，屏上「原持仓股数不动」。
	// 当日有改账流水就说明这本账被人显式维护过，空仓是一个**事实**而不是「没数据」。
	// 2026-11-18 改判：这条同样要跨日——owner 昨天清的仓，今天零点不该复活旧柜台行。
	// English: an explicitly maintained EMPTY book is usable; otherwise closing the
	// last position silently falls back to stale counter rows. "Maintained" is not
	// day-scoped either: carried-over emptiness is still a fact about the book.
	// 2026-11-19 P0（线上实证）：这条兜底也必须吃**接管**判据，否则"跨日携带的空仓"
	// 会压过当天正在回报的柜台账。现场：owner 11-11 清仓留下空表 + set_cash 流水，
	// 11-19 柜台（QMT 内置策略腿）已经回报 1 行持仓（当日 09:30:43），账号级接管指针也
	// 打在 09:36——但读面/advisory 仍判 PositionsUsable=true 并下发空表，
	// 屏幕上"没有持仓"，引擎按空仓出信号。接管时刻晚于 asof 的那本账，与行级判据
	// （manualAsofUsable）同一条边界：被柜台接管之后不许再拿它当今天的账。
	// English: the empty-book fallback must honour the takeover pointer too. A book that
	// was superseded by the counter (taken_over_at > asof) may not keep claiming "explicitly
	// maintained empty" -- that is what hid a live position on 2026-11-19.
	if !v.PositionsUsable {
		if asof, ferr := d.ManualLatestFlowAsof(userID, day); ferr == nil && asof != "" &&
			manualAsofUsable(asof, v.TakenOverAt, day) {
			v.PositionsUsable = true
			v.PositionsAsOf = asof
			v.PositionsCarried = manualAsofCarried(asof, day)
		}
	}
	// §L2 2026-11-13: self-driven daily snapshot (once per Beijing day, per
	// account). Read-side only -- a failure is logged, never changes the view.
	d.captureManualSnapshotOnce(userID, day)
	return v, nil
}

// ManualLatestFlowAsof 返回**截止 day（含更早交易日）**最近一条改账流水的 asof（没有流水返回空串）。
//
// 只用于「空仓也算被维护过」的证据判据，不参与任何资金/持仓数值计算。
// 2026-11-18 改判：判据从"当日流水"放宽成"截止当日的流水"——owner 昨天把最后一只票清掉，
// 今天零点后 manual_positions 仍是空表，若只认当日流水，这本**显式维护过的空仓**
// 会重新变成"没数据"，读面立刻回落旧柜台行（正是 11-11 那次事故的跨日版本）。
// English: latest adjustment timestamp up to and including the given day; empty when the
// book was never touched. Day-scoping here would resurrect stale counter rows after a
// carried-over "closed everything" edit.
func (d *DB) ManualLatestFlowAsof(userID, day string) (string, error) {
	if err := d.ensureManualBook(); err != nil {
		return "", err
	}
	if day == "" {
		return "", nil
	}
	var asof string
	err := d.db.QueryRow(`SELECT COALESCE(MAX(asof),'') FROM manual_flows
		WHERE user_id = ? AND asof <= ?`, userID, day+" 23:59:59").Scan(&asof)
	if err != nil {
		return "", fmt.Errorf("manual flow lookup: %w", err)
	}
	return asof, nil
}

// MarkManualTakenOver 柜台恢复回报后给该账号的手动账打接管指针（owner 2026-11-06 裁决 5）。
//
// 三条边界：
//  1. **只在柜台真的落库之后调用**（调用点在 server 的 positions/account 回报成功分支）——
//     回报失败也打标记，等于把"没回来的账"说成"回来了"，手动账会当场变成读不到而没人报警；
//  2. **不删任何行**：手动账与 manual_flows 都是"我改过哪些"的证据；
//  3. 幂等：同一时刻重放结果逐字节相同；更晚的接管时刻覆盖更早的（语义＝最近一次柜台自证）。
//
// 返回被打标的行数（持仓行 + 资金行合计），调用方据此留痕。
func (d *DB) MarkManualTakenOver(userID, at string) (int, error) {
	if err := d.ensureManualBook(); err != nil {
		return 0, err
	}
	if strings.TrimSpace(at) == "" {
		return 0, errors.New("store: MarkManualTakenOver 需要非空接管时刻")
	}
	total := 0
	res, err := d.db.Exec(`UPDATE manual_positions SET taken_over_at = ?
		WHERE user_id = ? AND taken_over_at <> ?`, at, userID, at)
	if err != nil {
		return 0, fmt.Errorf("mark manual positions taken over: %w", err)
	}
	n, _ := res.RowsAffected()
	total += int(n)
	res2, err := d.db.Exec(`UPDATE manual_account SET taken_over_at = ?
		WHERE user_id = ? AND taken_over_at <> ?`, at, userID, at)
	if err != nil {
		return total, fmt.Errorf("mark manual account taken over: %w", err)
	}
	n2, _ := res2.RowsAffected()
	total += int(n2)
	return total, nil
}

// ManualTodayBoughtQty §MANUAL-BOOK-UNIFY：该码当日通过改账买入的股数（T+1 本地推算的第三项扣减）。
//
// 为什么必须有这条腿：桥断期间人工在券商 App 下的买单不进 orders 表，而 T+1 闸的"当日买入"
// 原本只数 orders——看不见就会把"昨天 1000 股 + 今天刚买 300 股"算成可卖 1000 股（偏松方向）。
// 改账是唯一有据可查的当日增量，所以手动态的可卖量扣减只能靠它；没走改账入口的那笔仍然看不见，
// 这是裁决 1 的固有代价，已写进方案 §9.1，不在这里假装解决。
func (d *DB) ManualTodayBoughtQty(userID, tsCode, day string) (int, error) {
	if err := d.ensureManualBook(); err != nil {
		return 0, err
	}
	var n int
	err := d.db.QueryRow(`SELECT COALESCE(SUM(qty),0) FROM manual_flows
		WHERE user_id = ? AND day = ? AND ts_code = ? AND side = '买入'`, userID, day, tsCode).Scan(&n)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// SnapshotManualPositions §L2（2026-11-13 owner）：按北京交易日把某账号的手动账整本
// 落一份快照（幂等覆盖当日）。账户行用 ts_code=” 表示。只写快照表，不动 manual_*/real_*。
// 空 user_id 一律拒绝——账户级鉴权不许有"全局桶"写入口。
func (d *DB) SnapshotManualPositions(userID, day string) (int, error) {
	if userID == "" || day == "" {
		return 0, fmt.Errorf("scopedWrite: empty user_id/day refused")
	}
	if err := d.ensureManualBook(); err != nil {
		return 0, err
	}
	rows, err := d.ManualPositionsForUser(userID)
	if err != nil {
		return 0, err
	}
	acc, err := d.ManualAccountForUser(userID)
	if err != nil {
		return 0, err
	}
	now := cntime.Now().Format("2006-01-02 15:04:05")
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM manual_position_snapshot WHERE user_id = ? AND day = ?`, userID, day); err != nil {
		return 0, err
	}
	const ins = `INSERT INTO manual_position_snapshot
		(user_id, day, ts_code, name, qty, cost_price, cash, total_asset, asof, captured_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	for _, p := range rows {
		if _, err := tx.Exec(ins, userID, day, p.TsCode, p.Name, p.Qty, p.CostPrice,
			0.0, 0.0, p.AsOf, now); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec(ins, userID, day, "", "", 0, 0.0,
		acc.Account.AvailableCash, acc.Account.TotalAsset, acc.Account.AsOf, now); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return len(rows), nil
}

// RestoreManualPositionsFromSnapshot §L2：从指定日快照恢复某账号手动账（只写 manual_*）。
// asof 传当日时刻，避免恢复出来的账立刻又因跨日判据不可用。
func (d *DB) RestoreManualPositionsFromSnapshot(userID, day, asof string) (int, error) {
	if userID == "" || day == "" {
		return 0, fmt.Errorf("scopedWrite: empty user_id/day refused")
	}
	if err := d.ensureManualBook(); err != nil {
		return 0, err
	}
	type snapRow struct {
		tsCode, name, asof string
		qty                int
		cost, cash, total  float64
	}
	rs, err := d.db.Query(`SELECT ts_code, name, qty, cost_price, cash, total_asset, asof
		FROM manual_position_snapshot WHERE user_id = ? AND day = ?`, userID, day)
	if err != nil {
		return 0, err
	}
	var rows []snapRow
	for rs.Next() {
		var r snapRow
		if err := rs.Scan(&r.tsCode, &r.name, &r.qty, &r.cost, &r.cash, &r.total, &r.asof); err != nil {
			rs.Close()
			return 0, err
		}
		rows = append(rows, r)
	}
	rs.Close()
	if len(rows) == 0 {
		return 0, fmt.Errorf("no snapshot for user=%s day=%s", userID, day)
	}
	now := cntime.Now().Format("2006-01-02 15:04:05")
	tx, err := d.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM manual_positions WHERE user_id = ?`, userID); err != nil {
		return 0, err
	}
	n := 0
	for _, r := range rows {
		if r.tsCode == "" {
			if _, err := tx.Exec(`INSERT INTO manual_account
				(user_id, available_cash, total_asset, cash_filled, source, asof, updated_at, taken_over_at)
				VALUES (?, ?, ?, 1, 'manual', ?, ?, '')
				ON CONFLICT(user_id) DO UPDATE SET
					available_cash=excluded.available_cash, total_asset=excluded.total_asset,
					cash_filled=1, asof=excluded.asof, updated_at=excluded.updated_at, taken_over_at=''`,
				userID, r.cash, r.total, asof, now); err != nil {
				return 0, err
			}
			continue
		}
		if _, err := tx.Exec(`INSERT INTO manual_positions
			(ts_code, name, qty, cost_price, source, asof, updated_at, user_id, taken_over_at)
			VALUES (?, ?, ?, ?, 'manual', ?, ?, ?, '')
			ON CONFLICT(ts_code, user_id) DO UPDATE SET
				name=excluded.name, qty=excluded.qty, cost_price=excluded.cost_price,
				asof=excluded.asof, updated_at=excluded.updated_at, taken_over_at=''`,
			r.tsCode, r.name, r.qty, r.cost, asof, now, userID); err != nil {
			return 0, err
		}
		n++
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// captureManualSnapshotOnce 读侧自驱动：当日快照缺失才写一次，失败只留痕不改读数。
func (d *DB) captureManualSnapshotOnce(userID, day string) {
	if userID == "" || day == "" {
		return
	}
	var n int
	if err := d.db.QueryRow(`SELECT count(*) FROM manual_position_snapshot WHERE user_id = ? AND day = ?`,
		userID, day).Scan(&n); err == nil && n > 0 {
		return
	}
	if _, err := d.SnapshotManualPositions(userID, day); err != nil {
		log.Printf("[store] §L2 手动账每日快照写入失败（不影响读数）user=%s day=%s: %v", userID, day, err)
	}
}

// ManualSnapshotRow §L1（2026-11-13）：快照持仓行的只读展示形态（不含资金，资金单独回）。
type ManualSnapshotRow struct {
	TsCode    string  `json:"ts_code"`
	Name      string  `json:"name"`
	Qty       int     `json:"qty"`
	CostPrice float64 `json:"cost_price"`
	AsOf      string  `json:"asof"`
}

// ManualSnapshotView §L1：某账号最近一天的手动账快照（展示层专用——
// 决策链 resolver / 风控两闸绝不消费本视图，仍走当日 manualAsofUsable 口径）。
type ManualSnapshotView struct {
	Day        string              `json:"day"`
	AsOf       string              `json:"asof"`
	Cash       float64             `json:"cash"`
	TotalAsset float64             `json:"total_asset"`
	Positions  []ManualSnapshotRow `json:"positions"`
}

// LatestManualSnapshot 取某账号最近一天（有持仓行或账户行）的手动账快照。
// 账户行（ts_code=”）拆成 Cash/TotalAsset，不混进 Positions。没有快照返回 ok=false。
// English: latest per-day manual snapshot for display-only use; the account row
// (ts_code=”) becomes cash/total rather than a position row.
func (d *DB) LatestManualSnapshot(userID string) (ManualSnapshotView, bool, error) {
	v := ManualSnapshotView{Positions: []ManualSnapshotRow{}}
	if userID == "" {
		return v, false, fmt.Errorf("scopedRead: empty user_id refused")
	}
	var day string
	if err := d.db.QueryRow(`SELECT MAX(day) FROM manual_position_snapshot WHERE user_id = ?`,
		userID).Scan(&day); err != nil || day == "" {
		return v, false, err
	}
	v.Day = day
	rows, err := d.db.Query(`SELECT ts_code, name, qty, cost_price, cash, total_asset, asof
		FROM manual_position_snapshot WHERE user_id = ? AND day = ? ORDER BY ts_code`, userID, day)
	if err != nil {
		return v, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var r ManualSnapshotRow
		var cash, total float64
		if err := rows.Scan(&r.TsCode, &r.Name, &r.Qty, &r.CostPrice, &cash, &total, &r.AsOf); err != nil {
			return v, false, err
		}
		if r.TsCode == "" {
			v.Cash, v.TotalAsset, v.AsOf = cash, total, r.AsOf
			continue
		}
		v.Positions = append(v.Positions, r)
	}
	if err := rows.Err(); err != nil {
		return v, false, err
	}
	return v, true, nil
}
