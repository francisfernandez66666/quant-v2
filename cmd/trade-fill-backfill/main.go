package main

// cmd/trade-fill-backfill —— 成交证据补录（§HUANGTAI-P0 2026-12-07）。
//
// 为什么需要它：`trade_results` 有成交、`fills` 没有（漏回报），成本重放就缺股数 ⇒
// `COST_BASIS_UNEXPLAINED` 之后「保留现值」，屏上成本停在一个错数上（000995 的
// 16.480769 就是这么来的）。补录完成后再按 fills 重放成本，屏上成本才会回到真值。
//
// 两个来源（二选一，缺省 trade_results）：
//   -from trade_results：从台账反查「有买入台账行、fills 里没有同 trade_id」的成交；
//   -from csv -csv <path>：读券商导出 CSV（UTF-8/GBK 自动识别，列名按语义别名归并）。
//
// 纪律（对应方案 §3.2）：
//   - -db / -user / -code 三项必填；-user 为空直接拒绝（成交必须有归属）；
//   - 缺省 dry-run：只判重、只算成本，一个字节都不写；必须显式 -apply 才写；
//   - 按券商成交编号（trade_id）与幂等复合键双重去重，重复行只补一次；
//   - 费用列是否同步由 -with-fees 决定（缺省不写，避免把券商的费用口径混进历史账）；
//   - 补录**不碰** real_positions.qty 与 anchor_price，只按重放结果回写 cost/amount，
//     且仅当重放股数 == 账上股数（否则保留现值并报 qty_mismatch）。
//
// 用法（在 gz 上，建议先停 quant 或确认无并发写）：
//
//	/opt/quant/trade-fill-backfill -db /var/lib/quant-trading-v2/live.db \
//	    -user u_xxx -code 000995.SZ
//	/opt/quant/trade-fill-backfill ... -apply
//	/opt/quant/trade-fill-backfill ... -from csv -csv /tmp/Deal-20261207_093544.csv -with-fees -apply
//
// English: one-shot, dry-run-by-default fill backfill (ledger or broker CSV), dedupe by
// broker trade id, then replay cost only when replayed qty equals ledger qty.

import (
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"

	"quant-trading-v2/internal/store"
)

func emit(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "BACKFILL_EMIT_FAILED %v\n", err)
		os.Exit(2)
	}
	fmt.Println(string(b))
}

func die(reason, detail string) {
	emit(map[string]any{"applied": false, "result": "ABORT", "reason": reason, "detail": detail})
	os.Exit(2)
}

// colAliases 券商导出的列名别名（与 scripts/backfill_trade_evidence_20261119.py 同口径，
// 两边必须认同一批表头，否则同一份交割单会得出两套结论）。
var colAliases = map[string][]string{
	"date":     {"成交日期", "日期", "发生日期", "成交时间", "交易日期"},
	"code":     {"证券代码", "股票代码", "代码", "证券编码"},
	"side":     {"买卖标志", "操作", "摘要", "委托方向", "业务名称"},
	"qty":      {"成交数量", "成交股数", "数量", "成交笔数数量"},
	"price":    {"成交均价", "成交价格", "成交价", "价格"},
	"amount":   {"成交金额", "发生金额", "金额", "成交额"},
	"trade_id": {"成交编号", "合同编号", "成交序号", "trade_id"},
	"fee":      {"手续费", "佣金", "净佣金"},
	"stamp":    {"印花税"},
}

// normHeader 表头归一：去 BOM/空白、全角括号转半角（只做字符级，不做模糊匹配）。
func normHeader(s string) string {
	s = strings.TrimSpace(strings.TrimPrefix(s, "\ufeff"))
	return strings.NewReplacer("（", "(", "）", ")").Replace(s)
}

// pickColumns 把表头映射成 {语义: 列序号}；同一语义出现多列时取第一个。
func pickColumns(header []string) map[string]int {
	idx := map[string]int{}
	norm := make([]string, len(header))
	for i, h := range header {
		norm[i] = normHeader(h)
	}
	for key, aliases := range colAliases {
		for i, h := range norm {
			for _, a := range aliases {
				if h == a {
					idx[key] = i
					goto next
				}
			}
		}
	next:
	}
	return idx
}

func cell(row []string, idx map[string]int, key string) string {
	i, ok := idx[key]
	if !ok || i < 0 || i >= len(row) {
		return ""
	}
	return strings.TrimSpace(row[i])
}

