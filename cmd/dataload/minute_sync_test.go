// minute_sync_test.go — §MINUTE-K 分钟装载器（dataload minute-sync）的定点测试（2026-09-24）。
//
// 真实上游（新浪 5 分钟）只有"最近 5025 根"这一扇窗口、且会随机封 IP，拿它跑出来的红绿
// 不可复现，等于没有测试。所以这里用桩 fetcher 把三件**出门口径**钉死（本仓审计主题：
// 降级不许报成功）：
//  1. 全部取数失败 ⇒ 0 行落库 ⇒ **必须报错**（"跑完了但没有数据"绝不能算成功）；
//  2. 部分失败但失败率超过 --max-fail-pct ⇒ 整轮判失败（那种形态是封 IP/接口改版，不是偶发）；
//  3. 清单为空 ⇒ 直接失败，不去猜"那要不要顺手灌全市场"。
//
// 外加三条口径：主键幂等（同一轮重跑不产生双行）、零价根不落库、上游时间戳按北京时间归一
// （某源给 UTC 时区时，同一天的根会被劈成两半，回放按 ts 前缀切日就少一半根）。
//
// English: pinned tests for the minute loader with a stubbed fetcher — zero rows must fail,
// excessive failure rate must fail, empty universe must fail, upsert stays idempotent,
// zero-price bars are dropped, and timestamps normalize to Beijing wall clock.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// stubFetcher 可编程取数桩：codes 里的票各返回 count 根，missing 里的票返回错误。
type stubFetcher struct {
	count   int
	missing map[string]bool
	calls   []string
}

// GetUnadjustedMinuteKLine 假上游（对应 DataCoordinator 的严格不复权分钟链）：按 missing 表决定
// "这只票取不到"，否则吐 count 根连续 5 分钟线
// （价格递增，便于断言落库顺序；时间从当日 15:00 倒推，覆盖 UTC→北京归一那条用例）。
func (s *stubFetcher) GetUnadjustedMinuteKLine(code string, scale, count int) ([]data.KLine, error) {
	s.calls = append(s.calls, fmt.Sprintf("%s/%d/%d", code, scale, count))
	if s.missing[code] {
		return nil, errors.New("stub: upstream blocked")
	}
	start := time.Date(2026, 9, 24, 15, 0, 0, 0, cstZone)
	out := make([]data.KLine, 0, count)
	for i := 0; i < count; i++ {
		p := 10.0 + float64(i)*0.01
		out = append(out, data.KLine{
			Date: start.Add(-time.Duration(count-1-i) * 5 * time.Minute),
			Open: p, High: p * 1.001, Low: p * 0.999, Close: p, Volume: 1000, Amount: p * 1000,
		})
	}
	return out, nil
}

func newSyncDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func writeCodesFile(t *testing.T, codes ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "codes.txt")
	body := "# 测试清单\n" + strings.Join(codes, "\n") + "\n"
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("写清单: %v", err)
	}
	return p
}

func stats5(t *testing.T, db *store.DB) store.MinuteStats {
	t.Helper()
	st, err := db.MinuteTableStats(5)
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	return st
}

func TestMinuteSyncHappyPathAndIdempotent(t *testing.T) {
	db := newSyncDB(t)
	o := minuteSyncOpts{Scale: 5, Count: 48, CodesFile: writeCodesFile(t, "600000.SH", "000001.SZ"), MaxFailPct: 10}
	dc := &stubFetcher{count: 48}
	if _, err := runMinuteSync(db, dc, o, time.Now()); err != nil {
		t.Fatalf("首轮装载: %v", err)
	}
	st := stats5(t, db)
	if st.Rows != 96 || st.Codes != 2 {
		t.Fatalf("两票各 48 根应为 96 行/2 只，实得 %+v", st)
	}
	if st.AvgBars < 47.9 {
		t.Fatalf("平均每(票,日)应≈48 根，实得 %.2f（回填窗口被上游截断就在这露出来）", st.AvgBars)
	}
	// 同一轮重跑（日增与回填共用 upsert 路径）不得产生双行
	if _, err := runMinuteSync(db, dc, o, time.Now()); err != nil {
		t.Fatalf("重跑: %v", err)
	}
	if st2 := stats5(t, db); st2.Rows != 96 {
		t.Fatalf("重跑后必须仍是 96 行，实得 %d", st2.Rows)
	}
	// 请求参数按 scale/count 原样传给上游（缺省尺寸被改动=口径漂移）
	if dc.calls[0] != "600000.SH/5/48" {
		t.Fatalf("上游调用参数应带 scale=5 count=48，实得 %q", dc.calls[0])
	}
}

