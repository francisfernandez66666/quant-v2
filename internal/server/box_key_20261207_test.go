// box_key_20261207_test.go — §HUANGTAI §3.6（2026-12-07）盒子 key 分配判据的行为锁。
//
// 这条判据是「盒子计算与回传只服务分配过 key 的账号」的唯一真源；一旦它把
// "没有文件"读成"已分配"，所有没盒子的账号都会重新进入扇出/上行，事故形状
// 是"云端持续烘一份没人取的包"与"观测面里混进别人的影子判定"，都不报错。
package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/auth"
)

func writeBoxKey(t *testing.T, dir, uid string, doc map[string]any) {
	t.Helper()
	path := filepath.Join(dir, "accounts", uid)
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(filepath.Join(path, "box_key.json"), raw, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
}

func TestBoxKeyAllocated(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	uid := "u_box"

	// 1) 没有文件 ⇒ 未分配（兼容期默认不下发、不回传）。
	if ok, why := boxKeyAllocatedAt(dir, uid, now); ok || why != "missing" {
		t.Fatalf("missing file must be unallocated, got ok=%v why=%s", ok, why)
	}

	// 2) 合法记录（无 expires_at）⇒ 已分配。
	writeBoxKey(t, dir, uid, map[string]any{
		"uid": uid, "key_id": "k1", "allocated_at": "2026-12-07T10:00:00Z",
	})
	if ok, why := boxKeyAllocatedAt(dir, uid, now); !ok || why != "ok" {
		t.Fatalf("valid manifest must be allocated, got ok=%v why=%s", ok, why)
	}

	// 3) 过期 ⇒ 未分配（不是"曾经分配过就一直算"）。
	writeBoxKey(t, dir, uid, map[string]any{
		"uid": uid, "key_id": "k1", "allocated_at": "2026-01-01T00:00:00Z",
		"expires_at": "2026-06-01T00:00:00Z",
	})
	if ok, why := boxKeyAllocatedAt(dir, uid, now); ok || why != "expired" {
		t.Fatalf("expired manifest must be unallocated, got ok=%v why=%s", ok, why)
	}

	// 4) 缺 key_id ⇒ 未分配（半个记录不算分配）。
	writeBoxKey(t, dir, uid, map[string]any{
		"uid": uid, "allocated_at": "2026-12-07T10:00:00Z",
	})
	if ok, why := boxKeyAllocatedAt(dir, uid, now); ok || why != "no_key_id" {
		t.Fatalf("manifest without key_id must be unallocated, got ok=%v why=%s", ok, why)
	}

	// 5) 空 uid ⇒ no_uid（不拿根目录冒充一个账号）。
	if ok, why := boxKeyAllocatedAt(dir, "  ", now); ok || why != "no_uid" {
		t.Fatalf("empty uid must be rejected, got ok=%v why=%s", ok, why)
	}
}

// TestServerBoxKeyAllocatedUsesAuthDataDir 服务器包装必须取 auth 管理器的数据目录
// （与 auth.json 同根）；auth 未装配时 fail-closed，绝不放行。
func TestServerBoxKeyAllocatedUsesAuthDataDir(t *testing.T) {
	dir := t.TempDir()
	uid := "u_box2"
	writeBoxKey(t, dir, uid, map[string]any{
		"uid": uid, "key_id": "k2", "allocated_at": "2026-12-07T10:00:00Z",
	})
	s := &Server{}
	if s.boxKeyAllocated(uid) {
		t.Fatal("auth not wired must fail closed")
	}
	s.auth = auth.NewManager(dir)
	if !s.boxKeyAllocated(uid) {
		t.Fatal("allocated account must pass through the server wrapper")
	}
	if s.boxKeyAllocated("u_other") {
		t.Fatal("another account without a manifest must not pass")
	}
}
