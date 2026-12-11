// abstain_readout_20261211_test.go — §OPS-MATURITY ⑥ 弃权原因分布的读面行为锁（2026-12-11）。
//
// 要证的三件事：
//
//	① 分布**只认 signal_decisions.reason 里那段规范标记**：三行同时缺 market_state、
//	   两行缺 index_change、一行没有标记（正常放行）⇒ 计数 {market_state:3, index_change:2,
//	   emotion_phase:0}、total=5；没有标记那行绝不能被算作弃权。
//	② 缺数不许当 0：没有库 / 读失败 / 当天无行 ⇒ available=false，绝不编一份全 0 分布。
//	③ 清单外的码一律丢弃：reason 里混进历史文案（n_shape 之类）时不许冒充弃权原因计数。
//
// 反证：把 ParseMissingDims 换成任何一个"遇到 reason 就 +1"的粗判，
// TestAbstainReadoutCountsRegisteredOnly / TestAbstainReadoutNoRowUnavailable 会红。
package server

import (
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/paper"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/store"
)

// abstainNow 固定时刻，day 与种子行对齐（读面按 cntime.DayCompactOf(now) 取当日行）。
var abstainNow = time.Date(2026, 12, 11, 14, 30, 0, 0, cntime.Loc)

// newAbstainServer 造一个带 trading.db（realDB 兜底位）的 Server。
func newAbstainServer(t *testing.T) (*Server, *store.DB) {
	t.Helper()
	s, db := newFlowStatusServer(t)
	return s, db
}

// seedDecision 落一行决策快照（reason 按入参给，dim 为空表示不带弃权标记）。
func seedDecision(t *testing.T, db *store.DB, uid, code, strategy string, dims []string) {
	t.Helper()
	reason := "常规放行"
	if len(dims) > 0 {
		// 写面同源：BlindReasonMarker + MissingDimsSuffix，读面解析必须能回抽。
		reason = "已评估；" + paper.BlindReasonMarker + paper.MissingDimsSuffix(dims)
	}
	if err := db.UpsertSignalDecision(store.SignalDecision{
		UserID: uid, Day: cntime.DayCompactOf(abstainNow), Channel: "live",
		Code: code, Strategy: strategy, Stage: "evaluated", Reason: reason,
	}); err != nil {
		t.Fatalf("seed decision %s: %v", code, err)
	}
}

// countsOf 把读面回包折成 code→count（便于逐码断言），并核对 total。
func countsOf(t *testing.T, out map[string]interface{}) (map[string]int, int) {
	t.Helper()
	rows, ok := out["codes"].([]map[string]interface{})
	if !ok {
		t.Fatalf("codes 字段形状错：%T", out["codes"])
	}
	m := make(map[string]int, len(rows))
	for _, r := range rows {
		code, _ := r["code"].(string)
		cnt, _ := r["count"].(int)
		m[code] = cnt
	}
	total, _ := out["total"].(int)
	return m, total
}

// TestAbstainReadoutCountsRegisteredOnly ③ 行缺 market_state、② 行缺 index_change、① 行无标记。
func TestAbstainReadoutCountsRegisteredOnly(t *testing.T) {
	s, db := newAbstainServer(t)
	uid := "u_abstain"
	seedDecision(t, db, uid, "600000", "dragon", []string{signalctl.MissingDimMarketState})
	seedDecision(t, db, uid, "600001", "dragon", []string{signalctl.MissingDimMarketState})
	seedDecision(t, db, uid, "600002", "dragon", []string{signalctl.MissingDimMarketState, signalctl.MissingDimIndexChange})
	seedDecision(t, db, uid, "600003", "factor_composite", []string{signalctl.MissingDimIndexChange})
	seedDecision(t, db, uid, "600004", "factor_composite", nil) // 无标记，不算弃权

	out := s.abstainStatusReadout(uid, abstainNow)
	if avail, _ := out["available"].(bool); !avail {
		t.Fatalf("有行时 available 必须为 true，实到 %v", out["available"])
	}
	counts, total := countsOf(t, out)
	if counts[signalctl.MissingDimMarketState] != 3 {
		t.Fatalf("market_state 应为 3，实到 %d（全表 %v）", counts[signalctl.MissingDimMarketState], counts)
	}
	if counts[signalctl.MissingDimIndexChange] != 2 {
		t.Fatalf("index_change 应为 2，实到 %d（全表 %v）", counts[signalctl.MissingDimIndexChange], counts)
	}
	// emotion_phase 从没出现也必须有一行（0），否则屏上分不清"没缺过"与"没登记"。
	if c, ok := counts[signalctl.MissingDimEmotionPhase]; !ok || c != 0 {
		t.Fatalf("emotion_phase 应存在且为 0，实到 %d ok=%v", c, ok)
	}
	if total != 5 {
		t.Fatalf("total 应为 5（3+2），实到 %d", total)
	}
}

