// pool_privileged_test.go — 双凸形态特权只读读数行为测试（2026-12-24 A 档）。
//
// 锁三件事：
//  1. 正常评分返回的 Evaluation 必须带 PoolPrivileged=true（与 dragon/n_shape 同口径）；
//  2. 今日走弱进入 watch 分支时，PoolPrivileged 仍为 true（拦截/观察不丢只读读数）；
//  3. dbBlockedEval 构造的拦截评估同样带 PoolPrivileged=true。
//
// 注意：Evaluate 占位 stub（Level="stub"）按方案保持不设 PoolPrivileged，
// 与 dragon.go / n_shape.go 的 stub 口径一致，本测试不反向锁 stub。
package double_bump

import "testing"

// TestDoubleBumpPoolPrivilegedReadout 验证双凸三种实际评估路径的 PoolPrivileged 读数。
func TestDoubleBumpPoolPrivilegedReadout(t *testing.T) {
	// 1) 正常评分路径：复用 dim_reasons_test.go 的 greenBump 夹具（绿日放量上攻）。
	si, kl := greenBump()
	if ev := newTest().EvaluateReal("600001", si, kl); ev == nil || !ev.PoolPrivileged {
		t.Fatalf("双凸正常评估应带 PoolPrivileged=true, got %+v", ev)
	}

	// 2) 走弱 watch 路径：ChangePct=-2.0 低于 dbWeakDayPct(-1.5)，命中 162 行早退分支。
	weak := *si
	weak.ChangePct = -2.0
	if ev := newTest().EvaluateReal("600001", &weak, kl); ev == nil || !ev.PoolPrivileged {
		t.Fatalf("双凸走弱 watch 评估应带 PoolPrivileged=true, got %+v", ev)
	}

	// 3) 准入闸拦截路径：dbBlockedEval 由七处拦截分支共用，必须带同一读数。
	if ev := dbBlockedEval("probe", nil); ev == nil || !ev.PoolPrivileged {
		t.Fatalf("双凸被拦截评估应带 PoolPrivileged=true, got %+v", ev)
	}
}
