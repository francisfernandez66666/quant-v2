// hithink_fuyao_emotion.go — 福耀批次 C：涨停市场统计与热榜（日榜/飙升/走势）同步（从 hithink_fuyao_sync.go 拆分以守 2000 行上限）。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"

	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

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
		var cal []data.HithinkCalendarDay
		err := fuyaoSyncRetry(ctx, func() error {
			var err error
			cal, err = client.TradingDays()
			return err
		})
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
		var stats *data.HithinkLimitUpStats
		err := fuyaoSyncRetry(ctx, func() error {
			var err error
			stats, err = client.LimitUpStatistics(ctx, fuyaoCompactToDash(day))
			return err
		})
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
	rankTrend   bool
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

	// trendCands 收集日榜/历史榜行，供 --rank-trend 取 Top30 代码（不写日表以外的表）。
	var trendCands []store.ThsHotRankRow
	syncList := func(source string, fetch func() (*data.HithinkHotListResp, error)) {
		var resp *data.HithinkHotListResp
		err := fuyaoSyncRetry(ctx, func() error {
			var err error
			resp, err = fetch()
			return err
		})
		if err != nil {
			failed++
			if firstErr == nil {
				firstErr = err
			}
			log.Printf("FUYAO_SYNC_FAIL kind=hot-rank source=%s err=%v", source, err)
			return
		}
		rows := fuyaoHotRowsFromList(resp, today, source, today)
		if source == "hot24" {
			trendCands = append(trendCands, rows...)
		}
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
		var hist *data.HithinkHotHistoryResp
		err := fuyaoSyncRetry(ctx, func() error {
			var err error
			hist, err = client.HotStockListHistory(ctx, fuyaoCompactToDash(reqDay))
			return err
		})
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
			trendCands = append(trendCands, rows...)
		}
	}
	if opts.rankTrend {
		// 研究库排名走势：只对日榜 Top30（rank 升序）抓近 7 日走势写 ths_hot_rank_trend；
		// 不抓全市场、不进 pregen（默认 --rank-trend=false 关）。
		trendDay := today
		if reqDay := fuyaoNormDateCompact(opts.dateF); reqDay != "" {
			trendDay = reqDay
		}
		cands := append([]store.ThsHotRankRow(nil), trendCands...)
		sort.Slice(cands, func(i, j int) bool { return cands[i].Rank < cands[j].Rank })
		seenCode := map[string]bool{}
		trendCodes := make([]string, 0, 30)
		for _, r := range cands {
			if r.Rank <= 0 || seenCode[r.TsCode] {
				continue
			}
			seenCode[r.TsCode] = true
			trendCodes = append(trendCodes, r.TsCode)
			if len(trendCodes) >= 30 {
				break
			}
		}
		if len(trendCodes) > 0 {
			startDay := fuyaoAddDaysCompact(trendDay, -6)
			trendRows := make([]store.ThsHotRankTrendRow, 0, len(trendCodes)*7)
			for _, code := range trendCodes {
				var resp *data.HithinkHotTrendResp
				err := fuyaoSyncRetry(ctx, func() error {
					var err error
					resp, err = client.HotStockRankTrend(ctx, code,
						fuyaoCompactToDash(startDay), fuyaoCompactToDash(trendDay))
					return err
				})
				if err != nil {
					failed++
					if firstErr == nil {
						firstErr = err
					}
					log.Printf("FUYAO_SYNC_FAIL kind=hot-rank stage=rank_trend code=%s err=%v", code, err)
					if errors.Is(err, data.ErrHithinkDailyLimited) {
						break
					}
					continue
				}
				if resp == nil {
					continue
				}
				for _, it := range resp.Item {
					if it.Rank == nil {
						continue
					}
					d := fuyaoNormDateCompact(it.Date)
					if d == "" && it.DateMs != nil {
						d = data.FuyaoDayFromMs(*it.DateMs)
					}
					if d == "" {
						continue
					}
					trendRows = append(trendRows, store.ThsHotRankTrendRow{
						TsCode: it.Thscode, Day: d, Rank: *it.Rank, FetchedDay: fuyaoStrPtr(today),
					})
				}
			}
			if len(trendRows) > 0 {
				if _, uerr := db.UpsertThsHotRankTrend(trendRows); uerr != nil {
					failed++
					if firstErr == nil {
						firstErr = uerr
					}
					log.Printf("FUYAO_SYNC_FAIL kind=hot-rank stage=rank_trend_write err=%v", uerr)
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
