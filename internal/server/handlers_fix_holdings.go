package server

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/display"
	"quant-trading-v2/internal/newsagent"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/report"
	"quant-trading-v2/internal/store"
	"sort"
	"strconv"
	"strings"
	"time"
)

// fixHolding 前端持仓格式的结构体。
// 包含持仓数量、成本价、现价、盈亏比例、止盈止损价等字段。
type fixHolding struct {
	Code      string  `json:"code"`       // 股票代码
	Name      string  `json:"name"`       // 股票名称
	Quantity  float64 `json:"quantity"`   // 持仓数量
	CostPrice float64 `json:"cost_price"` // 持仓成本价
	CurPrice  float64 `json:"cur_price"`  // 最新现价（兼容旧前端；来源见 price_kind）
	ChangePct float64 `json:"change_pct"` // 当日涨跌幅（%）
	PnlPct    float64 `json:"pnl_pct"`    // 持仓盈亏比例（%）
	// §C7 行情来源契约：live=真实现价 / cost=回退成本 / none=无价格。
	// quote_ok 表示是否有可用实时行情；change_ok/pnl_ok 分别表示涨跌幅/盈亏是否为有效读数。
	PriceKind     string       `json:"price_kind"`
	QuoteOK       bool         `json:"quote_ok"`
	ChangeOK      bool         `json:"change_ok"`
	PnlOK         bool         `json:"pnl_ok"`
	TakeProfitPct float64      `json:"take_profit_pct"` // 止盈百分比设置
	StopLossPct   float64      `json:"stop_loss_pct"`   // 止损百分比设置
	SignalActive  bool         `json:"signal_active"`   // 是否有活跃信号
	NSscore       float64      `json:"n_score"`         // N形策略评分
	DragonScore   float64      `json:"dragon_score"`    // 破局龙策略评分
	DbScore       float64      `json:"db_score"`        // 双凸策略评分
	DrScore       float64      `json:"dr_score"`        // 龙回头策略评分
	MScore        float64      `json:"m_score"`         // 动量策略评分
	TakeProfit    float64      `json:"take_profit"`     // 止盈目标价
	StopLoss      float64      `json:"stop_loss"`       // 止损价位
	HighestPrice  float64      `json:"highest_price"`   // 移动止盈基准（阶段最高价，开仓=入场价）
	RealizedPnl   float64      `json:"realized_pnl"`    // 该标的累计已实现盈亏（元）
	Lots          []report.Lot `json:"lots,omitempty"`  // 加仓批次明细
}

// handleFixGetHoldings 处理 GET /api/holdings 请求，返回当前持仓列表。
// 从执行日志中筛选状态为"持仓中"的记录，实时拉取最新股价计算盈亏。
// 同时关联信号数据，标注持仓是否有活跃信号。
//
// §E1 盈亏单轨（owner 裁决 2026-09-26）：响应新增 total_unrealized_pnl / pnl_offset / total_pnl
// 三个**后端算好的**汇总字段——旧版只给原料（各持仓现价/成本/数量 + total_realized_pnl），
// 总盈亏由前端逐 lots 自算再减 localStorage 里的私有校准值（Positions.jsx 旧 :173），
// 后端 summary 与前端展示是两套账。现在算式只在 paperPnlTotals 一处，前端只展示；
// 校准值本身收编进 pnl_offset_history 表（只追加留痕，见 store/pnl_offset.go）。
// pnl_offset 查库失败时 total_pnl 输出 null + pnl_offset_error 文案：绝不把"读数不可得"
// 折成 0 校准的假总数（§N-5 姿势），前端据此显示"—"。
func (s *Server) handleFixGetHoldings(w http.ResponseWriter, r *http.Request) {
	// §FIX-20261028-F01（2026-10-29）：本端点此前固定按运营账号返回（`s.operatorID()`），
	// 任何登录账号都能看到运营账号的持仓与可用资金（UAT 实弹：成员号与 admin 的读数
	// 逐字节同指纹，还拿到了 available_balance=42806.96）。现在按**请求者**取；
	// 无身份（内部调用/未登录装配）才回落运营账号。
	// 运营全量视角需要时走 /api/positions?scope=all（admin），本端点不再提供隐式全量。
	// §P1-11（2026-09-15）：available_balance 从 real_account 行读取（管理员手动改资金 /
	// 网关 account 回报共用一表），不再硬编码 0——此前编辑可用资金存不进、刷新即回 0。
	userID := requestUserID(r)
	if userID == "" {
		userID = s.operatorID()
	}
	acc, _ := s.realAccountFor(userID)
	holdings, realized, unrealized, offset, offErr := s.paperPnlTotals(userID)
	resp := map[string]interface{}{
		"holdings":             holdings,
		"available_balance":    r2(acc.AvailableCash),
		"total_realized_pnl":   realized,
		"total_unrealized_pnl": r2(unrealized),
		"pnl_offset":           r2(offset),
	}
	if offErr != nil {
		resp["total_pnl"] = nil
		resp["pnl_offset_error"] = "显示偏移量读数失败（总盈亏暂不可得，不代表没有校准记录）: " + offErr.Error()
	} else {
		resp["total_pnl"] = r2(realized + unrealized - offset)
	}
	writeJSON(w, 200, resp)
}

