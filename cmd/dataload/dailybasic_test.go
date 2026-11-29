// dailybasic_test.go — §C（2026-11-29）dailybasic 子命令的 token 读取与行映射回归锁。
//
// 钉两件"跑起来才现形"的事：
//   - token 从 auth.json configs 读（system 优先；本批前 CLI 只收 --token，工单跑不通）；
//   - 带横线日期在写入边界归一一次为紧凑 YYYYMMDD（与 daily/index_daily 的 join 口径一致）。
package main

import (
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
