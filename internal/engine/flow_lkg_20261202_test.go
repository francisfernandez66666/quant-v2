// flow_lkg_20261202_test.go — §292 A8-3..A8-6 资金流腿韧性锁（2026-12-02）。
//
// 五条：① 降频三档（60s → 180s → 600s）与恢复；② LKG 只用同日且 ≤10 分钟，超窗即弃权；
// ③ 跨日整份作废（昨天的旧值今天一个字节都不能用）；④ 相位错开只影响首次起点；
// ⑤ 读数三态分家（stale / age / src）与写库 source 标记。
package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"quant-trading-v2/internal/data"
)

// TestFlowTTLForLevel 降频三档是纯函数，档位与 TTL 必须一一对应。
// 为什么锁这条：TTL 是三处（取数闸、读数、日志）共用的唯一真源，
// 任何一处自己写 180/600 都会让"读数说降频了但实际还在 60s 打"。
func TestFlowTTLForLevel(t *testing.T) {
	cases := []struct {
		level int
		want  time.Duration
	}{
		{0, flowMoneyTTL},
		{1, flowTTLSlow},
		{2, flowTTLFloor},
		{3, flowTTLFloor}, // 越界按最严档，不许回到 base
	}
	for _, c := range cases {
		if got := flowTTLForLevel(c.level); got != c.want {
			t.Fatalf("level=%d TTL=%v，want %v", c.level, got, c.want)
		}
	}
	if !(flowMoneyTTL < flowTTLSlow && flowTTLSlow < flowTTLFloor) {
		t.Fatal("三档必须单调递增")
	}
	if flowTTLFloor <= 0 {
		t.Fatal("兜底档不许是 0（那是停摆，不是降频）")
	}
}

// TestNoteFlowRoundDowngradeAndRecover 连续整轮失败逐档降频，成功一次即回满速。
//
// §ADAPTIVE-THROTTLE §3.3.2 转移表把"成功 1 次 ⇒ Slow/Floor 回 Normal"写成硬口径
// （fast-fail 冷却已经保证不会在故障未愈时刷成功），因此从旧版的"连续两轮"改为一次。
func TestNoteFlowRoundDowngradeAndRecover(t *testing.T) {
	e := &Engine{throttle: data.NewThrottleRegistry()} // 独立 registry：不许与同包其它用例共享状态
	steps := []struct {
		roundOK bool
		want    int
	}{
		{false, 0}, // 1 次失败：还没到档
		{false, 0}, // 2 次
		{false, 1}, // 3 次 ⇒ 180s
		{false, 1},
		{false, 2}, // 5 次 ⇒ 600s
		{false, 2},
	}
	for i, s := range steps {
		e.noteFlowRound(s.roundOK)
		if e.flowDowngrade != s.want {
			t.Fatalf("第 %d 轮失败后档位=%d，want %d", i+1, e.flowDowngrade, s.want)
		}
	}
	// 转移表：成功 1 次即 Slow/Floor ⇒ Normal（清冷却）。
	e.noteFlowRound(true)
	if e.flowDowngrade != 0 {
		t.Fatalf("成功一轮应恢复满速，got level=%d", e.flowDowngrade)
	}
	if e.flowFailStreak != 0 || e.flowOKStreak != 1 {
		t.Fatalf("连击计数不符: fail=%d ok=%d", e.flowFailStreak, e.flowOKStreak)
	}
	// 降频等级是 registry tier 的镜像：tier 回到 Normal，TTL 也回到今天常量。
	if got := e.throttleRegistry().TierOf(flowScope); got != data.TierNormal {
		t.Fatalf("恢复后 tier=%v want normal", got)
	}
	if got := e.flowTTL(); got != flowMoneyTTL {
		t.Fatalf("恢复后 TTL=%v want %v", got, flowMoneyTTL)
	}
}

