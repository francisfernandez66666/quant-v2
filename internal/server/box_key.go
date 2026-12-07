// box_key.go — §HUANGTAI §3.6（2026-12-07）「盒子 key 已分配」的云端判据。
//
// owner 裁决 #7：盒子相关的计算与回传只对"分配过盒子 key"的账号发生。判据的
// 唯一真源是 `<dataDir>/accounts/<uid>/box_key.json`（分配 key 的安装动作写入，
// 文件里不含 token）。Python 侧同一份实现在 `scripts/carrier_box_key.py`：
// 扇出/烘焙读那一份，上行接收口（本文件）读这一份，两边 schema 必须一致。
//
// 为什么不用"网关非环回"或"有心跳"当判据：前者把运营账号恒算进来，后者只要留过
// 一个历史心跳文件就永远合格——两种都是"看起来像有盒子"，不是"确实分配过 key"。
//
// English: the cloud-side half of the single "was a box key allocated to this
// account" criterion; mirrors scripts/carrier_box_key.py.
package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// boxKeyAllocatedAt 判定某账号的盒子 key 分配记录是否存在、合法且未过期。
// 返回 (allocated, reason)；reason 只用于日志/读数，不参与业务分支。
//
// 与 Python 侧一致的六种 reason：ok / no_uid / missing / bad_json /
// no_key_id / no_allocated_at / expired。
func boxKeyAllocatedAt(dataDir, uid string, now time.Time) (bool, string) {
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return false, "no_uid"
	}
	path := filepath.Join(dataDir, "accounts", uid, "box_key.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, "missing"
		}
		return false, "bad_json"
	}
	var doc struct {
		KeyID       string `json:"key_id"`
		AllocatedAt string `json:"allocated_at"`
		ExpiresAt   string `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false, "bad_json"
	}
	if strings.TrimSpace(doc.KeyID) == "" {
		return false, "no_key_id"
	}
	if strings.TrimSpace(doc.AllocatedAt) == "" {
		return false, "no_allocated_at"
	}
	if exp := strings.TrimSpace(doc.ExpiresAt); exp != "" {
		if t, err := time.Parse(time.RFC3339, exp); err == nil && !now.Before(t) {
			return false, "expired"
		}
	}
	return true, "ok"
}

// boxKeyAllocated 服务器视角的包装：取 auth 管理器持有的数据目录（与 auth.json 同根）。
// auth 未装配时按"未分配"处理（fail-closed：宁可少回传，不可把无 key 账号的
// 影子判定当成有效证据）。
func (s *Server) boxKeyAllocated(uid string) bool {
	if s == nil || s.auth == nil {
		return false
	}
	ok, _ := boxKeyAllocatedAt(s.auth.DataDir(), uid, time.Now())
	return ok
}