// paperPnlTotals §E1 纸面账户盈亏汇总的**唯一算式点**：GET /api/holdings 展示与「清零」端点
// 共用，杜绝两处各写一遍公式（那正是两套账的诞生方式）。
// 浮盈按**下发给前端的同一批字段**（r2 舍入后的 cost/cur/quantity）累加——保证前端把列表行
// 逐行相加与后端汇总**逐分对齐**，"单轨"才有可验证的含义。
// 返回值 offset 为当前生效的显示校准值；其查库错误单独回传（调用方决定降级展示，不静默折 0）。
//
// §FIX-20261028-F01（2026-10-29）：循环此前读 `ListFor("")` 后**不按账号过滤**，
// 于是 /api/holdings 对任何登录账号都返回全部账号的持仓行（UAT 实弹：成员号与 admin 的
// holdings 逐字节同指纹）。现在只取本账号；遗留 `user_id=<空串>` 的旧行归属运营账号
// （读时归一，不做数据迁移）。
// English: rows are scoped to userID; legacy rows with empty user_id belong to the operator.
func (s *Server) paperPnlTotals(userID string) (holdings []fixHolding, realized, unrealized, offset float64, offsetErr error) {
	logs := s.rpt.ListFor("")
	holdings = make([]fixHolding, 0)
	for _, l := range logs {
		if l.Status != "持仓中" {
			continue
		}
		owner := strings.TrimSpace(l.UserID)
		if owner == "" {
			owner = s.operatorID() // 账号级改造前的遗留行：按运营账号算
		}
		if userID != "" && owner != userID {
			continue
		}
		holdings = append(holdings, s.buildHolding(l, userID))
	}
	realized = r2(s.rpt.TotalRealizedPnl(userID))
	for _, h := range holdings {
		qty := h.Quantity
		if qty <= 0 {
			qty = 1 // 与旧前端自算同款兜底（quantity 缺失按 1），保证改前后读数可比
		}
		unrealized += (h.CurPrice - h.CostPrice) * qty
	}
	offset, offsetErr = s.realDB().LatestPnlOffset(userID)
	return holdings, realized, unrealized, offset, offsetErr
}

// fixPnlOffsetReq 「清零」校准请求（§E1）。二选一：reset=true 由后端按当前总盈亏取整入账
// （**不信任前端传来的算式结果**，这正是单轨的落点）；或显式 offset 值（带备注留痕）。
type fixPnlOffsetReq struct {
	Reset  bool    `json:"reset"`
	Offset float64 `json:"offset"`
	Note   string  `json:"note"`
}

// handleFixPnlOffset 处理 POST /api/holdings/pnl-offset（§E1，admin 守卫）：
// 把纸面总盈亏校准到 0（reset）或校准到指定偏移，**只追加留痕**（时间/操作账号/备注入库）。
// 旧版这一步只写 localStorage：换浏览器即丢、全程无痕，"手工校准"因而无法审计。
func (s *Server) handleFixPnlOffset(w http.ResponseWriter, r *http.Request) {
	var req fixPnlOffsetReq
	if _, ok := decodeStrictB(w, r, &req); !ok {
		return
	}
	// §MULTI-ADMIN：账户级写面按请求者归属，不再落到运营账号 operatorID。
	userID := requestUserID(r)
	if userID == "" {
		writeError(w, http.StatusForbidden, "无法确定账号")
		return
	}
	_, realized, unrealized, oldOff, offErr := s.paperPnlTotals(userID)
	if offErr != nil {
		writeError(w, 500, "当前偏移量读数失败，拒绝校准（避免把错误读数摞进留痕账）: "+offErr.Error())
		return
	}
	newOff := req.Offset
	if req.Reset {
		newOff = r2(realized + unrealized) // 展示总盈亏 = realized+unrealized-newOff = 0
	}
	note := strings.TrimSpace(req.Note)
	if note == "" {
		if req.Reset {
			note = fmt.Sprintf("清零（原生效偏移 %.2f，校准前总盈亏 %.2f）", oldOff, r2(realized+unrealized-oldOff))
		} else {
			note = "手工指定偏移"
		}
	}
	rec, err := s.realDB().AddPnlOffset(store.PnlOffsetRecord{UserID: userID, Offset: r2(newOff), Note: note})
	if err != nil {
		writeError(w, 500, "save pnl offset failed: "+err.Error())
		return
	}
	// 留痕双写：DB 行为主账，opslog 让"有人动过盈亏读数"在日常运维日志里也看得见
	opslog.Logf("quant", "§E1 纸面盈亏校准：actor=%s target=%s 偏移 %.2f → %.2f（%s）", userID, userID, oldOff, rec.Offset, note)
	writeJSON(w, 200, map[string]interface{}{"status": "ok", "pnl_offset": rec.Offset, "id": rec.ID})
}

