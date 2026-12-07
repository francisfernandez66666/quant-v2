// vag_llm_test.go §VAG-GATE-LLM（2026-12-07）LLM 语义复核后端的行为腿。
//
// 锁六件事（都是"接上但没牙"的常见坏法）：
//  1. 开 AllowLLM + 有 reviewer 时，VaGCheck **真的消费**它，否决就降档到 "语义LLM"；
//  2. AllowLLM 关时**一次都不调**（默认路径不碰网络）；
//  3. 规则闸门已否决时**不调**（不把 LLM 预算浪费在注定被拒的组合上）；
//  4. reviewer 出错 fail-open（视为通过，不误杀）；
//  5. 同一组合本轮只问一次（缓存）；
//  6. 解析：PASS / FAIL / 歧义 → 分别通过 / 否决 / fail-open。
//
// English: behavior locks for the LLM VaG reviewer — consumed when enabled, never called when
// disabled or after a rule rejection, fail-open on error, cached per combo, robust verdict parsing.
package research

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeChatter 计数型 fake LLM 客户端。lastUser 供断言提示词确实带了因子语义。
type fakeChatter struct {
	calls    int32
	reply    string
	err      error
	lastUser string
}

func (f *fakeChatter) Chat(system, user string) (string, error) {
	atomic.AddInt32(&f.calls, 1)
	f.lastUser = user
	return f.reply, f.err
}

// fakeReviewer 计数型 fake 复核器（直接跑 VaGCheck 的接线腿，绕过真实 LLM）。
type fakeReviewer struct {
	calls  int
	pass   bool
	reason string
	err    error
}

func (f *fakeReviewer) Review(_ []string, _ map[string]int, _ map[string]float64) (bool, string, error) {
	f.calls++
	return f.pass, f.reason, f.err
}

// TestVaGCheckLLMDowngrade 开启时 VaGCheck 真消费 reviewer：否决 → Semantic=false、Reason="语义LLM"。
func TestVaGCheckLLMDowngrade(t *testing.T) {
	combo, dirs, w := vagDirsWeights([3]any{"Mom20", 1, 1.0})
	fr := &fakeReviewer{pass: false, reason: "动量与反转重复暴露"}
	v := VaGCheck(combo, dirs, w, VaGMeta{MaxFactors: 3, AllowLLM: true, Reviewer: fr})
	if fr.calls != 1 {
		t.Fatalf("开启 LLM 时 reviewer 应被调用一次，实际 %d", fr.calls)
	}
	if v.Semantic {
		t.Fatal("reviewer 否决后 Semantic 必须为 false")
	}
	if v.Reason != "语义LLM" {
		t.Fatalf("Reason 应为 语义LLM，实际 %q", v.Reason)
	}
	if v.LLMReason != "动量与反转重复暴露" {
		t.Fatalf("LLMReason 应回传 reviewer 理由，实际 %q", v.LLMReason)
	}
}

// TestVaGCheckLLMDisabledNotCalled AllowLLM=false 时一次都不调（默认路径逐字节不变、不碰网络）。
func TestVaGCheckLLMDisabledNotCalled(t *testing.T) {
	combo, dirs, w := vagDirsWeights([3]any{"Mom20", 1, 1.0})
	fr := &fakeReviewer{pass: false, reason: "x"}
	v := VaGCheck(combo, dirs, w, VaGMeta{MaxFactors: 3, AllowLLM: false, Reviewer: fr})
	if fr.calls != 0 {
		t.Fatalf("AllowLLM=false 时 reviewer 不得被调用，实际 %d", fr.calls)
	}
	if v.Reason != "" {
		t.Fatalf("关 LLM 时纯规则应通过，实际 Reason=%q", v.Reason)
	}
}

// TestVaGCheckLLMOnlyAfterRuleGates 规则闸门已否决（权重和 0.9）时不调 reviewer。
func TestVaGCheckLLMOnlyAfterRuleGates(t *testing.T) {
	combo, dirs, w := vagDirsWeights([3]any{"Mom20", 1, 0.9}) // 结构不通过
	fr := &fakeReviewer{pass: false}
	v := VaGCheck(combo, dirs, w, VaGMeta{MaxFactors: 3, AllowLLM: true, Reviewer: fr})
	if fr.calls != 0 {
		t.Fatalf("规则闸门已否决时不应调用 reviewer，实际 %d", fr.calls)
	}
	if v.Reason != "结构" {
		t.Fatalf("Reason 应为 结构，实际 %q", v.Reason)
	}
}

// TestVaGCheckLLMFailOpen reviewer 出错时 fail-open（视为通过，不误杀）。
func TestVaGCheckLLMFailOpen(t *testing.T) {
	combo, dirs, w := vagDirsWeights([3]any{"Mom20", 1, 1.0})
	fr := &fakeReviewer{pass: false, err: errors.New("upstream 500")}
	v := VaGCheck(combo, dirs, w, VaGMeta{MaxFactors: 3, AllowLLM: true, Reviewer: fr})
	if fr.calls != 1 {
		t.Fatalf("reviewer 应被调用一次，实际 %d", fr.calls)
	}
	if v.Reason != "" || !v.Semantic {
		t.Fatalf("reviewer 出错必须 fail-open（通过），实际 Reason=%q Semantic=%v", v.Reason, v.Semantic)
	}
}

