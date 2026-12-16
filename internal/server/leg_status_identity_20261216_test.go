// leg_status_identity_20261216_test.go — §WL-SELFCHECK（2026-12-16 / F-4 / G-1）Go 侧行为锁。
//
// 盒子心跳新增五枚身份键（allow_n / allow_sha / arm_live_n / arm_live_sha / params_sha）：
//  1. parseLegStatusReason 逐键白名单解析，未知键/坏数字不污染、不算更新；
//  2. whitelistDigestSHA12 与 report_uplink._sha12_text 同拼法（排序 + "|" + sha256 前 12），
//     顺序无关、集合变化必变；
//  3. checkWhitelistDrift 只在 heartbeat 且盒子报齐时比较，连续 3 次不一致才 opslog 告警
//     （一次时差/烘参发版窗口不刷屏），匹配立即清零；只告警不自动翻。
//
// English: §WL-SELFCHECK regression — five heartbeat identity keys parse strictly, digest
// matches the box-side sorted-join-sha12 scheme, and drift alerts only on the 3rd consecutive
// mismatched heartbeat (matching resets the streak; alert-only, never auto-flip).
package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/opslog"
)

// TestParseLegStatusReasonIdentityKeys 五键解析 + 未知键/坏数字不污染。
func TestParseLegStatusReasonIdentityKeys(t *testing.T) {
	var st legStatus
	reason := "executor_version=v1 allow_n=3 allow_sha=abc123def456 " +
		"arm_live_n=2 arm_live_sha=112233445566 params_sha=998877665544"
	if !parseLegStatusReason(reason, &st) {
		t.Fatal("合法 reason 应报告有更新")
	}
	if st.AllowN != 3 || st.AllowSHA != "abc123def456" ||
		st.ArmLiveN != 2 || st.ArmLiveSHA != "112233445566" || st.ParamsSHA != "998877665544" {
		t.Fatalf("五枚身份键解析不对: %+v", st)
	}
	if st.ExecutorVersion != "v1" {
		t.Fatalf("旧键解析不应回归: %+v", st)
	}

	before := st
	if parseLegStatusReason("unknown_key=zzz allow_n=not-a-number arm_live_n=nan", &st) {
		t.Fatal("未知键/坏数字不应算有更新")
	}
	if st != before {
		t.Fatalf("未知键/坏数字不得污染任何字段: before=%+v after=%+v", before, st)
	}
}

// TestWhitelistDigestSHA12Shapes 摘要拼法与盒子侧一致：顺序无关、集合变化必变。
func TestWhitelistDigestSHA12Shapes(t *testing.T) {
	a := whitelistDigestSHA12([]string{"dragon", "fac_1"})
	b := whitelistDigestSHA12([]string{"fac_1", "dragon"})
	if a != b {
		t.Fatalf("同一集合不同顺序摘要应相同: %q vs %q", a, b)
	}
	if len(a) != 12 {
		t.Fatalf("摘要应固定 12 位, got %q", a)
	}
	if c := whitelistDigestSHA12([]string{"dragon", "fac_2"}); c == a {
		t.Fatalf("集合变化摘要不应相同: %q", c)
	}
	// 固定向量：sorted("dragon","fac_1") = "dragon|fac_1" 的 sha256 前 12 位，
	// 与 report_uplink._sha12_text 的 Python 端逐字节一致（跨语言同拼法锁）。
	if got, want := a, "e6960d32f73c"; got != want {
		t.Fatalf("摘要向量与 Python _sha12_text 不一致: got=%q want=%q", got, want)
	}
}

