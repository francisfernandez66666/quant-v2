// dailybasic.go — §C（2026-11-29）tushare daily_basic 补空列腿。
//
// 为什么单独一条腿：现网 quant-dataload-delta.service 走 baostock，只写 turnover/估值列，
// 股本/市值/股息率 15 列从 20200102 起全空，导致 LnMktCap/DP/STO20 等因子恒弃权。
// 把 tushare 塞进 runDaily 会混写两种口径（§0.5 探针 8 成因），所以这里只走
// store.UpsertDailyBasicCols 的逐列 COALESCE 补空，绝不覆盖 baostock 已有值。
//
// token 来源（对齐修正 ③）：现网 CLI 只收 --token 参数，但 auth.json 的 configs
// 里已有 system 用户的 tushare_token（56 位，server.go:1565 写入）。本腿缺省从
// auth.json 读；--token 显式给出时优先（便于一次性工单/测试），两者都没有就明确报错退出，
// 不许静默空跑一整夜。
//
// 复读断言（§260 A3 同款）：backfill 收尾 SELECT MAX(trade_date) WHERE float_share>0，
// 末行 < 目标日 ⇒ exit 1。缺数不许当成功——那会让"上游悄悄停更"伪装成回填完成。
//
// §C.8（2026-11-29 23:0x）：断点尺是**全局最大已补日**，单日验腿把末日顶到最新日后，
// 常规 `day<=done` 会把更早的全部历史跳过且复读仍报 OK。一次性工单必须显式 `--no-resume`
// 才能从 start 全量补空列；日更腿保持原断点口径不动。
//
// English: tushare daily_basic backfill that fills only NULL columns, with auth.json token
// resolution and a hard end-date readback assertion.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// defaultAuthPath auth.json 缺省位置——生产事实（2026-11-29 云端实读）：auth.json 在
// 数据目录 /var/lib/quant-trading-v2/auth.json（quant 属主 0600），**不在** /etc/quant
// （那里只有 gateway_config 与 relay token）。初稿写 /etc/quant 是凭惯例猜的路径，
// timer 首跑就会"读 auth.json 失败"退出——已按生产实读改；--auth-path 可覆盖（本机/UAT）。
const defaultAuthPath = "/var/lib/quant-trading-v2/auth.json"

// authConfigFile auth.json 的最小结构：只读 configs 数组，不碰 users/tenants。
type authConfigFile struct {
	Configs []struct {
		Key    string `json:"key"`
		Value  string `json:"value"`
		UserID string `json:"user_id"`
	} `json:"configs"`
}

// tushareTokenFromAuth 从 auth.json 的 configs 读 tushare_token。
// 优先 system 用户（server.go:1565 写入时用的是登录用户 ID，system 是兜底），
// 其次任意用户里唯一一条；多条不同用户的 token 取值不确定时报错，不猜。
func tushareTokenFromAuth(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("读 auth.json %s 失败: %w", path, err)
	}
	var doc authConfigFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("解析 auth.json %s 失败: %w", path, err)
	}
	var first string
	for _, c := range doc.Configs {
		if c.Key != "tushare_token" || c.Value == "" {
			continue
		}
		if c.UserID == "system" || c.UserID == "" {
			return c.Value, nil
		}
		if first == "" {
			first = c.Value
		} else if first != c.Value {
			return "", fmt.Errorf("auth.json 有多个不同的 tushare_token，拒绝猜测，请显式传 --token")
		}
	}
	if first == "" {
		return "", fmt.Errorf("auth.json configs 里没有 tushare_token（请显式传 --token 或先在系统设置里填 token）")
	}
	return first, nil
}

// dailyBasicColsToRows 把 tushare 返回的 TushareRow 转成 store 补空写口的行。
// 只保留 store 白名单 15 列 + 主键；日期在写入边界归一一次为紧凑 YYYYMMDD。
func dailyBasicColsToRows(src []data.TushareRow) []map[string]any {
	out := make([]map[string]any, 0, len(src))
	for _, r := range src {
		code, _ := r["ts_code"].(string)
		day := cntime.CompactDay(fmt.Sprint(r["trade_date"]))
		if code == "" || day == "" {
			continue
		}
		row := map[string]any{"ts_code": code, "trade_date": day}
		for _, col := range store.DailyBasicBackfillCols() {
			if v, ok := r[col]; ok {
				row[col] = v
			}
		}
		out = append(out, row)
	}
	return out
}

