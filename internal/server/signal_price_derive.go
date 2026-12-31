// signal_price_derive.go —— 成交信号价按烘焙线推导（§SIGNAL-PRICE-DERIVE-20261203）。
//
// 为什么需要这一层：载体自闭环这条腿**没有 orders 行**（下单发生在盒子上，云端只收到成交
// 导出）。于是 `fills.signal_price/signal_label/signal_kind` 三列在载体成交上恒空，
// 台账回答不了"这笔是按什么价、哪条腿做的决策"。
//
// 四档价格来源的优先级（与 store.SignalPrice* 常量一一对应）：
//
//	① 委托行（orders.signal_price）——云端下单时点的信号原值，最可信（source=signal）；
//	② 载体备注回传的精确价——probe 通过后才有（source=exact，本文件不产生）；
//	③ **本文件**：按当日烘焙参数反推载体真正挂在哪个价（source=line）；
//	④ 取不到 → 0 + missing。**绝不用成交价 / 现价顶替**——那会让"复盘信号质量"变成
//	   "看成交价"，等于自己骗自己。
//
// 线价推导与载体 `qmt_gateway/local_executor.py` 的四条腿同口径（dir=0 基线）：
//
//	止损  cost × stop_loss_ratio                （即 −7%）
//	减仓  cost × reduce_position_ratio          （即 −4%）
//	止盈  有 tp_pct：open × (1 + tp_pct/100)；无 tp_pct：peak × (1 − half_retr/100)
//	清剩余 有 tp_pct：peak − open × giveback_pp/100；无 tp_pct：peak × (1 − clear_retr/100)
//
// 两处刻意的口径说明（改之前先读完）：
//
//   - **basis 用 `real_positions.cost_price`**：载体 `rule_stop_loss`/`rule_reduce_position`
//     读的是 `position_cost`（冻结基座）；止盈两腿读 `_tp_cost_of`（优先 tp_plan.open_price，
//     缺失回退 position_cost）——这里同序，只是把"缺"换成 cost_price。
//   - **不做信号位移**：载体在成交时点没有把 `dir` 留痕，位移量无从复原。这里按 dir=0
//     （未位移基线）推导并标 `source=line`——它表示"按当日烘焙线推的"，不是"精确到分"。
//     exact 档要等载体备注回传 `p<价>`（signal_price_exact_enabled）。
//
// English: derive a fill's signal price from the baked trigger lines when the order row is
// absent (carrier self-closed fills). Basis is the pre-fill cost; direction shift is not
// reconstructable at fill time, so the value is the un-shifted baseline and marked `line`.
package server

import (
	"bufio"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"quant-trading-v2/internal/assetclass"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/store"
)

// carrierTPPlanEntry 账号级烘参 `params.tp_plan` 的单票条目。
//
// 真源：`scripts/carrier_hot_reload_gz.py::bake_tp_plan`（云端按 fills 重放净头寸算好），
// 回存：`scripts/carrier_bake_fanout_gz.py::persist_account_state` 写
// `<DataDir>/accounts/<uid>/carrier_params_runtime.json`。
// 只解这一个键：运行时文件约 19MB（整份烘参），逐笔全量解码会把成交回报拖成秒级。
type carrierTPPlanEntry struct {
	Strategy string `json:"strategy"`
	OpenDate string `json:"open_date"`
	// Stage 1＝已经卖过一半（阶梯第二段）。
	Stage int `json:"stage"`
	// Peak 开仓日至今的最高价（止盈两腿的"无战法止盈点"基准）。
	Peak float64 `json:"peak"`
	// TPPct 战法自己的止盈点（百分点）；nil/0＝这只票没有战法止盈点。
	TPPct *float64 `json:"tp_pct"`
	// Manual 手动仓：阶梯整条不参与（载体 `tp_manual` 一票否决）。
	Manual bool `json:"manual"`
	// OpenPrice 当前建仓段的起点价（止盈 pnl 的分母）；缺失回退 cost_price。
	OpenPrice float64 `json:"open_price"`
	// §CAPITAL-TURNOVER-OBS：持仓交易龄唯一真源（权威日历烘焙，缺数不画 0）。
	IdleHoldSessions     *int   `json:"idle_hold_sessions"`
	IdleCalendarComplete *bool  `json:"idle_calendar_complete"`
	IdleCalendarAsOf     string `json:"idle_calendar_asof"`
	IdleCalendarVersion  string `json:"idle_calendar_version"`
}

