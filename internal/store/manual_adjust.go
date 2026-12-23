// Package store — SQLite 历史数据存储层。
// manual_adjust.go：§MANUAL-BOOK-UNIFY（2026-11-06，owner 裁决 2/3）「增量改账」的存储层写面。
//
// 一句话：把"手动维护"从一张要整张重交的清单，改成四个能点着的动作
// （加仓/减仓/止盈/清仓）+ 一个改账新增 + 一个直接改资金，让实仓 tab 成为唯一出入口。
//
// 四条不许被"顺手优化"掉的边界：
//  1. **只写 manual_*，永不写 real_***：柜台为准这条判据的前提是柜台账只由回报与真实成交推进
//     （见 manual_book.go 文件头）。改账值参与硬闸走读侧 resolver 的显式选源，不走灌表。
//  2. **单事务 read-modify-write**：增量语义下"读当前值→算新值→写回"三步拆开，
//     并发两次改账会丢一笔量（后写的按它读到的旧值覆盖），而丢的那一笔正好是钱。
//  3. **基线从哪本来必须点名**（seeded_from）：柜台账有行而手动账没行时，第一笔改账拿柜台行做基线；
//     资金基线同理。不点名的话，事后没人能解释"这个数是人敲的还是继承昨天柜台的"。
//  4. **卖出侧沿用柜台那两条纪律**：qty<100 且不是全卖 ⇒ 拒（与 §F16"卖出不支持零股"同口径）。
//     改账不是"随便写数字"的口子——它记的是人在券商真实做过的那一笔，形状必须和真单一致。
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
)

// 改账动作名（写面 body 与流水表 op 列共用同一组字面量）。
const (
	ManualOpNew     = "new"      // 改账·新增：柜台从没回报过的一码，手工记进账
	ManualOpAdd     = "add"      // 加仓
	ManualOpReduce  = "reduce"   // 减仓
	ManualOpTp      = "tp"       // 止盈（卖出方向，与 reduce 同腿，动作名留给读数面分形）
	ManualOpClose   = "close"    // 清仓（整行删除）
	ManualOpSetCash = "set_cash" // 直接改可用资金（手续费/分红/出入金的兜平口）
	// ManualOpSetAnchor 显式改首买锚点（§MANUAL-ANCHOR-HIGH，2026-12-04）。
	// 为什么要有这个独立动作：`new` 会冻结锚点、`add` **绝不许**改（拿加仓价当首买价就是伪造），
	// 导入行 / 老行的锚点为 0 时只能靠它补；混进 add 会让"加仓"变成一个会改写历史的动作。
	ManualOpSetAnchor = "set_anchor"
	// ManualOpEditFields 直接编辑历史行的锚点/最高价/成本价（owner 2026-12-04 追加）。
	// 为什么要独立动作：老行的锚点与最高价是 0（字段是后补的），成本价也可能录错；
	// 这三格是"事实存量"，只能由人直接改对，不能靠再加一笔去间接覆盖——
	// add 只动成本（加权），锚点/最高价对加减仓永远是只读的（锚点=开仓或人改，
	// 最高价=云端每轮实时记录）。三个字段各自独立可选：给了才改，没给原样保留。
	ManualOpEditFields = "edit_fields"
)

// 基线来源（流水 seeded_from 列与响应共用）。
const (
	ManualSeedCounter = "counter" // 从 real_positions / real_account 继承
	ManualSeedManual  = "manual"  // 手动账已有行
	ManualSeedNone    = "none"    // 全新建行（new）
)

// ErrInvalidManualAdjust 增量改账参数校验失败的哨兵错误：整笔拒收，一条都不写。
// 为什么整笔拒而不是跳过坏 op：一次改账同时动持仓与资金两本值，写一半留一半就是自相矛盾的账。
var ErrInvalidManualAdjust = errors.New("改账参数校验失败")

// ManualAdjustReq 一次增量改账（server 层已完成 asof 归一与归属判定）。
type ManualAdjustReq struct {
	Op         string   // ManualOp* 之一
	TsCode     string   // 持仓类动作必填（set_cash 忽略）
	Qty        int      // 本笔股数
	Price      float64  // 本笔成交价（持仓类动作必填）
	Cash       *float64 // 仅 set_cash：nil＝本次不改资金
	TotalAsset *float64 // 仅 set_cash 且显式给出：人填的总资产；nil＝不猜、不改写
	// §MANUAL-ANCHOR-HIGH（owner 2026-12-04）：直接编辑三格的事实存量。
	// 三个指针各自独立：nil＝这次不碰该字段，非 nil（含 0）＝显式写入。
	// 成本价允许填 0 吗？不允许——下方校验要求 >0；锚点/最高价允许 0（=「—」，清空读数）。
	AnchorPrice  *float64 // 仅 edit_fields：首买锚点；nil＝不改
	HighestPrice *float64 // 仅 edit_fields：期间最高价；nil＝不改
	CostPrice    *float64 // 仅 edit_fields：当前成本价；nil＝不改
	// FlowKind 仅 set_cash 的资金用途分类：""(未分类)/external(外部出入金或人工调整)/
	// dividend(分红)/fee(手续费)；非 set_cash 必须为空串。仅 external/dividend 参与权益调整。
	FlowKind string
	AsOf     string // 已归一的"这份账是几点"
	User     string // 操作者（审计留痕用，与 user_id 同值时才有意义）
}

