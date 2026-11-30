// Package assetclass 提供黄金相关ETF品种识别的唯一纯函数口径。
//
// 本包是叶子包：只依赖标准库，不 import 任何交易、信号、引擎、服务包。
// 识别分三层：L1 内置 20 只精确清单 → L2 名称关键词兜底（仅 ETF 代码段）→ L3 配置扩展。
// 设计目标是"只增不减"：配置写错也删不掉内置清单，且个股（6/0/3/4/8 段）永不误伤。
package assetclass

import (
	"strings"
	"sync/atomic"
)

// GoldETFKindPhysical 实物黄金ETF（跟踪 Au99.99 / 上海金现货）。
const GoldETFKindPhysical = "physical"

// GoldETFKindEquity 黄金股ETF（跟踪黄金产业股票指数，与金价相关性弱于实物）。
const GoldETFKindEquity = "equity"

// builtinGoldETF 是全市场 20 只黄金相关ETF（裸码 -> 市场）。
// physical=实物黄金ETF（14），equity=黄金股ETF（6）。
// 数据截至 2026-11-28；增删标的必须同步更新本表与断言 2。
var builtinGoldETF = map[string]string{
	// 实物黄金ETF 14 只（沪市 8 + 深市 6）。
	"518600": "SH", "518660": "SH", "518680": "SH", "518800": "SH",
	"518850": "SH", "518860": "SH", "518880": "SH", "518890": "SH",
	"159812": "SZ", "159830": "SZ", "159831": "SZ", "159834": "SZ",
	"159934": "SZ", "159937": "SZ",
	// 黄金股ETF 6 只（沪市 2 + 深市 4）。
	"517400": "SH", "517520": "SH",
	"159321": "SZ", "159315": "SZ", "159322": "SZ", "159562": "SZ",
}

// builtinPhysical 与 builtinEquity 按类型拆分内置清单，供 GoldETFKind 判定。
// 两张表与 builtinGoldETF 同源，避免每次判定都扫全文案。
var builtinPhysical = map[string]bool{
	"518600": true, "518660": true, "518680": true, "518800": true,
	"518850": true, "518860": true, "518880": true, "518890": true,
	"159812": true, "159830": true, "159831": true, "159834": true,
	"159934": true, "159937": true,
}

var builtinEquity = map[string]bool{
	"517400": true, "517520": true,
	"159321": true, "159315": true, "159322": true, "159562": true,
}

// extraGoldETF 由 config.json 的 gold_etf.extra_codes 注入，支持新发ETF不改代码。
// §E-XTRA：用 atomic.Value 持有不可变整表快照（仿 llm.SetSectorCatalog），
// 每 tick 由 SetExtraGoldETF 整表换装——删码也生效，且读侧零锁、无 map 并发读写 race。
// 内置 20 只始终在 builtinGoldETF 静态表里，整表替换不会影响它们。
var extraGoldETF atomic.Value

// init 把扩展表初始化为空快照，保证 atomic.Value 首次 Load 拿到具体 map 类型。
func init() { extraGoldETF.Store(map[string]string{}) }

// extraSnapshot 返回当前扩展表快照（只读；调用方不得修改）。
func extraSnapshot() map[string]string {
	v := extraGoldETF.Load()
	if v == nil {
		return map[string]string{}
	}
	return v.(map[string]string)
}

// nameKeywords 名称兜底关键词：只在 ETF 代码段内生效，个股永不命中。
// "黄金股"放在"黄金"之前并非必须（Contains 逻辑），列出便于审阅。
var nameKeywords = []string{"黄金", "上海金", "金ETF", "黄金股"}

// SetExtraGoldETF 整表替换扩展代码（配置热更新入口，每 tick 调用）。
// 只接受 6 位数字、SH/SZ、且落在 51/15 ETF 段的裸码；非法项静默忽略。
// 整表语义：上一轮存在而本轮缺失的码会被删除（删码生效），内置 20 只不受影响。
func SetExtraGoldETF(codes map[string]string) {
	next := make(map[string]string, len(codes))
	for raw, mkt := range codes {
		bare, m, ok := normalizeExtra(raw, mkt, true)
		if !ok {
			continue
		}
		next[bare] = m
	}
	extraGoldETF.Store(next)
}