func TestMinuteSyncZeroRowsFails(t *testing.T) {
	db := newSyncDB(t)
	o := minuteSyncOpts{Scale: 5, Count: 48, CodesFile: writeCodesFile(t, "600000.SH"), MaxFailPct: 100}
	dc := &stubFetcher{count: 0, missing: map[string]bool{"600000.SH": true}}
	if _, err := runMinuteSync(db, dc, o, time.Now()); err == nil {
		t.Fatalf("全部取数失败、0 行落库时必须报错（降级报成功是本仓反复出事的形态）")
	}
	if st := stats5(t, db); st.Rows != 0 {
		t.Fatalf("失败轮不应有残留行，实得 %d", st.Rows)
	}
}

func TestMinuteSyncFailureRateGate(t *testing.T) {
	db := newSyncDB(t)
	// 3 只里失败 1 只 = 33% > 缺省 10% ⇒ 判失败，但已写入的行不回滚（主键幂等，重跑即补齐）
	o := minuteSyncOpts{Scale: 5, Count: 48, MaxFailPct: 10,
		CodesFile: writeCodesFile(t, "600000.SH", "000001.SZ", "000002.SZ")}
	dc := &stubFetcher{count: 48, missing: map[string]bool{"000002.SZ": true}}
	if _, err := runMinuteSync(db, dc, o, time.Now()); err == nil {
		t.Fatalf("失败率 33%% 超过上限 10%% 时必须判整轮失败")
	}
	if st := stats5(t, db); st.Rows != 96 {
		t.Fatalf("判失败不得把已成功的那部分抹掉（幂等重跑要能续上），实得 %d 行", st.Rows)
	}
	// 同样失败率，把上限抬到 50% 就算通过（阈值确实是可配的闸门而不是硬编码的运气）
	db2 := newSyncDB(t)
	o.MaxFailPct = 50
	if _, err := runMinuteSync(db2, dc, o, time.Now()); err != nil {
		t.Fatalf("上限 50%% 时同一轮应通过：%v", err)
	}
}

func TestMinuteSyncEmptyUniverseFails(t *testing.T) {
	db := newSyncDB(t)
	// 回填模式 + 空池（全新库没跑池同步）：必须报错，绝不静默改成全市场
	o := minuteSyncOpts{Scale: 5, Count: 48, Since: "20260624", Limit: 500, MaxFailPct: 10}
	if _, err := runMinuteSync(db, &stubFetcher{count: 48}, o, time.Now()); err == nil {
		t.Fatalf("空清单必须失败退出（悄悄灌全市场=2GB 写入藏在例行任务里）")
	}
	// 日增模式在空库上同样失败（清单自维护，没有存量就没有清单）
	o.Incremental = true
	if _, err := runMinuteSync(db, &stubFetcher{count: 48}, o, time.Now()); err == nil {
		t.Fatalf("日增模式在空库上必须失败")
	}
}

// TestMinuteSyncIncrementalUsesStoredCodes 日增模式的清单必须来自库里已有代码（自维护），
// 而不是重新按池算一遍——否则回填当天之外的新面孔会被漏掉，且池表为空时整轮直接失败。
func TestMinuteSyncIncrementalUsesStoredCodes(t *testing.T) {
	db := newSyncDB(t)
	seed := func(codes []string) {
		for _, c := range codes {
			bars := make([]store.MinuteBar, 0, 3)
			for i := 0; i < 3; i++ {
				bars = append(bars, store.MinuteBar{TsCode: c, Scale: 5,
					Ts: fmt.Sprintf("2026-09-23 %02d:%02d:00", 9+((35+5*i)/60), (35+5*i)%60), Close: 10})
			}
			if _, err := db.UpsertMinuteBars(bars); err != nil {
				t.Fatalf("seed %s: %v", c, err)
			}
		}
	}
	seed([]string{"600000.SH", "000001.SZ"})
	o := minuteSyncOpts{Scale: 5, Count: 48, Incremental: true, MaxFailPct: 10}
	dc := &stubFetcher{count: 48}
	if _, err := runMinuteSync(db, dc, o, time.Now()); err != nil {
		t.Fatalf("日增: %v", err)
	}
	joined := strings.Join(dc.calls, ",")
	if !strings.Contains(joined, "600000.SH/5/48") || !strings.Contains(joined, "000001.SZ/5/48") {
		t.Fatalf("日增清单必须是库里已有的票，实得 %q", joined)
	}
	if strings.Contains(joined, "000002.SZ") {
		t.Fatalf("日增不得把没回填过的票拉进来（清单自维护）：%q", joined)
	}
}