// carrierTPPlanFile 一份运行时烘参的缓存条目：mtime+size 是失效判据（原子写换了 inode，
// 但 mtime/size 一定变；只认 mtime 会在同秒两次烘焙时漏掉）。
type carrierTPPlanFile struct {
	modTime time.Time
	size    int64
	plan    map[string]map[string]carrierTPPlanEntry
}

// carrierTPPlanFor 返回账号的止盈梯子计划（日 → 6 位裸码 → 条目）；读不到返回 nil（弃权）。
//
// 缓存口径照 `internal/data/sector_map.go::SectorMapCache`：成交事件成串到达，
// 逐笔重解 19MB 不可接受；文件没变就复用上一份，变了才重读。
// 读坏/半截文件**不进缓存**（下一次再试），也不返回部分结果——半份计划会让峰值读成 0，
// 进而把止盈线推成 0 元，比"没有价"更糟。
// English: lazily cached `params.tp_plan`; nil on any read/parse failure (fail-closed).
func (s *Server) carrierTPPlanFor(uid string) map[string]map[string]carrierTPPlanEntry {
	if s.cacheDir == "" || strings.TrimSpace(uid) == "" {
		return nil
	}
	if filepath.Base(uid) != uid || strings.ContainsAny(uid, `/\`) {
		return nil
	}
	path := filepath.Join(s.cacheDir, "accounts", uid, "carrier_params_runtime.json")
	st, err := os.Stat(path)
	if err != nil {
		return nil
	}
	s.carrierPlanMu.Lock()
	defer s.carrierPlanMu.Unlock()
	if c := s.carrierPlanCache[path]; c != nil && c.size == st.Size() && c.modTime.Equal(st.ModTime()) {
		return c.plan
	}
	fh, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer fh.Close()
	var doc struct {
		Params struct {
			TPPlan map[string]map[string]carrierTPPlanEntry `json:"tp_plan"`
		} `json:"params"`
	}
	// 1MB 读缓冲：19MB 的缩进 JSON 用默认 4KB 缓冲会退化成几十万次小读。
	if err := json.NewDecoder(bufio.NewReaderSize(fh, 1<<20)).Decode(&doc); err != nil {
		log.Printf("[signal-price] 烘参解析失败（本次弃权，不缓存）uid=%s err=%v", uid, err)
		return nil
	}
	if s.carrierPlanCache == nil {
		s.carrierPlanCache = map[string]*carrierTPPlanFile{}
	}
	s.carrierPlanCache[path] = &carrierTPPlanFile{modTime: st.ModTime(), size: st.Size(), plan: doc.Params.TPPlan}
	return doc.Params.TPPlan
}

// carrierTPPlanEntryOf 取某票在某个交易日的阶梯条目（找不到即弃权）。
func (s *Server) carrierTPPlanEntryOf(uid, code, day string) (carrierTPPlanEntry, bool) {
	if day == "" {
		return carrierTPPlanEntry{}, false
	}
	byCode := s.carrierTPPlanFor(uid)[day]
	if len(byCode) == 0 {
		return carrierTPPlanEntry{}, false
	}
	e, ok := byCode[assetclass.NormalizeBareCode(code)]
	return e, ok
}

// fillSignalAttribution 返回一笔成交应落库的信号四列（price/source/label/kind）。
//
// 顺序：委托行优先 → 缺哪项补哪项（推导）→ 仍缺就 missing。
// 返回的 source 与 price 始终成对：price=0 时 source 必为 missing，绝不出现
// "有来源没价"或"有价没来源"的半态（前端按 source 决定显示数字还是「—」）。
// English: order row first, derivation fills the gaps, missing otherwise; price/source stay paired.
func (s *Server) fillSignalAttribution(db *store.DB, uid, orderID, code, signalID, tradedAt string) (price float64, source, label, kind string) {
	// 委托行四列先读出来：价格只在它**没价**时才被推导覆盖（有价就是云端下单时点的真值），
	// 标签与腿身份则可以补空——委托行有价但没标签是历史常态，不是"不许补"。
	price, label, kind, source = db.OrderSignalAttribution(orderID, uid, code, tradedAt)
	day := cntime.CompactDay(tradeDayOfTradedAt(tradedAt))
	if day == "" {
		day = cntime.DayCompactOf(cntime.Now())
	}
	dKind := store.SignalKindOf(signalID)
	if dKind == store.SignalKindManual && kind != "" {
		// signal_id 认不出腿类（历史/怪形状）但委托行有腿：以委托行为准，别把它降成 manual。
		dKind = kind
	}
	legName := store.SignalLegName(dKind)
	dPrice, dSource, dStrategy := 0.0, store.SignalPriceMissing, ""
	var pos *store.RealPosition
	switch dKind {
	case store.SignalKindBuyStrategy:
		if _, _, key := store.SignalLabelOf(signalID); key != "" {
			dStrategy = key
		}
		if p := s.signalRecordPriceFor(uid, code, day); p > 0 {
			dPrice, dSource = p, store.SignalPriceSignal
		}
	case store.SignalKindTBuy, store.SignalKindTSell:
		// 做 T 不是战法：没有"入场战法"可拼，标签只留腿名（与引擎侧 tLLegName 同形）。
		if p := s.tRoundDecisionPriceFor(uid, code, day); p > 0 {
			dPrice, dSource = p, store.SignalPriceTDecision
		}
	case store.SignalKindSellStop, store.SignalKindSellReduce,
		store.SignalKindSellTP, store.SignalKindSellTPClear,
		store.SignalKindSellFactor, store.SignalKindSellLegacy:
		// 卖出腿的"来源战法"是这笔持仓的入场战法（signal_id 里那段是腿名，不是战法）。
		pos = s.realPositionByBareCode(db, uid, code)
		if pos != nil {
			dStrategy = strings.TrimSpace(pos.Strategy)
			if strings.Contains(dStrategy, "做T") {
				dStrategy = ""
			}
			if dStrategy == "" {
				if st := store.StrategyOfSignalID(pos.SignalID); st != "manual" && !strings.Contains(st, "做T") {
					dStrategy = st
				}
			}
		}
		switch dKind {
		case store.SignalKindSellStop, store.SignalKindSellReduce,
			store.SignalKindSellTP, store.SignalKindSellTPClear:
			if p, ok := s.sellLinePrice(uid, code, dKind, pos, day); ok {
				dPrice, dSource = p, store.SignalPriceLine
			} else if p := s.signalRecordPriceFor(uid, code, day); p > 0 {
				// 线推导弃权（缺成本 / 缺烘参 / 缺峰值）时退一档用当日决策价：
				// 宁可标"这是信号价"也不编一条线出来。
				dPrice, dSource = p, store.SignalPriceSignal
			}
		default:
			if p := s.signalRecordPriceFor(uid, code, day); p > 0 {
				dPrice, dSource = p, store.SignalPriceSignal
			}
		}
	}
	if price <= 0 && dPrice > 0 {
		price, source = dPrice, dSource
	}
	if kind == "" {
		kind = dKind
	}
	if label == "" && dKind != store.SignalKindManual {
		label = fillSignalLabel(dStrategy, legName)
	}
	if price <= 0 {
		source = store.SignalPriceMissing
	}
	if source == "" {
		source = store.SignalPriceMissing
	}
	return price, source, label, kind
}

// fillSignalLabel 拼「战法中文名·腿中文名」；战法未知时只留腿名（不写"未知战法"这种噪声）。
func fillSignalLabel(strategyKey, legName string) string {
	strategyKey = strings.TrimSpace(strategyKey)
	if strings.Contains(strategyKey, "做T") {
		strategyKey = ""
	}
	name := strings.TrimSpace(combat_agent.StrategyDisplayName(strategyKey))
	if name == "" {
		name = strings.TrimSpace(strategyKey)
	}
	leg := strings.TrimSpace(legName)
	switch {
	case name == "":
		return leg
	case leg == "":
		return name
	}
	return name + "·" + leg
}

// realPositionByBareCode 取成交**之前**的持仓行（成本/入场战法的基座）。
//
// 用整表 + 裸码匹配而不是 `RealPositionByCodeForUser(ts_code)`：成交导出里的 code
// 可能是 `600519.SH` 也可能是 6 位裸码，按裸码比对两种形态都能命中；持仓行数是个位数量级，
// 一次全读比猜后缀稳。`Qty<=0` 的僵尸行跳过（清仓后的残行不能当成本基座）。
func (s *Server) realPositionByBareCode(db *store.DB, uid, code string) *store.RealPosition {
	bare := assetclass.NormalizeBareCode(code)
	if bare == "" {
		return nil
	}
	positions, err := db.RealPositionsForUser(uid)
	if err != nil {
		return nil
	}
	for i := range positions {
		if positions[i].Qty > 0 && assetclass.NormalizeBareCode(positions[i].TsCode) == bare {
			return &positions[i]
		}
	}
	return nil
}

// sellLinePrice 按当日烘焙参数反推卖出腿真正挂在哪个价（dir=0 基线）。
//
// 返回 ok=false 表示**弃权**（缺成本、缺烘参、缺峰值、手动仓），调用方据此退到
// 当日决策价或 missing——绝不用 0 元当"线价"（0 会让前端画成"信号价 0.00"）。
// English: reconstruct the un-shifted sell line; ok=false means abstain, never a 0 price.
func (s *Server) sellLinePrice(uid, code, kind string, pos *store.RealPosition, day string) (float64, bool) {
	if pos == nil || pos.CostPrice <= 0 {
		return 0, false
	}
	cost := pos.CostPrice
	switch kind {
	case store.SignalKindSellStop:
		return cost * config.CarrierStopLossRatio(), true
	case store.SignalKindSellReduce:
		return cost * config.CarrierReduceRatio(), true
	}
	// 止盈两条腿要"峰值 + 止盈点 + 段起点价"三件，全部来自账号级烘参。
	entry, ok := s.carrierTPPlanEntryOf(uid, code, day)
	if !ok || entry.Manual || entry.Peak <= 0 {
		return 0, false
	}
	// 段起点价优先（与载体 `_tp_cost_of` 同序），缺失回退持仓成本。
	open := cost
	if entry.OpenPrice > 0 {
		open = entry.OpenPrice
	}
	scale := config.CarrierPctScale()
	if kind == store.SignalKindSellTP {
		// §14.1（2026-12-10 取消固定止盈）：烘焙侧 tp_pct 恒为 None ⇒ TPPct 恒 nil ⇒
		// 止盈线一律走"峰值回撤"这一支。上面的 TPPct>0 分支属**历史兼容**（旧烘参会带点），
		// 不再有生产来源；rollback 只需恢复烘焙读取即可复用。
		if entry.TPPct != nil && *entry.TPPct > 0 {
			return open * (1 + *entry.TPPct/scale), true
		}
		half, _ := tpRetrBands(code)
		return entry.Peak * (1 - half/scale), true
	}
	// SignalKindSellTPClear：有战法止盈点走"回吐百分点"，否则走"峰值回撤"。
	// §14.1：TPPct 恒 nil ⇒ 下面 `tp_giveback_pp` 那条分支已**不可达**（烘焙不再写 tp_pct）；
	// 保留代码是为回滚，不是活路径。活动路径只有最后一行"峰值回撤"。
	if entry.TPPct != nil && *entry.TPPct > 0 {
		px := entry.Peak - open*config.CarrierTPGivebackPP()/scale
		if px <= 0 {
			return 0, false
		}
		return px, true
	}
	_, clear := tpRetrBands(code)
	return entry.Peak * (1 - clear/scale), true
}

// tpRetrBands 返回该票的"卖一半 / 清剩余"峰值回撤档（百分比），板宽顺序 BSE → 双创 → 主板。
//
// 顺序与载体 `_tp_thresholds` 逐字一致：北交所前缀是一位的 '4'/'8' 加 '92'，双创是两位的
// '30'/'68'——先判双创在今天是等价的，但哪天有人往双创表里加一个裸 '8'，所有北交所票就会
// 静默变成 20cm 档。前缀表只认 `assetclass` 那一份，Go 侧不再抄第二张。
func tpRetrBands(code string) (half, clear float64) {
	switch assetclass.BoardKindOf(code) {
	case assetclass.BoardBSE:
		return config.CarrierTPTrailHalfRetrPct30(), config.CarrierTPTrailClearRetrPct30()
	case assetclass.BoardWide:
		return config.CarrierTPTrailHalfRetrPct20(), config.CarrierTPTrailClearRetrPct20()
	}
	return config.CarrierTPTrailHalfRetrPct(), config.CarrierTPTrailClearRetrPct()
}

// signalRecordPriceFor 读当日 `signal_records.json` 里某票的信号触发价。
//
// 只认**与成交同一交易日**的批次文件：跨日文件里的价是昨天的决策价，拿它冒充今天的
// 信号价等于给旧信号盖今天的戳。取该票最后一条价>0 的信号（批次按时间正序落盘）。
// English: the code's last positive signal price from the fill day's batch file; 0 otherwise.
func (s *Server) signalRecordPriceFor(uid, code, day string) float64 {
	if s.cacheDir == "" || uid == "" || day == "" || filepath.Base(uid) != uid {
		return 0
	}
	raw, err := os.ReadFile(filepath.Join(s.cacheDir, "accounts", uid, "signal_records.json"))
	if err != nil {
		return 0
	}
	var f struct {
		TradingDay string `json:"trading_day"`
		Records    []struct {
			Signals []struct {
				Code  string  `json:"code"`
				Price float64 `json:"price"`
			} `json:"signals"`
		} `json:"records"`
	}
	if json.Unmarshal(raw, &f) != nil {
		return 0
	}
	if cntime.CompactDay(f.TradingDay) != day {
		return 0
	}
	bare := assetclass.NormalizeBareCode(code)
	best := 0.0
	for _, rec := range f.Records {
		for _, sig := range rec.Signals {
			if sig.Price > 0 && assetclass.NormalizeBareCode(sig.Code) == bare {
				best = sig.Price
			}
		}
	}
	return best
}

// tRoundDecisionPriceFor 读实盘 T 账本里某票当日最近一轮的**开腿决策价**。
//
// 为什么是 DecisionPrice 而不是成交价：做 T 的"信号价"就是开腿那一刻的报价（载体/引擎
// 判线用的那个价），成交价含滑点，拿它当信号价会把滑点混进信号质量复盘。
// 账本跨日不复活：`day` 与成交日不同即弃权。
// English: the round's decision price (the price the leg was judged at), never the fill price.
func (s *Server) tRoundDecisionPriceFor(uid, code, day string) float64 {
	if s.cacheDir == "" || uid == "" || day == "" || filepath.Base(uid) != uid {
		return 0
	}
	raw, err := os.ReadFile(filepath.Join(s.cacheDir, "accounts", uid, "t_rounds_live.json"))
	if err != nil {
		return 0
	}
	var st struct {
		Day    string `json:"day"`
		Rounds []struct {
			Code          string  `json:"code"`
			DecisionPrice float64 `json:"decision_price"`
		} `json:"rounds"`
	}
	if json.Unmarshal(raw, &st) != nil {
		return 0
	}
	if cntime.CompactDay(st.Day) != day {
		return 0
	}
	bare := assetclass.NormalizeBareCode(code)
	best := 0.0
	for _, r := range st.Rounds {
		if r.DecisionPrice > 0 && assetclass.NormalizeBareCode(r.Code) == bare {
			best = r.DecisionPrice
		}
	}
	return best
}

// carrierPlanCacheReset 清空烘参缓存（只给测试用：同一进程内换数据目录时 mtime/size 可能撞车）。
func (s *Server) carrierPlanCacheReset() {
	s.carrierPlanMu.Lock()
	s.carrierPlanCache = nil
	s.carrierPlanMu.Unlock()
}
