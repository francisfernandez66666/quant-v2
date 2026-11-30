// side_flow_persist_20261130_test.go — §SIDE-FLOW-PERSIST 当日采样状态落盘/恢复与桶占位锁。
//
// 本组锁三件事：
//  1. 重启不丢桶、上午锚、13:00 latch 与替补粘滞位（durable 指纹不含 Last，靠 60s 心跳刷新在途样本）；
//  2. 换源只作废**正在进行的**那个桶，已收口桶随 Source 保留，斜率仍只认同源相邻对；
//  3. 被否决的桶照样占位（Partial + 原因），桶号不出现洞、读数能说出"为什么没斜率"。
//
// English: locks for persisting the intraday side-flow sampling state (buckets / morning anchor /
// 13:00 latch / proxy stickies), same-source slope pairing, and rejected-bucket placeholders.
package engine

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/signalctl"
)

// persistTestEngine 造带临时落盘路径的最小引擎（只用于采样状态，不跑判定）。
func persistTestEngine(t *testing.T) *Engine {
	t.Helper()
	dir := t.TempDir()
	return &Engine{
		dataDir:      dir,
		sideFlow:     newSideFlowState(),
		sideFlowPath: filepath.Join(dir, "side_flow_state.json"),
	}
}

// seedSameSourceBuckets 用 4 个同源样本收口 3 桶（9:31/10:00/10:30/11:00），返回引擎。
// 净额与成交额都递增，保证每个桶都能真正算出 delta。
func seedSameSourceBuckets(t *testing.T) *Engine {
	t.Helper()
	e := persistTestEngine(t)
	now := sideTestTime(9, 31)
	e.sideFlow.Day = data.TradingDayDate(now)
	net, amt := 0.0, 100.0
	for _, hm := range [][2]int{{9, 31}, {10, 0}, {10, 30}, {11, 0}} {
		at := sideTestTime(hm[0], hm[1])
		net += 10
		amt += 100
		e.sideFlow.observe(at, sideFlowSample{Net: net, Amount: amt, Source: "em:000001.SH", At: at}, net/amt)
	}
	return e
}

// TestSideFlowPersistRoundTripKeepsBucketPair 落盘→恢复后桶、斜率与当前桶号逐位一致。
func TestSideFlowPersistRoundTripKeepsBucketPair(t *testing.T) {
	e := seedSameSourceBuckets(t)
	if len(e.sideFlow.Buckets) != 3 || e.sideFlow.CurrentBucket != 3 {
		t.Fatalf("fixture must close 3 buckets and sit in bucket 3, got %+v", e.sideFlow)
	}
	before := e.sideFlow.slopeDelta()
	if math.IsNaN(before) {
		t.Fatalf("fixture must have a computable slope, got %+v", e.sideFlow.Buckets)
	}
	now := sideTestTime(11, 1)
	e.sideMu.Lock()
	e.persistSideFlowLocked(now)
	e.sideMu.Unlock()
	if _, err := os.Stat(e.sideFlowPath); err != nil {
		t.Fatalf("persist must write the state file: %v", err)
	}
	st, note := restoreSideFlowState(e.sideFlowPath, now)
	if note == "" {
		t.Fatal("restore must report a readout line for an existing same-day file")
	}
	if len(st.Buckets) != 3 || st.CurrentBucket != 3 {
		t.Fatalf("restore must keep 3 buckets and bucket 3, got %+v", st)
	}
	if got := st.slopeDelta(); got != before {
		t.Fatalf("slope must survive the round trip, before=%.6f after=%.6f", before, got)
	}
	if st.Buckets[2].Source != "em:000001.SH" {
		t.Fatalf("restored buckets must keep their source, got %+v", st.Buckets[2])
	}
}

