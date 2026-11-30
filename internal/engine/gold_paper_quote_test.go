// gold_paper_quote_test.go — 黄金模拟盘补价腿的行为断言（§GOLD-PAPER-QUOTE）。
//
// 背景：paper.OnSignals 以 quotes[code] 查价、缺失一律拒单；而 fetcher 常驻池只含
// "自选并集 + 实盘持仓码"，黄金 ETF 不在其中 ⇒ 快照结构性没有它 ⇒ 模拟盘 100% 拒单。
// 这里用假取价面驱动 ensureGoldQuotes，并用真实 paper.Engine 证明"补价后能成交"，
// 而不是只断言一个布尔值。
package engine

import (
	"testing"
	"time"

	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/goldsignal"
	"quant-trading-v2/internal/paper"
)

// fakeGoldQuotes 是 goldQuoteSource 的假实现：不发网络请求，只回预置价。
type fakeGoldQuotes struct {
	monitored map[string]bool
	ensured   []string
	snap      map[string]*data.StockInfo
	direct    map[string]*data.StockInfo
	directErr error
}

func (f *fakeGoldQuotes) Monitoring(code string) bool { return f.monitored[code] }

func (f *fakeGoldQuotes) EnsureStock(code string) {
	f.ensured = append(f.ensured, code)
	if f.monitored == nil {
		f.monitored = map[string]bool{}
	}
	f.monitored[code] = true
}

func (f *fakeGoldQuotes) SnapshotQuote(code string) *data.StockInfo { return f.snap[code] }

func (f *fakeGoldQuotes) Quote(code string) (*data.StockInfo, error) {
	return f.direct[code], f.directErr
}

// TestEnsureGoldQuotesFillsFromSnapshot：快照没有该码时先入池，入池后取到价即回填。
func TestEnsureGoldQuotesFillsFromSnapshot(t *testing.T) {
	sigs := []combat_agent.Signal{{Code: "518880", Name: "华安易富黄金ETF"}}
	quotes := map[string]*data.StockInfo{}
	src := &fakeGoldQuotes{
		snap: map[string]*data.StockInfo{"518880": {Code: "518880", Name: "华安易富黄金ETF", Price: 8.52}},
	}
	missing := ensureGoldQuotes(sigs, quotes, src)
	if len(missing) != 0 {
		t.Fatalf("不应有缺价：%v", missing)
	}
	if len(src.ensured) != 1 || src.ensured[0] != "518880" {
		t.Fatalf("未入池补价：ensured=%v", src.ensured)
	}
	if q := quotes["518880"]; q == nil || q.Price != 8.52 {
		t.Fatalf("quotes 未回填：%+v", q)
	}
	if sigs[0].Price != 8.52 {
		t.Fatalf("Signal.Price 未回填参考价：%v", sigs[0].Price)
	}
}

// TestEnsureGoldQuotesFallsBackToDirect：快照仍缺时走单查兜底；已在池中的不重复入池。
func TestEnsureGoldQuotesFallsBackToDirect(t *testing.T) {
	sigs := []combat_agent.Signal{{Code: "159562"}}
	quotes := map[string]*data.StockInfo{}
	src := &fakeGoldQuotes{
		monitored: map[string]bool{"159562": true},
		direct:    map[string]*data.StockInfo{"159562": {Code: "159562", Price: 1.53}},
	}
	missing := ensureGoldQuotes(sigs, quotes, src)
	if len(missing) != 0 {
		t.Fatalf("单查兜底应补到价：%v", missing)
	}
	if len(src.ensured) != 0 {
		t.Fatalf("已在监控池不应重复入池：%v", src.ensured)
	}
	if quotes["159562"] == nil || quotes["159562"].Price != 1.53 {
		t.Fatalf("quotes 未回填单查价：%+v", quotes["159562"])
	}
}

// TestEnsureGoldQuotesReportsMissing：两腿都拿不到价时必须如实返回缺价码，不得伪造。
func TestEnsureGoldQuotesReportsMissing(t *testing.T) {
	sigs := []combat_agent.Signal{{Code: "518880"}}
	quotes := map[string]*data.StockInfo{}
	src := &fakeGoldQuotes{}
	missing := ensureGoldQuotes(sigs, quotes, src)
	if len(missing) != 1 || missing[0] != "518880" {
		t.Fatalf("缺价码未如实上报：%v", missing)
	}
	if _, ok := quotes["518880"]; ok {
		t.Fatal("拿不到价时不得写入 quotes（不伪造行情）")
	}
	if sigs[0].Price != 0 {
		t.Fatalf("拿不到价不得回填参考价：%v", sigs[0].Price)
	}
}

// TestEnsureGoldQuotesKeepsExisting：已有有效价时不做任何入池/单查动作。
func TestEnsureGoldQuotesKeepsExisting(t *testing.T) {
	sigs := []combat_agent.Signal{{Code: "518880"}}
	quotes := map[string]*data.StockInfo{"518880": {Code: "518880", Price: 8.5}}
	src := &fakeGoldQuotes{}
	if missing := ensureGoldQuotes(sigs, quotes, src); len(missing) != 0 {
		t.Fatalf("已有价不应缺价：%v", missing)
	}
	if len(src.ensured) != 0 {
		t.Fatalf("已有价不应入池：%v", src.ensured)
	}
	if sigs[0].Price != 8.5 {
		t.Fatalf("已有价应回填参考价：%v", sigs[0].Price)
	}
}

// TestGoldPaperFillAfterQuoteEnsure 是本缺陷的端到端反证：同一份 buy Event，
// 补价前真实 paper 会以「行情缺失」拒单，补价后必须成交 1 笔。
func TestGoldPaperFillAfterQuoteEnsure(t *testing.T) {
	ev := goldsignal.Event{
		ID: "gold@buy@20261130", Direction: "buy", Code: "518880", Market: "SH",
		Name: "华安易富黄金ETF", Time: time.Now(),
	}
	// 反证：不补价时（生产旧形态）真实撮合为 0 笔。
	before := paper.NewGoldTestEngine("")
	beforeSigs := buildGoldSignals([]goldsignal.Event{ev}, before)
	before.OnSignals(beforeSigs, map[string]*data.StockInfo{})
	if got := len(before.Trades()); got != 0 {
		t.Fatalf("反证失败：缺行情本应拒单，实到 %d 笔", got)
	}
	// 修复后：补价 → 真实成交。
	pe := paper.NewGoldTestEngine("")
	sigs := buildGoldSignals([]goldsignal.Event{ev}, pe)
	quotes := map[string]*data.StockInfo{}
	src := &fakeGoldQuotes{
		snap: map[string]*data.StockInfo{"518880": {Code: "518880", Name: "华安易富黄金ETF", Price: 8.5}},
	}
	if missing := ensureGoldQuotes(sigs, quotes, src); len(missing) != 0 {
		t.Fatalf("补价失败：%v", missing)
	}
	pe.OnSignals(sigs, quotes)
	if got := len(pe.Trades()); got != 1 {
		t.Fatalf("补价后应成交 1 笔，实到 %d（§GOLD-PAPER-QUOTE 回归）", got)
	}
}

// TestGoldQuoteSourceNilWhenUnwired：未装配 fetcher 时补价腿整体跳过（返回 nil）。
func TestGoldQuoteSourceNilWhenUnwired(t *testing.T) {
	e := &Engine{}
	if src := e.goldQuoteSource(); src != nil {
		t.Fatalf("未装配 fetcher 应返回 nil，实到 %T", src)
	}
}
