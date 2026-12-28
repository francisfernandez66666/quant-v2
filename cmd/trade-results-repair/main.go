package main

// cmd/trade-results-repair —— 交易台账「在持」错账 + 成交归因历史回填工具。
//
// §LEDGER-SELF-BASIS（2026-12-01）既有模式：-db / -user / -code 重建一个 (账号, 代码) 的台账。
// §FILL-ATTRIB-T0（2026-12-28）新增模式：-fix-attrib 按备注短码修复历史 fills 归因四列
// （坏 T 买入 `buy:<码>:做T...`、空 signal_id 的 RD/SL/TP/TT/TPR/TS/XB/TB/XS/TC 卖出），
// 再按受影响 (user_id, code) 重放台账。
//
// 纪律：
//   - 缺省 dry-run，只读连接（SQLite mode=ro&_pragma=query_only(1)），不写任何表；
//   - 只有 -apply（或 -rollback 真正写回）才用 store.Open 打开写库；
//   - -all-users 仅 dry-run 允许，与 -apply 同用直接拒绝退出 2；
//   - apply 先写备份文件（0600）再按批更新 fills（每批独立事务，无外层嵌套事务），
//     再顺序调用 store.RebuildTradeResultsForCode（自带 BEGIN/COMMIT）；
//   - 任一步失败停止后续写、退出 2，输出 applied_partial=true 与可执行回滚命令；
//   - 幂等：已修复行不再匹配候选，重复跑计数为 0。
//
// English: dry-run-by-default ledger rebuild + historical fill attribution repair.

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"quant-trading-v2/internal/book"
	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/store"
)

const (
	attribBatchSize    = 100
	defaultBackupDir   = "/var/backups/quant/attrib-repair"
	attribPriceMissing = store.SignalPriceMissing
)

// multiFlag 可重复的 -user（拒绝空串项）。
type multiFlag []string

// String 以逗号拼接重复 -user 参数，供 flag 帮助与错误输出展示。
func (m *multiFlag) String() string { return strings.Join(*m, ",") }

// Set 追加一个非空 user_id；空串直接拒绝，防止空归属进入扫描条件。
func (m *multiFlag) Set(v string) error {
	if strings.TrimSpace(v) == "" {
		return fmt.Errorf("empty -user refused")
	}
	*m = append(*m, strings.TrimSpace(v))
	return nil
}

func emit(w io.Writer, v any) bool {
	b, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "REPAIR_EMIT_FAILED %v\n", err)
		return false
	}
	fmt.Fprintln(w, string(b))
	return true
}

func die(w io.Writer, reason, detail string) int {
	emit(w, map[string]any{"applied": false, "result": "ABORT", "reason": reason, "detail": detail})
	return 2
}

// pairKey 受影响 (user_id, code)。
type pairKey struct {
	UserID string `json:"user_id"`
	Code   string `json:"code"`
}

// attribFix 单行修复计划（before/after 四列 + 分类）。
type attribFix struct {
	store.FillAttribCandidate
	Class        string `json:"class"`
	AfterSignal  string `json:"after_signal_id"`
	AfterKind    string `json:"after_signal_kind"`
	AfterLabel   string `json:"after_signal_label"`
	AfterSource  string `json:"after_signal_price_source"`
	ChangedCount int    `json:"-"`
}

// attribPlan 扫描候选后的分类结果。
type attribPlan struct {
	Candidates       int
	Fixes            []attribFix
	TBuyCount        int
	SellLegCount     int
	TSellCount       int
	UnattribSell     int
	UnattribBuy      int
	UnattribOther    int
	ToUpdate         int
	Pairs            []pairKey
	TradeResultsRows int64
	LegsRows         int64
}

