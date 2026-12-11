// blind_reason.go — §INDEX-BLIND / §OPS-MATURITY ⑥ 盲区原因段的**唯一**格式与解析（2026-12-11）。
//
// 背景（§7⑥「数据新鲜度门 + fail-closed 弃权读数分家」）：
//
//	缺数时目标仓位被封顶半仓，这件事必须能在账上回答"今天因为缺什么被封了几次"。
//	而 signal_decisions 只有一列人读的 reason（`...；关键读数缺失(缺:market_state|index_change)`），
//	**没有、也不该有** missing_key_dims 列——加列会抬 schemaVersion，
//	store/schema_version_bump_test.go 有 `!=2` 即 Fatal 的断言锁。
//
// 所以"写"与"读"必须共用同一份格式定义，否则改一处文案就会让读面静默归零：
//
//	写侧：engine.go（实盘决策）与 decision_record.go（纸面决策）都拼 BlindReasonMarker + MissingDimsSuffix；
//	读侧：server/abstain_status.go 调 ParseMissingDims 反向抽码。
//
// 三条纪律：
//  1. 标记文本、括号两端、分隔符都只在本文件出现一次（MissingDimsSuffix 与 ParseMissingDims 同源）；
//  2. 解析**必须回证**：切出来的码表用 MissingDimsSuffix 拼回去要逐字等于原文那一段，
//     否则宁可判"这一段不是弃权标记"（宁缺勿错——编一个假维度比少报一次更坏）；
//  3. 这里不做任何分类/过滤：哪些码算"弃权原因"由 signalctl 的清单决定（那一层才该有业务口径）。
//
// English: one shared definition of the blind-state reason marker and its parser, so the
// writer (engine / paper) and the reader (server abstain readout) can never drift apart.
package paper

import "strings"

const (
	// BlindReasonMarker 「原因」列里盲区段的固定前缀。实盘与纸面共用（两本账要能对照）。
	BlindReasonMarker = "关键读数缺失"
	// missingDimsOpen / missingDimsClose 维度段的定界符：`(缺:a|b)`。
	// 括号内是机读码（market_state 之类），**不是**中文标签——解析侧只认码。
	missingDimsOpen  = "(缺:"
	missingDimsClose = ")"
)

// ParseMissingDims 从「原因」文本里抽回缺失维度码（与 MissingDimsSuffix 同一格式源）。
//
// 返回 nil 表示这段文本不是弃权标记（没有前缀、后缀形状不成立、或回证不一致）。
// 返回的切片里不会含空串：`(缺:)` 这种噪音不算"缺了一维"。
// English: inverse of MissingDimsSuffix; nil when the text carries no well-formed marker.
func ParseMissingDims(reason string) []string {
	// LastIndex：实盘侧会在盲区段之后继续追加"在途买单占用：…"等段（只增不覆盖），
	// 用首次出现会把那些尾巴吞进维度段；取最后一处才是当前行真正的标记位。
	i := strings.LastIndex(reason, BlindReasonMarker)
	if i < 0 {
		return nil
	}
	rest := reason[i+len(BlindReasonMarker):]
	if !strings.HasPrefix(rest, missingDimsOpen) {
		return nil
	}
	rest = rest[len(missingDimsOpen):]
	j := strings.Index(rest, missingDimsClose)
	if j <= 0 {
		return nil
	}
	body := rest[:j]
	var out []string
	for _, p := range strings.Split(body, "|") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	// 回证：把切出来的码拼回去，必须与原文**含前缀定界符**的这一段逐字相同，
	// 否则说明混进了别的东西（如 `(缺:a)；b)`）。注意 rest 已经剥掉了左定界符，
	// 比较时要把它补回来，否则永远不等、每次都判成"不是弃权标记"而静默归零。
	if MissingDimsSuffix(out) != missingDimsOpen+rest[:j+len(missingDimsClose)] {
		return nil
	}
	return out
}
