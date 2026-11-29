// dailybasic_test.go — §C（2026-11-29）dailybasic 子命令的 token 读取与行映射回归锁。
//
// 钉两件"跑起来才现形"的事：
//   - token 从 auth.json configs 读（system 优先；本批前 CLI 只收 --token，工单跑不通）；
//   - 带横线日期在写入边界归一一次为紧凑 YYYYMMDD（与 daily/index_daily 的 join 口径一致）。
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/data"
)

func TestDailyBasicTokenFromAuth(t *testing.T) {
	p := filepath.Join(t.TempDir(), "auth.json")
	body := `{"users":[],"configs":[{"key":"initialized","value":"true","user_id":"system"},` +
		`{"key":"tushare_token","value":"tok_system","user_id":"system"},` +
		`{"key":"theme","value":"dark","user_id":"u1"}]}`
	if err := os.WriteFile(p, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	tok, err := tushareTokenFromAuth(p)
	if err != nil || tok != "tok_system" {
		t.Fatalf("应从 system 读到 tok_system，got %q err=%v", tok, err)
	}
	// 缺 token 必须报错，不许静默空跑。
	empty := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(empty, []byte(`{"configs":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := tushareTokenFromAuth(empty); err == nil {
		t.Fatal("configs 里没有 tushare_token 必须报错退出")
	}
	// 多个不同用户的 token 拒绝猜测。
	dup := filepath.Join(t.TempDir(), "dup.json")
	if err := os.WriteFile(dup, []byte(`{"configs":[{"key":"tushare_token","value":"a","user_id":"u1"},{"key":"tushare_token","value":"b","user_id":"u2"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := tushareTokenFromAuth(dup); err == nil {
		t.Fatal("多个不同 token 必须报错，不许猜")
	}
}

// TestDailyBasicRateLimitDetection §C.9 回归锁：本账号 daily_basic 是 1 次/分钟，
// 40203 必须识别为限流并退避重试，不能当"上游无数据"跳过。
func TestDailyBasicRateLimitDetection(t *testing.T) {
	if !isTushareRateLimited(fmt.Errorf("tushare daily_basic 业务失败 code=40203 msg=频率超限(1次/分钟)")) {
		t.Fatal("40203 必须判为限流")
	}
	if isTushareRateLimited(fmt.Errorf("tushare daily_basic 业务失败 code=40203")) == false {
		t.Fatal("仅带 code=40203 也要判为限流")
	}
	if isTushareRateLimited(fmt.Errorf("network timeout")) || isTushareRateLimited(nil) {
		t.Fatal("非限流错误不得混入退避分支")
	}
}

// TestDailyBasicNoResumeIgnoresFilledTail §C.8 回归锁：单日验腿把断点末日顶到最新日后，
// 常规断点会把更早的全部历史跳过（复读仍报 OK 的静默失效），--no-resume 必须无视断点。
func TestDailyBasicNoResumeIgnoresFilledTail(t *testing.T) {
	dates := []string{"20200102", "20200103", "20261126", "20261127"}
	if pending, skipped := dailyBasicPendingDays(dates, "20261127", false); len(pending) != 0 || skipped != 4 {
		t.Fatalf("断点顶到末日时常规口径应全跳过，got pending=%v skipped=%d", pending, skipped)
	}
	pending, skipped := dailyBasicPendingDays(dates, "20261127", true)
	if len(pending) != 4 || skipped != 0 {
		t.Fatalf("--no-resume 必须从 start 全量补历史，got pending=%v skipped=%d", pending, skipped)
	}
	for i, day := range pending {
		if day != dates[i] {
			t.Fatalf("待补清单顺序被改：第 %d 天 got %s want %s", i, day, dates[i])
		}
	}
	if pending, skipped := dailyBasicPendingDays(dates, "", false); len(pending) != 4 || skipped != 0 {
		t.Fatalf("空断点应全量补，got pending=%v skipped=%d", pending, skipped)
	}
}

func TestDailyBasicRowMappingCompactDay(t *testing.T) {
	src := []data.TushareRow{
		{"ts_code": "000001.SZ", "trade_date": "2026-11-26", "float_share": 1234.0, "pe_ttm": 12.0, "unknown_col": "ignore"},
		{"ts_code": "", "trade_date": "20261126", "float_share": 1.0}, // 主键缺失：跳过
	}
	rows := dailyBasicColsToRows(src)
	if len(rows) != 1 {
		t.Fatalf("应只保留 1 条有效行，got %d", len(rows))
	}
	if rows[0]["trade_date"] != "20261126" {
		t.Fatalf("日期未在写入边界归一为 20261126，got %v", rows[0]["trade_date"])
	}
	if rows[0]["float_share"] != 1234.0 || rows[0]["pe_ttm"] != 12.0 {
		t.Fatalf("白名单列未映射：%v", rows[0])
	}
	if _, ok := rows[0]["unknown_col"]; ok {
		t.Fatal("非白名单列不得进写口")
	}
}
