// market_side_broadcast.go — §POSITION-LAYER A7（2026-12-02 owner D4）：
// **市场级的侧策略只有一份真源，N 个账号读同一份**。
//
// 缺陷本体（1:N 之前看不出来）：`side_policy_latest.json` 落在**每个引擎自己的 dataDir** 下，
// 采样（`sampleSideFlow`）与决策（`updateSidePolicy`）也是每个引擎各跑一遍。今天只有一个
// 账号所以"结果自然一致"；第二个账号接进来之后，N 个引擎会各自攒桶、各自判 bull/bear、
// 各自 latch 到 14:00 —— 同一个市场出现 N 种侧策略，A 被禁新仓、B 照买。
//
// 修法（与方案 §2.9 一半 A 一致，落到最小可实施面）：
//
//	① **租约**：根级 `<DATA_DIR>/market_side_policy.lease`（`pid|epoch`，30 秒心跳，
//	   陈旧 90 秒可接管）。**不许**用"引擎指针最小/成员最多"当采样主——A3-1 拆引擎后它会随机漂移。
//	② **只有持租约的引擎**采样与决策，并把结果写到根级 `<DATA_DIR>/market_side_policy.json`；
//	   它自己的账号目录那份照旧写（盒子/热更链的迁移期兼容）。
//	③ **跟随者不采样、不决策**，只读根级那份（mtime+sha 缓存 ≤5 秒）填自己的 `sideState`。
//	   读不到 ⇒ 保持自己当前状态（与今天"读不到 latest"同一条兜底），**绝不自算**。
//	④ 账号级的东西（`posRel` 象限、持仓负面名单、止盈阶梯）**不进这里**：那是"我的仓位"，
//	   不是"这个市场"。
package engine

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/signalctl"
)

const (
	// marketSideLeaseHeartbeat 心跳间隔：持租约者每隔这么久重写一次租约。
	marketSideLeaseHeartbeat = 30 * time.Second
	// marketSideLeaseStale 超过这么久没心跳 ⇒ 租约可被接管（进程崩溃/重启后的自愈窗口）。
	marketSideLeaseStale = 90 * time.Second
	// marketSideFollowTTL 跟随者读根级文件的缓存窗（避免 5 秒一个打分轮就 stat+read 一次）。
	marketSideFollowTTL = 5 * time.Second
)

// marketSideLease 租约文件的内容（两段式，刻意不用 JSON：它要在只读盘坏掉时也能一眼看懂）。
type marketSideLease struct {
	PID   int
	Epoch int64
}

// parseMarketSideLease 解析 `pid|epoch`；坏行返回 ok=false（＝可接管）。
func parseMarketSideLease(raw string) (marketSideLease, bool) {
	parts := strings.Split(strings.TrimSpace(raw), "|")
	if len(parts) != 2 {
		return marketSideLease{}, false
	}
	pid, err1 := strconv.Atoi(parts[0])
	epoch, err2 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil || pid <= 0 || epoch <= 0 {
		return marketSideLease{}, false
	}
	return marketSideLease{PID: pid, Epoch: epoch}, true
}

// sideHolder 本引擎当前是否持有市场级侧策略的**采样租约**。
//
// 结果缓存一个心跳周期：每个打分轮都 stat 一次没必要，但 30 秒的心跳必须真打出去——
// 不续期的话崩溃恢复窗口会从 90 秒缩成"下一轮就被接管"，读数上也看不出谁在采样。
func (e *Engine) sideHolder(now time.Time) bool {
	if e.marketLeasePath == "" {
		// 没接数据目录（纯内存/单测）：保持今天的行为——自己采样自己用。
		return true
	}
	e.sideLeaseMu.Lock()
	defer e.sideLeaseMu.Unlock()
	if e.sideLeaseMine && now.Sub(e.sideLeaseAt) < marketSideLeaseHeartbeat {
		return true
	}
	raw, err := os.ReadFile(e.marketLeasePath)
	if err == nil {
		if cur, ok := parseMarketSideLease(string(raw)); ok {
			others := int64(cur.PID) != int64(os.Getpid())
			fresh := now.Sub(time.Unix(cur.Epoch, 0)) < marketSideLeaseStale
			if others && fresh {
				// 别人活着：让出（自己从"持有"变"跟随"）。
				if e.sideLeaseMine {
					log.Printf("[engine] §A7 市场级侧策略租约让出：pid=%d（本进程 %d）", cur.PID, os.Getpid())
				}
				e.sideLeaseMine = false
				return false
			}
		}
	}
	body := fmt.Sprintf("%d|%d", os.Getpid(), now.Unix())
	if werr := data.AtomicWrite(e.marketLeasePath, []byte(body), 0o644); werr != nil {
		// 写不进去（只读盘/权限）：保持"不持有"更安全——跟着别人走比抢着采样好。
		if !e.sideLeaseMine {
			return false
		}
		return true
	}
	if !e.sideLeaseMine {
		log.Printf("[engine] §A7 市场级侧策略采样租约已获取 pid=%d", os.Getpid())
	}
	e.sideLeaseMine = true
	e.sideLeaseAt = now
	return true
}