// ManualAdjustResult 改账后的读数回显（响应层直接透传，让录入人当场看见服务端认下来的值）。
type ManualAdjustResult struct {
	Op           string  `json:"op"`
	TsCode       string  `json:"ts_code"`
	Qty          int     `json:"qty"`                 // 该码改后持仓量（已删行则 0）
	DealQty      int     `json:"deal_qty"`            // 本笔数量（清仓时＝账上现量，不是请求量）
	Price        float64 `json:"price"`               // 本笔成交价
	CostPrice    float64 `json:"cost_price"`          // 该码改后成本（加权）
	Deleted      bool    `json:"deleted"`             // 清仓/减仓归零 ⇒ 行已删除
	Cash         float64 `json:"cash"`                // 账户改前可用资金
	CashAfter    float64 `json:"cash_after"`          // 账户改后可用资金
	SeededFrom   string  `json:"seeded_from"`         // 持仓基线来源
	CashSeeded   string  `json:"cash_seeded"`         // 资金基线来源
	AmountDelta  float64 `json:"amount_delta"`        // 本笔对资金的影响
	FlowKind     string  `json:"flow_kind,omitempty"` // set_cash 的资金用途分类
	PositionRows int     `json:"position_rows"`       // 该账号手动持仓总行数（改后）
	// Replaced 2026-11-10 owner 需求（同票覆盖）：op=new 命中同票时为 true——
	// 上一次该票记录已清零、本次记录已替换录入。响应带上它，前端/调用方能区分
	// "全新建仓"与"覆盖了旧记录"（后者屏上应有一句提示，不让覆盖静默发生）。
	Replaced bool `json:"replaced,omitempty"`
	// AnchorPrice / HighestPrice §MANUAL-ANCHOR-HIGH：改后回显（「设为锚点」按钮要当场看见
	// 服务端认下来的值；不回显的话，屏上只能等下一条读面才知道有没有生效）。
	AnchorPrice  float64 `json:"anchor_price"`
	HighestPrice float64 `json:"highest_price"`
}

// manualBaseline 一次改账读到的基线（持仓行 + 资金）。
type manualBaseline struct {
	pos          ManualPosition
	posFound     bool
	posSeeded    string // manual|counter|none
	cash         float64
	cashFilled   bool
	cashSeeded   string // manual|counter|none
	posRowsAfter int    // 该账号手动持仓行数（进事务时读一次，set_cash 分支直接回显）
}

