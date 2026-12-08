// position_flags.go —— 持仓人工标记的读写接口（§HOLD-ONLY 2026-12-08）。
//
// 为什么要有这个接口：锁仓/防守标记是"人工事实"，只能由人打，不能由成交推导。
// 没有接口时，owner 只能用"挂一张涨停价卖单"来模拟锁仓——那会把可卖量全额冻结，
// 连做 T 一起关掉，而且涨停日必然成交（在最高价清掉筹码），是 2026-12-08 事故的直接成因。
//
// 两个端点：
//
//	GET   /api/positions/flags            读本账号全部标记
//	PATCH /api/positions/{code}/flags     半字段更新（body 里为 null 的键＝不改）
//
// 权限与持仓编辑同档（PermTradingAdmin）：标记会改变卖出资格，等价于交易指令。
package server

import (
	"encoding/json"
	"net/http"
	"strings"
)

// positionFlagPatch 是 PATCH 的请求体。三个字段都是指针：
// nil 表示"这次不改"，false/0 是明确要写进去的值——两者必须能区分，
// 否则前端只翻一个开关时会把另外两个静默清零。
type positionFlagPatch struct {
	HoldOnly  *bool `json:"hold_only"`
	Defensive *bool `json:"defensive"`
	Priority  *int  `json:"priority"`
}

// handlePositionFlags 返回本账号的持仓标记表（键为 6 位纯代码，与烘参 tp_plan 对齐）。
func (s *Server) handlePositionFlags(w http.ResponseWriter, r *http.Request) {
	db := s.realDB()
	if db == nil {
		writeError(w, http.StatusServiceUnavailable, "real book not available")
		return
	}
	flags, err := db.PositionFlags(userIDFor(r))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "read position flags: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"flags": flags})
}

// handleSetPositionFlag 半字段更新一只票的标记。
//
// 不做"标记必须对应持仓"的强校验：标记可以提前打在准备买入的票上（次日建仓即生效），
// 而持仓表是每 60 秒对账一次的快照，用它当白名单会让标记时好时坏。
// 已清仓的残留由 store.PrunePositionFlags 按日清理。
func (s *Server) handleSetPositionFlag(w http.ResponseWriter, r *http.Request) {
	db := s.realDB()
	if db == nil {
		writeError(w, http.StatusServiceUnavailable, "real book not available")
		return
	}
	code := strings.TrimSpace(r.PathValue("code"))
	if code == "" {
		writeError(w, http.StatusBadRequest, "code is required")
		return
	}
	var patch positionFlagPatch
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12))
	if err := dec.Decode(&patch); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if patch.HoldOnly == nil && patch.Defensive == nil && patch.Priority == nil {
		writeError(w, http.StatusBadRequest, "empty patch: nothing to change")
		return
	}
	changed, err := db.SetPositionFlag(code, userIDFor(r), patch.HoldOnly, patch.Defensive, patch.Priority)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "write position flag: "+err.Error())
		return
	}
	// 标记要在下一个 5 分钟烘焙周期才进载体；这里把"什么时候生效"说清楚，
	// 免得 owner 以为打完立刻停卖（hold_only 在 TP_INTRADAY_ROW_KEYS 里，属日内优先级，
	// 下一轮热更即下发，不是等 15:40）。
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":      true,
		"changed": changed,
		"code":    code,
		"note":    "flag lands on the next carrier hot reload (intraday priority)",
	})
}