// TestAbstainReadoutSameRowDedupe 同一行重复写同一个码只算一次（噪音不许放大分布）。
func TestAbstainReadoutSameRowDedupe(t *testing.T) {
	s, db := newAbstainServer(t)
	uid := "u_dedupe"
	seedDecision(t, db, uid, "600010", "dragon", []string{signalctl.MissingDimMarketState, signalctl.MissingDimMarketState})
	counts, total := countsOf(t, s.abstainStatusReadout(uid, abstainNow))
	if counts[signalctl.MissingDimMarketState] != 1 || total != 1 {
		t.Fatalf("同行重复码应只算 1 次，实到 count=%d total=%d", counts[signalctl.MissingDimMarketState], total)
	}
}

// TestAbstainReadoutDropsUnregistered 清单外的码（如 n_shape:xxx）不许冒充弃权计数。
func TestAbstainReadoutDropsUnregistered(t *testing.T) {
	s, db := newAbstainServer(t)
	uid := "u_unregistered"
	seedDecision(t, db, uid, "600020", "dragon", []string{"n_shape:d1_absent", signalctl.MissingDimMarketState})
	counts, total := countsOf(t, s.abstainStatusReadout(uid, abstainNow))
	if _, ok := counts["n_shape:d1_absent"]; ok {
		t.Fatalf("清单外的码不应出现在读面：%v", counts)
	}
	if counts[signalctl.MissingDimMarketState] != 1 || total != 1 {
		t.Fatalf("只应计登记的 market_state 一次，实到 %v total=%d", counts, total)
	}
}

// TestAbstainReadoutNoRowUnavailable 无库 / 无行 ⇒ available=false，绝不编全 0。
func TestAbstainReadoutNoRowUnavailable(t *testing.T) {
	// 无库
	empty := &Server{}
	out := empty.abstainStatusReadout("u_x", abstainNow)
	if avail, _ := out["available"].(bool); avail {
		t.Fatalf("无库时 available 必须为 false，实到 %v", out["available"])
	}
	// 有库但当天无行
	s, _ := newAbstainServer(t)
	out2 := s.abstainStatusReadout("u_none", abstainNow)
	if avail, _ := out2["available"].(bool); avail {
		t.Fatalf("无行时 available 必须为 false，实到 %v", out2["available"])
	}
	// 空 userID 也不许读成"有读数"
	out3 := s.abstainStatusReadout("", abstainNow)
	if avail, _ := out3["available"].(bool); avail {
		t.Fatalf("空账号时 available 必须为 false，实到 %v", out3["available"])
	}
}

// TestAbstainCodesRegisteredShape 清单形状锁：恰好三枚、标签非空、顺序固定。
func TestAbstainCodesRegisteredShape(t *testing.T) {
	codes := signalctl.AbstainCodes()
	if len(codes) != 3 {
		t.Fatalf("弃权码应为 3 枚，实到 %d", len(codes))
	}
	want := []string{
		signalctl.MissingDimMarketState,
		signalctl.MissingDimEmotionPhase,
		signalctl.MissingDimIndexChange,
	}
	for i, c := range codes {
		if c.Code != want[i] {
			t.Fatalf("第 %d 枚码应为 %s，实到 %s", i, want[i], c.Code)
		}
		if c.Label == "" || c.Label == c.Code {
			t.Fatalf("码 %s 的标签缺失或未翻译：%q", c.Code, c.Label)
		}
	}
}
