// main_test.go — §515 import_industry_history：CSV/JSONL 解析与导入激活。
package main

import (
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"

	"quant-trading-v2/internal/store"
)

// writeGzFile 写 gzip 文本文件（夹具输入用）。
func writeGzFile(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	if _, err := gz.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	_ = gz.Close()
	_ = f.Close()
}

// TestParseIndustryFile §515 输入解析（gzip CSV / JSONL）。
func TestParseIndustryFile(t *testing.T) {
	dir := t.TempDir()
	// CSV gzip 输入：两票两条映射（effective_to 空=至今）
	csvPath := filepath.Join(dir, "rows.csv.gz")
	writeGzFile(t, csvPath,
		"ts_code,industry,effective_from,effective_to,classification\n"+
			"000001.SZ,银行,20230101,,CSRC1\n"+
			"000002.SZ,房地产,20230101,20231231,CSRC1\n")
	rows, err := parseIndustryFile(csvPath)
	if err != nil || len(rows) != 2 || rows[0].Industry != "银行" || rows[0].EffectiveTo != "" || rows[1].Classification != "CSRC1" {
		t.Fatalf("CSV 解析不符: %+v err=%v", rows, err)
	}
	jlPath := filepath.Join(dir, "rows.jsonl.gz")
	// JSONL gzip 输入：字段名与 CSV 列一致
	writeGzFile(t, jlPath,
		"{\"ts_code\":\"000001.SZ\",\"industry\":\"银行\",\"effective_from\":\"20230101\",\"effective_to\":\"\",\"classification\":\"CSRC1\"}\n")
	rows2, err := parseIndustryFile(jlPath)
	if err != nil || len(rows2) != 1 || rows2[0].TsCode != "000001.SZ" {
		t.Fatalf("JSONL 解析不符: %+v err=%v", rows2, err)
	}
}

// TestImportIndustryCLIEndToEnd §515 解析产物 → store 导入激活。
func TestImportIndustryCLIEndToEnd(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rows.csv")
	content := "ts_code,industry,effective_from,effective_to,classification\n" +
		"000001.SZ,银行,20230101,,CSRC1\n000002.SZ,房地产,20230101,,CSRC1\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	rows, err := parseIndustryFile(path)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// 覆盖闸夹具：两只在市股票 + 两个开市日 + 对应 daily 行
	if _, err := db.Exec(`INSERT INTO stocks(ts_code,name,list_date,delist_date) VALUES
		('000001.SZ','A','20150101',''),('000002.SZ','B','20150101','')`); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"20230801", "20230802"} {
		if _, err := db.Exec(`INSERT INTO trade_cal(cal_date,is_open) VALUES(?,1)`, d); err != nil {
			t.Fatal(err)
		}
	}
	// daily 两票两日覆盖（legacy 源读 daily）
	for _, code := range []string{"000001.SZ", "000002.SZ"} {
		for _, d := range []string{"20230801", "20230802"} {
			if _, err := db.Exec(`INSERT INTO daily(ts_code,trade_date,open,high,low,close,vol,amount) VALUES(?,?,10,10,10,10,100,1000)`, code, d); err != nil {
				t.Fatal(err)
			}
		}
	}
	res, err := db.ImportIndustryHistory(store.IndustryHistoryImportInput{
		Version: "ind-cli-1", Source: "supermind", Classification: "CSRC1",
		WindowStart: "20230801", WindowEnd: "20230802", Rows: rows,
	})
	if err != nil || !res.Activated || res.Rows != 2 {
		t.Fatalf("端到端导入失败: %+v err=%v", res, err)
	}
}
