package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/store"
)

// TestAdjAuditReportReadOnly 验证看板 CLI 以只读方式输出 AdjQualitySnapshot：
// 不在只读库上建表/写数据，输出 schema=adj-quality/v1，且源库字节不变。
func TestAdjAuditReportReadOnly(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "trading.db")
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if _, err := db.RecordAuditRun(store.AdjAuditReport{
		Scope: []string{"full"}, Verdict: "ok", CheckedRows: 10, CrossCheckedRows: 10,
		MaxDevPP: 0, P50DevPP: 0, P95DevPP: 0,
	}, "full"); err != nil {
		t.Fatalf("RecordAuditRun: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	before, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read before: %v", err)
	}
	// 以只读 CLI 打开并输出 JSON。
	f, err := os.Create(filepath.Join(dir, "snap.json"))
	if err != nil {
		t.Fatalf("create out: %v", err)
	}
	snap, err := runAdjAuditReport(dbPath, []string{"--json", "--as-of", "20261226"}, f)
	if err != nil {
		t.Fatalf("runAdjAuditReport: %v", err)
	}
	_ = f.Close()
	if snap.SchemaVersion != "adj-quality/v1" {
		t.Fatalf("schema=%q", snap.SchemaVersion)
	}
	if snap.AuditFull == nil || snap.AuditFull.Verdict != "ok" {
		t.Fatalf("expected latest full ok audit, got %+v", snap.AuditFull)
	}
	outBytes, _ := os.ReadFile(filepath.Join(dir, "snap.json"))
	var decoded map[string]any
	if err := json.Unmarshal(outBytes, &decoded); err != nil {
		t.Fatalf("output not json: %v", err)
	}
	if decoded["schema_version"] != "adj-quality/v1" {
		t.Fatalf("decoded schema=%v", decoded["schema_version"])
	}
	after, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read after: %v", err)
	}
	if !bytes.Equal(sha256sum(before), sha256sum(after)) {
		t.Fatal("read-only CLI modified database bytes")
	}
	// 数据库仍可被普通打开，且没有多出任何意外表（只读打开的路径不跑迁移）。
	db2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer db2.Close()
	if _, err := db2.LatestAdjAuditByScope(); err != nil {
		t.Fatalf("latest: %v", err)
	}
}

func sha256sum(b []byte) []byte {
	s := sha256.Sum256(b)
	return s[:]
}

// TestAdjAuditReportMissingDB 缺库/缺文件必须报错而不是创建新库。
func TestAdjAuditReportMissingDB(t *testing.T) {
	dir := t.TempDir()
	_, err := runAdjAuditReport(filepath.Join(dir, "missing.db"), []string{"--json"}, os.Stdout)
	if err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("expected missing-db error, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "missing.db")); !os.IsNotExist(statErr) {
		t.Fatalf("read-only CLI must not create DB file, stat err=%v", statErr)
	}
}
