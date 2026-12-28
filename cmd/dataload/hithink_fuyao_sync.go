// hithink_fuyao_sync.go — 福耀（fuyao）批次 A/B/C/D 同步实现（hithink-sync 子命令分派目标）。
//
// 口径：docs/PLAN_FUYAO_SANDBOX_OPTIMIZATION_20261225.md §2.3/§3。
//   - 任一子步失败不回滚已成功子步，但返回降级 error（调用方非零退出并打 FUYAO_SYNC_FAIL）。
//   - 429 downhill：daily_limited 立即中止后续需配额步骤（不自动重试）；任何 key 不落日志。
//   - 仅新增 kind：ticker-meta / index-members / fin-statements / news-notice / limit-stats /
//     hot-rank / auction-research / fuyao-eod / fuyao-premarket；不改既有 daily-k/pools 等语义。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// ── 公共小工具 ──

// fuyaoToadyCompact 北京今日 YYYYMMDD。
func fuyaoTodayCompact() string { return cntime.Now().In(cntime.Loc).Format("20060102") }

// fuyaoSyncRetry 同步层退避重试（§2.1：get 内不做重试循环，rate_limited / 冷却窗由同步层退避）。
// daily_limited 立即返回不重试（由上层中止当日配额步骤）；仅对 ErrThrottled 冷却窗与
// ErrHithinkRateLimited 退避，业务码/参数/解析错误立即返回。ctx 取消时及时返回。
func fuyaoSyncRetry(ctx context.Context, fn func() error) error {
	var lastErr error
	for attempt := 0; attempt < 6; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := fn()
		if err == nil {
			return nil
		}
		lastErr = err
		if errors.Is(err, data.ErrHithinkDailyLimited) {
			return err
		}
		var wait time.Duration
		var th *data.ErrThrottled
		switch {
		case errors.As(err, &th):
			wait = th.Until.Sub(cntime.Now()) + 500*time.Millisecond
			if wait < 200*time.Millisecond {
				wait = 200 * time.Millisecond
			}
			if wait > 90*time.Second {
				wait = 90 * time.Second
			}
		case errors.Is(err, data.ErrHithinkRateLimited):
			shift := attempt
			if shift > 3 {
				shift = 3
			}
			wait = time.Duration(2<<uint(shift)) * time.Second
		default:
			return err
		}
		log.Printf("FUYAO_SYNC_RETRY attempt=%d wait=%s", attempt+1, wait.Round(time.Millisecond))
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
	return lastErr
}

// fuyaoNormDateCompact 把 YYYYMMDD 或 YYYY-MM-DD 归一为紧凑 YYYYMMDD；非法返回空串。
func fuyaoNormDateCompact(s string) string {
	s = strings.TrimSpace(s)
	if len(s) == 10 && s[4] == '-' && s[7] == '-' {
		s = s[:4] + s[5:7] + s[8:10]
	}
	if len(s) != 8 {
		return ""
	}
	for i := 0; i < 8; i++ {
		if s[i] < '0' || s[i] > '9' {
			return ""
		}
	}
	return s
}

// fuyaoCompactToDash YYYYMMDD → YYYY-MM-DD。
func fuyaoCompactToDash(s string) string {
	if len(s) != 8 {
		return s
	}
	return s[:4] + "-" + s[4:6] + "-" + s[6:8]
}

// fuyaoBareCode 去掉 .SH/.SZ/.BJ 后缀的 6 位码。
func fuyaoBareCode(code string) string {
	code = strings.TrimSpace(code)
	if i := strings.IndexByte(code, '.'); i > 0 {
		code = code[:i]
	}
	return code
}

// fuyaoThsCode 把裸码归一为同花顺 thscode（已有后缀原样返回）。
func fuyaoThsCode(code string) string {
	code = strings.TrimSpace(code)
	if code == "" || strings.Contains(code, ".") {
		return code
	}
	if len(code) == 8 {
		up := strings.ToUpper(code)
		if strings.HasSuffix(up, "SH") || strings.HasSuffix(up, "SZ") || strings.HasSuffix(up, "BJ") {
			return up[:6] + "." + up[6:]
		}
	}
	if len(code) != 6 {
		return code
	}
	// 北交所 920 新代码段须优先于 9→SH 判断（生产实测 ths_tickers 361 只 920xxx.BJ）。
	if strings.HasPrefix(code, "920") {
		return code + ".BJ"
	}
	switch code[0] {
	case '6', '5', '9':
		return code + ".SH"
	case '4', '8':
		return code + ".BJ"
	default:
		return code + ".SZ"
	}
}

