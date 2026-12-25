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
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// ── 公共小工具 ──

// fuyaoToadyCompact 北京今日 YYYYMMDD。
func fuyaoTodayCompact() string { return cntime.Now().In(cntime.Loc).Format("20060102") }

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
	switch code[0] {
	case '6', '5', '9':
		return code + ".SH"
	case '4', '8':
		return code + ".BJ"
	default:
		return code + ".SZ"
	}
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
	items, err := client.TickersList(context.Background(), "a-share")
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
	log.Printf("FUYAO_TICKER_META_OK day=%s rows=%d affected=%d", day, len(rows), n)
	return nil
}

// ── 批次 A：index-members（官方行业/概念目录与成分按日落快照）──

func cmdHithinkSyncIndexMembers(client *data.HithinkClient, db *store.DB, dateF string) error {
	ctx := context.Background()
	today := fuyaoTodayCompact()
	day := fuyaoNormDateCompact(dateF)
	if day == "" {
		day = today
	}
	failed := 0
	var firstErr error
	for _, tag := range []string{"industry", "cn_concept"} {
		cat, err := client.IndexCatalog(ctx, tag)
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
			cons, err := client.IndexConstituents(ctx, idx.ThsCode)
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
		if len(memberRows) > 0 {
			if _, uerr := db.UpsertThsIndexMembers(memberRows); uerr != nil {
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

// ── 批次 B：fin-statements（三大报表批量/单只降级）──

type fuyaoFinOpts struct {
	since       string
	codesFile   string
	period      string
	limit       int
	apiBatch    bool
	incremental bool
}

func cmdHithinkSyncFinStatements(client *data.HithinkClient, db *store.DB, opts fuyaoFinOpts) error {
	if opts.incremental {
		// §9-1：report_date_ms 披露日语义未用实响应核实前，每日增量分支不得启用。
		log.Printf("FUYAO_FIN_INCREMENT_DISABLED reason=report_date_ms_unverified")
		return nil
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
	if strings.TrimSpace(opts.codesFile) != "" {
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
	for start := 0; start < len(codes); start += 10 {
		end := start + 10
		if end > len(codes) {
			end = len(codes)
		}
		batch := codes[start:end]
		for _, kind := range kinds {
			var groups []data.HithinkFinGroup
			if opts.apiBatch {
				g, err := client.FinStatementsBatch(ctx, kind, batch, period, limit)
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
					st, err := client.FinStatementsSingle(ctx, kind, code, period, limit)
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
	if failed > 0 {
		err := fmt.Errorf("fin-statements 降级：入库 %d 行，失败 %d 批/次，非法期跳过 %d（首例：%v）",
			rowsTotal, failed, skippedInvalid, firstErr)
		fuyaoLogFail("fin-statements", err)
		return err
	}
	log.Printf("FUYAO_FIN_OK codes=%d rows=%d skipped_invalid=%d period=%s limit=%d api_batch=%v",
		len(codes), rowsTotal, skippedInvalid, period, limit, opts.apiBatch)
	return nil
}

// ── 批次 B：news-notice（仅池内公告/快讯；不默认全市场）──

type fuyaoNewsOpts struct {
	since       string
	codesFile   string
	fromRuntime bool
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

// cmdHithinkSyncNewsNotice 同步池内公告/快讯并聚合为日表：公告按 next_ctime 游标翻页，
// 快讯按 seq 游标翻页；日限流 ErrHithinkDailyLimited 立即中止返回，其余失败逐票累计。
func cmdHithinkSyncNewsNotice(client *data.HithinkClient, db *store.DB, opts fuyaoNewsOpts) error {
	ctx := context.Background()
	codes, err := fuyaoNewsResolveCodes(opts)
	if err != nil {
		fuyaoLogFail("news-notice", err)
		return err
	}
	today := fuyaoTodayCompact()
	since := fuyaoNormDateCompact(opts.since)
	if since == "" {
		since = today
	}
	failed := 0
	noticeN, flashN := 0, 0
	var firstErr error

	// 1) 公告：逐票按 next_ctime 游标翻到早于 since 为止。
	for _, code := range codes {
		ctime := "0"
		page := 0
		dayCounts := map[string]int{}
		stop := false
		for page < 500 && !stop {
			page++
			resp, err := client.NoticeList(ctx, code, ctime, 20)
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
				var detailJSON, interpJSON *string
				if det, derr := client.NoticeDetail(ctx, seq); derr != nil {
					failed++
					if firstErr == nil {
						firstErr = derr
					}
					log.Printf("FUYAO_SYNC_FAIL kind=news-notice stage=notice_detail seq=%s err=%v", seq, derr)
					if errors.Is(derr, data.ErrHithinkDailyLimited) {
						return derr
					}
				} else if det != nil {
					if b, e := json.Marshal(det); e == nil {
						s := string(b)
						detailJSON = &s
					}
					if len(det.MonthlyInterpretation) > 0 && string(det.MonthlyInterpretation) != "null" {
						s := string(det.MonthlyInterpretation)
						interpJSON = &s
					}
				}
				rows = append(rows, store.ThsNoticeRow{
					TsCode: fuyaoStrPtr(code), Seq: seq, Date: dateStr, NoticeDay: noticeDay,
					Title: it.Title, NoteType: it.NoteType, PcURL: it.PcURL,
					FetchedDay: fuyaoStrPtr(today), DetailJSON: detailJSON, InterpretationJSON: interpJSON,
				})
				if noticeDay != nil {
					dayCounts[*noticeDay]++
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
		// 当日聚合（仅公告归属确定：公告按 ts_code；无条目绝不写行）。
		if len(dayCounts) > 0 {
			agg := make([]store.ThsStockNewsDailyRow, 0, len(dayCounts))
			for d, cnt := range dayCounts {
				c := int64(cnt)
				var flashCnt, negCnt *int64 // 未产生/缺失保持 NULL，不补 0
				agg = append(agg, store.ThsStockNewsDailyRow{
					Day: d, TsCode: code, NoticeCnt: &c, FlashCnt: flashCnt, NegCnt: negCnt,
					Src: fuyaoStrPtr("notice"),
				})
			}
			if _, uerr := db.UpsertThsStockNewsDaily(agg); uerr != nil {
				failed++
				if firstErr == nil {
					firstErr = uerr
				}
				log.Printf("FUYAO_SYNC_FAIL kind=news-notice stage=daily_write code=%s err=%v", code, uerr)
			}
		}
	}

	// 2) 快讯：默认抓 21103/34843/21111；按末条 seq 续翻到早于 since。
	for _, tag := range []string{"21103", "34843", "21111"} {
		seq := "0"
		page := 0
		stop := false
		for page < 500 && !stop {
			page++
			items, err := client.FlashList(ctx, tag, seq)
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
				if strings.TrimSpace(it.ID) == "" {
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
				// 更新游标为末条 seq（即使该条因旧被跳过）
				if s := strings.TrimSpace(string(it.Seq)); s != "" {
					seq = s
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
			if seq == "0" {
				break
			}
		}
	}
	if failed > 0 {
		err := fmt.Errorf("news-notice 降级：codes=%d notice=%d flash=%d failed=%d（首例：%v）",
			len(codes), noticeN, flashN, failed, firstErr)
		fuyaoLogFail("news-notice", err)
		return err
	}
	log.Printf("FUYAO_NEWS_OK codes=%d notice=%d flash=%d since=%s", len(codes), noticeN, flashN, since)
	return nil
}

// ── 批次 C：limit-stats（单日/历史回补）──

type fuyaoLimitOpts struct {
	dateF         string
	since         string
	sinceExplicit bool
}

// cmdHithinkSyncLimitStats 同步涨停市场统计日表：--date 单日、--since 交易日历回补区间，
// 默认今日；逐日落 ths_limit_up_stats_daily（幂等覆盖），日限流立即中止。
func cmdHithinkSyncLimitStats(client *data.HithinkClient, db *store.DB, opts fuyaoLimitOpts) error {
	ctx := context.Background()
	today := fuyaoTodayCompact()
	var days []string
	if d := fuyaoNormDateCompact(opts.dateF); d != "" {
		days = []string{d}
	} else if opts.sinceExplicit && fuyaoNormDateCompact(opts.since) != "" {
		since := fuyaoNormDateCompact(opts.since)
		cal, err := client.TradingDays()
		if err != nil {
			fuyaoLogFail("limit-stats", err)
			return err
		}
		for _, c := range cal {
			d := fuyaoNormDateCompact(c.Date)
			if d != "" && d >= since && d <= today {
				days = append(days, d)
			}
		}
		sort.Strings(days)
		if len(days) == 0 {
			err := fmt.Errorf("limit-stats 回补窗口无交易日 since=%s", since)
			fuyaoLogFail("limit-stats", err)
			return err
		}
	} else {
		days = []string{today}
	}
	failed := 0
	stored := 0
	var firstErr error
	for _, day := range days {
		stats, err := client.LimitUpStatistics(ctx, fuyaoCompactToDash(day))
		if err != nil {
			failed++
			if firstErr == nil {
				firstErr = err
			}
			log.Printf("FUYAO_SYNC_FAIL kind=limit-stats day=%s err=%v", day, err)
			if errors.Is(err, data.ErrHithinkDailyLimited) {
				return err
			}
			continue
		}
		gotDay := fuyaoNormDateCompact(stats.TradeDate)
		if gotDay == "" || gotDay != day {
			failed++
			err := fmt.Errorf("trade_date 不符（防幻影日）：want=%s got=%q", day, stats.TradeDate)
			if firstErr == nil {
				firstErr = err
			}
			log.Printf("FUYAO_SYNC_FAIL kind=limit-stats day=%s err=%v", day, err)
			continue
		}
		row := store.ThsLimitUpStatsRow{
			TradeDate: day, SealRate: stats.SealRate,
			OpenStockCount: stats.OpenStockCount, LimitUpStockCount: stats.LimitUpStockCount,
			TouchedLimitUpCount: stats.TouchedLimitUpStockCount,
			TimestampMs:         stats.Timestamp, FetchedDay: fuyaoStrPtr(today),
		}
		for _, pb := range stats.PageBoards {
			var dstCnt **int64
			var dstPromo **float64
			switch pb.BoardLevel {
			case "one":
				dstCnt, dstPromo = &row.BoardOne, &row.PromoTwo
			case "two":
				dstCnt = &row.BoardTwo
				dstPromo = &row.PromoThree
			case "three":
				dstCnt, dstPromo = &row.BoardThree, &row.PromoFour
			case "four":
				dstCnt, dstPromo = &row.BoardFour, &row.PromoFivePlus
			case "five_plus":
				dstCnt = &row.BoardFivePlus
				dstPromo = nil
			default:
				continue
			}
			_ = dstCnt
			if dstCnt != nil && pb.StockCount != nil {
				v := *pb.StockCount
				*dstCnt = &v
			}
			if dstPromo != nil && pb.PromotionRate != nil {
				v := *pb.PromotionRate
				*dstPromo = &v
			}
		}
		// page_boards 的 promo_two 属于 board_level=one 的晋级率；上面的映射已覆盖。
		// five_plus 的 promotion_rate 无对应列（方案表只有到 promo_five_plus），丢弃。
		if len(stats.ExactBoards) > 0 {
			type eb struct {
				BoardNum   int64 `json:"board_num"`
				StockCount int64 `json:"stock_count"`
			}
			arr := make([]eb, 0, len(stats.ExactBoards))
			for _, x := range stats.ExactBoards {
				if x.BoardNum == nil || x.StockCount == nil {
					continue
				}
				arr = append(arr, eb{BoardNum: *x.BoardNum, StockCount: *x.StockCount})
			}
			sort.Slice(arr, func(i, j int) bool { return arr[i].BoardNum < arr[j].BoardNum })
			if b, e := json.Marshal(arr); e == nil {
				s := string(b)
				row.ExactBoardsJSON = &s
			}
		}
		if _, uerr := db.UpsertThsLimitUpStatsDaily(row); uerr != nil {
			failed++
			if firstErr == nil {
				firstErr = uerr
			}
			log.Printf("FUYAO_SYNC_FAIL kind=limit-stats day=%s write err=%v", day, uerr)
			continue
		}
		stored++
	}
	if failed > 0 {
		err := fmt.Errorf("limit-stats 降级：stored=%d failed=%d（首例：%v）", stored, failed, firstErr)
		fuyaoLogFail("limit-stats", err)
		return err
	}
	log.Printf("FUYAO_LIMIT_STATS_OK days=%d stored=%d", len(days), stored)
	return nil
}

// ── 批次 C：hot-rank（热榜/飙升榜；小时榜仅 --include-hour 研究）──

type fuyaoHotOpts struct {
	dateF       string
	includeHour bool
}

func fuyaoHotRowsFromList(resp *data.HithinkHotListResp, day, source, fetchedDay string) []store.ThsHotRankRow {
	if resp == nil {
		return nil
	}
	var sampleTs *int64
	if resp.Timestamp > 0 {
		ts := resp.Timestamp
		sampleTs = &ts
	}
	rows := make([]store.ThsHotRankRow, 0, len(resp.Item))
	for _, it := range resp.Item {
		if it.Rank == nil || strings.TrimSpace(it.Thscode) == "" {
			continue // rank 缺失/非法不落行（不补 0）
		}
		rows = append(rows, store.ThsHotRankRow{
			Day: day, TsCode: it.Thscode, Source: source, Rank: *it.Rank,
			RankChange: it.RankChange, Heat: it.Heat, RankTrend: it.RankTrend,
			SampleTs: sampleTs, FetchedDay: fuyaoStrPtr(fetchedDay),
		})
	}
	return rows
}

func cmdHithinkSyncHotRank(client *data.HithinkClient, db *store.DB, opts fuyaoHotOpts) error {
	ctx := context.Background()
	today := fuyaoTodayCompact()
	failed := 0
	total := 0
	var firstErr error

	syncList := func(source string, fetch func() (*data.HithinkHotListResp, error)) {
		resp, err := fetch()
		if err != nil {
			failed++
			if firstErr == nil {
				firstErr = err
			}
			log.Printf("FUYAO_SYNC_FAIL kind=hot-rank source=%s err=%v", source, err)
			return
		}
		rows := fuyaoHotRowsFromList(resp, today, source, today)
		if len(rows) == 0 {
			// 榜单为空不写空行、不覆盖旧日（记为失败可见，不假装成功）
			if resp == nil || len(resp.Item) == 0 {
				log.Printf("FUYAO_HOT_EMPTY source=%s day=%s", source, today)
			}
			return
		}
		n, uerr := db.UpsertThsHotRankDaily(rows)
		if uerr != nil {
			failed++
			if firstErr == nil {
				firstErr = uerr
			}
			log.Printf("FUYAO_SYNC_FAIL kind=hot-rank source=%s write err=%v", source, uerr)
			return
		}
		total += int(n)
	}
	syncList("hot24", func() (*data.HithinkHotListResp, error) {
		return client.HotStockList(ctx, "day", 0)
	})
	syncList("skyrocket_day", func() (*data.HithinkHotListResp, error) {
		return client.SkyrocketList(ctx, "day", 0)
	})
	if opts.includeHour {
		syncList("hot_hour", func() (*data.HithinkHotListResp, error) {
			return client.HotStockList(ctx, "hour", 0)
		})
		syncList("skyrocket_hour", func() (*data.HithinkHotListResp, error) {
			return client.SkyrocketList(ctx, "hour", 0)
		})
	}
	// 显式请求历史日（例如盘前补上一交易日）时抓 history。
	if reqDay := fuyaoNormDateCompact(opts.dateF); reqDay != "" && reqDay != today {
		hist, err := client.HotStockListHistory(ctx, fuyaoCompactToDash(reqDay))
		if err != nil {
			failed++
			if firstErr == nil {
				firstErr = err
			}
			log.Printf("FUYAO_SYNC_FAIL kind=hot-rank source=history err=%v", err)
		} else if hist != nil && len(hist.Item) > 0 {
			day := fuyaoNormDateCompact(hist.Date)
			if day == "" {
				day = reqDay
			}
			var sampleTs *int64
			if hist.DateMs != nil {
				sampleTs = hist.DateMs
			}
			rows := make([]store.ThsHotRankRow, 0, len(hist.Item))
			for _, it := range hist.Item {
				if it.Rank == nil || strings.TrimSpace(it.Thscode) == "" {
					continue
				}
				rows = append(rows, store.ThsHotRankRow{
					Day: day, TsCode: it.Thscode, Source: "history", Rank: *it.Rank,
					SampleTs: sampleTs, FetchedDay: fuyaoStrPtr(today),
				})
			}
			if len(rows) > 0 {
				n, uerr := db.UpsertThsHotRankDaily(rows)
				if uerr != nil {
					failed++
					if firstErr == nil {
						firstErr = uerr
					}
					log.Printf("FUYAO_SYNC_FAIL kind=hot-rank source=history write err=%v", uerr)
				} else {
					total += int(n)
				}
			}
		}
	}
	if failed > 0 {
		err := fmt.Errorf("hot-rank 降级：rows=%d failed=%d（首例：%v）", total, failed, firstErr)
		fuyaoLogFail("hot-rank", err)
		return err
	}
	log.Printf("FUYAO_HOT_RANK_OK rows=%d day=%s include_hour=%v", total, today, opts.includeHour)
	return nil
}

// ── 批次 D：auction-research（仅研究表；不写 precalc/params/risk_list）──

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
		resp, err := client.AuctionStockOpportunities(ctx, data.AuctionOpportunitiesOpts{
			Date: dateDash, Thscodes: codes, Page: page, Size: 20,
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
	bench, err := client.AuctionShortTermBenchmark(ctx, dateDash)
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
}

// fuyaoPrevTradingDay 取北京时间今日之前最近交易日（交易日历失败时回落到前一日）。
func fuyaoPrevTradingDay(client *data.HithinkClient) string {
	today := fuyaoTodayCompact()
	if cal, err := client.TradingDays(); err == nil {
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

// cmdHithinkSyncFuyaoCombined 按固定顺序执行盘后/盘前步骤；单步失败不回滚已成功步骤，
// 但整条命令返回非零并打 FUYAO_SYNC_FAIL kind=...；daily_limited 立即中止后续步骤。
func cmdHithinkSyncFuyaoCombined(client *data.HithinkClient, db *store.DB, mode string, opts fuyaoCombinedOpts) error {
	today := fuyaoTodayCompact()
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
			{"index-members", func() error { return cmdHithinkSyncIndexMembers(client, db, "") }},
			{"fin-statements", func() error {
				return cmdHithinkSyncFinStatements(client, db, fuyaoFinOpts{incremental: true})
			}},
			{"news-notice", func() error {
				return cmdHithinkSyncNewsNotice(client, db, fuyaoNewsOpts{since: newsSince, codesFile: opts.codesFile, fromRuntime: opts.fromRuntime})
			}},
			{"limit-stats", func() error {
				return cmdHithinkSyncLimitStats(client, db, fuyaoLimitOpts{dateF: today})
			}},
			{"hot-rank", func() error {
				return cmdHithinkSyncHotRank(client, db, fuyaoHotOpts{dateF: today})
			}},
		}
	} else {
		prev := fuyaoPrevTradingDay(client)
		steps = []step{
			{"ticker-meta", func() error { return cmdHithinkSyncTickerMeta(client, db, "") }},
			{"index-members", func() error { return cmdHithinkSyncIndexMembers(client, db, "") }},
			{"fin-statements", func() error {
				return cmdHithinkSyncFinStatements(client, db, fuyaoFinOpts{incremental: true})
			}},
			{"news-notice", func() error {
				return cmdHithinkSyncNewsNotice(client, db, fuyaoNewsOpts{since: prev, codesFile: opts.codesFile, fromRuntime: opts.fromRuntime})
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
