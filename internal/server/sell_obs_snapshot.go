// sell_obs_snapshot.go — §SELL-OBS-HOTRELOAD（2026-12-18）观测落盘腿。
//
// 盒端上行 sell_obs_snapshot 事件只把同一交易日内 sell_obs 观察窗快照写到
// 账号目录的独立 JSON 文件，供云端热更脚本注入运行态参数后恢复窗口。
// 观测腿硬边界：不落账、不下单、不改风控、不推 SSE；归属只按盒子 key，
// 回报体 user_id 一律不信（由 handleQMTReport 的 case 保证）。
package server

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/cntime"
)

// sellObsSnapshot 是落盘文件的固定字段面。received_at 由服务端时钟写入，
// 与盒内快照行内 at 构成双时钟，热更 loader 两处都要校验新鲜度。
type sellObsSnapshot struct {
	Day             string `json:"day"`
	At              string `json:"at"`
	ReceivedAt      string `json:"received_at"`
	StrategyVersion string `json:"strategy_version"`
	Snapshot        string `json:"snapshot"`
}

// sellObsSnapshotLocks 按 uid 串行化同一账号的原子写，避免并发走出半文件。
var sellObsSnapshotLocks sync.Map

const sellObsSnapshotMaxBytes = 8192

// saveSellObsSnapshot 校验并原子落盘。返回 (saved, reason, err)：
// reason=invalid 与 stale_day/stale_at 均返回 200 discarded（与 qmt.go 实现一致）；err 对应 500。
func saveSellObsSnapshot(cacheDir, uid string, ev qmtReportEvent, now time.Time) (bool, string, error) {
	day := strings.TrimSpace(ev.Day)
	snap := ev.Snapshot
	if len(day) != 8 || !allDigits(day) ||
		snap == "" || len(snap) > sellObsSnapshotMaxBytes ||
		!strings.HasPrefix(snap, "SELL_OBS_SNAP ") ||
		!strings.Contains(snap, " day="+day+" ") ||
		!strings.Contains(snap, " at=") {
		return false, "invalid", nil
	}
	for _, r := range snap {
		if r < 0x20 || r > 0x7e {
			return false, "invalid", nil
		}
	}
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(ev.At))
	if err != nil {
		return false, "invalid", nil
	}
	today := now.In(cntime.Loc).Format("20060102")
	if day != today {
		return false, "stale_day", nil
	}
	path := filepath.Join(cacheDir, "accounts", uid, "sell_obs_snapshot.json")
	lock, _ := sellObsSnapshotLocks.LoadOrStore(uid, &sync.Mutex{})
	mu := lock.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	if old, err := readSellObsSnapshot(path); err == nil && old != nil &&
		old.Day == day {
		if oldAt, e := time.Parse(time.RFC3339, old.At); e == nil && oldAt.After(at) {
			return false, "stale_at", nil
		}
	}
	doc := sellObsSnapshot{
		Day:             day,
		At:              ev.At,
		ReceivedAt:      now.In(cntime.Loc).Format(time.RFC3339),
		StrategyVersion: strings.TrimSpace(ev.StrategyVersion),
		Snapshot:        snap,
	}
	body, err := json.MarshalIndent(doc, "", " ")
	if err != nil {
		return false, "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return false, "", err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(body, '\n'), 0o600); err != nil {
		return false, "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		return false, "", err
	}
	log.Printf("[trading] sell_obs_snapshot uid=%s day=%s len=%d", uid, day, len(snap))
	return true, "", nil
}

// readSellObsSnapshot 读旧文件做单调防回退；损坏按"无旧文件"处理（观测腿不阻断）。
func readSellObsSnapshot(path string) (*sellObsSnapshot, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var doc sellObsSnapshot
	if err := json.Unmarshal(raw, &doc); err != nil {
		log.Printf("[server] sell_obs_snapshot old file unreadable, overwrite: %v", err)
		return nil, err
	}
	return &doc, nil
}

func allDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
