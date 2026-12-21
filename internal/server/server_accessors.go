package server

// server_accessors.go — Server 依赖注入/看板缓存/宏观与 IPO 日历/账号开关读取。
// 由 internal/server/server.go 同包迁出（§B01 巨型文件拆分：server.go 仅保留路由注册
// 与处理器，辅助访问器独立成文件，导出名与行为不变）。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/display"
	"quant-trading-v2/internal/newsagent"
	"quant-trading-v2/internal/notify"
	"quant-trading-v2/internal/paper"
)

// SetEngineRegistry 设置多账号引擎注册表（懒加载/按配置指纹共享）。
func (s *Server) SetEngineRegistry(r EngineRegistry) { s.registry = r }

// ctrlFor 返回指定账号的引擎控制面；账号首次访问时懒加载其引擎（登录后立即可用）。
// 未接入注册表时回退全局 ctrl（旧单引擎模式）。
// English: returns the engine controller for an account, lazily loading its engine on first access
// (available right after login). Falls back to the global ctrl in the legacy single-engine mode.
func (s *Server) ctrlFor(userID string) EngineController {
	if s.registry != nil {
		return s.registry.GetController(s.operatorID())
	}
	return s.ctrl
}

// liveCtrlFor §2026-09-07 多账号实盘：返回实盘读取路径归属的引擎控制面——
// 按调用方账号自身路由（其引擎带独立 QMT 控制器/gateway），运营账号行为与 ctrlFor 一致。
// 仅用于实盘链路（持仓/资金/网关状态/熔断），看板等运营数据仍走 ctrlFor（系统级共享）。
// English: engine controller for live-trading read paths — routed to the CALLER's own account so each
// account sees its own QMT controller/gateway; identical to ctrlFor for the operator account.
func (s *Server) liveCtrlFor(userID string) EngineController {
	if s.registry != nil {
		return s.registry.GetController(userID)
	}
	return s.ctrl
}

// dashFor 返回运营数据归属账号（管理员）的看板快照（运营数据系统级共享）。
// 未接入注册表时回退全局 agg（旧单引擎模式）。
// English: returns the operator's dashboard snapshot (operational data is system-scoped).
// Falls back to the global agg in legacy single-engine mode.
func (s *Server) dashFor(userID string) *display.DashboardData {
	var d *display.DashboardData
	if s.registry != nil {
		if c := s.registry.GetController(s.operatorID()); c != nil {
			d = c.DashboardData()
		}
	} else if s.agg != nil {
		// 实时聚合器未初始化（部分初始化 / 测试）时回落缓存快照，不空指针 panic。
		d = s.agg.Current()
	}
	if d == nil {
		// 实时聚合器空闲（休市/夜间/重启）时，回退到最近一次落盘快照
		return s.loadCachedDash()
	}
	// 有实时数据时刷新落盘缓存，供空闲期回退
	s.cacheDash(d)
	return d
}

// SetCacheDir 设置看板快照落盘目录（缓存最近一次有效看板，解决派生数据不持久化导致休市期前端空白的问题）。
func (s *Server) SetCacheDir(dir string) { s.cacheDir = dir }

// SetBuildCommit 注入构建期 git 指纹（main.buildCommit），供 /api/status 下发给前端做版本比对（§A7）。
// English: §A7 — injects the build-time git commit so /api/status can report it to the frontend.
func (s *Server) SetBuildCommit(c string) { s.buildCommit = c }

// cacheDashPath 返回看板快照落盘路径。
func (s *Server) cacheDashPath() string {
	if s.cacheDir == "" {
		return ""
	}
	return filepath.Join(s.cacheDir, "dashboard_latest.json")
}

// cacheDash 将当前看板快照原子落盘；仅在有实质内容时写入，避免空闲期用空数据覆盖缓存。
func (s *Server) cacheDash(d *display.DashboardData) {
	if s.cacheDir == "" || d == nil {
		return
	}
	if len(d.NewsEvents) == 0 && len(d.HotSectors) == 0 && len(d.BearSectors) == 0 &&
		len(d.BullSignals) == 0 && len(d.FinalSignals) == 0 {
		return
	}
	p := s.cacheDashPath()
	b, err := json.Marshal(d)
	if err != nil {
		return
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0644); err != nil {
		return
	}
	_ = os.Rename(tmp, p)
}

// loadCachedDash 读取落盘的最近看板快照；若不存在则尝试用持久化新闻文件构造仅含新闻的最小快照，保证新闻组件始终有数据。
func (s *Server) loadCachedDash() *display.DashboardData {
	if p := s.cacheDashPath(); p != "" {
		if b, err := os.ReadFile(p); err == nil {
			var d display.DashboardData
			if json.Unmarshal(b, &d) == nil &&
				(len(d.NewsEvents) > 0 || len(d.HotSectors) > 0 || len(d.BearSectors) > 0 ||
					len(d.BullSignals) > 0 || len(d.FinalSignals) > 0) {
				return &d
			}
		}
	}
	if s.cacheDir != "" {
		np := filepath.Join(s.cacheDir, "news_events.json")
		if b, err := os.ReadFile(np); err == nil {
			var wrap struct {
				TradingDay string                `json:"trading_day"`
				Events     []newsagent.NewsEvent `json:"events"`
			}
			if json.Unmarshal(b, &wrap) == nil && len(wrap.Events) > 0 {
				return &display.DashboardData{NewsEvents: wrap.Events}
			}
		}
	}
	return nil
}

