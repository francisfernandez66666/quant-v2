// §W10 板块四象限存储层测试（2026-12-08）：NULL 标记、跨库回填、逐日取数。
//
// 这里的两个缺陷都是"不报错但读数错"的形态：
//
//	① 观测行里 rps20/mom5/mom20/crowd/crowd_pct/breadth 是 REAL 且可为 NULL，结构体上的
//	   float64 零值与"真实读数就是 0"分不开——不靠 Has* 标记就必然把 NULL 画成 0；
//	② 观测行在 live.db、全市场日线在 trading.db，同库回填会让每个观测日都判成"无日历"，
//	   fwd1/3/5 结构性全 NULL。
//
// English: storage-layer tests for the quadrant tab — NULL flags (never fake a 0) and
// cross-database forward backfill (observations in live.db, daily bars in trading.db).
package store

import "testing"

// sqOpenTest 建一个临时库（跑完整迁移）并在测试结束时关闭。
func sqOpenTest(t *testing.T, name string) *DB {
	t.Helper()
	db, err := Open(t.TempDir() + "/" + name)
	if err != nil {
		t.Fatalf("打开临时库 %s 失败: %v", name, err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// sqExec 执行一条写语句，失败即中断。
func sqExec(t *testing.T, db *DB, q string, args ...any) {
	t.Helper()
	if _, err := db.db.Exec(q, args...); err != nil {
		t.Fatalf("执行写语句失败: %v\nSQL: %s", err, q)
	}
}

// TestSectorQuadrantObsNullFlags 验证 NULL 与"真实 0"在读取时能分开。
//
// 造两行：一行缺 mom5/crowd_pct/breadth（NULL），一行把 mom20 写成真实 0——
// 前者必须 Has*=false，后者必须 HasMom20=true 且值为 0（两条都不许混）。
func TestSectorQuadrantObsNullFlags(t *testing.T) {
	db := sqOpenTest(t, "q.db")
	sqExec(t, db, `INSERT INTO sector_quadrant_obs
		(day, sector, rps20, mom5, mom20, crowd, crowd_pct, breadth, state, params_json)
		VALUES ('20261208','半导体',80.5,NULL,0.12,0.3,NULL,NULL,'offense','{}')`)
	sqExec(t, db, `INSERT INTO sector_quadrant_obs
		(day, sector, rps20, mom5, mom20, crowd, crowd_pct, breadth, state, params_json)
		VALUES ('20261208','银行',55.0,0.0,0.0,0.1,42.0,0.0,'latent','{}')`)

	rows, err := db.SectorQuadrantObsRange("20261208", "20261208")
	if err != nil {
		t.Fatalf("读取观测失败: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("期望 2 行，得到 %d", len(rows))
	}
	// ORDER BY day, sector 升序：'半导体' 在 '银行' 之前。
	half := rows[0]
	if half.Sector != "半导体" {
		t.Fatalf("排序异常：首行应是半导体，得到 %q", half.Sector)
	}
	if !half.HasRPS20 || half.RPS20 != 80.5 {
		t.Fatalf("rps20 应是有值 80.5，得到 Has=%v v=%v", half.HasRPS20, half.RPS20)
	}
	if half.HasMom5 {
		t.Fatalf("mom5 是 NULL，HasMom5 必须为 false（不能画成 0）")
	}
	if !half.HasMom20 || half.Mom20 != 0.12 {
		t.Fatalf("mom20 应是有值 0.12，得到 Has=%v v=%v", half.HasMom20, half.Mom20)
	}
	if half.HasCrowdPct {
		t.Fatalf("crowd_pct 是 NULL，HasCrowdPct 必须为 false")
	}
	if half.HasBreadth {
		t.Fatalf("breadth 是 NULL，HasBreadth 必须为 false")
	}

	bank := rows[1]
	if !bank.HasMom20 || bank.Mom20 != 0.0 {
		t.Fatalf("真实 0 的 mom20 必须是 Has=true、值 0，得到 Has=%v v=%v", bank.HasMom20, bank.Mom20)
	}
	if !bank.HasBreadth || bank.Breadth != 0.0 {
		t.Fatalf("真实 0 的 breadth 必须是 Has=true、值 0，得到 Has=%v v=%v", bank.HasBreadth, bank.Breadth)
	}
}

// TestBackfillForwardAcrossDBs 验证"写回 live.db、读日线 trading.db"的跨库回填。
//
// 观测/成分在 obsDB，日线在 barsDB：若回填仍从 obsDB 读 daily（本测试里它没有日线），
// 就会把这一天判成 no_calendar、fwd 全 NULL——这正是生产上的真缺陷形态。
func TestBackfillForwardAcrossDBs(t *testing.T) {
	obsDB := sqOpenTest(t, "obs.db")
	barsDB := sqOpenTest(t, "bars.db")

	// 板块「芯片」三名成员；观测行在 obsDB。
	for _, code := range []string{"000001", "000002", "000003"} {
		sqExec(t, obsDB, `INSERT INTO sector_members (ts_code, sector, level, source, updated_at)
			VALUES (?, '芯片', 'L2', 'em', '2026-01-05')`, code)
	}
	sqExec(t, obsDB, `INSERT INTO sector_quadrant_obs
		(day, sector, rps20, mom5, mom20, crowd, crowd_pct, breadth, state, params_json)
		VALUES ('20260105','芯片',85.0,0.05,0.20,0.4,30.0,0.8,'offense','{}')`)

	// 日线只在 barsDB：6 个交易日，收盘价 10→15（1/3/5 日前瞻分别是 +10%/+30%/+50%）。
	days := []struct {
		day   string
		close float64
	}{
		{"20260105", 10}, {"20260106", 11}, {"20260107", 12},
		{"20260108", 13}, {"20260109", 14}, {"20260112", 15},
	}
	for _, code := range []string{"000001.SZ", "000002.SZ", "000003.SZ"} {
		for _, d := range days {
			sqExec(t, barsDB, `INSERT INTO daily
				(ts_code, trade_date, open, high, low, close, pre_close)
				VALUES (?, ?, ?, ?, ?, ?, ?)`,
				code, d.day, d.close, d.close+0.5, d.close-0.5, d.close, d.close)
		}
	}

	st, err := obsDB.BackfillSectorQuadrantForwardWith(barsDB, "20260112", 60)
	if err != nil {
		t.Fatalf("跨库回填失败: %v", err)
	}
	if st.ScannedDays != 1 || st.FilledDays != 1 || st.Rows != 1 {
		t.Fatalf("回填计数异常: %+v", st)
	}
	if st.NoCalendar != 0 {
		t.Fatalf("日线在 barsDB，不该判成无日历: %+v", st)
	}

	rows, err := obsDB.SectorQuadrantObsRange("20260105", "20260105")
	if err != nil || len(rows) != 1 {
		t.Fatalf("回读观测失败: rows=%d err=%v", len(rows), err)
	}
	o := rows[0]
	if !o.HasFwd1 || !o.HasFwd3 || !o.HasFwd5 {
		t.Fatalf("三档前瞻都应回填成功: fwd1=%v fwd3=%v fwd5=%v",
			o.HasFwd1, o.HasFwd3, o.HasFwd5)
	}
	if !near(o.Fwd1, 0.1) || !near(o.Fwd3, 0.3) || !near(o.Fwd5, 0.5) {
		t.Fatalf("前瞻收益与日线不一致: fwd1=%.4f fwd3=%.4f fwd5=%.4f", o.Fwd1, o.Fwd3, o.Fwd5)
	}
	if !o.HasAmpPct || !near(o.AmpPct, 0.1) {
		t.Fatalf("振幅应回填为 (high-low)/pre_close=0.1，得到 Has=%v v=%.4f", o.HasAmpPct, o.AmpPct)
	}

	// 写回只落 obsDB：barsDB 里不许出现观测行（跨库只借日线，绝不串写）。
	var n int
	if err := barsDB.db.QueryRow(`SELECT COUNT(*) FROM sector_quadrant_obs`).Scan(&n); err != nil {
		t.Fatalf("统计 barsDB 观测行失败: %v", err)
	}
	if n != 0 {
		t.Fatalf("barsDB 不该被写观测行，实际 %d 行", n)
	}
}

// TestSectorQuadrantRecentDays 验证逐日取数：只取真实观测日、按天分组、天数受限。
func TestSectorQuadrantRecentDays(t *testing.T) {
	db := sqOpenTest(t, "recent.db")
	// 三个观测日，每天两个板块；中间留一个"自然日空档"（20260106 不是观测日）证明按 obs 取。
	for _, day := range []string{"20260105", "20260107", "20260108"} {
		for _, sec := range []string{"芯片", "军工"} {
			sqExec(t, db, `INSERT INTO sector_quadrant_obs
				(day, sector, rps20, state, params_json)
				VALUES (?, ?, 50.0, 'latent', '{}')`, day, sec)
		}
	}
	rows, err := db.SectorQuadrantRecentDays(2)
	if err != nil {
		t.Fatalf("逐日取数失败: %v", err)
	}
	// 最近 2 个观测日 = 20260107/20260108，各 2 个板块 = 4 行，升序。
	if len(rows) != 4 {
		t.Fatalf("期望 4 行，得到 %d", len(rows))
	}
	if rows[0].Day != "20260107" || rows[len(rows)-1].Day != "20260108" {
		t.Fatalf("取数日期区间不对: first=%q last=%q", rows[0].Day, rows[len(rows)-1].Day)
	}
}

// TestSectorCodeMapL2AheadOfCSRC §GAP-B-20261209：象限腿的连接键取自 sector_members，
//
//	L2 归属赢过 csrc 回落档，且代码统一归一到 6 位（表里混着带后缀的行）。
//
// 为什么必须在存储层锁：这个口的唯一用途是**与 sector_state 的键同源**。若它按
//
//	`ORDER BY level` 的字典序（`'L2' < 'csrc'` 成立是巧合，换个名字就不成立）或后到先得，
//	csrc 行就可能顶掉 L2 归属，而读面上只会看到"这只票的象限变了"，没有任何报错。
//
// English: the quadrant join key from sector_members — L2 wins over the CSRC fallback and codes
//
//	normalise to 6 digits (the table mixes dotted and bare rows).
func TestSectorCodeMapL2AheadOfCSRC(t *testing.T) {
	db := sqOpenTest(t, "codemap.db")
	// 同一只票既有 L2（东财二级）又有 csrc 回落行：L2 必须赢，与插入顺序无关。
	sqExec(t, db, `INSERT INTO sector_members (ts_code, sector, level, source, updated_at)
		VALUES ('600580.SH', 'C15酒、饮料和精制茶制造业', 'csrc', 'csrc', '2026-12-09')`)
	sqExec(t, db, `INSERT INTO sector_members (ts_code, sector, level, source, updated_at)
		VALUES ('600580.SH', '电网设备', 'L2', 'em', '2026-12-09')`)
	// 只有 csrc 行的票：如实返回 csrc 板块名（不丢弃）。
	sqExec(t, db, `INSERT INTO sector_members (ts_code, sector, level, source, updated_at)
		VALUES ('000995.SZ', 'C15酒、饮料和精制茶制造业', 'csrc', 'csrc', '2026-12-09')`)
	// 空板块名与空代码都必须跳过（否则会凭空造出"归到空板块"的键）。
	sqExec(t, db, `INSERT INTO sector_members (ts_code, sector, level, source, updated_at)
		VALUES ('600001.SH', '   ', 'L2', 'em', '2026-12-09')`)
	sqExec(t, db, `INSERT INTO sector_members (ts_code, sector, level, source, updated_at)
		VALUES ('', '军工', 'L2', 'em', '2026-12-09')`)

	got, err := db.SectorCodeMap()
	if err != nil {
		t.Fatalf("SectorCodeMap 失败: %v", err)
	}
	if got["600580"] != "电网设备" {
		t.Fatalf("L2 归属必须赢过 csrc 回落档，得到 %q", got["600580"])
	}
	if got["000995"] != "C15酒、饮料和精制茶制造业" {
		t.Fatalf("只有 csrc 行的票应如实返回门类名，得到 %q", got["000995"])
	}
	if _, ok := got["600001"]; ok {
		t.Fatalf("空板块名必须跳过，得到 %q", got["600001"])
	}
	if len(got) != 2 {
		t.Fatalf("应只有 2 个有效键（600580/000995），得到 %d: %v", len(got), got)
	}
}

// near 判断浮点近似相等（回填是比值，整数分位无累积误差，1e-9 足够）。
func near(a, b float64) bool {
	d := a - b
	return d < 1e-9 && d > -1e-9
}
