// flow_nodes.go — §292 A8-7/A8-8 多节点资金流取数链（2026-12-02，owner 追加裁决）。
//
// 背景：东财 WAF 对广州这枚 IP 间歇切断（约一半请求失败），而 owner 的物理 Windows 盒子
// 实测可达。owner 裁决：**让盒子也参与取数**，广州直连降为兜底；
// 朋友们的盒子纳管 WG 后**零代码自动纳入**。
//
// 四条纪律（改动前必读）：
//  1. **每台盒子只用自己的钥匙**（N1/N2）：节点表里 `Token` 必须是该账号**自己落过盘**的那把，
//     绝不拿 A 的钥匙去打 B 的网关。装配侧（cmd/quant）只从 `StoredQMTConfigFor(uid)` 取。
//  2. **走拉取，不走上行**：复用既有 `GET /flow/money` 白名单中继，**不新增上行事件、不改盒侧代码**。
//  3. **粘滞 + 有界降级**：同一节点连续成功就继续用；连续 3 次失败降级 5 分钟并换下一台；
//     全节点失败才由调用方落广州直连（绝不引入"单点挂了全市场没数据"）。
//  4. **可达性筛选（A8-8）**：只有"广州主动连得到 gateway_url"的账号才进活跃集。朋友盒子今天是
//     **只出不进**（公网 HTTPS 上行），连不进去的节点必须在探测阶段就被判下去——
//     否则每轮白等 3s，把"有数据"变成"更慢地没数据"。
//
// English: multi-node money-flow fetch chain — sticky node selection with bounded downgrade,
// per-node own credentials, reachability probing (A8-8) and gz-direct fallback owned by the caller.
package data

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// flowNodeTimeout 单节点请求超时（owner 裁决 3s）：宁可直接落广州直连，也不让一轮卡住。
	flowNodeTimeout = 3 * time.Second
	// flowNodeFailLimit 连续失败几次降级该节点。
	flowNodeFailLimit = 3
	// flowNodeDownFor 降级时长（5 分钟后重新参与轮转）。
	flowNodeDownFor = 5 * time.Minute
	// flowNodeMaxConcurrent 取数并发硬顶（大盘 + 板块两条腿各一次，再多没有意义）。
	flowNodeMaxConcurrent = 2
)

// FlowNode 一台参与取数的盒子：**它自己的地址 + 它自己的钥匙**（N2：绝不交叉借用）。
type FlowNode struct {
	UID     string // 账号 ID（读数 market_src=box:<uid> 用它）
	Name    string // 展示名（日志用；空则用 UID）
	BaseURL string // 网关地址（由账号配置/注册表提供，不写死）
	Token   string // 该账号自己的网关钥匙
}

// FlowNodeChain 多节点取数链（并发安全）。
type FlowNodeChain struct {
	mu       sync.Mutex
	nodes    []FlowNode
	proxies  []*FlowProxy
	down     []time.Time // 每个节点降级到期时刻
	cur      int         // 粘滞指针
	fails    []int       // 每个节点的连续失败数（按节点分开：A 的失败不该把 B 也判下去）
	nodeFail int         // 累计节点失败次数（读数）
	lastSrc  string      // 最近一次成功的节点标识
	sem      chan struct{}
}

// normalizeFlowNode 统一节点地址（去首尾空白与尾斜杠），显式构造保留 BaseURL 字段。
func normalizeFlowNode(n FlowNode) FlowNode {
	base := strings.TrimRight(strings.TrimSpace(n.BaseURL), "/")
	return FlowNode{UID: n.UID, Name: n.Name, BaseURL: base, Token: n.Token}
}

// NewFlowNodeChain 构造节点链；地址或钥匙为空的节点直接丢弃（它们本来也取不到数）。
func NewFlowNodeChain(nodes []FlowNode) *FlowNodeChain {
	c := &FlowNodeChain{sem: make(chan struct{}, flowNodeMaxConcurrent)}
	for _, raw := range nodes {
		n := normalizeFlowNode(raw)
		p := NewFlowProxyWithTimeout(n.BaseURL, n.Token, flowNodeTimeout)
		if p == nil {
			continue
		}
		c.nodes = append(c.nodes, n)
		c.proxies = append(c.proxies, p)
		c.down = append(c.down, time.Time{})
		c.fails = append(c.fails, 0)
	}
	return c
}

// Len 返回在册节点数（含当前被降级的）。
func (c *FlowNodeChain) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.nodes)
}

