// main_test.go — §514 import_box_kline：manifest/CSV 校验与端到端导入。
package main

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quant-trading-v2/internal/store"
)

// writeGz 把内容写成 gzip 文件并返回 (sha256, 行数)，供导出包 manifest 夹具使用。
func writeGz(t *testing.T, path, content string) (string, int) {
	t.Helper()
	// 先写原文件再 gzip 压缩，随后读回计算 sha256
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	if _, err := gz.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	lines := strings.Count(strings.TrimSpace(content), "\n")
	return hex.EncodeToString(sum[:]), lines
}

// buildExportFixture 在临时目录构造一份自洽的盒端导出包（bars/events + manifest sha）。
func buildExportFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	// 两票两日原始日线 + 一条除权事件
	bars := "ts_code,trade_date,open,high,low,close,vol,amount\n" +
		"000001.SZ,20230418,10,10,10,10,100,1000\n" +
		"000001.SZ,20230419,11,11,11,11,110,1210\n" +
		"000002.SZ,20230418,20,20,20,20,200,4000\n" +
		"000002.SZ,20230419,21,21,21,21,210,4410\n"
	events := "ts_code,ex_date,dividend,bonus_ratio,allot_ratio,allot_price\n000001.SZ,20230419,1.0,0,0,0\n"
	// manifest 记录每个文件的 rows 与 sha256，文件名不得带路径分隔符
	barsPath := filepath.Join(dir, "bars_001.csv.gz")
	evPath := filepath.Join(dir, "events.csv.gz")
	barsSHA, _ := writeGz(t, barsPath, bars)
	evSHA, _ := writeGz(t, evPath, events)
	m := map[string]any{
		"export_id": "exp-cli-1", "box_uid": "box-1", "generated_at": "2027-01-02T12:00:00+08:00",
		"start_day": "20230418", "end_day": "20230419", "codes": 2, "rows": 4,
		"min_date": "20230418", "max_date": "20230419",
		"files": []map[string]any{
			{"name": "bars_001.csv.gz", "rows": 4, "sha256": barsSHA},
			{"name": "events.csv.gz", "rows": 1, "sha256": evSHA},
		},
		"missing_codes": []string{}, "source": "qmt",
	}
	raw, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestBuildImportFromDirValidates §514 导出包 manifest/CSV 校验与篡改拒绝。
func TestBuildImportFromDirValidates(t *testing.T) {
	dir := buildExportFixture(t)
	in, err := buildImportFromDir(dir, "20230418", "20230419")
	if err != nil {
		t.Fatalf("buildImportFromDir: %v", err)
	}
	if len(in.Bars) != 4 || len(in.Events) != 1 || in.ExportID != "exp-cli-1" || in.WarmStart != "20230418" {
		t.Fatalf("解析读数不符: bars=%d events=%d id=%s", len(in.Bars), len(in.Events), in.ExportID)
	}
	if in.Bars[0].Close != 10 || in.Events[0].Dividend != 1.0 {
		t.Fatalf("数值解析不符: %+v %+v", in.Bars[0], in.Events[0])
	}
	// 篡改 bars 内容 → sha 不匹配拒绝。
	// 翻转最后一个字节即可破坏 gzip/sha（校验必须在解析前失败）
	raw, _ := os.ReadFile(filepath.Join(dir, "bars_001.csv.gz"))
	raw[len(raw)-1] ^= 0xff
	if err := os.WriteFile(filepath.Join(dir, "bars_001.csv.gz"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := buildImportFromDir(dir, "20230418", "20230419"); err == nil || !strings.Contains(err.Error(), "sha mismatch") {
		t.Fatalf("篡改文件必须 sha mismatch: %v", err)
	}
	// 日期越界拒绝（bar 日期超出 manifest 窗口，sha/rows 自洽也不放行）。
	// 重写 bars 文件与 manifest 使其 sha/rows 自洽，仅日期越界一项触发拒绝
	dir2 := buildExportFixture(t)
	bars2 := "ts_code,trade_date,open,high,low,close,vol,amount\n" +
		"000001.SZ,20230420,10,10,10,10,100,1000\n"
	sha2, _ := writeGz(t, filepath.Join(dir2, "bars_001.csv.gz"), bars2)
	rawM, _ := os.ReadFile(filepath.Join(dir2, "manifest.json"))
	var m map[string]any
	_ = json.Unmarshal(rawM, &m)
	m["rows"] = 1
	m["codes"] = 1
	m["files"] = []map[string]any{{"name": "bars_001.csv.gz", "rows": 1, "sha256": sha2}}
	rawM, _ = json.Marshal(m)
	_ = os.WriteFile(filepath.Join(dir2, "manifest.json"), rawM, 0o644)
	if _, err := buildImportFromDir(dir2, "20230418", "20230419"); err == nil || !strings.Contains(err.Error(), "above max") {
		t.Fatalf("日期越界必须拒绝: %v", err)
	}
}

// TestImportBoxKlineEndToEnd §514 CLI 解析产物 → store 导入激活。
func TestImportBoxKlineEndToEnd(t *testing.T) {
	dir := buildExportFixture(t)
	in, err := buildImportFromDir(dir, "20230418", "20230419")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// 覆盖闸夹具：两只在市股票 + 两个开市日（daily 留空 → 交叉校验跳过）
	if _, err := db.Exec(`INSERT INTO stocks(ts_code,name,list_date,delist_date) VALUES
		('000001.SZ','A','20150101',''),('000002.SZ','B','20150101','')`); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"20230418", "20230419"} {
		if _, err := db.Exec(`INSERT INTO trade_cal(cal_date,is_open) VALUES(?,1)`, d); err != nil {
			t.Fatal(err)
		}
	}
	res, err := db.ImportQmtKline(in)
	if err != nil || !res.Activated || res.Rows != 4 {
		t.Fatalf("端到端导入失败: %+v err=%v", res, err)
	}
}
