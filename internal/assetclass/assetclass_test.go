package assetclass

import (
	"sync"
	"testing"
)

// TestIsGoldETFShapes 验证 20 只裸码与两种后缀写法，以及负面集不误伤个股。
func TestIsGoldETFShapes(t *testing.T) {
	for _, code := range AllBuiltinCodes() {
		if !IsGoldETF(code) {
			t.Errorf("裸码 %s 应识别为黄金ETF", code)
		}
		if !IsGoldETF(code+".SH") && !IsGoldETF(code+".SZ") {
			t.Errorf("带后缀 %s 应识别为黄金ETF", code)
		}
	}
	// 两种前缀写法各取一只代表。
	if !IsGoldETF("518880.SH") || !IsGoldETF("SH518880") {
		t.Fatal("518880 的 .SH / SH 前缀写法均须识别")
	}
	// 负面集：个股、其他基金、可转债、指数、外盘代码、非法长度。
	for _, code := range []string{"600519", "000001", "300750", "510300", "110043", "399001", "AU0", "12345"} {
		if IsGoldETF(code) {
			t.Errorf("非黄金ETF代码 %s 被误判", code)
		}
	}
}

// TestBuiltinGoldETFSet 验证内置清单 14 实物 + 6 黄金股，市场与类型均正确。
func TestBuiltinGoldETFSet(t *testing.T) {
	if len(builtinGoldETF) != 20 {
		t.Fatalf("内置黄金ETF应为20只，实到%d", len(builtinGoldETF))
	}
	physical, equity := 0, 0
	for code, mkt := range builtinGoldETF {
		want := "SH"
		if len(code) == 6 && code[0] == '1' {
			want = "SZ"
		}
		if mkt != want {
			t.Errorf("%s 市场应为 %s，实到 %s", code, want, mkt)
		}
		switch GoldETFKind(code) {
		case GoldETFKindPhysical:
			physical++
		case GoldETFKindEquity:
			equity++
		default:
			t.Errorf("%s 缺类型分类", code)
		}
	}
	if physical != 14 || equity != 6 {
		t.Fatalf("类型分布应为14实物+6黄金股，实到%d+%d", physical, equity)
	}
}

// TestIsGoldETFByNameSegmentGuard 验证名称兜底只在 ETF 段生效，个股永不误伤。
func TestIsGoldETFByNameSegmentGuard(t *testing.T) {
	if !IsGoldETF("518999", "黄金ETF测试") {
		t.Fatal("ETF段内名称含黄金应识别")
	}
	if IsGoldETF("600547", "山东黄金") {
		t.Fatal("个股名称含黄金不得识别")
	}
	if IsGoldETF("510300", "沪深300ETF") {
		t.Fatal("非黄金ETF不得识别")
	}
	if IsGoldETF("159999", "黄金") == false {
		t.Fatal("深市ETF段名称命中应识别")
	}
}

// TestRegisterExtraOnlyAdds 验证配置扩展只增不减、非法项忽略。
func TestRegisterExtraOnlyAdds(t *testing.T) {
	before := len(builtinGoldETF)
	RegisterExtraGoldETF(map[string]string{
		"518999":   "SH", // 合法扩展
		"159998":   "sz", // 小写市场合法
		"600000":   "SH", // 个股段，仍可被显式扩展（配置是 owner 主动行为）
		"12345":    "SH", // 位数不足，忽略
		"518997":   "BJ", // 非法市场，忽略
		"ABCDEFGH": "SH", // 非数字，忽略
	})
	if !IsGoldETF("518999") || GoldETFMarket("518999") != "SH" {
		t.Fatal("扩展代码 518999 未生效")
	}
	if GoldETFMarket("159998") != "SZ" {
		t.Fatal("小写市场未归一为 SZ")
	}
	if GoldETFMarket("12345") != "" || GoldETFMarket("518997") != "" {
		t.Fatal("非法项不应进入扩展表")
	}
	if len(builtinGoldETF) != before {
		t.Fatal("配置扩展不得改变内置清单")
	}
	if !IsGoldETF("518880") {
		t.Fatal("配置扩展不得删除内置条目")
	}
	// 清理扩展，避免影响后续用例（atomic 快照只能整表替换，不直接 delete）。
	SetExtraGoldETF(nil)
}

// TestExtraGoldETFReplaceAndConcurrentRead 验证整表替换（删码生效）、ETF 段守卫与并发读写安全。
func TestExtraGoldETFReplaceAndConcurrentRead(t *testing.T) {
	SetExtraGoldETF(map[string]string{"518991": "SH", "159991": "SZ"})
	if GoldETFMarket("518991") != "SH" || GoldETFMarket("159991") != "SZ" {
		t.Fatal("合法 ETF 扩展码未生效")
	}
	// 个股段与非法市场必须被拒；上一轮未再出现的码应被整表替换删除。
	SetExtraGoldETF(map[string]string{"600000": "SH", "518992": "BJ", "518993": "SH"})
	if GoldETFMarket("518991") != "" {
		t.Fatal("整表替换后旧码仍存在，删码未生效")
	}
	if GoldETFMarket("600000") != "" || GoldETFMarket("518992") != "" {
		t.Fatal("个股段或非法市场不应进入扩展表")
	}
	if GoldETFMarket("518993") != "SH" {
		t.Fatal("新扩展码未生效")
	}
	// 并发 Set/读（-race 下验证无 map 竞态）。
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				SetExtraGoldETF(map[string]string{"518993": "SH"})
				_ = IsGoldETF("518993")
				_ = GoldETFMarket("600000")
			}
		}(i)
	}
	wg.Wait()
	SetExtraGoldETF(nil)
}

// TestNormalizeBareCode 验证多种输入形态归一到裸码。
func TestNormalizeBareCode(t *testing.T) {
	cases := map[string]string{
		"518880": "518880", "518880.SH": "518880", "SH518880": "518880",
		"sh518880": "518880", "159562.SZ": "159562", " sz159562 ": "159562",
	}
	for in, want := range cases {
		if got := NormalizeBareCode(in); got != want {
			t.Errorf("NormalizeBareCode(%q)=%q want %q", in, got, want)
		}
	}
}