func TestMinuteSyncZeroPriceBarsDropped(t *testing.T) {
	kls := []data.KLine{
		{Date: time.Date(2026, 9, 24, 9, 35, 0, 0, cstZone), Close: 10},
		{Date: time.Date(2026, 9, 24, 9, 40, 0, 0, cstZone), Close: 0}, // 停牌/占位根
		{Date: time.Date(2026, 9, 24, 9, 45, 0, 0, cstZone), Close: -1},
		{Date: time.Date(2026, 9, 24, 9, 50, 0, 0, cstZone), Close: 11},
	}
	bars := toMinuteBars("600000.SH", 5, kls)
	if len(bars) != 2 {
		t.Fatalf("零价/负价根必须丢弃（喂进 EMA 会出假跳水），实得 %d 根", len(bars))
	}
	if bars[0].Ts != "2026-09-24 09:35:00" || bars[1].Ts != "2026-09-24 09:50:00" {
		t.Fatalf("ts 格式或顺序不对：%s / %s", bars[0].Ts, bars[1].Ts)
	}
}

// TestMinuteSyncUTCSourceNormalizedToBeijing 钉"某源返回 UTC 时区时间"这一手：
// 不折算就会把 09:35 那根写成 "2026-09-24 01:35"，同一天的 48 根被劈成两段，
// 回放按 ts 前缀切日只拿到一半，MACD 口径静默改变。
func TestMinuteSyncUTCSourceNormalizedToBeijing(t *testing.T) {
	utc := time.Date(2026, 9, 24, 1, 35, 0, 0, time.UTC) // = 北京 09:35
	bars := toMinuteBars("600000.SH", 5, []data.KLine{{Date: utc, Close: 10}})
	if len(bars) != 1 {
		t.Fatalf("应写入 1 根，实得 %d", len(bars))
	}
	if bars[0].Ts != "2026-09-24 09:35:00" {
		t.Fatalf("UTC 时间必须折算成北京时间墙钟，实得 %q", bars[0].Ts)
	}
	// 北京时间**开盘前 8 小时内**的时刻，用 UTC 表达会落到前一天：折算后必须回到当日
	prevEvening := time.Date(2026, 9, 24, 1, 30, 0, 0, time.UTC) // = 北京 2026-09-24 09:30
	b2 := toMinuteBars("600000.SH", 5, []data.KLine{{Date: prevEvening, Close: 10}})
	if b2[0].Ts != "2026-09-24 09:30:00" {
		t.Fatalf("09:30 那根不得被写进 09-23 的切片，实得 %q", b2[0].Ts)
	}
}

func TestParseMinuteFlagsDefaultsAndOverrides(t *testing.T) {
	o, err := parseMinuteFlags(nil)
	if err != nil {
		t.Fatalf("缺省解析: %v", err)
	}
	if o.Scale != 5 || o.Count != 5025 || o.Limit != 500 || o.MaxFailPct != 10 {
		t.Fatalf("缺省值应锁定本次裁决的口径（5 分钟/上游封顶窗口/500 只/10%% 失败率），实得 %+v", o)
	}
	if o.Incremental || o.CodesFile != "" || o.Since != "" {
		t.Fatalf("缺省必须是回填模式且不指定清单：%+v", o)
	}
	if !o.FallbackOnly || !o.Gapfill || o.Seed {
		t.Fatalf("缺省应按盒传主源 + gapfill 开启、seed 关闭：%+v", o)
	}
	oSeed, err := parseMinuteFlags([]string{"--seed", "--fallback-only=false", "--gapfill=false"})
	if err != nil {
		t.Fatalf("seed/关闭开关解析: %v", err)
	}
	if !oSeed.Seed || oSeed.FallbackOnly || oSeed.Gapfill {
		t.Fatalf("显式开关未生效：%+v", oSeed)
	}
	o2, err := parseMinuteFlags([]string{"--incremental", "--count", "60", "--limit", "50", "--codes", "/tmp/x.txt", "--max-fail-pct", "0"})
	if err != nil {
		t.Fatalf("覆盖解析: %v", err)
	}
	if !o2.Incremental || o2.Count != 60 || o2.Limit != 50 || o2.CodesFile != "/tmp/x.txt" || o2.MaxFailPct != 0 {
		t.Fatalf("覆盖未生效：%+v", o2)
	}
	if _, err := parseMinuteFlags([]string{"--nope"}); err == nil {
		t.Fatalf("未知参数必须报错（拼错开关不能静默按缺省跑）")
	}
}

