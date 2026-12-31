// switch_sync.go §APPROVED-SWITCH-AUTOBAKE（§446）：审批通过 → 刷两账号战法开关 → 排重烘。
//
// 设计（server 单写者 + 待同步队列）：
//   - CLI 自动审批只写 <dataDir>/accounts/<uid>/pending_switch_sync.json 队列，不直接写
//     auth.json/token（避免跨进程覆盖 server 内存态）；
//   - quant server 周期调用 ConsumeSwitchSync，逐条 ApplyStrategyAppend（SetQMTConfigFor +
//     写后复读 + opslog.Audit + carrier.EnqueueDirtyForAccount）；
//   - 仅两个白名单账号（admin/facai2026）参与，第三 UID 一律拒绝；
//   - 写窗口北京时间 15:05–17:10，窗口外保留队列不动；单批最多 20 条，失败重试上限 5 后
//     转 dead-letter 文件；
//   - 两开关 auto_adjudicate_enabled / auto_switch_enabled 缺省开、显式 false 关
//     （2026-12-30 owner 裁决）；分别控制自动审批正式执行与开关自动入队/消费。
//
// English: single-writer switch-sync bridge for approved factor/pattern rules.
package research

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/carrier"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/opslog"
)

// 两账号 UID 精确锁（与 carrier_bake_fanout_gz.py::DEFAULT_ACCOUNT_UID 同源）。
const (
	SwitchSyncAdminUID = "u_1785377969825355000"
	SwitchSyncFacaiUID = "u_1788408282454044500"
	// SwitchSyncLimit 单批自动刷开关上限（超限留待下一轮并告警 SWITCH_SYNC_LIMIT）。
	SwitchSyncLimit = 20
	// switchSyncMaxTries 消费失败重试上限，超限转 dead-letter。
	switchSyncMaxTries = 5
)

// SwitchSyncUIDs 返回允许自动同步开关的两账号 UID（精确白名单，第三 UID 0 命中）。
var SwitchSyncUIDs = []string{SwitchSyncAdminUID, SwitchSyncFacaiUID}

// switchSyncEntry 队列条目（JSON 数组元素）。
type switchSyncEntry struct {
	RuleID string `json:"rule_id"`
	At     string `json:"at"`
	Source string `json:"source"`
	Tries  int    `json:"tries,omitempty"`
}

// switchSyncUIDAllowed 判定账号是否在白名单内（精确字符串相等）。
func switchSyncUIDAllowed(uid string) bool {
	for _, x := range SwitchSyncUIDs {
		if uid == x {
			return true
		}
	}
	return false
}

// switchSyncRuleAllowed 判定规则 ID 前缀（仅 fac_ / pat_）。
func switchSyncRuleAllowed(ruleID string) bool {
	return strings.HasPrefix(ruleID, "fac_") || strings.HasPrefix(ruleID, "pat_")
}

// switchSyncQueuePath 队列文件路径。
func switchSyncQueuePath(dataDir, uid string) string {
	return filepath.Join(dataDir, "accounts", uid, "pending_switch_sync.json")
}

// switchWithdrawPath G7 退役撤开关队列（全局文件，消费时撤两账号）。
func switchWithdrawPath(dataDir string) string {
	return filepath.Join(dataDir, "pending_switch_withdraw.json")
}

