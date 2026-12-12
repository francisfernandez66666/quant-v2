// throttle_core_test.go — §ADAPTIVE-THROTTLE 注册表核心行为腿。
//
// 新闻四条腿的行为腿在 news_throttle_20261212_test.go（scope 常量 / 分类 / 节拍派生）；
// 本文件只盯注册表本体四件"读数上看不出来但真会改节拍"的事：
//
//	① Normal 档 TTL 必须逐值等于今天的常量（零回归锚，§338 ⑦）；
//	② 健康上游 20 连成功必须真的进 Fast 且 TTL 按 factor 缩短、rate 不许越过 base（§338 ⑩）；
//	③ 冷却窗内 Admit 必须 fast-fail，绝不 sleep（§338 ⑨ 行为腿）；
//	④ 关态 = 今天字节行为：TTL 原值、Registered=false、Admit 放行（§338 ⑰）。
//
// 另外把 429 的"只降速不降档 + 采纳 Retry-After"也钉成行为（§338 ⑤ 的 429 分支）。
//
// 全部用独立实例（NewThrottleRegistry）+ 注入时钟，不碰进程级单例，
// 避免与新闻腿测试互相污染冷却状态（那条纪律见 throttle_test_reset_test.go）。
package data

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"testing"
	"time"
)

// throttleTestNow 固定时钟基点，避免用例随真实钟漂移。
func throttleTestNow() time.Time {
	return time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
}

// throttleUntilOf 读某 scope 的冷却截止（同包测试专用，持锁读）。
func throttleUntilOf(r *Registry, scope string) time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	if u, ok := r.scopes[scope]; ok {
		return u.until
	}
	return time.Time{}
}

// TestThrottleNormalTTLIsLegacyConstants ⑦：Normal 档 TTL 逐值等于今天的三档常量。
func TestThrottleNormalTTLIsLegacyConstants(t *testing.T) {
	r := NewThrottleRegistry()
	now := throttleTestNow()
	r.SetClock(func() time.Time { return now })

	// 健康观测后仍是 Normal（okStreak 未到提速门槛），TTL 必须原值。
	r.Observe("test:flow", Outcome{Code: 200, OK: true})
	if got := r.TierOf("test:flow"); got != TierNormal {
		t.Fatalf("单次成功后档位 = %v，期望 Normal", got)
	}
	if got := r.TTL("test:flow", 60*time.Second, 180*time.Second, 600*time.Second); got != 60*time.Second {
		t.Fatalf("Normal 档 TTL = %v，期望 60s（今天的常量原值）", got)
	}

	// 未登记 scope 也必须是 normal（消费方在 registry 没接管时读到的就是原值）。
	if got := r.TTL("test:unknown", 5*time.Second, 10*time.Second, 20*time.Second); got != 5*time.Second {
		t.Fatalf("未登记 scope TTL = %v，期望 5s", got)
	}
}

// TestThrottleHealthyAcceleratesToFast ⑩：20 连成功进 Fast，TTL = normal×factor，rate 不越 base。
func TestThrottleHealthyAcceleratesToFast(t *testing.T) {
	r := NewThrottleRegistry()
	now := throttleTestNow()
	r.SetClock(func() time.Time { return now })

	const scope = "test:accelerate"
	for i := 0; i < throttleFastAfterOKs; i++ {
		r.Normalize(scope, Outcome{Code: 200, OK: true}, now)
	}
	if got := r.TierOf(scope); got != TierFast {
		t.Fatalf("%d 连成功后档位 = %v，期望 Fast（健康必须提速，不是只恢复）", throttleFastAfterOKs, got)
	}
	// 出厂系数必须钉住 0.5：若只按 FastFactor() 自乘推导，把默认值改成 1.0（＝不提速）
	// 这条用例仍会绿——那是"读数自证读数"，锁不住 owner 的口径。
	if got := r.FastFactor(); got != 0.5 {
		t.Fatalf("Fast 档系数出厂值 = %v，期望 0.5（owner 2026-12-12 拍板）", got)
	}
	want := time.Duration(float64(60*time.Second) * r.FastFactor())
	if got := r.TTL(scope, 60*time.Second, 180*time.Second, 600*time.Second); got != want {
		t.Fatalf("Fast 档 TTL = %v，期望 %v（normal×factor）", got, want)
	}
	// 提速只缩节拍，绝不放宽令牌桶上限（否则 Fast 档会把上游打成风暴）。
	if rate, base := r.Rate(scope), r.BaseRate(scope); rate > base {
		t.Fatalf("Fast 档 rate = %v 越过 base = %v", rate, base)
	}
	// 下界 1s：极短周期腿也不许被 factor 压到 0。
	if got := r.TTL(scope, 500*time.Millisecond, time.Second, 2*time.Second); got < time.Second {
		t.Fatalf("Fast 档 TTL = %v，期望不低于 1s 下界", got)
	}
}