// captureMinuteLog 把标准库 log 的输出临时接进缓冲区：装载器的机读锚点行走的是 log，
// 判数用例必须截它（否则只能靠肉眼翻 stderr，红绿无从断言）。
func captureMinuteLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &buf
}

// minuteAnchor 取日志里**最后一条**以 prefix 开头的锚点行（找不到即判红）。
func minuteAnchor(t *testing.T, body, prefix string) string {
	t.Helper()
	found := ""
	for _, line := range strings.Split(body, "\n") {
		if i := strings.Index(line, prefix); i >= 0 {
			found = strings.TrimSpace(line[i:])
		}
	}
	if found == "" {
		t.Fatalf("日志里没有 %s 锚点行（运维脚本判数只读它，缺行＝失败不可见）\n---- 实际日志 ----\n%s", prefix, body)
	}
	return found
}

// mustPureASCII 钉"锚点行不得掺中文"：非 ASCII 字节数必须为 0。
func mustPureASCII(t *testing.T, line string) {
	t.Helper()
	for i := 0; i < len(line); i++ {
		if line[i] > 0x7f {
			t.Fatalf("锚点行掺了非 ASCII 字节（远端回传会按 GBK 打乱，中文进判据＝假绿）：%q 第 %d 字节", line, i)
		}
	}
}

// TestMinuteSyncAnchorLinesMachineReadable（§MINUTE-OPS）钉三条：
//  1. 成功轮与两条失败轮都出 MINUTE-SYNC SUMMARY，且 exit=/reason= 与实际判语一致——
//     脚本把"没有 SUMMARY 行"读成"没收尾"，所以失败出口漏行比普通日志缺失更严重；
//  2. 锚点行一个非 ASCII 字节都没有（人读的那行照旧带中文，两者互不干扰）；
//  3. ts 字段里没有空格（"2026-04-08T13:50:00"），否则 shell 按空格切词只拿得到日期半截。
//
// seedMinuteDayRows 为指定代码写 n 根 minute_klines（scale=5，北京墙钟日 2026-09-24）。
func seedMinuteDayRows(t *testing.T, db *store.DB, code string, n int) {
	t.Helper()
	bars := make([]store.MinuteBar, 0, n)
	for i := 0; i < n; i++ {
		bars = append(bars, store.MinuteBar{
			TsCode: code, Scale: 5,
			Ts:   fmt.Sprintf("2026-09-24 %02d:%02d:00", 9+(i*5)/60, (i*5)%60),
			Open: 10, High: 10.1, Low: 9.9, Close: 10, Vol: 100, Amount: 1000,
		})
	}
	if _, err := db.UpsertMinuteBars(bars); err != nil {
		t.Fatalf("seed minute bars %s: %v", code, err)
	}
}

func writeMinuteIngestState(t *testing.T, dir, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, minuteIngestStateName), []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", minuteIngestStateName, err)
	}
}

func freshMinuteStateBody(day string) string {
	return fmt.Sprintf(`{"%s":{"source":"box","last_at":"%sT15:50:00+08:00","boxes":{"u_admin":{"rows":96,"codes":2,"last_at":"%sT15:50:00+08:00"}}}}`,
		day, day[:4]+"-"+day[4:6]+"-"+day[6:], day[:4]+"-"+day[4:6]+"-"+day[6:])
}