// flowLeaseReadout 把租约文件的两个读数交给 /api/status.flow（§A7-6 / B7）。
//
// 为什么现读而不是复用 sideHolder 的缓存：读面是**给运维回答"谁在写库"**，
// 缓存里的 sideLeaseMine 只说"我是不是持有者"，别人持有时它恒 false，看不出是谁。
// 每次 HTTP 读 stat 一次一个几十字节的文件，成本可忽略；读不到/坏文件一律交空串
// （"没有租约"与"租约 pid=0"必须分得开，后者会误导成有人在写）。
func (e *Engine) flowLeaseReadout(now time.Time) (pid string, ageSec int) {
	if e.marketLeasePath == "" {
		return "", -1
	}
	raw, err := os.ReadFile(e.marketLeasePath)
	if err != nil {
		return "", -1
	}
	lease, ok := parseMarketSideLease(string(raw))
	if !ok {
		return "", -1
	}
	age := now.Sub(time.Unix(lease.Epoch, 0))
	return strconv.Itoa(lease.PID), int(age.Seconds())
}

// writeMarketSidePolicy 持租约者把**市场级**侧策略写进根级真源（A7-3）。
// 内容与账号目录那份逐字相同（同一份 struct），所以迁移期两边读数一致。
func (e *Engine) writeMarketSidePolicy(st signalctl.SidePolicyState) {
	if e.marketSidePath == "" {
		return
	}
	body, err := json.Marshal(st)
	if err != nil {
		return
	}
	if err := data.AtomicWrite(e.marketSidePath, body, 0o644); err != nil {
		fmt.Printf("MARKET_SIDE_POLICY_WRITE_FAIL %v\n", err)
	}
}

// followMarketSide 跟随者读根级真源（A7-4）：≤5 秒缓存，读到就填 `sideState`。
//
// 读不到/坏文件 ⇒ 保持当前状态并返回 false（**绝不自算**：自算就是"两个账号对同一个市场
// 得出相反结论"的原始缺陷形态）。写回 `sideState` 时要拿 sideMu，因为读面随时可能在读。
func (e *Engine) followMarketSide(now time.Time) bool {
	if e.marketSidePath == "" {
		return false
	}
	e.sideFollowMu.Lock()
	defer e.sideFollowMu.Unlock()
	if now.Sub(e.marketSideAt) < marketSideFollowTTL {
		return e.marketSideOK
	}
	e.marketSideAt = now
	raw, err := os.ReadFile(e.marketSidePath)
	if err != nil {
		e.marketSideOK = false
		e.flowSnapshotReadFail.Add(1)
		return false
	}
	var st signalctl.SidePolicyState
	if jerr := json.Unmarshal(raw, &st); jerr != nil {
		e.marketSideOK = false
		e.flowSnapshotReadFail.Add(1)
		return false
	}
	if !st.Enabled && st.Mode == "" && st.Day == "" {
		// 空壳（半写/占位）按读不到处理：把空态当"市场无方向"会让目标静默放满。
		e.marketSideOK = false
		e.flowSnapshotReadFail.Add(1)
		return false
	}
	e.sideMu.Lock()
	e.sideState = st
	e.sideMu.Unlock()
	e.marketSideOK = true
	return true
}

// marketSidePaths 装配三个根级路径（dataDir 为空时全部留空＝纯内存形态）。
func (e *Engine) marketSidePaths(dataDir string) {
	if dataDir == "" {
		return
	}
	clean := filepath.Clean(dataDir)
	root := clean
	// dataDir 是 <DATA_DIR>/accounts/<uid> 时，根级真源在**上两层**（<DATA_DIR>）；
	// 其它形态（单测/旧装配把 dataDir 直接当数据根）就地放，行为与今天一致。
	if parent := filepath.Dir(clean); filepath.Base(parent) == "accounts" {
		root = filepath.Dir(parent)
	}
	e.marketSidePath = filepath.Join(root, "market_side_policy.json")
	e.marketLeasePath = filepath.Join(root, "market_side_policy.lease")
	e.marketUrgentPath = filepath.Join(root, "carrier_urgent.json")
}

