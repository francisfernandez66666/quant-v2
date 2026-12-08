// §W10 四象限读面：NULL 与"真实 0"必须分得开（2026-12-08）。
//
// 这个缺陷最先是从页面截图上发现的：`sector_quadrant_obs` 里 mom5/crowd_pct/breadth 是
// REAL 且可为 NULL，旧实现直接把结构体的 float64 输出 ⇒ NULL 被序列化成 0.00，页面读成
// 「板块横盘」。0 是合法读数（真的没涨），NULL 是"还没回填/没数据"，两者绝不许同形。
// English: the read-side mapper must emit JSON null for missing readings and keep a real 0 as 0.
package server

import (
	"encoding/json"
	"testing"

	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

func TestSectorQuadrantItemNullVsZero(t *testing.T) {
	o := store.SectorQuadrantObs{
		Day:    "20261208",
		Sector: "半导体",
		// 有值的三档 + 真实 0 的一档 + 全 NULL 的其余档
		RPS20: 82.5, HasRPS20: true,
		Mom5: 0, HasMom5: true,
		Mom20: 0.123, HasMom20: true,
		CrowdPct: 0, HasCrowdPct: false,
		Breadth: 0, HasBreadth: true,
		State: "offense",
		Fwd5:  0, HasFwd5: false,
		AmpPct: 0.034, HasAmpPct: true,
	}
	item := sectorQuadrantItem(o, nil, "")

	// 缺数的档必须是 nil（JSON null），不是 0。
	if item["crowd_pct"] != nil {
		t.Fatalf("crowd_pct 缺失应输出 null，得到 %#v", item["crowd_pct"])
	}
	if item["fwd5_pct"] != nil {
		t.Fatalf("fwd5_pct 缺失应输出 null，得到 %#v", item["fwd5_pct"])
	}
	// 真实 0 必须保留为 0，不能变成 null。
	if v, ok := item["mom5"].(float64); !ok || v != 0 {
		t.Fatalf("真实 0 的 mom5 应输出 0，得到 %#v", item["mom5"])
	}
	if v, ok := item["breadth"].(float64); !ok || v != 0 {
		t.Fatalf("真实 0 的 breadth 应输出 0，得到 %#v", item["breadth"])
	}
	// 单位口径：fwd/amp 存的是比值，输出 ×100 转百分点。
	if v, ok := item["amp_pct"].(float64); !ok || !nearPct(v, 3.4) {
		t.Fatalf("amp_pct 应 ×100 转成 3.4，得到 %#v", item["amp_pct"])
	}
	// rps/mom/breadth 不做缩放（库里就是展示单位）。
	if v, _ := item["rps20"].(float64); v != 82.5 {
		t.Fatalf("rps20 不该被缩放，得到 %v", v)
	}
	if v, _ := item["mom20"].(float64); v != 0.123 {
		t.Fatalf("mom20 不该被缩放，得到 %v", v)
	}

	// 序列化后 null 必须是 JSON null 而不是 0。
	b, err := json.Marshal(item)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	var back map[string]any
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("反序列化失败: %v", err)
	}
	if back["crowd_pct"] != nil {
		t.Fatalf("JSON 里 crowd_pct 应为 null，得到 %v", back["crowd_pct"])
	}
	if back["mom5"] != float64(0) {
		t.Fatalf("JSON 里 mom5 应为 0，得到 %v", back["mom5"])
	}
}

func TestSectorQuadrantItemShadowWindow(t *testing.T) {
	shadow := &research.SectorQuadrantShadow{}
	// 观察期之前的行不带 shadow_state（不许给历史日贴"影子会判成什么"的假标签）。
	item := sectorQuadrantItem(store.SectorQuadrantObs{Day: "20261201", Sector: "A", State: "offense"}, shadow, "20261205")
	if _, ok := item["shadow_state"]; ok {
		t.Fatalf("观察期外的行不该带 shadow_state")
	}
	// 观察期内的行带（且是字符串）。
	item = sectorQuadrantItem(store.SectorQuadrantObs{Day: "20261206", Sector: "A", State: "offense"}, shadow, "20261205")
	if _, ok := item["shadow_state"].(string); !ok {
		t.Fatalf("观察期内的行应带 shadow_state 字符串，得到 %#v", item["shadow_state"])
	}
}

func nearPct(a, b float64) bool {
	d := a - b
	return d < 1e-6 && d > -1e-6
}
