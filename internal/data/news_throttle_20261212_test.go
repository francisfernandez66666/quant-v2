// news_throttle_20261212_test.go — §ADAPTIVE-THROTTLE 新闻四腿接缝的行为腿。
//
// 覆盖三件事（都是"会静默失效"的形状）：
//  1. 冷却窗内 admitNews 必须 fast-fail（包住 *ErrThrottled），且**只影响这一条腿**；
//  2. 200 零条目 = no_data（不冷却、不给加速额度），解析失败/网络错误 = 故障（冷却）；
//  3. 新闻探测节拍取四条腿里最慢的一档；关态/未登记恒等于今天的固定周期。
package data

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

// newsScopeSnap 只读取某 scope 的读数（不存在时返回 ok=false）。
func newsScopeSnap(t *testing.T, scope string) (TierSnapshot, bool) {
	t.Helper()
	for _, s := range Throttle().Snapshot().Scopes {
		if s.Scope == scope {
			return s, true
		}
	}
	return TierSnapshot{}, false
}

// TestNewsThrottleAdmitFastFailsInsideCooldown 冷却窗内拒绝且按 scope 隔离。
func TestNewsThrottleAdmitFastFailsInsideCooldown(t *testing.T) {
	resetThrottleForTest(t)

	// 一次 503 就足以开冷却（转移表：故障 1–2 ⇒ Normal + cooldownBase）。
	Throttle().Observe(newsScopeSina, Outcome{Code: http.StatusServiceUnavailable})

	release, err := admitNews(newsScopeSina)
	if err == nil {
		release()
		t.Fatal("冷却窗内 admitNews 必须 fast-fail，绝不能拿不到许可还放行")
	}
	var te *ErrThrottled
	if !errors.As(err, &te) {
		t.Fatalf("错误必须包住 *ErrThrottled（上层按它判重试），got %T: %v", err, err)
	}
	if te.Scope != newsScopeSina {
		t.Fatalf("冷却 scope 必须是 %s，got %s", newsScopeSina, te.Scope)
	}

	// 按 scope 隔离：同一个上游的另一条腿（财联社）不受影响。
	otherRelease, otherErr := admitNews(newsScopeCLS)
	if otherErr != nil {
		t.Fatalf("冷却绝不允许跨 scope 扩散，财联社被误伤: %v", otherErr)
	}
	otherRelease()

	// 冷却必须真的落在读数面上（否则前端只能看见"限速中"却不知道为什么）。
	snap, ok := newsScopeSnap(t, newsScopeSina)
	if !ok {
		t.Fatal("观测之后必须建档，读数缺席会让排障无从下手")
	}
	if snap.CooldownMS <= 0 {
		t.Fatalf("冷却读数必须为正，got %d", snap.CooldownMS)
	}
}

// TestNewsThrottleObservationClassification 三条观测分类：no_data 不冷却、故障冷却、429 只降速。
func TestNewsThrottleObservationClassification(t *testing.T) {
	t.Run("200零条目=no_data不冷却", func(t *testing.T) {
		resetThrottleForTest(t)
		observeNewsBody(newsScopeTHS, nil, nil)
		snap, ok := newsScopeSnap(t, newsScopeTHS)
		if !ok {
			t.Fatal("no_data 也应建档（succ 计数），否则读数看不出这条腿在不在跑")
		}
		if snap.CooldownMS != 0 {
			t.Fatalf("no_data 不许冷却（上游没拒绝我们），got %dms", snap.CooldownMS)
		}
		if snap.TierN != int(TierNormal) || snap.OKStreak != 0 {
			t.Fatalf("no_data 必须保持 Normal 且清零 okStreak，got tier=%s streak=%d", snap.Tier, snap.OKStreak)
		}
	})

	t.Run("解析失败=故障且冷却", func(t *testing.T) {
		resetThrottleForTest(t)
		observeNewsBody(newsScopeTHS, nil, errors.New("unexpected html"))
		snap, _ := newsScopeSnap(t, newsScopeTHS)
		if snap.CooldownMS <= 0 {
			t.Fatalf("解析失败必须当故障（反爬 HTML 打不出数据），got cooldown=%dms", snap.CooldownMS)
		}
		if snap.Fail == 0 {
			t.Fatal("故障次数必须递增")
		}
	})

	t.Run("429=配额只降速不降档并采纳RetryAfter", func(t *testing.T) {
		resetThrottleForTest(t)
		observeNewsHTTP(newsScopeCLS, &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{"Retry-After": []string{"90"}},
		})
		snap, _ := newsScopeSnap(t, newsScopeCLS)
		if snap.TierN != int(TierNormal) {
			t.Fatalf("429 是\"打太快\"不是\"上游坏了\"，不许降档，got %s", snap.Tier)
		}
		if snap.Rate >= snap.BaseRate {
			t.Fatalf("429 必须真的降速（rate < base_rate），got rate=%v base=%v", snap.Rate, snap.BaseRate)
		}
		if snap.RetryAfterMS < int64(80*time.Second/time.Millisecond) {
			t.Fatalf("上游给的 Retry-After 必须被采纳，got %dms", snap.RetryAfterMS)
		}
		if snap.CooldownMS < snap.RetryAfterMS {
			t.Fatalf("冷却不得短于上游要求的等待，cooldown=%dms retry=%dms", snap.CooldownMS, snap.RetryAfterMS)
		}
	})

	t.Run("503=故障降档", func(t *testing.T) {
		resetThrottleForTest(t)
		for i := 0; i < 3; i++ {
			Throttle().Observe(newsScopeEM, Outcome{Code: http.StatusServiceUnavailable})
		}
		snap, _ := newsScopeSnap(t, newsScopeEM)
		if snap.TierN != int(TierSlow) {
			t.Fatalf("连续 3 次故障必须降 Slow，got %s", snap.Tier)
		}
	})

	t.Run("连续成功可越过基准进Fast", func(t *testing.T) {
		resetThrottleForTest(t)
		for i := 0; i < throttleFastAfterOKs; i++ {
			Throttle().Observe(newsScopeSina, Outcome{OK: true})
		}
		snap, _ := newsScopeSnap(t, newsScopeSina)
		if snap.TierN != int(TierFast) {
			t.Fatalf("连续 %d 次成功后必须进 Fast（健康上游要被加速回满节奏），got %s", throttleFastAfterOKs, snap.Tier)
		}
		if snap.Rate < snap.BaseRate {
			t.Fatalf("Fast 档速率不得低于基准，got rate=%v base=%v", snap.Rate, snap.BaseRate)
		}
	})
}

