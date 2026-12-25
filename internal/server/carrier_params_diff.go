// carrier_params_diff.go — §PARAMS-AUDIT（2026-12-11 ITEM-①）烘参逐键 diff 只读端点。
//
// 为什么需要这一层：烘焙器每次出一版都会改一批 params 键，但"这次改了哪几个键、从什么值变成
// 什么值"以前只留在运维的终端滚动里。`carrier_hot_reload_gz.py` 现在会在成功出口把
// `<CARRIER_OUT_DIR>/.params/<version>.json`（快照）与 `<version>.diff.json`（逐键差异）落盘；
// 本端点把那份 diff 原样读出来给前端，**只读、绝不改任何值、绝不影响烘焙**。
//
// 读面纪律（方案 §2.3.3）：读不到 diff 文件时返回 `available=false` + 空清单，绝不 500；
// 因此前端可以无条件轮询它，而不会被一次"文件还没写出来"打白屏。
//
// English: read-only endpoint for the baked-params per-key diff. It never mutates anything and
// returns available=false (instead of 500) when the diff file is absent, per plan §2.3.3.
package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"quant-trading-v2/internal/cntime"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// carrierParamsDiffNameRe 版本号形状：`v<数字>-<YYYYMMDD>`（与 `allocate_version` 的 `v%02d-%s` 同源）。
// 用正则解析数字部分，绝不按字符串排序——版本号跨 99 之后 `v100` 字典序会排在 `v99` 前面。
// English: parse the numeric part; a lexical sort breaks once the counter passes 99.
var carrierParamsDiffNameRe = regexp.MustCompile(`^v(\d+)-(\d{8})$`)

// carrierParamsDiffDir 解析快照目录：`CARRIER_OUT_DIR` 环境变量优先（与烘焙器同源），
// 否则回落到 `<cacheDir>/carrier_build_out/.params`（生产默认布局）。
// English: CARRIER_OUT_DIR wins (same env as the baker), else the default DataDir layout.
func (s *Server) carrierParamsDiffDir() string {
	if v := strings.TrimSpace(os.Getenv("CARRIER_OUT_DIR")); v != "" {
		return filepath.Join(v, ".params")
	}
	if s.cacheDir == "" {
		return ""
	}
	return filepath.Join(s.cacheDir, "carrier_build_out", ".params")
}

// carrierParamsDiffLatest 返回目录里数字序号最大的那版（用 `v<n>` 的 n 比较，不按 mtime：
// 快照是按版本落盘的，mtime 会被一次手工 touch 骗过，而版本序号是单调分配的）。
// English: pick the max numeric counter, not the newest mtime (mtime can be touched).
func carrierParamsDiffLatest(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	best, bestN, bestDay := "", -1, ""
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".diff.json") {
			continue
		}
		ver := strings.TrimSuffix(name, ".diff.json")
		m := carrierParamsDiffNameRe.FindStringSubmatch(ver)
		if m == nil {
			continue
		}
		n, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		day := m[2]
		// 先比日（跨日一定更新），同日再比序号；两个都单调，取最大。
		if day > bestDay || (day == bestDay && n > bestN) {
			best, bestN, bestDay = ver, n, day
		}
	}
	return best
}

// carrierParamsDiffDoc 一份 diff 文件的顶层结构（与 Python `write_params_diff` 逐键对齐）。
// 这里只声明端点需要的字段，其余原样透传给前端（`Available`/`Path` 是端点自己加的）。
// English: mirrors the Python diff JSON; unknown fields are forwarded verbatim to the frontend.
type carrierParamsDiffDoc struct {
	FromVersion     string                   `json:"from_version"`
	ToVersion       string                   `json:"to_version"`
	Day             string                   `json:"day"`
	Changed         []map[string]interface{} `json:"changed"`
	Added           []map[string]interface{} `json:"added"`
	Removed         []map[string]interface{} `json:"removed"`
	ChangedTotal    int                      `json:"changed_total"`
	ChangedBySource map[string]int           `json:"changed_by_source"`
}

// handleCarrierParamsDiff §PARAMS-AUDIT（GET /api/qmt/carrier/params-diff?version=）。
//
// `version` 缺省取最新一版；给了但不存在的版本号同样按 `available=false` 返回（不 404：
// 前端一次轮询要不要 404 分支只会让读面更脆）。响应始终带 `checked_at` 供对账。
// English: version defaults to the latest; an unknown version yields available=false (never 404).
func (s *Server) handleCarrierParamsDiff(w http.ResponseWriter, r *http.Request) {
	dir := s.carrierParamsDiffDir()
	want := strings.TrimSpace(r.URL.Query().Get("version"))
	ver := want
	if ver == "" {
		ver = carrierParamsDiffLatest(dir)
	}
	resp := map[string]interface{}{
		"available":  false,
		"version":    ver,
		"versions":   carrierParamsDiffVersions(dir),
		"checked_at": cntime.Now().Format("2006-01-02 15:04:05"),
	}
	if ver == "" {
		// 一版都没烘过（首装/目录还没建）：空态，不是错误。
		writeJSON(w, 200, resp)
		return
	}
	path := filepath.Join(dir, ver+".diff.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		// 版本存在但 diff 缺（老部署/被清）⇒ 如实空态，绝不 500。
		writeJSON(w, 200, resp)
		return
	}
	var doc carrierParamsDiffDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		// 半截/坏件同样按空态处理（下一次刷新可能就好了）。
		writeJSON(w, 200, resp)
		return
	}
	// 三键为空时给空数组而不是 null，前端 map/表格不必再兜一次（与 §CAP-CONSISTENCY 同纪律）。
	if doc.Changed == nil {
		doc.Changed = []map[string]interface{}{}
	}
	if doc.Added == nil {
		doc.Added = []map[string]interface{}{}
	}
	if doc.Removed == nil {
		doc.Removed = []map[string]interface{}{}
	}
	if doc.ChangedBySource == nil {
		doc.ChangedBySource = map[string]int{}
	}
	resp["available"] = true
	resp["from_version"] = doc.FromVersion
	resp["to_version"] = doc.ToVersion
	resp["day"] = doc.Day
	resp["changed"] = doc.Changed
	resp["added"] = doc.Added
	resp["removed"] = doc.Removed
	resp["changed_total"] = doc.ChangedTotal
	resp["changed_by_source"] = doc.ChangedBySource
	resp["path"] = path
	writeJSON(w, 200, resp)
}

// carrierParamsDiffVersions 列出目录里已有的版本号（升序，供前端下拉/排障）。
// 这里常驻一个导出函数，是因为 §330 门禁也要用它核对"最新一版"的选取口径。
// English: ascending list of baked versions; also consumed by the §330 gate to verify latest pick.
func carrierParamsDiffVersions(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return []string{}
	}
	type vn struct {
		ver string
		day string
		n   int
	}
	list := []vn{}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".diff.json") {
			continue
		}
		ver := strings.TrimSuffix(name, ".diff.json")
		m := carrierParamsDiffNameRe.FindStringSubmatch(ver)
		if m == nil {
			continue
		}
		n, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		list = append(list, vn{ver: ver, day: m[2], n: n})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].day != list[j].day {
			return list[i].day < list[j].day
		}
		return list[i].n < list[j].n
	})
	out := make([]string, 0, len(list))
	for _, it := range list {
		out = append(out, it.ver)
	}
	return out
}
