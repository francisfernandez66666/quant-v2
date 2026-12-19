// flow_status_cloud.go — §FLOW-INGEST-PUSH（S5）/api/status.flow 的 12 个观测键。
//
// 缺数一律 known=false、不填伪造的 0；不新增路由，只并入既有 flow 子对象。
// English: cloud flow observability keys merged into the existing /api/status.flow object.
package server

import (
	"time"
)

// ageSec 计算 RFC3339 时间戳到 now 的秒级年龄；解析失败返回 ok=false。
func ageSec(raw string, now time.Time) (int, bool) {
	if raw == "" {
		return 0, false
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return 0, false
	}
	age := now.Sub(t).Seconds()
	if age < 0 {
		age = 0
	}
	return int(age), true
}

// fillCloudFlowReadout 填 12 键：market 4 / sector 4 / collector 4。
func (s *Server) fillCloudFlowReadout(out map[string]interface{}, now time.Time) {
	out["flow_cloud_market_known"] = false
	out["flow_cloud_sector_known"] = false
	if s.researchDB == nil {
		return
	}
	day := dayCompactCN(now)
	if m, ok := s.researchDB.GetCompleteFlowMarketSnapshot(day, now); ok {
		out["flow_cloud_market_known"] = true
		out["flow_cloud_market_phase"] = m.Phase
		out["flow_cloud_market_day"] = m.TradeDate
		if age, ok := ageSec(m.CompleteAt, now); ok {
			out["flow_cloud_market_age_sec"] = age
		}
	}
	if rows, ok := s.researchDB.GetCompleteFlowSectorSnapshot(day, now); ok {
		out["flow_cloud_sector_known"] = true
		out["flow_cloud_sector_phase"] = rows[0].Phase
		out["flow_cloud_sector_count"] = len(rows)
		if age, ok := ageSec(rows[0].CompleteAt, now); ok {
			out["flow_cloud_sector_age_sec"] = age
		}
	}
	list, err := s.researchDB.ListFlowCollectors()
	if err != nil {
		return
	}
	out["flow_collector_registered"] = len(list)
	enabled := 0
	var revision int
	var seen string
	for _, c := range list {
		if v, ok := c["enabled"].(bool); ok && v {
			enabled++
		}
		if v, ok := c["control_revision"].(int); ok && v > revision {
			revision = v
		}
		if v, ok := c["last_seen_at"].(string); ok && v != "" && (seen == "" || v > seen) {
			seen = v
		}
	}
	out["flow_collector_enabled"] = enabled
	out["flow_collector_control_revision"] = revision
	if seen != "" {
		if age, ok := ageSec(seen, now); ok {
			out["flow_collector_last_seen_age_sec"] = age
		}
	}
}

func dayCompactCN(t time.Time) string {
	return t.In(time.FixedZone("CST", 8*3600)).Format("20060102")
}