// fixSetBalanceReq 可用资金更新请求体（§P1-11）。
type fixSetBalanceReq struct {
	// §F2-20261114（owner 裁决）：指针位区分「键缺失」与「显式传 0」。
	// 旧写法 float64 的零值让两者解码后同形——探针发 {"_probe":true} 就会把可用资金写成 0。
	// 现在：键缺失 → 400；显式 0 → 合法（清零是正当业务动作）。
	AvailableBalance *float64 `json:"available_balance"` // 新的可用资金（必填）
}

// handleFixSetBalance 处理 POST /api/holdings/balance 请求（§P1-11，2026-09-15）：
// 仅更新可用资金，不动持仓表。此前前端改资金只能整表 POST /api/holdings（full-replace 语义，
// 服务端还显式丢弃 AvailableBalance 字段），并发下会把手改持仓列表整体回写覆盖——
// 现在资金编辑走这条窄口径端点，与持仓编辑彻底解耦。
// English: narrow-scope endpoint that only updates available cash (real_account row), never
// touching holdings — replacing the previous full-replace POST whose balance field was dropped.
func (s *Server) handleFixSetBalance(w http.ResponseWriter, r *http.Request) {
	var req fixSetBalanceReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	// §F2-20261114：`*float64` + nil 判空——键缺失（含 {"_probe":true} 这类无效载荷）一律 400；
	// 显式传 0 合法（用户把可用资金清零是正当业务动作，"必填且 >0" 的旧稿会禁掉它）。
	// 值本身不再做 >=0 校验：负数语义维持旧口径（资金不为负），仅在解引用后判。
	if req.AvailableBalance == nil {
		writeError(w, 400, "missing or invalid available_balance (key must be present)")
		return
	}
	if *req.AvailableBalance < 0 {
		writeError(w, 400, "available_balance must be >= 0")
		return
	}
	// §MULTI-ADMIN：写面按请求者归属；运营账号保留 legacy 全局行兜底，其他账号只看自己的行。
	uid := requestUserID(r)
	if uid == "" {
		writeError(w, http.StatusForbidden, "无法确定账号")
		return
	}
	acc, _ := s.realAccountFor(uid)
	// 只改可用资金，保留冻结/总资产/市值（下一次网关 account 回报会整体覆盖，网关优先）
	acc.UserID = uid
	acc.AvailableCash = *req.AvailableBalance
	if err := s.realDB().UpsertRealAccount(acc); err != nil {
		writeError(w, 500, "save balance failed: "+err.Error())
		return
	}
	// §MANUAL-BOOK-UNIFY（2026-11-06 裁决 5）**刻意不在本函数打接管指针**。
	// 方案 §5 曾把这一行误标为"对账写账户的第三处触发点"：本函数是纸面页
	// POST /api/holdings/balance——人手工改可用资金，不是柜台回报。若在此调用
	// markManualTakenOver，人改一次余额就把当日手动账判成"已被柜台接管"，下次桥断
	// asof 早于接管时刻 ⇒ 手动账读不到，等于把唯一的止血通道自己关掉。
	// 真源只有两条：qmt.go 的 positions 回报与 account 回报各自的**成功落库**分支。
	// English: no take-over mark here — this is a human balance edit, not a counter report.
	// Negative lock: TestManualTakenOverNotMarkedByManualBalanceEdit.
	opslog.Audit("holdings_balance_set", uid, uid, fmt.Sprintf("available_balance=%.2f", r2(acc.AvailableCash)))
	writeJSON(w, 200, map[string]interface{}{"status": "ok", "available_balance": r2(acc.AvailableCash)})
}

// realAccountFor 账户级资金读取：运营账号保留 user_id=” 的遗留全局行兜底；
// 其他账号只读自己的行，避免“没有自己的 real_account 行时读到运营/遗留资金”。
// English: account-scoped cash lookup — legacy global row only for the operator, own row otherwise.
func (s *Server) realAccountFor(uid string) (store.RealAccount, error) {
	if uid != "" && uid == s.operatorID() {
		return s.realDB().GetRealAccount(uid)
	}
	return s.realDB().GetRealAccountOwn(uid)
}

// holdingSource §C7 持仓价格来源三态：有有效行情=live；无行情但成本>0=cost（不是现价）；
// 两者都没有=none。pnl_ok 仅在 live 且成本可算时为 true。
// English: §C7 holding price source — live / cost fallback / none; pnl_ok only when live and a
// cost basis exists.
func holdingSource(info *data.StockInfo, entry float64) (cur, chg float64, kind string, quoteOK, changeOK, pnlOK bool) {
	if info != nil && info.Price > 0 {
		return info.Price, info.ChangePct, "live", true, true, entry > 0
	}
	if entry > 0 {
		return entry, 0, "cost", false, false, false
	}
	return 0, 0, "none", false, false, false
}

