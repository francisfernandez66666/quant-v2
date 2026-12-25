// §MINUTE-K 分钟 K 线装载（2026-09-24 owner 裁决「分钟 K 落库升级：建分钟表 + 回填 + 动量回放换真 5 分钟」）。
//
// 子命令：dataload minute-sync [--scale 5] [--count 5025] [--codes 文件] [--since YYYYMMDD]
//
//	[--limit 500] [--incremental] [--max-fail-pct 10] [--keep-days 180]
//
//	（--codes 写在子命令**之前**也认：dataload --db x --codes 清单 minute-sync —— 全局 flag 与
//	子 flag 同源一个文件，不会因为 Go flag 包在子命令处停解析就把用户给的清单丢掉。）
//
// 两种模式（同一条写入路径，幂等由主键保证）：
//
//	回填（缺省）：从分钟上游一次拉最近 count 根（新浪 5 分钟实测上限 5025 根 ≈ 5 个月，
//	              **没有分页**，所以"回填 3 年"这件事在数据源层面就不成立——不编，见下面的出门打印）。
//	              取数清单缺省 = 近 --since 起打过板/炸过板的票（store.MinutePoolUniverse），
//	              按出现次数降序截 --limit（缺省 500 只 ≈ 250 万行，与 owner 批准的规模一致）；
//	              想指定别的清单就 --codes。
//	日增（--incremental）：只对**库里已有**的票各拉最近 --count 根（缺省给 60 根足够覆盖当日 48 根
//	              + 集合竞价尾量），清单自维护、不需要人记着改名单。收盘后跑（调度器夜间步骤）。
//
// 出门口径（本仓主题：降级不许报成功）：
//
//	· 取数只走**严格不复权链**（新浪→同花顺→腾讯；末腿东财是前复权，写进本表会在除权日造出假跳水，
//	  宁可该票计成失败）。清单里写 ts_code 也取得到数：数据层归一为裸 6 位代码再请求，
//	  落库主键仍是 ts_code（与 daily.ts_code 同一写法）。
//	· 逐票失败只计数不中断（一两只票上游抽风不该让整轮回填作废），但失败率超过 --max-fail-pct
//	  判成本轮失败（退出码非 0），因为那种形态通常是封 IP/接口改版，不是偶发；
//	· 库里最终 0 行 ⇒ 直接失败退出（"跑完了但没有数据"绝不能算成功）；
//	· §0926E2E-17B 保留窗口：日增模式成功后按 --keep-days（缺省 180，0=关闭）删除更早的分钟行，
//	  整表不再只进不出；裁剪失败只告警不翻转本轮成功（数据已落库，旧行滞留属卫生问题而非装载失败），
//	  删除数有纯 ASCII 锚点行 `MINUTE-SYNC PRUNE deleted=...`；
//	· 打印 rows/codes/span/avg_bars_per_code_day：平均根数明显低于 48 就说明窗口被上游截断，
//	  读者一眼看得见，而不是拿到一个"看起来成功"的数字。
//	· §MINUTE-OPS：上面那句是给人看的，同一段读数另有一条**纯 ASCII 锚点行**出门
//	  （`MINUTE-SYNC START ...` / `MINUTE-SYNC SUMMARY ... exit=<0|1> [reason=...]`）。
//	  运维脚本 scripts/backfill_minute_guangzhou.sh 只认这两行：远端日志经 PowerShell→SSH 回传时
//	  中文会按 GBK 打乱，拿中文当判据＝把假绿写进脚本；且成功与每条失败出口都必须有 SUMMARY 行，
//	  脚本把"没有 SUMMARY"当成"没收尾"，而不是猜一个成功。
//
// English: minute-bar loader — one bounded last-N window per code (upstreams have no pagination),
// pool-ranked default universe, self-maintaining incremental list, and an honest exit code.
//
// §MINUTE-K-BOX（2026-12-22 P4）：
//   - 盒传（admin 实例）升级为云端 minute_klines 主源；本装载器默认 fallback-only：
//     当 minute_ingest_state.json 显示最近交易日已有盒传且覆盖完备（缺 0 码）时
//     直接跳过外部抓取，打 `MINUTE-SYNC SKIP reason=box_primary day=... codes=...`；
//     有缺口时只补缺口代码（`MINUTE-SYNC MODE=gapfill missing=...`）；盒离线多日
//     仍按现有 incremental/backfill 兜底。`--seed` 强制外部回填种子（空表/首次部署）。
//   - 保留 §MINUTE-OPS 的 START/SUMMARY 纯 ASCII 锚点、0 行失败、失败率上限语义。
package main

