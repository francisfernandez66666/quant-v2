package carrier

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"time"

	"quant-trading-v2/internal/auth"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/config"
	"quant-trading-v2/internal/data"
)

// §7.5 账号级载体输入哈希口径（server ↔ bake 同一规范化函数）：
// 覆盖该账号载体实际消费的账号级输入（白名单过滤停用后的 enabled_strategies +
// factor_rules 显示收敛体 + 账号 rules 的载体段 scrub 凭据后 + strategy_amounts/allocs +
// 派生后的有效 rule_arm），排除全局 rules.strategy.* 与 mode/auto_sell 等载体不消费字段。
// canonical JSON：键排序、无空白、纯 ASCII（与 scripts/carrier_hot_reload_gz.py 同式）。
var carrierHashSections = []string{
	"qmt", "sizing", "paper", "risk_ctrl", "runtime", "position",
	"enhance", "signal_ctl", "emotion_cycle", "concept", "main_sector", "theme",
}

var carrierFormKindIDs = []string{"dragon", "double_bump", "dragon_return", "n_shape"}

// 2026-12-21 owner 裁决重开 double_bump（仅 dragon_return 维持生产关闭）。
var carrierProductionDisabled = []string{"dragon_return"}

// carrierBaseRuleArm 必须与仓库 qmt_gateway/local_executor_params.json 的 params.rule_arm
// 逐键一致（§356 门禁锁）；派生有效表时只对 FORM_KIND_IDS 做白名单/生产关闭压制。
var carrierBaseRuleArm = map[string]string{
	"break_down":       "live",
	"double_bump":      "live",
	"dragon":           "live",
	"dragon_return":    "off",
	"factor_composite": "live",
	"good_news_fade":   "live",
	"high_churn":       "live",
	"leader_decay":     "live",
	"leader_decay_v2":  "live",
	"n_shape":          "live",
	"pattern_template": "shadow",
}

// CarrierOwnerID 返回账号归属的运营者 ID（cfg 优先，回退 auth admin）。
func CarrierOwnerID(cfg *config.Manager, operatorID string) string {
	if cfg == nil {
		return ""
	}
	if oid := cfg.OperatorID(); oid != "" {
		return oid
	}
	return operatorID
}

// effectiveQMTStrategies 返回该账号有效实盘白名单：本账号 stored → admin 有效 → 全局。
// 空数组/缺省按 §7.5.1 "账号级默认对齐 admin" 回退，不再保留"空=全部允许"旧口径。
func EffectiveQMTStrategies(cfg *config.Manager, operatorID, uid string) []string {
	if cfg == nil {
		return nil
	}
	if cfg := cfg.GetQMTConfigFor(uid); cfg != nil && len(cfg.Strategies) > 0 {
		return append([]string{}, cfg.Strategies...)
	}
	if oid := CarrierOwnerID(cfg, operatorID); oid != "" && oid != uid {
		if a := cfg.GetQMTConfigFor(oid); a != nil && len(a.Strategies) > 0 {
			return append([]string{}, a.Strategies...)
		}
	}
	if g := cfg.Get(); g != nil && len(g.QMT.Strategies) > 0 {
		return append([]string{}, g.QMT.Strategies...)
	}
	return nil
}

// defaultQMTStrategiesFor 用于 applySetQMTConfig 收到空数组时的缺省解析：
// 目标非 admin 取 admin 有效白名单；目标就是 admin 取本次保存前有效值/全局，仍空则拒绝。
func DefaultQMTStrategiesFor(cfg *config.Manager, operatorID, target string, current []string) []string {
	if cfg == nil {
		return nil
	}
	oid := CarrierOwnerID(cfg, operatorID)
	if oid != "" && target != oid {
		if a := cfg.GetQMTConfigFor(oid); a != nil && len(a.Strategies) > 0 {
			return append([]string{}, a.Strategies...)
		}
		if g := cfg.Get(); g != nil && len(g.QMT.Strategies) > 0 {
			return append([]string{}, g.QMT.Strategies...)
		}
		return nil
	}
	if len(current) > 0 {
		return append([]string{}, current...)
	}
	if g := cfg.Get(); g != nil && len(g.QMT.Strategies) > 0 {
		return append([]string{}, g.QMT.Strategies...)
	}
	return nil
}