// TestFlowLKGWindowAndCrossDay LKG 只用同日且 ≤10 分钟；跨日整份作废。
func TestFlowLKGWindowAndCrossDay(t *testing.T) {
	e := &Engine{}
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.Local)
	pct, delta := 1.5, 0.42
	e.storeFlowLKG(base, "20261202", &pct, &delta, nil, nil)

	if !e.flowLKGWithinAge(base.Add(5*time.Minute), "20261202") {
		t.Fatal("5 分钟内应可用")
	}
	if !e.flowLKGWithinAge(base.Add(flowLKGMaxAge), "20261202") {
		t.Fatal("恰好 10 分钟应可用（闭区间）")
	}
	if e.flowLKGWithinAge(base.Add(flowLKGMaxAge+time.Second), "20261202") {
		t.Fatal("超 10 分钟必须弃权——静默旧值比没有值危险得多")
	}
	// 同日但时钟回拨（age<0）：不许当成"很新"。
	if e.flowLKGWithinAge(base.Add(-time.Second), "20261202") {
		t.Fatal("负年龄（钟差）不许当新鲜")
	}
	// 跨日：整份作废，连值都不许留。
	e.storeFlowLKG(base.Add(11*time.Minute), "20261203", nil, nil, nil, nil)
	if e.flowLKGWithinAge(base.Add(11*time.Minute), "20261203") {
		t.Fatal("跨日写口必须清掉昨天的 LKG")
	}
	if e.flowLKFMktOK || e.flowLKFMktPct != 0 || e.flowLKFMktDelta != 0 {
		t.Fatalf("跨日应清空大盘 LKG，got ok=%v pct=%v delta=%v",
			e.flowLKFMktOK, e.flowLKFMktPct, e.flowLKFMktDelta)
	}
}

// TestFlowLKGNotOverwrittenByFailure 失败轮不许覆盖已有的 LKG（否则旧值被自己的失败洗掉）。
func TestFlowLKGNotOverwrittenByFailure(t *testing.T) {
	e := &Engine{}
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.Local)
	pct, delta := 2.0, 0.6
	e.storeFlowLKG(base, "20261202", &pct, &delta, nil, nil)
	// 失败轮：调用方传 nil（=本轮没取到），且时间推进。
	e.storeFlowLKG(base.Add(time.Minute), "20261202", nil, nil, nil, nil)
	if !e.flowLKFMktOK || e.flowLKFMktPct != 2.0 || e.flowLKFMktDelta != 0.6 {
		t.Fatalf("失败轮不许洗掉 LKG，got ok=%v pct=%v", e.flowLKFMktOK, e.flowLKFMktPct)
	}
}

// TestFlowPhaseOffset 相位错开：空 uid 恒 0（单账号字节不变），非空落在 0..上界且稳定。
func TestFlowPhaseOffset(t *testing.T) {
	if d := flowPhaseOffset("", flowMoneyTTL); d != 0 {
		t.Fatalf("空 uid 必须不错开（今天的行为），got %v", d)
	}
	seen := map[time.Duration]bool{}
	for _, uid := range []string{"u_1", "u_2", "u_1785377969825355000", "u_1792728708736589500"} {
		d := flowPhaseOffset(uid, flowMoneyTTL)
		if d < 0 || d >= flowPhaseMaxSec*time.Second {
			t.Fatalf("uid=%s 相位 %v 越界", uid, d)
		}
		if d != flowPhaseOffset(uid, flowMoneyTTL) {
			t.Fatalf("uid=%s 相位不稳定（每轮变等于随机丢数）", uid)
		}
		if d%time.Second != 0 {
			t.Fatalf("uid=%s 相位不是整秒：%v", uid, d)
		}
		seen[d] = true
	}
	if len(seen) < 2 {
		t.Fatalf("四个不同 uid 全撞同一相位（%v），错开等于没做", seen)
	}
	// 错开上界必须远小于 base TTL，否则会变成"刷新周期不同"。
	if flowPhaseMaxSec*time.Second >= flowMoneyTTL/2 {
		t.Fatalf("相位上界 %ds 相对 base TTL %v 太大", flowPhaseMaxSec, flowMoneyTTL)
	}
	// §ADAPTIVE-THROTTLE §3.6.2：上界随 TTL 缩，Fast 档（30s）下必须 ≤10s。
	if got := flowPhaseMaxSecFor(3 * flowMoneyTTL / 6); got > 10*time.Second {
		t.Fatalf("Fast 档相位上界 %v 必须 ≤10s，否则错开会跨进下一周期", got)
	}
	if d := flowPhaseOffset("u_1", flowMoneyTTL/2); d >= flowPhaseMaxSecFor(flowMoneyTTL/2) {
		t.Fatalf("TTL 缩短后相位 %v 必须落在新上界 %v 内", d, flowPhaseMaxSecFor(flowMoneyTTL/2))
	}
}

