// flow_nodes_assembly.go — §292 A8-7/A8-8 多节点资金流取数链的装配（2026-12-02）。
//
// owner 2026-12-02 追加裁决：东财 WAF 对广州这枚 IP 间歇切断（约一半请求失败），
// 而盒子实测可达 ⇒ **让盒子也参与取数**，广州直连降为兜底；朋友们纳管 WG 后零代码自动纳入。
//
// 纳管判据只有三条（A8-8，缺一不可）：
//  1. 账号在册（`ListUsers`）；
//  2. 它**自己落过盘**一把网关钥匙（`StoredQMTConfigFor`，N1/N2：绝不借别人的钥匙）；
//  3. 广州主动连得到它的 `gateway_url`（`ProbeAll` 探 `/health`）。
//
// 为什么第 3 条必须在装配期做：朋友盒子今天是"只出不进"（公网 HTTPS 上行，WG 未装），
// 若按"账号在册"就入表，每轮都会先白等 3 秒才知道连不上——那会把"有数据"变成"更慢地没数据"。
// 连不上的节点留在表里但**标记降级**（不删），WG 装好后下一轮探测自动复活。
//
// English: assembles the multi-node flow chain from registered accounts that own their own gateway
// key AND are reachable from gz. Unreachable nodes stay registered but downgraded, so installing WG
// later revives them without a code change.
package main

import (
	"log"
	"strings"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// flowNodesFor 按"在册 + 自有钥匙 + 广州可达"三条判据装配节点链。
//
// 返回 nil 表示**没有可用节点**（调用方保持今天的中继/直连腿，行为逐字节不变）。
// 注意这里不建 token 的日志（只打 uid 与地址）——钥匙绝不出现在日志里。
func flowNodesFor(cfgMgr *config.Manager, authMgr *auth.Manager, db *store.DB) *data.FlowNodeChain {
	if cfgMgr == nil || authMgr == nil {
		return nil
	}
	// §FLOW-INGEST-PUSH：relay_enabled=0 的采集点（Stage 3 的 admin）从节点链排除。
	// 读失败或排除后集合为空一律保留原链并告警——绝不因为注册表故障把资金流链断掉。
	excluded := map[string]bool{}
	if db != nil {
		if urls, err := db.FlowRelayExclusionURLs(); err != nil {
			log.Printf("[main] §FLOW-NODES 排除表读失败，保留原节点链: %v", err)
		} else {
			for _, u := range urls {
				if n := store.NormalizeFlowGatewayURL(u); n != "" {
					excluded[n] = true
				}
			}
			if len(excluded) > 0 {
				log.Printf("[main] §FLOW-NODES 排除=%d 个不参与中继的采集点", len(excluded))
			}
		}
	}
	global := cfgMgr.Get().QMT
	seen := map[string]bool{}
	var nodes []data.FlowNode
	var skipped []data.FlowNode
	for _, u := range authMgr.ListUsers() {
		own, stored := cfgMgr.StoredQMTConfigFor(u.ID)
		if !stored {
			continue // 没有自有配置文档 ⇒ 它的钥匙是继承来的，绝不拿它当独立节点
		}
		token := strings.TrimSpace(own.Token)
		if token == "" {
			continue // 无自有钥匙：这个账号连网关都连不上，入表只会白等超时
		}
		base := strings.TrimSpace(own.GatewayURL)
		if base == "" {
			// 快照只落了钥匙、地址仍在历史全局位（与 feedEndpoint 同一形态）：
			// 地址可以回退，钥匙绝不因此换成别人的。
			base = strings.TrimSpace(global.GatewayURL)
		}
		if base == "" {
			continue
		}
		base = store.NormalizeFlowGatewayURL(base)
		// 同一台盒子可能被多个账号登记（同一 gateway_url）：地址+钥匙都相同就只留一份，
		// 否则同一台机器会被轮转两次、把"节点失败"计数翻倍。
		key := base + "\x00" + token
		if seen[key] {
			continue
		}
		seen[key] = true
		node := data.FlowNode{UID: u.ID, Name: u.Username, BaseURL: base, Token: token}
		if excluded[base] {
			skipped = append(skipped, node)
			continue
		}
		nodes = append(nodes, node)
	}
	if len(nodes) == 0 && len(skipped) > 0 {
		log.Printf("[main] §FLOW-NODES 排除后节点集合为空，保留原节点链并告警（不得断链）")
		nodes = skipped
	}
	if len(nodes) == 0 {
		log.Printf("[main] §FLOW-NODES 无自有钥匙的在册节点，资金流保持中继/直连腿（与今天一致）")
		return nil
	}
	chain := data.NewFlowNodeChain(nodes)
	ok := chain.ProbeAll()
	log.Printf("[main] §FLOW-NODES 资金流节点链已装配: 在册=%d 可达=%d（不可达的降级 5 分钟，WG 装好后自动复活）",
		chain.Len(), ok)
	for _, n := range nodes {
		log.Printf("[main] §FLOW-NODES   节点 uid=%s name=%s url=%s", n.UID, n.Name, n.BaseURL)
	}
	if ok == 0 {
		// 一个都连不上：**保留节点链**而不是丢弃——它们会在冷却到期后重探，
		// 而这一轮 fillFlowMoney 的 candidatesLocked 会立刻返回空候选（不额外等待）并落广州直连。
		log.Printf("[main] §FLOW-NODES 本轮无可达节点，资金流走广州直连腿（节点表保留，冷却后自动重试）")
	}
	return chain
}
