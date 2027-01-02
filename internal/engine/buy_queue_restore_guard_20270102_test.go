// buy_queue_restore_guard_20270102_test.go — §503 §BUY-QUEUE-RESTORE-GUARD 行为锁：
// 跨日/超龄/未过准入的恢复项一律丢弃并留审计行；同日新鲜项重算 StalenessMs 后入队；
// 崩溃安全（未消费项保留在文件，重启按剩余重放不重复）。
package engine

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/trading"
)

func guardEngine(t *testing.T, maxAgeSec int) *Engine {
	t.Helper()
	e := newPinnedEngine()
	qcfg := config.DefaultQMTConfig()
	qcfg.Enabled = true
	qcfg.MaxBuyQueueRestoreAgeSec = maxAgeSec
	e.qmtCtrl = newPinnedController(nil, nil, "u_guard", qcfg, nil)
	return e
}

func guardRow(sid, code, strategy string, created time.Time, staleMs int64) persistedBuyTask {
	return persistedBuyTask{
		Req: trading.OrderRequest{
			SignalID: sid, Code: code, Side: "买入", Price: 10, Qty: 1000,
			CreatedAt: created.Format(time.RFC3339), StalenessMs: staleMs,
		},
		Sig: combat_agent.Signal{
			ID: sid, Code: code, Name: code, Strategy: strategy, StrategyType: strategy,
			Direction: "做多", Action: "买入", Price: 10,
		},
		SnapshotAt: created.Format(time.RFC3339),
	}
}

func writeGuardFile(t *testing.T, path string, rows []persistedBuyTask) {
	t.Helper()
	raw, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0644); err != nil {
		t.Fatal(err)
	}
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &buf
}

// TestBuyQueueRestoreCrossDayDropped A15：CreatedAt 昨日 → 丢弃 + 审计行 + 不入队。
func TestBuyQueueRestoreCrossDayDropped(t *testing.T) {
	buf := captureLog(t)
	e := guardEngine(t, 3600)
	e.buyQueuePath = filepath.Join(t.TempDir(), "buy_queue_pending.json")
	yesterday := liveTestNow().AddDate(0, 0, -1)
	writeGuardFile(t, e.buyQueuePath, []persistedBuyTask{
		guardRow("buy:600000:dragon:20270101", "600000.SH", "dragon", yesterday, 100),
	})
	ch := make(chan buyTask, 8)
	e.restoreBuyQueue(ch)
	if len(ch) != 0 {
		t.Fatalf("跨日恢复项不得入队, got %d", len(ch))
	}
	if !strings.Contains(buf.String(), "cross_day") || !strings.Contains(buf.String(), "600000.SH") {
		t.Fatalf("跨日丢弃应留审计行（含 cross_day/code）: %s", buf.String())
	}
	if _, err := os.Stat(e.buyQueuePath); !os.IsNotExist(err) {
		t.Fatal("全部丢弃后文件应被清理")
	}
}

// TestBuyQueueRestoreAgeGuardAndStaleness A16：超龄丢弃；同日新鲜入队且 StalenessMs 重算。
func TestBuyQueueRestoreAgeGuardAndStaleness(t *testing.T) {
	buf := captureLog(t)
	e := guardEngine(t, 60)
	e.buyQueuePath = filepath.Join(t.TempDir(), "buy_queue_pending.json")
	now := liveTestNow()
	writeGuardFile(t, e.buyQueuePath, []persistedBuyTask{
		guardRow("buy:600001:dragon:20270102", "600001.SH", "dragon", now.Add(-120*time.Second), 100),
		guardRow("buy:600002:dragon:20270102", "600002.SH", "dragon", now.Add(-10*time.Second), 500),
	})
	ch := make(chan buyTask, 8)
	e.restoreBuyQueue(ch)
	if len(ch) != 1 {
		t.Fatalf("超龄项应丢弃、新鲜项应入队 1 笔, got %d", len(ch))
	}
	if !strings.Contains(buf.String(), "too_old") {
		t.Fatalf("超龄丢弃应留审计行: %s", buf.String())
	}
	got := <-ch
	if got.req.SignalID != "buy:600002:dragon:20270102" {
		t.Fatalf("应恢复新鲜项, got %s", got.req.SignalID)
	}
	if got.req.StalenessMs < 10000 || got.req.StalenessMs > 11000 {
		t.Fatalf("StalenessMs 应按快照时刻→当前重算（500+10000 附近）, got %d", got.req.StalenessMs)
	}
}

// TestBuyQueueRestoreAdmissionRefused A18：未过当前 signalctl 准入 → 丢弃并留因。
func TestBuyQueueRestoreAdmissionRefused(t *testing.T) {
	buf := captureLog(t)
	e := guardEngine(t, 3600)
	e.buyQueuePath = filepath.Join(t.TempDir(), "buy_queue_pending.json")
	now := liveTestNow()
	// momentum 不在默认全集（必须显式列名）→ AdmitStrategy 拒。
	writeGuardFile(t, e.buyQueuePath, []persistedBuyTask{
		guardRow("buy:600003:momentum:20270102", "600003.SH", "momentum", now.Add(-5*time.Second), 0),
	})
	ch := make(chan buyTask, 8)
	e.restoreBuyQueue(ch)
	if len(ch) != 0 {
		t.Fatalf("未过准入的恢复项不得入队, got %d", len(ch))
	}
	if !strings.Contains(buf.String(), "reason=admission:") {
		t.Fatalf("准入拒绝应留因: %s", buf.String())
	}
}

// TestBuyQueueCrashSafeRemainingReplay A17：消费 1/3 后崩溃重启 → 剩余 2 笔仍在文件且重放不重复。
func TestBuyQueueCrashSafeRemainingReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "buy_queue_pending.json")
	e := guardEngine(t, 3600)
	e.buyQueuePath = path
	now := liveTestNow()
	writeGuardFile(t, path, []persistedBuyTask{
		guardRow("buy:600010:dragon:20270102", "600010.SH", "dragon", now.Add(-5*time.Second), 0),
		guardRow("buy:600011:dragon:20270102", "600011.SH", "dragon", now.Add(-5*time.Second), 0),
		guardRow("buy:600012:dragon:20270102", "600012.SH", "dragon", now.Add(-5*time.Second), 0),
	})
	ch := make(chan buyTask, 8)
	e.restoreBuyQueue(ch)
	if len(ch) != 3 {
		t.Fatalf("应恢复 3 笔, got %d", len(ch))
	}
	first := <-ch
	e.markBuyQueueConsumed(first) // 消费 1/3 后模拟崩溃
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("崩溃后剩余集合文件应仍在: %v", err)
	}
	var rem []persistedBuyTask
	if err := json.Unmarshal(raw, &rem); err != nil || len(rem) != 2 {
		t.Fatalf("剩余集合应为 2 笔, got %d err=%v", len(rem), err)
	}
	// 重启：新引擎按剩余 2 笔重放，不得重放已消费的那笔。
	e2 := guardEngine(t, 3600)
	e2.buyQueuePath = path
	ch2 := make(chan buyTask, 8)
	e2.restoreBuyQueue(ch2)
	if len(ch2) != 2 {
		t.Fatalf("重启应只重放剩余 2 笔, got %d", len(ch2))
	}
	for _, want := range []string{"buy:600011:dragon:20270102", "buy:600012:dragon:20270102"} {
		got := <-ch2
		if got.req.SignalID != want {
			t.Fatalf("重放顺序/集合不符, got %s want %s", got.req.SignalID, want)
		}
	}
}