// EnqueueSwitchWithdraw §NONFACTOR-CORE-METRIC G7：衰退退役（disable）把规则 ID 写入撤开关队列，
// 由 server 单写者消费并同步撤出 admin/facai2026 两账号与重烘 rule_arm（off）。
// English: queues a retired rule ID for switch withdrawal from both whitelisted accounts.
func EnqueueSwitchWithdraw(dataDir, ruleID string) error {
	if strings.TrimSpace(dataDir) == "" || !switchSyncRuleAllowed(ruleID) {
		return nil
	}
	path := switchWithdrawPath(dataDir)
	seen := map[string]bool{}
	var ids []string
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &ids)
	}
	for _, id := range ids {
		if id == ruleID {
			return nil
		}
		seen[id] = true
	}
	ids = append(ids, ruleID)
	_ = seen
	body, err := json.MarshalIndent(ids, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// readSwitchSyncQueue 读取队列（缺失/坏文件返回空表，不阻断）。
func readSwitchSyncQueue(path string) []switchSyncEntry {
	raw, err := os.ReadFile(path)
	if err != nil || len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	var out []switchSyncEntry
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}

// writeSwitchSyncQueue 原子写队列。
func writeSwitchSyncQueue(path string, entries []switchSyncEntry) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if entries == nil {
		entries = []switchSyncEntry{}
	}
	body, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// EnqueueSwitchSync 把一条已通过审批的规则写入目标账号待同步队列（去重）。
// CLI 侧唯一入口：只写队列文件，绝不直接改 auth.json（server 单写者）。
// dataDir 为空或 UID/规则 ID 不合法时返回 error。
func EnqueueSwitchSync(dataDir, uid, ruleID, source string) error {
	if strings.TrimSpace(dataDir) == "" {
		return fmt.Errorf("switch_sync: empty dataDir")
	}
	if !switchSyncUIDAllowed(uid) {
		return fmt.Errorf("switch_sync: uid %q not in whitelist", uid)
	}
	if !switchSyncRuleAllowed(ruleID) {
		return fmt.Errorf("switch_sync: rule %q must be fac_/pat_", ruleID)
	}
	path := switchSyncQueuePath(dataDir, uid)
	entries := readSwitchSyncQueue(path)
	for _, e := range entries {
		if e.RuleID == ruleID {
			return nil // 去重：已在队列
		}
	}
	if len(entries) >= SwitchSyncLimit {
		opslog.Logf("research", "SWITCH_SYNC_LIMIT uid=%s queue=%d limit=%d rule=%s", uid, len(entries), SwitchSyncLimit, ruleID)
		return fmt.Errorf("switch_sync: queue limit %d reached for %s", SwitchSyncLimit, uid)
	}
	entries = append(entries, switchSyncEntry{
		RuleID: ruleID,
		At:     cntime.Now().Format("2006-01-02 15:04:05"),
		Source: source,
	})
	return writeSwitchSyncQueue(path, entries)
}

// inSwitchSyncWindow 北京时间写窗口 15:05–17:10（含端点）。
func inSwitchSyncWindow(now time.Time) bool {
	bj := now.In(cntime.Loc)
	if bj.Location() == time.UTC && cntime.Loc != time.UTC {
		bj = now.In(cntime.Loc)
	}
	mins := bj.Hour()*60 + bj.Minute()
	return mins >= 15*60+5 && mins <= 17*60+10
}

// SyncRejectedRuleNow 单写者 server 在人工否决后同步撤两账号白名单并排 carrier_urgent；
// CLI/自动审批走 EnqueueSwitchWithdraw 队列，由 ConsumeSwitchSync 统一消费，避免跨进程写 auth.json。
func SyncRejectedRuleNow(cfg *config.Manager, au *auth.Manager, ruleID string) map[string]string {
	out := map[string]string{}
	if cfg == nil || au == nil || !switchSyncRuleAllowed(ruleID) {
		return out
	}
	for _, uid := range SwitchSyncUIDs {
		removed, err := WithdrawApprovedSwitch(cfg, au, uid, ruleID)
		if err != nil {
			log.Printf("[research] 人工否决白名单同步失败 uid=%s rule=%s: %v", uid, ruleID, err)
			out[uid] = "error"
			continue
		}
		if removed {
			out[uid] = "removed"
		} else {
			out[uid] = "unchanged"
		}
	}
	return out
}

// ApplyStrategyAppend 把规则追加进目标账号 qmt.strategies 并复读自证、审计、排重烘。
// 返回 (是否追加, 原因)。仅 admin/facai2026 白名单账号可写；要求账号自身 qmt.enabled=true，
// 规则必须在 known 集合（已启用库规则）；已存在则 unchanged 不重复写。
func ApplyStrategyAppend(cfg *config.Manager, au *auth.Manager, researchDir, actor, target, ruleID string, known func(string) bool) (bool, string, error) {
	if cfg == nil || au == nil {
		return false, "no_server_context", nil
	}
	if !switchSyncUIDAllowed(target) {
		return false, "uid_not_whitelisted", nil
	}
	if !switchSyncRuleAllowed(ruleID) {
		return false, "invalid_rule_id", nil
	}
	if known != nil && !known(ruleID) {
		return false, "unknown_rule", nil
	}
	own, ok := cfg.StoredQMTConfigFor(target)
	if !ok || !own.Enabled {
		return false, "qmt_disabled", nil
	}
	for _, s := range own.Strategies {
		if s == ruleID {
			return false, "unchanged", nil
		}
	}
	own.Strategies = append(append([]string{}, own.Strategies...), ruleID)
	if err := cfg.SetQMTConfigFor(target, &own); err != nil {
		return false, "persist_failed", err
	}
	// 写后复读自证：读回必须含该规则（SetQMTConfigFor 内部已校验，再保险一层）。
	back, backOK := cfg.StoredQMTConfigFor(target)
	if !backOK {
		return false, "readback_failed", fmt.Errorf("switch_sync: stored config unreadable after write")
	}
	found := false
	for _, s := range back.Strategies {
		if s == ruleID {
			found = true
			break
		}
	}
	if !found {
		return false, "readback_failed", fmt.Errorf("switch_sync: readback missing %s", ruleID)
	}
	if strings.TrimSpace(actor) == "" {
		actor = "research"
	}
	opslog.Audit("research_approved_switch", actor, target, ruleID)
	_ = researchDir
	out := carrier.EnqueueDirtyForAccount(cfg, au, target, "research_approved_switch")
	if q, _ := out["queued"].(bool); !q {
		if why, _ := out["reason"].(string); why != "" {
			opslog.Logf("research", "carrier_dirty_enqueued=false uid=%s rule=%s reason=%s", target, ruleID, why)
		}
	} else {
		opslog.Logf("research", "carrier_dirty_enqueued=true uid=%s rule=%s", target, ruleID)
	}
	return true, "appended", nil
}

// WithdrawApprovedSwitch §NONFACTOR-CORE-METRIC G7：从单个账号白名单移除规则并写后复读；
// 同步排重烘让派生层把 fac_/pat_ 的 rule_arm 落回 off。返回是否发生变更。
func WithdrawApprovedSwitch(cfg *config.Manager, au *auth.Manager, target, ruleID string) (bool, error) {
	if cfg == nil || au == nil || !switchSyncUIDAllowed(target) || !switchSyncRuleAllowed(ruleID) {
		return false, nil
	}
	own, ok := cfg.StoredQMTConfigFor(target)
	if !ok {
		return false, nil
	}
	kept := make([]string, 0, len(own.Strategies))
	removed := false
	for _, s := range own.Strategies {
		if s == ruleID {
			removed = true
			continue
		}
		kept = append(kept, s)
	}
	if !removed {
		return false, nil
	}
	own.Strategies = kept
	if err := cfg.SetQMTConfigFor(target, &own); err != nil {
		return false, err
	}
	back, ok := cfg.StoredQMTConfigFor(target)
	if !ok {
		return false, fmt.Errorf("switch_sync: stored config unreadable after withdraw")
	}
	for _, s := range back.Strategies {
		if s == ruleID {
			return false, fmt.Errorf("switch_sync: withdraw readback still has %s", ruleID)
		}
	}
	opslog.Audit("research_approved_switch_withdraw", "demote", target, ruleID)
	_ = carrier.EnqueueDirtyForAccount(cfg, au, target, "research_approved_switch_withdraw")
	return true, nil
}

// ConsumeSwitchSync 周期消费者：先消费 G7 退役撤开关队列，再按当前北京时间判定窗口后
// 消费两账号待同步队列。写窗口外保留队列；auto_switch_enabled 显式 false 时不消费（缺省开）。
func ConsumeSwitchSync(cfg *config.Manager, au *auth.Manager, dataDir string, known func(string) bool) error {
	return ConsumeSwitchSyncAt(cfg, au, dataDir, known, cntime.Now())
}

// ConsumeSwitchSyncAt 可注入当前时间的消费入口（测试用）。
func ConsumeSwitchSyncAt(cfg *config.Manager, au *auth.Manager, dataDir string, known func(string) bool, now time.Time) error {
	if cfg == nil || au == nil {
		return nil
	}
	if strings.TrimSpace(dataDir) == "" {
		dataDir = au.DataDir()
	}
	rules := cfg.Get()
	if rules == nil || !rules.Research.AutoSwitchOn() {
		return nil
	}
	// G7 退役撤开关：安全优先不受写窗口限制（先撤后烘）。
	wpath := switchWithdrawPath(dataDir)
	if raw, err := os.ReadFile(wpath); err == nil {
		var ids []string
		if json.Unmarshal(raw, &ids) == nil && len(ids) > 0 {
			for _, id := range ids {
				for _, uid := range SwitchSyncUIDs {
					if _, werr := WithdrawApprovedSwitch(cfg, au, uid, id); werr != nil {
						opslog.Logf("research", "switch_withdraw_error uid=%s rule=%s err=%v", uid, id, werr)
					}
				}
			}
			_ = os.Remove(wpath)
		}
	}
	if !inSwitchSyncWindow(now) {
		return nil
	}
	for _, uid := range SwitchSyncUIDs {
		path := switchSyncQueuePath(dataDir, uid)
		entries := readSwitchSyncQueue(path)
		if len(entries) == 0 {
			continue
		}
		limit := len(entries)
		if limit > SwitchSyncLimit {
			limit = SwitchSyncLimit
			opslog.Logf("research", "SWITCH_SYNC_LIMIT uid=%s queue=%d limit=%d", uid, len(entries), SwitchSyncLimit)
		}
		remaining := make([]switchSyncEntry, 0, len(entries))
		for i, e := range entries {
			if i >= limit {
				remaining = append(remaining, e)
				continue
			}
			appended, reason, err := ApplyStrategyAppend(cfg, au, dataDir, "switch_sync", uid, e.RuleID, known)
			if err != nil || (reason != "appended" && reason != "unchanged") {
				e.Tries++
				if err != nil {
					opslog.Logf("research", "switch_sync_apply_error uid=%s rule=%s err=%v", uid, e.RuleID, err)
				}
				if e.Tries >= switchSyncMaxTries {
					deadPath := filepath.Join(dataDir, "accounts", uid, "pending_switch_sync.dead.json")
					dead := readSwitchSyncQueue(deadPath)
					dead = append(dead, e)
					_ = writeSwitchSyncQueue(deadPath, dead)
					opslog.Logf("research", "switch_sync_dead_letter uid=%s rule=%s reason=%s", uid, e.RuleID, reason)
					continue
				}
				remaining = append(remaining, e)
				continue
			}
			_ = appended
		}
		if err := writeSwitchSyncQueue(path, remaining); err != nil {
			return err
		}
	}
	return nil
}
