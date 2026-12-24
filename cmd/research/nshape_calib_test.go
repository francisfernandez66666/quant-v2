// nshape_calib_test.go — §NSHAPE-EVENT-QUANT P1 只读研究命令测试：
// 产物字段齐全/applied=false、只读不改库、缺表清晰报错、walk-forward 切分。
package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

// makeCalibFixture 造一个最小研究库：d1_scores / daybars / signal_live / minute_klines / fills_effective。
func makeCalibFixture(t *testing.T, withD1 bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trading.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer db.Close()
	if withD1 {
		if _, err := db.Exec(`CREATE TABLE d1_scores (
			date TEXT NOT NULL, code TEXT NOT NULL, score REAL,
			blocked INTEGER DEFAULT 0, reason TEXT DEFAULT '',
			created_at TEXT DEFAULT '', level TEXT DEFAULT '',
			state TEXT NOT NULL DEFAULT 'scored', PRIMARY KEY(date, code))`); err != nil {
			t.Fatal(err)
		}
		for _, r := range []struct {
			date, code string
			score      float64
			state      string
		}{
			{"2026-12-01", "600000.SH", 72, "scored"},
			{"2026-12-02", "600000.SH", 60, "scored"},
			{"2026-12-03", "600000.SH", 0, "scored"},
			{"2026-12-04", "600000.SH", 0, "pending"},
			{"2026-12-07", "600000.SH", -3, "scored"},
			{"2026-12-01", "600001.SH", 66, "scored"},
			{"2026-12-02", "600001.SH", 64, "scored"},
		} {
			if _, err := db.Exec(`INSERT INTO d1_scores(date,code,score,state) VALUES(?,?,?,?)`,
				r.date, r.code, r.score, r.state); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := db.Exec(`CREATE TABLE daybars (
		ts_code TEXT, trade_date TEXT, open REAL, high REAL, low REAL, close REAL,
		PRIMARY KEY(ts_code, trade_date))`); err != nil {
		t.Fatal(err)
	}
	// 8 个交易日的单调上涨序列，保证前瞻收益为正且随日推进有差异。
	days := []string{"20261201", "20261202", "20261203", "20261204", "20261207", "20261208", "20261209", "20261210"}
	px := 10.0
	for _, d := range days {
		for _, code := range []string{"600000.SH", "600001.SH"} {
			if _, err := db.Exec(`INSERT INTO daybars(ts_code,trade_date,open,high,low,close) VALUES(?,?,?,?,?,?)`,
				code, d, px, px*1.01, px*0.99, px); err != nil {
				t.Fatal(err)
			}
		}
		px += 0.2
	}
	if _, err := db.Exec(`CREATE TABLE signal_live (
		user_id TEXT, day TEXT, key TEXT, at TEXT, PRIMARY KEY(user_id, day, key))`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO signal_live(user_id,day,key,at) VALUES
		('u','20261201','buy:600000.SH:n_shape:20261201','2026-12-01T09:35:00+08:00'),
		('u','20261202','buy:600000.SH:n_shape:20261202','2026-12-02T10:05:00+08:00'),
		('u','20261201','buy:600001.SH:n_shape:20261201','2026-12-01T14:55:00+08:00'),
		('u','20261202','buy:600002.SH:n_shape:20261202','2026-12-02T09:40:00+08:00')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE minute_klines (
		ts_code TEXT, scale INTEGER, ts TEXT, open REAL, high REAL, low REAL,
		close REAL, vol REAL, amount REAL, PRIMARY KEY(ts_code,scale,ts))`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		ts := "2026-12-01 09:" + func() string {
			if i < 10 {
				return "3" + string(rune('0'+i))
			}
			return "45"
		}()
		// 按分钟顺序补齐时间
		hh := 9 + (30+i*5)/60
		mm := (30 + i*5) % 60
		ts = func() string {
			h := "0"
			if hh < 10 {
				h = "0"
			}
			h = h + func() string { return string(rune('0' + hh)) }()
			m := string(rune('0'+mm/10)) + string(rune('0'+mm%10))
			_ = h
			return "2026-12-01 " + string(rune('0'+hh/10)) + string(rune('0'+hh%10)) + ":" + m + ":00"
		}()
		if _, err := db.Exec(`INSERT OR IGNORE INTO minute_klines VALUES('600000.SH',5,?,10,10.1,9.9,10,1000,10000)`, ts); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`CREATE TABLE fills_effective (
		id INTEGER PRIMARY KEY, code TEXT, price REAL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO fills_effective(code,price) VALUES('600000.SH',10.2)`); err != nil {
		t.Fatal(err)
	}
	return path
}

func fileSHA(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func TestNShapeCalibReadOnlyAndSchema(t *testing.T) {
	dbPath := makeCalibFixture(t, true)
	before := fileSHA(t, dbPath)
	infoBefore, _ := os.Stat(dbPath)
	out := t.TempDir()
	artifact, err := runNShapeCalib([]string{
		"--research-db", dbPath,
		"--from", "2026-12-01", "--to", "2026-12-07",
		"--min-samples", "1", "--cost-bps", "15",
		"--out", out,
	})
	if err != nil {
		t.Fatalf("runNShapeCalib: %v", err)
	}
	// 只读：库文件哈希与大小不变。
	if after := fileSHA(t, dbPath); after != before {
		t.Fatalf("研究库被修改：before=%s after=%s", before, after)
	}
	infoAfter, _ := os.Stat(dbPath)
	if infoAfter.Size() != infoBefore.Size() {
		t.Fatalf("研究库大小变化：%d -> %d", infoBefore.Size(), infoAfter.Size())
	}
	if !strings.HasPrefix(filepath.Base(artifact), "n_shape_calib_20261207") {
		t.Fatalf("产物日期应取 --to 交易日，实得 %s", artifact)
	}
	raw, err := os.ReadFile(artifact)
	if err != nil {
		t.Fatal(err)
	}
	var rep map[string]interface{}
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatalf("产物 JSON 非法: %v\n%s", err, string(raw))
	}
	if rep["strategy"] != "n_shape" {
		t.Fatalf("strategy 应为 n_shape: %v", rep["strategy"])
	}
	if applied, ok := rep["applied"].(bool); !ok || applied {
		t.Fatalf("applied 必须恒为 false: %v", rep["applied"])
	}
	for _, key := range []string{"from", "to", "cost_bps", "mfe", "mae", "d1_states",
		"state_thresholds", "rank_quantiles", "walk_forward", "d4_macd_coverage",
		"component_contributions", "time_buckets", "proposed_params", "notes"} {
		if _, ok := rep[key]; !ok {
			t.Fatalf("产物缺字段 %q: %v", key, rep)
		}
	}
	for _, key := range []string{"mfe", "mae"} {
		if v, ok := rep[key].(float64); !ok {
			t.Fatalf("%s 应为数值: %T %v", key, rep[key], rep[key])
		} else {
			_ = v
		}
	}
	states, ok := rep["d1_states"].(map[string]interface{})
	if !ok {
		t.Fatalf("d1_states 非法: %T", rep["d1_states"])
	}
	for _, st := range []string{"positive", "neutral", "negative", "pending", "absent"} {
		obj, ok := states[st].(map[string]interface{})
		if !ok {
			t.Fatalf("d1_states 缺 %s", st)
		}
		for _, f := range []string{"n", "mean_mfe", "mean_mae"} {
			if _, ok := obj[f]; !ok {
				t.Fatalf("d1_states.%s 缺 %s: %v", st, f, obj)
			}
		}
	}
	comps, ok := rep["component_contributions"].(map[string]interface{})
	if !ok {
		t.Fatalf("component_contributions 非法: %T", rep["component_contributions"])
	}
	for _, leg := range []string{"d1", "d2", "d3", "d4"} {
		obj, ok := comps[leg].(map[string]interface{})
		if !ok {
			t.Fatalf("component_contributions 缺 %s", leg)
		}
		for _, f := range []string{"n", "mean", "by_state", "source"} {
			if _, ok := obj[f]; !ok {
				t.Fatalf("component_contributions.%s 缺 %s: %v", leg, f, obj)
			}
		}
	}
	buckets, ok := rep["time_buckets"].(map[string]interface{})
	if !ok || len(buckets) == 0 {
		t.Fatalf("time_buckets 非法/为空: %T %v", rep["time_buckets"], rep["time_buckets"])
	}
	for _, bk := range []string{"unknown", "09:30-10:00", "10:00-10:30", "14:30-15:00"} {
		obj, ok := buckets[bk].(map[string]interface{})
		if !ok {
			t.Fatalf("time_buckets 缺桶 %s: %v", bk, buckets)
		}
		if _, ok := obj["n"]; !ok {
			t.Fatalf("time_buckets.%s 缺 n", bk)
		}
		if _, ok := obj["mean_mfe"]; !ok {
			t.Fatalf("time_buckets.%s 缺 mean_mfe", bk)
		}
	}
	if got := buckets["09:30-10:00"].(map[string]interface{})["n"].(float64); got != 2 {
		t.Fatalf("09:30-10:00 桶应有 2 条事件, 实得 %v", got)
	}
	// 五态计数：positive=3 (72/60/66/64? actually 4 rows >0: 72,60,66,64), neutral=1, negative=1, pending=1, absent=1
	wantN := map[string]float64{"positive": 4, "neutral": 1, "negative": 1, "pending": 1, "absent": 1}
	for st, n := range wantN {
		got := states[st].(map[string]interface{})["n"].(float64)
		if got != n {
			t.Fatalf("d1_states.%s.n=%v 期望 %v", st, got, n)
		}
	}
	thr := rep["state_thresholds"].(map[string]interface{})
	if thr["positive"].(float64) != 60 {
		t.Fatalf("positive 阈值应为 60，实得 %v", thr["positive"])
	}
	wf := rep["walk_forward"].(map[string]interface{})
	for _, seg := range []string{"train", "valid", "test"} {
		if _, ok := wf[seg]; !ok {
			t.Fatalf("walk_forward 缺段 %s: %v", seg, wf)
		}
	}
	d4 := rep["d4_macd_coverage"].(map[string]interface{})
	if d4["n"].(float64) == 0 {
		t.Fatalf("分钟覆盖应统计事件数: %v", d4)
	}
	proposed := rep["proposed_params"].(map[string]interface{})
	if _, ok := proposed["n_shape_threshold_zero"]; !ok {
		t.Fatalf("proposed_params 缺 n_shape_threshold_zero: %v", proposed)
	}
	// 无 -wal/-shm 残留（只读连接不应写辅助文件）
	if _, err := os.Stat(dbPath + "-wal"); err == nil {
		t.Fatalf("只读命令不应生成 -wal 文件")
	}
}

func TestNShapeCalibMissingTables(t *testing.T) {
	// 缺 d1_scores → 清晰报错。
	dbPath := makeCalibFixture(t, false)
	_, err := runNShapeCalib([]string{"--research-db", dbPath, "--out", t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "d1_scores") {
		t.Fatalf("缺 d1_scores 应报清晰错误，实得 %v", err)
	}
	// 缺日K表 → 清晰报错。
	path2 := filepath.Join(t.TempDir(), "nodaily.db")
	db, err := sql.Open("sqlite", path2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE d1_scores (date TEXT, code TEXT, score REAL, state TEXT)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	_, err = runNShapeCalib([]string{"--research-db", path2, "--out", t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "日K") {
		t.Fatalf("缺日K表应报清晰错误，实得 %v", err)
	}
	// 库不存在 → 清晰报错。
	if _, err := runNShapeCalib([]string{"--research-db", filepath.Join(t.TempDir(), "missing.db")}); err == nil {
		t.Fatalf("库不存在应报错")
	}
}

// 旧库 d1_scores 无 state 列：按 score 符号回退推断并在 notes 标注。
func TestNShapeCalibOldD1NoStateColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE d1_scores (date TEXT, code TEXT, score REAL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE daybars (ts_code TEXT, trade_date TEXT, close REAL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO d1_scores(date,code,score) VALUES('2026-12-01','600000.SH',5),('2026-12-01','600001.SH',0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO daybars(ts_code,trade_date,close) VALUES('600000.SH','20261201',10),('600000.SH','20261204',11)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	artifact, err := runNShapeCalib([]string{"--research-db", path, "--out", t.TempDir()})
	if err != nil {
		t.Fatalf("旧库无 state 列应回退按 score 推断: %v", err)
	}
	raw, _ := os.ReadFile(artifact)
	var rep map[string]interface{}
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatal(err)
	}
	notes := rep["notes"].([]interface{})
	found := false
	for _, n := range notes {
		if strings.Contains(n.(string), "state") {
			found = true
		}
	}
	if !found {
		t.Fatalf("旧库应在 notes 标注无 state 列: %v", notes)
	}
}

// d1_scores 若带 d2/d3/d4 分项列：component_contributions 必须按状态/整体读取真实均值。
func TestNShapeCalibComponentColumns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "comp.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE d1_scores (
		date TEXT, code TEXT, score REAL, state TEXT DEFAULT 'scored',
		d2 REAL DEFAULT 0, d3 REAL DEFAULT 0, d4 REAL DEFAULT 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE daybars (ts_code TEXT, trade_date TEXT, close REAL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO d1_scores(date,code,score,state,d2,d3,d4) VALUES
		('2026-12-01','600000.SH',30,'scored',12,8,5),
		('2026-12-01','600001.SH',20,'scored',6,4,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO daybars(ts_code,trade_date,close) VALUES
		('600000.SH','20261201',10),('600000.SH','20261202',11),
		('600000.SH','20261207',12),('600000.SH','20261208',13),
		('600001.SH','20261201',10),('600001.SH','20261202',10.5),
		('600001.SH','20261207',11),('600001.SH','20261208',11.5)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	artifact, err := runNShapeCalib([]string{
		"--research-db", path, "--horizon", "1", "--min-samples", "1", "--out", t.TempDir(),
	})
	if err != nil {
		t.Fatalf("runNShapeCalib: %v", err)
	}
	raw, _ := os.ReadFile(artifact)
	var rep struct {
		ComponentContributions map[string]struct {
			N       int                `json:"n"`
			Mean    float64            `json:"mean"`
			ByState map[string]float64 `json:"by_state"`
			Source  string             `json:"source"`
		} `json:"component_contributions"`
		Notes []string `json:"notes"`
	}
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatal(err)
	}
	d2 := rep.ComponentContributions["d2"]
	if d2.N != 2 || d2.Mean != 9 || d2.ByState["positive"] != 9 {
		t.Fatalf("d2 分项贡献读取不对: %+v", d2)
	}
	if got := rep.ComponentContributions["d3"].Mean; got != 6 {
		t.Fatalf("d3 分项均值应为 6, got %v", got)
	}
	if got := rep.ComponentContributions["d4"].Mean; got != 3 {
		t.Fatalf("d4 分项均值应为 3, got %v", got)
	}
}