// TestThrottleAdmitFastFailsInsideCooldown ⑨：冷却窗内立即返回 ErrThrottled，不 sleep。
func TestThrottleAdmitFastFailsInsideCooldown(t *testing.T) {
	r := NewThrottleRegistry()
	now := throttleTestNow()
	r.SetClock(func() time.Time { return now })

	const scope = "test:cooldown"
	// 一次 503：故障降档并开冷却（30s 起）。
	r.Normalize(scope, Outcome{Code: 503}, now)
	until := throttleUntilOf(r, scope)
	if !until.After(now) {
		t.Fatalf("503 后冷却未开启：until=%v now=%v", until, now)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	release, err := r.Admit(ctx, scope)
	elapsed := time.Since(start)
	if release != nil {
		t.Fatalf("冷却窗内 Admit 返回了 release，期望 nil")
	}
	var te *ErrThrottled
	if !errors.As(err, &te) {
		t.Fatalf("冷却窗内 Admit 错误 = %v，期望 ErrThrottled", err)
	}
	if te.Scope != scope || !te.Until.Equal(until) {
		t.Fatalf("ErrThrottled = %+v，期望 scope=%s until=%v", te, scope, until)
	}
	if elapsed > 50*time.Millisecond {
		t.Fatalf("Admit 在冷却窗内耗时 %v，期望立即返回（绝不 sleep）", elapsed)
	}
}

// TestThrottleQuotaOnlySlowsRate ⑤：429 只降速不降档，且采纳 Retry-After。
func TestThrottleQuotaOnlySlowsRate(t *testing.T) {
	r := NewThrottleRegistry()
	now := throttleTestNow()
	r.SetClock(func() time.Time { return now })

	const scope = "test:quota"
	r.Normalize(scope, Outcome{Code: 200, OK: true}, now)
	base := r.BaseRate(scope)
	retryAfter := 90 * time.Second
	r.Normalize(scope, Outcome{Code: 429, RetryAfter: retryAfter}, now)

	if got := r.TierOf(scope); got != TierNormal {
		t.Fatalf("429 后档位 = %v，期望仍是 Normal（配额信号不降档）", got)
	}
	if got := r.Rate(scope); got >= base {
		t.Fatalf("429 后 rate = %v，期望低于 base = %v（必须降速）", got, base)
	}
	until := throttleUntilOf(r, scope)
	if got := until.Sub(now); got < retryAfter {
		t.Fatalf("429 冷却 %v，期望不短于 Retry-After %v", got, retryAfter)
	}
	// 档位没降 ⇒ TTL 仍是 normal（配额信号只作用于令牌桶与冷却）。
	if got := r.TTL(scope, 60*time.Second, 180*time.Second, 600*time.Second); got != 60*time.Second {
		t.Fatalf("429 后 TTL = %v，期望 60s（不降档）", got)
	}
}

// TestThrottleDisabledEqualsLegacy ⑰：关态三条行为腿 = 今天。
func TestThrottleDisabledEqualsLegacy(t *testing.T) {
	r := NewThrottleRegistry()
	now := throttleTestNow()
	r.SetClock(func() time.Time { return now })
	r.SetEnabled(false)

	// ① 观测不建状态、不改档位。
	if got := r.Normalize("test:off", Outcome{Code: 503}, now); got != TierNormal {
		t.Fatalf("关态 Normalize = %v，期望 Normal", got)
	}
	if r.Registered("test:off") {
		t.Fatalf("关态 Registered = true，期望 false（消费方必须回落今天的老路径）")
	}
	// ② TTL 恒原值。
	if got := r.TTL("test:off", 60*time.Second, 180*time.Second, 600*time.Second); got != 60*time.Second {
		t.Fatalf("关态 TTL = %v，期望 60s", got)
	}
	// ③ Admit 恒放行（不冷却、不阻塞）。
	release, err := r.Admit(context.Background(), "test:off")
	if err != nil {
		t.Fatalf("关态 Admit 错误 = %v，期望 nil（等于今天：没有节流层）", err)
	}
	if release == nil {
		t.Fatalf("关态 Admit release = nil，期望可调用的一次性释放")
	}
	release()
}

// TestThrottleSnapshotJSONShape ⑬：`/api/status.throttle` 的载荷形状。
//
// 为什么锁 JSON 键名而不是结构体字段名：前端与读面吃的是序列化后的键，
// 字段改名而 json tag 不变时用例照样绿，可屏上已经空了。这里直接断言序列化结果。
func TestThrottleSnapshotJSONShape(t *testing.T) {
	r := NewThrottleRegistry()
	now := throttleTestNow()
	r.SetClock(func() time.Time { return now })
	r.Configure("shape:a", 3, 5, 6)
	r.Observe("shape:a", Outcome{OK: true})

	raw, err := json.Marshal(r.Snapshot())
	if err != nil {
		t.Fatalf("Snapshot 序列化失败: %v", err)
	}
	s := string(raw)
	for _, key := range []string{
		`"enabled"`, `"fast_factor"`, `"tiers"`, `"scopes"`, `"last_change_ms"`,
	} {
		if !strings.Contains(s, key) {
			t.Fatalf("载荷缺键 %s: %s", key, s)
		}
	}
	for _, key := range []string{
		`"fast"`, `"normal"`, `"slow"`, `"floor"`,
		`"scope"`, `"tier"`, `"tier_n"`, `"rate"`, `"base_rate"`,
		`"burst"`, `"base_burst"`, `"conc"`, `"base_conc"`,
		`"ok_streak"`, `"fail_streak"`, `"quota_streak"`, `"succ"`, `"fail"`,
		`"rl429"`, `"last_code"`,
	} {
		if !strings.Contains(s, key) {
			t.Fatalf("载荷缺键 %s: %s", key, s)
		}
	}
	// 关态：只回 enabled + fast_factor 两键（不许出现 scopes/tiers 的零值假读数）。
	r.SetEnabled(false)
	rawOff, err := json.Marshal(r.Snapshot())
	if err != nil {
		t.Fatalf("关态序列化失败: %v", err)
	}
	off := string(rawOff)
	if !strings.Contains(off, `"enabled":false`) {
		t.Fatalf("关态 enabled 必须为 false: %s", off)
	}
	if strings.Contains(off, `"scopes":[{`) {
		t.Fatalf("关态不许带 scope 行（会被读成\"有读数且全 Normal\"）: %s", off)
	}
}

// TestThrottleLogsOnlyOnChange 钉住 §8 的 journal 读数：
// 档位/速率真的变了才打一行 [throttle]，Observe 每轮都调也不许刷屏。
//
// 这条腿的价值：日志文案是排障契约（"哪一格被压过、压到多少"），
// 写成"每轮都打"会把一行关键读数淹在几千行里，等于没有。
func TestThrottleLogsOnlyOnChange(t *testing.T) {
	r := NewThrottleRegistry()
	now := throttleTestNow()
	r.SetClock(func() time.Time { return now })

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	// ① 健康一次：rate 本来就在 base（加性增被夹回 base），无变化 ⇒ 不许出行。
	r.Observe("test:log", Outcome{Code: 200, OK: true})
	if strings.Contains(buf.String(), "[throttle]") {
		t.Fatalf("无速率/档位变化却打了日志: %q", buf.String())
	}

	// ② 429：速率 3.00 → 1.50（只降速不降档）⇒ 恰好一行。
	r.Observe("test:log", Outcome{Code: 429, Quota: true})
	lines := strings.Count(buf.String(), "[throttle]")
	if lines != 1 {
		t.Fatalf("429 后 [throttle] 行数 = %d，期望 1: %q", lines, buf.String())
	}
	if !strings.Contains(buf.String(), "scope=test:log") || !strings.Contains(buf.String(), "rate=3.00→1.50") {
		t.Fatalf("日志缺 scope/rate 读数: %q", buf.String())
	}

	// ③ NoData：既不算成功也不改速率 ⇒ 不许再多一行。
	r.Observe("test:log", Outcome{Code: 200, NoData: true})
	if got := strings.Count(buf.String(), "[throttle]"); got != 1 {
		t.Fatalf("NoData 不该出行，现有 %d 行: %q", got, buf.String())
	}

	// ④ 连续 3 次故障进 Slow：档位变了，必须再出一行且 tier=slow。
	r.Observe("test:log", Outcome{Code: 503, Fail: true})
	r.Observe("test:log", Outcome{Code: 503, Fail: true})
	r.Observe("test:log", Outcome{Code: 503, Fail: true})
	if !strings.Contains(buf.String(), "tier=slow") || !strings.Contains(buf.String(), "scope=test:log") {
		t.Fatalf("进 Slow 档没有对应的 tier=slow 日志: %q", buf.String())
	}
}
