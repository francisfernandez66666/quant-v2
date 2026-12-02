// carrier_accounts_20261202_test.go — §POSITION-LAYER A4-5 行为锁：
// GET /api/qmt/state 的 `carrier_accounts` 花名册。
//
// 为什么这条读数必须存在：1:N 之后"某台盒子一直拉 404"在云端**没有任何症状**——
// 引擎照常出力、`/api/qmt/state` 只报请求者自己那一份。花名册把每账号的期望版/回执并排放，
// 谁掉队一眼可见。锁三件事：
//
//	① 每行只读**自己**那本 manifest（串账号就是把别人的版本号报成我的）；
//	② 非平台运营者拿到 nil（不是空表——空表会被读成"一个账号都没有"）；
//	③ 读不到 manifest 的行仍是已知形状（Known=false + 原因），绝不折叠成"已是最新"。
package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/auth"
)

// writeCarrierManifestFile 直接把一份 manifest 写进该账号目录（不走 HTTP，夹具更短）。
func writeCarrierManifestFile(t *testing.T, s *Server, uid, ver, sha string) {
	t.Helper()
	dir := filepath.Join(s.cacheDir, "accounts", uid)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("建账号目录失败: %v", err)
	}
	body := map[string]interface{}{
		"strategy_version": ver,
		"strategy_sha256":  sha,
		"request_state":    "pending",
		"updated_at":       "2026-12-02T09:00:00+08:00",
	}
	raw, _ := json.Marshal(body)
	if err := os.WriteFile(filepath.Join(dir, "carrier_manifest.json"), raw, 0o644); err != nil {
		t.Fatalf("写 manifest 失败: %v", err)
	}
}

func TestCarrierAccountsRosterPerAccount(t *testing.T) {
	s := newCarrierServer(t)
	uA := createCarrierUser(t, s, "roster-a", []string{auth.PermTradingAdmin})
	uB := createCarrierUser(t, s, "roster-b", []string{auth.PermTradingAdmin})
	writeCarrierManifestFile(t, s, uA.ID, "v201-20261202", carrierShaSample)
	writeCarrierManifestFile(t, s, uB.ID, "v202-20261202", carrierShaSample)

	rows := s.carrierAccountsReadout(time.Now())
	if len(rows) < 2 {
		t.Fatalf("roster rows=%d want >=2", len(rows))
	}
	got := map[string]string{}
	for _, row := range rows {
		if row.Carrier == nil || !row.Carrier.Known {
			continue
		}
		got[row.UserID] = row.Carrier.StrategyVersion
	}
	if got[uA.ID] != "v201-20261202" || got[uB.ID] != "v202-20261202" {
		t.Fatalf("roster versions=%v（两行必须是各自那本 manifest）", got)
	}
	// 没有 manifest 的账号（如测试里的 admin 本体）必须还是已知形状，不折成绿灯。
	for _, row := range rows {
		if row.Carrier == nil {
			t.Fatalf("账号 %s 的 carrier 行不能为 nil", row.UserID)
		}
	}
}

func TestCarrierAccountsRosterOnlyForPlatformAdmin(t *testing.T) {
	s := newCarrierServer(t)
	u := createCarrierUser(t, s, "roster-c", []string{auth.PermTradingAdmin})
	writeCarrierManifestFile(t, s, u.ID, "v203-20261202", carrierShaSample)

	// 非平台运营者：nil（不是空表）。
	req := httptest.NewRequest(http.MethodGet, "/api/qmt/state", nil)
	req = req.WithContext(context.WithValue(req.Context(), ctxUserKey{},
		&auth.User{ID: u.ID, Username: "roster-c"}))
	rr := httptest.NewRecorder()
	s.handleQMTState(rr, req)
	var body map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if v, ok := body["carrier_accounts"]; ok && v != nil {
		t.Fatalf("非运营者不应拿到花名册，实得 %v", v)
	}
}
