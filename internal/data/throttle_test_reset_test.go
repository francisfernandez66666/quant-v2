// throttle_test_reset_test.go — §ADAPTIVE-THROTTLE 测试隔离：进程级 registry 的冷却跨用例清零。
package data

import "testing"

// resetThrottleForTest 清空进程级 registry 的观测档案（测试专用）。
//
// 为什么必须这么做：配额/故障信号会把该 scope 的冷却推进到 `until`（30s 起，带 Retry-After 更长），
// 而 `Throttle()` 是进程级单例——同一个包里"先构造一个 4001/503 桩、再跑后面的同花顺用例"
// 会让后者全部拿到 `ErrThrottled` 而不是它要断言的业务错误。生产进程面对的是真上游，
// 不存在"两套桩之间瞬时切源"的形态，所以这不是产品缺陷，是夹具隔离问题。
//
// 就地清（不换全局指针）：Registry 的读写全在自身互斥锁里，换指针会与后台腿持有的旧实例分叉；
// 清 map 则对所有持有者同时生效。
func resetThrottleForTest(t *testing.T) {
	t.Helper()
	r := Throttle()
	r.mu.Lock()
	r.scopes = make(map[string]*upstream)
	r.enabled = true
	r.factor = throttleFastFactorDefault
	r.mu.Unlock()
	t.Cleanup(func() {
		r.mu.Lock()
		r.scopes = make(map[string]*upstream)
		r.enabled = true
		r.factor = throttleFastFactorDefault
		r.mu.Unlock()
	})
}