// TestSideFlowRestoreRejectsOtherDay 跨日文件整份忽略（不是"清空"——旧文件留着无害）。
func TestSideFlowRestoreRejectsOtherDay(t *testing.T) {
	e := seedSameSourceBuckets(t)
	e.sideMu.Lock()
	p := e.sideFlowPersistView()
	e.sideMu.Unlock()
	p.Day = "20261127"
	body, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	if err := os.WriteFile(e.sideFlowPath, body, 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	st, note := restoreSideFlowState(e.sideFlowPath, sideTestTime(11, 1))
	if note != "day_mismatch" {
		t.Fatalf("other-day file must be reported as day_mismatch, got %q", note)
	}
	if len(st.Buckets) != 0 || !math.IsNaN(st.slopeDelta()) {
		t.Fatalf("other-day state must not be restored, got %+v", st)
	}
}

// TestSideFlowRestoreIgnoresCorruptBody 三种坏件都整份忽略且不 panic。
func TestSideFlowRestoreIgnoresCorruptBody(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.json")
	bodies := []string{
		`{`,
		`{"v":99,"day":"20261124","buckets":[]}`,
		`{"v":1,"day":"20261124","buckets":[{"index":0,"start":"x"}]}`,
	}
	for _, body := range bodies {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		st, note := restoreSideFlowState(path, sideTestTime(10, 0))
		if note != "corrupt" && note != "" {
			t.Fatalf("corrupt body %q must be reported as corrupt/empty, got %q", body, note)
		}
		if len(st.Buckets) != 0 {
			t.Fatalf("corrupt body %q must not restore buckets, got %+v", body, st.Buckets)
		}
	}
}

// TestSideFlowRestoreDropsFutureAndOvernightSamples 未来/隔夜样本一律丢，已收口桶保留。
func TestSideFlowRestoreDropsFutureAndOvernightSamples(t *testing.T) {
	e := seedSameSourceBuckets(t)
	now := sideTestTime(11, 1)
	e.sideMu.Lock()
	p := e.sideFlowPersistView()
	e.sideMu.Unlock()
	// now+2h 的未来样本：所有字段合法，只有时刻越界。
	future := *p.Last
	future.At = now.Add(2 * time.Hour)
	p.Last = &future
	body, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal fixture: %v", err)
	}
	path := filepath.Join(t.TempDir(), "s.json")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	st, _ := restoreSideFlowState(path, now)
	if st.Last != nil {
		t.Fatalf("future sample must be dropped, got %+v", st.Last)
	}
	if len(st.Buckets) != 3 {
		t.Fatalf("buckets must survive a dropped sample, got %+v", st.Buckets)
	}
	// 昨天 15:00 的隔夜样本：同形丢弃。
	overnight := *p.Last
	overnight.At = sideTestTime(15, 0).AddDate(0, 0, -1)
	p.Last = &overnight
	body, _ = json.Marshal(p)
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	st, _ = restoreSideFlowState(path, now)
	if st.Last != nil {
		t.Fatalf("overnight sample must be dropped, got %+v", st.Last)
	}
}

// TestSideFlowRestoreKeepsLatchAndDailyStickies 粘滞位必须跟着恢复，否则重启 = 重新放开。
func TestSideFlowRestoreKeepsLatchAndDailyStickies(t *testing.T) {
	e := seedSameSourceBuckets(t)
	now := sideTestTime(13, 10)
	e.sideMu.Lock()
	e.sideFlow.Latch = signalctl.SidePolicyLatch{Kind: "no_new", Until: "14:00", Reason: "test_latch"}
	e.sideFlow.InflowReleased = true
	e.sideFlow.InflowFaded = true
	e.sideFlow.PMReleaseLatched = true
	e.sideFlow.ColdStartBakeWritten = true
	p := e.sideFlowPersistView()
	e.sideMu.Unlock()
	body, _ := json.Marshal(p)
	path := filepath.Join(t.TempDir(), "s.json")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	st, _ := restoreSideFlowState(path, now)
	if st.Latch.Kind != "no_new" || st.Latch.Until != "14:00" || st.Latch.Reason != "test_latch" {
		t.Fatalf("latch must be restored, got %+v", st.Latch)
	}
	if !st.InflowReleased || !st.InflowFaded || !st.PMReleaseLatched || !st.ColdStartBakeWritten {
		t.Fatalf("daily stickies must be restored, got %+v", st)
	}
}

