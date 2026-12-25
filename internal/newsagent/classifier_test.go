package newsagent

import (
	"errors"
	"strings"
	"testing"
)

// TestClassifyFailSummaryBoundsAndRedaction 校验摘要长度有界且不泄露原文 sentinel。
func TestClassifyFailSummaryBoundsAndRedaction(t *testing.T) {
	prompt := "SECRET_TITLE_SENTINEL_12345\n正文sentinel" + strings.Repeat("长内容", 300)
	err := errors.New("line1\nline2 " + strings.Repeat("e", 300))
	got := classifyFailSummary(7, prompt, err)
	if n := len([]rune(got)); n > 240 {
		t.Fatalf("摘要超过240 rune: %d", n)
	}
	if strings.Contains(got, "SECRET_TITLE_SENTINEL") || strings.Contains(got, "正文sentinel") {
		t.Fatalf("摘要泄露原文: %s", got)
	}
	if strings.Contains(got, "\n") || strings.Contains(got, "\r") {
		t.Fatalf("摘要仍含换行: %q", got)
	}
	if !strings.Contains(got, "batch=7") || !strings.Contains(got, "sha256=") || !strings.Contains(got, "err=") {
		t.Fatalf("摘要缺字段: %s", got)
	}
}

// TestClassifyFailSummaryHashStable 校验同 prompt 哈希稳定、不同 prompt 哈希不同。
func TestClassifyFailSummaryHashStable(t *testing.T) {
	a := classifyFailSummary(1, "hello", errors.New("x"))
	b := classifyFailSummary(1, "hello", errors.New("x"))
	c := classifyFailSummary(1, "hello2", errors.New("x"))
	if a != b {
		t.Fatalf("相同输入摘要应稳定: %q vs %q", a, b)
	}
	if a == c {
		t.Fatalf("不同 prompt 摘要不应相同: %q", a)
	}
	if !strings.Contains(a, "sha256=") {
		t.Fatalf("缺哈希: %s", a)
	}
}

// TestClassifyFailSummaryNilErrorAndEmptyPrompt 校验空 prompt/nil error 不 panic 且 err=none。
func TestClassifyFailSummaryNilErrorAndEmptyPrompt(t *testing.T) {
	got := classifyFailSummary(0, "", nil)
	if !strings.Contains(got, "bytes=0") || !strings.Contains(got, "err=none") {
		t.Fatalf("空输入摘要异常: %s", got)
	}
}