// SetLLMRecreate 设置 LLM 客户端热重建回调。
func (s *Server) SetLLMRecreate(fn func(apiKeys []string, apiURL, model string, timeoutSec int, streaming bool, batchConcurrency int, classifierModel string)) {
	s.llmRecreate = fn
}

// SetLLMUsageFn 注入 LLM 当日用量读取（main 用注册表当前客户端实现；nil=未接入）。
// English: injects the LLM daily-usage reader (main wires it to the registry's current client).
func (s *Server) SetLLMUsageFn(fn func() map[string]int64) { s.llmUsageFn = fn }

// SetFetcher 注入 5s 实时行情采集器（报价接口优先读快照，缺失再降级拉取）。
func (s *Server) SetFetcher(f *data.Fetcher) { s.fetcher = f }

// SetCoordinator 注入行情统一数据源（新浪→同花顺→东财 三级降级链）。
func (s *Server) SetCoordinator(dc *data.DataCoordinator) { s.dc = dc }

// SetPaper 注入模拟盘引擎（nil 表示未启用）。
// English: injects the paper-trading engine (nil = disabled).
func (s *Server) SetPaper(p *paper.Engine) { s.paper = p }

// SetNotifier §C9-UX 注入全局通知器（/api/notify-test 真实探测用；nil 时接口回显 noop）。
// English: §C9-UX — installs the global notifier so /api/notify-test can probe live channels.
func (s *Server) SetNotifier(n *notify.Notifier) { s.notifier = n }

// SetEngineController 设置引擎控制器。
func (s *Server) SetEngineController(c EngineController) { s.ctrl = c }

// SetRuntimeLLM 记录启动时实际生效的 LLM 模型与地址（供 /api/config/llm 返回真实值）。
func (s *Server) SetRuntimeLLM(url, model string) {
	s.llmMu.Lock()
	s.runtimeURL = url
	s.runtimeLLM = model
	s.llmMu.Unlock()
}

// runtimeModel 返回运行时 LLM 模型；未记录时回退配置文件中的 model。
func (s *Server) runtimeModel() string {
	s.llmMu.Lock()
	defer s.llmMu.Unlock()
	if s.runtimeLLM != "" {
		return s.runtimeLLM
	}
	return s.cfg.GetLLMConfig().Model
}

// macroEvents 返回当日宏观事件日历（按天缓存，每天首次调用时生成）。
// §R3-8 P1-J 接线：config.json 的 rules.calendar.events 作为补充事件并入
// （key=标题，value=日期|impact），此前 supplement 入参恒传 nil 被丢弃。
func (s *Server) macroEvents(now time.Time) []data.MacroEvent {
	s.calMu.Lock()
	defer s.calMu.Unlock()
	day := now.Format("2006-01-02")
	if s.macroCacheDay == day && s.macroCache != nil {
		return s.macroCache
	}
	supplement := map[string]string{}
	if s.cfg != nil {
		for _, ev := range s.cfg.Get().Calendar.Events {
			if ev.Date == "" || ev.Title == "" {
				continue
			}
			impact := ev.Impact
			if impact == "" {
				impact = "medium"
			}
			supplement[ev.Title] = ev.Date + "|" + impact
		}
	}
	s.macroCache = data.GenMacroEvents(now.Year(), supplement)
	s.macroCacheDay = day
	return s.macroCache
}

// ipoCalendar 返回当日 IPO 日历（按天缓存，每天首次调用时远程拉取）。
func (s *Server) ipoCalendar(now time.Time) ([]data.IPOEvent, error) {
	s.calMu.Lock()
	defer s.calMu.Unlock()
	day := now.Format("2006-01-02")
	if s.ipoCacheDay == day && s.ipoCache != nil {
		return s.ipoCache, nil
	}
	list, err := s.market.GetEastMoneyIPOCalendar()
	if err != nil {
		return nil, err
	}
	s.ipoCache = list
	s.ipoCacheDay = day
	return list, nil
}

// longOnFor / shortOnFor 读取指定账号的开关：账号级配置优先，未配置回退全局默认
// （做多开 / 做空关）。多账号各自独立保存，跨设备同一账号读到的状态一致。
// English: per-account long/short toggles; account override wins, else the global default
// (long on / short off). Each account persists its own state; the same account sees the
// same value on any device.
func (s *Server) longOnFor(userID string) bool {
	if s.cfg != nil {
		return s.cfg.GetLongShortConfigFor(s.operatorID()).LongEnabled
	}
	return true
}

// shortOnFor 返回运营数据归属账号（管理员）的做空开关（运营配置系统级共享）。
func (s *Server) shortOnFor(userID string) bool {
	if s.cfg != nil {
		return s.cfg.GetLongShortConfigFor(s.operatorID()).ShortEnabled
	}
	return false
}