// AdjustManualBook 在**一个事务**里完成：读基线 → 校验 → 写持仓/资金 → 插流水。
//
// day 由调用方给（与 risk/engine 的交易日口径同源，测试可注入）；本函数不读墙钟，
// 免得"今天"这件事在存储层再定义一次。
func (d *DB) AdjustManualBook(userID string, req ManualAdjustReq, day string) (ManualAdjustResult, error) {
	if err := d.ensureManualBook(); err != nil {
		return ManualAdjustResult{}, err
	}
	// real_account 是惰性建表（首次柜台上报才创建，见 real_account.go ensureRealAccountTable）。
	// 改账要读它做资金基线：表不存在时必须先建，否则"no such table"会被当成读失败，
	// 把一次合法改账拒成"存储坏了"——而真实原因只是这台机器从没收到过柜台资金回报。
	if err := d.ensureRealAccountTable(); err != nil {
		return ManualAdjustResult{}, err
	}
	if strings.TrimSpace(day) == "" {
		return ManualAdjustResult{}, fmt.Errorf("%w: day 为空（改账流水必须落在具体交易日）", ErrInvalidManualAdjust)
	}
	switch req.Op {
	case ManualOpNew, ManualOpAdd, ManualOpReduce, ManualOpTp, ManualOpClose, ManualOpSetCash, ManualOpSetAnchor, ManualOpEditFields:
	default:
		return ManualAdjustResult{}, fmt.Errorf("%w: 未知动作 op=%q", ErrInvalidManualAdjust, req.Op)
	}
	// flow_kind 仅适用于 set_cash；非法值或非 set_cash 带非空一律整笔拒收。
	switch req.FlowKind {
	case "", "external", "dividend", "fee":
	default:
		return ManualAdjustResult{}, fmt.Errorf("%w: 非法 flow_kind=%q（允许 external/dividend/fee/空）", ErrInvalidManualAdjust, req.FlowKind)
	}
	if req.Op != ManualOpSetCash && req.FlowKind != "" {
		return ManualAdjustResult{}, fmt.Errorf("%w: 仅 set_cash 允许 flow_kind（op=%q）", ErrInvalidManualAdjust, req.Op)
	}
	code := strings.TrimSpace(req.TsCode)
	if req.Op == ManualOpEditFields {
		// 直接编辑：代码必须合法；三格至少给一格（全 nil 是空操作，拒掉让调用方明确意图）；
		// 成本价必须 >0（0/负让它和"没填"同形，是假账）；锚点/最高价允许 0（=「—」，显式清空）。
		if !validManualTsCode(code) {
			return ManualAdjustResult{}, fmt.Errorf("%w: ts_code=%q 为空或非法格式（应为 6位数字+.SH/.SZ/.BJ）",
				ErrInvalidManualAdjust, req.TsCode)
		}
		if req.AnchorPrice == nil && req.HighestPrice == nil && req.CostPrice == nil {
			return ManualAdjustResult{}, fmt.Errorf("%w: edit_fields 至少要给一格（anchor_price / highest_price / cost_price）",
				ErrInvalidManualAdjust)
		}
		if req.CostPrice != nil && *req.CostPrice <= 0 {
			return ManualAdjustResult{}, fmt.Errorf("%w: %s 的成本价 %.2f 非法（必须 >0；要清空成本请用清仓，不是填 0）",
				ErrInvalidManualAdjust, code, *req.CostPrice)
		}
		for name, p := range map[string]*float64{"anchor_price": req.AnchorPrice, "highest_price": req.HighestPrice} {
			if p != nil && (*p < 0 || math.IsNaN(*p) || math.IsInf(*p, 0)) {
				return ManualAdjustResult{}, fmt.Errorf("%w: %s 的 %s=%.2f 非法（0=清空读数；不许负数/NaN）",
					ErrInvalidManualAdjust, code, name, *p)
			}
		}
	} else if req.Op == ManualOpSetAnchor {
		// set_anchor 与 set_cash 同属"不带股数"的动作：只要求代码合法 + 成交价为正。
		if !validManualTsCode(code) {
			return ManualAdjustResult{}, fmt.Errorf("%w: ts_code=%q 为空或非法格式（应为 6位数字+.SH/.SZ/.BJ）",
				ErrInvalidManualAdjust, req.TsCode)
		}
		if req.Price <= 0 {
			return ManualAdjustResult{}, fmt.Errorf("%w: %s 的锚点价 %.2f 非法", ErrInvalidManualAdjust, code, req.Price)
		}
	} else if req.Op != ManualOpSetCash {
		if !validManualTsCode(code) {
			return ManualAdjustResult{}, fmt.Errorf("%w: ts_code=%q 为空或非法格式（应为 6位数字+.SH/.SZ/.BJ）",
				ErrInvalidManualAdjust, req.TsCode)
		}
		if req.Qty <= 0 {
			return ManualAdjustResult{}, fmt.Errorf("%w: %s 的 qty=%d 必须为正（清仓请用清仓动作，不是填 0）",
				ErrInvalidManualAdjust, code, req.Qty)
		}
		if req.Price <= 0 {
			return ManualAdjustResult{}, fmt.Errorf("%w: %s 的成交价 %.2f 非法（改账要记真实成交价）",
				ErrInvalidManualAdjust, code, req.Price)
		}
	} else if req.Cash == nil {
		return ManualAdjustResult{}, fmt.Errorf("%w: set_cash 必须带 available_cash", ErrInvalidManualAdjust)
	} else if *req.Cash < 0 {
		return ManualAdjustResult{}, fmt.Errorf("%w: 可用资金为负（%.2f）", ErrInvalidManualAdjust, *req.Cash)
	}

	tx, err := d.db.Begin()
	if err != nil {
		return ManualAdjustResult{}, err
	}
	defer tx.Rollback()

	base, err := d.readManualBaseline(tx, userID, code)
	if err != nil {
		return ManualAdjustResult{}, err
	}

	res := ManualAdjustResult{Op: req.Op, TsCode: code, SeededFrom: base.posSeeded, CashSeeded: base.cashSeeded, FlowKind: req.FlowKind}

	if req.Op == ManualOpSetCash {
		// 直接改资金：不动持仓。资金基线在这里没有"继承柜台"的问题——owner 就是在给一个终值。
		res.Cash = base.cash
		res.CashAfter = *req.Cash
		res.AmountDelta = *req.Cash - base.cash
		if err := d.writeManualCash(tx, userID, *req.Cash, base, req.AsOf, req.TotalAsset); err != nil {
			return res, err
		}
		if err := insertManualFlow(tx, userID, day, "", req.Op, "资金", 0, 0, res.AmountDelta, res.CashAfter,
			base.cashSeeded, req.AsOf, req.FlowKind); err != nil {
			return res, err
		}
		res.PositionRows = base.posRowsAfter
		if err := tx.Commit(); err != nil {
			return res, err
		}
		return res, nil
	}

	if req.Op == ManualOpSetAnchor {
		// 显式改锚：不动持仓、不动成本、不动资金，只改 anchor_price / anchor_source。
		// 这是"导入行/老行"唯一能补锚点的入口（add 永久冻结、new 只在建行那一刻写）。
		if !base.posFound {
			return res, fmt.Errorf("%w: %s 不在账上，无法设锚点（先用「改账·新增」建仓）",
				ErrInvalidManualAdjust, code)
		}
		if err := d.writeManualAnchor(tx, userID, code, req.Price, req.AsOf); err != nil {
			return res, err
		}
		// 回显：set_anchor 只改锚点，其余字段原样带回（录入人当场看见"这一笔改了什么、
		// 什么没动）。数量/成本/资金三者一律取基线值，不做任何推算。
		res.Qty = base.pos.Qty
		res.CostPrice = base.pos.CostPrice
		res.Price = req.Price
		res.DealQty = 0
		res.Cash = base.cash
		res.CashAfter = base.cash
		res.AmountDelta = 0
		res.AnchorPrice = req.Price
		res.HighestPrice = base.pos.HighestPrice
		res.PositionRows = base.posRowsAfter
		if err := insertManualFlow(tx, userID, day, code, req.Op, "锚点", 0, req.Price, 0, base.cash,
			base.posSeeded, req.AsOf, ""); err != nil {
			return res, err
		}
		if err := tx.Commit(); err != nil {
			return res, err
		}
		return res, nil
	}

	if req.Op == ManualOpEditFields {
		// 直接编辑历史行的锚点/最高价/成本价：只改显式给的三格，qty/资金一律不碰。
		// 这三格是"存量事实"，加减仓不再间接改写它们（owner 2026-12-04）；
		// 老行补锚点/纠错最高价/修成本价都走这里，而不是靠再记一笔假成交。
		if !base.posFound {
			return res, fmt.Errorf("%w: %s 不在账上，无法直接编辑（先用「改账·新增」建仓）",
				ErrInvalidManualAdjust, code)
		}
		if err := d.writeManualPositionFields(tx, userID, code, req, req.AsOf); err != nil {
			return res, err
		}
		// 回显以基线为准逐格覆盖：没给的字段带回原值（证明没动），给了的带回新值。
		res.Qty = base.pos.Qty
		res.CostPrice = base.pos.CostPrice
		res.AnchorPrice = base.pos.AnchorPrice
		res.HighestPrice = base.pos.HighestPrice
		res.DealQty = 0
		res.Price = 0
		if req.CostPrice != nil {
			res.CostPrice = *req.CostPrice
		}
		if req.AnchorPrice != nil {
			res.AnchorPrice = *req.AnchorPrice
		}
		if req.HighestPrice != nil {
			res.HighestPrice = *req.HighestPrice
		}
		res.Cash = base.cash
		res.CashAfter = base.cash
		res.AmountDelta = 0
		res.PositionRows = base.posRowsAfter
		if err := insertManualFlow(tx, userID, day, code, req.Op, "直接编辑", 0, 0, 0, base.cash,
			base.posSeeded, req.AsOf, ""); err != nil {
			return res, err
		}
		if err := tx.Commit(); err != nil {
			return res, err
		}
		return res, nil
	}

	// ── 持仓类动作 ──
	// 资金基线：既无手动行又无柜台读数时**拒**，不许从 0 起算。
	// 为什么：从 0 起算会让"卖出一笔"凭空造出现金，而"买出一笔"直接判负数——
	// 两个方向都是假账，且都朝着放钱的方向错。给一句可操作的拒绝，比给一个能算的错数有用。
	if base.cashSeeded == ManualSeedNone {
		return res, fmt.Errorf("%w: 可用资金既没有手动行也读不到柜台值，无法联动；请先用「直接改资金」录入基线",
			ErrInvalidManualAdjust)
	}
	newQty := base.pos.Qty
	newCost := base.pos.CostPrice
	// §MANUAL-ANCHOR-HIGH：锚点默认**原样保留**（add/reduce/tp 都不许改它）；
	// 只有 new 与 set_anchor 会写新锚点。最高价只增不减，new/add 用本笔价参与比较。
	newAnchor := base.pos.AnchorPrice
	newAnchorSrc := base.pos.AnchorSource
	newHighest := base.pos.HighestPrice
	deleted := false
	var delta float64
	var side string

	switch req.Op {
	case ManualOpNew:
		if base.posFound && base.posSeeded == ManualSeedCounter {
			// 柜台账里有这一码 ⇒ "新增"其实是在给已有仓位记一笔，走 add 才是加权语义。
			// （柜台行不是"上一次该票记录"，不适用同票覆盖：覆盖柜台证据是写面红线，见文件头边界 1。）
			return res, fmt.Errorf("%w: %s 柜台账里已有持仓（%d 股），请用「加仓」改账（新增只用于柜台从未回报过的票）",
				ErrInvalidManualAdjust, code, base.pos.Qty)
		}
		// 2026-11-10 owner 需求（同票覆盖）：手动新增遇到同一股票（手动账已有行）时，
		// 清空上一次该票记录（清零）后录入本次——不合并、不叠加。
		// 「清零」含资金联动：上一次录入占用的现金按 行量×成本 返还，再按本次录入扣减，
		// 账上只体现"最新这一次录入"的净效果（流水仍逐笔留痕，可回溯被清掉的那笔）。
		// 成本直接取本次价（不与旧成本加权），名字沿用旧行（COALESCE 语义不变）。
		// English: op=new on a code already in the manual book REPLACES the previous record —
		// the old entry's cash effect (qty×cost) is refunded and the new entry charged; no merge.
		if base.posFound {
			res.Replaced = true
			side = "买入"
			newQty = req.Qty
			newCost = req.Price
			// 同票覆盖＝重新建仓，锚点按本次录入价重新冻结（旧记录已被清零）。
			newAnchor, newAnchorSrc = req.Price, ManualAnchorSource
			if req.Price > newHighest {
				newHighest = req.Price
			}
			delta = float64(base.pos.Qty)*base.pos.CostPrice - float64(req.Qty)*req.Price
			break
		}
		side = "买入"
		newQty = req.Qty
		newCost = req.Price
		newAnchor, newAnchorSrc = req.Price, ManualAnchorSource
		if req.Price > newHighest {
			newHighest = req.Price
		}
		delta = -float64(req.Qty) * req.Price
	case ManualOpAdd:
		if !base.posFound {
			return res, fmt.Errorf("%w: %s 既不在手动账也不在柜台账，请用「改账·新增」建仓", ErrInvalidManualAdjust, code)
		}
		side = "买入"
		// 加权成本：旧成本为 0（没填）时不能参与加权，否则会把新价稀释成 0。
		// §COST-BASIS（2026-12-04）：与真实账**同一个**纯函数（手动账没有费用腿，fee=0）。
		// 以前这里是就地一份加权公式，与 real_positions 的 (额+费)/量 是两本账；
		// 同一笔买入在"柜台可达/不可达"两种形态下成本会差一个费用腿，切账本那天止损线会跳。
		// 旧成本为 0（没填）时**不能**参与加权——那会把新价稀释成 0（本用例锁的就是这条）。
		if base.pos.CostPrice <= 0 {
			newCost = req.Price
		} else if c, ok := WeightedCost(base.pos.CostPrice*float64(base.pos.Qty), base.pos.Qty, req.Price, 0, req.Qty); ok {
			newCost = c
		} else {
			newCost = req.Price
		}
		newQty = base.pos.Qty + req.Qty
		// §MANUAL-ANCHOR-HIGH（owner 2026-12-04 定稿）：加仓**只动成本价**——
		// 锚点是开仓/人改的事实，最高价由云端每轮按真实行情记录，两者都不许被一笔"账面上
		// 的买入"改写。旧实现在这里用 req.Price 抬 newHighest，等于拿人敲的成交价冒充
		// 盘中最高价（尤其成交价填的是历史补录价时，屏上最高价会凭空跳到旧价）。
		// 老行若要纠错，走 edit_fields 直接编辑；盘中真新高由云端行情腿抬高。
		delta = -float64(req.Qty) * req.Price
	case ManualOpReduce, ManualOpTp:
		if !base.posFound {
			return res, fmt.Errorf("%w: %s 不在账上，减不了", ErrInvalidManualAdjust, code)
		}
		side = "卖出"
		if req.Qty > base.pos.Qty {
			return res, fmt.Errorf("%w: %s 减仓 %d 股超过持仓 %d 股", ErrInvalidManualAdjust, code, req.Qty, base.pos.Qty)
		}
		// §F16 同口径：卖出必须整手，除非这一笔就是把整行卖光（残股清仓走 close）。
		if req.Qty < 100 && req.Qty != base.pos.Qty {
			return res, fmt.Errorf("%w: %s 卖出 %d 股不足一手；要清残股请用「清仓」", ErrInvalidManualAdjust, code, req.Qty)
		}
		newQty = base.pos.Qty - req.Qty
		delta = float64(req.Qty) * req.Price
		if newQty == 0 {
			deleted = true
		}
	case ManualOpClose:
		if !base.posFound {
			return res, fmt.Errorf("%w: %s 不在账上，无需清仓", ErrInvalidManualAdjust, code)
		}
		side = "卖出"
		// 清仓量一律取**账上现量**，不取请求量：请求量与现量不一致说明两端读到的账不同步，
		// 此时按请求量算钱会把一笔说不清的差额加进现金。
		newQty = 0
		deleted = true
		delta = float64(base.pos.Qty) * req.Price
		req.Qty = base.pos.Qty
	}

	res.Deleted = deleted
	res.Qty = newQty
	res.CostPrice = newCost
	res.AnchorPrice = newAnchor
	res.HighestPrice = newHighest
	res.Price = req.Price
	res.DealQty = req.Qty
	res.Cash = base.cash
	res.CashAfter = base.cash + delta
	res.AmountDelta = delta

	// 三写一事务：持仓行 → 资金行 → 当日改账流水。拆开任何一步都会留下
	// 「持仓变了、资金没变」或「账变了、流水查不到」的半态；提交失败整笔回滚。
	// English: position, cash and the day-keyed flow row are written in ONE transaction.
	if err := d.writeManualPosition(tx, userID, code, base, newQty, newCost, newAnchor, newAnchorSrc, newHighest, deleted, req.AsOf); err != nil {
		return res, err
	}
	if err := d.writeManualCash(tx, userID, res.CashAfter, base, req.AsOf, nil); err != nil {
		return res, err
	}
	if err := insertManualFlow(tx, userID, day, code, req.Op, side, req.Qty, req.Price, delta, res.CashAfter,
		base.posSeeded, req.AsOf, ""); err != nil {
		return res, err
	}
	rows, err := countManualPositions(tx, userID)
	if err != nil {
		return res, err
	}
	res.PositionRows = rows
	if err := tx.Commit(); err != nil {
		return res, err
	}
	return res, nil
}

