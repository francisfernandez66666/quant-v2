// data_quality.go §ADJ-OPS（2026-12-26）：复权数据质量只读看板 API。
//
// GET /api/data_quality/adj 返回 store.AdjQualitySnapshot（schema adj-quality/v1），
// 只读查询最近审计行/数据版本/轻量覆盖率与演练记录，不写任何表（含 opslog）；
// §ADJ-QUALITY-LATENCY：按 *store.DB 单飞 + 60s TTL 缓存，消除 14GB 库重查询超时。
package server

import (
	"net/http"
	"sync"
	"time"

	"quant-trading-v2/internal/store"
)

const adjQualityCacheTTL = 60 * time.Second

type adjQualityEntry struct {
	mu        sync.Mutex
	at        time.Time
	snap      *store.AdjQualitySnapshot
	err       error
	computing bool
	done      chan struct{}
}

// adjQualityCaches §ADJ-QUALITY-LATENCY：以 *store.DB 指针为键的单飞 + 60s TTL 缓存；
// SetResearch 换库后自然不命中旧库条目，无需改 server.go（§381 行数基线锁）。
var adjQualityCaches sync.Map

// adjQualityNow 测试缝：生产默认 time.Now；单测可注入固定时钟验证 TTL。
var adjQualityNow = time.Now

// adjQualitySnapshotOf 测试缝：生产默认直接调 *store.DB.AdjQualitySnapshot；
// 单测可包一层计数验证单飞（不新增生产行为，不改响应形状）。
var adjQualitySnapshotOf = func(db *store.DB) (store.AdjQualitySnapshot, error) {
	return db.AdjQualitySnapshot("")
}

func adjQualityEntryFor(db *store.DB) *adjQualityEntry {
	if v, ok := adjQualityCaches.Load(db); ok {
		return v.(*adjQualityEntry)
	}
	v, _ := adjQualityCaches.LoadOrStore(db, &adjQualityEntry{})
	return v.(*adjQualityEntry)
}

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
	e := adjQualityEntryFor(s.researchDB)
	e.mu.Lock()
	// 缓存命中：60s TTL 内直接回上次成功快照，不重复扫 14GB 研究库。
	if e.snap != nil && adjQualityNow().Sub(e.at) < adjQualityCacheTTL {
		snap := *e.snap
		e.mu.Unlock()
		writeJSON(w, 200, snap)
		return
	}
	// 单飞等待：已有请求在重算时只等其完成，避免并发请求同时打爆数据库。
	if e.computing {
		done := e.done
		e.mu.Unlock()
		select {
		case <-done:
		case <-r.Context().Done():
			return
		}
		e.mu.Lock()
		snap, err := e.snap, e.err
		e.mu.Unlock()
		if snap != nil {
			writeJSON(w, 200, *snap)
			return
		}
		msg := "读取复权质量快照失败"
		if err != nil {
			msg += ": " + err.Error()
		}
		writeJSON(w, 503, map[string]interface{}{"ok": "0", "error": msg})
		return
	}
	e.computing = true
	done := make(chan struct{})
	e.done = done
	e.mu.Unlock()

	snap, err := adjQualitySnapshotOf(s.researchDB)
	e.mu.Lock()
	e.computing = false
	if err == nil {
		cp := snap
		e.snap = &cp
		e.at = adjQualityNow()
		e.err = nil
	} else {
		// 失败不缓存、不覆盖旧快照、不更新 at，下次请求仍会真实重算。
		e.err = err
	}
	close(done)
	e.mu.Unlock()

	if err != nil {
		writeJSON(w, 503, map[string]interface{}{
			"ok":    "0",
			"error": "读取复权质量快照失败: " + err.Error(),
		})
		return
	}
	writeJSON(w, 200, snap)
}