// carrierDirtyForAccount 2026-12-16 §7.5.2：账号级配置保存后，只给目标账号排一次重烘。
//
// 资格前检与 fanout::accounts_with_carrier 同源（accounts/<uid>/box_key.json 存在 &&
// qmt.enabled=true）；不合格不入队并如实回 reason。哈希覆盖该账号载体实际消费的
// 账号级输入（有效白名单/停用过滤/规则收敛体/账号规则载体段 scrub/额度覆盖/有效 rule_arm），
// 全局 rules.strategy.* 不进单账号哈希（§7.5.4）。哈希不变不排队；同哈希 pending 返回
// already_pending；返回 carrier_delivery 事实，不承诺已生效。
func EnqueueDirtyForAccountEx(cfg *config.Manager, au *auth.Manager, researchDir, operatorID, target, reason string) map[string]interface{} {
	out := map[string]interface{}{"queued": false, "hash": "", "prev_hash": "", "direction": "", "reason": reason}
	if au == nil || cfg == nil || target == "" {
		out["reason"] = "no_server_context"
		return out
	}
	dataDir := au.DataDir()
	boxKey := filepath.Join(dataDir, "accounts", target, "box_key.json")
	if _, err := os.Stat(boxKey); err != nil {
		out["reason"] = "no_box_key"
		return out
	}
	// 资格前检与 fanout::accounts_with_carrier 同源：该账号自己存有 quant_config_json_v1
	// 且其中 qmt.enabled=true（不允许靠继承 admin 的 enabled 混入）。
	ownQMT, ownStored := cfg.StoredQMTConfigFor(target)
	if !ownStored || !ownQMT.Enabled {
		out["reason"] = "qmt_disabled"
		return out
	}
	hash, _, rawWL := EffectiveHashAndWL(cfg, au, researchDir, operatorID, target)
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
	// 同哈希 pending：urgent 已含该账号（或 market 广播）且 pending 记录的哈希就是本次值。
	pendingHashPath := filepath.Join(dataDir, "accounts", target, "carrier_pending_hash")
	pendHash := ""
	if raw, err := os.ReadFile(pendingHashPath); err == nil {
		pendHash = strings.TrimSpace(string(raw))
	}
	urgentPath := filepath.Join(dataDir, "carrier_urgent.json")
	if pendHash == hash {
		if raw, err := os.ReadFile(urgentPath); err == nil {
			var doc struct {
				Accounts []string `json:"accounts"`
				Market   bool     `json:"market"`
			}
			if json.Unmarshal(raw, &doc) == nil {
				pending := doc.Market
				for _, u := range doc.Accounts {
					if u == target {
						pending = true
					}
				}
				if pending {
					out["reason"] = "already_pending"
					return out
				}
			}
		}
	}
	// 方向分流：新有效白名单是旧白名单的真子集 → 收窄类（intraday_priority=true），否则放宽类。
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
			for _, x := range rawWL {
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
	// 账号级入队永远 market=false（market 是全局广播位，不能被单账号保存抬高）。
	if err := enqueueUrgentAccount(dataDir, target, false); err != nil {
		out["reason"] = "enqueue_failed"
		return out
	}
	// 服务端记录本次白名单/待处理哈希/方向（供幂等、方向判定与烘焙侧 manifest 位）。
	_ = os.WriteFile(wlPath, []byte(mustJSON(rawWL)), 0o644)
	_ = os.WriteFile(pendingHashPath, []byte(hash), 0o644)
	_ = os.WriteFile(filepath.Join(dataDir, "accounts", target, "carrier_pending_direction.json"),
		[]byte(mustJSON(map[string]interface{}{"direction": direction, "hash": hash})), 0o644)
	out["queued"] = true
	out["reason"] = "queued"
	return out
}

// carrierEffectiveHashAndWL 计算目标账号有效白名单与 §7.5.4 规范化哈希（server 侧）。
// 与烘焙侧 scripts/carrier_hot_reload_gz.py::carrier_effective_hash 同输入同口径。
// 返回 (hash, 过滤停用后的有效白名单, 解析空值后的原始有效白名单)。
func EffectiveHashAndWL(cfg *config.Manager, au *auth.Manager, researchDir, operatorID, target string) (string, []string, []string) {
	doc := carrierEffectiveRulesDoc(cfg, au, researchDir, operatorID, target)
	rawWL := EffectiveQMTStrategies(cfg, operatorID, target)
	// 两侧统一：live_rules.qmt.strategies = 解析空值后的账号有效白名单（与 load_live 一致）。
	if _, ok := doc["qmt"].(map[string]interface{}); !ok {
		doc["qmt"] = map[string]interface{}{}
	}
	qmtMap := doc["qmt"].(map[string]interface{})
	qmtList := make([]interface{}, 0, len(rawWL))
	for _, x := range rawWL {
		qmtList = append(qmtList, x)
	}
	qmtMap["strategies"] = qmtList
	f := readAppliedFactorRulesForHash(researchDir, au)
	disabled := map[string]bool{}
	byID := map[string]map[string]interface{}{}
	for _, r := range f {
		id, _ := r["id"].(string)
		if id == "" {
			continue
		}
		if en, ok := r["enabled"].(bool); ok && !en {
			disabled[id] = true
		}
		if _, exists := byID[id]; !exists {
			byID[id] = r
		}
	}
	patByID := map[string]map[string]interface{}{}
	for _, r := range readAppliedPatternRulesForHash(researchDir, au) {
		id, _ := r["id"].(string)
		if id == "" {
			continue
		}
		if en, ok := r["enabled"].(bool); ok && !en {
			disabled[id] = true
		}
		if _, exists := patByID[id]; !exists {
			patByID[id] = r
		}
	}
	wlEff := make([]string, 0, len(rawWL))
	for _, id := range rawWL {
		if !disabled[id] {
			wlEff = append(wlEff, id)
		}
	}
	// factor_rules 显示收敛体（与 rebuild_snapshots + sync_strategy_switches 一致，按白名单顺序）。
	sel := make([]interface{}, 0)
	for _, id := range wlEff {
		r, ok := byID[id]
		if !ok {
			continue
		}
		item := map[string]interface{}{"id": id, "name": id}
		for _, k := range []string{"factors", "weights", "directions", "buy_threshold", "entry_style",
			"shadow", "rule_arm"} {
			if v, ok := r[k]; ok {
				item[k] = v
			}
		}
		if _, ok := item["entry_style"]; !ok {
			if id == "fac_118" {
				item["entry_style"] = "left"
			} else {
				item["entry_style"] = "unclassified"
			}
		}
		sel = append(sel, item)
	}
	patSel := make([]interface{}, 0)
	for _, id := range wlEff {
		r, ok := patByID[id]
		if !ok {
			continue
		}
		conds := make([]interface{}, 0)
		if rawConds, ok := r["conds"].([]interface{}); ok {
			for _, rawCond := range rawConds {
				cond, ok := rawCond.(map[string]interface{})
				if !ok {
					continue
				}
				factor, _ := cond["factor"].(string)
				if factor == "" {
					continue
				}
				item := map[string]interface{}{"factor": factor}
				for _, k := range []string{"min", "max"} {
					if v, ok := cond[k]; ok {
						item[k] = v
					}
				}
				conds = append(conds, item)
			}
		}
		patSel = append(patSel, map[string]interface{}{
			"id": id, "name": id, "conds": conds,
		})
	}
	// 账号载体段（scrub 凭据；剔除全局 strategy 与 qmt.mode/auto_sell）。
	live := map[string]interface{}{}
	normDoc := normalizeRulesDoc(doc)
	for _, sec := range carrierHashSections {
		v, ok := normDoc[sec]
		if !ok {
			continue
		}
		sv := scrubHashValue(v)
		if sec == "qmt" {
			if m, ok := sv.(map[string]interface{}); ok {
				delete(m, "mode")
				delete(m, "auto_sell")
			}
		}
		live[sec] = sv
	}
	amounts := map[string]interface{}{}
	allocs := map[string]interface{}{}
	if m, ok := normDoc["qmt"].(map[string]interface{}); ok {
		if x, ok := m["strategy_amounts"].(map[string]interface{}); ok {
			amounts = x
		}
		if x, ok := m["strategy_allocs"].(map[string]interface{}); ok {
			allocs = x
		}
	}
	// 派生后的有效 rule_arm（白名单外强制 off / 生产关闭永久 off）。
	arm := map[string]interface{}{}
	for k, v := range carrierBaseRuleArm {
		arm[k] = v
	}
	prodOff := map[string]bool{}
	for _, id := range carrierProductionDisabled {
		prodOff[id] = true
	}
	inWL := map[string]bool{}
	for _, id := range wlEff {
		inWL[id] = true
	}
	for _, sid := range carrierFormKindIDs {
		if prodOff[sid] || !inWL[sid] {
			arm[sid] = "off"
			continue
		}
		if mode, _ := arm[sid].(string); mode != "live" && mode != "shadow" && mode != "off" {
			arm[sid] = "shadow"
		}
	}
	payload := map[string]interface{}{
		"enabled_strategies": wlEff,
		"factor_rules":       sel,
		"live_rules":         live,
		"strategy_amounts":   amounts,
		"strategy_allocs":    allocs,
		"rule_arm":           arm,
	}
	if len(patSel) > 0 {
		payload["pattern_rules"] = patSel
	}
	canonical := canonicalJSON(payload)
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:]), wlEff, rawWL
}