// readManualBaseline 在同一事务里读持仓基线与资金基线，并点名各自从哪本来。
// 柜台账兜底只在手动账**没有**该码行时启用：柜台为准的前提是读侧选源，写侧继承一次基线
// 不等于此后一直跟柜台走（下一次改账仍先读手动行）。
func (d *DB) readManualBaseline(tx *sql.Tx, userID, code string) (manualBaseline, error) {
	var b manualBaseline
	// 手动持仓行数（改后回显用，先读一次当前值即可，写完后另有 count 复核）
	var err error
	if b.posRowsAfter, err = countManualPositions(tx, userID); err != nil {
		return b, err
	}
	var qty int
	var cost, anchor, highest float64
	var anchorSrc, name, asof string
	// §MANUAL-ANCHOR-HIGH：基线必须把锚点/最高价一起读出来。漏读的后果不是"显示为空"——
	// add/reduce 会把读到的 0 原样写回，等于**每一笔改账都清空锚点**（实测：加仓后锚点变 0）。
	err = tx.QueryRow(`SELECT name, qty, cost_price, asof, COALESCE(anchor_price,0),
		COALESCE(highest_price,0), COALESCE(anchor_source,'') FROM manual_positions WHERE user_id = ? AND ts_code = ?`,
		userID, code).Scan(&name, &qty, &cost, &asof, &anchor, &highest, &anchorSrc)
	switch {
	case err == nil:
		b.pos = ManualPosition{TsCode: code, Name: name, Qty: qty, CostPrice: cost,
			AnchorPrice: anchor, HighestPrice: highest, AnchorSource: anchorSrc}
		b.posFound = true
		b.posSeeded = ManualSeedManual
	case errors.Is(err, sql.ErrNoRows):
		// 手动账没这一码 ⇒ 试柜台账（桥断时 real_positions 停在最后一次回报，正是断链当天的真实持仓）。
		var rqty int
		var rcost, ranchor, rhighest float64
		var ranchorSrc string
		rerr := tx.QueryRow(`SELECT name, qty, cost_price, COALESCE(anchor_price,0),
			COALESCE(highest_price,0), COALESCE(anchor_source,'') FROM real_positions WHERE user_id = ? AND ts_code = ?`,
			userID, code).Scan(&name, &rqty, &rcost, &ranchor, &rhighest, &ranchorSrc)
		if rerr == nil && rqty > 0 {
			b.pos = ManualPosition{TsCode: code, Name: name, Qty: rqty, CostPrice: rcost,
				AnchorPrice: ranchor, HighestPrice: rhighest, AnchorSource: ranchorSrc}
			b.posFound = true
			b.posSeeded = ManualSeedCounter
		} else {
			b.pos = ManualPosition{TsCode: code}
			b.posSeeded = ManualSeedNone
		}
	default:
		return b, fmt.Errorf("read manual position baseline: %w", err)
	}

	// 资金基线同理：无手动行时从柜台 real_account 种子，且 cash_filled=false 不冒充
	// 「用户确认过余额」；种子来源随流水落库，事后能对清这段空白是谁给的。
	// English: cash baseline is seeded from the counter row when absent, never faked as confirmed.
	var cash float64
	var filled int
	accErr := tx.QueryRow(`SELECT available_cash, cash_filled FROM manual_account WHERE user_id = ?`, userID).
		Scan(&cash, &filled)
	switch {
	case accErr == nil:
		b.cash = cash
		b.cashFilled = filled != 0
		if b.cashFilled {
			b.cashSeeded = ManualSeedManual
		}
	case !errors.Is(accErr, sql.ErrNoRows):
		return b, fmt.Errorf("read manual cash baseline: %w", accErr)
	}
	if !b.cashFilled {
		// 手动资金不可用（没行 / 有行但没填）⇒ 从柜台资金继承一次基线。
		var counterCash float64
		cErr := tx.QueryRow(`SELECT available_cash FROM real_account WHERE user_id = ?`, userID).Scan(&counterCash)
		if cErr == nil {
			b.cash = counterCash
			b.cashSeeded = ManualSeedCounter
		} else if !errors.Is(cErr, sql.ErrNoRows) {
			return b, fmt.Errorf("read counter cash baseline: %w", cErr)
		} else {
			b.cashSeeded = ManualSeedNone
		}
	}
	return b, nil
}

