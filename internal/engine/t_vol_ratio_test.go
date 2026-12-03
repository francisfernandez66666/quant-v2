// t_vol_ratio_test.go — §W-09 / §LOCAL-DAILY-VOL 个股量能门读数的口径与缓存锁。
//
// 2026-12-03 变更：20 日均量不再打东财 K 线，改读本地 daily 表（外呼降为零）。
// 因此这里锁的形状也变了：
//   - "今日未完成 K 线必须剔除"这条从"取数后截断"变成"查询上界不含当日"——
//     本文件用 beforeDay 参数钉住它（注入点收到的日期必须是今日）；
//   - "历史不足 20 根不许冒充"与"成功/失败两个 TTL"两条语义不变；
//   - 新增一条：引擎没接研究库时 ok=false（判据缺失不放行，且不回源东财）。
package engine

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/store"
)

// volSeries 造 n 个交易日的成交量（手），全部同值 vol。
func volSeries(n int, vol float64) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = vol
	}
	return out
}

func volEngine(t *testing.T, now time.Time) *Engine {
	t.Helper()
	e := &Engine{tVolCache: newTVolCache()}
	e.SetClock(func() time.Time { return now })
	return e
}

// H7（新口径）：取数必须带「今日」作为不含上界——这是"今日未完成 K 线不进分母"的唯一实现点。
func TestVolRatioExcludesTodayBar(t *testing.T) {
	now := time.Date(2026, 10, 30, 10, 30, 0, 0, cntime.Loc) // 周五 10:30，已流逝 60 分钟
	day := data.TradingDayDate(now)
	e := volEngine(t, now)
	e.tDailyVolFn = func(code, beforeDay string, n int) ([]float64, string, error) {
		if beforeDay != day {
			t.Fatalf("查询上界必须是今日 %s（否则今日未完成 K 线会进分母），实得 %s", day, beforeDay)
		}
		if n < tVolRatioAvgDays {
			t.Fatalf("请求根数 %d 小于均量窗口 %d", n, tVolRatioAvgDays)
		}
		return volSeries(24, 1000), "20261029", nil
	}
	e.tCumVolFn = func(string) (float64, bool) { return 1000, true }
	v, ok := e.tVolRatioOf("600000.SH")
	if !ok {
		t.Fatal("量比应可算")
	}
	// 10:30 已流逝 60 分钟 ⇒ 折算系数 4；累计量 1000 / 均量 1000 ⇒ 4.0。
	if v < 3.999 || v > 4.001 {
		t.Fatalf("10:30 的折算量比应约 4.0（1000×240/60÷1000），实得 %.6f", v)
	}
}

// H8：同 code 连调 5 次只读一次库；跨交易日（日键变化）必须重新读。
func TestVolRatioCachesPerDay(t *testing.T) {
	now := time.Date(2026, 10, 30, 10, 30, 0, 0, cntime.Loc)
	e := volEngine(t, now)
	calls := 0
	e.tDailyVolFn = func(code, beforeDay string, n int) ([]float64, string, error) {
		calls++
		return volSeries(24, 1000), "20261029", nil
	}
	e.tCumVolFn = func(string) (float64, bool) { return 1000, true }
	for i := 0; i < 5; i++ {
		if _, ok := e.tVolRatioOf("600000.SH"); !ok {
			t.Fatalf("第 %d 次量比应可算", i+1)
		}
	}
	if calls != 1 {
		t.Fatalf("同一交易日内 5 次调用只许读 1 次库，实得 %d", calls)
	}
	// 2026-10-31 是周六，TradingDayDate 会归到周五（同日键）⇒ 用下一个交易日 11-02。
	next := time.Date(2026, 11, 2, 10, 30, 0, 0, cntime.Loc)
	e.SetClock(func() time.Time { return next })
	if _, ok := e.tVolRatioOf("600000.SH"); !ok {
		t.Fatal("跨交易日后量比应可算")
	}
	if calls != 2 {
		t.Fatalf("跨交易日必须重新读库，实得调用 %d 次", calls)
	}
}

// H9：历史只有 10 根 ⇒ 不拿它冒充 20 日均量（ok=false）。
func TestVolRatioShortHistory(t *testing.T) {
	now := time.Date(2026, 10, 30, 10, 30, 0, 0, cntime.Loc)
	e := volEngine(t, now)
	e.tDailyVolFn = func(code, beforeDay string, n int) ([]float64, string, error) {
		return volSeries(10, 1000), "20261029", nil
	}
	e.tCumVolFn = func(string) (float64, bool) { return 1000, true }
	if v, ok := e.tVolRatioOf("600000.SH"); ok {
		t.Fatalf("10 根日线不足以算 20 日均量，应返回 ok=false，实得 %.2f/true", v)
	}
}

