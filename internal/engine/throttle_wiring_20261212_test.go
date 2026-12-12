// throttle_wiring_20261212_test.go — §ADAPTIVE-THROTTLE 引擎侧接线行为腿（2026-12-12 收尾轮）。
//
// 与 data 包那组同因：`consult:quote` / `minute:kline` 两条腿此前只被问 TTL、从未被喂观测，
// 于是 Fast 档永不发生。这里用**独立的 registry 实例**（`data.NewThrottleRegistry()`）注入引擎，
// 不碰进程级单例——否则同一进程里的其它用例会被本组的冷却窗拖住（§338 的夹具隔离纪律）。
package engine

import (
	"testing"

	"quant-trading-v2/internal/data"
)

// TestConsultBlockTTLFollowsRegistry 咨询数据块缓存跟着 registry 走。
//
// 三段：未观测 ⇒ 60s（今天的常量，零回归）；20 连成功 ⇒ 30s（Fast）；
// 3 连失败 ⇒ 180s（Slow，3×）。第三条是"被限流时别再每 60 秒顶一次"的现场形态。
func TestConsultBlockTTLFollowsRegistry(t *testing.T) {
	reg := data.NewThrottleRegistry()
	e := &Engine{throttle: reg}

	if got, want := e.consultBlockTTL(), consultBlockCacheTTL; got != want {
		t.Fatalf("未观测时咨询块缓存 = %v，期望 %v（Normal 档必须等于常量原值）", got, want)
	}

	for i := 0; i < 20; i++ { // 20 = data 包 throttleFastAfterOKs
		reg.Observe(consultQuoteScope, data.Outcome{OK: true})
	}
	if got, want := e.consultBlockTTL(), consultBlockCacheTTL/2; got != want {
		t.Fatalf("20 连成功后咨询块缓存 = %v，期望 %v（Fast 档 = normal × 0.5）", got, want)
	}

	for i := 0; i < 3; i++ { // 3 = data 包 throttleSlowAfterFails
		reg.Observe(consultQuoteScope, data.Outcome{Fail: true})
	}
	if got, want := e.consultBlockTTL(), 3*consultBlockCacheTTL; got != want {
		t.Fatalf("3 连失败后咨询块缓存 = %v，期望 %v（Slow 档 = 3×）", got, want)
	}
}

// TestMinuteKlineTTLFollowsRegistry 分时均线缓存同样跟着 registry 走。
// 只锁"数值会变"这一件事：观测点是否紧贴传输层成败由门禁 §338 ㉑ 的静态锁与
// `intraday_t.go` 的那段注释共同约束（早盘根数不足不许算失败）。
func TestMinuteKlineTTLFollowsRegistry(t *testing.T) {
	reg := data.NewThrottleRegistry()
	e := &Engine{throttle: reg}

	if got, want := e.throttleRegistry().TTL(minuteKlineScope, tMinuteTTLOf, 3*tMinuteTTLOf, 6*tMinuteTTLOf), tMinuteTTLOf; got != want {
		t.Fatalf("未观测时分时缓存 = %v，期望 %v", got, want)
	}
	for i := 0; i < 20; i++ {
		reg.Observe(minuteKlineScope, data.Outcome{OK: true})
	}
	if got, want := e.throttleRegistry().TTL(minuteKlineScope, tMinuteTTLOf, 3*tMinuteTTLOf, 6*tMinuteTTLOf), tMinuteTTLOf/2; got != want {
		t.Fatalf("20 连成功后分时缓存 = %v，期望 %v（Fast 档）", got, want)
	}
}

// TestThrottleWiringScopesAreDistinct 三条引擎侧 scope 不许拼成同一个键。
//
// 拼错（比如把 consult:quote 写成 em:flow）不会报错，只会让"咨询腿的限流"去拖慢
// 资金流腿的取数节奏——这正是方案 §3.5「不许跨 scope 连坐」要防的形态。
func TestThrottleWiringScopesAreDistinct(t *testing.T) {
	scopes := []string{flowScope, quoteFactorScope, consultQuoteScope, minuteKlineScope}
	seen := map[string]bool{}
	for _, s := range scopes {
		if seen[s] {
			t.Fatalf("scope %q 重复定义：两条腿会共享一份健康状态（跨 scope 连坐）", s)
		}
		seen[s] = true
	}
	if consultQuoteScope == flowScope || minuteKlineScope == quoteFactorScope {
		t.Fatal("引擎侧 scope 出现同值：读面上会分不清是哪条腿")
	}
}