// writeManualPosition 写回该码的持仓行；deleted=true 时删行（清单里不留 0 股行，与全量语义同纪律）。
func (d *DB) writeManualPosition(tx *sql.Tx, userID, code string, base manualBaseline,
	qty int, cost, anchor float64, anchorSrc string, highest float64, deleted bool, asof string) error {
	if deleted {
		_, err := tx.Exec(`DELETE FROM manual_positions WHERE user_id = ? AND ts_code = ?`, userID, code)
		if err != nil {
			return fmt.Errorf("delete manual position %s: %w", code, err)
		}
		return nil
	}
	_, err := tx.Exec(`INSERT INTO manual_positions
		(ts_code, name, qty, cost_price, source, asof, updated_at, user_id, anchor_price, highest_price, anchor_source)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(ts_code, user_id) DO UPDATE SET
			name=COALESCE(NULLIF(excluded.name,''), manual_positions.name),
			qty=excluded.qty,
			cost_price=excluded.cost_price,
			asof=excluded.asof,
			updated_at=excluded.updated_at,
			-- 改账路径的锚点是**调用方算好的终值**（new/set_anchor 写新值，其余沿用旧值），
			-- 所以这里直接取 excluded；"新值没给就保持旧值"的冻结语义由 AdjustManualBook 保证。
			anchor_price=excluded.anchor_price,
			anchor_source=excluded.anchor_source,
			-- 最高价即便在改账路径也只增不减（两次改账之间行情腿可能已抬到更高）。
			highest_price=CASE WHEN excluded.highest_price > manual_positions.highest_price
				THEN excluded.highest_price ELSE manual_positions.highest_price END`,
		code, strings.TrimSpace(base.pos.Name), qty, cost, ManualSourceLabel, asof, ManualNow(), userID,
		anchor, highest, anchorSrc)
	if err != nil {
		return fmt.Errorf("upsert manual position %s: %w", code, err)
	}
	return nil
}

