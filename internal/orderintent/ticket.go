// ticket.go §TQ-ORDER-INTENT（2026-12-30）：OrderIntent 强类型票据纯函数。
//
// 每笔单子用一个只读强类型票据回答「为什么买 / 买多少 / 最多花多少钱」；
// 本包只做装配与确定性哈希，绝不触及下单、订单表或任何执行器。缺核心身份字段时
// Build 返回 false（不生成半成品票据），非核心估值缺数保持 nil 指针（绝不伪造 0）。
// English: strong-typed read-only order-intent ticket. Pure assembly + deterministic ID;
// never places orders or mutates order records. Missing core identity => false; missing
// non-core valuation fields stay nil pointers rather than fabricated zeros.
package orderintent

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// IntentVersion 规范化串版本号；改变哈希口径必须升版本。
const IntentVersion = "orderintent:v1"

// Contrib 单个因子的边际贡献（bp）。
type Contrib struct {
	Factor     string  `json:"factor"`
	ContribBps float64 `json:"contrib_bps"`
}

// ExecWindow 执行窗口（含可选最大参与率；缺失保持 nil，不写 0）。
type ExecWindow struct {
	Start            string   `json:"start"`
	End              string   `json:"end"`
	Style            string   `json:"style"`
	MaxParticipation *float64 `json:"max_participation,omitempty"`
}

// LimitPriceGuard 限价保护；Valid=false 表示保护未成立，票据整体拒绝生成。
type LimitPriceGuard struct {
	MaxBuyPrice       *float64 `json:"max_buy_price,omitempty"`
	PriceCageUpperNow *float64 `json:"price_cage_upper_now,omitempty"`
	LimitUpPrice      *float64 `json:"limit_up_price,omitempty"`
	Valid             bool     `json:"valid"`
}

// OrderIntent 只读解释票据；所有可能缺失的数值均为指针 + omitempty（缺席而非 0）。
type OrderIntent struct {
	IntentID                  string             `json:"intent_id"`
	AccountAliasHash          string             `json:"account_alias_hash"`
	Symbol                    string             `json:"symbol"`
	Side                      string             `json:"side"`
	SignalID                  string             `json:"signal_id"`
	TargetWeight              *float64           `json:"target_weight,omitempty"`
	CurrentWeight             *float64           `json:"current_weight,omitempty"`
	ProposedQty               *int               `json:"proposed_qty,omitempty"`
	SellableQty               *int               `json:"sellable_qty,omitempty"`
	TopContributors           []Contrib          `json:"top_contributors,omitempty"`
	GrossAlphaBps             *float64           `json:"gross_alpha_bps,omitempty"`
	DecayAdjustedAlphaBps     *float64           `json:"decay_adjusted_alpha_bps,omitempty"`
	ExpectedExplicitCostBps   *float64           `json:"expected_explicit_cost_bps,omitempty"`
	ExpectedSpreadImpactBps   *float64           `json:"expected_spread_impact_bps,omitempty"`
	NetMarginalAlphaBps       *float64           `json:"net_marginal_alpha_bps,omitempty"`
	MarginalRiskContribBpsAnn *float64           `json:"marginal_risk_contrib_bps_ann,omitempty"`
	FactorExposureDelta       map[string]float64 `json:"factor_exposure_delta,omitempty"`
	Confidence                *float64           `json:"confidence,omitempty"`
	OODFlag                   *bool              `json:"ood_flag,omitempty"`
	ExecWindow                *ExecWindow        `json:"exec_window,omitempty"`
	LimitPriceGuard           *LimitPriceGuard   `json:"limit_price_guard,omitempty"`
	MinEconomicValuePass      *bool              `json:"min_economic_value_pass,omitempty"`
	ExpiresAt                 string             `json:"expires_at,omitempty"`
	StaleAlphaPolicy          string             `json:"stale_alpha_policy,omitempty"`
	SnapshotHash              string             `json:"snapshot_hash"`
	ModelVersion              string             `json:"model_version"`
	ApprovalState             string             `json:"approval_state"` // not_requested | pending | approved; never infer
}

// BuildInput 调用层显式装配输入（避免本包依赖 store/trading 形成循环依赖）。
type BuildInput struct {
	AccountAliasHash    string
	StrategyID          string
	TradeDay            string
	BatchID             string
	Symbol              string
	Side                string
	SignalID            string
	SnapshotHash        string
	ModelVersion        string
	TargetWeight        *float64
	CurrentWeight       *float64
	NetMarginalAlphaBps *float64
	ProposedQty         *int
	SellableQty         *int
	TopContributors     []Contrib
	ExecWindow          *ExecWindow
	LimitPriceGuard     *LimitPriceGuard
}