// planAttrib 只做「识别、不猜」：备注短码认得出才给出新归因，认不出保持 manual 不写。
func planAttrib(cands []store.FillAttribCandidate) attribPlan {
	var p attribPlan
	p.Candidates = len(cands)
	pairSet := map[pairKey]bool{}
	for _, c := range cands {
		sid := strings.TrimSpace(c.SignalID)
		side := strings.TrimSpace(c.Side)
		remark := strings.TrimSpace(c.Remark)
		short := book.RemarkShortCode(remark)

		var afterID, afterKind, afterLabel, afterSource, class string
		switch {
		case strings.HasPrefix(sid, "buy:") && strings.Contains(sid, "做T"):
			// 坏 T 买入：中文腿名被写进 buy: 策略段，改回 t0 高位 seq 键。
			if side != "买入" {
				// 按归因类别累计计数；未归因买入/卖出不得改写，保证回填只动可确定性归因的行。
				p.UnattribBuy++
				continue
			}
			if _, ok := book.TShortDir(short); ok {
				afterID = book.T0FillSignalID(c.Code, side, c.TradedAt, c.OrderID, c.TradeID)
			}
			if afterID == "" {
				p.UnattribBuy++
				continue
			}
			afterKind = store.SignalKindTBuy
			afterLabel = c.SignalLabel
			if strings.TrimSpace(afterLabel) == "" {
				afterLabel = store.SignalLegName(afterKind)
			}
			afterSource = c.SignalPriceSource
			class = "t_buy"
		case sid == "" && side == "卖出":
			// 空 signal_id 卖出：只认 RD/SL/TP/TT/TPR 与 T 短码；其余保持 manual。
			if _, isT := book.TShortDir(short); isT {
				afterID = book.T0FillSignalID(c.Code, side, c.TradedAt, c.OrderID, c.TradeID)
				if afterID == "" {
					p.UnattribSell++
					continue
				}
				afterKind = store.SignalKindOf(afterID)
				afterLabel = c.SignalLabel
				if strings.TrimSpace(afterLabel) == "" {
					afterLabel = store.SignalLegName(afterKind)
				}
				afterSource = c.SignalPriceSource
				if strings.TrimSpace(afterSource) == "" {
					afterSource = attribPriceMissing
				}
				class = "t_sell"
			} else if leg := book.SellLegOfShort(short); leg != "" {
				afterID = book.SellFillSignalID(c.Code, leg, c.TradedAt)
				if afterID == "" {
					// 坏日期/缺代码：不猜，保持 manual。
					p.UnattribSell++
					continue
				}
				afterKind = store.SignalKindOf(afterID)
				afterLabel = c.SignalLabel
				if strings.TrimSpace(afterLabel) == "" {
					afterLabel = store.SignalLegName(afterKind)
				}
				afterSource = c.SignalPriceSource
				if strings.TrimSpace(afterSource) == "" {
					afterSource = attribPriceMissing
				}
				class = "sell_leg"
			} else {
				p.UnattribSell++
				continue
			}
		case sid == "" && side == "买入":
			p.UnattribBuy++
			continue
		default:
			p.UnattribOther++
			continue
		}

		// 归因四元组（signal_id/kind/label/price_source）全相同才视为幂等，防止同一成交被重复改写。
		if afterID == c.SignalID && afterKind == c.SignalKind && afterLabel == c.SignalLabel && afterSource == c.SignalPriceSource {
			continue
		}
		fix := attribFix{
			FillAttribCandidate: c,
			Class:               class,
			AfterSignal:         afterID,
			AfterKind:           afterKind,
			AfterLabel:          afterLabel,
			AfterSource:         afterSource,
		}
		switch class {
		case "t_buy":
			p.TBuyCount++
		case "sell_leg":
			p.SellLegCount++
		case "t_sell":
			p.TSellCount++
		}
		p.Fixes = append(p.Fixes, fix)
		pairSet[pairKey{UserID: c.UserID, Code: c.Code}] = true
	}
	p.ToUpdate = len(p.Fixes)
	for k := range pairSet {
		p.Pairs = append(p.Pairs, k)
	}
	sort.Slice(p.Pairs, func(i, j int) bool {
		if p.Pairs[i].UserID != p.Pairs[j].UserID {
			return p.Pairs[i].UserID < p.Pairs[j].UserID
		}
		return p.Pairs[i].Code < p.Pairs[j].Code
	})
	return p
}