// buildHolding 将一条持仓执行日志组装为前端 fixHolding 格式：
// 实时拉取股价计算盈亏与当日涨跌，关联聚合器的评分/活跃信号，附上加仓批次明细。
func (s *Server) buildHolding(l report.ExecLog, userID string) fixHolding {
	pnl := 0.0
	name := l.Name
	// 实时拉取股价；失败时回退到开仓价（盈亏视为 0），但必须标 cost，不能再冒充现价。
	var info *data.StockInfo
	if q, err := s.quote(l.Code); err == nil && q != nil && q.Price > 0 {
		info = q
	}
	cur, chg, kind, quoteOK, changeOK, pnlOK := holdingSource(info, l.EntryPrice)
	if info != nil {
		if info.Name != "" {
			name = info.Name
		}
		// 顺带回填仓库里的旧名/空名，提升消息与展示一致性
		if name != "" && name != l.Name {
			s.rpt.Update(l.SignalID, func(x *report.ExecLog) { x.Name = name })
		}
	}
	// 盈亏比例 = (现价 - 成本价) / 成本价 * 100；只有 live 且成本可得时才是有效读数。
	if pnlOK {
		pnl = (cur - l.EntryPrice) / l.EntryPrice * 100
	}
	qty := l.Quantity
	if qty <= 0 {
		qty = 1
	}
	h := fixHolding{
		Code:          l.Code,
		Name:          name,
		Quantity:      qty,
		CostPrice:     r2(l.EntryPrice),
		CurPrice:      r2(cur),
		ChangePct:     r2(chg),
		PnlPct:        r2(pnl),
		PriceKind:     kind,
		QuoteOK:       quoteOK,
		ChangeOK:      changeOK,
		PnlOK:         pnlOK,
		TakeProfitPct: r2(l.TakeProfitPct),
		StopLossPct:   r2(l.StopLossPct),
		TakeProfit:    r2(l.EntryPrice * (1 + l.TakeProfitPct/100)),
		StopLoss:      r2(l.EntryPrice * (1 - l.StopLossPct/100)),
		HighestPrice:  r2(l.HighestPrice),
		RealizedPnl:   r2(l.RealizedPnl),
		Lots:          holdingLots(l),
	}
	dash := s.dashFor(userID)
	if dash != nil {
		// 优先取 8a/8b 持续打分分数；无打分记录时回退到最终信号置信度
		if sc, ok := dash.Scores[l.Code]; ok {
			h.SignalActive = sc.SignalActive
			h.NSscore = sc.NScore
			h.DragonScore = sc.DragonScore
			h.MScore = sc.MomentumScore
			h.DbScore = sc.DoubleBumpScore
			h.DrScore = sc.DragonReturnScore
		} else {
			for _, fs := range dash.FinalSignals {
				if fs.Code == l.Code {
					h.SignalActive = true
					h.NSscore = fs.Confidence * 100
					break
				}
			}
		}
	}
	return h
}

// holdingLots 返回持仓的加仓批次明细；无批次记录的旧数据用一条合成批次兜底
// （以现有开仓价/数量为准），保证前端明细始终有数据可展示。
func holdingLots(l report.ExecLog) []report.Lot {
	if len(l.Lots) > 0 {
		return l.Lots
	}
	qty := l.Quantity
	if qty <= 0 {
		qty = 1
	}
	return []report.Lot{{Price: l.EntryPrice, Quantity: qty, At: l.EntryAt}}
}

// fixSetHoldingsReq 手动设置持仓的请求结构体：待同步的持仓列表是本端点唯一有效载荷。
// available_balance 是**历史遗留字段**：§P1-11 之前改资金只能整表 POST /api/holdings，
// 而该端点从来没消费过它（full-replace 语义下顺手把资金也"同步"过去尤其危险）；
// 现在资金只认 POST /api/holdings/balance 窄口径。
// 该键**不进这个结构体**：一旦出现，typed 解码就会把"传了零值"和"没传"混成一类，
// 而本批要的恰恰是区分两者（判据来自处理器里的原始键集合，见 handleFixSetHoldings 注释）；
// 上送它的旧客户端不会报错——未声明的顶层键在 encoding/json 默认口径下直接被忽略，
// 但会在响应 ignored_fields 里被点名，"传了没生效"从读代码才知道变成可发现。
// English: available_balance is deliberately NOT a struct field — the handler inspects the raw
// top-level key set so it can tell "absent" from "sent as zero" and echo it back as ignored.
type fixSetHoldingsReq struct {
	Holdings []fixHolding `json:"holdings"` // 待同步的持仓列表（本端点唯一有效载荷）
}

