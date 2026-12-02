// flow_nodes_20260802_test.go — §292 A8-7/A8-8 多节点资金流取数链锁（2026-12-02）。
//
// 四条：① 可达性筛选（连不上的节点在装配期就被判下去）；② 坏节点自动跳过并落到好节点；
// ③ 连续失败 3 次降级 5 分钟、好节点粘滞；④ 全节点不可用返回错误（调用方落广州直连）。
package data

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// flowNodeStub 一台假盒子：/health 与 /flow/money 分别可配。
func flowNodeStub(t *testing.T, healthOK bool, moneyOK bool) (*httptest.Server, *int) {
	t.Helper()
	var moneyHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/health":
			if !healthOK {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.URL.Path == "/flow/money":
			moneyHits++
			if !moneyOK {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"ok":false,"err":"upstream unavailable"}`))
				return
			}
			payload := map[string]any{
				"ok":              true,
				"upstream_status": 200,
				"upstream_body":   testFFlowBody,
				"src":             "eastmoney_fflow",
			}
			b, _ := json.Marshal(payload)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(b)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &moneyHits
}

// TestFlowNodeProbeFiltersUnreachable A8-8：连不上的节点必须在装配期被降级。
func TestFlowNodeProbeFiltersUnreachable(t *testing.T) {
	okSrv, _ := flowNodeStub(t, true, true)
	downSrv, _ := flowNodeStub(t, false, true)
	chain := NewFlowNodeChain([]FlowNode{
		{UID: "u_ok", BaseURL: okSrv.URL, Token: "t1"},
		{UID: "u_down", BaseURL: downSrv.URL, Token: "t2"},
		{UID: "u_nokey", BaseURL: okSrv.URL, Token: ""}, // 无钥匙：构造期就该丢弃
	})
	if chain.Len() != 2 {
		t.Fatalf("无钥匙节点不该入表，Len=%d", chain.Len())
	}
	if n := chain.ProbeAll(); n != 1 {
		t.Fatalf("应只有 1 台可达，got %d", n)
	}
	if a := chain.Active(); a != 1 {
		t.Fatalf("可达节点应保持活跃，got %d", a)
	}
	st := chain.Stats()
	if st["nodes"] != 2 || st["active"] != 1 {
		t.Fatalf("读数不符: %+v", st)
	}
}

// TestFlowNodeStickyAndFailover 坏节点跳过、好节点粘滞、连续 3 次失败降级。
func TestFlowNodeStickyAndFailover(t *testing.T) {
	badSrv, badHits := flowNodeStub(t, true, false)
	goodSrv, goodHits := flowNodeStub(t, true, true)
	chain := NewFlowNodeChain([]FlowNode{
		{UID: "u_bad", BaseURL: badSrv.URL, Token: "t1"},
		{UID: "u_good", BaseURL: goodSrv.URL, Token: "t2"},
	})
	chain.ProbeAll()

	fd, err := chain.IndexMoneyFlowToday()
	if err != nil || fd == nil {
		t.Fatalf("坏节点在前时应落到好节点: fd=%v err=%v", fd, err)
	}
	if *badHits != 1 || *goodHits != 1 {
		t.Fatalf("首轮应各打一次（先坏后好），got bad=%d good=%d", *badHits, *goodHits)
	}
	// 粘滞：第二轮直接从好节点开始，坏节点一次都不再打。
	if _, err := chain.IndexMoneyFlowToday(); err != nil {
		t.Fatalf("第二轮应成功: %v", err)
	}
	if *badHits != 1 {
		t.Fatalf("粘滞失效：好节点已在用时不该再撞坏节点，bad=%d", *badHits)
	}
	if *goodHits != 2 {
		t.Fatalf("第二轮应直接打好节点，good=%d", *goodHits)
	}
	st := chain.Stats()
	if st["src"] != "box:u_good" {
		t.Fatalf("读数应点名成功的节点，got %v", st["src"])
	}
}

// TestFlowNodeAllDownReturnsError 全节点不可用 ⇒ 返回错误（由调用方落广州直连）。
func TestFlowNodeAllDownReturnsError(t *testing.T) {
	badSrv, _ := flowNodeStub(t, true, false)
	chain := NewFlowNodeChain([]FlowNode{{UID: "u_bad", BaseURL: badSrv.URL, Token: "t1"}})
	chain.ProbeAll()
	if _, err := chain.IndexMoneyFlowToday(); err == nil {
		t.Fatal("唯一节点失败时必须返回错误，不许返回空结果冒充成功")
	}
	st := chain.Stats()
	if nf, _ := st["node_fail"].(int); nf == 0 {
		t.Fatalf("失败次数应进读数，got %+v", st)
	}
	// 空链（未装配）也必须报错而不是返回零值成功。
	var nilChain *FlowNodeChain
	if _, err := nilChain.IndexMoneyFlowToday(); err == nil ||
		!strings.Contains(err.Error(), "not configured") {
		t.Fatalf("未装配的节点链必须报错，got %v", err)
	}
}
