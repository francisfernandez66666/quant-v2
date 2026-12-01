package main

// cmd/trade-results-repair —— 交易台账「在持」错账的一次性修复工具（§LEDGER-SELF-BASIS 2026-12-01）。
//
// 历史成因：report_uplink 固定先发 positions、后发 fills。清仓快照先到时
// real_positions 的行已删，随后那笔卖出在 ApplyRealFill 里没有成本基准，台账行就
// 永远停在 status=open / matched_qty=0，前端显示「在持」。代码侧已改为从台账
// open/partial 行自足回推成本；本命令只负责修历史数据。
//
// 纪律（对应方案 §4.3）：
//   - -db / -user / -code 三项必填，-user 为空直接拒绝（scopedWrite）；
//   - 缺省 dry-run，只读打印 before/after；必须显式 -apply 才写；
//   - 转调 store.RebuildTradeResultsForCode（DELETE + 从 fills_effective 重放），天然幂等；
//   - 不新增 HTTP 路由，因此不碰 §115 / §144 / 契约台账的任何派生计数。
//
// 用法（在 gz 上，建议先停 quant 或确认无并发写）：
//   /opt/quant/trade-results-repair -db /var/lib/quant-trading-v2/live.db \
//       -user u_xxx -code 000088.SZ
//   /opt/quant/trade-results-repair ... -apply
//
// English: one-shot, dry-run-by-default ledger rebuild for one (user, code).

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"quant-trading-v2/internal/store"
)

func emit(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "REPAIR_EMIT_FAILED %v\n", err)
		os.Exit(2)
	}
	fmt.Println(string(b))
}

func die(reason, detail string) {
	emit(map[string]any{"applied": false, "result": "ABORT", "reason": reason, "detail": detail})
	os.Exit(2)
}

func main() {
	dbPath := flag.String("db", "", "live.db 路径（必填）")
	userID := flag.String("user", "", "账号 user_id（必填，拒绝空串）")
	code := flag.String("code", "", "ts_code（必填，拒绝整库重放）")
	apply := flag.Bool("apply", false, "显式才写；缺省只读 dry-run")
	flag.Parse()

	if *dbPath == "" || *userID == "" || *code == "" {
		die("args_required", "-db / -user / -code 三项必填")
	}
	d, err := store.Open(*dbPath)
	if err != nil {
		die("db_open_failed", err.Error())
	}
	defer d.Close()

	beforeOpen, beforeClosed, err := d.TradeResultCounts(*userID, *code)
	if err != nil {
		die("counts_failed", err.Error())
	}
	fmt.Printf("before: open=%d closed=%d\n", beforeOpen, beforeClosed)

	// 修复后计数：默认 dry-run 时直接复用修复前读数；只有 -apply 才重建台账并重读，
	// 这样终端输出永远能同时给出 before/after 两行，操作人不用再猜"到底改没改"。
	afterOpen, afterClosed := beforeOpen, beforeClosed
	if *apply {
		n, err := d.RebuildTradeResultsForCode(*userID, *code)
		if err != nil {
			die("rebuild_failed", err.Error())
		}
		afterOpen, afterClosed, err = d.TradeResultCounts(*userID, *code)
		if err != nil {
			die("counts_after_failed", err.Error())
		}
		fmt.Printf("rebuilt_rows=%d\n", n)
	}
	fmt.Printf("after: open=%d closed=%d\n", afterOpen, afterClosed)
	emit(map[string]any{
		"result": "OK", "applied": *apply, "user_id": *userID, "code": *code,
		"before_open": beforeOpen, "before_closed": beforeClosed,
		"after_open": afterOpen, "after_closed": afterClosed,
	})
}