// TestSideFlowRestoreKeepsAggFallback 替补缓存按落库口径重算 delta；超龄则不采样。
func TestSideFlowRestoreKeepsAggFallback(t *testing.T) {
	now := sideTestTime(10, 0)
	dir := t.TempDir()
	path := filepath.Join(dir, "s.json")
	p := sideFlowPersist{
		V: 1, Day: data.TradingDayDate(now),
		AggNet: sideFlowPtr(50), AggAmount: sideFlowPtr(1000), AggAt: now.Add(-5 * time.Minute),
	}
	body, _ := json.Marshal(p)
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	st, _ := restoreSideFlowState(path, now)
	want := signalctl.FlowPctToDelta(50, 1000)
	if math.IsNaN(st.AggDelta) || st.AggDelta != want {
		t.Fatalf("agg delta must be rebuilt from net/amount, want %.6f got %.6f", want, st.AggDelta)
	}
	// 超龄（20 分钟 > side_agg_max_age_sec=900s）⇒ sampleSideFlow 不采样，Last 保持 nil。
	e := sidePolicyEngine(t, true)
	e.sideFlow = st
	e.sideMu.Lock()
	p2 := e.sideFlowPersistView()
	e.sideMu.Unlock()
	p2.AggAt = now.Add(-20 * time.Minute)
	body, _ = json.Marshal(p2)
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	stale, _ := restoreSideFlowState(path, now)
	e.sideFlow = stale
	e.sampleSideFlow(now, sideFlowSample{}, false, 0, 0, 0)
	if e.sideFlow.Last != nil {
		t.Fatalf("a stale agg cache must not be sampled, got %+v", e.sideFlow.Last)
	}
}

// TestSideFlowSlopeRequiresSameSourcePair 跨源永远配不上对；同源相邻才给斜率。
func TestSideFlowSlopeRequiresSameSourcePair(t *testing.T) {
	s := newSideFlowState()
	s.Buckets = []sideFlowBucket{
		{Index: 0, Start: sideTestTime(9, 30), End: sideTestTime(10, 0), Delta: 0.1, Source: "em:000001.SH"},
		{Index: 1, Start: sideTestTime(10, 0), End: sideTestTime(10, 30), Delta: 0.3, Source: "em:000001.SH"},
		{Index: 2, Start: sideTestTime(10, 30), End: sideTestTime(11, 0), Delta: -0.2, Source: "em:000300.SH"},
	}
	if v, why := s.slopeDetail(); !math.IsNaN(v) || why != "source_mismatch" {
		t.Fatalf("cross-source pair must abstain with source_mismatch, got %.4f/%q", v, why)
	}
	s.Buckets = append(s.Buckets, sideFlowBucket{
		Index: 3, Start: sideTestTime(11, 0), End: sideTestTime(11, 30), Delta: 0.4, Source: "em:000300.SH",
	})
	v, why := s.slopeDetail()
	if math.IsNaN(v) || why != "" {
		t.Fatalf("same-source adjacent pair must produce a slope, got %.4f/%q", v, why)
	}
	if math.Abs(v-0.6) > 1e-9 {
		t.Fatalf("slope must be b-d, want 0.6 got %.6f", v)
	}
}

