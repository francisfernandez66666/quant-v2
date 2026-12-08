// §W10 板块四象限读面（2026-12-08）：当前象限 / 历史评估 / 影子参数。
//
// 三个端点都是只读（PermResearchApprove），与候选审批同一个权限位：
//
//	GET /api/research/sector-quadrant/obs    当前最新观测日的象限表（含持仓票归属）
//	GET /api/research/sector-quadrant/evals  历史评估（优化任务每跑一次一行）
//	GET /api/research/sector-quadrant/shadow 审批后写入的影子参数（未审批时 exists=false）
//
// 数据来源分工：观测/评估在 live.db（realdb），影子参数是 researchDir 下的 JSON。
// 判据数值一律来自后端（sector_quadrant_obs 的 state 列就是烘参按生效阈值算出的），
// 前端只渲染、不重算象限——两处各算一份必然漂。
// English: read-only endpoints for the sector-quadrant tab. Observations/evaluations live in
// live.db; the shadow parameter file lives under the research data dir. The quadrant label comes
// from the stored `state` column (computed by the baker with the effective thresholds) — the
// frontend never recomputes it, so there is exactly one source of truth.
package server

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"quant-trading-v2/internal/research"
	"quant-trading-v2/internal/store"
)

// heldBySector 把"持仓代码"映射到板块：返回 sector → 持有的票（6 位代码 + 名称）。
//
// 一只票可能同时属于多个板块（概念重叠），这里按 sector_members 的 L2 优先口径逐个登记，
// 同一板块内去重。持仓归属不影响任何判定，只是让"我持有的票落在哪个象限"一眼可见。
// English: maps held positions onto sectors using the L2-first membership table; display only.
func (s *Server) heldBySector(userID string, members map[string][]string) map[string][]map[string]string {
	out := map[string][]map[string]string{}
	db := s.realDB()
	if db == nil {
		return out
	}
	pos, err := db.RealPositionsForUser(userID)
	if err != nil {
		return out
	}
	// 代码 → 名称（同一代码多板块时复用）。
	nameOf := map[string]string{}
	for _, p := range pos {
		if c := code6Of(p.TsCode); c != "" {
			nameOf[c] = p.Name
		}
	}
	for sector, codes := range members {
		seen := map[string]bool{}
		for _, c := range codes {
			if _, ok := nameOf[c]; !ok || seen[c] {
				continue
			}
			seen[c] = true
			out[sector] = append(out[sector], map[string]string{"code": c, "name": nameOf[c]})
		}
	}
	return out
}

// code6Of 把 000995.SZ / 000995 归一成 6 位纯代码（与 store.code6 同规则，包内本地一份）。
// English: normalizes a ts_code to the bare 6-digit form.
func code6Of(tsCode string) string {
	head := tsCode
	if i := strings.IndexByte(head, '.'); i >= 0 {
		head = head[:i]
	}
	if len(head) == 6 {
		return head
	}
	return ""
}

// sectorQuadrantItem 把一行观测压成前端读面：缺数一律显式 null，绝不填 0。
//
// 这里最关键的一条：`rps20/mom5/mom20/crowd_pct/breadth` 在库里是 REAL 且可为 NULL，
// 结构体上的 float64 零值与"真实读数就是 0"分不开——旧实现直接输出 o.Mom5 会把 NULL
// 画成 0.00（页面上读成"板块横盘"，是假读数）。所以一律走 Has* 标志 + nullFloat。
// 单位不变：rps20/crowd_pct 是 0-100 的排名分、breadth 是 0-1、mom5/mom20 是原始比值，
// 只有 fwd5_pct/amp_pct 存的是比值需 ×100 转百分点。
// English: renders one observation row; NULL cells become JSON null instead of a fake 0.
func sectorQuadrantItem(o store.SectorQuadrantObs, shadowDoc *research.SectorQuadrantShadow, shadowSince string) map[string]any {
	item := map[string]any{
		"sector":    o.Sector,
		"rps20":     nullFloat(o.RPS20, o.HasRPS20, 1.0),
		"mom5":      nullFloat(o.Mom5, o.HasMom5, 1.0),
		"mom20":     nullFloat(o.Mom20, o.HasMom20, 1.0),
		"crowd_pct": nullFloat(o.CrowdPct, o.HasCrowdPct, 1.0),
		"breadth":   nullFloat(o.Breadth, o.HasBreadth, 1.0),
		"state":     o.State,
		"fwd5_pct":  nullFloat(o.Fwd5, o.HasFwd5, 100.0),
		"amp_pct":   nullFloat(o.AmpPct, o.HasAmpPct, 100.0),
	}
	if shadowDoc != nil && shadowSince != "" && o.Day >= shadowSince {
		item["shadow_state"] = research.ClassifySectorQuadrant(o, shadowDoc.Shadow)
	}
	return item
}

// sectorQuadrantDaysDefault 图形表回看的观测日数（最近 N 个真实观测日）。
const sectorQuadrantDaysDefault = 10