// writeManualAnchor 只改锚点与来源（set_anchor 专用）。
// 单独一个写点而不是复用 writeManualPosition：set_anchor 不碰 qty/cost/highest，
// 塞进持仓 upsert 会顺带把成本与数量重写一遍（哪怕值相同，也让"这一笔改了什么"变得不可读）。
// English: anchor-only update; quantity/cost/highest are untouched by definition.
func (d *DB) writeManualAnchor(tx *sql.Tx, userID, code string, anchor float64, asof string) error {
	_, err := tx.Exec(`UPDATE manual_positions
		SET anchor_price=?, anchor_source=?, asof=?, updated_at=?
		WHERE user_id=? AND ts_code=?`,
		anchor, ManualAnchorSource, asof, ManualNow(), userID, code)
	if err != nil {
		return fmt.Errorf("set manual anchor %s: %w", code, err)
	}
	return nil
}

// writeManualPositionFields 直接编辑历史行的锚点/最高价/成本价（edit_fields 专用）。
//
// 为什么独立写点而不复用 writeManualPosition / writeManualAnchor：
//   - writeManualPosition 的 highest_price 带"只增不减"守卫，用户要把录错的高价改对（下调）会被挡；
//   - 它还会重写 qty/cost/name，edit_fields 只动显式给的三格，其余一格不许碰；
//   - 动态拼 SET 只列非 nil 字段，SQL 形状与"这次改了什么"一一对应，事后可读。
//
// 锚点来源随之联动：给正数锚点⇒ manual_entry；显式给 0⇒清空来源（否则"—"仍带有效来源）；
// 没给锚点⇒来源原样保留。持有者用 RowAffected 之外的存在性校验（调用前已读基线）。
func (d *DB) writeManualPositionFields(tx *sql.Tx, userID, code string, req ManualAdjustReq, asof string) error {
	sets := []string{"asof=?", "updated_at=?"}
	args := []any{asof, ManualNow()}
	if req.AnchorPrice != nil {
		sets = append(sets, "anchor_price=?", "anchor_source=?")
		src := ""
		if *req.AnchorPrice > 0 {
			src = ManualAnchorSource
		}
		args = append(args, *req.AnchorPrice, src)
	}
	if req.HighestPrice != nil {
		sets = append(sets, "highest_price=?")
		args = append(args, *req.HighestPrice)
	}
	if req.CostPrice != nil {
		sets = append(sets, "cost_price=?")
		args = append(args, *req.CostPrice)
	}
	args = append(args, userID, code)
	query := "UPDATE manual_positions SET " + strings.Join(sets, ", ") + " WHERE user_id=? AND ts_code=?"
	if _, err := tx.Exec(query, args...); err != nil {
		return fmt.Errorf("edit manual position fields %s: %w", code, err)
	}
	return nil
}