// TestVaGCheckLLMPass reviewer 通过时全过。
func TestVaGCheckLLMPass(t *testing.T) {
	combo, dirs, w := vagDirsWeights([3]any{"Mom20", 1, 1.0})
	fr := &fakeReviewer{pass: true}
	v := VaGCheck(combo, dirs, w, VaGMeta{MaxFactors: 3, AllowLLM: true, Reviewer: fr})
	if v.Reason != "" || !v.Semantic {
		t.Fatalf("reviewer 通过时应全过，实际 Reason=%q", v.Reason)
	}
}

// TestLLMReviewerCache 同一组合本轮只问一次（LLM 非确定性 + 省预算）。
func TestLLMReviewerCache(t *testing.T) {
	fc := &fakeChatter{reply: "VERDICT: PASS"}
	r := NewLLMReviewer(fc)
	combo, dirs, w := vagDirsWeights([3]any{"Mom20", 1, 1.0})
	if ok, _, err := r.Review(combo, dirs, w); !ok || err != nil {
		t.Fatalf("首次复核应通过，得 ok=%v err=%v", ok, err)
	}
	// 第二次同一组合：命中缓存，不再调用 LLM。
	_, _, _ = r.Review(combo, dirs, w)
	if got := atomic.LoadInt32(&fc.calls); got != 1 {
		t.Fatalf("同一组合应只调一次 LLM，实际 %d", got)
	}
	// 提示词必须带因子语义（ID + 类别），否则模型无从判断。
	if !strings.Contains(fc.lastUser, "Mom20") || !strings.Contains(fc.lastUser, "类别=") {
		t.Fatalf("提示词缺少因子语义: %q", fc.lastUser)
	}
}

// TestLLMReviewerNilAlwaysPass nil chat 等价于不接外部依赖（恒通过）。
func TestLLMReviewerNilAlwaysPass(t *testing.T) {
	r := NewLLMReviewer(nil)
	combo, dirs, w := vagDirsWeights([3]any{"Mom20", 1, 1.0})
	if ok, _, err := r.Review(combo, dirs, w); !ok || err != nil {
		t.Fatalf("nil chat 应恒通过，得 ok=%v err=%v", ok, err)
	}
}

// TestLLMReviewerErrorReturnsFailOpen 上游错误时 Review 返回 err 供调用方 fail-open，且不缓存。
func TestLLMReviewerErrorReturnsFailOpen(t *testing.T) {
	fc := &fakeChatter{err: errors.New("timeout")}
	r := NewLLMReviewer(fc)
	combo, dirs, w := vagDirsWeights([3]any{"Mom20", 1, 1.0})
	ok, _, err := r.Review(combo, dirs, w)
	if ok != true || err == nil {
		t.Fatalf("错误应 fail-open 且回传 err，得 ok=%v err=%v", ok, err)
	}
	// 错误不缓存：第二次仍会重试（calls 增加）。
	_, _, _ = r.Review(combo, dirs, w)
	if got := atomic.LoadInt32(&fc.calls); got != 2 {
		t.Fatalf("错误不缓存，第二次应重试，实际 calls=%d", got)
	}
}

// TestParseVaGLLMVerdict 三种解析：PASS 通过 / FAIL 否决带理由 / 歧义 fail-open 通过。
func TestParseVaGLLMVerdict(t *testing.T) {
	cases := []struct {
		raw    string
		pass   bool
		reason string
	}{
		{"VERDICT: PASS", true, ""},
		{"  verdict: pass  ", true, ""},
		{"VERDICT: FAIL: 动量与流动性重复暴露", false, "动量与流动性重复暴露"},
		{"结论\nVERDICT: FAIL: 过拟合", false, "过拟合"},
		{"随便说说", true, ""},                 // 无关键字 → fail-open
		{"两个都像 PASS 和 FAIL 混着说", true, ""}, // 同时含 → fail-open（宁漏勿杀）
	}
	for _, c := range cases {
		pass, reason := parseVaGLLMVerdict(c.raw)
		if pass != c.pass {
			t.Fatalf("raw=%q 期望 pass=%v，实际 %v（reason=%q）", c.raw, c.pass, pass, reason)
		}
		if c.reason != "" && reason != c.reason {
			t.Fatalf("raw=%q 期望 reason=%q，实际 %q", c.raw, c.reason, reason)
		}
	}
}

// TestSanitizeVaGReason 理由压缩为单行、去 FAIL 前缀、截断超长。
func TestSanitizeVaGReason(t *testing.T) {
	if got := sanitizeVaGReason("FAIL: 重复暴露\n第二行"); got != "重复暴露" {
		t.Fatalf("应去前缀并取首行，得 %q", got)
	}
	long := strings.Repeat("过", 100)
	if got := sanitizeVaGReason(long); len([]rune(got)) > 49 {
		t.Fatalf("超长理由应截断到 ~48 字符，实际 %d", len([]rune(got)))
	}
	if got := sanitizeVaGReason("   "); got == "" {
		t.Fatal("空理由应给兜底文案，不能为空")
	}
}
