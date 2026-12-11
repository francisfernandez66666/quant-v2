// 本文件：股票咨询上下文与数字审计相关单元测试——buildConsultContext 从消息解析股票构建实时上下文、
// consultNoStockPrompt 提示词约束，以及 auditNumbers 对模型编造数字的剔除与可信数字的保留。
// English: This file: unit tests for stock consult context and number auditing — buildConsultContext parses stocks from a message to build a realtime context, consultNoStockPrompt constrains the prompt, and auditNumbers removes numbers fabricated by the model while keeping trusted ones.
package engine

import (
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/newsagent"
)

// TestBuildConsultContextNoStock 消息中没有股票名称/代码时应返回空串（调用方提示指明股票）。
// English: TestBuildConsultContextNoStock: should return an empty string when the message has no stock name/code (the caller prompts to specify a stock).
func TestBuildConsultContextNoStock(t *testing.T) {
	e := &Engine{}
	if ctx := e.buildConsultContext("今天大盘怎么样"); ctx != "" {
		t.Fatalf("无股票消息应返回空串, got: %s", ctx)
	}
}

// TestBuildConsultContextHasPureCode 消息含 6 位代码时应构建上下文（含代码与数据头）。
// 不校验网络字段是否成功，仅确保框架与股票条目生成。
// English: TestBuildConsultContextHasPureCode: should build a context when the message contains a 6-digit code (including the code and data header). Does not verify whether network fields succeed, only ensures the framework and stock entry are generated.
func TestBuildConsultContextHasPureCode(t *testing.T) {
	e := &Engine{
		marketAPI: nil,
		newsAgent: newsagent.New(nil, nil, nil, ""),
	}
	ctx := e.buildConsultContext("帮我分析 600580 今天怎么样")
	if ctx == "" {
		t.Fatal("含 6 位代码的消息应生成上下文")
	}
	if !strings.Contains(ctx, "600580") {
		t.Fatalf("上下文应包含股票代码 600580, got: %s", ctx)
	}
	if !strings.Contains(ctx, "实时抓取") {
		t.Fatal("上下文应包含本次实时抓取头（§生产 20260916 语义强化）")
	}
	if !strings.Contains(ctx, "严禁编造") {
		t.Fatal("上下文应包含禁止编造数字的约束")
	}
}

// TestConsultNoStockPrompt 提示词应引导用户指明股票并禁止编造数字。
// English: TestConsultNoStockPrompt: the prompt should guide the user to specify a stock and forbid fabricating numbers.
func TestConsultNoStockPrompt(t *testing.T) {
	if !strings.Contains(consultNoStockPrompt, "600580") {
		t.Fatal("提示词应示例股票格式")
	}
	if !strings.Contains(consultNoStockPrompt, "没有任何该股的实时行情数据") {
		t.Fatal("提示词应说明当前无个股数据")
	}
	if !strings.Contains(consultNoStockPrompt, "严禁编造") {
		t.Fatal("提示词应禁止编造具体数字")
	}
}

// TestAuditNumbersFabricated 模型编造的金额/成交量应被替换为数据缺失标注。
// English: TestAuditNumbersFabricated: amounts/volumes fabricated by the model should be replaced with a missing-data marker.
func TestAuditNumbersFabricated(t *testing.T) {
	trusted := collectTrustedNumbers(
		"现价 36.86元 涨跌幅-3.50% 主力净流入 -22200.00万元 成交量 45580000股 成交额 601000000元",
		"用户描述：全天振幅12个点",
	)
	reply := "主力净流入仅0.52万元，成交额61.9亿元，撤单达2.3万笔，明日量能应大于1.2亿股。现价36.86元。"
	got := auditNumbers(reply, trusted)
	for _, want := range []string{"[数据缺失]", "现价36.86元"} {
		if !strings.Contains(got, want) {
			t.Errorf("期望含 %q, got: %s", want, got)
		}
	}
	for _, banned := range []string{"0.52万元", "61.9亿元", "2.3万笔", "1.2亿股"} {
		if strings.Contains(got, banned) {
			t.Errorf("编造数字应被替换, 仍出现 %q: %s", banned, got)
		}
	}
}

// TestAuditNumbersKeepsGrounded 有出处的数字（注入数据/用户描述）应原样保留。
// English: TestAuditNumbersKeepsGrounded: numbers with a source (injected data/user description) should be preserved as-is.
func TestAuditNumbersKeepsGrounded(t *testing.T) {
	trusted := collectTrustedNumbers(
		"主力净流入 -22200.00万元 成交量 45580000股",
		"用户描述：振幅12个点",
	)
	reply := "主力净流入-22200万元，振幅12个点，换手率1.2%"
	got := auditNumbers(reply, trusted)
	if !strings.Contains(got, "-22200万元") {
		t.Errorf("有出处的净流入应保留, got: %s", got)
	}
	if !strings.Contains(got, "振幅12个点") {
		t.Errorf("用户描述的数字应保留, got: %s", got)
	}
	if strings.Contains(got, "1.2%") {
		t.Errorf("无出处的百分比应被替换, got: %s", got)
	}
}

