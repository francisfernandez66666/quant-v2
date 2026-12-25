// carrier_caps.go — §CAP-CONSISTENCY（2026-12-11 ITEM-⑦）仓位帽一致性只读端点。
//
// 仓位上限在仓里独立存于三处：账号风险闸（`qmt.risk_gate`）、载体占比帽（烘参 `params.*_cap_pct`）、
// T 帽（云端 `rules.sizing.t` + 载体 `t_*` 键）。它们是**分层设计**（账号级可收紧、载体级可放宽），
// 但"某天改了一层忘了另一层"这件事没有任何读数说得出口。本端点把三层并排摆出来并标出明显矛盾，
// **只读、绝不改值**——判据与冲突规则全在 `internal/config/cap_consistency.go`，这里只负责取数。
//
// English: §CAP-CONSISTENCY read-only endpoint. Position caps live independently in three layers
// (account risk gate, carrier baked params, T caps). Layering is intentional, so this endpoint only
// collects the raw values and delegates all conflict rules to config.BuildCapReport — it never mutates.
package server

import (
	"bufio"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"quant-trading-v2/internal/cntime"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/config"
)

// carrierCapParams 载体烘参与本端点相关的九枚仓位帽（键缺席 = nil，与"配了 0"区分）。
// 九枚 = 占比帽 3（single/industry/cluster）+ T 单票帽 3（t_carrier_cap_pct /
// t_carrier_cap_pct_defensive / t_intraday_cap_pct）+ 反 T 卖帽 3（t_sell_cap_offensive /
// t_sell_cap_defensive / t_intraday_sell_cap_total_pct，最后一枚是卖帽的回落源）。
// 其余键一律不解析：这是只读自检，不该为一张卡去解 19MB 里的全量 precalc。
// English: the nine cap keys of the baked carrier params; absent keys stay nil.
type carrierCapParams struct {
	SingleStockCapPct       *float64 `json:"single_stock_cap_pct"`
	IndustryCapPct          *float64 `json:"industry_cap_pct"`
	ClusterCapPct           *float64 `json:"cluster_cap_pct"`
	TCarrierCapPct          *float64 `json:"t_carrier_cap_pct"`
	TCarrierCapPctDefensive *float64 `json:"t_carrier_cap_pct_defensive"`
	TIntradayCapPct         *float64 `json:"t_intraday_cap_pct"`
	TIntradaySellCapTotal   *float64 `json:"t_intraday_sell_cap_total_pct"`
	TSellCapOffensive       *float64 `json:"t_sell_cap_offensive"`
	TSellCapDefensive       *float64 `json:"t_sell_cap_defensive"`
}

// allAbsent 九键全缺席 ⇒ 这一层"没有读数"，不是"全配成 0"。
// English: true when all nine keys are absent (no reading, as opposed to configured zero).
func (p carrierCapParams) allAbsent() bool {
	return p.SingleStockCapPct == nil && p.IndustryCapPct == nil && p.ClusterCapPct == nil &&
		p.TCarrierCapPct == nil && p.TCarrierCapPctDefensive == nil && p.TIntradayCapPct == nil &&
		p.TIntradaySellCapTotal == nil && p.TSellCapOffensive == nil && p.TSellCapDefensive == nil
}

// carrierCapFile 烘参缓存的条目：mtime+size 判失效（原子写会换 inode，但 mtime/size 必变）。
// English: cache entry keyed by mtime+size.
type carrierCapFile struct {
	modTime time.Time
	size    int64
	caps    carrierCapParams
}

// carrierCapsMu/carrierCapsCache 与 `carrierTPPlanFor` 的缓存同构但**分开**：
// 那条腿在成串成交事件上跑（钱路径），这条只在人点开卡片时跑，互不争锁。
// English: separate mutex/cache from the money-path tp_plan loader.
var (
	carrierCapsMu    sync.Mutex
	carrierCapsCache = map[string]*carrierCapFile{}
)