func normalizeRulesDoc(doc map[string]interface{}) map[string]interface{} {
	if doc == nil {
		return map[string]interface{}{}
	}
	if _, hasQMT := doc["qmt"]; !hasQMT {
		if r, ok := doc["rules"].(map[string]interface{}); ok {
			return r
		}
	}
	return doc
}

// carrierEffectiveRulesDoc 取目标账号生效的账号级规则文档（stored → admin stored →
// 历史系统级 → 全局默认 marshal），保持与 auth.json 中原始 JSON 同形以便与烘焙侧对齐。
func carrierEffectiveRulesDoc(cfg *config.Manager, au *auth.Manager, researchDir, operatorID, uid string) map[string]interface{} {
	dataDir := ""
	if au != nil {
		dataDir = au.DataDir()
	}
	_ = dataDir
	tryRaw := func(u string) map[string]interface{} {
		if cfg == nil || u == "" {
			return nil
		}
		raw, ok := cfg.AccountKVRaw(u, "quant_config_json_v1")
		if !ok || len(raw) == 0 {
			return nil
		}
		var m map[string]interface{}
		if json.Unmarshal(raw, &m) != nil || m == nil {
			return nil
		}
		return normalizeRulesDoc(m)
	}
	if m := tryRaw(uid); m != nil {
		return m
	}
	if oid := CarrierOwnerID(cfg, operatorID); oid != "" && oid != uid {
		if m := tryRaw(oid); m != nil {
			return m
		}
	}
	if m := tryRaw(""); m != nil {
		return m
	}
	var m map[string]interface{}
	if cfg != nil {
		if b, err := json.Marshal(cfg.GetRulesFor(uid)); err == nil {
			_ = json.Unmarshal(b, &m)
		}
	}
	if m == nil {
		m = map[string]interface{}{}
	}
	return normalizeRulesDoc(m)
}