import (
	"flag"
	"fmt"
	"log"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// minuteSyncOpts minute-sync 的入参（独立成结构体是为了让单测能直接调 runMinuteSync，
// 不必经过 flag 解析；命令行与将来的调度器共用这一份定义）。
type minuteSyncOpts struct {
	Scale        int    // 分钟周期（本批只跑 5）
	Count        int    // 每票拉取的根数（上游给多少算多少，5 分钟实测封顶 5025）
	CodesFile    string // 取数清单文件（每行一个 ts_code，# 注释）；空=按池
	Since        string // 池统计起点 YYYYMMDD（--codes 为空时生效）
	Limit        int    // 池清单截断（防手滑把全市场灌进来）
	Incremental  bool   // true=只补库里已有的票（日增），false=回填
	MaxFailPct   int    // 失败率上限（百分比），超过则整轮判失败
	KeepDays     int    // §0926E2E-17B 保留天数（仅日增模式成功后裁剪；0=关闭）
	FallbackOnly bool   // §MINUTE-K-BOX：盒传为主源，盒覆盖完备时跳过外部抓取（CLI 默认 true）
	Gapfill      bool   // §MINUTE-K-BOX：盒覆盖不足时只补缺口代码（CLI 默认 true；false=整表回退外部抓取）
	Seed         bool   // §MINUTE-K-BOX：强制外部回填种子（空表/首次部署）
	DataDir      string // §MINUTE-K-BOX：minute_ingest_state.json 所在目录（缺省 QUANT_DATA_DIR）
}

// minuteFetcher 取数抽象（真实实现 = *data.DataCoordinator 的 GetUnadjustedMinuteKLine）。
// 为什么收成接口：装载器的行为（0 行判失败、失败率上限、清单解析）必须能单测，
// 而真实上游只有"最近 5025 根"这一扇窗口、且会因封 IP 随机失败——拿真接口测出来的
// 红绿不可复现，等于没有测试。
// 为什么绑的是**严格不复权**那条链而不是通用 GetMinuteKLine：通用链的末腿是东财前复权
// （fqt=1），写进 minute_klines（承诺不复权）就等于在除权日给分钟 MACD 埋一根假跳水。
// 见 §MINUTE-K / internal/data/source.go。
type minuteFetcher interface {
	GetUnadjustedMinuteKLine(code string, scale, count int) ([]data.KLine, error)
}

// runMinuteSync 执行一轮分钟装载并返回落库行数。real 取数走 DataCoordinator
// （严格不复权链：新浪→同花顺→腾讯，末腿东财前复权按口径拒用），落库走
// store.UpsertMinuteBars（主键幂等）。清单里写 ts_code（600000.SH）还是裸代码（600000）都可以，
// 数据层会归一成上游认得的裸代码再去请求，落库主键仍是清单里那份 ts_code 形态。
func runMinuteSync(db *store.DB, dc minuteFetcher, o minuteSyncOpts, now time.Time) (int64, error) {
	if o.Scale <= 0 {
		o.Scale = 5
	}
	if o.Count <= 0 {
		o.Count = 5025
	}
	codes, err := minuteTargetCodes(db, o)
	if err != nil {
		// 清单都没解出来也要留锚点行：运维脚本判的是"有没有正常收尾"，缺一行就按失败处理，
		// 不能让它对着一个跑崩的进程读不到结论。
		minuteSummary(db, o, 0, 0, 0, 1, "universe_error")
		return 0, err
	}
	if len(codes) == 0 {
		minuteSummary(db, o, 0, 0, 0, 1, "universe_empty")
		return 0, fmt.Errorf("minute-sync: 取数清单为空（回填请用 --codes、--seed 或先跑池同步；日增模式要求库里已有分钟数据）")
	}
	// §MINUTE-K-BOX（2026-12-22 P4）：盒传为主源。只有显式 fallback-only 且非 seed 才检查；
	// 盒状态缺失/过期/格式坏一律回落既有外部抓取（fail-open，保证动量回放不断粮）。
	modeTag := minuteModeASCII(o.Incremental)
	if o.Seed {
		modeTag = "seed"
		log.Printf("MINUTE-SYNC MODE=seed scale=%d count=%d codes=%d", o.Scale, o.Count, len(codes))
	} else if o.FallbackOnly {
		expectedDay := data.ExpectedKLineDay(now)
		fresh, boxCount, why := loadMinuteIngestFresh(minuteStateDir(o), expectedDay, now)
		if fresh {
			missing, merr := db.MinuteMissingCodeDays(codes, o.Scale, expectedDay, minuteBoxMinBars)
			if merr != nil {
				log.Printf("[minute-sync] 盒传覆盖查询失败，回落外部抓取: %v", merr)
			} else if minuteBoxCoverageOK(len(codes), len(missing)) {
				// 盒传新鲜且覆盖率达标：以盒传为主源，跳过外部抓取并记录原因。
				log.Printf("MINUTE-SYNC SKIP reason=box_primary day=%s codes=%d boxes=%d missing=%d",
					expectedDay, len(codes), boxCount, len(missing))
				minuteSummary(db, o, 0, 0, int64(len(codes)), 0, "box_primary")
				return 0, nil
			} else if o.Gapfill {
				log.Printf("MINUTE-SYNC MODE=gapfill missing=%d day=%s codes=%d",
					len(missing), expectedDay, len(codes))
				codes = missing
				modeTag = "gapfill"
			} else {
				log.Printf("[minute-sync] MODE=fallback gapfill_disabled day=%s missing=%d", expectedDay, len(missing))
				modeTag = "fallback"
			}
		} else {
			log.Printf("[minute-sync] MODE=fallback box_state=%s day=%s", why, expectedDay)
			modeTag = "fallback"
		}
	}
	log.Printf("[minute-sync] scale=%d count=%d codes=%d mode=%s", o.Scale, o.Count, len(codes), minuteModeName(o.Incremental))
	log.Printf("MINUTE-SYNC START mode=%s scale=%d count=%d universe=%d", modeTag, o.Scale, o.Count, len(codes))
	var written, failed int64
	for i, code := range codes {
		kls, err := dc.GetUnadjustedMinuteKLine(code, o.Scale, o.Count)
		if err != nil || len(kls) == 0 {
			failed++
			log.Printf("[minute-sync] %s 取数失败（第 %d/%d 只）: %v", code, i+1, len(codes), err)
			continue
		}
		n, err := db.UpsertMinuteBars(toMinuteBars(code, o.Scale, kls))
		if err != nil {
			minuteSummary(db, o, written, failed, int64(len(codes)), 1, "upsert_error")
			return written, fmt.Errorf("minute-sync %s 落库: %w", code, err)
		}
		written += n
		if (i+1)%minuteProgressEvery == 0 {
			log.Printf("[minute-sync] 进度 %d/%d，累计落库 %d 行", i+1, len(codes), written)
			// 同一件事再打一条**纯 ASCII** 锚点行：长任务改由远端计划任务托管后，运维脚本
			// 只能 ssh 读日志尾（见 scripts/backfill_minute_guangzhou.sh），而中文经
			// GBK 码页回传必乱，抓不到进度就误判成"卡死/没跑"。数字对齐即可解析。
			log.Printf("%s", minuteProgressLine(int64(i+1), int64(len(codes)), written))
		}
	}
	st, err := db.MinuteTableStats(o.Scale)
	if err != nil {
		minuteSummary(db, o, written, failed, int64(len(codes)), 1, "stats_error")
		return written, fmt.Errorf("minute-sync 收尾统计: %w", err)
	}
	log.Printf("[minute-sync] 本轮写入 %d 行；失败 %d 只 / %d 只；表内 %s", written, failed, len(codes), st)
	if st.Rows == 0 {
		log.Printf("%s", minuteSummaryLine(st, written, failed, int64(len(codes)), 1, "zero_rows"))
		return 0, fmt.Errorf("minute-sync: 本轮 0 行落库（上游全失败或清单里的代码取不到分钟线），不得算成功")
	}
	if pct := float64(failed) * 100 / float64(len(codes)); pct > float64(o.MaxFailPct) {
		log.Printf("%s fail_pct=%.1f max_fail_pct=%d", minuteSummaryLine(st, written, failed, int64(len(codes)), 1, "fail_rate"), pct, o.MaxFailPct)
		return written, fmt.Errorf("minute-sync: 失败率 %.1f%% 超过上限 %d%%（多为封 IP/接口改版，不是偶发），本轮判失败", pct, o.MaxFailPct)
	}
	// §0926E2E-17B 保留窗口：只在日增模式成功后裁剪（回填首轮不清着自己喂进来的历史窗口），
	// 失败只告警——本轮落库已成功，旧行滞留是卫生问题，不该翻转成装载失败。
	if o.Incremental && o.KeepDays > 0 {
		pruneMinuteRetention(db, o.Scale, o.KeepDays, now)
	}
	log.Printf("%s", minuteSummaryLine(st, written, failed, int64(len(codes)), 0, ""))
	return written, nil
}

// pruneMinuteRetention 执行一轮按天保留裁剪并打运维锚点行（§0926E2E-17B）。
// cutoff 走 cntime 北京日口径——本表 ts 是北京时间墙钟串，用宿主机本地日期算裁剪线，
// 在非 +8 时区的机器上会差出一天的保留量。
func pruneMinuteRetention(db *store.DB, scale, keepDays int, now time.Time) {
	cutoff := cntime.In(now).AddDate(0, 0, -keepDays).Format("2006-01-02")
	deleted, err := db.PruneMinuteBars(scale, cutoff)
	if err != nil {
		log.Printf("[minute-sync] §0926E2E-17B 保留裁剪失败（不影响本轮落库成功）: %v", err)
		log.Printf("MINUTE-SYNC PRUNE deleted=0 cutoff=%s keep_days=%d exit=1 reason=prune_error", cutoff, keepDays)
		return
	}
	log.Printf("[minute-sync] §0926E2E-17B 保留裁剪：删除 %s 之前 %d 行（keep_days=%d）", cutoff, deleted, keepDays)
	log.Printf("MINUTE-SYNC PRUNE deleted=%d cutoff=%s keep_days=%d exit=0", deleted, cutoff, keepDays)
}

// minuteProgressEvery 进度锚点行的节拍（只数）：500 只清单 → 10 行进度，日志不被刷爆，
// 又足够让运维脚本判断"还在动"还是"卡住了"。
const minuteProgressEvery = 50

// minuteProgressLine 进度锚点行（纯 ASCII，理由同 minuteSummaryLine）。
// 键名 fixed：done/universe/written，脚本侧按 `done=`/`universe=` 切字段判进度比。
func minuteProgressLine(done, universe, written int64) string {
	return fmt.Sprintf("MINUTE-SYNC PROGRESS done=%d universe=%d written=%d", done, universe, written)
}

// minuteSummary 是"拿不到清单/统计"那几条早退出口上的锚点行：能读到整表读数就带上，
// 读不到就输出零值 + reason（脚本侧只认 exit= 与 reason=，不会把零值误读成"表是空的"）。
func minuteSummary(db *store.DB, o minuteSyncOpts, written, failed, universe int64, exit int, reason string) {
	st, err := db.MinuteTableStats(o.Scale)
	if err != nil {
		st = store.MinuteStats{Scale: o.Scale}
	}
	log.Printf("%s", minuteSummaryLine(st, written, failed, universe, exit, reason))
}

// minuteSummaryLine 组装运维脚本判数用的**纯 ASCII 锚点行**（§MINUTE-OPS，2026-09-24）。
// 两条硬要求：① 一个中文字都没有——远端日志经 PowerShell→SSH 回传时中文会按 GBK 打乱，
// 拿中文当判据等于把假绿写进脚本（本仓 §GBK 系列教训）；② 成功与每一条失败出口都出现，
// 脚本因此可以把"没有 SUMMARY 行"当成"没收尾"，而不是猜一个成功。
// store.MinuteStats.ASCII() 是同一份读数的人读/机读孪生，键名改动会同时被 §93 锁与单测抓到。
func minuteSummaryLine(st store.MinuteStats, written, failed, universe int64, exit int, reason string) string {
	line := fmt.Sprintf("MINUTE-SYNC SUMMARY %s written=%d failed=%d universe=%d exit=%d",
		st.ASCII(), written, failed, universe, exit)
	if reason != "" {
		line += " reason=" + reason
	}
	return line
}

// minuteTargetCodes 解出本轮清单：--codes 文件优先；日增模式用库里已有的票（自维护）；
// 回填模式用池排名。三条路互不重叠，避免"忘了传 --codes 就把全市场灌进来"。
func minuteTargetCodes(db *store.DB, o minuteSyncOpts) ([]string, error) {
	if o.CodesFile != "" {
		return readCodesFile(o.CodesFile)
	}
	if o.Incremental && !o.Seed {
		codes, err := db.MinuteCodes(o.Scale)
		if err != nil {
			return nil, fmt.Errorf("读取已存分钟代码失败: %w", err)
		}
		return codes, nil
	}
	since := o.Since
	if since == "" {
		since = cntime.DayCompactOf(cntime.Now().AddDate(0, 0, -90)) // 缺省近 90 日历日的池
	}
	return db.MinutePoolUniverse(since, o.Limit)
}

// toMinuteBars 把上游 KLine（time.Time）转成落库行。
// ts 一律格式化成**北京时间墙钟**字符串：上游解析时已经用 cst（Asia/Shanghai）定位时区，
// 这里再显式 In(cst 等价固定 +8) 一次，防止某个源返回 UTC 时区的时间把同一天的根劈成两半
// （回放按 ts 前缀切日，劈半就是当天少一半根、MACD 口径静默改变）。
func toMinuteBars(code string, scale int, kls []data.KLine) []store.MinuteBar {
	out := make([]store.MinuteBar, 0, len(kls))
	for _, k := range kls {
		if k.Close <= 0 {
			continue // 零价根（停牌/占位）不落库：它们会让 MACD 出现假跳水
		}
		out = append(out, store.MinuteBar{
			TsCode: code, Scale: scale, Ts: k.Date.In(cstZone).Format("2006-01-02 15:04:05"),
			Open: k.Open, High: k.High, Low: k.Low, Close: k.Close,
			Vol: k.Volume, Amount: k.Amount,
		})
	}
	return out
}

// cstZone 北京时区（与 internal/data 的 cst 同一定义；这里自带一份避免依赖包内私有变量）。
var cstZone = time.FixedZone("CST", 8*3600)

func minuteModeName(inc bool) string {
	if inc {
		return "incremental(日增)"
	}
	return "backfill(回填)"
}

// minuteModeASCII 给人看的 minuteModeName 的机读孪生（§MINUTE-OPS）：锚点行里不能有中文。
func minuteModeASCII(inc bool) string {
	if inc {
		return "incremental"
	}
	return "backfill"
}

// parseMinuteFlags 从子命令参数里解析 minute-sync 的入参（独立 flag 集合，
// 不与 dataload 顶层的 --start/--end 抢名字）。
func parseMinuteFlags(args []string) (minuteSyncOpts, error) {
	fs := flag.NewFlagSet("minute-sync", flag.ContinueOnError)
	o := minuteSyncOpts{}
	fs.IntVar(&o.Scale, "scale", 5, "分钟周期（分钟数）")
	fs.IntVar(&o.Count, "count", 5025, "每票拉取根数（5 分钟上游封顶约 5025 根≈5 个月）")
	fs.StringVar(&o.CodesFile, "codes", "", "取数清单文件（每行一个 ts_code）；留空=按池/按已存代码")
	fs.StringVar(&o.Since, "since", "", "池统计起点 YYYYMMDD（缺省近 90 日历日，仅回填生效）")
	fs.IntVar(&o.Limit, "limit", 500, "池清单只数上限（仅回填生效）")
	fs.BoolVar(&o.Incremental, "incremental", false, "只补库里已有的票（收盘后日增）")
	fs.IntVar(&o.MaxFailPct, "max-fail-pct", 10, "失败率上限（百分比），超过则整轮判失败")
	fs.IntVar(&o.KeepDays, "keep-days", 180, "§0926E2E-17B 保留天数（仅 --incremental 成功后裁剪，0=关闭）")
	fs.BoolVar(&o.FallbackOnly, "fallback-only", true, "§MINUTE-K-BOX 盒传主源：盒覆盖完备时跳过外部抓取，缺口只补缺口（默认 true）")
	fs.BoolVar(&o.Gapfill, "gapfill", true, "§MINUTE-K-BOX 盒覆盖不足时只补缺口代码（默认 true；false=回落整表外部抓取）")
	fs.BoolVar(&o.Seed, "seed", false, "§MINUTE-K-BOX 强制外部回填种子（空表/首次部署；忽略盒覆盖跳过）")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	return o, nil
}
