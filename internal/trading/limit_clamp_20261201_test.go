package trading

// limit_clamp_20261201_test.go — §DRAGON-UPSTOP-FIX 限价钳制锁。
// 当日行优先；ST 无当日行按板块前缀兜底（2026-07-06 起主板 ST 10% → 9.9、双创 ST 20% → 19.9），
// 仅在连参考价/板宽都没有时 fail-closed(limit_price_unavailable)；market 单不钳制。

import (
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/store"
)

// TestClampToLimitPriceSTAndRowAuthority 对应当日权威行/ST 前缀兜底/双创 ST/无参考价/市价单五条。
func TestClampToLimitPriceSTAndRowAuthority(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "clamp.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()
	ctrl := &Controller{store: db, userID: "u_clamp"}
	day := cntime.Now().Format("20060102")
	// ① ST 无当日行（仅昨日历史行也不能用）⇒ 与普通主板同用 9.9% 前缀兜底（11 → 10.99）
	if _, err := db.InsertRows("stk_limit", store.TableColumns("stk_limit"), []map[string]any{
		{"ts_code": "600001.SH", "trade_date": "20200101", "up_limit": 10.5, "down_limit": 9.5},
	}); err != nil {
		t.Fatalf("insert stk_limit: %v", err)
	}
	stReq := &OrderRequest{Code: "600001.SH", Name: "*ST某", PriceType: "limit", Price: 11, PrevClose: 10, CurrentPrice: 10}
	price, note, ok := ctrl.clampToLimitPrice(stReq)
	if !ok || price != 10.99 || !strings.Contains(note, "limit_price_clamped_up") {
		t.Fatalf("ST 无当日行应按 9.9%% 前缀钳制: price=%v note=%q ok=%v", price, note, ok)
	}
	// ② 插入当日行 ⇒ 按行内价钳制并落 note
	if _, err := db.InsertRows("stk_limit", store.TableColumns("stk_limit"), []map[string]any{
		{"ts_code": "600001.SH", "trade_date": day, "up_limit": 10.5, "down_limit": 9.5},
	}); err != nil {
		t.Fatalf("insert today row: %v", err)
	}
	price, note, ok = ctrl.clampToLimitPrice(stReq)
	if !ok || price != 10.5 || !strings.Contains(note, "limit_price_clamped_up") {
		t.Fatalf("当日行钳制不符: price=%v note=%q ok=%v", price, note, ok)
	}
	// ②b 创业板 ST 无当日行 ⇒ 按 19.9% 前缀兜底（12.5 → 11.99）
	gemReq := &OrderRequest{Code: "300001.SZ", Name: "*ST创业", PriceType: "limit", Price: 12.5, PrevClose: 10, CurrentPrice: 10}
	price, note, ok = ctrl.clampToLimitPrice(gemReq)
	if !ok || price != 11.99 || !strings.Contains(note, "limit_price_clamped_up") {
		t.Fatalf("创业板 ST 前缀兜底钳制不符: price=%v note=%q ok=%v", price, note, ok)
	}
	// ③ 非 ST 无行 ⇒ 前缀兜底（主板 9.9% → 10.99）
	mainReq := &OrderRequest{Code: "600000.SH", Name: "浦发", PriceType: "limit", Price: 11, PrevClose: 10, CurrentPrice: 10}
	price, note, ok = ctrl.clampToLimitPrice(mainReq)
	if !ok || price != 10.99 || !strings.Contains(note, "limit_price_clamped_up") {
		t.Fatalf("非 ST 前缀兜底钳制不符: price=%v note=%q ok=%v", price, note, ok)
	}
	// ③b 无参考价（PrevClose/CurrentPrice 都缺）⇒ 唯一 fail-closed 路径
	noRef := &OrderRequest{Code: "600000.SH", Name: "浦发", PriceType: "limit", Price: 11}
	if _, note, ok := ctrl.clampToLimitPrice(noRef); ok || note != "limit_price_unavailable" {
		t.Fatalf("无参考价应 fail-closed, ok=%v note=%q", ok, note)
	}
	// ④ market 单不钳制
	mktReq := &OrderRequest{Code: "600000.SH", Name: "浦发", PriceType: "market", Price: 99}
	if p, n, ok := ctrl.clampToLimitPrice(mktReq); !ok || p != 99 || n != "" {
		t.Fatalf("市价单不应钳制: p=%v n=%q ok=%v", p, n, ok)
	}
}
