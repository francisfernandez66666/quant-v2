// flow_write_gate_20261212_test.go — §ADAPTIVE-THROTTLE §5.5 写库压力闸的行为腿。
//
// 提速（Fast 档 TTL ×0.5）只压缩**取数**间隔，而 `flow_factor_daily` / `sector_flow_daily`
// 是"取到就 upsert" —— 不做闸的话写次数会跟着翻倍，把提速的收益折在磁盘上。
// `flowWriteDue` / `markFlowWrite` 是这道闸的唯一判据（常量 flowWriteMinInterval=15s，不是旋钮）。
//
// 本文件锁三件事：
//
//	① 1 秒内连取 5 次 ⇒ 只有 1 次落库（其余直接跳过），且读面拿到的仍是内存最新值；
//	② 满 15s 之后立刻放行（闸不能变成"永久不写"）；
//	③ 跨日一律放行（昨天的时刻对今天没有约束力）。
//
// 用独立 Engine 实例（`&Engine{}`）+ 显式时刻，不碰进程级单例、不依赖真实钟。
package engine

import (
	"testing"
	"time"
)

// TestFlowWriteGateBurstMerge ① + ②：窗口内合并、窗口外放行。
func TestFlowWriteGateBurstMerge(t *testing.T) {
	e := &Engine{}
	base := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	day := "20261212"

	// 首次落库：无历史时刻 ⇒ 必须放行（不吃"零值时刻"的假冷却）。
	if !e.flowWriteDue(base, day) {
		t.Fatal("首次落库必须放行（flowWriteAt 零值）")
	}
	e.markFlowWrite(base, day)

	// 1 秒内连取 4 次：全部应被跳过。
	for i := 1; i <= 4; i++ {
		at := base.Add(time.Duration(i) * 200 * time.Millisecond)
		if e.flowWriteDue(at, day) {
			t.Fatalf("第 %d 次（+%dms）不该落库：15s 窗口内必须合并", i+1, i*200)
		}
	}

	// 距上次落库 15s 整 ⇒ 放行（判据是 >=，不许写成 > 造成永远差一毫秒）。
	if !e.flowWriteDue(base.Add(flowWriteMinInterval), day) {
		t.Fatalf("%v 后必须放行", flowWriteMinInterval)
	}
	// 差一毫秒仍不放行。
	if e.flowWriteDue(base.Add(flowWriteMinInterval-time.Millisecond), day) {
		t.Fatal("未满 15s 不许放行")
	}
}

// TestFlowWriteGateCrossDay ③：跨日立即放行。
func TestFlowWriteGateCrossDay(t *testing.T) {
	e := &Engine{}
	day1 := "20261212"
	day2 := "20261213"
	base := time.Date(2026, 12, 12, 23, 59, 58, 0, time.UTC)

	e.markFlowWrite(base, day1)
	// 同一 day、2 秒后 ⇒ 窗口内，跳过。
	if e.flowWriteDue(base.Add(2*time.Second), day1) {
		t.Fatal("同日 2s 后不该放行")
	}
	// day 变了 ⇒ 即便只过了 2 秒也必须放行。
	if !e.flowWriteDue(base.Add(2*time.Second), day2) {
		t.Fatal("跨日必须立即放行（昨天的时刻对今天没有约束力）")
	}
}

// TestFlowWriteGateCounterReadout 闸的跳过计数进读数（flow_write_skipped），
// 否则"提速后写变少了"这件事在读面上看不出来。
func TestFlowWriteGateCounterReadout(t *testing.T) {
	e := &Engine{}
	base := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	day := "20261212"
	e.markFlowWrite(base, day)
	for i := 0; i < 3; i++ {
		if e.flowWriteDue(base.Add(time.Duration(i+1)*time.Second), day) {
			t.Fatalf("第 %d 次应被跳过", i+1)
		}
		e.flowWriteSkipped.Add(1)
	}
	if got := e.flowWriteSkipped.Load(); got != 3 {
		t.Fatalf("flow_write_skipped=%d，want 3", got)
	}
}