func toFloat(s string) float64 {
	s = strings.NewReplacer(",", "", "¥", "", " ", "").Replace(strings.TrimSpace(s))
	switch s {
	case "", "--", "—", "None", "null":
		return 0
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return v
}

func toInt(s string) int {
	s = strings.NewReplacer(",", "", " ", "").Replace(strings.TrimSpace(s))
	v, err := strconv.Atoi(s)
	if err != nil {
		f := toFloat(s)
		return int(f)
	}
	return v
}

// tsCodeOf 把券商导出里的裸 6 位代码归一成 ts_code（与 data.ExchangeSuffix 同向推断）。
// 已带 .SH/.SZ/.BJ 的原样保留（大写）；认不出交易所返回空串（不猜）。
func tsCodeOf(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if i := strings.IndexAny(s, ". "); i > 0 {
		s = s[:i]
	}
	if len(s) != 6 {
		return ""
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return ""
		}
	}
	switch s[0] {
	case '6', '9':
		return s + ".SH"
	case '0', '2', '3':
		return s + ".SZ"
	case '4', '8':
		return s + ".BJ"
	}
	return ""
}

// normalizeTradedAt 把交割单里的日期时间归一成 `yyyy-MM-dd HH:MM:SS`。
// 只有 HH:MM:SS 的时间片段一律判无效——补录不许再写一条没日期的残行。
func normalizeTradedAt(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "/", "-")
	s = strings.ReplaceAll(s, "T", " ")
	if len(s) >= 19 && s[4] == '-' && s[7] == '-' {
		return s[:19]
	}
	if len(s) == 10 && s[4] == '-' && s[7] == '-' {
		return s + " 00:00:00"
	}
	if len(s) == 8 {
		allDigit := true
		for _, r := range s {
			if r < '0' || r > '9' {
				allDigit = false
				break
			}
		}
		if allDigit {
			return s[:4] + "-" + s[4:6] + "-" + s[6:8] + " 00:00:00"
		}
	}
	return ""
}

// readCSV 读券商导出（先按 UTF-8 试，失败再按 GBK 解）。
func readCSV(path string) ([][]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text := string(raw)
	// UTF-8 合法时直接用；含非法字节（GBK 常见）时转码。
	if !utf8Valid(raw) {
		decoded, _, derr := transform.String(simplifiedchinese.GBK.NewDecoder(), text)
		if derr == nil {
			text = decoded
		}
	}
	r := csv.NewReader(strings.NewReader(text))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	rows := make([][]string, 0, 64)
	for {
		rec, rerr := r.Read()
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, rerr
		}
		rows = append(rows, rec)
	}
	return rows, nil
}

// utf8Valid 判断字节串是否已是合法 UTF-8（券商导出在 Windows 上常是 GBK）。
func utf8Valid(b []byte) bool {
	for i := 0; i < len(b); {
		c := b[i]
		if c < 0x80 {
			i++
			continue
		}
		var n int
		switch {
		case c&0xE0 == 0xC0:
			n = 1
		case c&0xF0 == 0xE0:
			n = 2
		case c&0xF8 == 0xF0:
			n = 3
		default:
			return false
		}
		if i+n >= len(b) {
			return false
		}
		for j := 1; j <= n; j++ {
			if b[i+j]&0xC0 != 0x80 {
				return false
			}
		}
		i += n + 1
	}
	return true
}

// rowsFromCSV 把交割单解析成补录行（按代码过滤；方向/日期/价格认不出时保留原样，
// 由 store 侧统一判无效并回报原因，命令层不擅自丢行）。
func rowsFromCSV(path, wantCode string, withFees bool) ([]store.FillBackfillRow, int, error) {
	rows, err := readCSV(path)
	if err != nil {
		return nil, 0, err
	}
	if len(rows) < 2 {
		return nil, 0, fmt.Errorf("csv 只有表头或为空")
	}
	// 表头可能不在第一行（券商导出常有标题行）：取第一行能认出 code+qty+price 的位置。
	headerAt, idx := -1, map[string]int{}
	for i, row := range rows {
		got := pickColumns(row)
		if _, ok := got["code"]; ok {
			if _, ok2 := got["price"]; ok2 {
				headerAt, idx = i, got
				break
			}
		}
	}
	if headerAt < 0 {
		return nil, 0, fmt.Errorf("认不出表头（需要 代码/价格/数量 三列）")
	}
	out := make([]store.FillBackfillRow, 0, len(rows)-headerAt)
	skipped := 0
	for _, row := range rows[headerAt+1:] {
		code := tsCodeOf(cell(row, idx, "code"))
		if code == "" || (wantCode != "" && !strings.EqualFold(code, wantCode)) {
			skipped++
			continue
		}
		f := store.FillBackfillRow{
			Code:     code,
			Side:     cell(row, idx, "side"),
			Price:    toFloat(cell(row, idx, "price")),
			Qty:      toInt(cell(row, idx, "qty")),
			Amount:   toFloat(cell(row, idx, "amount")),
			TradedAt: normalizeTradedAt(cell(row, idx, "date")),
			TradeID:  cell(row, idx, "trade_id"),
		}
		if withFees {
			f.Fee = toFloat(cell(row, idx, "fee"))
			f.StampTax = toFloat(cell(row, idx, "stamp"))
		}
		out = append(out, f)
	}
	return out, skipped, nil
}