// handleFixSetHoldings 处理 POST /api/holdings 请求，手动设置/同步持仓信息。
// 逻辑：遍历请求中的持仓列表 → 创建或更新执行日志 → 删除已不在列表中的手动持仓。
func (s *Server) handleFixSetHoldings(w http.ResponseWriter, r *http.Request) {
	// §0929CONTRACT-IGNORED：先解成「顶层键→原始 JSON」再解持仓列表。
	// 为什么要两步：typed 解码会把"没上送这个键"和"上送了零值"折叠成同一个结果，
	// 而 ignored_fields 回执要的恰恰是**键有没有出现过**（与 §D1 写通道同一条读法，
	// 也与 admin.go:451 / server.go:2083 的稀疏 merge 判据同构）。
	var body map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	var req fixSetHoldingsReq
	if raw, ok := body["holdings"]; ok {
		if err := json.Unmarshal(raw, &req.Holdings); err != nil {
			writeError(w, 400, "invalid request body")
			return
		}
	}
	// §MULTI-ADMIN：持仓写面按请求者归属；第二个 admin/成员不得改写运营账号的持仓。
	uid := requestUserID(r)
	if uid == "" {
		writeError(w, http.StatusForbidden, "无法确定账号")
		return
	}
	// 手动持仓 ID 按请求者账号隔离：code_<uid>_fix（空账号兼容旧格式 code_fix）
	fixSuffix := "_fix"
	if uid != "" {
		fixSuffix = "_" + uid + "_fix"
	}
	// available_balance 在本端点**从来不被消费**（旧写法只有一行 `_ = req.AvailableBalance`，
	// 契约面上看不出来"这个字段传了没用"，前端注释还长期写着"含可用资金"）。
	// 现在把它显式丢掉并在响应里回执，调用方可程序化发现自己那笔资金改动没生效——
	// 资金只认 POST /api/holdings/balance 窄口径（§P1-11）。
	ignoredFields := []string{}
	if _, has := body["available_balance"]; has {
		ignoredFields = append(ignoredFields, "available_balance")
	}
	// §F2-20261114 B3：map 写面白名单（消费键只有 holdings；available_balance 是刻意忽略的旧字段）。
	// 其余未知键也一并如实回报，绝不静默吞；经 withIgnoredKeys 注入响应的 ignored_keys。
	for _, k := range unknownMapKeys(body, nil, "holdings", "available_balance") {
		ignoredFields = append(ignoredFields, k)
	}
	stashIgnoredKeys(r, ignoredFields)
	for _, h := range req.Holdings {
		// 定位持仓：优先手动 _fix；无 _fix 时回退到同代码的现有持仓（兼容信号创建的持仓，避免重复建档）
		id := h.Code + fixSuffix
		if s.rpt.FindBySignalID(id) == nil {
			if heldID := s.heldSignalIDByCode(h.Code, uid); heldID != "" {
				id = heldID
			}
		}
		existing := s.rpt.FindBySignalID(id)
		if existing == nil {
			s.rpt.LogSignal(id, h.Code, h.Name, "做多", "手动", h.CostPrice, h.TakeProfitPct, h.StopLossPct)
			s.rpt.AddLot(id, h.CostPrice, h.Quantity)
			s.rpt.Update(id, func(l *report.ExecLog) { l.UserID = uid })
		} else {
			now := time.Now()
			s.rpt.Update(id, func(l *report.ExecLog) {
				l.UserID = uid
				// 重新买入：若该记录此前已平仓/删除，先重置为持仓中并清空平仓信息，
				// 否则会被 handleFixGetHoldings 的“持仓中”过滤掉，导致刷新后持仓消失。
				if l.Status != "持仓中" {
					l.Status = "持仓中"
					l.ExitAt = nil
					l.ExitPrice = nil
					l.ProfitPct = nil
				}
				l.TakeProfitPct = h.TakeProfitPct
				l.StopLossPct = h.StopLossPct
				if h.Name != "" {
					l.Name = h.Name
				}
				// 仅当成本/数量被显式改动时才重建批次明细（编辑/覆盖）；
				// 否则保留 加仓 接口维护的真实批次，避免整表同步时误清零明细。
				costChanged := math.Abs(h.CostPrice-l.EntryPrice) > 0.005 ||
					math.Abs(h.Quantity-l.Quantity) > 0.5
				if len(l.Lots) == 0 || costChanged {
					l.EntryPrice = h.CostPrice
					l.Quantity = h.Quantity
					l.Lots = []report.Lot{{Price: h.CostPrice, Quantity: h.Quantity, At: now}}
				}
			})
		}
	}
	// 删除不在本次提交中的本账号手动持仓
	for _, l := range s.rpt.ListFor(uid) {
		if strings.HasSuffix(l.SignalID, fixSuffix) {
			found := false
			for _, h := range req.Holdings {
				if h.Code+fixSuffix == l.SignalID {
					found = true
					break
				}
			}
			if !found {
				s.rpt.Delete(l.SignalID)
			}
		}
	}
	// 回执本次被丢弃的字段：让"传了但没生效"在契约上是**可发现**的，而不是靠人读代码。
	opslog.Audit("holdings_set", uid, uid, fmt.Sprintf("n=%d", len(req.Holdings)))
	writeJSON(w, 200, map[string]any{"status": "ok", "ignored_fields": ignoredFields})
}

// addHoldingLotReq 加仓请求体：加仓价格与数量。
type addHoldingLotReq struct {
	Price    float64 `json:"price"`    // 加仓价格
	Quantity float64 `json:"quantity"` // 加仓数量
}

// heldSignalIDByCode 返回指定账号某代码当前最末一笔"持仓中"记录的信号 ID；无持仓返回空串。
func (s *Server) heldSignalIDByCode(code, userID string) string {
	for _, l := range s.rpt.HeldPositionsFor(userID) {
		if l.Code == code {
			return l.SignalID
		}
	}
	return ""
}