// Active 返回此刻可用（未被降级）的节点数。
func (c *FlowNodeChain) Active() int {
	if c == nil {
		return 0
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, d := range c.down {
		if !now.Before(d) {
			n++
		}
	}
	return n
}

// Stats 读数（并进 `/api/status.flow` 的 market_src / market_node_fail）。
func (c *FlowNodeChain) Stats() map[string]any {
	if c == nil {
		return nil
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	active := 0
	for _, d := range c.down {
		if !now.Before(d) {
			active++
		}
	}
	return map[string]any{
		"nodes":     len(c.nodes),
		"active":    active,
		"src":       c.lastSrc,
		"node_fail": c.nodeFail,
	}
}

// ProbeAll 可达性探测（A8-8）：只把"广州能主动连到 /health"的节点留在活跃集。
//
// 为什么必须在装配期做：朋友盒子今天是只出不进，若按"账号在册"就入表，每轮都会白等 3s；
// 宁可用广州直连（虽然被 WAF 掐一半），也不要"每轮先等 3 秒才知道连不上"。
func (c *FlowNodeChain) ProbeAll() int {
	if c == nil {
		return 0
	}
	ok := 0
	c.mu.Lock()
	nodes := append([]FlowNode(nil), c.nodes...)
	c.mu.Unlock()
	for i, n := range nodes {
		if flowNodeReachable(n) {
			ok++
			c.mu.Lock()
			c.down[i] = time.Time{}
			c.mu.Unlock()
			continue
		}
		// 连不上：降级 5 分钟（下一轮 Probe 或冷却到期后自动重试，不写死名单）。
		c.mu.Lock()
		c.down[i] = time.Now().Add(flowNodeDownFor)
		c.mu.Unlock()
	}
	return ok
}

// flowNodeReachable 探一次节点 /health（3s 超时，任何非 200 都算不可达）。
func flowNodeReachable(n FlowNode) bool {
	base := strings.TrimRight(strings.TrimSpace(n.BaseURL), "/")
	if base == "" {
		return false
	}
	client := &http.Client{Timeout: flowNodeTimeout}
	req, err := http.NewRequest(http.MethodGet, base+"/health", nil)
	if err != nil {
		return false
	}
	if n.Token != "" {
		req.Header.Set("Authorization", "Bearer "+n.Token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// candidatesLocked 返回本次调用要尝试的节点序列（调用方持锁）。
// 选法：从粘滞指针开始轮转，跳过降级中的节点。**一次调用里每个节点只试一次**——
// 逐次重新选会一直选中同一个坏节点（它要连败 3 次才降级），好节点永远轮不到。
func (c *FlowNodeChain) candidatesLocked(now time.Time) []int {
	out := make([]int, 0, len(c.nodes))
	for i := 0; i < len(c.nodes); i++ {
		idx := (c.cur + i) % len(c.nodes)
		if !now.Before(c.down[idx]) {
			out = append(out, idx)
		}
	}
	return out
}

// noteLocked 记录一次节点调用结果，驱动粘滞与降级（调用方持锁）。
func (c *FlowNodeChain) noteLocked(idx int, ok bool) {
	// §ADAPTIVE-THROTTLE §3.2：盒子中继按 `box:<uid>` 单独一格——"某台盒子今天通不通"
	// 与东财直连的健康不是同一件事，混成一格会让一台盒子掉线被读成"东财限流"。
	// **只喂观测、不做闸**：这条链自己的粘滞/降级（连败 3 次降 5 分钟）比 registry 的冷却更强，
	// registry 在这里只负责让 /api/status 看得见，绝不接管判据。
	// 空 UID（配置残缺）不喂：否则所有缺 UID 的节点会被折进同一个 `box:` 格，读数变成假的一台。
	if uid := c.nodes[idx].UID; uid != "" {
		Throttle().Observe("box:"+uid, Outcome{OK: ok})
	}
	if ok {
		c.fails[idx] = 0
		// 粘滞到成功的这台：下一轮从它开始，而不是每次都先撞一遍坏节点（那等于给好节点加延迟）。
		c.cur = idx
		c.lastSrc = "box:" + c.nodes[idx].UID
		return
	}
	c.nodeFail++
	c.fails[idx]++
	if c.fails[idx] >= flowNodeFailLimit {
		// 连续 3 次失败：降级 5 分钟并换下一台。**不删节点**——它可能只是这一段时间不通。
		c.down[idx] = time.Now().Add(flowNodeDownFor)
		c.fails[idx] = 0
		c.cur = (idx + 1) % len(c.nodes)
	}
}

// flowNodeDo 在节点链上执行一次取数：按候选序列尝试，成功即粘滞；全部失败返回最后一个错误。
// 泛型让大盘（*FlowDay）与板块（[]SectorInfo）共用同一套粘滞/降级逻辑，避免两份状态机。
func flowNodeDo[T any](c *FlowNodeChain, fn func(*FlowProxy) (T, error)) (T, error) {
	var zero T
	if c == nil {
		return zero, fmt.Errorf("flow nodes: chain not configured")
	}
	// 并发硬顶：两条腿（大盘/板块）之外不再放大请求量。
	c.sem <- struct{}{}
	defer func() { <-c.sem }()
	c.mu.Lock()
	order := c.candidatesLocked(time.Now())
	c.mu.Unlock()
	if len(order) == 0 {
		return zero, fmt.Errorf("flow nodes: no reachable node (all downgraded)")
	}
	var lastErr error
	for _, idx := range order {
		res, err := fn(c.proxies[idx])
		c.mu.Lock()
		c.noteLocked(idx, err == nil)
		c.mu.Unlock()
		if err == nil {
			return res, nil
		}
		lastErr = err
	}
	return zero, lastErr
}

// IndexMoneyFlowToday 大盘当日累计主力净额（走节点链；全失败由调用方落广州直连）。
func (c *FlowNodeChain) IndexMoneyFlowToday() (*FlowDay, error) {
	return flowNodeDo(c, func(p *FlowProxy) (*FlowDay, error) { return p.IndexMoneyFlowToday() })
}

// SectorList 全市场板块列表（走节点链）。
func (c *FlowNodeChain) SectorList(fs string) ([]SectorInfo, error) {
	return flowNodeDo(c, func(p *FlowProxy) ([]SectorInfo, error) { return p.SectorList(fs) })
}