// isTushareRateLimited 识别 tushare 40203（接口频率超限）。
// 本账号 daily_basic 实测配额是 1 次/分钟（2026-11-29 code=40203），
// 而通用 TushareLimiter 是 2/s+6 突发——不能拿通用限流器代替业务侧限流。
func isTushareRateLimited(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "code=40203") || strings.Contains(msg, "频率超限")
}

// dailyBasicPendingDays 按断点挑出待补交易日，返回 (待补清单, 跳过数)。
// noResume=true 时完全忽略断点：单日验腿把 float_share 末日顶到最新日后，
// 常规 "day<=done" 会把整段历史跳过、复读却仍报成功，必须给一次性工单显式出口。
func dailyBasicPendingDays(dates []string, done string, noResume bool) ([]string, int) {
	if noResume || done == "" {
		return dates, 0
	}
	pending := make([]string, 0, len(dates))
	skipped := 0
	for _, day := range dates {
		if day <= done {
			skipped++
			continue
		}
		pending = append(pending, day)
	}
	return pending, skipped
}

// runDailyBasicBackfill 逐交易日补列：--backfill 从 start 到 end，--date 单日。
// 断点续传按目标列（float_share）的库内最大日期推进：已有值的日期直接跳过，
// 避免每次重跑都把 1673 个交易日重新请求一遍（限流下那是 14 分钟白跑）。
// noResume 是 §C.8 一次性工单出口（中段空洞 / 末日被单日验腿顶高）。
func runDailyBasicBackfill(db *store.DB, token, authPath, start, end, singleDay string, noResume bool) error {
	if token == "" {
		var err error
		token, err = tushareTokenFromAuth(authPath)
		if err != nil {
			return err
		}
	}
	c := data.NewTushareClient(token)
	to := end
	if to == "" {
		to = cntime.Now().Format("20060102")
	}
	dates := []string{}
	if singleDay != "" {
		dates = []string{cntime.CompactDay(singleDay)}
	} else {
		var err error
		dates, err = db.TradeDates(start, to)
		if err != nil {
			return fmt.Errorf("读交易日历失败: %w", err)
		}
	}
	if len(dates) == 0 {
		return fmt.Errorf("区间 %s-%s 无交易日（trade_cal 未装载或日期形状不对）", start, to)
	}
	sort.Strings(dates)

	// 断点：库里 float_share 已有值的末日之前全跳过（只补空列，不重刷）。
	done, err := db.MaxDailyBasicFilledDay()
	if err != nil {
		return fmt.Errorf("读 daily_basic 补列断点失败: %w", err)
	}
	pending, skipped := dailyBasicPendingDays(dates, done, noResume)
	total := 0
	target := dates[len(dates)-1]
	for _, day := range pending {
		var rows []data.TushareRow
		for attempt := 0; ; attempt++ {
			rows, err = c.DailyBasicByDate(day)
			if err == nil {
				break
			}
			// §C.9：1 次/分钟配额。同日退避重试，绝不把超限日当"没数据"跳过。
			if !isTushareRateLimited(err) || attempt >= 3 {
				return fmt.Errorf("%s 拉取失败: %w", day, err)
			}
			log.Printf("DAILY_BASIC_RATE_WAIT day=%s attempt=%d wait=65s", day, attempt+1)
			time.Sleep(65 * time.Second)
		}
		n, err := db.UpsertDailyBasicCols(dailyBasicColsToRows(rows))
		if err != nil {
			return fmt.Errorf("%s 补列失败: %w", day, err)
		}
		total += int(n)
		log.Printf("DAILY_BASIC_DAY day=%s rows=%d", day, n)
	}
	// 复读断言：末行日期必须 >= 目标日，否则 exit 1（不许把半截回填当成功）。
	last, err := db.MaxDailyBasicFilledDay()
	if err != nil {
		return fmt.Errorf("复读 daily_basic 末行失败: %w", err)
	}
	resume := "on"
	if noResume {
		resume = "off"
	}
	log.Printf("DAILY_BASIC_BACKFILL to=%s rows=%d skipped_days=%d resume=%s target=%s",
		last, total, skipped, resume, target)
	if last == "" || last < target {
		return fmt.Errorf("DAILY_BASIC_BACKFILL 末行 %s < 目标日 %s（上游无数据或写入失败，判红）", last, target)
	}
	return nil
}