// fuyaoIntersectActiveCodes 将候选池与在市证券白名单求交（保序去重）；
// 两侧统一按 fuyaoThsCode 归一为带后缀 thscode 再比对（候选池多为裸 6 位码，
// ths_tickers 为带后缀形态）；白名单为空时回退原候选池（新库未跑 ticker-meta 时不把池清空）。
func fuyaoIntersectActiveCodes(codes, active []string) []string {
	set := map[string]bool{}
	if len(active) > 0 {
		set = make(map[string]bool, len(active))
		for _, a := range active {
			if a = fuyaoThsCode(a); a != "" {
				set[a] = true
			}
		}
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(codes))
	for _, c := range codes {
		c = fuyaoThsCode(c)
		if c == "" || seen[c] {
			continue
		}
		if len(set) > 0 && !set[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}

// fuyaoStrPtr 返回字符串指针副本。
func fuyaoStrPtr(s string) *string { return &s }

// fuyaoReadCodesFile 从文件读代码（每行一个，忽略空行与 # 注释）。
func fuyaoReadCodesFile(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取代码文件失败: %w", err)
	}
	var out []string
	seen := map[string]bool{}
	for _, ln := range strings.Split(string(raw), "\n") {
		c := strings.TrimSpace(ln)
		if c == "" || strings.HasPrefix(c, "#") {
			continue
		}
		if i := strings.IndexAny(c, " \t,"); i >= 0 {
			c = c[:i]
		}
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out, nil
}

// fuyaoCodesFromRuntime 读取全部账号运行态 carrier_params_runtime.json 的
// symbols / hot_pool.bullish / precalc 键并集（裸 6 位码，稳定排序去重）。
func fuyaoCodesFromRuntime() ([]string, error) {
	dataDir := strings.TrimSpace(os.Getenv("QUANT_DATA_DIR"))
	if dataDir == "" {
		dataDir = "/var/lib/quant-trading-v2"
	}
	paths, _ := filepath.Glob(filepath.Join(dataDir, "accounts", "u_*", "carrier_params_runtime.json"))
	pool := map[string]bool{}
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var doc struct {
			Params map[string]json.RawMessage `json:"params"`
		}
		if json.Unmarshal(raw, &doc) != nil || doc.Params == nil {
			continue
		}
		// symbols: []string
		var syms []string
		if b, ok := doc.Params["symbols"]; ok {
			_ = json.Unmarshal(b, &syms)
		}
		for _, s := range syms {
			if s = fuyaoBareCode(s); s != "" {
				pool[s] = true
			}
		}
		// hot_pool.bullish: map[string]object
		if b, ok := doc.Params["hot_pool"]; ok {
			var hp struct {
				Bullish map[string]json.RawMessage `json:"bullish"`
			}
			if json.Unmarshal(b, &hp) == nil {
				for k := range hp.Bullish {
					if k = fuyaoBareCode(k); k != "" {
						pool[k] = true
					}
				}
			}
		}
		// precalc: map[string]object —— 已烘票池同样入代码池（统一裸码归一）。
		if b, ok := doc.Params["precalc"]; ok {
			var pre map[string]json.RawMessage
			if json.Unmarshal(b, &pre) == nil {
				for k := range pre {
					if k = fuyaoBareCode(k); k != "" {
						pool[k] = true
					}
				}
			}
		}
	}
	out := make([]string, 0, len(pool))
	for k := range pool {
		out = append(out, k)
	}
	sort.Strings(out)
	return out, nil
}

// fuyaoLogFail 统一失败日志（不带任何密钥）。
func fuyaoLogFail(kind string, err error) {
	if err == nil {
		return
	}
	log.Printf("FUYAO_SYNC_FAIL kind=%s err=%v", kind, err)
}

// ── 批次 A：ticker-meta ──

func cmdHithinkSyncTickerMeta(client *data.HithinkClient, db *store.DB, dateF string) error {
	day := fuyaoNormDateCompact(dateF)
	if day == "" {
		day = fuyaoTodayCompact()
	}
	var items []data.HithinkTicker
	err := fuyaoSyncRetry(context.Background(), func() error {
		var err error
		items, err = client.TickersList(context.Background(), "a-share")
		return err
	})
	if err != nil {
		fuyaoLogFail("ticker-meta", err)
		return err
	}
	rows := make([]store.ThsTickerRow, 0, len(items))
	for _, it := range items {
		if strings.TrimSpace(it.ThsCode) == "" {
			continue
		}
		ticker := strings.TrimSpace(it.Ticker)
		var tickerPtr *string
		if ticker != "" {
			tickerPtr = &ticker
		}
		rows = append(rows, store.ThsTickerRow{
			TsCode:          it.ThsCode,
			Ticker:          tickerPtr,
			Name:            it.Name,
			Exchange:        it.Exchange,
			AssetType:       it.AssetType,
			Currency:        it.Currency,
			ListDate:        it.ListDate,
			EndDate:         it.EndDate,
			LastTradeDate:   it.LastTradeDate,
			LastDeliveryDay: it.LastDeliveryDate,
			FetchedDay:      fuyaoStrPtr(day),
		})
	}
	n, err := db.UpsertThsTickers(rows)
	if err != nil {
		fuyaoLogFail("ticker-meta", err)
		return err
	}
	// §PIT-META：同花顺证券主数据落地后同步回填 stocks 的缺失 list_date 与缺失骨架行，
	// 避免 §B4-PIT 覆盖率守卫因 .BJ 缺上市日或行情表有码无 stocks 记录而 fail-closed。
	bf, err := db.BackfillStockMetaFromThsTickers()
	if err != nil {
		fuyaoLogFail("ticker-meta", err)
		return err
	}
	log.Printf("FUYAO_TICKER_META_OK day=%s rows=%d affected=%d pit_inserted=%d pit_list_filled=%d pit_skipped=%d",
		day, len(rows), n, bf.Inserted, bf.ListDateFilled, bf.Skipped)
	return nil
}

// ── 批次 A：index-members（官方行业/概念目录与成分按日落快照）──

func cmdHithinkSyncIndexMembers(client *data.HithinkClient, db *store.DB, dateF string, verifyByStock bool) error {
	ctx := context.Background()
	today := fuyaoTodayCompact()
	day := fuyaoNormDateCompact(dateF)
	if day == "" {
		day = today
	}
	failed := 0
	var firstErr error
	for _, tag := range []string{"industry", "cn_concept"} {
		var cat []data.HithinkIndexItem
		err := fuyaoSyncRetry(ctx, func() error {
			var err error
			cat, err = client.IndexCatalog(ctx, tag)
			return err
		})
		if err != nil {
			failed++
			if firstErr == nil {
				firstErr = err
			}
			log.Printf("FUYAO_MEMBERS_PARTIAL tag=%s stage=catalog err=%v", tag, err)
			continue
		}
		catRows := make([]store.ThsIndexCatalogRow, 0, len(cat))
		for _, it := range cat {
			if strings.TrimSpace(it.ThsCode) == "" {
				continue
			}
			catRows = append(catRows, store.ThsIndexCatalogRow{
				Day: day, ThsCode: it.ThsCode, Name: fuyaoStrPtr(it.Name), Tag: tag,
				FetchedDay: fuyaoStrPtr(today),
			})
		}
		if _, uerr := db.UpsertThsIndexCatalog(catRows); uerr != nil {
			failed++
			if firstErr == nil {
				firstErr = uerr
			}
			log.Printf("FUYAO_MEMBERS_PARTIAL tag=%s stage=catalog_write err=%v", tag, uerr)
			continue
		}
		memberRows := make([]store.ThsIndexMemberRow, 0, 4096)
		membersOK := 0
		for _, idx := range cat {
			if strings.TrimSpace(idx.ThsCode) == "" {
				continue
			}
			var cons []data.HithinkConstituentItem
			err := fuyaoSyncRetry(ctx, func() error {
				var err error
				cons, err = client.IndexConstituents(ctx, idx.ThsCode)
				return err
			})
			if err != nil {
				failed++
				if firstErr == nil {
					firstErr = err
				}
				log.Printf("FUYAO_MEMBERS_PARTIAL tag=%s index=%s stage=constituents err=%v", tag, idx.ThsCode, err)
				if errors.Is(err, data.ErrHithinkDailyLimited) || errors.Is(err, data.ErrHithinkAuth) || errors.Is(err, data.ErrHithinkForbidden) {
					break
				}
				continue
			}
			for _, it := range cons {
				if strings.TrimSpace(it.ThsCode) == "" {
					continue
				}
				memberRows = append(memberRows, store.ThsIndexMemberRow{
					Day: day, IndexCode: idx.ThsCode, IndexName: fuyaoStrPtr(idx.Name),
					Tag: fuyaoStrPtr(tag), StockCode: it.ThsCode, StockName: fuyaoStrPtr(it.Name),
					FetchedDay: fuyaoStrPtr(today),
				})
			}
			membersOK++
		}
		if verifyByStock && len(memberRows) > 0 {
			// 个股反查抽样校验（每批 <=100 只）：返回错误/空结果/多数缺失视为不可靠，
			// 整批丢弃该 tag 的成分写入（不拿半批结果覆盖当日快照）。
			seenStock := map[string]bool{}
			sample := make([]string, 0, 100)
			for _, r := range memberRows {
				if seenStock[r.StockCode] {
					continue
				}
				seenStock[r.StockCode] = true
				sample = append(sample, r.StockCode)
				if len(sample) >= 100 {
					break
				}
			}
			var got []data.HithinkStockMembership
			verr := fuyaoSyncRetry(ctx, func() error {
				var err error
				got, err = client.StockIndexMemberships(ctx, sample, tag)
				return err
			})
			if verr != nil {
				failed++
				if firstErr == nil {
					firstErr = verr
				}
				log.Printf("FUYAO_MEMBERS_PARTIAL tag=%s stage=by_stock err=%v discard_tag_members=1", tag, verr)
				if errors.Is(verr, data.ErrHithinkDailyLimited) {
					break
				}
				continue
			}
			gotSet := map[string]bool{}
			for _, g := range got {
				gotSet[g.ThsCode] = true
			}
			missing := 0
			for _, c := range sample {
				if !gotSet[c] {
					missing++
				}
			}
			log.Printf("FUYAO_MEMBERS_BY_STOCK tag=%s checked=%d missing=%d", tag, len(sample), missing)
			if len(got) == 0 || missing*2 > len(sample) {
				failed++
				log.Printf("FUYAO_MEMBERS_PARTIAL tag=%s stage=by_stock unreliable got=%d missing=%d discard_tag_members=1", tag, len(got), missing)
				continue
			}
		}
		if len(memberRows) > 0 {
			if _, _, uerr := persistIndexMemberSnapshot(db, memberRows, nil); uerr != nil {
				failed++
				if firstErr == nil {
					firstErr = uerr
				}
				log.Printf("FUYAO_MEMBERS_PARTIAL tag=%s stage=members_write err=%v", tag, uerr)
				continue
			}
		}
		log.Printf("FUYAO_MEMBERS_OK tag=%s day=%s catalog=%d indexes_ok=%d members=%d",
			tag, day, len(catRows), membersOK, len(memberRows))
	}
	if failed > 0 {
		err := fmt.Errorf("index-members 部分失败 failed=%d first=%v", failed, firstErr)
		fuyaoLogFail("index-members", err)
		return err
	}
	return nil
}

// persistIndexMemberSnapshot §5.16 指数成分历史保留：
//   - 快照按 (day,index_code,stock_code) 主键按日落库，重复同步同一日幂等，绝不覆盖/删除旧日快照；
//   - 供应商若同时给出显式历史区间（in_date/out_date/weight）才写 index_member_pit 规范表；
//     当前 index-members 接口仅返回 thscode/ticker/name（无历史进出日期），ranges=nil 表示
//     不伪造历史区间，历史可用性仍由 store.IndexMembersPIT 标记 degraded
//     （index_members_history_available=false）。
func persistIndexMemberSnapshot(db *store.DB, snapshot []store.ThsIndexMemberRow, ranges []store.IndexMember) (int64, int64, error) {
	nSnap, err := db.UpsertThsIndexMembers(snapshot)
	if err != nil {
		return nSnap, 0, err
	}
	if len(ranges) == 0 {
		return nSnap, 0, nil
	}
	nRange, err := db.UpsertIndexMemberPIT(ranges)
	return nSnap, nRange, err
}

// ── 批次 B：fin-statements（三大报表批量/单只降级）──

type fuyaoFinOpts struct {
	since       string
	codesFile   string
	period      string
	limit       int
	apiBatch    bool
	incremental bool
	fromRuntime bool
	codes       []string
	deadline    time.Time
}

// fuyaoFinReportDateVerified §9-1：report_date_ms 披露日语义已于 2026-12-26 用实响应核实——
// 600519.SH 2026Q3 report_date_ms=1793376000000（北京 2026-10-31）与公告列表三季报 date=2026-10-31
// 完全一致，2026Q1 report_date_ms（2026-04-25）与一季报公告日一致，且样本 report_date_ms 均严格晚于
// period_end_ms；000001.SZ 等批量样本亦满足披露日>期末。据此启用每日披露增量分支。
const fuyaoFinReportDateVerified = true

// fuyaoFinIncrementalWindowDays 最近披露窗口（自然日）：窗口内已披露报告重复拉取以吸收晚到/更正。
const fuyaoFinIncrementalWindowDays = 10

// fuyaoFinExpectedQuarterEnd 距今 >=45 天的最近季末 YYYYMMDD（该季报告应已入库的报告期末下界）。
func fuyaoFinExpectedQuarterEnd(today string) string {
	t, err := time.ParseInLocation("20060102", today, cntime.Loc)
	if err != nil {
		return ""
	}
	cands := []time.Time{
		time.Date(t.Year(), time.December, 31, 0, 0, 0, 0, cntime.Loc),
		time.Date(t.Year(), time.September, 30, 0, 0, 0, 0, cntime.Loc),
		time.Date(t.Year(), time.June, 30, 0, 0, 0, 0, cntime.Loc),
		time.Date(t.Year(), time.March, 31, 0, 0, 0, 0, cntime.Loc),
		time.Date(t.Year()-1, time.December, 31, 0, 0, 0, 0, cntime.Loc),
	}
	for _, q := range cands {
		if int(t.Sub(q).Hours()/24) >= 45 {
			return q.Format("20060102")
		}
	}
	return ""
}

// fuyaoFinIncrementalPick 从候选池挑出每日增量需重拉的票：未入库 / 最近披露在窗口内 /
// 最大报告期末早于应入库季末下界。纯函数，便于单测确定性验证。
func fuyaoFinIncrementalPick(codes []string, states map[string]store.ThsFinIncomeLatestState, today string) []string {
	recentCut := fuyaoAddDaysCompact(today, -fuyaoFinIncrementalWindowDays)
	expectedPE := fuyaoFinExpectedQuarterEnd(today)
	seen := map[string]bool{}
	out := make([]string, 0, len(codes))
	for _, c := range codes {
		c = fuyaoThsCode(c)
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		st, ok := states[c]
		need := !ok || st.MaxPeriodEnd == ""
		if !need && st.MaxReportDateMs > 0 {
			if rd := data.FuyaoDayFromMs(st.MaxReportDateMs); rd != "" && rd >= recentCut {
				need = true
			}
		}
		if !need && expectedPE != "" && st.MaxPeriodEnd < expectedPE {
			need = true
		}
		if need {
			out = append(out, c)
		}
	}
	sort.Strings(out)
	return out
}

func cmdHithinkSyncFinStatements(client *data.HithinkClient, db *store.DB, opts fuyaoFinOpts) error {
	if opts.incremental {
		if !fuyaoFinReportDateVerified {
			log.Printf("FUYAO_FIN_INCREMENT_DISABLED reason=report_date_ms_unverified")
			return nil
		}
		// §3.3 每日披露增量：候选池取 codesFile / from-runtime / ths_tickers，按已入库
		// 最新披露日与报告期末筛出缺口票重拉最近期（季度口径），缺库行幂等补齐。
		var cand []string
		switch {
		case strings.TrimSpace(opts.codesFile) != "":
			c, err := fuyaoReadCodesFile(opts.codesFile)
			if err != nil {
				fuyaoLogFail("fin-statements", err)
				return err
			}
			cand = c
		case opts.fromRuntime:
			c, err := fuyaoCodesFromRuntime()
			if err != nil {
				fuyaoLogFail("fin-statements", err)
				return err
			}
			cand = c
		default:
			c, err := db.ThsTickersTsCodes("a-share")
			if err != nil {
				fuyaoLogFail("fin-statements", err)
				return err
			}
			cand = c
		}
		rawCand := len(cand)
		if act, aerr := db.ThsTickersTsCodes("a-share"); aerr == nil {
			cand = fuyaoIntersectActiveCodes(cand, act)
		}
		if rawCand != len(cand) {
			log.Printf("FUYAO_FIN_POOL_FILTER raw=%d kept=%d", rawCand, len(cand))
		}
		states, serr := db.ThsFinIncomeLatestStates()
		if serr != nil {
			fuyaoLogFail("fin-statements", serr)
			return serr
		}
		picked := fuyaoFinIncrementalPick(cand, states, fuyaoTodayCompact())
		log.Printf("FUYAO_FIN_INCREMENT candidates=%d picked=%d window_days=%d", len(cand), len(picked), fuyaoFinIncrementalWindowDays)
		if len(picked) == 0 {
			log.Printf("FUYAO_FIN_OK incremental=1 codes=0 rows=0 (up-to-date)")
			return nil
		}
		opts.codes = picked
		opts.period = "quarterly"
		opts.limit = 4
		opts.since = ""
		opts.incremental = false
	}
	ctx := context.Background()
	period := strings.TrimSpace(opts.period)
	if period == "" {
		period = "annual"
	}
	if period != "annual" && period != "quarterly" {
		err := fmt.Errorf("fin-statements --period 仅支持 annual|quarterly，got=%q", period)
		fuyaoLogFail("fin-statements", err)
		return err
	}
	limit := opts.limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 20 {
		err := fmt.Errorf("fin-statements --limit 仅支持 1..20，got=%d", limit)
		fuyaoLogFail("fin-statements", err)
		return err
	}
	var codes []string
	if len(opts.codes) > 0 {
		codes = append(codes, opts.codes...)
	} else if strings.TrimSpace(opts.codesFile) != "" {
		c, err := fuyaoReadCodesFile(opts.codesFile)
		if err != nil {
			fuyaoLogFail("fin-statements", err)
			return err
		}
		for _, x := range c {
			codes = append(codes, fuyaoThsCode(x))
		}
	} else {
		c, err := db.ThsTickersTsCodes("a-share")
		if err != nil {
			fuyaoLogFail("fin-statements", err)
			return err
		}
		codes = c
	}
	if len(codes) == 0 {
		err := fmt.Errorf("fin-statements 代码池为空（既无 --codes-file 也无 ths_tickers a-share 行）")
		fuyaoLogFail("fin-statements", err)
		return err
	}
	since := fuyaoNormDateCompact(opts.since)
	today := fuyaoTodayCompact()
	kinds := []string{"income", "balance", "cashflow"}
	rowsTotal := 0
	failed := 0
	skippedInvalid := 0
	failedCodes := map[string]bool{}
	var firstErr error
	budgetStop := false
	for start := 0; start < len(codes); start += 10 {
		if !opts.deadline.IsZero() && !cntime.Now().Before(opts.deadline) {
			budgetStop = true
			log.Printf("FUYAO_FIN_BUDGET_STOP done_codes=%d total_codes=%d", start, len(codes))
			break
		}
		end := start + 10
		if end > len(codes) {
			end = len(codes)
		}
		batch := codes[start:end]
		for _, kind := range kinds {
			var groups []data.HithinkFinGroup
			if opts.apiBatch {
				var g []data.HithinkFinGroup
				err := fuyaoSyncRetry(ctx, func() error {
					var err error
					g, err = client.FinStatementsBatch(ctx, kind, batch, period, limit)
					return err
				})
				if err != nil {
					failed++
					if firstErr == nil {
						firstErr = err
					}
					for _, c := range batch {
						failedCodes[c] = true
					}
					log.Printf("FUYAO_SYNC_FAIL kind=fin-statements kind2=%s batch=%d-%d err=%v", kind, start, end, err)
					if errors.Is(err, data.ErrHithinkDailyLimited) {
						return err
					}
					continue
				}
				groups = g
			} else {
				for _, code := range batch {
					var st []data.HithinkFinStatement
					err := fuyaoSyncRetry(ctx, func() error {
						var err error
						st, err = client.FinStatementsSingle(ctx, kind, code, period, limit)
						return err
					})
					if err != nil {
						failed++
						if firstErr == nil {
							firstErr = err
						}
						failedCodes[code] = true
						log.Printf("FUYAO_SYNC_FAIL kind=fin-statements kind2=%s code=%s err=%v", kind, code, err)
						if errors.Is(err, data.ErrHithinkDailyLimited) {
							return err
						}
						continue
					}
					groups = append(groups, data.HithinkFinGroup{Thscode: code, Item: st})
				}
			}
			if kind == "income" {
				rows := make([]store.ThsFinIncomeRow, 0)
				for _, g := range groups {
					for _, st := range g.Item {
						pe := int64(0)
						if st.PeriodEndMs != nil {
							pe = *st.PeriodEndMs
						}
						periodEnd := data.FuyaoDayFromMs(pe)
						if periodEnd == "" {
							skippedInvalid++
							continue
						}
						if since != "" && periodEnd < since {
							continue
						}
						ts := g.Thscode
						if ts == "" {
							ts = st.Thscode
						}
						if ts == "" {
							skippedInvalid++
							continue
						}
						rows = append(rows, store.ThsFinIncomeRow{
							TsCode: ts, PeriodEnd: periodEnd, ReportDateMs: st.ReportDateMs,
							FiscalYear: st.FiscalYear, FiscalPeriod: st.FiscalPeriod, Period: st.Period,
							Currency: st.Currency, OperatingIncome: st.OperatingIncome,
							OperatingCosts: st.OperatingCosts, OperatingExpenses: st.OperatingExpenses,
							SalesFee: st.SalesFee, ManageFee: st.ManageFee,
							ResearchAndDevelopmentExpense: st.ResearchAndDevelopmentExpenses,
							OperatingProfit:               st.OperatingProfit, InterestExpenses: st.InterestExpenses,
							ProfitTotal: st.ProfitTotal, IncomeTaxExpense: st.IncomeTaxExpense,
							NetProfit: st.NetProfit, ParentHolderNetProfit: st.ParentHolderNetProfit,
							BasicEps: st.BasicEps, FetchedDay: fuyaoStrPtr(today),
						})
					}
				}
				if len(rows) > 0 {
					n, err := db.UpsertThsFinIncome(rows)
					if err != nil {
						failed++
						if firstErr == nil {
							firstErr = err
						}
						log.Printf("FUYAO_SYNC_FAIL kind=fin-statements kind2=income write err=%v", err)
					}
					rowsTotal += int(n)
				}
			} else if kind == "balance" {
				rows := make([]store.ThsFinBalanceRow, 0)
				for _, g := range groups {
					for _, st := range g.Item {
						pe := int64(0)
						if st.PeriodEndMs != nil {
							pe = *st.PeriodEndMs
						}
						periodEnd := data.FuyaoDayFromMs(pe)
						if periodEnd == "" {
							skippedInvalid++
							continue
						}
						if since != "" && periodEnd < since {
							continue
						}
						ts := g.Thscode
						if ts == "" {
							ts = st.Thscode
						}
						if ts == "" {
							skippedInvalid++
							continue
						}
						rows = append(rows, store.ThsFinBalanceRow{
							TsCode: ts, PeriodEnd: periodEnd, ReportDateMs: st.ReportDateMs,
							FiscalYear: st.FiscalYear, FiscalPeriod: st.FiscalPeriod, Period: st.Period,
							Currency: st.Currency, AssetsTotal: st.AssetsTotal,
							TotalCurrentAssets: st.TotalCurrentAssets, NonCurrentNetsTotal: st.NonCurrentNetsTotal,
							Cash: st.Cash, AccountsReceivable: st.AccountsReceivable,
							TotalDebt: st.TotalDebt, HolderEquityTotal: st.HolderEquityTotal,
							FetchedDay: fuyaoStrPtr(today),
						})
					}
				}
				if len(rows) > 0 {
					n, err := db.UpsertThsFinBalance(rows)
					if err != nil {
						failed++
						if firstErr == nil {
							firstErr = err
						}
						log.Printf("FUYAO_SYNC_FAIL kind=fin-statements kind2=balance write err=%v", err)
					}
					rowsTotal += int(n)
				}
			} else {
				rows := make([]store.ThsFinCashflowRow, 0)
				for _, g := range groups {
					for _, st := range g.Item {
						pe := int64(0)
						if st.PeriodEndMs != nil {
							pe = *st.PeriodEndMs
						}
						periodEnd := data.FuyaoDayFromMs(pe)
						if periodEnd == "" {
							skippedInvalid++
							continue
						}
						if since != "" && periodEnd < since {
							continue
						}
						ts := g.Thscode
						if ts == "" {
							ts = st.Thscode
						}
						if ts == "" {
							skippedInvalid++
							continue
						}
						rows = append(rows, store.ThsFinCashflowRow{
							TsCode: ts, PeriodEnd: periodEnd, ReportDateMs: st.ReportDateMs,
							FiscalYear: st.FiscalYear, FiscalPeriod: st.FiscalPeriod, Period: st.Period,
							Currency: st.Currency, ActCashFlowNet: st.ActCashFlowNet,
							InvestCashFlowNet: st.InvestCashFlowNet, FinancingCashFlowNet: st.FinancingCashFlowNet,
							PayFixedAssetsEtcCash:       st.PayFixedAssetsEtcCash,
							PayDividendsProfitsInterest: st.PayDividendsProfitsInterestCash,
							CashEquivalentsNetAddition:  st.CashEquivalentsNetAddition,
							FetchedDay:                  fuyaoStrPtr(today),
						})
					}
				}
				if len(rows) > 0 {
					n, err := db.UpsertThsFinCashflow(rows)
					if err != nil {
						failed++
						if firstErr == nil {
							firstErr = err
						}
						log.Printf("FUYAO_SYNC_FAIL kind=fin-statements kind2=cashflow write err=%v", err)
					}
					rowsTotal += int(n)
				}
			}
		}
	}
	if len(failedCodes) > 0 {
		// 断点文件：仅写代码清单，落临时目录，不进仓库、不含密钥。
		p := filepath.Join(os.TempDir(), "fuyao_fin_fail_"+today+".txt")
		fl := make([]string, 0, len(failedCodes))
		for c := range failedCodes {
			fl = append(fl, c)
		}
		sort.Strings(fl)
		_ = os.WriteFile(p, []byte(strings.Join(fl, "\n")+"\n"), 0o600)
		log.Printf("FUYAO_FIN_CHECKPOINT path=%s failed_codes=%d", p, len(fl))
	}
	if failed > 0 && !budgetStop {
		err := fmt.Errorf("fin-statements 降级：入库 %d 行，失败 %d 批/次，非法期跳过 %d（首例：%v）",
			rowsTotal, failed, skippedInvalid, firstErr)
		fuyaoLogFail("fin-statements", err)
		return err
	}
	log.Printf("FUYAO_FIN_OK codes=%d rows=%d skipped_invalid=%d period=%s limit=%d api_batch=%v budget_stop=%v",
		len(codes), rowsTotal, skippedInvalid, period, limit, opts.apiBatch, budgetStop)
	return nil
}

// ── 批次 B：news-notice（仅池内公告/快讯；不默认全市场）──

type fuyaoNewsOpts struct {
	since       string
	codesFile   string
	fromRuntime bool
	withDetail  bool
	deadline    time.Time
}

// fuyaoNewsResolveCodes 解析公告/快讯代码池：仅允许 --codes-file 或 --from-runtime，
// 两源都为空立即失败（禁止默认全市场），返回归一后的 6 位 thscode 并集（去重排序）。
func fuyaoNewsResolveCodes(opts fuyaoNewsOpts) ([]string, error) {
	var bare []string
	if strings.TrimSpace(opts.codesFile) != "" {
		c, err := fuyaoReadCodesFile(opts.codesFile)
		if err != nil {
			return nil, err
		}
		bare = c
	} else if opts.fromRuntime {
		c, err := fuyaoCodesFromRuntime()
		if err != nil {
			return nil, err
		}
		bare = c
	}
	if len(bare) == 0 {
		return nil, fmt.Errorf("news-notice 无代码池（必须 --codes-file 或 --from-runtime；禁止默认全市场）")
	}
	// 归一为 thscode 去重排序（固定顺序）。
	seen := map[string]bool{}
	var out []string
	for _, c := range bare {
		t := fuyaoThsCode(c)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	sort.Strings(out)
	return out, nil
}

// fuyaoNewsKey 日表/风险表聚合键（北京日 + thscode）。
type fuyaoNewsKey struct{ day, code string }

// fuyaoNewsAccum 按 (北京日, thscode) 聚合公告/快讯计数与负向风险分。
type fuyaoNewsAccum struct {
	noticeCnt int64
	flashCnt  int64
	negCnt    int64
	hasNotice bool
	hasFlash  bool
	riskAbs   float64
	riskSrc   string
	riskModel *string
}

func (a *fuyaoNewsAccum) addRisk(sc fuyaoNewsScore) {
	if sc.AbsScore <= 0 {
		return
	}
	if sc.AbsScore > a.riskAbs ||
		(sc.AbsScore == a.riskAbs && sc.Src == "llm" && a.riskSrc != "llm") {
		a.riskAbs = sc.AbsScore
		a.riskSrc = sc.Src
		a.riskModel = sc.ModelVersion
	}
}

// fuyaoTruncRunes 按 rune 截断（避免切断 UTF-8 多字节字符）。
func fuyaoTruncRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// fuyaoNoticeBody 拼接公告标题与详情 summary 文本供评分（不落库原文）。
func fuyaoNoticeBody(det *data.HithinkNoticeDetail, title string) string {
	parts := []string{title}
	if det != nil && len(det.Summary) > 0 && string(det.Summary) != "null" {
		var s struct {
			NoticeType *string `json:"notice_type"`
			Items      []struct {
				Title   *string `json:"title"`
				Content *string `json:"content"`
			} `json:"items"`
		}
		if err := json.Unmarshal(det.Summary, &s); err == nil {
			for _, it := range s.Items {
				if it.Title != nil {
					parts = append(parts, *it.Title)
				}
				if it.Content != nil {
					parts = append(parts, fuyaoTruncRunes(*it.Content, 600))
				}
			}
		}
	}
	return fuyaoTruncRunes(strings.Join(parts, " "), 1200)
}

// fuyaoAddDaysCompact 北京日历加减天数（YYYYMMDD）；非法输入原样返回。
func fuyaoAddDaysCompact(day string, delta int) string {
	t, err := time.ParseInLocation("20060102", day, cntime.Loc)
	if err != nil {
		return day
	}
	return t.AddDate(0, 0, delta).Format("20060102")
}

// fuyaoCollectTagStrings 递归收集快讯 tags 里的字符串/数字值（id/name/ticker/thscode 等）。
func fuyaoCollectTagStrings(raw json.RawMessage, out *[]string) {
	var v interface{}
	if err := json.Unmarshal(raw, &v); err != nil {
		return
	}
	var walk func(x interface{})
	walk = func(x interface{}) {
		switch t := x.(type) {
		case string:
			*out = append(*out, t)
		case float64:
			*out = append(*out, strconv.FormatInt(int64(t), 10))
		case []interface{}:
			for _, e := range t {
				walk(e)
			}
		case map[string]interface{}:
			for _, e := range t {
				walk(e)
			}
		}
	}
	walk(v)
}

// fuyaoFlashStockCodes 快讯归属：先认上游 tags 中的代码/池内名称映射；tags 仅栏目名时按标题显式代码或「名称：」精确前缀兜底。
func fuyaoFlashStockCodes(item data.HithinkFlashItem, poolByBare, nameToCode map[string]string) []string {
	var vals []string
	for _, raw := range item.Tags {
		fuyaoCollectTagStrings(raw, &vals)
	}
	set := map[string]bool{}
	for _, s := range vals {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		bare := fuyaoBareCode(s)
		if len(bare) == 6 {
			if code, ok := poolByBare[bare]; ok {
				set[code] = true
			}
		}
		if code, ok := nameToCode[s]; ok {
			set[code] = true
		}
	}
	// §3.4 固定归属规则补充：实响应 tags 仅栏目名（A股/公告等，不含个股），无法归属时按标题
	// 显式 6位.SH/SZ 代码或「名称：」/「【名称】」精确前缀匹配池内唯一名称；绝不模糊匹配正文。
	if len(set) == 0 {
		title := ""
		if item.Title != nil {
			title = strings.TrimSpace(*item.Title)
		}
		for i := 0; i+9 <= len(title); i++ {
			sub := title[i : i+9]
			if sub[6] == '.' && (sub[7] == 'S' || sub[7] == 's') &&
				(sub[8] == 'H' || sub[8] == 'h' || sub[8] == 'Z' || sub[8] == 'z') {
				bare := sub[:6]
				allDigit := true
				for j := 0; j < 6; j++ {
					if bare[j] < '0' || bare[j] > '9' {
						allDigit = false
						break
					}
				}
				if allDigit {
					if code, ok := poolByBare[bare]; ok {
						set[code] = true
					}
				}
			}
		}
		head := ""
		if idx := strings.IndexAny(title, "：:"); idx > 0 {
			head = strings.TrimSpace(title[:idx])
		} else if strings.HasPrefix(title, "【") {
			if end := strings.Index(title, "】"); end > len("【") {
				head = strings.TrimSpace(title[len("【"):end])
			}
		}
		if head != "" {
			if code, ok := nameToCode[head]; ok {
				set[code] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for c := range set {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// fuyaoFetchTimeline 个股分时新闻：offset 原样续传，按 items[].id 去重，只保留 [since, today]。
func fuyaoFetchTimeline(ctx context.Context, client *data.HithinkClient, code, since, today string) ([]data.HithinkTimelineItem, error) {
	out := make([]data.HithinkTimelineItem, 0)
	seen := map[string]bool{}
	offset := "first"
	for page := 0; page < 20; page++ {
		var resp *data.HithinkTimelineResp
		err := fuyaoSyncRetry(ctx, func() error {
			var err error
			resp, err = client.StockNewsTimeline(ctx, code, offset, 100)
			return err
		})
		if err != nil {
			return out, err
		}
		if resp == nil || len(resp.Items) == 0 {
			break
		}
		older := false
		for _, it := range resp.Items {
			day := ""
			if it.PublishTimeMs != nil {
				day = data.FuyaoDayFromMs(*it.PublishTimeMs)
			}
			if day != "" && (day < since || day > today) {
				if day < since {
					older = true
				}
				continue
			}
			key := strings.TrimSpace(it.ID)
			if key == "" {
				key = fmt.Sprintf("%v|%v", it.Title, it.PublishTimeMs)
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, it)
		}
		next := strings.TrimSpace(string(resp.Offset))
		if !resp.HasMore || older || next == "" || next == offset || next == "first" {
			break
		}
		offset = next
	}
	return out, nil
}

// fuyaoFetchAnomaly 个股异动解读：按 1–3 天窗口分段（日频增量限最近 3 天，避免大窗口请求）。
func fuyaoFetchAnomaly(ctx context.Context, client *data.HithinkClient, code, since, today string) ([]data.HithinkAnomalyAnalysisItem, error) {
	out := make([]data.HithinkAnomalyAnalysisItem, 0)
	if today == "" {
		return out, nil
	}
	end := today
	begin := since
	if begin == "" || begin > end {
		begin = end
	}
	if minBegin := fuyaoAddDaysCompact(end, -2); begin < minBegin {
		begin = minBegin
	}
	seen := map[string]bool{}
	cur := begin
	for cur <= end {
		chunkEnd := fuyaoAddDaysCompact(cur, 2)
		if chunkEnd > end {
			chunkEnd = end
		}
		var items []data.HithinkAnomalyAnalysisItem
		err := fuyaoSyncRetry(ctx, func() error {
			var err error
			items, _, err = client.NewsAnomalyAnalysis(ctx,
				fuyaoCompactToDash(cur), fuyaoCompactToDash(chunkEnd), code)
			return err
		})
		if err != nil {
			return out, err
		}
		for _, it := range items {
			key := strings.TrimSpace(it.AnalysisID)
			if key == "" {
				key = fmt.Sprintf("%v|%v", it.TagCode, it.CreateTime)
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, it)
		}
		if chunkEnd >= end {
			break
		}
		cur = fuyaoAddDaysCompact(chunkEnd, 1)
	}
	return out, nil
}

// cmdHithinkSyncNewsNotice 同步池内公告/快讯/个股分时/异动并聚合为日表与研究明细：
// 公告按 next_ctime 游标翻页，快讯按 seq 游标翻页；日限流 ErrHithinkDailyLimited 立即中止返回。
// 聚合口径（§FUYAO-NEWS）：
//   - ths_notice / ths_flash 原样落库；
//   - ths_stock_news_daily 仅统计公告（notice_day=day）与快讯（create_time_ms 北京日=day，
//     归属只认上游 tags 的代码/池内名称映射；无法归属不硬塞），无条目绝不写行；
//   - ths_stock_news_risk 由评分器（LLM 优先，规则降级）对负向条目产出，src/model_version 必填；
//   - ths_stock_news_detail 存当日个股分时新闻与异动解读快照（只作研究/明细，不进 precalc）。
func cmdHithinkSyncNewsNotice(client *data.HithinkClient, db *store.DB, opts fuyaoNewsOpts) error {
	ctx := context.Background()
	codes, err := fuyaoNewsResolveCodes(opts)
	if err != nil {
		fuyaoLogFail("news-notice", err)
		return err
	}
	rawNewsCodes := len(codes)
	if act, aerr := db.ThsTickersTsCodes("a-share"); aerr == nil {
		codes = fuyaoIntersectActiveCodes(codes, act)
	}
	if rawNewsCodes != len(codes) {
		log.Printf("FUYAO_NEWS_POOL_FILTER raw=%d kept=%d", rawNewsCodes, len(codes))
	}
	today := fuyaoTodayCompact()
	since := fuyaoNormDateCompact(opts.since)
	if since == "" {
		since = today
	}
	nowMs := cntime.Now().UnixMilli()
	failed := 0
	noticeN, flashN := 0, 0
	var firstErr error
	scorer := newFuyaoNewsScorer()
	defer scorer.logSrcStats()
	acc := map[fuyaoNewsKey]*fuyaoNewsAccum{}
	getAcc := func(day, code string) *fuyaoNewsAccum {
		k := fuyaoNewsKey{day: day, code: code}
		a := acc[k]
		if a == nil {
			a = &fuyaoNewsAccum{}
			acc[k] = a
		}
		return a
	}
	poolByBare := make(map[string]string, len(codes))
	for _, code := range codes {
		if bare := fuyaoBareCode(code); len(bare) == 6 {
			poolByBare[bare] = code
		}
	}
	nameToCode := map[string]string{}
	if names, nerr := db.ThsTickerNames(); nerr == nil {
		nameCounts := map[string]int{}
		for bare, name := range names {
			nm := strings.TrimSpace(name)
			if _, ok := poolByBare[bare]; ok && nm != "" {
				nameCounts[nm]++
			}
		}
		for bare, name := range names {
			nm := strings.TrimSpace(name)
			if code, ok := poolByBare[bare]; ok && nm != "" && nameCounts[nm] == 1 {
				nameToCode[nm] = code
			}
		}
	}

	// 1) 公告：逐票按 next_ctime 游标翻到早于 since 为止。
	// 已落库 detail_json 近 10 天窗口内直接复用，重跑/盘前补缺口不重复请求 NoticeDetail。
	detailCache := map[string]string{}
	cacheSince := fuyaoAddDaysCompact(since, -10)
	if cached, cerr := db.ThsNoticeDetailCache(cacheSince); cerr == nil {
		detailCache = cached
	} else {
		log.Printf("FUYAO_NEWS_DETAIL_CACHE_MISS_WARN err=%v", cerr)
	}
	budgetStop := false
	for _, code := range codes {
		if !opts.deadline.IsZero() && !cntime.Now().Before(opts.deadline) {
			budgetStop = true
			log.Printf("FUYAO_NEWS_BUDGET_STOP stage=notice")
			break
		}
		ctime := "0"
		page := 0
		stop := false
		for page < 500 && !stop && !budgetStop {
			if !opts.deadline.IsZero() && !cntime.Now().Before(opts.deadline) {
				budgetStop = true
				log.Printf("FUYAO_NEWS_BUDGET_STOP stage=notice_page")
				break
			}
			page++
			var resp *data.HithinkNoticeList
			err := fuyaoSyncRetry(ctx, func() error {
				var err error
				resp, err = client.NoticeList(ctx, code, ctime, 20)
				return err
			})
			if err != nil {
				failed++
				if firstErr == nil {
					firstErr = err
				}
				log.Printf("FUYAO_SYNC_FAIL kind=news-notice stage=notice code=%s err=%v", code, err)
				if errors.Is(err, data.ErrHithinkDailyLimited) {
					return err
				}
				break
			}
			if resp == nil || len(resp.Items) == 0 {
				break
			}
			rows := make([]store.ThsNoticeRow, 0, len(resp.Items))
			for _, it := range resp.Items {
				seq := strings.TrimSpace(string(it.Seq))
				if seq == "" {
					continue
				}
				var dateStr, noticeDay *string
				if it.Date != nil && strings.TrimSpace(*it.Date) != "" {
					d := strings.TrimSpace(*it.Date)
					dateStr = &d
					nd := fuyaoNormDateCompact(d)
					if nd != "" {
						noticeDay = &nd
					}
				} else if it.Time != nil && len(strings.TrimSpace(*it.Time)) >= 10 {
					d := strings.TrimSpace(*it.Time)[:10]
					dateStr = &d
					nd := fuyaoNormDateCompact(d)
					if nd != "" {
						noticeDay = &nd
					}
				}
				if noticeDay != nil && *noticeDay < since {
					stop = true
					continue
				}
				if noticeDay != nil && *noticeDay > today {
					continue // 未来披露日不提前处理（PIT 纪律）
				}
				var detailJSON, interpJSON *string
				var det *data.HithinkNoticeDetail
				var d *data.HithinkNoticeDetail
				var derr error
				if cj, ok := detailCache[seq]; ok && cj != "" {
					var cd data.HithinkNoticeDetail
					if jerr := json.Unmarshal([]byte(cj), &cd); jerr == nil {
						d = &cd
					}
				}
				if d == nil {
					derr = fuyaoSyncRetry(ctx, func() error {
						var err error
						d, err = client.NoticeDetail(ctx, seq)
						return err
					})
				}
				if derr != nil {
					failed++
					if firstErr == nil {
						firstErr = derr
					}
					log.Printf("FUYAO_SYNC_FAIL kind=news-notice stage=notice_detail seq=%s err=%v", seq, derr)
					if errors.Is(derr, data.ErrHithinkDailyLimited) {
						return derr
					}
				} else if d != nil {
					det = d
					if b, e := json.Marshal(d); e == nil {
						s := string(b)
						detailJSON = &s
						detailCache[seq] = s
					}
					if len(d.MonthlyInterpretation) > 0 && string(d.MonthlyInterpretation) != "null" {
						s := string(d.MonthlyInterpretation)
						interpJSON = &s
					}
				}
				title := ""
				if it.Title != nil {
					title = *it.Title
				}
				rows = append(rows, store.ThsNoticeRow{
					TsCode: fuyaoStrPtr(code), Seq: seq, Date: dateStr, NoticeDay: noticeDay,
					Title: it.Title, NoteType: it.NoteType, PcURL: it.PcURL,
					FetchedDay: fuyaoStrPtr(today), DetailJSON: detailJSON, InterpretationJSON: interpJSON,
				})
				if noticeDay != nil {
					a := getAcc(*noticeDay, code)
					a.hasNotice = true
					a.noticeCnt++
					sc := scorer.Score("notice:"+seq, title, fuyaoNoticeBody(det, title))
					if sc.Neg {
						a.negCnt++
					}
					a.addRisk(sc)
				}
			}
			if len(rows) > 0 {
				n, uerr := db.UpsertThsNotice(rows)
				if uerr != nil {
					failed++
					if firstErr == nil {
						firstErr = uerr
					}
					log.Printf("FUYAO_SYNC_FAIL kind=news-notice stage=notice_write code=%s err=%v", code, uerr)
				}
				noticeN += int(n)
			}
			next := strings.TrimSpace(string(resp.NextCtime))
			if next == "" || next == ctime || next == "0" {
				break
			}
			ctime = next
		}
	}

	// 2) 快讯：默认抓 21103/34843/21111；按末条 seq 续翻到早于 since。
	seenFlash := map[string]bool{}
	for _, tag := range []string{"21103", "34843", "21111"} {
		if budgetStop {
			break
		}
		if !opts.deadline.IsZero() && !cntime.Now().Before(opts.deadline) {
			budgetStop = true
			log.Printf("FUYAO_NEWS_BUDGET_STOP stage=flash")
			break
		}
		seq := "0"
		page := 0
		stop := false
		for page < 500 && !stop && !budgetStop {
			if !opts.deadline.IsZero() && !cntime.Now().Before(opts.deadline) {
				budgetStop = true
				log.Printf("FUYAO_NEWS_BUDGET_STOP stage=flash_page tag=%s", tag)
				break
			}
			page++
			prevSeq := seq
			var items []data.HithinkFlashItem
			err := fuyaoSyncRetry(ctx, func() error {
				var err error
				items, err = client.FlashList(ctx, tag, seq)
				return err
			})
			if err != nil {
				failed++
				if firstErr == nil {
					firstErr = err
				}
				log.Printf("FUYAO_SYNC_FAIL kind=news-notice stage=flash tag=%s err=%v", tag, err)
				if errors.Is(err, data.ErrHithinkDailyLimited) {
					return err
				}
				break
			}
			if len(items) == 0 {
				break
			}
			rows := make([]store.ThsFlashRow, 0, len(items))
			for _, it := range items {
				id := strings.TrimSpace(it.ID)
				if id == "" {
					continue
				}
				createDay := ""
				if it.CreateTimeMs != nil {
					createDay = data.FuyaoDayFromMs(*it.CreateTimeMs)
				}
				if createDay != "" && createDay < since {
					stop = true
					continue
				}
				// 更新游标为末条 seq（即使该条因旧被跳过）
				if s := strings.TrimSpace(string(it.Seq)); s != "" {
					seq = s
				}
				if createDay == "" || createDay > today {
					continue
				}
				if it.CreateTimeMs != nil && *it.CreateTimeMs > nowMs {
					continue // 未到披露时点不提前处理
				}
				var seqPtr, tagPtr *string
				if s := strings.TrimSpace(string(it.Seq)); s != "" {
					seqPtr = &s
				}
				tagVal := strings.TrimSpace(string(it.TagID))
				if tagVal == "" {
					tagVal = tag
				}
				tagPtr = &tagVal
				var tagsJSON *string
				if len(it.Tags) > 0 {
					if b, e := json.Marshal(it.Tags); e == nil {
						s := string(b)
						tagsJSON = &s
					}
				}
				rows = append(rows, store.ThsFlashRow{
					ID: it.ID, Seq: seqPtr, TagID: tagPtr, Title: it.Title, Summary: it.Summary,
					EncodedURL: it.EncodedURL, TagsJSON: tagsJSON, CreateTimeMs: it.CreateTimeMs,
					UpdateTimeMs: it.UpdateTimeMs, FetchedDay: fuyaoStrPtr(today),
				})
				if seenFlash[id] {
					continue
				}
				seenFlash[id] = true
				codesHit := fuyaoFlashStockCodes(it, poolByBare, nameToCode)
				if len(codesHit) == 0 {
					continue // 无法归属不硬塞
				}
				title := ""
				if it.Title != nil {
					title = *it.Title
				}
				body := ""
				if it.Summary != nil {
					body = *it.Summary
				}
				sc := scorer.Score("flash:"+id, title, body)
				for _, c := range codesHit {
					a := getAcc(createDay, c)
					a.hasFlash = true
					a.flashCnt++
					if sc.Neg {
						a.negCnt++
					}
					a.addRisk(sc)
				}
			}
			if len(rows) > 0 {
				n, uerr := db.UpsertThsFlash(rows)
				if uerr != nil {
					failed++
					if firstErr == nil {
						firstErr = uerr
					}
					log.Printf("FUYAO_SYNC_FAIL kind=news-notice stage=flash_write tag=%s err=%v", tag, uerr)
				}
				flashN += int(n)
			}
			if seq == "0" || seq == prevSeq {
				// seq 未推进说明上游游标卡住（或重复首页），防呆退出避免空转满 500 页。
				break
			}
		}
	}

	// 3) 个股分时新闻 + 异动解读 → ths_stock_news_detail（研究明细，可选；--with-detail 才抓，
	// 默认关以避免每只池票多两次请求拖垮盘前超时预算与配额；§3.4 标注该表为可选研究明细）。
	detailRows := make([]store.ThsStockNewsDetailRow, 0, len(codes))
	if opts.withDetail {
		for _, code := range codes {
			if !opts.deadline.IsZero() && !cntime.Now().Before(opts.deadline) {
				budgetStop = true
				log.Printf("FUYAO_NEWS_BUDGET_STOP stage=detail")
				break
			}
			tl, terr := fuyaoFetchTimeline(ctx, client, code, since, today)
			if terr != nil {
				failed++
				if firstErr == nil {
					firstErr = terr
				}
				log.Printf("FUYAO_SYNC_FAIL kind=news-notice stage=timeline code=%s err=%v", code, terr)
				if errors.Is(terr, data.ErrHithinkDailyLimited) {
					return terr
				}
			}
			an, aerr := fuyaoFetchAnomaly(ctx, client, code, since, today)
			if aerr != nil {
				failed++
				if firstErr == nil {
					firstErr = aerr
				}
				log.Printf("FUYAO_SYNC_FAIL kind=news-notice stage=anomaly code=%s err=%v", code, aerr)
				if errors.Is(aerr, data.ErrHithinkDailyLimited) {
					return aerr
				}
			}
			if len(tl) == 0 && len(an) == 0 {
				continue
			}
			row := store.ThsStockNewsDetailRow{Day: today, TsCode: code, FetchedDay: fuyaoStrPtr(today)}
			if len(tl) > 0 {
				if b, e := json.Marshal(tl); e == nil {
					s := string(b)
					row.TimelineJSON = &s
				}
			}
			if len(an) > 0 {
				if b, e := json.Marshal(an); e == nil {
					s := string(b)
					row.AnomalyJSON = &s
				}
			}
			detailRows = append(detailRows, row)
		}
	}
	if len(detailRows) > 0 {
		if _, uerr := db.UpsertThsStockNewsDetail(detailRows); uerr != nil {
			failed++
			if firstErr == nil {
				firstErr = uerr
			}
			log.Printf("FUYAO_SYNC_FAIL kind=news-notice stage=detail_write err=%v", uerr)
		}
	}

	// 4) 聚合写日表与风险分表（按 (day, ts_code) 一次写入；无条目绝不写行）。
	keys := make([]fuyaoNewsKey, 0, len(acc))
	for k := range acc {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].day != keys[j].day {
			return keys[i].day < keys[j].day
		}
		return keys[i].code < keys[j].code
	})
	daily := make([]store.ThsStockNewsDailyRow, 0, len(keys))
	risk := make([]store.ThsStockNewsRiskRow, 0, len(keys))
	for _, k := range keys {
		a := acc[k]
		row := store.ThsStockNewsDailyRow{Day: k.day, TsCode: k.code}
		srcParts := make([]string, 0, 2)
		if a.hasNotice {
			v := a.noticeCnt
			row.NoticeCnt = &v
			srcParts = append(srcParts, "notice")
		}
		if a.hasFlash {
			v := a.flashCnt
			row.FlashCnt = &v
			srcParts = append(srcParts, "flash")
		}
		if len(srcParts) == 0 {
			continue
		}
		neg := a.negCnt
		row.NegCnt = &neg
		row.Src = fuyaoStrPtr(strings.Join(srcParts, "+"))
		daily = append(daily, row)
		if a.riskAbs > 0 && a.riskSrc != "" {
			risk = append(risk, store.ThsStockNewsRiskRow{
				Day: k.day, TsCode: k.code, AbsScore: a.riskAbs, Src: a.riskSrc,
				ModelVersion: a.riskModel, FetchedDay: today,
			})
		}
	}
	if len(daily) > 0 {
		if _, uerr := db.UpsertThsStockNewsDaily(daily); uerr != nil {
			failed++
			if firstErr == nil {
				firstErr = uerr
			}
			log.Printf("FUYAO_SYNC_FAIL kind=news-notice stage=daily_write err=%v", uerr)
		}
	}
	if len(risk) > 0 {
		if _, uerr := db.UpsertThsStockNewsRisk(risk); uerr != nil {
			failed++
			if firstErr == nil {
				firstErr = uerr
			}
			log.Printf("FUYAO_SYNC_FAIL kind=news-notice stage=risk_write err=%v", uerr)
		}
	}
	if failed > 0 && !budgetStop {
		err := fmt.Errorf("news-notice 降级：codes=%d notice=%d flash=%d daily=%d risk=%d detail=%d failed=%d（首例：%v）",
			len(codes), noticeN, flashN, len(daily), len(risk), len(detailRows), failed, firstErr)
		fuyaoLogFail("news-notice", err)
		return err
	}
	log.Printf("FUYAO_NEWS_OK codes=%d notice=%d flash=%d daily=%d risk=%d detail=%d since=%s budget_stop=%v",
		len(codes), noticeN, flashN, len(daily), len(risk), len(detailRows), since, budgetStop)
	return nil
}

type fuyaoAuctionOpts struct {
	dateF     string
	codesFile string
}

// cmdHithinkSyncAuctionResearch 同步集合竞价研究数据：仅写 ths_auction_research /
// ths_auction_benchmark 两张研究表，不写 precalc / 风险名单 / params / 运行态文件。
func cmdHithinkSyncAuctionResearch(client *data.HithinkClient, db *store.DB, opts fuyaoAuctionOpts) error {
	ctx := context.Background()
	today := fuyaoTodayCompact()
	day := fuyaoNormDateCompact(opts.dateF)
	if day == "" {
		day = today
	}
	dateDash := fuyaoCompactToDash(day)
	var codes []string
	if strings.TrimSpace(opts.codesFile) != "" {
		c, err := fuyaoReadCodesFile(opts.codesFile)
		if err != nil {
			fuyaoLogFail("auction-research", err)
			return err
		}
		for _, x := range c {
			codes = append(codes, fuyaoThsCode(x))
		}
		if len(codes) > 50 {
			codes = codes[:50]
		}
	}
	failed := 0
	stored := 0
	var firstErr error
	page := 1
	for page <= 200 {
		var resp *data.HithinkAuctionOpportunitiesResp
		err := fuyaoSyncRetry(ctx, func() error {
			var err error
			resp, err = client.AuctionStockOpportunities(ctx, data.AuctionOpportunitiesOpts{
				Date: dateDash, Thscodes: codes, Page: page, Size: 20,
			})
			return err
		})
		if err != nil {
			failed++
			if firstErr == nil {
				firstErr = err
			}
			log.Printf("FUYAO_SYNC_FAIL kind=auction-research stage=opportunities page=%d err=%v", page, err)
			if errors.Is(err, data.ErrHithinkDailyLimited) {
				return err
			}
			break
		}
		if resp == nil || len(resp.Item) == 0 {
			break
		}
		rows := make([]store.ThsAuctionResearchRow, 0, len(resp.Item))
		for _, it := range resp.Item {
			if strings.TrimSpace(it.Thscode) == "" || strings.TrimSpace(it.WarnType) == "" || it.WarnTimestamp == nil {
				continue
			}
			rows = append(rows, store.ThsAuctionResearchRow{
				Day: day, TsCode: it.Thscode, WarnType: it.WarnType, WarnName: it.WarnName,
				WarnTimestamp: *it.WarnTimestamp, BidPrice: it.BidPrice, BidChangeRatio: it.BidChangeRatio,
				BidAmount: it.BidAmount, PreviousAmount: it.PreviousAmount, BidVolume: it.BidVolume,
				PreviousVolume: it.PreviousVolume, Explain: it.Explain, Grade: it.Grade,
				RelatedBlock: it.RelatedBlock, FetchedDay: fuyaoStrPtr(today),
			})
		}
		if len(rows) > 0 {
			n, uerr := db.UpsertThsAuctionResearch(rows)
			if uerr != nil {
				failed++
				if firstErr == nil {
					firstErr = uerr
				}
				log.Printf("FUYAO_SYNC_FAIL kind=auction-research stage=opportunities_write page=%d err=%v", page, uerr)
			} else {
				stored += int(n)
			}
		}
		if resp.Pagination == nil || resp.Pagination.HasNext == nil || !*resp.Pagination.HasNext {
			break
		}
		page++
	}
	var bench *data.HithinkAuctionBenchmarkResp
	err := fuyaoSyncRetry(ctx, func() error {
		var err error
		bench, err = client.AuctionShortTermBenchmark(ctx, dateDash)
		return err
	})
	if err != nil {
		failed++
		if firstErr == nil {
			firstErr = err
		}
		log.Printf("FUYAO_SYNC_FAIL kind=auction-research stage=benchmark err=%v", err)
	} else if bench != nil && len(bench.Item) > 0 {
		bDay := fuyaoNormDateCompact(derefStr(bench.Date))
		if bDay == "" {
			bDay = day
		}
		rows := make([]store.ThsAuctionBenchmarkRow, 0, len(bench.Item))
		for _, it := range bench.Item {
			if strings.TrimSpace(it.Thscode) == "" {
				continue
			}
			var tagsJSON *string
			if len(it.Tags) > 0 {
				if b, e := json.Marshal(it.Tags); e == nil {
					s := string(b)
					tagsJSON = &s
				}
			}
			rows = append(rows, store.ThsAuctionBenchmarkRow{
				Day: bDay, TsCode: it.Thscode, AuctionPct: it.AuctionPct,
				TagsJSON: tagsJSON, DateMs: bench.DateMs, FetchedDay: fuyaoStrPtr(today),
			})
		}
		if len(rows) > 0 {
			n, uerr := db.UpsertThsAuctionBenchmark(rows)
			if uerr != nil {
				failed++
				if firstErr == nil {
					firstErr = uerr
				}
				log.Printf("FUYAO_SYNC_FAIL kind=auction-research stage=benchmark_write err=%v", uerr)
			} else {
				stored += int(n)
			}
		}
	}
	if failed > 0 {
		err := fmt.Errorf("auction-research 降级：rows=%d failed=%d（首例：%v）", stored, failed, firstErr)
		fuyaoLogFail("auction-research", err)
		return err
	}
	log.Printf("FUYAO_AUCTION_RESEARCH_OK day=%s rows=%d (research only)", day, stored)
	return nil
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ── 组合 kind：fuyao-eod / fuyao-premarket ──

type fuyaoCombinedOpts struct {
	codesFile   string
	fromRuntime bool
	withDetail  bool
}

// fuyaoIsTradingDay 判断目标紧凑日期（YYYYMMDD）是否在官方交易日历中（走 fuyaoSyncRetry 退避）。
func fuyaoIsTradingDay(ctx context.Context, client *data.HithinkClient, day string) (bool, error) {
	var cal []data.HithinkCalendarDay
	err := fuyaoSyncRetry(ctx, func() error {
		var err error
		cal, err = client.TradingDays()
		return err
	})
	if err != nil {
		return false, err
	}
	want := fuyaoNormDateCompact(day)
	for _, c := range cal {
		if fuyaoNormDateCompact(c.Date) == want {
			return true, nil
		}
	}
	return false, nil
}

// fuyaoPrevTradingDay 取北京时间今日之前最近交易日（交易日历失败时回落到前一日）。
func fuyaoPrevTradingDay(client *data.HithinkClient) string {
	today := fuyaoTodayCompact()
	var cal []data.HithinkCalendarDay
	err := fuyaoSyncRetry(context.Background(), func() error {
		var err error
		cal, err = client.TradingDays()
		return err
	})
	if err == nil {
		best := ""
		for _, c := range cal {
			d := fuyaoNormDateCompact(c.Date)
			if d != "" && d < today && d > best {
				best = d
			}
		}
		if best != "" {
			return best
		}
	}
	return cntime.Now().In(cntime.Loc).AddDate(0, 0, -1).Format("20060102")
}

// 组合软预算须早于 systemd TimeoutStartSec（premarket 900s / eod 1800s）留足收尾余量，
// 到点优雅保存已抓数据并 exit 0，避免 SIGKILL 或 Restart=on-failure 每 300s 重跑风暴。
const (
	fuyaoPremarketCombinedBudget = 720 * time.Second
	fuyaoEODCombinedBudget       = 1500 * time.Second
)

// cmdHithinkSyncFuyaoCombined 按固定顺序执行盘后/盘前步骤；单步失败不回滚已成功步骤，
// 但整条命令返回非零并打 FUYAO_SYNC_FAIL kind=...；daily_limited 立即中止后续步骤。
func cmdHithinkSyncFuyaoCombined(client *data.HithinkClient, db *store.DB, mode string, opts fuyaoCombinedOpts) error {
	today := fuyaoTodayCompact()
	startAt := cntime.Now()
	budget := fuyaoPremarketCombinedBudget
	if mode == "fuyao-eod" {
		budget = fuyaoEODCombinedBudget
	}
	deadline := startAt.Add(budget)
	failed := 0
	type step struct {
		name string
		fn   func() error
	}
	var steps []step
	if mode == "fuyao-eod" {
		newsSince := today
		steps = []step{
			{"ticker-meta", func() error { return cmdHithinkSyncTickerMeta(client, db, "") }},
			{"index-members", func() error { return cmdHithinkSyncIndexMembers(client, db, "", false) }},
			{"fin-statements", func() error {
				return cmdHithinkSyncFinStatements(client, db, fuyaoFinOpts{incremental: true, codesFile: opts.codesFile, fromRuntime: opts.fromRuntime, apiBatch: true, deadline: deadline})
			}},
			{"news-notice", func() error {
				return cmdHithinkSyncNewsNotice(client, db, fuyaoNewsOpts{since: newsSince, codesFile: opts.codesFile, fromRuntime: opts.fromRuntime, withDetail: opts.withDetail, deadline: deadline})
			}},
			{"limit-stats", func() error {
				// 非交易日（周末调休班/法定长假）today 非交易日：limit-stats 有 trade_date 防幻影闸，
				// 直接跳过避免误报失败触发 systemd Restart=on-failure 每 300s 无限重跑。
				okDay, derr := fuyaoIsTradingDay(context.Background(), client, today)
				if derr != nil {
					return derr
				}
				if !okDay {
					log.Printf("FUYAO_SKIP_NON_TRADING_DAY kind=limit-stats day=%s", today)
					return nil
				}
				return cmdHithinkSyncLimitStats(client, db, fuyaoLimitOpts{dateF: today})
			}},
			{"hot-rank", func() error {
				return cmdHithinkSyncHotRank(client, db, fuyaoHotOpts{dateF: today})
			}},
		}
	} else {
		prev := fuyaoPrevTradingDay(client)
		// 盘前只补当日缺口：官方行业/概念成分由前一日 17:40 fuyao-eod 已全量刷新，
		// 盘前不再重抓 710 个指数成分（约 710 请求/150s+），确保 900s 预算内留足余量。
		steps = []step{
			{"ticker-meta", func() error { return cmdHithinkSyncTickerMeta(client, db, "") }},
			{"fin-statements", func() error {
				return cmdHithinkSyncFinStatements(client, db, fuyaoFinOpts{incremental: true, codesFile: opts.codesFile, fromRuntime: opts.fromRuntime, apiBatch: true, deadline: deadline})
			}},
			{"news-notice", func() error {
				return cmdHithinkSyncNewsNotice(client, db, fuyaoNewsOpts{since: prev, codesFile: opts.codesFile, fromRuntime: opts.fromRuntime, withDetail: opts.withDetail, deadline: deadline})
			}},
			{"limit-stats", func() error {
				return cmdHithinkSyncLimitStats(client, db, fuyaoLimitOpts{dateF: prev})
			}},
			{"hot-rank", func() error {
				return cmdHithinkSyncHotRank(client, db, fuyaoHotOpts{dateF: prev})
			}},
		}
	}
	for _, st := range steps {
		if !cntime.Now().Before(deadline) {
			log.Printf("FUYAO_BUDGET_SKIP_STEP mode=%s step=%s elapsed_s=%.0f", mode, st.name, cntime.Now().Sub(startAt).Seconds())
			break
		}
		err := st.fn()
		if err != nil {
			failed++
			log.Printf("FUYAO_SYNC_FAIL kind=%s mode=%s err=%v", st.name, mode, err)
			if errors.Is(err, data.ErrHithinkDailyLimited) {
				log.Printf("FUYAO_SYNC_ABORT mode=%s reason=daily_limited next_steps_skipped", mode)
				break
			}
		}
	}
	if failed > 0 {
		return fmt.Errorf("%s 降级：失败步骤=%d", mode, failed)
	}
	log.Printf("FUYAO_SYNC_OK mode=%s", mode)
	return nil
}

// fuyaoEnsureTimeImport 保留 time 包使用（解析日期字符串时用于 ParseInLocation）。
var _ = time.ParseInLocation