// markCarrierUrgent 把一次"需要重烘"的意图合并进根级脏表 `<DATA_DIR>/carrier_urgent.json`
// （A7-10，owner D4 一半 C）。
//
// 为什么是一张表而不是每个账号一个 req：`.path` 只能盯一个文件，N 个 req ⇒ 要么 glob
// （2026-11-27 被 unit-start-limit-hit 打回过）要么 N 条 unit。一张根级脏表从根上绕开这两件事。
//
// 写语义是**读改写 + seq 单调**：`market:true` 是广播（所有账号都要重烘），`accounts` 是
// 追加去重（只重烘这几本）。两个引擎同时写时按 seq 重试一次——丢条目会让某台盒子永远
// 拿不到新侧策略，而读面上什么都看不出来。
func (e *Engine) markCarrierUrgent(now time.Time, kind string, market bool) {
	if e.marketUrgentPath == "" {
		return
	}
	doc := map[string]interface{}{}
	if raw, err := os.ReadFile(e.marketUrgentPath); err == nil {
		_ = json.Unmarshal(raw, &doc)
	}
	seq := int64(0)
	switch v := doc["seq"].(type) {
	case float64:
		seq = int64(v)
	case int64:
		seq = v
	}
	kinds := []string{}
	if cur, ok := doc["kinds"].([]interface{}); ok {
		for _, k := range cur {
			if s, ok2 := k.(string); ok2 {
				kinds = append(kinds, s)
			}
		}
	}
	haveKind := false
	for _, k := range kinds {
		if k == kind {
			haveKind = true
			break
		}
	}
	if !haveKind {
		kinds = append(kinds, kind)
	}
	marketFlag := market
	if cur, ok := doc["market"].(bool); ok && cur {
		marketFlag = true
	}
	accounts := []interface{}{}
	if cur, ok := doc["accounts"].([]interface{}); ok {
		accounts = cur
	}
	// 账号级（market=false）时把本引擎的账号追加进去；账号 ID 从账号目录名取。
	if !market && e.dataDir != "" {
		uid := filepath.Base(filepath.Clean(e.dataDir))
		found := false
		for _, a := range accounts {
			if s, ok := a.(string); ok && s == uid {
				found = true
				break
			}
		}
		if !found {
			accounts = append(accounts, uid)
		}
	}
	out := map[string]interface{}{
		"seq":      seq + 1,
		"at":       now.In(cntime.Loc).Format(time.RFC3339),
		"market":   marketFlag,
		"accounts": accounts,
		"kinds":    kinds,
	}
	body, err := json.Marshal(out)
	if err != nil {
		return
	}
	if werr := data.AtomicWrite(e.marketUrgentPath, body, 0o644); werr != nil {
		fmt.Printf("CARRIER_URGENT_WRITE_FAIL %v\n", werr)
	}
}

// MergeCarrierUrgent 把账号级/市场级"需要重烘"意图合并进 <DATA_DIR>/carrier_urgent.json
// （2026-12-16 §7.5.2：量化 tab 保存后只给目标账号排队，与 markCarrierUrgent 共用同一份
// 合并写语义：seq+1、accounts 去重追加、kinds 追加、market 只升不降、原子写）。
// 返回写入后的 seq。
func MergeCarrierUrgent(dataDir string, accountsIn []string, kind string, market bool) (int64, error) {
	if dataDir == "" {
		return 0, nil
	}
	clean := filepath.Clean(dataDir)
	root := clean
	if parent := filepath.Dir(clean); filepath.Base(parent) == "accounts" {
		root = filepath.Dir(parent)
	}
	path := filepath.Join(root, "carrier_urgent.json")
	doc := map[string]interface{}{}
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &doc)
	}
	seq := int64(0)
	switch v := doc["seq"].(type) {
	case float64:
		seq = int64(v)
	case int64:
		seq = v
	}
	kinds := []string{}
	if cur, ok := doc["kinds"].([]interface{}); ok {
		for _, k := range cur {
			if sk, ok2 := k.(string); ok2 {
				kinds = append(kinds, sk)
			}
		}
	}
	haveKind := false
	for _, k := range kinds {
		if k == kind {
			haveKind = true
			break
		}
	}
	if !haveKind && kind != "" {
		kinds = append(kinds, kind)
	}
	marketFlag := market
	if cur, ok := doc["market"].(bool); ok && cur {
		marketFlag = true
	}
	accounts := []interface{}{}
	if cur, ok := doc["accounts"].([]interface{}); ok {
		accounts = cur
	}
	for _, uid := range accountsIn {
		if uid == "" {
			continue
		}
		found := false
		for _, a := range accounts {
			if sa, ok := a.(string); ok && sa == uid {
				found = true
				break
			}
		}
		if !found {
			accounts = append(accounts, uid)
		}
	}
	out := map[string]interface{}{
		"seq":      seq + 1,
		"at":       cntime.Now().Format(time.RFC3339),
		"market":   marketFlag,
		"accounts": accounts,
		"kinds":    kinds,
	}
	body, err := json.Marshal(out)
	if err != nil {
		return 0, err
	}
	if werr := data.AtomicWrite(path, body, 0o644); werr != nil {
		return 0, werr
	}
	return seq + 1, nil
}
