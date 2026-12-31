// signal_heat.go — §CAPITAL-TURNOVER-OBS 信号热度只读事件存储（2026-12-31）。
//
// 盒端 SIGNAL_HEAT v=1 只读候选行经 report_uplink cursor-only 上行为
// <cacheDir>/accounts/<uid>/signal_heat.json：单调 at、原子替换、仅当前 uid，
// 不写数据库/fills/positions/cash，不推 SSE。
package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"quant-trading-v2/internal/cntime"
)

const (
	signalHeatMaxBytes = 8192
	signalHeatMaxRows  = 32
	signalHeatType     = "signal_heat"
)

var signalHeatLocks sync.Map // uid -> *sync.Mutex

func signalHeatLock(uid string) *sync.Mutex {
	v, _ := signalHeatLocks.LoadOrStore(uid, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// signalHeatRecord 一条只读热度事件读数。
type signalHeatRecord struct {
	Type            string    `json:"type"`
	UserID          string    `json:"user_id"`
	Day             string    `json:"day"`
	At              time.Time `json:"at"`
	StrategyVersion string    `json:"strategy_version,omitempty"`
	Snapshot        string    `json:"snapshot,omitempty"`
	Lines           []string  `json:"lines,omitempty"`
}

// parseSignalHeatEvent 解析盒端热度只读日志事件：严格校验类型/非空快照/北京日与可打印 ASCII 行，
// 任一项不合法即弃权（返回原因，不写文件、不触碰账本）。
func parseSignalHeatEvent(ev qmtReportEvent, at time.Time) (signalHeatRecord, string) {
	if ev.Type != signalHeatType || ev.Snapshot == "" {
		return signalHeatRecord{}, "empty"
	}
	if len(ev.Snapshot) > signalHeatMaxBytes {
		return signalHeatRecord{}, "too_large"
	}
	day := strings.TrimSpace(ev.Day)
	if len(day) != 8 {
		return signalHeatRecord{}, "bad_day"
	}
	lines := []string{}
	for _, ln := range strings.Split(ev.Snapshot, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" || !strings.HasPrefix(ln, "SIGNAL_HEAT v=1 ") {
			continue
		}
		if len(ln) > 512 || !isPrintableASCII(ln) {
			return signalHeatRecord{}, "bad_line"
		}
		lines = append(lines, ln)
		if len(lines) > signalHeatMaxRows {
			lines = lines[len(lines)-signalHeatMaxRows:]
		}
	}
	if len(lines) == 0 {
		return signalHeatRecord{}, "no_rows"
	}
	return signalHeatRecord{
		Type: signalHeatType, UserID: ev.UserID, Day: day, At: at,
		StrategyVersion: ev.StrategyVersion, Snapshot: ev.Snapshot, Lines: lines,
	}, "ok"
}

// isPrintableASCII 严格校验盒端上行日志行：非可打印 ASCII 一律拒收，防脏字符进只读事件文件。
func isPrintableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func signalHeatPath(cacheDir, uid string) string {
	return filepath.Join(cacheDir, "accounts", uid, "signal_heat.json")
}

// saveSignalHeat 原子写入只读热度事件文件；at 必须单调递增（同日）。
func saveSignalHeat(cacheDir, uid string, ev qmtReportEvent, now time.Time) (bool, string, error) {
	if cacheDir == "" || uid == "" || filepath.Base(uid) != uid {
		return false, "bad_scope", fmt.Errorf("invalid cache dir or uid")
	}
	rec, why := parseSignalHeatEvent(ev, now)
	if why != "ok" {
		return false, why, nil
	}
	bjDay := now.In(cntime.Loc).Format("20060102")
	if rec.Day != bjDay {
		return false, "day_mismatch", nil
	}
	mu := signalHeatLock(uid)
	mu.Lock()
	defer mu.Unlock()
	path := signalHeatPath(cacheDir, uid)
	var existing signalHeatRecord
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &existing); err != nil {
			return false, "corrupt_existing", nil
		}
		if existing.At.After(rec.At) || existing.At.Equal(rec.At) {
			return false, "non_monotonic", nil
		}
	}
	encoded, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return false, "marshal", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return false, "mkdir", err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, encoded, 0o600); err != nil {
		return false, "write", err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return false, "chmod", err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return false, "rename", err
	}
	return true, "ok", nil
}

// readSignalHeat 读当前账号只读热度事件（缺失返 nil，不画 0）。
func readSignalHeat(cacheDir, uid string) (*signalHeatRecord, error) {
	if cacheDir == "" || uid == "" || filepath.Base(uid) != uid {
		return nil, nil
	}
	b, err := os.ReadFile(signalHeatPath(cacheDir, uid))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var rec signalHeatRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}