// RegisterExtraGoldETF 兼容旧调用：在现有扩展表上合并（只增不删）。
// 新路径请改用 SetExtraGoldETF；历史配置里显式写的个股段仍按原语义保留，
// 但下一 tick 的 SetExtraGoldETF 会按 ETF 段口径重建，避免个股被实盘闸误伤。
func RegisterExtraGoldETF(codes map[string]string) {
	next := make(map[string]string)
	for bare, m := range extraSnapshot() {
		next[bare] = m
	}
	for raw, mkt := range codes {
		bare, m, ok := normalizeExtra(raw, mkt, false)
		if !ok {
			continue
		}
		next[bare] = m
	}
	extraGoldETF.Store(next)
}

// normalizeExtra 归一并校验单条扩展码；requireETF=true 时强制 51/15 ETF 段。
func normalizeExtra(raw, mkt string, requireETF bool) (string, string, bool) {
	bare := NormalizeBareCode(raw)
	if len(bare) != 6 || !allDigits(bare) {
		return "", "", false
	}
	if requireETF && !IsETFCodeSegment(bare) {
		return "", "", false
	}
	m := strings.ToUpper(strings.TrimSpace(mkt))
	if m != "SH" && m != "SZ" {
		return "", "", false
	}
	return bare, m, true
}

// allDigits 判断字符串是否全为 ASCII 数字，避免 unicode.IsDigit 放行全角数字。
func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// NormalizeBareCode 归一 518880.SH / SH518880 / sh518880 / 518880 -> 518880。
// 非 6 位数字的输入原样去除前后空白与后缀后返回，交由调用方校验。
func NormalizeBareCode(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	if i := strings.IndexByte(s, '.'); i >= 0 {
		s = s[:i]
	} else if len(s) == 8 {
		if strings.HasPrefix(s, "SH") || strings.HasPrefix(s, "SZ") {
			s = s[2:]
		}
	}
	return s
}

// IsETFCodeSegment 仅认 51/15 开头的场内基金代码段；个股 6/0/3/4/8 恒 false。
// 注意 517xxx（黄金股ETF）也在 51 段内，统一覆盖。
func IsETFCodeSegment(bare string) bool {
	return len(bare) >= 2 && (strings.HasPrefix(bare, "51") || strings.HasPrefix(bare, "15"))
}

// IsGoldETFByName L2 名称兜底：仅 ETF 代码段内，名称含黄金相关关键词即认。
// 先做代码段守卫是本函数的核心：山东黄金（600547）等个股名称含"黄金"也不得命中。
func IsGoldETFByName(code, name string) bool {
	bare := NormalizeBareCode(code)
	if !IsETFCodeSegment(bare) {
		return false
	}
	for _, kw := range nameKeywords {
		if strings.Contains(name, kw) {
			return true
		}
	}
	return false
}

// GoldETFMarket L1+L3 精确判定：返回规范市场（SH/SZ）；非黄金ETF返回空串。
// 先查配置扩展表再查内置表，保证新发ETF能被覆盖到，同时内置清单不可删。
func GoldETFMarket(code string) string {
	bare := NormalizeBareCode(code)
	if m, ok := extraSnapshot()[bare]; ok {
		return m
	}
	if m, ok := builtinGoldETF[bare]; ok {
		return m
	}
	return ""
}

// IsGoldETF L1+L2+L3 总判定，供实盘拦截与自选放行使用。
// names 可传 0 或 1 个名称；多传只取第一个。
func IsGoldETF(code string, names ...string) bool {
	if GoldETFMarket(code) != "" {
		return true
	}
	if len(names) > 0 {
		return IsGoldETFByName(code, names[0])
	}
	return false
}

// GoldETFKind 返回 physical / equity / 空串，用于提醒文案区分标的属性。
// 配置扩展的代码不在内置类型表里，返回空串（文案按通用黄金ETF处理）。
func GoldETFKind(code string) string {
	bare := NormalizeBareCode(code)
	if builtinPhysical[bare] {
		return GoldETFKindPhysical
	}
	if builtinEquity[bare] {
		return GoldETFKindEquity
	}
	return ""
}

// AllBuiltinCodes 返回内置 20 只的裸码切片（按代码排序），供完整性断言与自检使用。
// 返回副本，调用方修改不会影响包内表。
func AllBuiltinCodes() []string {
	out := make([]string, 0, len(builtinGoldETF))
	for code := range builtinGoldETF {
		out = append(out, code)
	}
	// 简单插入排序：20 个元素，避免引入 sort 依赖之外的复杂度。
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
