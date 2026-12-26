package data

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func TestTushareAdjShadowParseAndReadOnly(t *testing.T) {
	dir := t.TempDir()
	shadowDir := filepath.Join(dir, filepath.FromSlash(ShadowAdjDirRel))
	if err := os.MkdirAll(shadowDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	csvPath := filepath.Join(shadowDir, "20261225.csv")
	body := "ts_code,trade_date,adj_factor\n600519.SH,20261225,7.67\n000001.SZ,20261225,120.5\nbad,20261225,0\n"
	if err := os.WriteFile(csvPath, []byte(body), 0o644); err != nil {
		t.Fatalf("write csv: %v", err)
	}
	// 第二天的另一种日期格式与无表头文件
	csv2 := filepath.Join(shadowDir, "2026-12-26.csv")
	if err := os.WriteFile(csv2, []byte("600519.SH,20261226,7.7\n"), 0o644); err != nil {
		t.Fatalf("write csv2: %v", err)
	}
	t.Setenv(TushareTokenEnv, "")

	// 解析函数：表头与无表头均可
	rows, err := ParseShadowAdjCSV(strings.NewReader(body))
	if err != nil {
		t.Fatalf("ParseShadowAdjCSV: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("want 3 parsed rows, got %d: %+v", len(rows), rows)
	}
	noHdr, err := ParseShadowAdjCSV(strings.NewReader("600000.SH,20261225,1.5\n"))
	if err != nil || len(noHdr) != 1 || noHdr[0].AdjFactor != 1.5 || noHdr[0].TradeDate != "20261225" {
		t.Fatalf("headerless parse: %+v err=%v", noHdr, err)
	}

	p := NewTushareAdjShadow(dir)
	if !p.Available("20261225", "20261225") {
		t.Fatal("存在本地归档时 Available 应为 true")
	}
	got, err := p.Load("20261225", "20261225", nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	// 非法因子行（0）被丢弃
	if len(got) != 2 {
		t.Fatalf("want 2 valid rows, got %d: %+v", len(got), got)
	}
	sort.Slice(got, func(i, j int) bool { return got[i].TsCode < got[j].TsCode })
	if got[0].TsCode != "000001.SZ" || got[0].AdjFactor != 120.5 || got[1].TsCode != "600519.SH" {
		t.Fatalf("unexpected rows: %+v", got)
	}
	// scope 过滤
	only, err := p.Load("20261225", "20261226", []string{"600519.sh"})
	if err != nil {
		t.Fatalf("Load scope: %v", err)
	}
	if len(only) != 2 {
		t.Fatalf("want 2 rows for 600519 across 2 dates, got %+v", only)
	}
	for _, r := range only {
		if r.TsCode != "600519.SH" {
			t.Fatalf("scope leak: %+v", r)
		}
	}
	// 超出范围无有效行且无凭据 ⇒ unavailable
	if _, err := p.Load("20261227", "20261228", nil); !errors.Is(err, ErrTushareAdjShadowUnavailable) {
		t.Fatalf("out-of-range without token should be unavailable, got %v", err)
	}

	// 只读性：加载前后目录内容与文件大小/mtime 不变，且没有新文件生成
	before, _ := os.ReadDir(shadowDir)
	st1, _ := os.Stat(csvPath)
	if _, err := p.Load("20261225", "20261226", nil); err != nil {
		t.Fatalf("reload: %v", err)
	}
	after, _ := os.ReadDir(shadowDir)
	st2, _ := os.Stat(csvPath)
	if len(before) != len(after) || st1.Size() != st2.Size() || !st1.ModTime().Equal(st2.ModTime()) {
		t.Fatalf("shadow load must be read-only: dirs %d->%d", len(before), len(after))
	}
	// 静态：影子源不得含任何写生产复权表的 SQL/调用
	src, err := os.ReadFile("tushare_adj_shadow.go")
	if err != nil {
		t.Fatalf("read source: %v", err)
	}
	for _, bad := range []string{`InsertRows("adj_factor"`, `InsertRows("ths_adj_factor"`, "UPDATE ths_adj_factor", "UPDATE adj_factor"} {
		if strings.Contains(string(src), bad) {
			t.Fatalf("shadow source must not contain write token %q", bad)
		}
	}
}

func TestTushareAdjShadowNoCredentialUnavailable(t *testing.T) {
	t.Setenv(TushareTokenEnv, "")
	dir := t.TempDir()
	p := NewTushareAdjShadow(dir)
	if p.Available("20261225", "20261226") {
		t.Fatal("无归档且无凭据时 Available 应为 false")
	}
	rows, err := p.Load("20261225", "20261226", nil)
	if !errors.Is(err, ErrTushareAdjShadowUnavailable) {
		t.Fatalf("want ErrTushareAdjShadowUnavailable, got err=%v rows=%v", err, rows)
	}
	if rows != nil {
		t.Fatalf("unavailable must return nil rows, got %v", rows)
	}
	if p.ProviderName() != TushareAdjShadowProvider {
		t.Fatalf("provider name = %q", p.ProviderName())
	}
	// nil receiver 安全
	var nilP *TushareAdjShadow
	if _, err := nilP.Load("20261225", "20261225", nil); !errors.Is(err, ErrTushareAdjShadowUnavailable) {
		t.Fatalf("nil provider should be unavailable, got %v", err)
	}
}
