// market_side_broadcast_20261202_test.go — §POSITION-LAYER A7 行为锁。
//
// 缺陷本体（1:N 之前看不出来）：侧策略的采样与决策是**每个引擎各跑一遍**，结果落在各自的
// dataDir 下。第二个账号接进来后，同一个市场会出现 N 种侧策略。四把锁：
//
//	① 租约：别人持有且新鲜 ⇒ 本引擎不采样（sideHolder=false）；租约陈旧 ⇒ 可接管；
//	② 跟随：读根级真源填自己的 sideState（5 秒缓存），读不到就保持原状、绝不自算；
//	③ 持租约者写根级真源（writeMarketSidePolicy），内容与账号目录那份同构；
//	④ 脏表：seq 单调递增、kinds 去重、market 广播位不被覆盖、账号级追加本 uid。
package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/signalctl"
)

// marketEngine 最小装配：只带 A7 需要的字段（不建真引擎，避免整套依赖）。
func marketEngine(t *testing.T, root string) *Engine {
	t.Helper()
	e := &Engine{}
	e.dataDir = filepath.Join(root, "accounts", "u_a")
	e.marketSidePaths(e.dataDir)
	return e
}

func writeLease(t *testing.T, path string, pid int, epoch int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(fmt.Sprintf("%d|%d", pid, epoch)), 0o644); err != nil {
		t.Fatalf("write lease: %v", err)
	}
}

func TestMarketSideLeaseRespectsFreshHolder(t *testing.T) {
	root := t.TempDir()
	e := marketEngine(t, root)
	now := time.Now()
	// 另一个"进程"持有且心跳新鲜 ⇒ 本引擎不采样。
	writeLease(t, e.marketLeasePath, 999999, now.Unix())
	if e.sideHolder(now) {
		t.Fatal("别人持有新鲜租约时不该抢采样权")
	}
	// 租约陈旧（>90s）⇒ 可接管。
	writeLease(t, e.marketLeasePath, 999999, now.Add(-2*marketSideLeaseStale).Unix())
	if !e.sideHolder(now) {
		t.Fatal("租约陈旧时必须能接管（否则崩溃后永远没人采样）")
	}
	// 自己持有后，即使文件被别人打回旧 pid 也不该每轮来回抢（心跳窗内直接返回 true）。
	if !e.sideHolder(now.Add(5 * time.Second)) {
		t.Fatal("心跳窗内应稳定持有")
	}
}

func TestMarketSideFollowerReadsRootAndKeepsStateOnMiss(t *testing.T) {
	root := t.TempDir()
	e := marketEngine(t, root)
	st := signalctl.SidePolicyState{Enabled: true, Mode: signalctl.SidePolicyBull,
		Day: time.Now().Format("20060102"), AllowNew: true, AllowAdd: true,
		TargetMultiplier: 1.15, Reason: "market"}
	body, _ := json.Marshal(st)
	if err := os.WriteFile(e.marketSidePath, body, 0o644); err != nil {
		t.Fatalf("写根级真源: %v", err)
	}
	now := time.Now()
	if !e.followMarketSide(now) {
		t.Fatal("根级真源存在时必须能读到")
	}
	if got := e.SidePolicySnapshot(); got.Mode != signalctl.SidePolicyBull || got.TargetMultiplier != 1.15 {
		t.Fatalf("跟随者没拿到市场级状态：%+v", got)
	}
	// 读不到（删掉文件 + 过缓存窗）⇒ 保持原状，返回 false，绝不自算。
	_ = os.Remove(e.marketSidePath)
	if e.followMarketSide(now.Add(marketSideFollowTTL + time.Second)) {
		t.Fatal("文件没了却报读到了")
	}
	if got := e.SidePolicySnapshot(); got.Mode != signalctl.SidePolicyBull {
		t.Fatalf("读不到时不该清空/改写本地状态：%+v", got)
	}
}

func TestMarketSideWriterEmitsRootFile(t *testing.T) {
	root := t.TempDir()
	e := marketEngine(t, root)
	st := signalctl.SidePolicyState{Enabled: true, Mode: signalctl.SidePolicyBear,
		Day: time.Now().Format("20060102"), Reason: "writer"}
	e.writeMarketSidePolicy(st)
	raw, err := os.ReadFile(e.marketSidePath)
	if err != nil {
		t.Fatalf("持租约者没写根级真源: %v", err)
	}
	var got signalctl.SidePolicyState
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("根级真源不是 JSON: %v", err)
	}
	if got.Mode != signalctl.SidePolicyBear || got.Reason != "writer" {
		t.Fatalf("根级真源内容不对：%+v", got)
	}
}

func TestCarrierUrgentMergesBySeq(t *testing.T) {
	root := t.TempDir()
	e := marketEngine(t, root)
	now := time.Now()
	e.markCarrierUrgent(now, "side_policy", true)
	doc := readUrgentDoc(t, e.marketUrgentPath)
	if doc["seq"].(float64) != 1 || doc["market"].(bool) != true {
		t.Fatalf("第一条脏表不对：%v", doc)
	}
	// 账号级追加：market 不被覆盖成 false，accounts 里有本 uid。
	e.markCarrierUrgent(now, "risk_list", false)
	doc = readUrgentDoc(t, e.marketUrgentPath)
	if doc["seq"].(float64) != 2 {
		t.Fatalf("seq 必须单调递增：%v", doc["seq"])
	}
	if doc["market"].(bool) != true {
		t.Fatal("账号级写入不许把 market 广播位抹掉")
	}
	accts, _ := doc["accounts"].([]interface{})
	if len(accts) != 1 || accts[0].(string) != "u_a" {
		t.Fatalf("账号级写入应追加本 uid：%v", doc["accounts"])
	}
	kinds, _ := doc["kinds"].([]interface{})
	if len(kinds) != 2 {
		t.Fatalf("kinds 应去重累积：%v", kinds)
	}
}

func readUrgentDoc(t *testing.T, path string) map[string]interface{} {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读脏表失败: %v", err)
	}
	var doc map[string]interface{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("脏表不是 JSON: %v", err)
	}
	return doc
}
