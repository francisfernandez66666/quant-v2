// abstain_codes.go — §OPS-MATURITY ⑥ 弃权原因码清单（2026-12-11）。
//
// 这一层只放"名字 + 人读标签"，**不读库、不聚合**（聚合在读面 server/abstain_status.go）。
// 为什么要清单：三处弃权读数（云端 missing_key_input、载体 rule_abstain、前端 known 三态）
// 各自守自己的命名空间是对的，但"哪些码算弃权"必须有一处明文口径，否则下一个人会随手把
// 风控闸原因也塞进来，读面就会长出永远为 0 的计数——那等于编数。
//
// 登记范围**只有**能真正从 signal_decisions.reason 里产出的三枚关键维度
// （applyMissingKeyCap 命中时写进 MissingKeyDims，再由 engine 折进 reason）。
// 三类刻意不登记（各自有各自的读面，混进来只会读出恒 0）：
//
//	① stale_quote 等风控闸原因 → 落 risk_gates 表，读面走 GET /api/risk/gates（§3）；
//	② breadth_missing → 不算弃权，它走 BreadthMissingScale 单独小降权（默认 0.90），
//	   在这里再计一次就是同一件事罚两遍；
//	③ 载体 rule_abstain 的 n_shape:<why> → 盒子侧独立读数行，云端 /api/status 根本读不到。
//
// English: the abstain-code registry. Names and labels only — no DB access. Deliberately
// excludes risk-gate reasons, breadth-missing (already haircut separately) and the carrier's
// n_shape abstains (a different layer's readout).
package signalctl

// 弃权原因码。直接别名到 applyMissingKeyCap 使用的机读码——两处若各写一份字符串，
// 迟早出现"清单里有、reason 里没有"的恒 0 行。
const (
	AbstainMissingMarketState  = MissingDimMarketState  // "market_state"
	AbstainMissingEmotionPhase = MissingDimEmotionPhase // "emotion_phase"
	AbstainMissingIndexChange  = MissingDimIndexChange  // "index_change"
)

// AbstainCode 一条弃权原因码及其人读标签（读面原样下发，前端不再翻译一次）。
type AbstainCode struct {
	Code  string `json:"code"`
	Label string `json:"label"`
}

// AbstainCodes 返回清单（固定顺序：市场状态 → 情绪相位 → 大盘指数，与 applyMissingKeyCap
// 的追加顺序一致，读面因此能稳定排序）。标签取 missingDimLabel，绝不在这里另写一份中文。
func AbstainCodes() []AbstainCode {
	codes := []string{AbstainMissingMarketState, AbstainMissingEmotionPhase, AbstainMissingIndexChange}
	out := make([]AbstainCode, 0, len(codes))
	for _, c := range codes {
		out = append(out, AbstainCode{Code: c, Label: missingDimLabel(c)})
	}
	return out
}

// AbstainCodeRegistered 判断某个码是否在本清单内。
//
// 读面用它做**过滤**而不是"未知码也照发"：reason 里出现清单外的字（历史文案漂移、
// 别的层误拼进来）时宁可不计数，也不许让它冒充一条弃权原因去占据榜首。
func AbstainCodeRegistered(code string) bool {
	for _, c := range []string{AbstainMissingMarketState, AbstainMissingEmotionPhase, AbstainMissingIndexChange} {
		if code == c {
			return true
		}
	}
	return false
}