// openReadOnly 以 SQLite mode=ro&_pragma=query_only(1) 打开既有库（dry-run 绝不写）。
func openReadOnly(dbPath string) (*store.DB, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("数据库不存在或不可读: %w", err)
	}
	dsn := "file:" + filepath.ToSlash(dbPath) + "?mode=ro&_pragma=query_only(1)"
	return store.OpenReadOnlyDSN(dsn)
}

// previewRow 输出前 5 条 before/after 缩略。
func previewRow(f attribFix) map[string]any {
	return map[string]any{
		"fill_id": f.FillID, "user_id": f.UserID, "code": f.Code, "side": f.Side,
		"traded_at": f.TradedAt, "remark": f.Remark,
		"before_signal_id": f.SignalID, "before_kind": f.SignalKind, "before_label": f.SignalLabel,
		"after_signal_id": f.AfterSignal, "after_kind": f.AfterKind, "after_label": f.AfterLabel,
	}
}

func emitDryRun(w io.Writer, db *store.DB, plan attribPlan, allUsers bool) int {
	// 预计影响（只读）：受影响 (uid, code) 的台账行/腿行合计。
	for _, pr := range plan.Pairs {
		if tr, lg, err := db.CountTradeResultRows(pr.UserID, pr.Code); err == nil {
			plan.TradeResultsRows += tr
			plan.LegsRows += lg
		}
	}
	previews := map[string][]map[string]any{}
	seenClass := map[string]int{}
	for _, f := range plan.Fixes {
		if seenClass[f.Class] >= 5 {
			continue
		}
		seenClass[f.Class]++
		previews[f.Class] = append(previews[f.Class], previewRow(f))
	}
	codeSet := map[string]bool{}
	for _, f := range plan.Fixes {
		codeSet[f.Code] = true
	}
	sum := map[string]any{
		"result": "OK", "applied": false, "mode": "fix-attrib-dry-run",
		"counts": map[string]any{
			"total_candidates":     plan.Candidates,
			"to_update":            plan.ToUpdate,
			"t_buy":                plan.TBuyCount,
			"sell_leg":             plan.SellLegCount,
			"t_sell":               plan.TSellCount,
			"unattributable_sell":  plan.UnattribSell,
			"unattributable_buy":   plan.UnattribBuy,
			"unattributable_other": plan.UnattribOther,
		},
		"codes": len(codeSet), "pairs": plan.Pairs,
		"trade_results_rows": plan.TradeResultsRows, "legs_rows": plan.LegsRows,
		"preview": previews,
	}
	// 每类前 5 条 before/after diff 同时打印成人读行。
	for _, cls := range []string{"t_buy", "t_sell", "sell_leg"} {
		for _, r := range previews[cls] {
			fmt.Fprintf(w, "diff[%s] fill_id=%v code=%v side=%v traded_at=%v remark=%q signal=%q->%q kind=%q->%q label=%q->%q\n",
				cls, r["fill_id"], r["code"], r["side"], r["traded_at"], r["remark"],
				r["before_signal_id"], r["after_signal_id"], r["before_kind"], r["after_kind"],
				r["before_label"], r["after_label"])
		}
	}
	if allUsers {
		byUser := map[string]map[string]int{}
		for _, f := range plan.Fixes {
			m := byUser[f.UserID]
			if m == nil {
				m = map[string]int{"t_buy": 0, "sell_leg": 0, "t_sell": 0}
				byUser[f.UserID] = m
			}
			m[f.Class]++
		}
		users := make([]string, 0, len(byUser))
		for u := range byUser {
			users = append(users, u)
		}
		sort.Strings(users)
		sum["per_user"] = byUser
		_ = users
	}
	if plan.ToUpdate > 0 {
		fmt.Fprintf(w, "to_update=%d t_buy=%d sell_leg=%d t_sell=%d unattributable_sell=%d codes=%d trade_results=%d legs=%d\n",
			plan.ToUpdate, plan.TBuyCount, plan.SellLegCount, plan.TSellCount, plan.UnattribSell,
			len(codeSet), plan.TradeResultsRows, plan.LegsRows)
	} else {
		fmt.Fprintf(w, "to_update=0 unattributable_sell=%d\n", plan.UnattribSell)
	}
	emit(w, sum)
	return 0
}

