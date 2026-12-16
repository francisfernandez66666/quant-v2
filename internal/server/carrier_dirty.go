package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
)

// carrierDirtyForAccount 2026-12-16 §7.5.2：账号级配置保存后，只给目标账号排一次重烘。
//
// 资格前检与 fanout::accounts_with_carrier 同源（accounts/<uid>/box_key.json 存在 &&
// qmt.enabled=true）；不合格不入队并如实回 reason。哈希覆盖该账号载体实际消费的
// 账号级输入（白名单/额度/预算/回踩/账号规则 scrub 凭据），全局 rules.strategy.*
// 不进单账号哈希（§7.5.4）。哈希不变不排队；返回 carrier_delivery 事实，不承诺已生效。
func (s *Server) carrierDirtyForAccount(target, reason string) map[string]interface{} {
	out := map[string]interface{}{"queued": false, "hash": "", "prev_hash": "", "direction": "", "reason": reason}
	if s == nil || s.auth == nil || s.cfg == nil || target == "" {
		out["reason"] = "no_server_context"
		return out
	}
	dataDir := s.auth.DataDir()
	boxKey := filepath.Join(dataDir, "accounts", target, "box_key.json")
	if _, err := os.Stat(boxKey); err != nil {
		out["reason"] = "no_box_key"
		return out
	}
	cfg := s.cfg.GetQMTConfigFor(target)
	if cfg == nil || !cfg.Enabled {
		out["reason"] = "qmt_disabled"
		return out
	}
	hash := carrierEffectiveHashOf(*cfg)
	out["hash"] = hash
	hashPath := filepath.Join(dataDir, "accounts", target, "carrier_effective_hash")
	prev := ""
	if raw, err := os.ReadFile(hashPath); err == nil {
		prev = strings.TrimSpace(string(raw))
	}
	out["prev_hash"] = prev
	if prev != "" && prev == hash {
		out["reason"] = "unchanged"
		return out
	}
	// 方向分流：新白名单是旧白名单的真子集 → 收窄类（intraday_priority=true），否则放宽类。
	direction := "widen"
	wlPath := filepath.Join(dataDir, "accounts", target, "carrier_last_whitelist.json")
	if raw, err := os.ReadFile(wlPath); err == nil {
		var oldWL []string
		if json.Unmarshal(raw, &oldWL) == nil {
			oldSet := map[string]bool{}
			for _, x := range oldWL {
				oldSet[x] = true
			}
			newSet := map[string]bool{}
			for _, x := range cfg.Strategies {
				newSet[x] = true
			}
			subset := true
			for x := range newSet {
				if !oldSet[x] {
					subset = false
					break
				}
			}
			if subset && len(newSet) < len(oldSet) {
				direction = "narrow"
			}
		}
	}
	out["direction"] = direction
	// 已有同哈希 pending：查 urgent 文件是否已含该账号且带 strategy_switch 类
	urgentPath := filepath.Join(dataDir, "carrier_urgent.json")
	if raw, err := os.ReadFile(urgentPath); err == nil {
		var doc struct {
			Accounts []string `json:"accounts"`
			Market   bool     `json:"market"`
		}
		if json.Unmarshal(raw, &doc) == nil && !doc.Market {
			for _, u := range doc.Accounts {
				if u == target {
					out["reason"] = "already_pending"
					return out
				}
			}
		}
	}
	if err := enqueueUrgentAccount(dataDir, target, direction == "narrow"); err != nil {
		out["reason"] = "enqueue_failed"
		return out
	}
	// 记录本次白名单（供下次方向判定）；哈希只在发布成功后由烘焙侧写入，不在这里写。
	_ = os.WriteFile(wlPath, []byte(mustJSON(cfg.Strategies)), 0o644)
	out["queued"] = true
	out["reason"] = "queued"
	return out
}

// carrierEffectiveHashOf 账号级载体输入规范化 JSON 的 sha256（键排序、ASCII、scrub token）。
func carrierEffectiveHashOf(cfg interface{}) string {
	b, _ := json.Marshal(cfg)
	var m map[string]interface{}
	_ = json.Unmarshal(b, &m)
	if m != nil {
		for _, k := range []string{"token", "report_token"} {
			if _, ok := m[k]; ok {
				m[k] = "***"
			}
		}
	}
	canonical := canonicalJSON(m)
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

// canonicalJSON 稳定序列化：map 键按字典序排序（与烘焙侧 canonical 口径一致）。
func canonicalJSON(v interface{}) string {
	switch t := v.(type) {
	case map[string]interface{}:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var sb strings.Builder
		sb.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				sb.WriteByte(',')
			}
			kb, _ := json.Marshal(k)
			sb.Write(kb)
			sb.WriteByte(':')
			sb.WriteString(canonicalJSON(t[k]))
		}
		sb.WriteByte('}')
		return sb.String()
	case []interface{}:
		var sb strings.Builder
		sb.WriteByte('[')
		for i, x := range t {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(canonicalJSON(x))
		}
		sb.WriteByte(']')
		return sb.String()
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

func mustJSON(v interface{}) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// enqueueUrgentAccount 账号级合并写入 <DATA_DIR>/carrier_urgent.json（与引擎侧同形：
// seq+1、accounts 去重追加、kinds 追加 strategy_switch、market 只升不降、原子写）。
func enqueueUrgentAccount(dataDir, uid string, market bool) error {
	path := filepath.Join(dataDir, "carrier_urgent.json")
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
	have := false
	for _, k := range kinds {
		if k == "strategy_switch" {
			have = true
			break
		}
	}
	if !have {
		kinds = append(kinds, "strategy_switch")
	}
	marketFlag := market
	if cur, ok := doc["market"].(bool); ok && cur {
		marketFlag = true
	}
	accounts := []interface{}{}
	if cur, ok := doc["accounts"].([]interface{}); ok {
		accounts = cur
	}
	found := false
	for _, a := range accounts {
		if sa, ok := a.(string); ok && sa == uid {
			found = true
			break
		}
	}
	if !found && uid != "" {
		accounts = append(accounts, uid)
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
		return err
	}
	return data.AtomicWrite(path, body, 0o644)
}