// carrierCapParamsFor 读账号运行时烘参里的仓位帽九键；读不到返回零值（全 nil = 全弃权）。
//
// 缓存口径照 `carrierTPPlanFor`：文件没变复用上一份、变了才重读；**读坏/半截不进缓存**
// （下一次再试），也不返回部分结果——半份参数会让"一致"这个结论建立在残缺读数上。
// English: lazily cached cap keys; nil on any read/parse failure (fail-closed, no partial cache).
func (s *Server) carrierCapParamsFor(uid string) carrierCapParams {
	if s.cacheDir == "" || strings.TrimSpace(uid) == "" {
		return carrierCapParams{}
	}
	// 路径拼接前挡住 `../` 之类的目录穿越：uid 来自登录态，但读盘函数不该依赖上游校验。
	if filepath.Base(uid) != uid || strings.ContainsAny(uid, `/\`) {
		return carrierCapParams{}
	}
	path := filepath.Join(s.cacheDir, "accounts", uid, "carrier_params_runtime.json")
	st, err := os.Stat(path)
	if err != nil {
		return carrierCapParams{}
	}
	carrierCapsMu.Lock()
	defer carrierCapsMu.Unlock()
	if c := carrierCapsCache[path]; c != nil && c.size == st.Size() && c.modTime.Equal(st.ModTime()) {
		return c.caps
	}
	fh, err := os.Open(path)
	if err != nil {
		return carrierCapParams{}
	}
	defer fh.Close()
	var doc struct {
		Params carrierCapParams `json:"params"`
	}
	// 1MB 读缓冲：运行时烘参是十几 MB 的缩进 JSON，默认 4KB 缓冲会退化成几十万次小读。
	if err := json.NewDecoder(bufio.NewReaderSize(fh, 1<<20)).Decode(&doc); err != nil {
		log.Printf("[cap-consistency] 烘参解析失败（本次弃权，不缓存）uid=%s err=%v", uid, err)
		return carrierCapParams{}
	}
	carrierCapsCache[path] = &carrierCapFile{modTime: st.ModTime(), size: st.Size(), caps: doc.Params}
	return doc.Params
}

// handleRiskCaps §CAP-CONSISTENCY（GET /api/risk/caps）：仓位帽三层读数 + 明显矛盾清单。
//
// uid 取法与 `handleRiskGates` 同源（`operatorID`）：两张卡片必须看同一个账号，
// 否则"闸口卡说 A、帽一致性卡说 B"本身就是一处新的不一致。账号 id 一并下发供对账。
// English: uid resolved the same way as handleRiskGates so both cards describe one account.
func (s *Server) handleRiskCaps(w http.ResponseWriter, r *http.Request) {
	uid := s.operatorID()
	in := config.CapInput{}
	// 云端两层：账号风险闸读控制器生效配置；T 配置读该账号的 rules 快照（缺键即零值）。
	if uid != "" {
		if ctrl := s.qmtCtrlFor(uid); ctrl != nil {
			rg := ctrl.Config().RiskGate
			in.SingleStockValuePct = rg.SingleStockValuePct
			in.SectorValuePct = rg.SectorValuePct
		}
		if rules := s.cfg.GetRulesFor(uid); rules != nil {
			in.IntradayCapPct = rules.Sizing.T.IntradayCapPct
			in.IntradaySellCapTotalPct = rules.Sizing.T.IntradaySellCapTotalPct
		}
	}
	// 载体层：读运行时烘参；读不到时九键为 nil，报告里按"未烘焙"展示（On=false），
	// 并用 carrier_params_missing 明说原因——否则读者会以为载体真的把这些帽配成了 0。
	carrier := s.carrierCapParamsFor(uid)
	in.CarrierSingleStock = carrier.SingleStockCapPct
	in.CarrierIndustry = carrier.IndustryCapPct
	in.CarrierCluster = carrier.ClusterCapPct
	in.CarrierTCarrierCap = carrier.TCarrierCapPct
	in.CarrierTCarrierCapDefensive = carrier.TCarrierCapPctDefensive
	in.CarrierTIntradayCap = carrier.TIntradayCapPct
	in.CarrierTSellCapOffensive = carrier.TSellCapOffensive
	in.CarrierTSellCapDefensive = carrier.TSellCapDefensive
	in.CarrierTSellCapTotal = carrier.TIntradaySellCapTotal

	rep := config.BuildCapReport(in)
	if rep.Rows == nil {
		rep.Rows = []config.CapRow{}
	}
	if rep.Conflicts == nil {
		rep.Conflicts = []string{}
	}
	writeJSON(w, 200, map[string]interface{}{
		"uid":       uid,
		"rows":      rep.Rows,
		"conflicts": rep.Conflicts,
		// 载体烘参缺失时整层读数是"没有"，不是"配成 0"：前端据此显示提示而不是把 0 画成帽。
		"carrier_params_missing": carrier.allAbsent(),
		"checked_at":             cntime.Now().Format("2006-01-02 15:04:05"),
	})
}