// handleSectorQuadrantObs 处理 GET /api/research/sector-quadrant/obs。
//
// 返回两块：
//   - day + sectors：最新观测日的一整张象限表（每行四维读数/象限/前瞻/振幅/本板块持仓票）；
//   - days：最近 N 个观测日的逐日分布（升序），供前端画"每天板块进四象限"的 2×2 图形表。
//     缺数一律显式 null，绝不填 0（0 是"真的没涨"，与"还没回填"是两件事）。
//
// 历史日不带 held：持仓是"此刻"的状态，把当前持仓套到历史日会编造归属。
// 观测日只取真实有 obs 行的日子（周末/节假日没有行，不能按自然日补）。
// English: serves the newest day plus the newest N observation days for the per-day matrix.
func (s *Server) handleSectorQuadrantObs(w http.ResponseWriter, r *http.Request) {
	db := s.realDB()
	if db == nil {
		writeJSON(w, 200, map[string]any{"ok": false, "reason": "live.db 未接入"})
		return
	}
	day, rows, err := db.SectorQuadrantObsLatest()
	if err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "reason": "读取观测失败: " + err.Error()})
		return
	}
	members, _ := db.SectorMemberCodes()
	held := s.heldBySector(requestUserID(r), members)
	// §W10.6 归因：审批后影子文件在盘时，用影子阈值对同一批原始读数重算一遍象限，
	// 与生效象限并排给出（只算 applied_at 当天及之后的行，之前的行本就不在观察期）。
	// 读不到/坏件按"无影子"处理：归因是旁路，不许让观测表整页读不出来。
	// English: recompute the shadow quadrant from stored raw readings for days inside the
	// observation window; a missing/corrupt shadow file just means no shadow column.
	shadowDoc, _ := research.LoadSectorQuadrantShadow(s.researchDir)
	shadowSince := ""
	if shadowDoc != nil && len(shadowDoc.AppliedAt) >= 10 {
		shadowSince = strings.ReplaceAll(shadowDoc.AppliedAt[:10], "-", "")
	}
	out := make([]map[string]any, 0, len(rows))
	for _, o := range rows {
		item := sectorQuadrantItem(o, shadowDoc, shadowSince)
		if h := held[o.Sector]; len(h) > 0 {
			item["held"] = h
		}
		out = append(out, item)
	}
	// 逐日分布：最近 N 个观测日（升序）。days 是图形表的数据源，与当前表同口径但无 held。
	nDays := sectorQuadrantDaysDefault
	if v, _ := strconv.Atoi(r.URL.Query().Get("days")); v > 0 && v <= 60 {
		nDays = v
	}
	recent, err := db.SectorQuadrantRecentDays(nDays)
	if err != nil {
		// 图形表读失败不影响当前表：降级成空 days 并留一句原因。
		// English: matrix read failure degrades to an empty series, never blocks the table.
		recent = nil
	}
	// 按 day 分桶（recent 已按 day, sector 升序）。
	byDay := make([]map[string]any, 0)
	var curDay string
	var curRows []map[string]any
	flush := func() {
		if curDay == "" {
			return
		}
		byDay = append(byDay, map[string]any{"day": curDay, "sectors": curRows})
	}
	for _, o := range recent {
		if o.Day != curDay {
			flush()
			curDay = o.Day
			curRows = make([]map[string]any, 0, 32)
		}
		curRows = append(curRows, sectorQuadrantItem(o, shadowDoc, shadowSince))
	}
	flush()
	payload := map[string]any{"ok": true, "day": day, "sectors": out,
		"days": byDay, "effective": research.DefaultSectorQuadrantParams()}
	if shadowSince != "" {
		payload["shadow_since"] = shadowSince
	}
	writeJSON(w, 200, payload)
}

// nullFloat 把"缺数"渲染成 null：ok=false 时返回 nil，否则乘 scale 输出百分点。
// English: renders "no data" as JSON null instead of a misleading 0.
func nullFloat(v float64, ok bool, scale float64) any {
	if !ok {
		return nil
	}
	return v * scale
}

// handleSectorQuadrantEvals 处理 GET /api/research/sector-quadrant/evals?limit=N。
// English: serves the newest evaluation rows.
func (s *Server) handleSectorQuadrantEvals(w http.ResponseWriter, r *http.Request) {
	db := s.realDB()
	if db == nil {
		writeJSON(w, 200, map[string]any{"ok": false, "reason": "live.db 未接入"})
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	rows, err := db.ListSectorQuadrantEvals(limit)
	if err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "reason": "读取评估失败: " + err.Error()})
		return
	}
	out := make([]map[string]any, 0, len(rows))
	for _, e := range rows {
		out = append(out, map[string]any{
			"id":             e.ID,
			"task_id":        e.TaskID,
			"offense_ret":    e.OffenseRet,
			"overheat_ret":   e.OverheatRet,
			"latent_ret":     e.LatentRet,
			"retreat_ret":    e.RetreatRet,
			"offense_t_rate": e.OffenseTRate,
			"max_dd":         e.MaxDD,
			"objective":      e.Objective,
			"created_at":     e.CreatedAt,
			"params":         rawJSON(e.ParamsJSON),
		})
	}
	writeJSON(w, 200, map[string]any{"ok": true, "evals": out})
}

// handleSectorQuadrantShadow 处理 GET /api/research/sector-quadrant/shadow。
// 不存在影子参数时 exists=false（不报错），前端据此显示"暂无影子参数"。
// English: serves the approved shadow parameter file; exists=false when none.
func (s *Server) handleSectorQuadrantShadow(w http.ResponseWriter, r *http.Request) {
	if s.researchDir == "" {
		writeJSON(w, 200, map[string]any{"ok": true, "exists": false})
		return
	}
	doc, err := research.LoadSectorQuadrantShadow(s.researchDir)
	if err != nil {
		writeJSON(w, 200, map[string]any{"ok": false, "reason": "读取影子参数失败: " + err.Error()})
		return
	}
	if doc == nil {
		writeJSON(w, 200, map[string]any{"ok": true, "exists": false})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "exists": true, "shadow": doc})
}

// rawJSON 把存库的 JSON 文本原样解成结构化值（坏串给 nil，不抛 500——读面不该因一行坏数据整页崩）。
// English: decodes a stored JSON blob for display; bad blobs become null instead of 500-ing the page.
func rawJSON(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var v any
	if json.Unmarshal([]byte(s), &v) != nil {
		return nil
	}
	return v
}