// TestMinuteSyncBoxPrimaryModes 钉 §MINUTE-K-BOX（2026-12-22 P4）五条腿：
// 盒传新鲜且覆盖 ≥90% ⇒ 跳过外部抓取；覆盖不足 ⇒ 只补缺口代码；gapfill 关闭/状态缺失/
// 过期/损坏一律 fail-open 回落既有外部抓取；--seed 忽略跳过强制回填。
func TestMinuteSyncBoxPrimaryModes(t *testing.T) {
	day := "20260924"
	now := time.Date(2026, 9, 24, 16, 0, 0, 0, cstZone)
	// 顺序执行各场景（这里不额外加 t.Run，锚点行用例的子用例数由 §93 单独钉住）。
	run := func(_ string, fn func(*testing.T)) { fn(t) }

	run("skip reason=box_primary", func(t *testing.T) {
		db := newSyncDB(t)
		seedMinuteDayRows(t, db, "600000.SH", 48)
		seedMinuteDayRows(t, db, "000001.SZ", 48)
		dir := t.TempDir()
		writeMinuteIngestState(t, dir, freshMinuteStateBody(day))
		o := minuteSyncOpts{Scale: 5, Count: 48, Incremental: true, MaxFailPct: 10,
			FallbackOnly: true, Gapfill: true, DataDir: dir}
		buf := captureMinuteLog(t)
		dc := &stubFetcher{count: 48}
		if _, err := runMinuteSync(db, dc, o, now); err != nil {
			t.Fatalf("box_primary 覆盖完备应跳过而非报错: %v", err)
		}
		if len(dc.calls) != 0 {
			t.Fatalf("盒传覆盖完备不得再打外部上游: %v", dc.calls)
		}
		if !strings.Contains(buf.String(), "MINUTE-SYNC SKIP reason=box_primary") {
			t.Fatalf("缺 MINUTE-SYNC SKIP reason=box_primary 锚点: %s", buf.String())
		}
		line := minuteAnchor(t, buf.String(), "MINUTE-SYNC SUMMARY")
		mustPureASCII(t, line)
		if !strings.Contains(line, "exit=0") || !strings.Contains(line, "reason=box_primary") {
			t.Fatalf("跳过轮 SUMMARY 应 exit=0 reason=box_primary：%q", line)
		}
	})

	run("gapfill only missing codes", func(t *testing.T) {
		db := newSyncDB(t)
		seedMinuteDayRows(t, db, "600000.SH", 48)
		seedMinuteDayRows(t, db, "000001.SZ", 47)
		dir := t.TempDir()
		writeMinuteIngestState(t, dir, freshMinuteStateBody(day))
		o := minuteSyncOpts{Scale: 5, Count: 48, Incremental: true, MaxFailPct: 10,
			FallbackOnly: true, Gapfill: true, DataDir: dir}
		buf := captureMinuteLog(t)
		dc := &stubFetcher{count: 48}
		if _, err := runMinuteSync(db, dc, o, now); err != nil {
			t.Fatalf("gapfill 轮: %v", err)
		}
		if len(dc.calls) != 1 || !strings.HasPrefix(dc.calls[0], "000001.SZ/") {
			t.Fatalf("只应补缺口代码 000001.SZ，实得 %v", dc.calls)
		}
		if !strings.Contains(buf.String(), "MINUTE-SYNC MODE=gapfill missing=1") {
			t.Fatalf("缺 gapfill 锚点: %s", buf.String())
		}
		if !strings.Contains(buf.String(), "MINUTE-SYNC START mode=gapfill") {
			t.Fatalf("START 应标 mode=gapfill: %s", buf.String())
		}
	})

	run("gapfill disabled falls back to full fetch", func(t *testing.T) {
		db := newSyncDB(t)
		seedMinuteDayRows(t, db, "600000.SH", 48)
		seedMinuteDayRows(t, db, "000001.SZ", 47)
		dir := t.TempDir()
		writeMinuteIngestState(t, dir, freshMinuteStateBody(day))
		o := minuteSyncOpts{Scale: 5, Count: 48, Incremental: true, MaxFailPct: 10,
			FallbackOnly: true, Gapfill: false, DataDir: dir}
		buf := captureMinuteLog(t)
		dc := &stubFetcher{count: 48}
		if _, err := runMinuteSync(db, dc, o, now); err != nil {
			t.Fatalf("gapfill=false 回退整表: %v", err)
		}
		if len(dc.calls) != 2 {
			t.Fatalf("gapfill=false 应整表外部抓取（2 只），实得 %v", dc.calls)
		}
		if !strings.Contains(buf.String(), "MINUTE-SYNC START mode=fallback") {
			t.Fatalf("gapfill=false 的 START 应标 fallback: %s", buf.String())
		}
	})

	run("missing state fail-open fallback", func(t *testing.T) {
		db := newSyncDB(t)
		seedMinuteDayRows(t, db, "600000.SH", 48)
		o := minuteSyncOpts{Scale: 5, Count: 48, Incremental: true, MaxFailPct: 10,
			FallbackOnly: true, Gapfill: true, DataDir: t.TempDir()}
		buf := captureMinuteLog(t)
		dc := &stubFetcher{count: 48}
		if _, err := runMinuteSync(db, dc, o, now); err != nil {
			t.Fatalf("state 缺失应回落外部抓取: %v", err)
		}
		if len(dc.calls) != 1 || !strings.Contains(buf.String(), "MODE=fallback") {
			t.Fatalf("state 缺失应 fail-open 外部抓取：calls=%v log=%s", dc.calls, buf.String())
		}
	})

	run("bad json fail-open fallback", func(t *testing.T) {
		db := newSyncDB(t)
		seedMinuteDayRows(t, db, "600000.SH", 48)
		dir := t.TempDir()
		writeMinuteIngestState(t, dir, "{not-json")
		o := minuteSyncOpts{Scale: 5, Count: 48, Incremental: true, MaxFailPct: 10,
			FallbackOnly: true, Gapfill: true, DataDir: dir}
		buf := captureMinuteLog(t)
		dc := &stubFetcher{count: 48}
		if _, err := runMinuteSync(db, dc, o, now); err != nil {
			t.Fatalf("state 损坏应回落外部抓取: %v", err)
		}
		if len(dc.calls) != 1 || !strings.Contains(buf.String(), "bad_json") {
			t.Fatalf("state 损坏应 fail-open 并点名 bad_json：calls=%v log=%s", dc.calls, buf.String())
		}
	})

	run("stale box state fail-open fallback", func(t *testing.T) {
		db := newSyncDB(t)
		seedMinuteDayRows(t, db, "600000.SH", 48)
		dir := t.TempDir()
		writeMinuteIngestState(t, dir, `{"20260924":{"source":"box","last_at":"2026-09-23T15:50:00+08:00","boxes":{"u_admin":{"rows":48,"codes":1,"last_at":"2026-09-23T15:50:00+08:00"}}}}`)
		o := minuteSyncOpts{Scale: 5, Count: 48, Incremental: true, MaxFailPct: 10,
			FallbackOnly: true, Gapfill: true, DataDir: dir}
		buf := captureMinuteLog(t)
		dc := &stubFetcher{count: 48}
		if _, err := runMinuteSync(db, dc, o, now); err != nil {
			t.Fatalf("state 过期应回落外部抓取: %v", err)
		}
		if len(dc.calls) != 1 || !strings.Contains(buf.String(), "stale_box") {
			t.Fatalf("state 过期应 fail-open 并点名 stale_box：calls=%v log=%s", dc.calls, buf.String())
		}
	})

	run("seed bypasses box skip", func(t *testing.T) {
		db := newSyncDB(t)
		seedMinuteDayRows(t, db, "600000.SH", 48)
		seedMinuteDayRows(t, db, "000001.SZ", 48)
		dir := t.TempDir()
		writeMinuteIngestState(t, dir, freshMinuteStateBody(day))
		o := minuteSyncOpts{Scale: 5, Count: 48, Incremental: true, MaxFailPct: 10,
			CodesFile:    writeCodesFile(t, "600000.SH", "000001.SZ"),
			FallbackOnly: true, Gapfill: true, Seed: true, DataDir: dir}
		buf := captureMinuteLog(t)
		dc := &stubFetcher{count: 48}
		if _, err := runMinuteSync(db, dc, o, now); err != nil {
			t.Fatalf("seed 强制回填: %v", err)
		}
		if len(dc.calls) != 2 {
			t.Fatalf("seed 应忽略盒覆盖跳过，实际调用 %v", dc.calls)
		}
		if !strings.Contains(buf.String(), "MINUTE-SYNC START mode=seed") || !strings.Contains(buf.String(), "MINUTE-SYNC MODE=seed") {
			t.Fatalf("seed 应输出 MODE=seed/START mode=seed: %s", buf.String())
		}
	})
}

