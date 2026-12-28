// shadow_whitelist.go — §FUYAO-STAGE3（§436）shadow 条目账号白名单受控维护入口。
//
// 为什么需要它：生产 admin 会话令牌只以 SHA-256 哈希落盘在 auth.json（原始令牌仅进程内存），
// 无正当登录凭据时不能为了一次配置变更去伪造/注入会话，也不能手改 auth.json 或白名单字段。
// 本命令在维护窗口（停 quant 后）以独立进程加载同一套 auth.Manager / config.Manager，复用
// 与 HTTP 写面相同的落库、写前快照、字段级审计与账号级载体脏表入队逻辑，只做一件事：
// 把已审批且 enabled=true/shadow=true/rule_arm=shadow 的因子规则 ID 追加进指定账号的
// rules.qmt.strategies（保留既有项、去重、不删除），并返回 carrier_delivery 事实。
//
// 安全边界：
//   - 只接受已落盘且同时满足 enabled && shadow && rule_arm=="shadow" 的因子规则（可按单因子名或 fac_ ID）；
//   - 不修改其它 QMT 字段；继承来的实盘 token 在写入账号级快照前按 §TOKEN-PERAACCT 擦除；
//   - 默认 dry-run，必须显式 --confirm 才落库/入队；不写 applied_factors.json、不改全局 rule_arm；
//   - 必须在 quant 服务停止时运行（避免与进程内 auth.json 内存副本并发覆盖），完成后重启。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"path/filepath"
	"strings"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/carrier"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/opslog"
	"quant-trading-v2/internal/research"
)

// shadowWhitelistResult 单账号白名单维护结果（可 JSON 序列化输出，便于审计解析）。
type shadowWhitelistResult struct {
	Account         string                 `json:"account"`
	OK              bool                   `json:"ok"`
	DryRun          bool                   `json:"dry_run"`
	Added           []string               `json:"added"`
	BeforeCount     int                    `json:"before_count"`
	AfterCount      int                    `json:"after_count"`
	CarrierDelivery map[string]interface{} `json:"carrier_delivery,omitempty"`
	Reason          string                 `json:"reason,omitempty"`
}

// splitCSVUnique 解析逗号列表，去空白/空项/重复，保持输入顺序。
func splitCSVUnique(raw, label string) ([]string, error) {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	seen := map[string]bool{}
	for _, p := range parts {
		v := strings.TrimSpace(p)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("--%s 不能为空", label)
	}
	return out, nil
}