// handleFixAddHoldingLot 处理 POST /api/holdings/{code}/add 请求：对持仓增量买入加仓。
// 按代码定位持仓（兼容手动 _fix 与信号创建的持仓，避免产生重复记录），
// 追加一笔批次并重算加权平均成本；该股无持仓时直接创建手动持仓作为首笔。
func (s *Server) handleFixAddHoldingLot(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	var req addHoldingLotReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if code == "" || req.Price <= 0 || req.Quantity <= 0 {
		writeError(w, 400, "code and positive price/quantity required")
		return
	}
	uid := requestUserID(r)
	id := s.heldSignalIDByCode(code, uid)
	if id == "" {
		name := code
		if info, err := s.quote(code); err == nil && info.Name != "" {
			name = info.Name
		}
		// 新开仓使用唯一 ID（code+t时间戳），避免与已平仓的旧 _fix 记录复用同一 ID 导致批次错乱
		id = code + "_fix_" + strconv.FormatInt(time.Now().UnixNano(), 10)
		s.rpt.LogSignal(id, code, name, "做多", "手动", req.Price, 8, 5)
		s.rpt.Update(id, func(l *report.ExecLog) { l.UserID = uid })
		log.Printf("[server] 手动开仓 %s %s 价%.3f (id=%s uid=%s)", code, name, req.Price, id, uid)
	}
	s.rpt.AddLot(id, req.Price, req.Quantity)
	log.Printf("[server] 加仓 %s 价%.3f 量%.0f", code, req.Price, req.Quantity)
	for _, l := range s.rpt.HeldPositionsFor(uid) {
		if l.Code == code {
			writeJSON(w, 200, map[string]interface{}{"holding": s.buildHolding(l, uid)})
			return
		}
	}
	writeJSON(w, 200, map[string]interface{}{"holding": nil})
}

// handleFixSetCost 处理 POST /api/holdings/{code}/cost 请求：直接更新持仓成本价。
func (s *Server) handleFixSetCost(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	var req addHoldingLotReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	uid := requestUserID(r)
	id := s.heldSignalIDByCode(code, uid)
	if id == "" {
		writeError(w, 404, "no position held for code")
		return
	}
	if req.Price <= 0 {
		writeError(w, 400, "positive price required")
		return
	}
	s.rpt.SetCostBasis(id, req.Price)
	log.Printf("[server] 更新成本 %s 成本%.3f", code, req.Price)
	for _, l := range s.rpt.HeldPositionsFor(uid) {
		if l.Code == code {
			writeJSON(w, 200, map[string]interface{}{"holding": s.buildHolding(l, uid)})
			return
		}
	}
	writeJSON(w, 200, map[string]interface{}{"holding": nil})
}

// closeHoldingReq 清仓请求体：清仓价。
type closeHoldingReq struct {
	Price float64 `json:"price"` // 清仓价
}

// sellHoldingReq 减仓请求体：卖出价与卖出数量。
type sellHoldingReq struct {
	Price    float64 `json:"price"`    // 卖出价
	Quantity float64 `json:"quantity"` // 卖出数量
}

// handleFixSellHolding 处理 POST /api/holdings/{code}/sell 请求：对该持仓减仓卖出部分数量。
// 按代码定位持仓，调用 SellLot 以 FIFO 扣减批次并重算加权平均成本；
// 卖出数量不足或超过当前持仓数量时返回 400。全部卖完时自动平仓（记录盈亏）。
// 返回减仓后更新过的持仓（供前端原地替换）。
func (s *Server) handleFixSellHolding(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	var req sellHoldingReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if code == "" || req.Price <= 0 || req.Quantity <= 0 {
		writeError(w, 400, "code and positive price/quantity required")
		return
	}
	uid := requestUserID(r)
	var target report.ExecLog
	var targetID string
	for _, l := range s.rpt.HeldPositionsFor(uid) {
		if l.Code == code {
			target = l
			targetID = l.SignalID
			break
		}
	}
	if targetID == "" {
		writeError(w, 404, "no position held for code")
		return
	}
	qty := target.Quantity
	if qty <= 0 {
		qty = 1
	}
	if req.Quantity > qty {
		writeError(w, 400, "sell quantity exceeds held quantity")
		return
	}
	// 全部卖完时走清仓路径（记录完整盈亏与平仓状态）
	if req.Quantity >= qty {
		s.rpt.LogExit(targetID, req.Price, "手动减仓(全清)")
		log.Printf("[server] 减仓(全清) %s 价%.3f 量%.0f", code, req.Price, req.Quantity)
		writeJSON(w, 200, map[string]interface{}{"holding": nil, "closed": true, "code": code})
		return
	}
	s.rpt.SellLot(targetID, req.Price, req.Quantity)
	log.Printf("[server] 减仓 %s 价%.3f 量%.0f (剩余持仓)", code, req.Price, req.Quantity)
	for _, l := range s.rpt.HeldPositionsFor(uid) {
		if l.Code == code {
			writeJSON(w, 200, map[string]interface{}{"holding": s.buildHolding(l, uid)})
			return
		}
	}
	writeJSON(w, 200, map[string]interface{}{"holding": nil})
}

