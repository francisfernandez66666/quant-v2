// data_quality.go §ADJ-OPS（2026-12-26）：复权数据质量只读看板 API。
//
// GET /api/data_quality/adj 返回 store.AdjQualitySnapshot（schema adj-quality/v1），
// 只读查询最近审计行/数据版本/轻量覆盖率与演练记录，不写任何表（含 opslog）。
package server

import (
	"net/http"
)

// handleDataQualityAdj 处理只读看板接口 /api/data_quality/adj。
// 研究库未接入或读取失败统一返回 503 + 原因，绝不伪造空快照或健康读数。
func (s *Server) handleDataQualityAdj(w http.ResponseWriter, r *http.Request) {
	if s.researchDB == nil {
		writeJSON(w, 503, map[string]interface{}{
			"ok":    "0",
			"error": "研究库未接入：无法读取复权质量快照",
		})
		return
	}
	snap, err := s.researchDB.AdjQualitySnapshot("")
	if err != nil {
		writeJSON(w, 503, map[string]interface{}{
			"ok":    "0",
			"error": "读取复权质量快照失败: " + err.Error(),
		})
		return
	}
	writeJSON(w, 200, snap)
}
