// memory.go §COMBO-SEARCH 2026-12-07：搜索记忆（失败组合留痕）与 FSA 骨架频次规避。
//
// 为什么需要这张表：现场"零产出"的头号成因不是算力不足，而是**搜索无记忆**——每晚从
// 同一个贪心起点重跑，失败组合（护栏不过 / 样本外 IR 低 / 反推 t 为负）既不落库也不参与
// 下一轮，等于把同一批死路再走一遍。这里把失败组合 + 失败原因沉淀下来，下一轮生成前排除。
//
// 三条纪律：
//  1. **只读不写战法状态**：失败留痕独立事务，绝不与 SaveCandidate 同事务（否则回滚会把
//     候选和记忆一起吞掉，而"失败"正是最需要留住的证据）。
//  2. **指纹按集合判等**：组合排序后拼接，顺序无关（A+B 与 B+A 是同一组合）。
//  3. **FSA 默认关**：`fsa_max_freq=0` 时 FSABlocked 恒 false（逐字节回归）；阈值过低会
//     把搜索空间锁死，必须由 owner 灰度后再开。
//
// English: search memory — persist failed combos with reasons so the next nightly run excludes
// them, plus FSA skeleton-frequency avoidance (off by default). Failures are written in their own
// transaction; fingerprints compare factor sets order-insensitively.
package research

import (
	"encoding/json"
	"sort"
	"strings"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/store"
)

// FailureRecord 一条失败组合留痕（组合排序后 + 原因 + 两个读数）。
// 与 store.FailureRecord 字段同形，二者刻意分开：store 不依赖 research，避免包循环。
// English: one failed-combo record; mirrors store.FailureRecord (kept separate to avoid an import cycle).
type FailureRecord struct {
	Combo     []string // 排序后的因子组合
	Reason    string   // guard_reject | oos_ir_low | gen_t_neg | corr_high
	OOSIR     float64  // 样本外 IR（失败时的读数，供审计）
	GenT      float64  // 反推泛化 Welch t
	CreatedAt string   // 留痕时间（缺省 now）
}

// comboFingerprint 组合指纹：排序后以控制符拼接（与 store 侧同一算法）。
// 用控制符而不是逗号，避免因子 ID 里出现分隔符造成"两个组合同指纹"。
// English: sorted-join fingerprint with a control separator (same algorithm as the store side).
func comboFingerprint(combo []string) string {
	s := append([]string(nil), combo...)
	sort.Strings(s)
	return strings.Join(s, "\x1f")
}

// LoadFailures 读近 days 天的失败组合：返回排除集（[][]string）与原因表（指纹→原因）。
// 读失败（表不存在 / 空库）不视为错误——方向是"少排除"（宁可多搜一次，不可因读失败锁死搜索）。
// English: load recent failures; read errors degrade to "no exclusions" so a broken table never
// freezes the search.
func LoadFailures(db *store.DB, days int) (exclude [][]string, reasons map[string]string) {
	reasons = map[string]string{}
	if db == nil {
		return nil, reasons
	}
	rows, err := db.ListFailures(days)
	if err != nil {
		return nil, reasons
	}
	for _, r := range rows {
		// store 侧 Combo 是 JSON 字符串（写边界统一序列化），这里解析回 []string；
		// 坏行跳过而不是中断整轮——一条坏留痕不该让搜索失去全部记忆。
		var combo []string
		if json.Unmarshal([]byte(r.Combo), &combo) != nil || len(combo) == 0 {
			continue
		}
		exclude = append(exclude, combo)
		reasons[comboFingerprint(combo)] = r.Reason
	}
	return exclude, reasons
}

// InsertFailure 落一条失败留痕（独立事务）。空组合直接跳过（不是失败，是没选中）。
// English: persist one failure record in its own transaction; empty combos are skipped.
func InsertFailure(db *store.DB, rec FailureRecord) error {
	if db == nil || len(rec.Combo) == 0 {
		return nil
	}
	combo := append([]string(nil), rec.Combo...)
	sort.Strings(combo)
	raw, _ := json.Marshal(combo)
	createdAt := rec.CreatedAt
	if createdAt == "" {
		createdAt = cntime.Now().Format("2006-01-02 15:04:05")
	}
	return db.InsertFailure(store.FailureRecord{
		Combo:     string(raw),
		Reason:    rec.Reason,
		OOSIR:     rec.OOSIR,
		GenT:      rec.GenT,
		CreatedAt: createdAt,
	})
}

// mergeExcludes 合并两组排除组合并按指纹去重（避免同一组合被排除两次）。
// 顺序稳定：先 opts.ExcludeCombos（历史已驳回），再失败记忆，保持可复现的断点键。
// English: merge exclusion sets, de-duplicated by fingerprint, preserving a stable order.
func mergeExcludes(base, extra [][]string) [][]string {
	out := make([][]string, 0, len(base)+len(extra))
	seen := map[string]bool{}
	for _, group := range [][][]string{base, extra} {
		for _, c := range group {
			if len(c) == 0 {
				continue
			}
			fp := comboFingerprint(c)
			if seen[fp] {
				continue
			}
			seen[fp] = true
			out = append(out, append([]string(nil), c...))
		}
	}
	return out
}