// AccountAliasHash 从内部 userID 派生稳定别名哈希（不向读面暴露 raw userID）。
func AccountAliasHash(userID string) string {
	sum := sha256.Sum256([]byte("account-alias:v1|" + strings.TrimSpace(userID)))
	return hex.EncodeToString(sum[:8]) // 64 bit hex
}

// IntentID 按固定规范化串与分隔符生成确定性 ID（SHA256 前 128 bit hex）。
// 规范化：version|account_alias_hash|strategy|trade_day|batch|symbol|side。
func IntentID(accountAliasHash, strategyID, tradeDay, batchID, symbol, side string) string {
	norm := IntentVersion + "|" + strings.TrimSpace(accountAliasHash) + "|" +
		strings.TrimSpace(strategyID) + "|" + strings.TrimSpace(tradeDay) + "|" +
		strings.TrimSpace(batchID) + "|" + strings.TrimSpace(symbol) + "|" +
		strings.TrimSpace(side)
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:16])
}

func cloneFloatPtr(p *float64) *float64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// Build 装配 OrderIntent。缺核心身份字段（账户别名/战法/交易日/批次/代码/方向/信号ID/
// 快照哈希）或 LimitPriceGuard 未提供/Valid=false ⇒ 返回 false（不生成半成品）。
// signal_id 只做映射引用，绝不改写。
func Build(in BuildInput) (OrderIntent, bool) {
	req := []string{
		in.AccountAliasHash, in.StrategyID, in.TradeDay, in.BatchID,
		in.Symbol, in.Side, in.SignalID, in.SnapshotHash,
	}
	for _, v := range req {
		if strings.TrimSpace(v) == "" {
			return OrderIntent{}, false
		}
	}
	if in.LimitPriceGuard == nil || !in.LimitPriceGuard.Valid {
		return OrderIntent{}, false
	}
	modelVer := strings.TrimSpace(in.ModelVersion)
	if modelVer == "" {
		modelVer = IntentVersion
	}
	guard := &LimitPriceGuard{
		MaxBuyPrice:       cloneFloatPtr(in.LimitPriceGuard.MaxBuyPrice),
		PriceCageUpperNow: cloneFloatPtr(in.LimitPriceGuard.PriceCageUpperNow),
		LimitUpPrice:      cloneFloatPtr(in.LimitPriceGuard.LimitUpPrice),
		Valid:             in.LimitPriceGuard.Valid,
	}
	var win *ExecWindow
	if in.ExecWindow != nil {
		w := *in.ExecWindow
		w.MaxParticipation = cloneFloatPtr(in.ExecWindow.MaxParticipation)
		win = &w
	}
	var contribs []Contrib
	if len(in.TopContributors) > 0 {
		contribs = make([]Contrib, len(in.TopContributors))
		copy(contribs, in.TopContributors)
	}
	out := OrderIntent{
		IntentID:            IntentID(in.AccountAliasHash, in.StrategyID, in.TradeDay, in.BatchID, in.Symbol, in.Side),
		AccountAliasHash:    strings.TrimSpace(in.AccountAliasHash),
		Symbol:              strings.TrimSpace(in.Symbol),
		Side:                strings.TrimSpace(in.Side),
		SignalID:            in.SignalID, // 只映射引用，绝不改写
		TargetWeight:        cloneFloatPtr(in.TargetWeight),
		CurrentWeight:       cloneFloatPtr(in.CurrentWeight),
		ProposedQty:         cloneIntPtr(in.ProposedQty),
		SellableQty:         cloneIntPtr(in.SellableQty),
		TopContributors:     contribs,
		NetMarginalAlphaBps: cloneFloatPtr(in.NetMarginalAlphaBps),
		ExecWindow:          win,
		LimitPriceGuard:     guard,
		StaleAlphaPolicy:    "stale_alpha_policy_v1_placeholder",
		SnapshotHash:        strings.TrimSpace(in.SnapshotHash),
		ModelVersion:        modelVer,
		ApprovalState:       "not_requested", // 只映射真实审批记录；此处保守缺省，绝不推断已批准
	}
	// 过期时刻按交易日 + 15:00（北京时间收盘）派生；只用于展示，不参与哈希。
	if s := strings.TrimSpace(in.TradeDay); s != "" {
		if t, err := time.ParseInLocation("20060102", s, time.FixedZone("CST", 8*3600)); err == nil {
			out.ExpiresAt = t.Add(15 * time.Hour).Format("2006-01-02 15:04:05")
		}
	}
	return out, true
}

// CanonicalSummary 返回调试用规范化摘要（绝不含 raw userID）。
func CanonicalSummary(o OrderIntent) string {
	return fmt.Sprintf("%s|%s|%s|%s|%s", o.IntentID, o.AccountAliasHash, o.Symbol, o.Side, o.SnapshotHash)
}