// TestAuditNumbersFiltersPercentTime 编造的百分比/倍数应被替换，时间/日期/股票代码不应被替换。
// English: TestAuditNumbersFiltersPercentTime: fabricated percentages/multiples should be replaced; times/dates/stock codes should not be replaced.
func TestAuditNumbersFiltersPercentTime(t *testing.T) {
	// 可信来源只有现价36.86元与振幅12%
	// English: The only trusted sources are the current price 36.86 yuan and amplitude 12%.
	trusted := collectTrustedNumbers("现价 36.86元 振幅12.00%")
	reply := "涨跌幅-3.5%，板块60%个股同向，量比放大3倍，14:30拉升，代码600580，振幅12%"
	got := auditNumbers(reply, trusted)
	if strings.Contains(got, "60%") {
		t.Errorf("编造的百分比应被替换, got: %s", got)
	}
	if strings.Contains(got, "3倍") {
		t.Errorf("编造的倍数应被替换, got: %s", got)
	}
	if !strings.Contains(got, "14:30") || !strings.Contains(got, "600580") {
		t.Errorf("时间/代码不应被替换, got: %s", got)
	}
	if !strings.Contains(got, "振幅12%") {
		t.Errorf("有出处的百分比应保留, got: %s", got)
	}

	// §KLINE-ASOF（2026-12-12）：日K截止日是数据块新增的日期口径，模型引用它必须原样保留、
	// 不得被 auditNumbers 当成"无出处数字"抹成 [数据缺失]（否则"截止 2026-12-10"整段消失）。
	dated := collectTrustedNumbers("日K(截止 2026-12-10): 振幅10.77% 收22.09元")
	kept := auditNumbers("日K数据截止 2026-12-10，收22.09元。", dated)
	if !strings.Contains(kept, "2026-12-10") {
		t.Errorf("日K截止日期应原样保留（有出处），got: %s", kept)
	}
}

// TestBuildStockBlockCacheHit §生产 20260916：数据上下文改默认注入后，同代码 60s 内
// 必须命中缓存（收敛外部行情调用），不得重复直调行情源。
func TestBuildStockBlockCacheHit(t *testing.T) {
	e := &Engine{}
	e.consultBlockCache = map[string]consultBlockEntry{
		"600580": {text: "SENTINEL", at: time.Now()},
	}
	if got := e.buildStockBlock("600580", "卧龙电驱"); got != "SENTINEL" {
		t.Fatalf("60s 内应命中缓存, got %q", got)
	}
	// 过期条目：应绕过缓存重建（marketAPI 为 nil → 返回未初始化提示块）
	e.consultBlockCache["600580"] = consultBlockEntry{text: "STALE", at: time.Now().Add(-2 * consultBlockCacheTTL)}
	got := e.buildStockBlock("600580", "卧龙电驱")
	if got == "STALE" {
		t.Fatal("过期缓存必须失效重建")
	}
}

// TestBuildStockBlockKLineAsOf §KLINE-ASOF：日K段标注真实截止日，不再写"最新一根"。
// 复用 consult_datarich_test.go 的 dataRichBlockEngine（marketAPI 是具体类型，写不了假桩）。
// English: consult data block labels the real as-of day instead of claiming "latest bar = today".
func TestBuildStockBlockKLineAsOf(t *testing.T) {
	// 2026-12-11 周五盘后（expected=20261211），注入日K末根 12-10 ⇒ 应标"非当日线"
	e := dataRichBlockEngine(t, cstTime(2026, 12, 11, 16, 0), "2026-12-10")
	block := e.buildStockBlockUncached("301068", "大地海洋")
	if !strings.Contains(block, "日K(截止 2026-12-10") {
		t.Errorf("日K段应标截止 2026-12-10：%s", block)
	}
	if !strings.Contains(block, "非当日线") {
		t.Errorf("盘后日K落后应标非当日线：%s", block)
	}
	// 只禁"日K(最新一根"这个误导文案；"最新一根量"是量能描述，不是日K截止口径，属正常术语。
	if strings.Contains(block, "日K(最新一根") {
		t.Errorf("不得再写'日K(最新一根'误导：%s", block)
	}
	if strings.Contains(block, "20261210") {
		t.Errorf("展示态应是 2026-12-10，不得出现无分隔 20261210：%s", block)
	}
	// 末根=当日 ⇒ 标截止当日、不带"非当日线"
	e2 := dataRichBlockEngine(t, cstTime(2026, 12, 11, 16, 0), "2026-12-11")
	block2 := e2.buildStockBlockUncached("301068", "大地海洋")
	if !strings.Contains(block2, "日K(截止 2026-12-11") || strings.Contains(block2, "非当日线") {
		t.Errorf("末根当日应标 2026-12-11 且不提非当日线：%s", block2)
	}
}

// TestConsultSupplementKLineAsOf §KLINE-ASOF：补数轮标截止日，不再写"含最新一根"。
func TestConsultSupplementKLineAsOf(t *testing.T) {
	e := dataRichBlockEngine(t, cstTime(2026, 12, 11, 16, 0), "2026-12-10")
	got := e.consultSupplementKLine("301068")
	if !strings.Contains(got, "日K口径，截止 ") || strings.Contains(got, "含最新一根") {
		t.Errorf("补数轮应标截止日、不写含最新一根：%s", got)
	}
	if !strings.Contains(got, "非当日线") || !strings.Contains(got, "2026-12-10") {
		t.Errorf("补数轮应如实标滞后与截止日：%s", got)
	}
}