// TestWhitelistDriftWarnsOnThirdMismatch 连续 3 次不一致才告警：前两次只累计 streak，
// 第 3 次写 opslog 并清零；匹配摘要时立即清零且不告警。
func TestWhitelistDriftWarnsOnThirdMismatch(t *testing.T) {
	uid := "u_wl_drift"
	delete(whitelistDriftStreak, uid)
	t.Cleanup(func() { delete(whitelistDriftStreak, uid) })

	s := newLegStatusServer(t)
	rtDir := filepath.Join(s.cacheDir, "accounts", uid)
	if err := os.MkdirAll(rtDir, 0o755); err != nil {
		t.Fatalf("mkdir runtime dir: %v", err)
	}
	rt := `{"params":{"enabled_strategies":["fac_1","dragon"]}}`
	if err := os.WriteFile(filepath.Join(rtDir, "carrier_params_runtime.json"), []byte(rt), 0o600); err != nil {
		t.Fatalf("write runtime params: %v", err)
	}
	logDir := t.TempDir()
	opslog.Init(logDir, 0)

	wantSHA := whitelistDigestSHA12([]string{"dragon", "fac_1"})
	wrongSHA := "000000000000"
	if wantSHA == wrongSHA {
		t.Fatal("测试向量撞车：wrongSHA 不能等于真实摘要")
	}
	ev := qmtReportEvent{
		Type:   "heartbeat",
		Reason: "allow_n=0 allow_sha=" + wrongSHA + " arm_live_n=0 arm_live_sha=x params_sha=abcdef012345",
	}
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

	s.recordLegStatus(uid, ev, now)
	if got := whitelistDriftStreak[uid]; got != 1 {
		t.Fatalf("第 1 次不一致 streak 应为 1, got %d", got)
	}
	s.recordLegStatus(uid, ev, now.Add(time.Minute))
	if got := whitelistDriftStreak[uid]; got != 2 {
		t.Fatalf("第 2 次不一致 streak 应为 2, got %d", got)
	}
	readOpslog := func() string {
		files, _ := filepath.Glob(filepath.Join(logDir, "opslog-*.log"))
		var b strings.Builder
		for _, f := range files {
			raw, _ := os.ReadFile(f)
			b.Write(raw)
		}
		return b.String()
	}
	if strings.Contains(readOpslog(), "carrier_whitelist_drift") {
		t.Fatal("前两次不一致不应告警（避免烘参发版时差刷屏）")
	}
	s.recordLegStatus(uid, ev, now.Add(2*time.Minute))
	if got := whitelistDriftStreak[uid]; got != 0 {
		t.Fatalf("第 3 次告警后 streak 应清零, got %d", got)
	}
	logText := readOpslog()
	if !strings.Contains(logText, "carrier_whitelist_drift") ||
		!strings.Contains(logText, "uid="+uid) ||
		!strings.Contains(logText, "runtime_sha="+wantSHA) {
		t.Fatalf("第 3 次不一致应落 carrier_whitelist_drift 告警行, got:\n%s", logText)
	}

	// 匹配摘要：连续匹配多次也不告警、streak 保持 0。
	matchEv := ev
	matchEv.Reason = "allow_n=2 allow_sha=" + wantSHA + " arm_live_n=0 arm_live_sha=x params_sha=abcdef012345"
	for i := 0; i < 3; i++ {
		s.recordLegStatus(uid, matchEv, now.Add(time.Duration(3+i)*time.Minute))
	}
	if got := whitelistDriftStreak[uid]; got != 0 {
		t.Fatalf("匹配摘要后 streak 应为 0, got %d", got)
	}
}

// TestWhitelistDriftSkipsWhenBoxSilent 旧盒子/缺数（缺 allow_sha 或 params_sha="-1"）
// 必须跳过比较——缺数不是漂移，绝不能把没报当不一致累计。
func TestWhitelistDriftSkipsWhenBoxSilent(t *testing.T) {
	uid := "u_wl_silent"
	delete(whitelistDriftStreak, uid)
	t.Cleanup(func() { delete(whitelistDriftStreak, uid) })

	s := newLegStatusServer(t)
	rtDir := filepath.Join(s.cacheDir, "accounts", uid)
	if err := os.MkdirAll(rtDir, 0o755); err != nil {
		t.Fatalf("mkdir runtime dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rtDir, "carrier_params_runtime.json"),
		[]byte(`{"params":{"enabled_strategies":["dragon"]}}`), 0o600); err != nil {
		t.Fatalf("write runtime params: %v", err)
	}
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	for _, reason := range []string{
		"executor_version=v1",                            // 旧盒子无身份键
		"allow_n=0 allow_sha=000000000000 params_sha=-1", // 烘参读不到
	} {
		s.recordLegStatus(uid, qmtReportEvent{Type: "heartbeat", Reason: reason}, now)
	}
	if got := whitelistDriftStreak[uid]; got != 0 {
		t.Fatalf("缺数/旧盒子应跳过比较, streak=%d", got)
	}
	// 非 heartbeat 事件即使带不一致身份也不比较（只有心跳是身份读数面）。
	ev := qmtReportEvent{Type: "trade", Reason: "allow_n=0 allow_sha=000000000000 params_sha=abcdef012345"}
	s.recordLegStatus(uid, ev, now)
	if got := whitelistDriftStreak[uid]; got != 0 {
		t.Fatalf("非 heartbeat 不应累计漂移, streak=%d", got)
	}
}
