// advice_per_account_20261207_test.go — §ADVICE-PER-ACCOUNT（2026-12-07）引擎侧不变量。
//
// 共享引擎下"建议归属"从单一 owner 改成成员列表；三条状态必须按 uid 分家，
// 否则 A 的止损探针/回撤峰值/撤单动作会算到 B 头上（串账，且不会报错）：
//
//	① memberIDs() 是本引擎成员的**副本**（调用方改切片不能改引擎）；
//	② disciplineTrackerFor(uid) 每个账号一份（惰性）；
//	③ 无成员/无 userID 的旧装配回退单 "" 账号，保持 ListFor("") 的存量语义。
package engine

import "testing"

func TestMemberIDsReturnsACopy(t *testing.T) {
	var e Engine
	e.members = []string{"u_a", "u_b"}
	got := e.memberIDs()
	if len(got) != 2 || got[0] != "u_a" || got[1] != "u_b" {
		t.Fatalf("memberIDs = %v", got)
	}
	got[0] = "mutated"
	if e.members[0] != "u_a" {
		t.Fatal("memberIDs must return a copy (external mutation must not leak in)")
	}
}

func TestMemberIDsFallbacks(t *testing.T) {
	var single Engine
	single.userID = "u_only"
	if got := single.memberIDs(); len(got) != 1 || got[0] != "u_only" {
		t.Fatalf("single-user fallback = %v", got)
	}
	var legacy Engine
	if got := legacy.memberIDs(); len(got) != 1 || got[0] != "" {
		t.Fatalf("legacy fallback = %v", got)
	}
}

// TestDisciplineTrackerIsPerUser 同一 uid 复用同一份状态机，不同 uid 必须分家
// ——共享引擎按成员循环时，这一步走错就是 A 的止损探针算到 B 头上。
func TestDisciplineTrackerIsPerUser(t *testing.T) {
	var e Engine
	a1 := e.disciplineTrackerFor("u_a")
	a2 := e.disciplineTrackerFor("u_a")
	b := e.disciplineTrackerFor("u_b")
	if a1 != a2 {
		t.Fatal("same uid must reuse its own tracker")
	}
	if a1 == b {
		t.Fatal("different uids must NOT share one tracker (cross-account contamination)")
	}
	if e.disciplineTrackerFor("u_a") != a1 {
		t.Fatal("tracker map entry was replaced")
	}
}