// H15：失败负缓存 60 秒——读库失败一次后 60 秒内连调 5 次只读 1 次；第 61 秒重试。
func TestVolRatioNegativeCacheShort(t *testing.T) {
	base := time.Date(2026, 10, 30, 10, 30, 0, 0, cntime.Loc)
	now := base
	e := &Engine{tVolCache: newTVolCache()}
	e.SetClock(func() time.Time { return now })
	calls := 0
	e.tDailyVolFn = func(code, beforeDay string, n int) ([]float64, string, error) {
		calls++
		return nil, "", errors.New("db down")
	}
	e.tCumVolFn = func(string) (float64, bool) { return 1000, true }
	for i := 0; i < 5; i++ {
		if _, ok := e.tVolRatioOf("600000.SH"); ok {
			t.Fatal("读数失败时量比不许可算")
		}
		now = now.Add(10 * time.Second)
	}
	if calls != 1 {
		t.Fatalf("失败负缓存 60 秒内只许读 1 次库，实得 %d", calls)
	}
	now = base.Add(61 * time.Second)
	if _, ok := e.tVolRatioOf("600000.SH"); ok {
		t.Fatal("仍然失败时量比不许可算")
	}
	if calls != 2 {
		t.Fatalf("第 61 秒应重试（失败只缓存 60 秒，不是 30 分钟），实得 %d", calls)
	}
}

// §LOCAL-DAILY-VOL：没有注入点、但接了研究库时，必须真从 daily 表读出来——
// 这条同时证明"生产路径不再经过 K 线网络调用"。
func TestVolRatioReadsLocalDaily(t *testing.T) {
	now := time.Date(2026, 10, 30, 10, 30, 0, 0, cntime.Loc)
	db, err := store.Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatalf("open trading.db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows := make([]map[string]any, 0, 25)
	for i := 0; i < 25; i++ {
		d := now.AddDate(0, 0, -i-1).Format("20060102")
		rows = append(rows, map[string]any{
			"ts_code": "600000.SH", "trade_date": d,
			"open": 10.0, "high": 10.0, "low": 10.0, "close": 10.0, "vol": 1000.0, "amount": 10000.0,
		})
	}
	if _, err := db.InsertRows("daily", store.TableColumns("daily"), rows); err != nil {
		t.Fatalf("insert daily: %v", err)
	}
	e := volEngine(t, now)
	e.d1Store = db
	e.tCumVolFn = func(string) (float64, bool) { return 1000, true }
	if _, ok := e.tVolRatioOf("600000"); !ok {
		t.Fatal("研究库有 25 行日线，量比应可算")
	}
}

// §LOCAL-DAILY-VOL 负锁：两个库都没接时 ok=false，绝不回源东财/新浪。
func TestVolRatioNoStoreFailsClosed(t *testing.T) {
	now := time.Date(2026, 10, 30, 10, 30, 0, 0, cntime.Loc)
	e := volEngine(t, now)
	e.tCumVolFn = func(string) (float64, bool) { return 1000, true }
	if _, ok := e.tVolRatioOf("600000.SH"); ok {
		t.Fatal("研究库未接时必须 fail-closed（ok=false），不得回源外部行情")
	}
}

// §LOCAL-DAILY-VOL stale fail-closed（方案 §4.4 / 门禁 §296④）：
// 20 根齐但最新一根早于上一交易日 >5 个交易日 ⇒ 判据缺失，ok=false。
// beforeDay=20261030（周五）：上一交易日 20261029；gap=6 是边界（放行），gap=7 判 stale。
func TestVolRatioStaleHistory(t *testing.T) {
	now := time.Date(2026, 10, 30, 10, 30, 0, 0, cntime.Loc)
	for _, tc := range []struct {
		name   string
		latest string
		wantOK bool
	}{
		{"boundary_gap6", "20261022", true},
		{"stale_gap7", "20261021", false},
		{"bad_date", "not-a-date", false},
		{"empty_date", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := volEngine(t, now)
			e.tDailyVolFn = func(code, beforeDay string, n int) ([]float64, string, error) {
				return volSeries(24, 1000), tc.latest, nil
			}
			e.tCumVolFn = func(string) (float64, bool) { return 1000, true }
			_, ok := e.tVolRatioOf("600000.SH")
			if ok != tc.wantOK {
				t.Fatalf("latest=%s 应 ok=%v，实得 %v", tc.latest, tc.wantOK, ok)
			}
		})
	}
}

// 生产路径的 stale 也必须生效：测试缝为 nil 时日期来自 d1Store.LatestDailyDateBefore。
func TestVolRatioStaleFromLocalDaily(t *testing.T) {
	now := time.Date(2026, 10, 30, 10, 30, 0, 0, cntime.Loc)
	db, err := store.Open(filepath.Join(t.TempDir(), "trading.db"))
	if err != nil {
		t.Fatalf("open trading.db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	rows := make([]map[string]any, 0, 24)
	for i := 0; i < 24; i++ {
		d := time.Date(2026, 10, 21, 0, 0, 0, 0, cntime.Loc).AddDate(0, 0, -i).Format("20060102")
		rows = append(rows, map[string]any{
			"ts_code": "600000.SH", "trade_date": d,
			"open": 10.0, "high": 10.0, "low": 10.0, "close": 10.0, "vol": 1000.0, "amount": 10000.0,
		})
	}
	if _, err := db.InsertRows("daily", store.TableColumns("daily"), rows); err != nil {
		t.Fatalf("insert daily: %v", err)
	}
	e := volEngine(t, now)
	e.d1Store = db
	e.tCumVolFn = func(string) (float64, bool) { return 1000, true }
	if _, ok := e.tVolRatioOf("600000"); ok {
		t.Fatal("库里最新一根是 20261021（gap=7），本地日线已 stale，量比必须 fail-closed")
	}
}