// writeManualCash 写回账户资金。
// total_asset 刻意**不**在这里推算：它是"现金+市值"的合计，改账只动了现金与若干持仓行，
// 拿不到实时价就算不出市值，凭空写一个合计会让下游展示读到一个自相矛盾的数
// （与 manual_book.go 里"只带总资产会被拒"同取向：宁可不动，不许猜）。
func (d *DB) writeManualCash(tx *sql.Tx, userID string, cash float64, base manualBaseline, asof string, totalAsset *float64) error {
	// 2026-11-11 owner 需求：资金也要能完整维护（可用资金 + 总资产）。总资产只能由人显式
	// 填；不填时插入 0、更新时保留旧值，绝不按"现金+成本"推算一个假的市值合计。
	// English: total_asset is written only when explicitly supplied by the user.
	ta := 0.0
	query := `INSERT INTO manual_account
		(user_id, available_cash, total_asset, cash_filled, source, asof, updated_at)
		VALUES (?, ?, ?, 1, ?, ?, ?)
		ON CONFLICT(user_id) DO UPDATE SET
			available_cash=excluded.available_cash,
			cash_filled=1,
			asof=excluded.asof,
			updated_at=excluded.updated_at`
	if totalAsset != nil {
		ta = *totalAsset
		query = `INSERT INTO manual_account
		(user_id, available_cash, total_asset, cash_filled, source, asof, updated_at)
		VALUES (?, ?, ?, 1, ?, ?, ?)
		ON CONFLICT(user_id) DO UPDATE SET
			available_cash=excluded.available_cash,
			total_asset=excluded.total_asset,
			cash_filled=1,
			asof=excluded.asof,
			updated_at=excluded.updated_at`
	}
	_, err := tx.Exec(query, userID, cash, ta, ManualSourceLabel, asof, ManualNow())
	if err != nil {
		return fmt.Errorf("upsert manual cash: %w", err)
	}
	return nil
}

