package book

import (
	"testing"
	"time"
)

// TestSellStateLedgerUpdateInPlace 锁定 B4 的等价核心：账本把旧指针原样交给判定内核，
// 内核在指针上原地改再放回；读回的必须是同一份状态，不能是拷贝。
func TestSellStateLedgerUpdateInPlace(t *testing.T) {
	ledger := NewSellStateLedger()
	key := SellKey{Ch: ChannelLive, Account: "u1", Code: "600000.SH"}
	first := time.Date(2026, 12, 2, 10, 0, 0, 0, time.Local)

	ledger.Update(key, func(old *SellState) (*SellState, bool) {
		if old != nil {
			t.Fatal("首见应拿到 nil 旧状态")
		}
		return &SellState{Line: SellLineReduce, FirstTouch: first, HighPrice: 10}, true
	})
	got := ledger.State(key)
	if got == nil || got.Line != SellLineReduce || !got.FirstTouch.Equal(first) {
		t.Fatalf("首见状态未落账: %+v", got)
	}

	ledger.Update(key, func(old *SellState) (*SellState, bool) {
		if old != got {
			t.Fatal("内核必须拿到账里的同一指针（原地改语义）")
		}
		old.HighPrice = 11.5 // 模拟内核每轮自抬利润锚
		return old, true
	})
	if ledger.State(key).HighPrice != 11.5 {
		t.Fatal("原地修改未随指针写回账本")
	}
}

// TestSellStateLedgerNoWriteAndIsolation 不可裁决轮次不得落账；通道/账号键天然隔离，
// 剪枝只删目标通道与账号，重置清空全部（与改造前 Controller 的 map 语义逐字一致）。
func TestSellStateLedgerNoWriteAndIsolation(t *testing.T) {
	ledger := NewSellStateLedger()
	live := SellKey{Ch: ChannelLive, Account: "u1", Code: "600001.SH"}
	paper := SellKey{Ch: ChannelPaper, Account: "u1", Code: "600001.SH"}
	other := SellKey{Ch: ChannelLive, Account: "u2", Code: "600002.SH"}
	for _, k := range []SellKey{live, paper, other} {
		key := k
		ledger.Update(key, func(*SellState) (*SellState, bool) { return &SellState{Line: SellLineNone}, true })
	}

	// 无效价格首见：不写回，也不建僵尸记录。
	blind := SellKey{Ch: ChannelLive, Account: "u1", Code: "600003.SH"}
	ledger.Update(blind, func(*SellState) (*SellState, bool) { return nil, false })
	if ledger.State(blind) != nil || ledger.Len() != 3 {
		t.Fatalf("不可裁决轮次不应落账: len=%d", ledger.Len())
	}

	ledger.Prune(func(k SellKey) bool {
		return k.Ch == ChannelLive && k.Account == "u1" && k.Code != "600099.SH"
	})
	if ledger.State(live) != nil || ledger.State(paper) == nil || ledger.State(other) == nil {
		t.Fatal("剪枝越界：应只删 live/u1，其余账不动")
	}
	ledger.Reset()
	if ledger.Len() != 0 {
		t.Fatalf("Reset 应清空全部状态，实得 %d", ledger.Len())
	}

	var _ SellStateStore = (*SellStateLedger)(nil)
}