// TestFlowResilienceReadout 读数三态分家：stale / age / src 与写库 source 标记。
func TestFlowResilienceReadout(t *testing.T) {
	// 独立 registry：`data.Throttle()` 是进程级单例，同包其它用例喂过的观测会漏进来。
	e := &Engine{throttle: data.NewThrottleRegistry()}
	// 从没采过：src 空、不陈旧（缺席与陈旧必须分开）。
	ro := e.FlowResilience()
	if ro["market_src"] != "" || ro["market_stale"] != false {
		t.Fatalf("未采过时应 src=空 stale=false，got %+v", ro)
	}
	if ro["market_ttl_sec"] != int(flowMoneyTTL.Seconds()) {
		t.Fatalf("满速 TTL 读数不符: %+v", ro)
	}
	// 节点链未装配：三枚节点键必须缺席（缺席＝没有这条腿）。
	if _, ok := ro["market_nodes"]; ok {
		t.Fatalf("未装配节点链不该出现 market_nodes: %+v", ro)
	}

	// 新鲜读数。
	e.markFlowMktFresh()
	ro = e.FlowResilience()
	if ro["market_stale"] != false || ro["market_src"] != "fflow" || ro["market_age_sec"] != 0 {
		t.Fatalf("新鲜态读数不符: %+v", ro)
	}

	// LKG 读数：stale=true 且年龄是真实值。
	base := time.Now().Add(-90 * time.Second)
	pct, delta := 1.0, 0.2
	e.storeFlowLKG(base, "20261202", &pct, &delta, nil, nil)
	e.markFlowMktLKG(time.Now())
	ro = e.FlowResilience()
	if ro["market_stale"] != true || ro["market_src"] != "lkg" {
		t.Fatalf("LKG 态读数不符: %+v", ro)
	}
	if age, _ := ro["market_age_sec"].(int); age < 88 || age > 92 {
		t.Fatalf("market_age_sec 应约 90，got %v", ro["market_age_sec"])
	}

	// 写库 source 标记：陈旧必须带后缀，绝不与新鲜值同形。
	if got := flowMktSourceTag(true); got != "eastmoney_fflow_lkg" {
		t.Fatalf("陈旧 source=%q", got)
	}
	if got := flowMktSourceTag(false); got != "eastmoney_fflow" {
		t.Fatalf("新鲜 source=%q（现网既有取值不许变）", got)
	}
}

// TestSectorMapWithinAge 板块逐票表与大盘同一把尺（同日 + ≤10 分钟）。
func TestSectorMapWithinAge(t *testing.T) {
	e := &Engine{}
	now := time.Date(2026, 12, 2, 11, 0, 0, 0, time.Local)
	if e.sectorMapWithinAge(now, "20261202") {
		t.Fatal("从没采过必须弃权")
	}
	e.flowMoneyMu.Lock()
	e.sectorDeltaDay = "20261202"
	e.sectorDeltaAt = now
	e.sectorDeltaMap = map[string]float64{"BK0420": 0.1}
	e.flowMoneyMu.Unlock()
	if !e.sectorMapWithinAge(now.Add(time.Minute), "20261202") {
		t.Fatal("1 分钟内应可用")
	}
	if e.sectorMapWithinAge(now.Add(flowLKGMaxAge+time.Second), "20261202") {
		t.Fatal("超窗必须弃权")
	}
	if e.sectorMapWithinAge(now.Add(time.Minute), "20261203") {
		t.Fatal("跨日必须弃权")
	}
}

// §A7-6 / B7：四个资金流写库租约读数必须在册，且"没有租约"与"有租约"分得开。
func TestFlowLeaseReadout(t *testing.T) {
	e := &Engine{}
	ro := e.FlowResilience()
	for _, k := range []string{"flow_writer_skipped", "flow_snapshot_read_fail"} {
		if ro[k] != int64(0) {
			t.Fatalf("未发生时应为 0，键 %s = %v", k, ro[k])
		}
	}
	if _, ok := ro["flow_lease_owner_pid"]; ok {
		t.Fatalf("没有租约文件时 owner_pid 必须缺席（不是 pid=0）")
	}

	// 真写一个租约文件：读面要能回答"谁在写、租约多老"。
	dir := t.TempDir()
	e.marketLeasePath = filepath.Join(dir, "market_side_policy.lease")
	now := time.Now().Unix()
	if err := os.WriteFile(e.marketLeasePath, []byte(fmt.Sprintf("%d|%d", os.Getpid(), now)), 0o644); err != nil {
		t.Fatalf("write lease: %v", err)
	}
	pid, age := e.flowLeaseReadout(time.Now())
	if pid != strconv.Itoa(os.Getpid()) || age < 0 || age > 2 {
		t.Fatalf("租约读数不符 pid=%s age=%d", pid, age)
	}
	ro = e.FlowResilience()
	if ro["flow_lease_owner_pid"] != pid {
		t.Fatalf("读面未回显租约 owner: %+v", ro)
	}

	// 计数器只增不减（跟随者让出写库权 / 根级快照读失败）。
	e.flowWriterSkipped.Add(1)
	e.flowSnapshotReadFail.Add(2)
	ro = e.FlowResilience()
	if ro["flow_writer_skipped"] != int64(1) || ro["flow_snapshot_read_fail"] != int64(2) {
		t.Fatalf("计数读数不符: %+v", ro)
	}
}
