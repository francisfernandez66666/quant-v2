// signal_price_derive_test.go —— §SIGNAL-PRICE-DERIVE（2026-12-03）定向用例。
//
// 三条必须钉住的不变量：
//  1. 线价推导与载体 `local_executor.py` 同口径（止损/减仓按成本乘子、止盈/清剩余按
//     战法止盈点或峰值回撤、板宽三档）；
//  2. 缺成本/缺烘参/缺峰值/手动仓一律**弃权**，绝不返回 0 元当"线价"；
//  3. 委托行有价时推导不许覆盖它（否则云端下单时点的真值被线价盖掉）。
//
// English: unit tests for the baked-line signal price derivation and its fail-closed contract.
package server

import (
	"os"
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/store"
)

// newDeriveServer 建一个带 cacheDir 与实盘库的服务（realDB 走 researchDB 兜底位，同 qmt 族口径）。
func newDeriveServer(t *testing.T) (*Server, *store.DB, string) {
	t.Helper()
	s, _ := newAdminTestServer(t)
	dir := t.TempDir()
	s.SetCacheDir(dir)
	db, err := store.Open(filepath.Join(t.TempDir(), "live.db"))
	if err != nil {
		t.Fatalf("open live db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	s.researchDB = db
	return s, db, dir
}

// writeCarrierPlan 写一份账号级烘参快照（只含本批读取的 `params.tp_plan` 键）。
func writeCarrierPlan(t *testing.T, dir, uid, body string) string {
	t.Helper()
	acc := filepath.Join(dir, "accounts", uid)
	if err := os.MkdirAll(acc, 0o755); err != nil {
		t.Fatalf("mkdir accounts: %v", err)
	}
	path := filepath.Join(acc, "carrier_params_runtime.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write carrier params: %v", err)
	}
	return path
}

func almostEq(a, b float64) bool {
	d := a - b
	return d < 1e-9 && d > -1e-9
}

// TestSellLinePriceCostLines 止损/减仓线＝成本 × 比例，比例来自 Go 真源（不抄字面量）。
func TestSellLinePriceCostLines(t *testing.T) {
	s, _, _ := newDeriveServer(t)
	pos := &store.RealPosition{CostPrice: 10}
	if got, ok := s.sellLinePrice("u1", "600519.SH", store.SignalKindSellStop, pos, "20261203"); !ok || !almostEq(got, 10*config.CarrierStopLossRatio()) {
		t.Fatalf("止损线 = %v ok=%v，期望 %v", got, ok, 10*config.CarrierStopLossRatio())
	}
	if got, ok := s.sellLinePrice("u1", "600519.SH", store.SignalKindSellReduce, pos, "20261203"); !ok || !almostEq(got, 10*config.CarrierReduceRatio()) {
		t.Fatalf("减仓线 = %v ok=%v，期望 %v", got, ok, 10*config.CarrierReduceRatio())
	}
	// 缺成本 ⇒ 弃权（不许把 0 当线价）
	if _, ok := s.sellLinePrice("u1", "600519.SH", store.SignalKindSellStop, &store.RealPosition{}, "20261203"); ok {
		t.Fatal("缺成本时必须弃权")
	}
	if _, ok := s.sellLinePrice("u1", "600519.SH", store.SignalKindSellStop, nil, "20261203"); ok {
		t.Fatal("无持仓时必须弃权")
	}
}

// TestSellLinePriceTPWithPlan 止盈两腿的线价重建。
//
// §14.1（2026-12-10 取消固定止盈）：烘焙侧 `tp_pct` **恒为 null** ⇒ 生产环境只走
// 「峰值回撤」这一支；`tp_pct>0` 那支属历史兼容（旧烘参/回滚），这里保留一条用例
// 保证回滚时该分支仍能正确工作。§14.2 起回撤档三档统一 4/7，板宽只影响查哪把键。
// English: §14.1 makes tp_pct always null in baked plans; the >0 branch is rollback-only.
// §14.2 unifies the peak-retrace bands to 4/7 across board widths.
func TestSellLinePriceTPWithPlan(t *testing.T) {
	s, _, dir := newDeriveServer(t)
	const uid = "u_tp"
	writeCarrierPlan(t, dir, uid, `{"params":{"tp_plan":{"20261203":{
		"600519":{"strategy":"dragon","open_price":10,"peak":12,"tp_pct":15,"stage":0,"manual":false},
		"000001":{"strategy":"dragon","open_price":10,"peak":12,"tp_pct":null,"stage":0,"manual":false},
		"300750":{"strategy":"dragon","open_price":10,"peak":12,"tp_pct":null,"stage":0,"manual":false},
		"830799":{"strategy":"dragon","open_price":10,"peak":12,"tp_pct":null,"stage":0,"manual":false},
		"600000":{"strategy":"dragon","open_price":10,"peak":12,"tp_pct":15,"stage":0,"manual":true}
	}}}}`)
	pos := &store.RealPosition{CostPrice: 10}

	// 历史兼容（回滚路径）：有 tp_pct 时 open × (1 + 15/100) = 11.5
	if got, ok := s.sellLinePrice(uid, "600519.SH", store.SignalKindSellTP, pos, "20261203"); !ok || !almostEq(got, 11.5) {
		t.Fatalf("止盈(历史兼容 tp_pct) = %v ok=%v，期望 11.5", got, ok)
	}
	// 历史兼容：清剩余 peak − open × 5/100 = 11.5
	if got, ok := s.sellLinePrice(uid, "600519.SH", store.SignalKindSellTPClear, pos, "20261203"); !ok || !almostEq(got, 11.5) {
		t.Fatalf("清剩余(历史兼容 tp_pct) = %v ok=%v，期望 11.5", got, ok)
	}
	// §14.1/§14.2 生产形态（tp_pct=null）：主板半仓 4% ⇒ peak × 0.96 = 11.52
	if got, ok := s.sellLinePrice(uid, "000001.SZ", store.SignalKindSellTP, pos, "20261203"); !ok || !almostEq(got, 11.52) {
		t.Fatalf("止盈(主板) = %v ok=%v，期望 11.52", got, ok)
	}
	// §14.1/§14.2 生产形态：主板清剩余 7% ⇒ peak × 0.93 = 11.16
	if got, ok := s.sellLinePrice(uid, "000001.SZ", store.SignalKindSellTPClear, pos, "20261203"); !ok || !almostEq(got, 11.16) {
		t.Fatalf("清剩余(主板) = %v ok=%v，期望 11.16", got, ok)
	}
	// 双创（30 开头）：§14.2 起与主板同值，半仓 4% ⇒ 11.52
	if got, ok := s.sellLinePrice(uid, "300750.SZ", store.SignalKindSellTP, pos, "20261203"); !ok || !almostEq(got, 11.52) {
		t.Fatalf("止盈(双创) = %v ok=%v，期望 11.52", got, ok)
	}
	// 双创：清剩余 7% ⇒ 11.16
	if got, ok := s.sellLinePrice(uid, "300750.SZ", store.SignalKindSellTPClear, pos, "20261203"); !ok || !almostEq(got, 11.16) {
		t.Fatalf("清剩余(双创) = %v ok=%v，期望 11.16", got, ok)
	}
	// 北交所（8 开头）：§14.2 起同值 4/7 ⇒ 11.52 / 11.16
	if got, ok := s.sellLinePrice(uid, "830799.BJ", store.SignalKindSellTP, pos, "20261203"); !ok || !almostEq(got, 11.52) {
		t.Fatalf("止盈(北交所) = %v ok=%v，期望 11.52", got, ok)
	}
	if got, ok := s.sellLinePrice(uid, "830799.BJ", store.SignalKindSellTPClear, pos, "20261203"); !ok || !almostEq(got, 11.16) {
		t.Fatalf("清剩余(北交所) = %v ok=%v，期望 11.16", got, ok)
	}
	// 手动仓：阶梯整条不参与 ⇒ 弃权
	if _, ok := s.sellLinePrice(uid, "600000.SH", store.SignalKindSellTP, pos, "20261203"); ok {
		t.Fatal("手动仓必须弃权（tp_manual 一票否决）")
	}
}

// TestSellLinePriceAbstains 缺烘参 / 跨日 / 峰值缺失 / 清剩余推成非正价，一律弃权。
func TestSellLinePriceAbstains(t *testing.T) {
	s, _, dir := newDeriveServer(t)
	const uid = "u_abs"
	writeCarrierPlan(t, dir, uid, `{"params":{"tp_plan":{"20261203":{
		"600519":{"strategy":"dragon","open_price":10,"peak":0,"tp_pct":15,"stage":0,"manual":false},
		"000001":{"strategy":"dragon","open_price":10,"peak":1,"tp_pct":50,"stage":0,"manual":false}
	}}}}`)
	pos := &store.RealPosition{CostPrice: 10}
	if _, ok := s.sellLinePrice(uid, "600519.SH", store.SignalKindSellTP, pos, "20261203"); ok {
		t.Fatal("峰值缺失必须弃权")
	}
	// 有 tp_pct 时清剩余不依赖峰值；这里把 peak 设成 1、tp_pct=50、open=10 ⇒ 1−0.5=0.5>0，
	// 但再小一点就会 ≤0：用 open=10、peak=0.1 构造非正价。
	writeCarrierPlan(t, dir, uid, `{"params":{"tp_plan":{"20261203":{
		"600519":{"strategy":"dragon","open_price":10,"peak":0.1,"tp_pct":50,"stage":0,"manual":false}
	}}}}`)
	s.carrierPlanCacheReset()
	if _, ok := s.sellLinePrice(uid, "600519.SH", store.SignalKindSellTPClear, pos, "20261203"); ok {
		t.Fatal("线价推成非正数必须弃权")
	}
	// 跨日：计划只在 20261203，成交在 20261204 ⇒ 弃权
	if _, ok := s.sellLinePrice(uid, "600519.SH", store.SignalKindSellTP, pos, "20261204"); ok {
		t.Fatal("跨日必须弃权")
	}
	// 完全没有烘参文件的账号 ⇒ 弃权
	if _, ok := s.sellLinePrice("u_none", "600519.SH", store.SignalKindSellTP, pos, "20261203"); ok {
		t.Fatal("无烘参必须弃权")
	}
}

// TestCarrierTPPlanCacheReloads 文件变了才重读；半截文件不缓存。
func TestCarrierTPPlanCacheReloads(t *testing.T) {
	s, _, dir := newDeriveServer(t)
	const uid = "u_cache"
	path := writeCarrierPlan(t, dir, uid, `{"params":{"tp_plan":{"20261203":{"600519":{"peak":12}}}}}`)
	if e, ok := s.carrierTPPlanEntryOf(uid, "600519.SH", "20261203"); !ok || !almostEq(e.Peak, 12) {
		t.Fatalf("首次读取 peak=%v ok=%v", e.Peak, ok)
	}
	// 同内容重写（size 变化 ⇒ 必须重载）
	writeCarrierPlan(t, dir, uid, `{"params":{"tp_plan":{"20261203":{"600519":{"peak":13.5}}}}}`)
	if e, ok := s.carrierTPPlanEntryOf(uid, "600519.SH", "20261203"); !ok || !almostEq(e.Peak, 13.5) {
		t.Fatalf("文件变更后未重载 peak=%v ok=%v", e.Peak, ok)
	}
	// 半截文件：不缓存、不返回部分结果
	if err := os.WriteFile(path, []byte(`{"params":{"tp_plan":`), 0o644); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if plan := s.carrierTPPlanFor(uid); plan != nil {
		t.Fatalf("半截文件必须弃权，得到 %d 天", len(plan))
	}
	// 修好后能恢复
	writeCarrierPlan(t, dir, uid, `{"params":{"tp_plan":{"20261203":{"600519":{"peak":14}}}}}`)
	if e, ok := s.carrierTPPlanEntryOf(uid, "600519.SH", "20261203"); !ok || !almostEq(e.Peak, 14) {
		t.Fatalf("恢复后 peak=%v ok=%v", e.Peak, ok)
	}
}

// TestFillSignalAttributionFailClosed 三件输入全缺 ⇒ 0 + missing（绝不编价）。
func TestFillSignalAttributionFailClosed(t *testing.T) {
	s, db, _ := newDeriveServer(t)
	price, source, label, kind := s.fillSignalAttribution(db, "u_x", "O1", "600519.SH",
		"buy:600519:fac_160:20261203", "2026-12-03 10:00:00")
	if price != 0 || source != store.SignalPriceMissing {
		t.Fatalf("price=%v source=%q，期望 0/missing", price, source)
	}
	if kind != store.SignalKindBuyStrategy {
		t.Fatalf("kind=%q，期望 buy_strategy", kind)
	}
	if label != "fac_160·买入" {
		t.Fatalf("label=%q，期望 fac_160·买入", label)
	}
}

// TestFillSignalAttributionPrefersOrderRow 委托行有价 ⇒ 推导不许覆盖（真值优先）。
func TestFillSignalAttributionPrefersOrderRow(t *testing.T) {
	s, db, _ := newDeriveServer(t)
	if _, err := db.UpsertRealOrder(store.RealOrder{
		OrderID: "O2", SignalID: "buy:600519:dragon:20261203", Code: "600519.SH", Side: "买入",
		Status: "已报", Price: 10.5, Qty: 100, CreatedAt: "2026-12-03 10:00:00", UserID: "u_o",
		SignalPrice: 10.2, SignalPriceSource: store.SignalPriceSignal,
	}); err != nil {
		t.Fatalf("seed order: %v", err)
	}
	price, source, label, kind := s.fillSignalAttribution(db, "u_o", "O2", "600519.SH",
		"buy:600519:dragon:20261203", "2026-12-03 10:00:01")
	if !almostEq(price, 10.2) || source != store.SignalPriceSignal {
		t.Fatalf("price=%v source=%q，期望 10.2/signal（委托行优先）", price, source)
	}
	// 委托行没标签时仍要补（不是"有价就不补标签"）
	if label != "龙头·买入" {
		t.Fatalf("label=%q，期望 龙头·买入", label)
	}
	if kind != store.SignalKindBuyStrategy {
		t.Fatalf("kind=%q", kind)
	}
}

// TestFillSignalAttributionSellLine 卖出成交按当日烘焙线推价（source=line）。
func TestFillSignalAttributionSellLine(t *testing.T) {
	s, db, dir := newDeriveServer(t)
	const uid = "u_sell"
	if _, err := db.UpsertRealPositions([]store.RealPosition{{
		TsCode: "600519.SH", Name: "贵州茅台", Qty: 100, CostPrice: 10, Amount: 1000,
		Strategy: "dragon", SignalID: "buy:600519:dragon:20261201", UserID: uid,
		UpdatedAt: "2026-12-03 09:30:00",
	}}); err != nil {
		t.Fatalf("seed position: %v", err)
	}
	// §14.1：真实烘参 tp_pct 恒为 null ⇒ 止盈线走峰值回撤 4% = 12 × 0.96 = 11.52。
	writeCarrierPlan(t, dir, uid, `{"params":{"tp_plan":{"20261203":{
		"600519":{"strategy":"dragon","open_price":10,"peak":12,"tp_pct":null,"stage":0,"manual":false}
	}}}}`)
	price, source, label, kind := s.fillSignalAttribution(db, uid, "", "600519.SH",
		"sell:600519.SH:止盈:20261203", "2026-12-03 13:00:00")
	if !almostEq(price, 11.52) || source != store.SignalPriceLine {
		t.Fatalf("price=%v source=%q，期望 11.52/line", price, source)
	}
	if kind != store.SignalKindSellTP {
		t.Fatalf("kind=%q，期望 sell_tp", kind)
	}
	if label != "龙头·止盈" {
		t.Fatalf("label=%q，期望 龙头·止盈", label)
	}
}

// TestFillSignalAttributionBuyUsesSignalRecord 买入腿取当日 signal_records 的触发价。
func TestFillSignalAttributionBuyUsesSignalRecord(t *testing.T) {
	s, db, dir := newDeriveServer(t)
	const uid = "u_buy"
	acc := filepath.Join(dir, "accounts", uid)
	if err := os.MkdirAll(acc, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(acc, "signal_records.json"), []byte(
		`{"trading_day":"2026-12-03","records":[{"signals":[{"code":"600519.SH","price":9.87}]}]}`), 0o644); err != nil {
		t.Fatalf("write signals: %v", err)
	}
	price, source, _, kind := s.fillSignalAttribution(db, uid, "", "600519.SH",
		"buy:600519:dragon:20261203", "2026-12-03 10:00:00")
	if !almostEq(price, 9.87) || source != store.SignalPriceSignal {
		t.Fatalf("price=%v source=%q，期望 9.87/signal", price, source)
	}
	if kind != store.SignalKindBuyStrategy {
		t.Fatalf("kind=%q", kind)
	}
}