// backupFile 备份文件形状（0600）。
type backupFile struct {
	CreatedAt time.Time                `json:"created_at"`
	DB        string                   `json:"db"`
	Rows      []store.FillAttribUpdate `json:"rows"`
	Pairs     []pairKey                `json:"affected_pairs"`
}

func fixesToUpdates(fixes []attribFix) []store.FillAttribUpdate {
	out := make([]store.FillAttribUpdate, 0, len(fixes))
	for _, f := range fixes {
		out = append(out, store.FillAttribUpdate{
			FillID: f.FillID, UserID: f.UserID, Code: f.Code,
			SignalID: f.AfterSignal, SignalKind: f.AfterKind,
			SignalLabel: f.AfterLabel, SignalPriceSource: f.AfterSource,
		})
	}
	return out
}

func backupOriginals(plan attribPlan) []store.FillAttribUpdate {
	out := make([]store.FillAttribUpdate, 0, len(plan.Fixes))
	for _, f := range plan.Fixes {
		out = append(out, store.FillAttribUpdate{
			FillID: f.FillID, UserID: f.UserID, Code: f.Code,
			SignalID: f.SignalID, SignalKind: f.SignalKind,
			SignalLabel: f.SignalLabel, SignalPriceSource: f.SignalPriceSource,
		})
	}
	return out
}

