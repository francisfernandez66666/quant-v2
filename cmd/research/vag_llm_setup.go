// vag_llm_setup.go §VAG-GATE-LLM 2026-12-07：把 LLM 客户端接到 VaG 语义复核后端。
//
// 复用 §UI-AUTHORITATIVE 权威配置链（internal/llmcfg）：设置页保存 > 环境变量 > 全局
// config.json，与引擎/回测 CLI 同源——运营换供应商后夜间发现链不再走旧通道。
// 无密钥或认证库初始化失败时返回 nil，VaG 退回纯规则（fail-open，不阻断发现）。
//
// English: wires the LLM client into the VaG reviewer via the shared authoritative config chain.
// Returns nil (pure-rule VaG) when no key is configured or auth init fails.
package main

import (
	"log"
	"path/filepath"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/llm"
	"quant-trading-v2/internal/llmcfg"
	"quant-trading-v2/internal/research"
)

// buildVaGReviewer 构造 LLM 语义复核器；无可用 LLM 配置时返回 nil（调用方据此退回纯规则）。
// English: builds the LLM reviewer; nil when no usable LLM config.
func buildVaGReviewer(dataDir string) research.VaGLLMReviewer {
	cfgMgr := config.NewManager(filepath.Join(dataDir, "config.json"))
	am := auth.NewManager(dataDir)
	if err := am.Init(); err != nil {
		log.Printf("[VaG-LLM] 认证库初始化失败，退回纯规则 VaG: %v", err)
		return nil
	}
	c := llmcfg.Resolve(cfgMgr, am)
	if len(c.APIKeys) == 0 {
		log.Printf("[VaG-LLM] 未配置 LLM API Key（设置页/环境变量均无），退回纯规则 VaG")
		return nil
	}
	client := llm.New(c)
	log.Printf("[VaG-LLM] 已装配 LLM 语义复核后端 model=%s keys=%d", c.Model, client.KeyCount())
	return research.NewLLMReviewer(client)
}
