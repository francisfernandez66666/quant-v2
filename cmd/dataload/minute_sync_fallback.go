// minute_sync_fallback.go — §MINUTE-K-BOX（2026-12-22 P4）盒传主源判据。
//
// 云端 `minute_ingest_state.json` 是服务端 ingest 写的只读观测文件（`<DATA_DIR>/minute_ingest_state.json`）。
// 夜间 `minute_sync` 只把它当“盒传是否新鲜”的读数：
//   - 最近交易日状态存在、source=box、boxes 非空且 last_at 在当日收盘后且在 12h 窗口内；
//   - 该交易日缺根代码占比 ≤10%（覆盖 ≥90%）⇒ 打 `MINUTE-SYNC SKIP reason=box_primary` 跳过外部抓取；
//   - 有更大缺口 ⇒ 只把缺根代码交给外部兜底（`MINUTE-SYNC MODE=gapfill missing=...`）。
//
// 状态缺失/损坏/过期一律 fail-open 回落既有外部抓取（绝不因观测文件坏掉让动量回放断粮）。
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"quant-trading-v2/internal/cntime"
)

const (
	minuteIngestStateName = "minute_ingest_state.json"
	minuteBoxMinBars      = 48
	minuteBoxCoveragePct  = 90
	minuteBoxFreshWindow  = 12 * time.Hour
)

type minuteIngestBoxState struct {
	Rows   int    `json:"rows"`
	Codes  int    `json:"codes"`
	LastAt string `json:"last_at"`
}

type minuteIngestDayState struct {
	Source string                          `json:"source"`
	LastAt string                          `json:"last_at"`
	Boxes  map[string]minuteIngestBoxState `json:"boxes"`
}

// minuteStateDir 解出状态文件目录：显式 DataDir 优先，其次环境变量 QUANT_DATA_DIR。
func minuteStateDir(o minuteSyncOpts) string {
	if o.DataDir != "" {
		return o.DataDir
	}
	return os.Getenv("QUANT_DATA_DIR")
}

// loadMinuteIngestFresh 判断 expectedDay 的盒传状态是否新鲜可用。
// 返回 (fresh, boxes, reason)；reason 仅用于日志读数（missing_dir/read_error/bad_json/no_day/stale_box）。
func loadMinuteIngestFresh(dataDir, expectedDay string, now time.Time) (bool, int, string) {
	if dataDir == "" {
		return false, 0, "no_data_dir"
	}
	path := filepath.Join(dataDir, minuteIngestStateName)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, 0, "missing"
		}
		return false, 0, "read_error"
	}
	var doc map[string]minuteIngestDayState
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false, 0, "bad_json"
	}
	entry, ok := doc[expectedDay]
	if !ok || entry.Source != "box" || len(entry.Boxes) == 0 {
		return false, 0, "no_day"
	}
	lastAt, err := time.Parse(time.RFC3339, entry.LastAt)
	if err != nil {
		return false, 0, "bad_last_at"
	}
	local := lastAt.In(cntime.Loc)
	if local.Hour()*60+local.Minute() < 15*60 {
		return false, 0, "before_close"
	}
	age := now.Sub(lastAt)
	if age < -5*time.Minute || age > minuteBoxFreshWindow {
		return false, 0, "stale_box"
	}
	return true, len(entry.Boxes), ""
}

// minuteBoxCoverageOK 覆盖判据：缺根代码占比 ≤10%（覆盖 ≥90%）即认为盒传主源已接管。
func minuteBoxCoverageOK(total, missing int) bool {
	if total <= 0 {
		return false
	}
	return (total-missing)*100 >= total*minuteBoxCoveragePct
}

// describeMinuteBoxCoverage 纯读数（日志/测试用）。
func describeMinuteBoxCoverage(total, missing int) string {
	return fmt.Sprintf("covered=%d missing=%d total=%d pct=%d",
		total-missing, missing, total, minuteBoxCoveragePct)
}