// readAppliedFactorRulesForHash 读 applied_factors.json（list 或 {rules:[...]}；不含凭据）。
func readAppliedFactorRulesForHash(researchDir string, au *auth.Manager) []map[string]interface{} {
	dir := researchDir
	if dir == "" && au != nil {
		dir = au.DataDir()
	}
	if dir == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(dir, "applied_factors.json"))
	if err != nil || len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	var v interface{}
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	var list []interface{}
	switch t := v.(type) {
	case []interface{}:
		list = t
	case map[string]interface{}:
		if rs, ok := t["rules"].([]interface{}); ok {
			list = rs
		}
	}
	out := make([]map[string]interface{}, 0, len(list))
	for _, x := range list {
		if m, ok := x.(map[string]interface{}); ok {
			out = append(out, m)
		}
	}
	return out
}

// readAppliedPatternRulesForHash 读 applied_patterns.json（list 或 {rules/patterns:[...]}；不含凭据）。
func readAppliedPatternRulesForHash(researchDir string, au *auth.Manager) []map[string]interface{} {
	dir := researchDir
	if dir == "" && au != nil {
		dir = au.DataDir()
	}
	if dir == "" {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(dir, "applied_patterns.json"))
	if err != nil || len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	var v interface{}
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	var list []interface{}
	switch t := v.(type) {
	case []interface{}:
		list = t
	case map[string]interface{}:
		if rs, ok := t["rules"].([]interface{}); ok {
			list = rs
		} else if rs, ok := t["patterns"].([]interface{}); ok {
			list = rs
		} else if _, hasID := t["id"]; hasID {
			list = []interface{}{t}
		}
	}
	out := make([]map[string]interface{}, 0, len(list))
	for _, x := range list {
		if m, ok := x.(map[string]interface{}); ok {
			out = append(out, m)
		}
	}
	return out
}