func TestMinuteSyncAnchorLinesMachineReadable(t *testing.T) {
	t.Run("成功轮 exit=0", func(t *testing.T) {
		db := newSyncDB(t)
		o := minuteSyncOpts{Scale: 5, Count: 48, CodesFile: writeCodesFile(t, "600000.SH"), MaxFailPct: 10}
		buf := captureMinuteLog(t)
		if _, err := runMinuteSync(db, &stubFetcher{count: 48, missing: map[string]bool{}}, o, time.Now()); err != nil {
			t.Fatalf("成功轮不应报错: %v", err)
		}
		line := minuteAnchor(t, buf.String(), "MINUTE-SYNC SUMMARY")
		mustPureASCII(t, line)
		for _, want := range []string{"exit=0", "rows=48", "written=48", "codes=1", "universe=1"} {
			if !strings.Contains(line, want) {
				t.Fatalf("SUMMARY 行缺字段 %s：%q", want, line)
			}
		}
		if strings.Contains(line, "reason=") {
			t.Fatalf("成功轮不该带 reason：%q", line)
		}
		start := minuteAnchor(t, buf.String(), "MINUTE-SYNC START")
		mustPureASCII(t, start)
		if !strings.Contains(start, "mode=backfill") || !strings.Contains(start, "count=48") {
			t.Fatalf("START 行应与入参一致：%q", start)
		}
	})

	t.Run("零行落库 exit=1 reason=zero_rows", func(t *testing.T) {
		db := newSyncDB(t)
		o := minuteSyncOpts{Scale: 5, Count: 48, CodesFile: writeCodesFile(t, "600000.SH"), MaxFailPct: 100}
		buf := captureMinuteLog(t)
		dc := &stubFetcher{count: 0, missing: map[string]bool{"600000.SH": true}}
		if _, err := runMinuteSync(db, dc, o, time.Now()); err == nil {
			t.Fatalf("0 行落库必须报错（跑到但没数据≠成功）")
		}
		line := minuteAnchor(t, buf.String(), "MINUTE-SYNC SUMMARY")
		mustPureASCII(t, line)
		if !strings.Contains(line, "exit=1") || !strings.Contains(line, "reason=zero_rows") {
			t.Fatalf("0 行落库必须判失败且点名原因：%q", line)
		}
	})

	t.Run("清单为空 exit=1 reason=universe_empty", func(t *testing.T) {
		db := newSyncDB(t)
		o := minuteSyncOpts{Scale: 5, Count: 48, CodesFile: writeCodesFile(t), MaxFailPct: 10}
		buf := captureMinuteLog(t)
		if _, err := runMinuteSync(db, &stubFetcher{count: 1, missing: map[string]bool{}}, o, time.Now()); err == nil {
			t.Fatalf("清单为空必须报错")
		}
		line := minuteAnchor(t, buf.String(), "MINUTE-SYNC SUMMARY")
		mustPureASCII(t, line)
		if !strings.Contains(line, "reason=universe_empty") {
			t.Fatalf("清单为空也要出锚点行（脚本侧要能区分\"没跑到\"与\"跑到但没数据\"）：%q", line)
		}
	})

	// 进度锚点行（§MINUTE-OPS）：回填改由远端计划任务托管后，运维脚本只能 ssh 读日志尾，
	// 中文进度行经 GBK 回传抓不到 ⇒ 会被读成"卡死"。这里钉节拍与字段的机器可解析性。
	t.Run("进度锚点行每 50 只一条且纯 ASCII", func(t *testing.T) {
		db := newSyncDB(t)
		codes := make([]string, minuteProgressEvery)
		for i := range codes {
			codes[i] = fmt.Sprintf("60%04d.SH", i)
		}
		o := minuteSyncOpts{Scale: 5, Count: 2, CodesFile: writeCodesFile(t, codes...), MaxFailPct: 10}
		buf := captureMinuteLog(t)
		if _, err := runMinuteSync(db, &stubFetcher{count: 2, missing: map[string]bool{}}, o, time.Now()); err != nil {
			t.Fatalf("50 只满一轮不应报错: %v", err)
		}
		line := minuteAnchor(t, buf.String(), "MINUTE-SYNC PROGRESS")
		mustPureASCII(t, line)
		for _, want := range []string{"done=50", "universe=50", "written=100"} {
			if !strings.Contains(line, want) {
				t.Fatalf("PROGRESS 行缺字段 %s：%q", want, line)
			}
		}
		if n := strings.Count(buf.String(), "MINUTE-SYNC PROGRESS"); n != 1 {
			t.Fatalf("恰好一条（差一就不会在 49 只时提前打点）：%d 条", n)
		}
	})
}