// TestNewsProbeIntervalTracksSlowestNewsScope 探测节拍取最慢者；一条腿健康也压不过集体的慢。
func TestNewsProbeIntervalTracksSlowestNewsScope(t *testing.T) {
	resetThrottleForTest(t)
	const normal = 30 * time.Second

	if got := NewsProbeInterval(normal, 2*normal, 4*normal); got != normal {
		t.Fatalf("无观测时必须等于今天的固定周期，got %v", got)
	}

	// 一条腿降 Slow ⇒ 整体放慢到 slow 档。
	for i := 0; i < 3; i++ {
		Throttle().Observe(newsScopeTHS, Outcome{Code: http.StatusServiceUnavailable})
	}
	if got := NewsProbeInterval(normal, 2*normal, 4*normal); got != 2*normal {
		t.Fatalf("任一条腿 Slow 时整体必须放慢到 slow，got %v", got)
	}

	// 全部四条腿进地板 ⇒ 整体到 floor 档。
	for _, s := range newsProbeScopes {
		for i := 0; i < 5; i++ {
			Throttle().Observe(s, Outcome{Code: http.StatusServiceUnavailable})
		}
	}
	if got := NewsProbeInterval(normal, 2*normal, 4*normal); got != 4*normal {
		t.Fatalf("全部地板档时整体必须到 floor，got %v", got)
	}

	// 重置后只让一条腿进 Fast：最慢者仍是别的腿的 normal ⇒ 不许整体加速。
	resetThrottleForTest(t)
	for i := 0; i < throttleFastAfterOKs; i++ {
		Throttle().Observe(newsScopeCLS, Outcome{OK: true})
	}
	if got := NewsProbeInterval(normal, 2*normal, 4*normal); got != normal {
		t.Fatalf("只有一条腿进 Fast 时整体节奏应仍为 normal（取最慢），got %v", got)
	}
}

// TestNewsThrottleDisabledEqualsLegacyCadence 关态 = 今天字节行为（不建档、不放慢、不拒绝）。
func TestNewsThrottleDisabledEqualsLegacyCadence(t *testing.T) {
	resetThrottleForTest(t)
	Throttle().SetEnabled(false)
	t.Cleanup(func() { Throttle().SetEnabled(true) })

	const normal = 30 * time.Second
	for i := 0; i < 5; i++ {
		Throttle().Observe(newsScopeTHS, Outcome{Code: http.StatusServiceUnavailable})
	}
	if got := NewsProbeInterval(normal, 2*normal, 4*normal); got != normal {
		t.Fatalf("关态必须恒返回今天的固定周期，got %v", got)
	}
	release, err := admitNews(newsScopeTHS)
	if err != nil {
		t.Fatalf("关态绝不许拒绝请求，got %v", err)
	}
	release()
}

// TestNewsScopeConstantsSingleSource 四条新闻腿的 scope 名与探测清单同源（改名即红）。
func TestNewsScopeConstantsSingleSource(t *testing.T) {
	want := map[string]bool{
		"cls:news":  true,
		"sina:news": true,
		"em:news":   true,
		"ths:news":  true,
	}
	if len(newsProbeScopes) != len(want) {
		t.Fatalf("探测清单必须恰好四条腿，got %v", newsProbeScopes)
	}
	for _, s := range newsProbeScopes {
		if !want[s] {
			t.Fatalf("未知/改名后的新闻 scope 混进探测清单: %s", s)
		}
	}
	// 故意用一次 Admit 走通真实路径，确保常量真的能进 registry（拼错名字不会报错）。
	resetThrottleForTest(t)
	for _, s := range newsProbeScopes {
		release, err := Throttle().Admit(context.Background(), s)
		if err != nil {
			t.Fatalf("scope=%s 应可申请许可: %v", s, err)
		}
		release()
	}
}