// FSABlocked 骨架频次规避：某（排序后）因子子集在历史候选里出现次数占比 > maxFreq 时禁复用。
// maxFreq <= 0（缺省关）恒 false；total <= 0（空库）恒 false——空库不等于"所有骨架都超限"。
// English: FSA skeleton-frequency gate; disabled when maxFreq<=0 or the candidate pool is empty.
func FSABlocked(skeleton []string, counts map[string]int, total int, maxFreq float64) bool {
	if maxFreq <= 0 || total <= 0 || len(skeleton) == 0 || len(counts) == 0 {
		return false
	}
	n := counts[comboFingerprint(skeleton)]
	if n <= 0 {
		return false
	}
	return float64(n)/float64(total) > maxFreq
}

// failureMemoryDays 搜索记忆的默认回看天数：与典型夜间回测窗（约一个月）对齐，
// 太短会把上月刚证伪的组合重新搜一遍，太长会让搜索空间单调收缩（与本次改造初衷相反）。
// English: default look-back window for search memory (~one month).
const failureMemoryDays = 30

// jaccardOf 两组因子集合的 Jaccard 相似度（交/并，按集合语义去重后计算）。
// 空集与任何集合的相似度为 0——空组合不是"与谁都像"，别让它拦住其它候选。
// English: Jaccard similarity over factor sets; empty sets never match.
func jaccardOf(a, b []string) float64 {
	setA := map[string]bool{}
	for _, x := range a {
		setA[x] = true
	}
	setB := map[string]bool{}
	for _, x := range b {
		setB[x] = true
	}
	if len(setA) == 0 || len(setB) == 0 {
		return 0
	}
	inter := 0
	for x := range setA {
		if setB[x] {
			inter++
		}
	}
	union := len(setA) + len(setB) - inter
	if union <= 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// sameBatchNearDup 本批次内是否已有近似重复（Jaccard ≥ threshold）。threshold ≤ 0 关闭。
// English: near-duplicate inside the current batch (Jaccard ≥ threshold); threshold ≤ 0 disables.
func sameBatchNearDup(combo []string, batch [][]string, threshold float64) bool {
	if threshold <= 0 || len(batch) == 0 {
		return false
	}
	for _, prev := range batch {
		if jaccardOf(combo, prev) >= threshold {
			return true
		}
	}
	return false
}

// DedupVerdict 落库前去重判定（§COMBO-SEARCH 去重门改造）。
//
// 为什么要有 crossBatchExact 这个开关：现有跨全历史 Jaccard 会让搜索空间**单调收缩**
// （新组合只要与任何历史候选项 0.8 相似就被丢），但直接改掉它会改变被丢弃的候选集合，
// 不是纯采样器改动。所以缺省仍走老口径（crossBatchExact=false），由 owner 拍板后再开。
// 开启后：同批次内仍按 Jaccard 去重（防一轮里塞近重复），跨批次只拦**完全相同**组合。
//
// 返回 (是否丢弃, 原因)；原因用于日志与审计（exact_history / near_batch / near_history）。
// English: pre-insert dedup verdict. Default keeps the legacy cross-history Jaccard gate;
// when crossBatchExact is on, only identical historical combos and in-batch near-dups are blocked.
func DedupVerdict(combo []string, batch [][]string, threshold float64, crossBatchExact, historyExact, historyNear bool) (bool, string) {
	if historyExact {
		return true, "exact_history"
	}
	if sameBatchNearDup(combo, batch, threshold) {
		return true, "near_batch"
	}
	// 老口径：跨批次近似重复也拦（缺省行为，逐字节不变）。
	if !crossBatchExact && historyNear {
		return true, "near_history"
	}
	return false, ""
}

// historyWouldDropNear 判断组合在 §S2 legacy 口径下是否会因"跨批次近似重复"被丢弃。
// crossBatchExact=true 或 threshold<=0 或 live/combo 为空时恒 false（与 DedupVerdict 同口径）。
// English: whether §S2 legacy cross-batch near-dup would drop this combo.
func historyWouldDropNear(combo []string, live [][]string, threshold float64, crossBatchExact bool) bool {
	if crossBatchExact || threshold <= 0 || len(live) == 0 || len(combo) == 0 {
		return false
	}
	for _, prev := range live {
		if jaccardOf(combo, prev) >= threshold {
			return true
		}
	}
	return false
}

// protectNewCutoff 计算 `--protect-new N` 的"历史"截止日：N<=0 返回空串（等于关闭保护位）。
// 语义：以 N 个自然日前的日期为界，界后被历史候选使用过的因子不算"新"。返回 YYYYMMDD 形态，
// 与 research_candidates.created_at（"2006-01-02 15:04:05"）比较时由 SQL 侧做前缀比较。
// English: cutoff date for --protect-new (empty = disabled).
func protectNewCutoff(days int) string {
	if days <= 0 {
		return ""
	}
	return cntime.Now().AddDate(0, 0, -days).Format("20060102")
}
