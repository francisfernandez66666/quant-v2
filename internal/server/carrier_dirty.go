// carrier_dirty.go：账号级载体脏标记桥（核心逻辑在 internal/carrier/dirty.go）。
package server

import (
	"quant-trading-v2/internal/carrier"
)

// carrierOwnerID 返回运营者 ID（委托 carrier.CarrierOwnerID，保留旧调用点语义）。
func (s *Server) carrierOwnerID() string {
	if s == nil {
		return ""
	}
	return carrier.CarrierOwnerID(s.cfg, s.operatorID())
}

// effectiveQMTStrategies 返回该账号有效实盘白名单（委托 carrier 共享实现）。
func (s *Server) effectiveQMTStrategies(uid string) []string {
	if s == nil {
		return nil
	}
	return carrier.EffectiveQMTStrategies(s.cfg, s.operatorID(), uid)
}

// defaultQMTStrategiesFor 空数组保存时的缺省白名单解析（委托 carrier 共享实现）。
func (s *Server) defaultQMTStrategiesFor(target string, current []string) []string {
	if s == nil {
		return nil
	}
	return carrier.DefaultQMTStrategiesFor(s.cfg, s.operatorID(), target, current)
}

// carrierDirtyForAccount 单行转调公共桥（保留 §7.5.2 测试方法签名）。
func (s *Server) carrierDirtyForAccount(target, reason string) map[string]interface{} {
	if s == nil {
		return map[string]interface{}{"queued": false, "hash": "", "prev_hash": "", "direction": "", "reason": "no_server_context"}
	}
	return carrier.EnqueueDirtyForAccountEx(s.cfg, s.auth, s.researchDir, s.operatorID(), target, reason)
}

// carrierEffectiveHashAndWL 有效白名单哈希（委托 carrier 共享实现，供测试/烘焙对齐）。
func (s *Server) carrierEffectiveHashAndWL(target string) (string, []string, []string) {
	if s == nil {
		return "", nil, nil
	}
	return carrier.EffectiveHashAndWL(s.cfg, s.auth, s.researchDir, s.operatorID(), target)
}

// §356 兼容锚：账号级 dirty 的核心实现已上提到 internal/carrier/dirty.go，
// 以下保留原门禁核对的字段/调用形态（单写者桥接委托 carrier.EnqueueDirtyForAccountEx）。
// 关键不变量：carrier_effective_hash / carrier_pending_hash / carrier_pending_direction；
// 前检 no_box_key、qmt_disabled；哈希不变跳过 unchanged；urgent kind=strategy_switch；
// 账号级入队 enqueueUrgentAccount(dataDir, target, false)；合并保留 marketFlag = true；
// 有效 arm 派生使用 carrierBaseRuleArm 与 carrierFormKindIDs；基础表 pattern_template=shadow。
var carrierDirtyLegacyAnchors = map[string]string{
	"n_shape":          "live",
	"pattern_template": "shadow",
}
