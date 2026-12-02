package book

import (
	"errors"
	"testing"
	"time"

	"quant-trading-v2/internal/assetclass"
)

// day 固定夹具日：键里的日历必须由 Book 统一格式化（不允许调用点各自 Format）。
var day = time.Date(2026, 12, 2, 10, 30, 0, 0, time.Local)

// TestKeyForGolden §288 ⑥：三个 ns 的产物串 golden 对照（与今天在跑的键逐字相同）。
// buy/sell 用裸码 + 紧凑日；t0 带市场后缀 + seq —— 形态差异是既有事实，单点化不统一它。
func TestKeyForGolden(t *testing.T) {
	cases := []struct {
		ns    Namespace
		code  string
		label string
		seq   int
		want  string
	}{
		{NsBuy, "600000.SH", "dragon", 0, "buy:600000:dragon:20261202"},
		{NsBuy, "518880.SH", "fac_176", 0, "buy:518880:fac_176:20261202"},
		{NsSell, "300750.SZ", "tp", 0, "sell:300750:tp:20261202"},
		{NsSell, "600000", "tt", 0, "sell:600000:tt:20261202"},
		{NsT0, "600000.SH", "buy", 3, "t0:600000.SH:buy:20261202:3"},
	}
	for _, c := range cases {
		if got := KeyFor(c.ns, c.code, c.label, day, c.seq); got != c.want {
			t.Fatalf("KeyFor(%s,%s,%s,%d)=%q 应为 %q", c.ns, c.code, c.label, c.seq, got, c.want)
		}
	}
}

// TestKeyForFailClosed 未知 ns / 空码 / t0 缺 seq ⇒ 空串（调用点必须据此拒单）。
func TestKeyForFailClosed(t *testing.T) {
	bad := []struct {
		ns   Namespace
		code string
		seq  int
	}{
		{Namespace("reduce"), "600000.SH", 0},
		{NsBuy, "", 0},
		{NsT0, "600000.SH", 0},
		{NsT0, "", 1},
	}
	for _, c := range bad {
		if got := KeyFor(c.ns, c.code, "x", day, c.seq); got != "" {
			t.Fatalf("KeyFor(%s,%q,%d)=%q 应为空串", c.ns, c.code, c.seq, got)
		}
	}
}

// TestRealBookForwards 已接线的腿确实转发到钩子（B2 只要求"转发"，不要求任何计算）。
func TestRealBookForwards(t *testing.T) {
	snapCalled, applyCalled, planCalled, sellCalled := false, false, false, false
	roomCalled, poolCalled, allowCalled := false, false, false
	b := NewRealBook(Hooks{
		SnapshotFn: func() ([]Position, error) {
			snapCalled = true
			return []Position{{Code: "600000.SH", Qty: 100, AssetClass: assetclass.ClassAShare}}, nil
		},
		ApplyFn: func(f Fill) error {
			applyCalled = true
			if f.Code != "600000.SH" || f.Qty != 100 {
				t.Fatalf("成交转发失真: %+v", f)
			}
			return nil
		},
		PlanFn: func(in []Intent) ([]OrderPlan, error) {
			planCalled = true
			if len(in) != 1 || in[0].Source != "gold_etf" {
				t.Fatalf("意图转发失真: %+v", in)
			}
			return []OrderPlan{{Code: "518880.SH", Qty: 100}}, nil
		},
		SellableFn: func(code string, want int) (int, string) {
			sellCalled = true
			return 50, "T+1 减量"
		},
		TargetRoomFn: func() (float64, error) { roomCalled = true; return 12345, nil },
		TPoolRoomFn:  func() (float64, error) { poolCalled = true; return 6789, nil },
		AllowedAssetFn: func() map[string]bool {
			allowCalled = true
			return map[string]bool{assetclass.ClassAShare: true, assetclass.ClassGoldETF: true}
		},
	})
	pos, err := b.Snapshot()
	if err != nil || len(pos) != 1 || !snapCalled {
		t.Fatalf("Snapshot 未转发: err=%v pos=%+v", err, pos)
	}
	if err := b.Apply(Fill{Code: "600000.SH", Qty: 100}); err != nil || !applyCalled {
		t.Fatalf("Apply 未转发: err=%v", err)
	}
	if plans, err := b.PlanOrders([]Intent{{Source: "gold_etf", Code: "518880.SH"}}); err != nil || len(plans) != 1 || !planCalled {
		t.Fatalf("PlanOrders 未转发: err=%v plans=%+v", err, plans)
	}
	if q, reason := b.Sellable("600000.SH", 100); q != 50 || reason != "T+1 减量" || !sellCalled {
		t.Fatalf("Sellable 未转发: %d %q", q, reason)
	}
	if room, err := b.TargetRoom(); room != 12345 || err != nil || !roomCalled {
		t.Fatalf("TargetRoom 未转发: %v %v", room, err)
	}
	if pool, err := b.TPoolRoom(); pool != 6789 || err != nil || !poolCalled {
		t.Fatalf("TPoolRoom 未转发: %v %v", pool, err)
	}
	if allowed := b.AllowedAssets(); !allowed[assetclass.ClassGoldETF] || !allowCalled {
		t.Fatalf("AllowedAssets 未转发: %+v", allowed)
	}
}

// TestRealBookNotWired §288 ⑧ 的前置：未接线的腿必须 fail-closed（返回 ErrNotWired），
// 绝不能用 0 冒充"没有额度"——那会把一次重构变成一次悄悄放开所有帽子。
func TestRealBookNotWired(t *testing.T) {
	b := NewRealBook(Hooks{})
	if _, err := b.Snapshot(); !errors.Is(err, ErrNotWired) {
		t.Fatalf("Snapshot 应 ErrNotWired，实得 %v", err)
	}
	if err := b.Apply(Fill{}); !errors.Is(err, ErrNotWired) {
		t.Fatalf("Apply 应 ErrNotWired，实得 %v", err)
	}
	if _, err := b.PlanOrders(nil); !errors.Is(err, ErrNotWired) {
		t.Fatalf("PlanOrders 应 ErrNotWired，实得 %v", err)
	}
	if q, reason := b.Sellable("600000.SH", 100); q != 0 || reason == "" {
		t.Fatalf("Sellable 未接线时应返回 (0, 原因)，实得 (%d,%q)", q, reason)
	}
	if _, err := b.TargetRoom(); !errors.Is(err, ErrNotWired) {
		t.Fatalf("TargetRoom 应 ErrNotWired，实得 %v", err)
	}
	if _, err := b.TPoolRoom(); !errors.Is(err, ErrNotWired) {
		t.Fatalf("TPoolRoom 应 ErrNotWired，实得 %v", err)
	}
	// 资产准入未接线 ⇒ 出厂集合（只有 A 股）。空集合会让既有 A 股买卖被结构性拒绝。
	allowed := b.AllowedAssets()
	if len(allowed) != 1 || !allowed[assetclass.ClassAShare] {
		t.Fatalf("AllowedAssets 出厂集合应为仅 a_share，实得 %+v", allowed)
	}
	if allowed[assetclass.ClassGoldETF] {
		t.Fatal("黄金不应在出厂准入集合里（§290 ⑫ 双控）")
	}
}

// TestBookInterfaceCompleteness §288 ①：接口方法齐（少一条就编不过，这枚锁防止"改接口忘记实现"）。
func TestBookInterfaceCompleteness(t *testing.T) {
	var _ Book = (*RealBook)(nil)
}