// insertManualFlow 落一行改账流水（当日 T+1 扣减与资金联动的唯一凭据）。
func insertManualFlow(tx *sql.Tx, userID, day, code, op, side string, qty int, price, delta, cashAfter float64, seededFrom, asof, flowKind string) error {
	_, err := tx.Exec(`INSERT INTO manual_flows
		(user_id, day, ts_code, op, side, qty, price, amount_delta, cash_after, seeded_from, asof, created_at, flow_kind)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		userID, day, code, op, side, qty, price, delta, cashAfter, seededFrom, asof, ManualNow(), flowKind)
	if err != nil {
		return fmt.Errorf("insert manual flow: %w", err)
	}
	return nil
}

// countManualPositions 该账号手动持仓行数（改后回显）。
func countManualPositions(tx *sql.Tx, userID string) (int, error) {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM manual_positions WHERE user_id = ?`, userID).Scan(&n); err != nil {
		return 0, fmt.Errorf("count manual positions: %w", err)
	}
	return n, nil
}

// ManualFlowsForUser 读某账号某交易日之后的改账流水（读数面与人工对账用，倒序）。
// day 为空＝不限日。上限 500 行：这是"一个人改过哪些"的回看面，不是导出面；
// 超限时调用方必须显式翻页或按日收窄，静默截断会让人把"没显示"读成"没改过"。
func (d *DB) ManualFlowsForUser(userID, day string) ([]ManualFlow, error) {
	if err := d.ensureManualBook(); err != nil {
		return nil, err
	}
	q := `SELECT id, user_id, day, ts_code, op, side, qty, price, amount_delta, cash_after, seeded_from, asof, created_at, flow_kind
		FROM manual_flows WHERE user_id = ?`
	args := []any{userID}
	if day != "" {
		q += ` AND day = ?`
		args = append(args, day)
	}
	q += ` ORDER BY id DESC LIMIT 500`
	rows, err := d.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ManualFlow
	for rows.Next() {
		var f ManualFlow
		if err := rows.Scan(&f.ID, &f.UserID, &f.Day, &f.TsCode, &f.Op, &f.Side, &f.Qty, &f.Price,
			&f.AmountDelta, &f.CashAfter, &f.SeededFrom, &f.AsOf, &f.CreatedAt, &f.FlowKind); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