// handleFixCloseHolding 处理 POST /api/holdings/{code}/close 请求：按指定价格清仓该股持仓。
// 定位持仓（兼容手动 _fix 与信号持仓），调用 LogExit 记录真实盈亏并标记已平仓；
// 返回盈亏金额（(清仓价-成本)×数量）与盈亏比例，供前端展示。
func (s *Server) handleFixCloseHolding(w http.ResponseWriter, r *http.Request) {
	code := r.PathValue("code")
	var req closeHoldingReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, "invalid request body")
		return
	}
	if code == "" || req.Price <= 0 {
		writeError(w, 400, "code and positive close price required")
		return
	}
	var target report.ExecLog
	for _, l := range s.rpt.HeldPositionsFor(requestUserID(r)) {
		if l.Code == code {
			target = l
			break
		}
	}
	if target.SignalID == "" {
		writeError(w, 404, "no position held for code")
		return
	}
	qty := target.Quantity
	if qty <= 0 {
		qty = 1
	}
	amount := (req.Price - target.EntryPrice) * qty
	pct := 0.0
	if target.EntryPrice > 0 {
		pct = (req.Price - target.EntryPrice) / target.EntryPrice * 100
	}
	s.rpt.LogExit(target.SignalID, req.Price, "手动清仓")
	log.Printf("[server] 清仓 %s 价%.3f 量%.0f 成本%.3f 盈亏¥%.2f(%.2f%%)", code, req.Price, qty, target.EntryPrice, amount, pct)
	writeJSON(w, 200, map[string]interface{}{
		"status":        "ok",
		"code":          code,
		"name":          target.Name,
		"quantity":      qty,
		"cost_price":    r2(target.EntryPrice),
		"close_price":   r2(req.Price),
		"profit_pct":    r2(pct),
		"profit_amount": r2(amount),
	})
}

// thsTopFallbackBoards 返回同花顺首屏 top 板块列表（带 60s 缓存），
// 兜底板块每分钟轮动一次（前端 3s 轮询 /api/sector/hot 时不再逐次请求同花顺）。
func (s *Server) thsTopFallbackBoards() []data.SectorInfo {
	s.thsMu.Lock()
	defer s.thsMu.Unlock()
	if s.ths == nil {
		return nil
	}
	// 缓存命中（60s 内）：直接复用，避免高频刷新同花顺页面
	if len(s.thsBoards) > 0 && time.Since(s.thsBoardsAt) < time.Minute {
		out := make([]data.SectorInfo, len(s.thsBoards))
		copy(out, s.thsBoards)
		return out
	}
	list, err := s.ths.GetTopBoards()
	if err != nil {
		log.Printf("[server] 同花顺 top板块获取失败: %v", err)
		return nil
	}
	s.thsBoards = list
	s.thsBoardsAt = time.Now()
	out := make([]data.SectorInfo, len(list))
	copy(out, list)
	return out
}

// handleFixSectorHot 处理 GET /api/sector/hot 请求，返回热门板块列表。
// 数据出口：同花顺首屏 top-20 板块表（一级行业+概念），含同花顺涨跌幅/主力净流入。
// 优先展示 LLM 归因出的热点板块（仅保留能匹配到同花顺 top-20 的板块）；
// 当 LLM 未筛选出任何板块时，用同花顺板块行情表（行业+概念）兜底，取涨幅前十，
// 每分钟刷新一次实现板块轮动。
// normalizeTitle 归一标题：去空白、去标点、转小写，用于模糊匹配溯源原文。
// English: normalize a title (strip spaces/punctuation, lowercase) for fuzzy news matching.
func normalizeTitle(s string) string {
	repl := strings.NewReplacer(" ", "", "　", "", "，", "", "。", "", "、", "", "：", "",
		"·", "", "-", "", "—", "", "（", "", "）", "", "(", "", ")", "", "\"", "", "'", "")
	return strings.ToLower(repl.Replace(s))
}

