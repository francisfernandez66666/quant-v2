// fuyao_d1_overlay.go — §FUYAO-LLM-WIRING 阶段 2：fuyao 公告/快讯 LLM 负向分融合进 D1。
//
// 口径（docs/PLAN_FUYAO_LLM_TRADING_WIRING_20261226.md §3/§4-阶段2）：
//   - 只读 ths_stock_news_risk 当日（紧凑日 YYYYMMDD）且 src=llm 的行；rule 分不参与；
//   - 校准映射 fuyao = -ceil(scale * abs_score)（Scale=40 上限 -40），与既有 D1 取 min 不叠加；
//   - fetched_day 做日级 PIT 年龄约束；RetryPending 票绝不改写；ts_code 一律经 store.PureCode；
//   - 配置走云端 config.json rules.fuyao_d1_*，默认关；关态零读库、零改分，逐字节保持旧路径。
package engine

import (
	"fmt"
	"log"
	"math"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/store"
)

// fuyaoD1Config 返回当前生效的 fuyao D1 融合配置快照；未启用/未装配配置管理器时返回 nil。
func (e *Engine) fuyaoD1Config() *config.FuyaoD1Config {
	if e == nil || e.cfgMgr == nil {
		return nil
	}
	rules := e.cfgMgr.GetRulesFor(e.userID)
	if rules == nil || !rules.FuyaoD1Config.Enabled {
		return nil
	}
	cfg := rules.FuyaoD1Config
	return &cfg
}

// fuyaoD1Fresh 判断 fetchedDay 相对决策日 dayCompact 是否仍在日级 PIT 允许年龄内。
// 两参数均为紧凑日 YYYYMMDD；未来戳、不可解析或超过 maxAgeDays 一律弃权 false。
func fuyaoD1Fresh(fetchedDay, dayCompact string, maxAgeDays int) bool {
	fd := cntime.CompactDay(fetchedDay)
	d := cntime.CompactDay(dayCompact)
	if len(fd) != 8 || len(d) != 8 || maxAgeDays < 0 {
		return false
	}
	ft, err1 := time.ParseInLocation("20060102", fd, cntime.Loc)
	dt, err2 := time.ParseInLocation("20060102", d, cntime.Loc)
	if err1 != nil || err2 != nil || ft.After(dt) {
		return false
	}
	return int(dt.Sub(ft).Hours()/24+0.5) <= maxAgeDays
}

// fuyaoD1Overlay 将同花顺公告/快讯 LLM 负向分（abs_score 0..1）校准映射到 D1
// 带符号分 [-40,0)，按正交性取 min 加重既有 D1，绝不叠加、绝不覆盖为正。
// 关态（fuyao_d1_enabled=false）零读库、零改分，逐字节保持旧路径。
func (e *Engine) fuyaoD1Overlay(dayCompact string, d1Scores map[string]combat_agent.D1Score,
	cfg *config.FuyaoD1Config) int {
	if cfg == nil || !cfg.Enabled || cfg.MinAbsScore <= 0 || cfg.Scale <= 0 || e.d1Store == nil {
		return 0
	}
	rows, err := e.d1Store.ThsStockNewsRiskOnDayWithSrc(dayCompact, cfg.MinAbsScore, "llm")
	if err != nil {
		log.Printf("FUYAO_D1_OVERLAY read_failed day=%s err=%v", dayCompact, err)
		return 0
	}
	applied := 0
	for _, r := range rows {
		if !fuyaoD1Fresh(r.FetchedDay, dayCompact, cfg.MaxAgeDays) {
			continue
		}
		code := store.PureCode(r.TsCode)
		d, ok := d1Scores[code]
		if !ok || d.RetryPending {
			continue
		}
		mapped := -math.Ceil(cfg.Scale * r.AbsScore)
		if d.Score <= mapped {
			continue
		}
		d.Score = mapped
		if r.ModelVersion != nil {
			d.Reason = fmt.Sprintf("fuyao:%s %s", *r.ModelVersion, d.Reason)
		} else {
			d.Reason = fmt.Sprintf("fuyao:unknown %s", d.Reason)
		}
		d1Scores[code] = d
		applied++
	}
	log.Printf("FUYAO_D1_OVERLAY applied=%d day=%s min_abs=%.2f", applied, dayCompact, cfg.MinAbsScore)
	return applied
}