// resolveShadowRuleIDs 从 applied_factors.json 解析目标 shadow 因子规则 ID。
// 可按 --factors（单因子名，要求唯一匹配）或 --ids（fac_ ID）二选一；
// 无论哪条路都强制校验 enabled=true、shadow=true、rule_arm="shadow"。
func resolveShadowRuleIDs(dataDir string, factors, ids []string) ([]string, error) {
	if len(factors) > 0 && len(ids) > 0 {
		return nil, fmt.Errorf("--factors 与 --ids 只能二选一")
	}
	if len(factors) == 0 && len(ids) == 0 {
		return nil, fmt.Errorf("必须提供 --factors 或 --ids")
	}
	entries, err := research.ListAppliedFactorRules(dataDir)
	if err != nil {
		return nil, fmt.Errorf("读取 applied_factors.json 失败: %w", err)
	}
	// 建索引：按规则 ID 直接查，按单因子名收集候选（后面要求唯一 shadow 命中）。
	byID := map[string]research.AppliedFactorEntry{}
	byFactor := map[string][]research.AppliedFactorEntry{}
	for _, e := range entries {
		byID[e.ID] = e
		if len(e.Factors) == 1 {
			byFactor[e.Factors[0]] = append(byFactor[e.Factors[0]], e)
		}
	}
	isShadow := func(e research.AppliedFactorEntry) bool {
		return e.Enabled && e.Shadow && e.RuleArm == "shadow"
	}
	out := make([]string, 0, len(factors)+len(ids))
	seen := map[string]bool{}
	if len(factors) > 0 {
		for _, f := range factors {
			var matched []research.AppliedFactorEntry
			for _, e := range byFactor[f] {
				if isShadow(e) {
					matched = append(matched, e)
				}
			}
			if len(matched) == 0 {
				return nil, fmt.Errorf("因子 %s 没有已启用且 shadow=true/rule_arm=shadow 的单因子规则", f)
			}
			if len(matched) > 1 {
				return nil, fmt.Errorf("因子 %s 命中多条 shadow 规则（%d），请改用 --ids 显式指定", f, len(matched))
			}
			id := matched[0].ID
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
		return out, nil
	}
	for _, id := range ids {
		e, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("规则 %s 不在 applied_factors.json 中", id)
		}
		if !isShadow(e) {
			return nil, fmt.Errorf("规则 %s 不是 enabled && shadow && rule_arm=shadow（拒绝加入 shadow 白名单）", id)
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out, nil
}

// mergeStrategies 保留既有顺序并追加缺失项，不删除任何现有条目。
func mergeStrategies(before, add []string) (after, added []string) {
	seen := map[string]bool{}
	after = make([]string, 0, len(before)+len(add))
	for _, s := range before {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		after = append(after, s)
	}
	for _, s := range add {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		after = append(after, s)
		added = append(added, s)
	}
	return after, added
}

// applyShadowWhitelist 为单个账号追加 shadow 规则白名单。
// dryRun=true 只计算不落库；写路径与 HTTP applySetQMTConfig 同口径：
// token 继承擦除 → Validate → 写前快照/审计 → SetQMTConfigFor → carrier 脏表入队。
func applyShadowWhitelist(dataDir, actor, target string, ids []string, cfgMgr *config.Manager, authMgr *auth.Manager, confirm bool) (shadowWhitelistResult, error) {
	res := shadowWhitelistResult{Account: target, DryRun: !confirm}
	if authMgr.UserByID(target) == nil {
		return res, fmt.Errorf("账号 %s 不存在", target)
	}
	cfg := *(cfgMgr.GetQMTConfigFor(target))
	before := append([]string{}, cfg.Strategies...)
	after, added := mergeStrategies(before, ids)
	cfg.Strategies = after
	res.BeforeCount = len(before)
	res.AfterCount = len(after)
	res.Added = added
	if len(added) == 0 {
		res.OK = true
		res.Reason = "already_present"
		if confirm {
			res.CarrierDelivery = carrier.EnqueueDirtyForAccountEx(cfgMgr, authMgr, dataDir, cfgMgr.OperatorID(), target, "qmt_config_saved")
		}
		return res, nil
	}
	if !confirm {
		res.OK = true
		res.Reason = "dry_run"
		return res, nil
	}
	// §TOKEN-PERAACCT：不把继承来的实盘凭证顺手写进目标账号自己的快照。
	// 本命令从不携带新 token，因此继承态下无条件擦除，与 HTTP 保存且未显式换发 token 同口径。
	own, ownStored := cfgMgr.StoredQMTConfigFor(target)
	if !ownStored || strings.TrimSpace(own.Token) == "" {
		cfg.Token = ""
	}
	if err := config.Validate(&config.Rules{QMT: cfg}); err != nil {
		return res, fmt.Errorf("非法配置: %w", err)
	}
	snap, ledger, snapErr := config.SnapshotBeforeWrite(cfgMgr, target, "qmt")
	if snapErr != nil {
		log.Printf("[P1][config] shadow-whitelist 写前快照失败（本次变更不可回滚，落库照常执行）account=%s: %v", target, snapErr)
		opslog.Audit("config_snapshot_failed", actor, "qmt("+target+")", snapErr.Error())
	} else {
		log.Printf("[shadow-whitelist] 写前快照 account=%s ledger=%s snapshot=%s", target, ledger, snap)
	}
	beforeDoc, _, _ := config.EffectiveConfigDoc(cfgMgr, target, "qmt")
	if err := cfgMgr.SetQMTConfigFor(target, &cfg); err != nil {
		return res, fmt.Errorf("配置持久化失败: %w", err)
	}
	config.AuditConfigWrite(cfgMgr, actor, target, "qmt", ledger, beforeDoc)
	res.CarrierDelivery = carrier.EnqueueDirtyForAccountEx(cfgMgr, authMgr, dataDir, cfgMgr.OperatorID(), target, "qmt_config_saved")
	if queued, _ := res.CarrierDelivery["queued"].(bool); queued {
		opslog.Audit("carrier_dirty_enqueued", actor, target, "kind=strategy_switch")
	} else if why, _ := res.CarrierDelivery["reason"].(string); why != "" {
		opslog.Audit("carrier_dirty_skipped", actor, target, why)
	}
	res.OK = true
	res.Reason = "updated"
	return res, nil
}

// cmdShadowWhitelist 执行 shadow-whitelist 子命令（维护窗口停 quant 后运行）。
func cmdShadowWhitelist(dataDir string, args []string) error {
	fs := flag.NewFlagSet("shadow-whitelist", flag.ContinueOnError)
	accountsRaw := fs.String("accounts", "", "逗号分隔目标账号 ID")
	factorsRaw := fs.String("factors", "", "逗号分隔单因子名（解析 enabled+shadow 规则 ID）")
	idsRaw := fs.String("ids", "", "逗号分隔 fac_ 规则 ID（与 --factors 二选一）")
	actor := fs.String("actor", "admin-cli:shadow-whitelist", "审计操作者标识")
	confirm := fs.Bool("confirm", false, "显式确认落库并触发 carrier 入队（缺省 dry-run）")
	asJSON := fs.Bool("json", false, "输出 JSON 结果行")
	if err := fs.Parse(args); err != nil {
		return err
	}
	accounts, err := splitCSVUnique(*accountsRaw, "accounts")
	if err != nil {
		return err
	}
	var factors, ids []string
	if strings.TrimSpace(*factorsRaw) != "" {
		factors, err = splitCSVUnique(*factorsRaw, "factors")
		if err != nil {
			return err
		}
	}
	if strings.TrimSpace(*idsRaw) != "" {
		ids, err = splitCSVUnique(*idsRaw, "ids")
		if err != nil {
			return err
		}
	}
	ruleIDs, err := resolveShadowRuleIDs(dataDir, factors, ids)
	if err != nil {
		return err
	}
	if strings.TrimSpace(dataDir) == "" {
		return fmt.Errorf("dataDir 为空")
	}
	opslog.Init(filepath.Join(dataDir, "opslog"), 0)
	authMgr := auth.NewManager(dataDir)
	if err := authMgr.Init(); err != nil {
		return fmt.Errorf("加载 auth.json 失败: %w", err)
	}
	if authMgr.AdminID() == "" {
		return fmt.Errorf("auth.json 中没有管理员账号")
	}
	cfgMgr := config.NewManager(filepath.Join(dataDir, "config.json"))
	cfgMgr.SetStore(authMgr)
	cfgMgr.SetOperatorID(authMgr.AdminID())
	results := make([]shadowWhitelistResult, 0, len(accounts))
	for _, acct := range accounts {
		r, aerr := applyShadowWhitelist(dataDir, strings.TrimSpace(*actor), acct, ruleIDs, cfgMgr, authMgr, *confirm)
		if aerr != nil {
			return fmt.Errorf("账号 %s: %w", acct, aerr)
		}
		results = append(results, r)
		if *asJSON {
			raw, _ := json.Marshal(r)
			fmt.Printf("SHADOW_WHITELIST_RESULT %s\n", raw)
		} else {
			fmt.Printf("SHADOW_WHITELIST account=%s ok=%v dry_run=%v added=%d before=%d after=%d reason=%s queued=%v carrier_reason=%v\n",
				r.Account, r.OK, r.DryRun, len(r.Added), r.BeforeCount, r.AfterCount, r.Reason,
				boolFromDelivery(r.CarrierDelivery, "queued"), stringFromDelivery(r.CarrierDelivery, "reason"))
		}
	}
	if !*confirm {
		fmt.Printf("SHADOW_WHITELIST_PLAN accounts=%d ids=%d dry_run=true (加 --confirm 才落库)\n", len(accounts), len(ruleIDs))
	} else {
		fmt.Printf("SHADOW_WHITELIST_DONE accounts=%d ids=%d confirm=true\n", len(accounts), len(ruleIDs))
	}
	return nil
}

func boolFromDelivery(d map[string]interface{}, k string) bool {
	if d == nil {
		return false
	}
	v, _ := d[k].(bool)
	return v
}

func stringFromDelivery(d map[string]interface{}, k string) string {
	if d == nil {
		return ""
	}
	v, _ := d[k].(string)
	return v
}