// scrubHashValue 递归剔除凭据键（与烘焙侧 _hash_scrub 同口径）。
func scrubHashValue(v interface{}) interface{} {
	switch t := v.(type) {
	case map[string]interface{}:
		out := map[string]interface{}{}
		for k, val := range t {
			lk := strings.ToLower(k)
			if strings.Contains(lk, "token") || strings.Contains(lk, "password") ||
				strings.Contains(lk, "secret") || strings.Contains(lk, "api_key") {
				continue
			}
			out[k] = scrubHashValue(val)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(t))
		for i, x := range t {
			out[i] = scrubHashValue(x)
		}
		return out
	default:
		return v
	}
}

// canonicalJSON 稳定序列化：map 键按字典序排序、无空白、ASCII 转义（与 Python
// json.dumps(..., sort_keys=True, separators=(",",":"), ensure_ascii=True) 对齐）。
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
			sb.WriteString(jsonQuoteASCII(k))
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
	case []string:
		var sb strings.Builder
		sb.WriteByte('[')
		for i, x := range t {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(jsonQuoteASCII(x))
		}
		sb.WriteByte(']')
		return sb.String()
	case map[string]string:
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
			sb.WriteString(jsonQuoteASCII(k))
			sb.WriteByte(':')
			sb.WriteString(jsonQuoteASCII(t[k]))
		}
		sb.WriteByte('}')
		return sb.String()
	case string:
		return jsonQuoteASCII(t)
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return "null"
		}
		if t == 0 {
			return "0"
		}
		if math.Trunc(t) == t && math.Abs(t) < 1e15 {
			return strconv.FormatInt(int64(t), 10)
		}
		b, _ := json.Marshal(t)
		return string(b)
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case bool:
		if t {
			return "true"
		}
		return "false"
	case nil:
		return "null"
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

// jsonQuoteASCII 把字符串序列化为纯 ASCII JSON 字面量（与 Python ensure_ascii 对齐）。
func jsonQuoteASCII(s string) string {
	var sb strings.Builder
	sb.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			sb.WriteString("\\\"")
		case '\\':
			sb.WriteString("\\\\")
		case '\b':
			sb.WriteString("\\b")
		case '\f':
			sb.WriteString("\\f")
		case '\n':
			sb.WriteString("\\n")
		case '\r':
			sb.WriteString("\\r")
		case '\t':
			sb.WriteString("\\t")
		default:
			if r < 0x20 {
				sb.WriteString("\\u")
				sb.WriteString(hex4(uint16(r)))
			} else if r < 0x7f {
				sb.WriteByte(byte(r))
			} else if r <= 0xffff {
				sb.WriteString("\\u")
				sb.WriteString(hex4(uint16(r)))
			} else {
				r2 := r - 0x10000
				hi := uint16(0xd800 + (r2 >> 10))
				lo := uint16(0xdc00 + (r2 & 0x3ff))
				sb.WriteString("\\u")
				sb.WriteString(hex4(hi))
				sb.WriteString("\\u")
				sb.WriteString(hex4(lo))
			}
		}
	}
	sb.WriteByte('"')
	return sb.String()
}

func hex4(v uint16) string {
	const digits = "0123456789abcdef"
	return string([]byte{
		digits[(v>>12)&0xf], digits[(v>>8)&0xf], digits[(v>>4)&0xf], digits[v&0xf],
	})
}

func mustJSON(v interface{}) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// enqueueUrgentAccount 账号级合并写入 <DATA_DIR>/carrier_urgent.json（与引擎侧同形：
// seq+1、accounts 去重追加、kinds 追加 strategy_switch、market 只升不降（本次传 false 不会抬高）、
// 原子写）。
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

// EnqueueDirtyForAccount 账号级载体输入变更后排队一次重烘（§APPROVED-SWITCH-AUTOBAKE 公共桥）。
// 资格前检：<dataDir>/accounts/<uid>/box_key.json 存在且账号自身 qmt.enabled=true；
// 哈希不变返回 unchanged，同哈希 pending 返回 already_pending。
func EnqueueDirtyForAccount(cfg *config.Manager, au *auth.Manager, target, reason string) map[string]interface{} {
	op := ""
	if cfg != nil {
		op = cfg.OperatorID()
	}
	if op == "" && au != nil {
		op = au.AdminID()
	}
	return EnqueueDirtyForAccountEx(cfg, au, "", op, target, reason)
}