// TestSideFlowRejectedBucketOccupiesIndexSlot 被否决的桶照样占位，桶号不留洞。
func TestSideFlowRejectedBucketOccupiesIndexSlot(t *testing.T) {
	// ① duration：bucket1 的窗口内没有收口样本（10:00 起桶、10:31 才来下一枚）。
	s := newSideFlowState()
	s.Day = data.TradingDayDate(sideTestTime(9, 31))
	net, amt := 0.0, 100.0
	feed := func(h, m int) {
		at := sideTestTime(h, m)
		net += 10
		amt += 100
		s.observe(at, sideFlowSample{Net: net, Amount: amt, Source: "em:000001.SH", At: at}, net/amt)
	}
	feed(9, 31)  // 起桶 0
	feed(10, 0)  // 收口 0（边界样本恰在 10:00）
	feed(10, 31) // 起桶 2；桶 1 无窗口内样本 ⇒ 占位
	if len(s.Buckets) != 2 {
		t.Fatalf("rejected bucket must still be appended, got %+v", s.Buckets)
	}
	bad := s.Buckets[1]
	if bad.Index != 1 || !bad.Partial || !math.IsNaN(bad.Delta) || s.BucketClose != "duration" {
		t.Fatalf("duration rejection must occupy index 1 with a reason, got %+v close=%q", bad, s.BucketClose)
	}
	feed(11, 0) // 收口桶 2（相邻于 1）
	if len(s.Buckets) != 3 {
		t.Fatalf("bucket after the placeholder must close normally, got %+v", s.Buckets)
	}
	if s.Buckets[2].Index != s.Buckets[1].Index+1 {
		t.Fatalf("rejected bucket must not leave an index hole, got %+v", s.Buckets)
	}
	// ② amount_flat：缓存样本 Net/Amount 恒定 ⇒ 分母差为 0。
	s2 := newSideFlowState()
	s2.Day = data.TradingDayDate(sideTestTime(9, 31))
	s2.observe(sideTestTime(9, 31), sideFlowSample{Net: 10, Amount: 100, Source: "em:000001.SH", At: sideTestTime(9, 31)}, 0)
	s2.observe(sideTestTime(10, 0), sideFlowSample{Net: 10, Amount: 100, Source: "em:000001.SH", At: sideTestTime(10, 0)}, 0)
	if len(s2.Buckets) != 1 || !s2.Buckets[0].Partial || !math.IsNaN(s2.Buckets[0].Delta) || s2.BucketClose != "amount_flat" {
		t.Fatalf("flat amount must occupy the bucket with a reason, got %+v close=%q", s2.Buckets, s2.BucketClose)
	}
}

// TestSideFlowPersistSkipsUnchangedBody durable 未变且未到心跳就不写；+61s 才写心跳。
func TestSideFlowPersistSkipsUnchangedBody(t *testing.T) {
	e := seedSameSourceBuckets(t)
	now := sideTestTime(11, 1)
	e.sideMu.Lock()
	e.persistSideFlowLocked(now)
	savedAt := e.sideFlowSavedAt
	e.persistSideFlowLocked(now)
	e.sideMu.Unlock()
	if !e.sideFlowSavedAt.Equal(savedAt) {
		t.Fatalf("unchanged durable body must not rewrite, got %s -> %s", savedAt, e.sideFlowSavedAt)
	}
	e.sideMu.Lock()
	e.persistSideFlowLocked(now.Add(61 * time.Second))
	moved := e.sideFlowSavedAt
	e.sideMu.Unlock()
	if !moved.After(savedAt) {
		t.Fatalf("heartbeat must refresh the file after %s, got %s", sideFlowPersistEvery, moved)
	}
}

// TestSideFlowPersistRequiresDay 没有交易日身份的状态不许写成"今天的"。
func TestSideFlowPersistRequiresDay(t *testing.T) {
	e := persistTestEngine(t) // Day 为空
	e.sideMu.Lock()
	e.persistSideFlowLocked(sideTestTime(10, 0))
	e.sideMu.Unlock()
	if _, err := os.Stat(e.sideFlowPath); !os.IsNotExist(err) {
		t.Fatalf("empty-day state must not be persisted, err=%v", err)
	}
}