// writeBackup 在 -apply 前把将被改写的账本行快照落盘，供 -rollback 原样恢复，失败时拒绝继续写入。
func writeBackup(path string, dbPath string, plan attribPlan) (string, error) {
	if err := os.MkdirAll(path, 0o755); err != nil {
		return "", err
	}
	name := "attrib-repair-" + cntime.Now().UTC().Format("20060102T150405Z") + ".json"
	full := filepath.Join(path, name)
	bf := backupFile{
		CreatedAt: cntime.Now().UTC(), DB: dbPath,
		Rows: backupOriginals(plan), Pairs: plan.Pairs,
	}
	b, err := json.MarshalIndent(bf, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(full, b, 0o600); err != nil {
		return "", err
	}
	_ = os.Chmod(full, 0o600)
	return full, nil
}

// applyUpdates 按批写回 fills 四列（每批独立事务，无外层嵌套）。
func applyUpdates(db *store.DB, ups []store.FillAttribUpdate) (int, error) {
	total := 0
	for start := 0; start < len(ups); start += attribBatchSize {
		end := start + attribBatchSize
		if end > len(ups) {
			end = len(ups)
		}
		n, err := db.UpdateFillAttribBatch(ups[start:end])
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

// rebuildPairs 按 (uid, code) 顺序重放台账；任一步失败立即返回已完成/待完成清单。
func rebuildPairs(db *store.DB, pairs []pairKey) (done []pairKey, failed *pairKey, err error) {
	for i := range pairs {
		pr := pairs[i]
		if _, rerr := db.RebuildTradeResultsForCode(pr.UserID, pr.Code); rerr != nil {
			p := pr
			return done, &p, rerr
		}
		done = append(done, pr)
	}
	return done, nil, nil
}

func pendingPairs(pairs []pairKey, done int) []pairKey {
	if done >= len(pairs) {
		return []pairKey{}
	}
	return pairs[done:]
}

func rollbackCmd(dbPath, userArg, backup string) string {
	cmd := fmt.Sprintf("/opt/quant/trade-results-repair -db %s", dbPath)
	if userArg != "" {
		cmd += " -user " + userArg
	}
	return cmd + " -rollback " + backup
}

func runFixAttrib(w io.Writer, dbPath string, users []string, allUsers bool, code string, apply bool, backupDir string) int {
	if allUsers && apply {
		return die(w, "args_refused", "-all-users 仅允许 dry-run；-all-users -apply 已拒绝")
	}
	if !allUsers && len(users) == 0 {
		return die(w, "args_required", "-fix-attrib 需要 -user（可重复）或 -all-users")
	}
	if allUsers {
		users = nil
	}
	if !apply {
		db, err := openReadOnly(dbPath)
		if err != nil {
			return die(w, "db_open_ro_failed", err.Error())
		}
		defer db.Close()
		cands, err := db.ListFillAttribCandidates(users, code)
		if err != nil {
			return die(w, "scan_failed", err.Error())
		}
		plan := planAttrib(cands)
		return emitDryRun(w, db, plan, allUsers)
	}
	// apply：先打开写库并重新扫描（不依赖 dry-run 快照）。
	db, err := store.Open(dbPath)
	if err != nil {
		return die(w, "db_open_failed", err.Error())
	}
	defer db.Close()
	cands, err := db.ListFillAttribCandidates(users, code)
	if err != nil {
		return die(w, "scan_failed", err.Error())
	}
	plan := planAttrib(cands)
	codeSet := map[string]bool{}
	for _, f := range plan.Fixes {
		codeSet[f.Code] = true
	}
	fmt.Fprintf(w, "scan: to_update=%d t_buy=%d sell_leg=%d t_sell=%d unattributable_sell=%d codes=%d\n",
		plan.ToUpdate, plan.TBuyCount, plan.SellLegCount, plan.TSellCount, plan.UnattribSell, len(codeSet))
	if plan.ToUpdate == 0 {
		fmt.Fprintln(w, "applied=true updated_fills=0")
		emit(w, map[string]any{
			"result": "OK", "applied": true, "mode": "fix-attrib-apply",
			"updated_fills": 0, "pairs": []pairKey{},
			"unattributable_sell": plan.UnattribSell,
		})
		return 0
	}
	if strings.TrimSpace(backupDir) == "" {
		backupDir = defaultBackupDir
	}
	backupPath, err := writeBackup(backupDir, dbPath, plan)
	if err != nil {
		return die(w, "backup_failed", err.Error())
	}
	fmt.Fprintf(w, "backup=%s rows=%d\n", backupPath, len(plan.Fixes))
	// 先记录重建前计数（读面）；写 fills 后逐批提交。
	beforeCounts := map[pairKey][2]int{}
	for _, pr := range plan.Pairs {
		o, c, err := db.TradeResultCounts(pr.UserID, pr.Code)
		if err == nil {
			beforeCounts[pr] = [2]int{o, c}
		}
	}
	updated, err := applyUpdates(db, fixesToUpdates(plan.Fixes))
	if err != nil {
		userArg := strings.Join(users, ",")
		fmt.Fprintf(w, "applied_partial=true updated_fills=%d/%d failed_stage=fills_update error=%v\n", updated, plan.ToUpdate, err)
		fmt.Fprintf(w, "rollback_cmd=%s\n", rollbackCmd(dbPath, userArg, backupPath))
		emit(w, map[string]any{
			"result": "PARTIAL", "applied": false, "applied_partial": true,
			"mode": "fix-attrib-apply", "stage": "fills_update",
			"updated_fills": updated, "expected_fills": plan.ToUpdate,
			"done_pairs": []pairKey{}, "pending_pairs": plan.Pairs,
			"backup_file": backupPath, "error": err.Error(),
			"rollback_cmd": rollbackCmd(dbPath, userArg, backupPath),
		})
		return 2
	}
	fmt.Fprintf(w, "updated_fills=%d committed_batches=%d\n", updated, (len(plan.Fixes)+attribBatchSize-1)/attribBatchSize)
	donePairs, failedPair, rerr := rebuildPairs(db, plan.Pairs)
	if rerr != nil {
		userArg := strings.Join(users, ",")
		pend := plan.Pairs
		if failedPair != nil {
			for i := range plan.Pairs {
				if plan.Pairs[i] == *failedPair {
					pend = plan.Pairs[i:]
					break
				}
			}
		}
		fmt.Fprintf(w, "applied_partial=true updated_fills=%d failed_pair=%v error=%v\n", updated, *failedPair, rerr)
		fmt.Fprintf(w, "rollback_cmd=%s\n", rollbackCmd(dbPath, userArg, backupPath))
		emit(w, map[string]any{
			"result": "PARTIAL", "applied": false, "applied_partial": true,
			"mode": "fix-attrib-apply", "stage": "trade_results_rebuild",
			"updated_fills": updated, "expected_fills": plan.ToUpdate,
			"done_pairs": donePairs, "pending_pairs": pend,
			"backup_file": backupPath, "error": rerr.Error(),
			"rollback_cmd": rollbackCmd(dbPath, userArg, backupPath),
		})
		return 2
	}
	afterCounts := map[pairKey][2]int{}
	for _, pr := range plan.Pairs {
		o, c, err := db.TradeResultCounts(pr.UserID, pr.Code)
		if err == nil {
			afterCounts[pr] = [2]int{o, c}
		}
	}
	for _, pr := range plan.Pairs {
		b := beforeCounts[pr]
		a := afterCounts[pr]
		fmt.Fprintf(w, "pair %s/%s trade_results before=%d/%d after=%d/%d\n", pr.UserID, pr.Code, b[0], b[1], a[0], a[1])
	}
	fmt.Fprintf(w, "applied=true updated_fills=%d pairs=%d backup=%s\n", updated, len(plan.Pairs), backupPath)
	emit(w, map[string]any{
		"result": "OK", "applied": true, "mode": "fix-attrib-apply",
		"updated_fills": updated, "t_buy": plan.TBuyCount, "sell_leg": plan.SellLegCount, "t_sell": plan.TSellCount,
		"unattributable_sell": plan.UnattribSell,
		"pairs":               plan.Pairs, "backup_file": backupPath,
	})
	return 0
}

func runRollback(w io.Writer, dbPath, backupPath string) int {
	if strings.TrimSpace(backupPath) == "" {
		return die(w, "args_required", "-rollback 需要备份文件路径")
	}
	raw, err := os.ReadFile(backupPath)
	if err != nil {
		return die(w, "backup_read_failed", err.Error())
	}
	var bf backupFile
	if err := json.Unmarshal(raw, &bf); err != nil {
		return die(w, "backup_parse_failed", err.Error())
	}
	pairs := bf.Pairs
	if len(pairs) == 0 && len(bf.Rows) > 0 {
		seen := map[pairKey]bool{}
		for _, r := range bf.Rows {
			k := pairKey{UserID: r.UserID, Code: r.Code}
			if r.UserID != "" && r.Code != "" && !seen[k] {
				seen[k] = true
				pairs = append(pairs, k)
			}
		}
		sort.Slice(pairs, func(i, j int) bool {
			if pairs[i].UserID != pairs[j].UserID {
				return pairs[i].UserID < pairs[j].UserID
			}
			return pairs[i].Code < pairs[j].Code
		})
	}
	db, err := store.Open(dbPath)
	if err != nil {
		return die(w, "db_open_failed", err.Error())
	}
	defer db.Close()
	fmt.Fprintf(w, "rollback: rows=%d pairs=%d backup=%s\n", len(bf.Rows), len(pairs), backupPath)
	restored, err := applyUpdates(db, bf.Rows)
	if err != nil {
		fmt.Fprintf(w, "applied_partial=true restored_fills=%d/%d failed_stage=fills_restore error=%v\n", restored, len(bf.Rows), err)
		emit(w, map[string]any{
			"result": "PARTIAL", "applied": false, "applied_partial": true, "mode": "rollback",
			"stage": "fills_restore", "restored_fills": restored, "expected_fills": len(bf.Rows),
			"done_pairs": []pairKey{}, "pending_pairs": pairs, "error": err.Error(),
		})
		return 2
	}
	donePairs, failedPair, rerr := rebuildPairs(db, pairs)
	if rerr != nil {
		pend := pairs
		if failedPair != nil {
			for i := range pairs {
				if pairs[i] == *failedPair {
					pend = pairs[i:]
					break
				}
			}
		}
		fmt.Fprintf(w, "applied_partial=true restored_fills=%d failed_pair=%v error=%v\n", restored, *failedPair, rerr)
		emit(w, map[string]any{
			"result": "PARTIAL", "applied": false, "applied_partial": true, "mode": "rollback",
			"stage": "trade_results_rebuild", "restored_fills": restored,
			"done_pairs": donePairs, "pending_pairs": pend, "error": rerr.Error(),
		})
		return 2
	}
	fmt.Fprintf(w, "applied=true restored_fills=%d pairs=%d\n", restored, len(pairs))
	emit(w, map[string]any{
		"result": "OK", "applied": true, "mode": "rollback",
		"restored_fills": restored, "pairs": pairs,
	})
	return 0
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("trade-results-repair", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dbPath := fs.String("db", "", "live.db 路径（必填）")
	var users multiFlag
	fs.Var(&users, "user", "账号 user_id（可重复，拒绝空串）")
	code := fs.String("code", "", "ts_code（旧台账重建模式必填；-fix-attrib 下可选过滤）")
	apply := fs.Bool("apply", false, "显式才写；缺省只读 dry-run")
	fixAttrib := fs.Bool("fix-attrib", false, "启用 fills 归因扫描/修复模式")
	allUsers := fs.Bool("all-users", false, "扫描全部用户（仅 dry-run 允许）")
	backupDir := fs.String("backup-dir", defaultBackupDir, "apply 备份目录")
	rollback := fs.String("rollback", "", "按备份 JSON 恢复 fills 四列并重放台账")
	if err := fs.Parse(args); err != nil {
		return die(stdout, "args_parse_failed", err.Error())
	}
	if *dbPath == "" {
		return die(stdout, "args_required", "-db 必填")
	}
	if *rollback != "" {
		return runRollback(stdout, *dbPath, *rollback)
	}
	if *fixAttrib {
		return runFixAttrib(stdout, *dbPath, users, *allUsers, *code, *apply, *backupDir)
	}
	// 旧台账重建模式：保持既有 -db/-user/-code 三必填与输出格式。
	if len(users) != 1 || *code == "" {
		return die(stdout, "args_required", "-db / -user / -code 三项必填（旧重建模式）")
	}
	userID := users[0]
	if !*apply {
		d, err := openReadOnly(*dbPath)
		if err != nil {
			return die(stdout, "db_open_ro_failed", err.Error())
		}
		defer d.Close()
		beforeOpen, beforeClosed, err := d.TradeResultCounts(userID, *code)
		if err != nil {
			return die(stdout, "counts_failed", err.Error())
		}
		fmt.Fprintf(stdout, "before: open=%d closed=%d\n", beforeOpen, beforeClosed)
		fmt.Fprintf(stdout, "after: open=%d closed=%d\n", beforeOpen, beforeClosed)
		emit(stdout, map[string]any{
			"result": "OK", "applied": false, "user_id": userID, "code": *code,
			"before_open": beforeOpen, "before_closed": beforeClosed,
			"after_open": beforeOpen, "after_closed": beforeClosed,
		})
		return 0
	}
	d, err := store.Open(*dbPath)
	if err != nil {
		return die(stdout, "db_open_failed", err.Error())
	}
	defer d.Close()
	beforeOpen, beforeClosed, err := d.TradeResultCounts(userID, *code)
	if err != nil {
		return die(stdout, "counts_failed", err.Error())
	}
	fmt.Fprintf(stdout, "before: open=%d closed=%d\n", beforeOpen, beforeClosed)
	n, err := d.RebuildTradeResultsForCode(userID, *code)
	if err != nil {
		return die(stdout, "rebuild_failed", err.Error())
	}
	afterOpen, afterClosed, err := d.TradeResultCounts(userID, *code)
	if err != nil {
		return die(stdout, "counts_after_failed", err.Error())
	}
	fmt.Fprintf(stdout, "rebuilt_rows=%d\n", n)
	fmt.Fprintf(stdout, "after: open=%d closed=%d\n", afterOpen, afterClosed)
	emit(stdout, map[string]any{
		"result": "OK", "applied": true, "user_id": userID, "code": *code,
		"before_open": beforeOpen, "before_closed": beforeClosed,
		"after_open": afterOpen, "after_closed": afterClosed,
	})
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