// resolveSectorNewsItems 把板块的 LLM 改写新闻标题(news_titles) 反查回真实新闻事件，
// 直接把带正文的 news_items 透传给前端溯源弹窗，避免前端二次按标题精确匹配失败而显示空白。
// English: resolve a sector's LLM-rewritten news titles back to the real news events and embed
// the articles (with content) so the trace-to-source dialog never shows blank due to title mismatch.
func resolveSectorNewsItems(s *Server, userID string, dash *display.DashboardData, newsTitles []string) []map[string]interface{} {
	if len(newsTitles) == 0 {
		return []map[string]interface{}{}
	}
	events := make([]newsagent.NewsEvent, 0)
	if dash != nil {
		events = append(events, dash.NewsEvents...)
	}
	if c := s.ctrlFor(userID); c != nil {
		events = append(events, c.GetAllNewsEvents()...)
	}
	// 建立归一标题索引（含子串匹配），用于把改写标题映射到真实事件
	byNorm := make(map[string][]newsagent.NewsEvent, len(events))
	for _, e := range events {
		if e.Title == "" {
			continue
		}
		n := normalizeTitle(e.Title)
		byNorm[n] = append(byNorm[n], e)
	}
	seen := map[string]bool{}
	items := make([]map[string]interface{}, 0, len(newsTitles))
	for _, t := range newsTitles {
		if t == "" {
			continue
		}
		nt := normalizeTitle(t)
		var best *newsagent.NewsEvent
		// 1) 精确归一匹配；2) 子串包含匹配（改写标题与被改写标题互相包含）
		if list, ok := byNorm[nt]; ok {
			best = pickBestEvent(list)
		}
		if best == nil {
			for n, list := range byNorm {
				if strings.Contains(n, nt) || strings.Contains(nt, n) {
					if b := pickBestEvent(list); b != nil {
						best = b
						break
					}
				}
			}
		}
		if best == nil {
			// 即便正文缺失也保留改写标题，保证溯源弹窗至少展示 LLM 引用的标题而非空白
			items = append(items, map[string]interface{}{
				"title": t, "content": "", "source": "llm", "sectors": []string{}, "direction": "",
			})
			continue
		}
		if seen[best.Title] {
			continue
		}
		seen[best.Title] = true
		items = append(items, map[string]interface{}{
			"title":     best.Title,
			"content":   best.Content,
			"source":    best.Source,
			"sectors":   best.Sectors,
			"direction": best.Direction,
		})
	}
	return items
}

// pickBestEvent 从同标题候选中选正文最长的一条（优先有正文的可读溯源）。
// English: pick the candidate with the longest content (prefer readable articles).
func pickBestEvent(list []newsagent.NewsEvent) *newsagent.NewsEvent {
	if len(list) == 0 {
		return nil
	}
	best := &list[0]
	for i := 1; i < len(list); i++ {
		if len(list[i].Content) > len(best.Content) {
			best = &list[i]
		}
	}
	return best
}

// handleFixSectorHot 处理 GET /api/sector/hot：返回热门板块列表。
// 以同花顺板块行情表（首屏 top-20，按涨跌幅排序）为主，按名称精确匹配东财板块，
// 补涨停家数/成交额等字段；无实时数据时回退最近快照。
// English: handles GET /api/sector/hot — returns the hot-sector list built from the THS board
// quote table (top-20 by change%) matched to EastMoney boards for limit-up count/amount; falls
// back to the last snapshot when no live data is available.
func (s *Server) handleFixSectorHot(w http.ResponseWriter, r *http.Request) {
	dash := s.dashFor(requestUserID(r))
	// 同花顺板块行情表（首屏 top-20，按涨跌幅排序），按名称精确匹配
	sectorMap := map[string]data.SectorInfo{}
	thsBoards := s.thsTopFallbackBoards()
	for _, si := range thsBoards {
		sectorMap[si.Name] = si
	}
	out := make([]map[string]interface{}, 0)
	if dash != nil {
		for _, sec := range dash.HotSectors {
			si, ok := sectorMap[sec.Name]
			if !ok {
				continue
			}
			newsTitles := sec.NewsTitles
			if newsTitles == nil {
				newsTitles = []string{}
			}
			// 数据来源标识：本记录来自 LLM 归因（能从新闻中归因于该板块）
			source := "llm"
			out = append(out, map[string]interface{}{
				"name":          sec.Name,
				"code":          si.Code,
				"score":         r0(sec.Score),
				"change_pct":    r2(si.ChangePct),
				"d1":            0,
				"reason":        sec.Reason,
				"reason_detail": sec.Reason,
				"direction":     sec.Direction,
				"limitup_cnt":   si.LimitupCnt,
				"net_inflow":    r2(si.NetInflow),
				"news_titles":   newsTitles,
				// news_items：直接携带可溯源的正文（§热点板块溯源原文修复），前端优先展示
				"news_items": resolveSectorNewsItems(s, requestUserID(r), dash, newsTitles),
				// source 透传给前端弹窗，用于展示「信息来源/归因来源」标识
				"source": source,
			})
		}
	}
	// LLM 未筛选出热点板块（或匹配不到同花顺 top-20）：拿同花顺板块+概念兜底
	if len(out) == 0 {
		// 按涨跌幅从高到低取前十，实现轮动
		top := append([]data.SectorInfo(nil), thsBoards...)
		sort.SliceStable(top, func(i, j int) bool { return top[i].ChangePct > top[j].ChangePct })
		if len(top) > 10 {
			top = top[:10]
		}
		for _, si := range top {
			out = append(out, map[string]interface{}{
				"name":          si.Name,
				"code":          si.Code,
				"score":         0,
				"change_pct":    r2(si.ChangePct),
				"d1":            0,
				"reason":        "",
				"reason_detail": "同花顺板块兜底（LLM 本轮未归因出热点板块）",
				"direction":     "中性",
				"limitup_cnt":   si.LimitupCnt,
				"net_inflow":    r2(si.NetInflow),
				"news_titles":   []string{},
				"news_items":    []map[string]interface{}{},
				// source 透传给前端弹窗，用于展示「信息来源/归因来源」标识
				"source": "ths",
			})
		}
	}
	writeJSON(w, 200, out)
}