func main() {
	dbPath := flag.String("db", "", "live.db 路径（必填）")
	userID := flag.String("user", "", "账号 user_id（必填，拒绝空串）")
	code := flag.String("code", "", "ts_code（必填，拒绝整库补录）")
	from := flag.String("from", "trade_results", "补录来源：trade_results | csv")
	csvPath := flag.String("csv", "", "-from csv 时的券商导出 CSV 路径")
	apply := flag.Bool("apply", false, "显式才写；缺省只读 dry-run")
	withFees := flag.Bool("with-fees", false, "是否同步 CSV 的手续费/印花税列（缺省不写）")
	flag.Parse()

	if *dbPath == "" || *userID == "" || *code == "" {
		die("args_required", "-db / -user / -code 三项必填")
	}
	if !strings.Contains(*code, ".") {
		die("bad_code", "-code 必须是带交易所后缀的 ts_code（例如 000995.SZ）")
	}
	d, err := store.Open(*dbPath)
	if err != nil {
		die("db_open_failed", err.Error())
	}
	defer d.Close()

	var rows []store.FillBackfillRow
	skipped := 0
	switch strings.ToLower(strings.TrimSpace(*from)) {
	case "trade_results", "ledger", "":
		rows, err = d.MissingFillRowsFromTradeResults(*userID, *code)
		if err != nil {
			die("ledger_query_failed", err.Error())
		}
		if !*withFees {
			// 台账里的费用是历史入账值；缺省不重复写（与 CSV 侧同一口径）。
			for i := range rows {
				rows[i].Fee, rows[i].StampTax = 0, 0
			}
		}
	case "csv":
		if *csvPath == "" {
			die("csv_required", "-from csv 必须给 -csv <path>")
		}
		rows, skipped, err = rowsFromCSV(*csvPath, *code, *withFees)
		if err != nil {
			die("csv_read_failed", err.Error())
		}
	default:
		die("bad_from", "-from 只接受 trade_results 或 csv")
	}

	// 逐行登记"这一笔补不补、为什么"，随 JSON 一起输出：
	// 出事时第一现场要能回答"是没找到、还是重复、还是已经补过"，只看总数不够。
	decisions := make([]map[string]any, 0, len(rows))
	inserted, wouldInsert, dup := 0, 0, 0
	for _, row := range rows {
		ok, reason, ierr := d.BackfillFillForUser(*userID, row, *apply)
		if ierr != nil {
			die("insert_failed", ierr.Error())
		}
		if ok {
			if *apply {
				inserted++
			} else {
				wouldInsert++
			}
		} else if reason == "would_insert" {
			wouldInsert++
		} else {
			dup++
		}
		decisions = append(decisions, map[string]any{
			"trade_id": row.TradeID, "traded_at": row.TradedAt, "side": row.Side,
			"price": row.Price, "qty": row.Qty, "inserted": ok, "reason": reason,
		})
	}

	// 成本回写：dry-run 走 Preview（只算不写），-apply 走 Apply。
	var cost store.BackfillCostOutcome
	if *apply {
		cost, err = d.ApplyBackfilledCost(*userID, *code)
	} else {
		cost, err = d.PreviewBackfilledCost(*userID, *code)
	}
	if err != nil {
		die("cost_replay_failed", err.Error())
	}
	emit(map[string]any{
		"result": "OK", "applied": *apply, "from": *from, "user_id": *userID, "code": *code,
		"candidates": len(rows), "skipped_csv_rows": skipped,
		"inserted": inserted, "would_insert": wouldInsert, "duplicates": dup,
		"cost": cost, "decisions": decisions,
	})
}
