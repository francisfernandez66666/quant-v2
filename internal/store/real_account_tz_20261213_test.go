// real_account_tz_20261213_test.go — §TZ-REALACCOUNT-20261213 回归腿。
//
// 锁的形状：把宿主机时区钉成 UTC（GitHub CI / 容器部署的真实形态），再让
// UpsertRealAccount 走**缺省时间戳**分支，断言落库串是北京时间墙钟。
//
// 为什么必须用 UTC 宿主机才测得出来：这条缺陷的读侧（store.CashReportFresh、
// risk.Gate、engine 的资金闸）一律按 cntime.Loc 解析墙钟串，写侧若按宿主机
// Local 打戳，只有宿主机不是北京时区时两者才会差出 8 小时——北京机器上改前
// 改后逐字节相同，本地跑一万遍都是绿的。
//
// English: regression leg for the default report timestamp — force a UTC host
// (CI/container shape) and require the persisted wall clock to be Beijing time.
package store

import (
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/cntime"
)

// TestUpsertRealAccountDefaultsBeijingWallClock 缺省时间戳必须是北京墙钟，不是宿主机墙钟。
func TestUpsertRealAccountDefaultsBeijingWallClock(t *testing.T) {
	// 宿主机钉成 UTC：time.Local 是全局变量，退出时还原，避免污染同包其它用例。
	oldLocal := time.Local
	time.Local = time.UTC
	defer func() { time.Local = oldLocal }()

	db, err := Open(filepath.Join(t.TempDir(), "live.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// 刻意不传 UpdatedAt —— 走的就是"调用方没给时间戳"的那条缺省分支
	//（handlers_fix.go 的人工改余额、各测试夹具都走这里）。
	if err := db.UpsertRealAccount(RealAccount{UserID: "u_tz", AvailableCash: 10000}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	acc, err := db.GetRealAccountOwn("u_tz")
	if err != nil {
		t.Fatalf("read back: %v", err)
	}

	// ① 主判据：按北京墙钟解析出来的时刻必须≈此刻（容差 2 分钟）。
	// 改前在 UTC 宿主机上这里会拿到 -8h（"未来 8 小时"），当场红。
	stamped, perr := time.ParseInLocation("2006-01-02 15:04:05", acc.UpdatedAt, cntime.Loc)
	if perr != nil {
		t.Fatalf("落库时间戳形状不可解析: %q err=%v", acc.UpdatedAt, perr)
	}
	if skew := cntime.Now().Sub(stamped); skew > 2*time.Minute || skew < -2*time.Minute {
		t.Fatalf("缺省时间戳不是北京墙钟: updated_at=%q 与北京此刻相差 %v（UTC 宿主机上按 Local 打戳会差 8h）",
			acc.UpdatedAt, skew)
	}

	// ② 行为判据：这条串喂给真正的资金新鲜度闸必须判"新鲜"。
	//（改前是"未来 8 小时"——CashReportFresh 用 now.Sub(updated) <= 30m，负数也放行，
	//  所以它反而不会红；真正踩红的是 §DYN-SIZE 与档 2 的跨日比较。这里留着是为了
	//  证明写读两侧同源，不是靠"未来时刻运气好"过关。）
	if !CashReportFresh(acc.UpdatedAt, cntime.Now()) {
		t.Fatalf("缺省时间戳未通过资金新鲜度闸: %q", acc.UpdatedAt)
	}

	// ③ 负锁：显式时间戳仍然原样落库，缺省分支不许改写调用方给的值。
	if err := db.UpsertRealAccount(RealAccount{
		UserID: "u_tz", AvailableCash: 20000, UpdatedAt: "2026-01-02 03:04:05",
	}); err != nil {
		t.Fatalf("upsert explicit: %v", err)
	}
	acc2, err := db.GetRealAccountOwn("u_tz")
	if err != nil {
		t.Fatalf("read back explicit: %v", err)
	}
	if acc2.UpdatedAt != "2026-01-02 03:04:05" {
		t.Fatalf("显式时间戳被改写: got %q", acc2.UpdatedAt)
	}
}
