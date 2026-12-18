// 窗口分块计算（内存优化）：把 discover_factors 的"全量面板常驻（~2.8GB）"改为
// 按交易日窗口分块，每窗口只装配该区间股票面板、算完即释放，从而把峰值内存压到
// 单窗口（约 340MB，900M 内）而保持全局口径（每窗口内是完整截面）。
//
// 适用场景：服务器 1.6G 内存小 VPS 跑全市场（5545 只 × 近3年 × 全因子含财务）自动研究时
// 避免 OOM/拖垮系统；代价是每次评估动作需重扫所有窗口（CPU 高、跑得慢，但可接受）。
//
// 核心复用：窗口内仍用现有的 CompositeICRange / ICByDate / SpearmanIC / forwardReturn，
// 只是把"一次性全量 panels"替换为"逐窗口装配 panels → 累积该窗口的 ICRow → 释放"。
//
// English: window-chunked computation (memory optimization) — turns discover_factors' "all panels
// resident in memory (~2.8GB)" into per-trading-day-window chunks: each window only assembles that
// interval's stock panels, computes, then releases, dropping peak memory to a single window
// (~340MB, within 900M) while keeping the global cross-section (each window holds the full stock
// cross-section). Aimed at the 1.6G VPS running full-universe auto research without OOM/starving the
// system; the cost is that each evaluation re-scans every window (slower, but acceptable).
package research

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"sort"
	"strconv"
	"strings"

	"quant-trading-v2/internal/factor"
	"quant-trading-v2/internal/store"
)

// winCkpt 窗口级断点助手（二期）：命中即跳过该窗装配，算完即落库。
// nil 接收者安全（所有方法判空直通），便于调用方无断点场景复用同一代码路径。
// English: per-window checkpoint helper — a hit skips that window's assembly; completion persists it.
// nil-receiver safe so callers without checkpoints share the same code path.
type winCkpt struct {
	db        *store.DB
	resumeKey string
	stage     string
}

// load 尝试命中窗口断点并反序列化到 dst：nil 接收者 / 未命中 / JSON 损坏一律返回 false
// （调用方走正常装配路径，断点只是加速而非正确性依赖）。
func (c *winCkpt) load(w [2]string, dst any) bool {
	if c == nil || c.db == nil {
		return false
	}
	js, ok, err := c.db.GetWindowCkpt(c.resumeKey, c.stage, w[0], w[1])
	if err != nil || !ok {
		return false
	}
	return json.Unmarshal([]byte(js), dst) == nil
}

// save 把当前窗口的产物落库（序列化失败静默跳过，不阻断发现主流程）。
// §M-8/N-6（2026-09-22 PM 批）：双吞改为留痕——断点是加速件不是正确性件，失败可继续，
// 但"整晚断点全没存上"必须看得见（否则续跑收益凭空消失且无人知晓）。
// English: §M-8/N-6 — checkpoints stay best-effort, but both swallow sites now leave a log trace.
func (c *winCkpt) save(w [2]string, v any) {
	if c == nil || c.db == nil {
		return
	}
	js, err := json.Marshal(v)
	if err != nil {
		log.Printf("[research] 断点序列化失败（跳过缓存 %s %s-%s）: %v", c.stage, w[0], w[1], err)
		return
	}
	if err := c.db.PutWindowCkpt(c.resumeKey, c.stage, w[0], w[1], string(js)); err != nil {
		log.Printf("[research] 断点落库失败（下次将重算该窗 %s %s-%s）: %v", c.stage, w[0], w[1], err)
	}
}

// noteWindowFail §M-8/N-6 窗口装配失败留痕：逐窗 BuildPanels 失败旧实现静默 continue，
// IC/触发率/反推结论照常基于"缺窗"样本产出，与全窗成功同形。现统一在阶段收尾打
// 降级行（失败数/总数+首例），不中断——研究侧缺窗产出仍是有效子集，但必须可辨识。
// English: §M-8/N-6 — window assembly failures used to vanish under bare `continue`; each stage now
// emits one degraded line (failed/total + first error) so a missing-window result is identifiable.
func noteWindowFail(stage string, total, failed int, firstErr error) {
	if failed == 0 {
		return
	}
	log.Printf("[research] %s 阶段窗口装配降级：%d/%d 窗失败（首例：%v）——结论仅覆盖剩余窗口", stage, failed, total, firstErr)
}

// weightsVecTag 权重向量的稳定短标识（**含取值**）。与 weightsTag（只含因子集合，用于
// 分段IR/gen 的固定权重缓存）刻意分开：坐标上升每次试验都是不同取值，trial 级断点
// 必须按完整向量（因子名+权重）区分，否则权重微调会互相串缓存。
// English: stable short tag over the full weight vector (values included) — deliberately
// distinct from weightsTag (factor-set only); ascent trials differ by value, so the cache
// key must cover values or weight tweaks would collide.
func weightsVecTag(w map[string]float64) string {
	keys := make([]string, 0, len(w))
	for k := range w {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%.6f;", k, w[k])
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])[:12]
}

// optCacheRow §QRESUME trial 级断点 payload：只缓存 IC 统计。Trials 计数与最终权重
// 属于上升轨迹的调用方状态（权重向量已在 key 里），不进缓存。
// 数值一律以字符串存（strconv 'g' 格式）：JSON 原生不支持 NaN/Inf，而退化窗口
// （样本不足/零方差）的 IC 统计恰恰可能是 NaN——直接 marshal 会整条缓存写不进去，
// 次夜又得重算（合成数据实测复现：常量 IC → 零方差 → IR=NaN）。
// English: trial checkpoint payload — IC stats only; the trial counter and final weights
// belong to the ascent loop and are recomputed (the weight vector is the key). Values are
// stored as strings because JSON cannot represent NaN/Inf, and degenerate windows (too few
// samples / zero variance) legitimately produce NaN — marshalling would drop the whole row.
type optCacheRow struct {
	ICMean string `json:"ic_mean"`
	ICStd  string `json:"ic_std"`
	IR     string `json:"ir"`
	NDays  int    `json:"n_days"`
}

// newOptCacheRow 从评估结果构造缓存行（数值→字符串，NaN/Inf 无损）。
// English: builds a cache row from an evaluation result (value to string, NaN/Inf lossless).
func newOptCacheRow(r OptResult) optCacheRow {
	return optCacheRow{
		ICMean: strconv.FormatFloat(r.ICMean, 'g', -1, 64),
		ICStd:  strconv.FormatFloat(r.ICStd, 'g', -1, 64),
		IR:     strconv.FormatFloat(r.IR, 'g', -1, 64),
		NDays:  r.NDays,
	}
}

// toOpt 还原为 OptResult（字符串→数值；解析失败按 NaN 处理，与计算侧口径一致）。
// English: restores an OptResult (string to value; a parse failure counts as NaN, matching compute).
func (r optCacheRow) toOpt() OptResult {
	f := func(s string) float64 {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return math.NaN()
		}
		return v
	}
	return OptResult{ICMean: f(r.ICMean), ICStd: f(r.ICStd), IR: f(r.IR), NDays: r.NDays}
}

// loadKeyed/saveKeyed 按 (stage, key) 存取**与窗口无关**的断点产物（§QRESUME 权重优化
// 的 trial 级缓存用）。复用同一张表：win_start=key、win_end=""，主键四元组不冲突。
// 语义与 load/save 完全一致：nil 接收者直通、未命中/JSON 损坏返回 false、序列化或落库
// 失败静默跳过（断点是加速件不是正确性件，失败可继续）。
// English: load/save a window-independent artifact under (stage, key) via the same table
// (win_start=key, win_end=""); identical semantics to load/save.
func (c *winCkpt) loadKeyed(key string, dst any) bool {
	if c == nil || c.db == nil {
		return false
	}
	js, ok, err := c.db.GetWindowCkpt(c.resumeKey, c.stage, key, "")
	if err != nil || !ok {
		return false
	}
	return json.Unmarshal([]byte(js), dst) == nil
}

func (c *winCkpt) saveKeyed(key string, v any) {
	if c == nil || c.db == nil {
		return
	}
	js, err := json.Marshal(v)
	if err != nil {
		log.Printf("[research] 断点序列化失败（跳过缓存 %s %s）: %v", c.stage, key, err)
		return
	}
	if err := c.db.PutWindowCkpt(c.resumeKey, c.stage, key, "", string(js)); err != nil {
		log.Printf("[research] 断点落库失败（下次将重算 %s %s）: %v", c.stage, key, err)
	}
}

// stageProgress 阶段进度：把窗口完成数映射到全局百分比带并打印"发现进度 xx%"
// （worker 按 (?:任务|回测|发现)进度 解析回写队列；同时喂看门狗）。
// English: maps finished windows into a global percentage band and prints "发现进度 xx%" for the worker.
type stageProgress struct {
	lo, hi int // 全局百分比带
	total  int // 窗口总数
	done   int
}

// newStageProgress 构造阶段进度器：total<=0 返回 nil（tick 对 nil 直通，无进度场景零开销）。
func newStageProgress(lo, hi, total int) *stageProgress {
	if total <= 0 {
		return nil
	}
	return &stageProgress{lo: lo, hi: hi, total: total}
}

// tick 每完成一个窗口调用一次：映射到 [lo,hi] 百分比带打印"发现进度 xx%"，
// worker 正则解析后回写队列并喂看门狗。
func (p *stageProgress) tick() {
	if p == nil {
		return
	}
	p.done++
	if p.done > p.total {
		p.done = p.total
	}
	pct := p.lo + (p.hi-p.lo)*p.done/p.total
	log.Printf("发现进度 %d%%", pct)
}

// AdjBaselineVersion 日K复权取数口径版本号：**改动 store.HfqBars/RawBars 的取数语义时必须 bump**。
//
// 为什么必须进断点键（§ADJ-BASIS，2026-09-23）：research_ckpts 的 resume_key 原本只含
// 区间/前瞻/窗口宽/因子池/股票池，唯独不含"数值口径"。于是 §ADJ(P0-A 复权因子前向填充) 这种
// **入口不变、数值全变**的修复根本不会让旧断点失效——夜间链当晚照旧逐窗命中改前装配好的面板并
// 跳过重算，新基线形同没上（本机 A/B 实测代价：5 分位首末层 5 日收益差 HighLow20 3.877%→-0.179%、
// Volatility20 3.729%→-0.126%、Brk60 3.030%→0.030%，即"高波动/突破类因子有 3~4pp 分层能力"这一
// 整条历史结论是除权日假跳空造出来的；详见 docs/HFQ_BASELINE_RECOMPUTE_20260923.md）。
// 断点表自己的注释就写着"一般不调用删除，靠 key 轮换失效"——所以修法是把口径折进 key，
// 而不是去生产库删行。
// English: checkpoint keys carried no price-basis version, so a fix that changes values without changing
// any input parameter would silently resume on stale pre-fix panels. Fold the basis into the key instead
// of deleting rows. Bump this constant whenever the hfq/raw bar semantics change.
const AdjBaselineVersion = "hfq-forward-fill-1"

// AdjBasisMarker 口径位在各断点 resume_key 中的实际字面量（"|adj=" + 版本号）。
// 导出给库外的清理/审计工具用（如 research CLI 的 prune-stale-checkpoints 判"这行是不是
// 旧口径"）：口径串的拼装只此一处，工具侧不得自己复制字面量。
// English: the literal basis tag as it appears inside generated resume keys; exported so offline
// tooling (prune-stale-checkpoints) can classify legacy rows without duplicating the string.
const AdjBasisMarker = "|adj=" + AdjBaselineVersion

// adjBasisTag 拼进各断点键的口径位（前缀 "|" 由各 key 模板自行决定位置）。
var adjBasisTag = AdjBasisMarker

// discoveryResumeKey 断点键：任何影响结果的参数（区间/前瞻/最小样本/窗口宽/因子池/股票池/**复权口径**
// /数据期对齐/滚动验证/采样器口径）变更都会生成新 key，旧缓存自动失效。
// English: checkpoint key — any result-affecting change rolls a fresh key.
//
// alignTag/wfTag/samplerTag 是一/二/四三批新增的口径位（§DATA-WINDOW-ALIGN / §WALK-FORWARD /
// §COMBO-SEARCH）：它们改变研究结果，若不进键第一晚仍会命中旧断点（"修了等于没修，日志看不出来"，
// 与 panelAssemblyTag 同一教训）。位置刻意放在 panelAssemblyTag 之前、adjBasisTag 仍留末尾——
// `TestCkptRotationOnBasisBump` 靠 TrimSuffix(adjBasisTag) 构造旧键，顺序错了那条锁会变哑。
func discoveryResumeKey(start, end string, horizon, minStocks, winDays int, fids []string, codes []string, excl [][]string, alignTag, wfTag, samplerTag string) string {
	sorted := append([]string{}, fids...)
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte(fmt.Sprintf("%v", codes)))
	// §F4 排除组合纳入 key：已驳回组合变化必须使断点缓存失效，否则复用的贪心结果绕过去重。
	// English: §F4 — fold excluded combos into the key so a change in rejected combos invalidates the
	// cached greedy windows (otherwise the resume path would bypass de-duplication).
	ex := make([]string, 0, len(excl))
	for _, c := range excl {
		s := append([]string{}, c...)
		sort.Strings(s)
		ex = append(ex, strings.Join(s, "+"))
	}
	sort.Strings(ex)
	// §PANEL-ASSEMBLY（2026-11-28）：市场级面板装配口径位必须进键——否则"七枚新因子列当时全 NaN"
	// 那份断点会被修好之后的发现复用，新因子仍然进不了候选池（修了等于没修）。
	// 位置刻意放在 adjBasisTag 之前：`TestCkptRotationOnBasisBump` 靠 TrimSuffix(adjBasisTag)
	// 构造旧键，口径位排在它后面会让那条锁当场变哑。
	return fmt.Sprintf("df|%s|%s|h%d|ms%d|w%d|%s|%s|x%s|al%s|wf%s|sm%s|%s|%s",
		start, end, horizon, minStocks, winDays,
		strings.Join(sorted, ","), hex.EncodeToString(sum[:])[:10], strings.Join(ex, ","),
		alignTag, wfTag, samplerTag, panelAssemblyTag, adjBasisTag)
}

// resumeTagsOf 把三批新口径（数据期对齐 / 滚动验证 / 采样器）归一成断点键标签：
// 空串按各自默认（strict / legacy-split / grid），保证"未配置"与"显式默认"逐字节同键。
// English: normalise the three new result-affecting policies into resume-key tags; empty falls back
// to each default so an unset option and an explicit default produce the identical key.
func resumeTagsOf(opts DiscoverOpts) (alignTag, wfTag, samplerTag string) {
	align := opts.AvailabilityPolicy
	if align == "" {
		align = "strict"
	}
	wf := opts.WFPolicy
	if wf == "" {
		wf = "legacy-split"
	}
	wfTag = fmt.Sprintf("%s/%d/%d/%d/%d/%d", wf, opts.TrainDays, opts.TestDays, opts.StepDays, opts.PurgeDays, opts.EmbargoDays)
	kind := opts.Sampler
	if kind == "" {
		kind = "grid"
	}
	samplerTag = fmt.Sprintf("%s/%d", kind, opts.SamplerSeed)
	return align, wfTag, samplerTag
}

// windowDays 每个窗口包含的交易日数。越小峰值内存越低、但装配次数越多（越慢）。
// 90→60：2026-08-20 起调小以进一步压低研究峰值内存（~716MB→~450MB），
// 配合 quant 盘后释放 + MemoryMax 1500M，让 1.6G 小 VPS 的夜间作业不再叠加 OOM。
// English: trading days per window. Smaller → lower peak memory, more assembles (slower).
// 90→60 (since 2026-08-20): shrinks the research peak (~716MB→~450MB) so the nightly job no longer
// stacks with quant on the 1.6G box (alongside quant's after-hours release and MemoryMax 1500M).
const windowDays = 60

// windowDefs 把因子 ID 列表解析为装配用的 Def 列表（缺省全部已注册）。
// English: resolves factor IDs into Defs for assembly (defaults to all registered factors).
func windowDefs(ids []string) []factor.Def {
	if len(ids) == 0 {
		return factor.All()
	}
	var defs []factor.Def
	for _, id := range ids {
		if d, ok := factor.Get(id); ok {
			defs = append(defs, d)
		}
	}
	return defs
}

// blindStatParts 把"无 IC 行"因子的诊断压成一行读数（成因分家，不做判定）。
//
// 三档含义（读的人据此决定下一步动作）：
//   - 全NaN(装配没输入)        → 查装配/数据面，这是接线缺陷；
//   - 有值N日/变差0日(常数列)  → 横截面 IC 结构性为 0，属预期（IndexChange 这类市场级常量）；
//   - 有值N日/变差N日          → 有变差却没有一行 IC ⇒ 多半是前瞻收益/样本闸（读数弱，不是没接）。
func blindStatParts(blind []string, stats map[string]FactorDayStats) []string {
	if len(blind) == 0 || len(stats) == 0 {
		return nil
	}
	parts := make([]string, 0, len(blind))
	for _, fid := range blind {
		st, ok := stats[fid]
		if !ok {
			continue // 命中断点跳过的窗口没有面板 ⇒ 不编一个数
		}
		switch {
		case st.ValueDays == 0:
			parts = append(parts, fid+"=全NaN(装配没输入)")
		case st.VaryingDays == 0:
			parts = append(parts, fmt.Sprintf("%s=有值%d日/变差0日(当日常数列,横截面IC结构性为0)", fid, st.ValueDays))
		default:
			parts = append(parts, fmt.Sprintf("%s=有值%d日/变差%d日(读数弱,查样本闸/前瞻收益)", fid, st.ValueDays, st.VaryingDays))
		}
	}
	return parts
}

// briefIDs 把一组 ID 压成一行读数（超过 n 个截断并注明总数）。
// 读数里点名"哪些因子没进候选池"比只打"通过 3/40"有用得多：前者能直接指认接线断在哪一层。
func briefIDs(ids []string, n int) string {
	if n <= 0 {
		n = 8
	}
	if len(ids) <= n {
		return "[" + strings.Join(ids, ",") + "]"
	}
	return "[" + strings.Join(ids[:n], ",") + fmt.Sprintf(",…+%d]", len(ids)-n)
}

// windowChunks 把交易日列表切成若干窗口（每窗口最多 winDays 天）。
// 返回各窗口的 [start,end]（YYYYMMDD）。窗口按区间首日切分。
// English: splits the trade-date list into windows of at most winDays days, returning each
// window's inclusive [start,end] (YYYYMMDD).
func windowChunks(dates []string, winDays int) [][2]string {
	if winDays <= 0 {
		winDays = windowDays
	}
	if len(dates) == 0 {
		return nil
	}
	var out [][2]string
	for i := 0; i < len(dates); i += winDays {
		j := i + winDays
		if j > len(dates) {
			j = len(dates)
		}
		out = append(out, [2]string{dates[i], dates[j-1]})
	}
	return out
}

// nextDayStr 返回 YYYYMMDD 的次日（用于把窗口尾巴多算 h 天以补足前瞻收益）。
// English: returns the day after a YYYYMMDD (to extend a window's tail by h days for forward returns).
func nextDayStr(yyyymmdd string) string {
	if len(yyyymmdd) != 8 {
		return yyyymmdd
	}
	return storeNextDay(yyyymmdd)
}

// weightsTag 权重集的稳定短标识（断点 stage 用：不同权重 = 不同缓存槽）。
func weightsTag(w map[string]float64) string {
	keys := make([]string, 0, len(w))
	for k := range w {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	sum := sha256.Sum256([]byte(fmt.Sprintf("%v", keys)))
	return hex.EncodeToString(sum[:])[:8]
}

// windowTriggerRate §RFIX-3：窗口分块版预期触发率估算（逐窗装配-统计-释放，内存 ~单窗）。
// 各窗按天数加权合并为全局日均；分位历史仅覆盖窗内（60 日）——runner 用全史分位，
// 此处为近似口径，只做展示/告警输入，不参与护栏判定。
// English: chunked expected-trigger-rate estimate; per-window percentile history is an
// approximation of the runner's full-history percentile — display/alert input only.
func windowTriggerRate(db *store.DB, codes []string, factors []string, dirs map[string]int, weights map[string]float64, minStocks int, chunks [][2]string, dates []string) TriggerEstimate {
	out := TriggerEstimate{PerDay: map[float64]float64{}}
	tot := map[float64]float64{}
	defs := windowDefs(factors)
	failed := 0
	var firstErr error
	for _, w := range chunks {
		panels, err := BuildPanels(db, codes, windowAsmStart(dates, w[0]), w[1], defs)
		if err != nil {
			// §M-8/N-6 留痕（旧：静默 continue 后触发率照常产出，缺窗不可见）
			failed++
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		est := TriggerRateFromPanels(panels, factors, dirs, weights, []float64{70, 95}, w[0], w[1], minStocks)
		for th, per := range est.PerDay {
			tot[th] += per * float64(est.Days)
		}
		out.Days += est.Days
	}
	noteWindowFail("触发率估算", len(chunks), failed, firstErr)
	if out.Days > 0 {
		for th, s := range tot {
			out.PerDay[th] = s / float64(out.Days)
		}
	}
	return out
}

// windowCompositeIC 按窗口分块装配，累积 CompositeIC 的逐日 IC 行（全区间）。
// 每窗口：BuildPanels 装配 [winStart, endPlusH]（多算 h 天尾巴保证前瞻收益完整），
// 然后 CompositeICRange 只统计窗口内日期。窗口算完释放。
// ck 非 nil 时启用断点（stage 需含权重标识——行值依赖权重）；nil 直通无缓存。
// English: chunked CompositeIC rows over the full range; checkpoint-aware when ck is non-nil
// (its stage must embed the weights tag since row values depend on them); nil passes through.
func windowCompositeIC(db *store.DB, codes []string, factors []string, weights map[string]float64, h, min int, chunks [][2]string, dates []string, ck *winCkpt) []ICRow {
	defs := windowDefs(factors)
	var all []ICRow
	failed := 0
	var firstErr error
	for _, w := range chunks {
		var rows []ICRow
		if ck.load(w, &rows) {
			all = append(all, rows...)
			continue
		}
		asmbEnd := w[1]
		for i := 0; i < h; i++ {
			asmbEnd = nextDayStr(asmbEnd)
		}
		panels, err := BuildPanels(db, codes, windowAsmStart(dates, w[0]), asmbEnd, defs)
		if err != nil {
			// §M-8/N-6 留痕：缺窗 IC 照常累积，但收尾必须透出降级行
			failed++
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		rows = CompositeICRange(panels, factors, weights, h, min, w[0], w[1])
		ck.save(w, rows)
		all = append(all, rows...)
	}
	noteWindowFail("复合IC", len(chunks), failed, firstErr)
	return all
}

// FactorCoverage 统计某因子在面板集合上的"看得见"程度（诊断读数用）。
//
// 为什么需要它（2026-11-28 现场）：预筛只报"无 IC 行"，而无 IC 行有两种完全不同的成因——
//
//	① 装配里没有输入 ⇒ 整列 NaN（接线缺陷，要先查 BuildPanels 有没有带面板）；
//	② 有输入但当日横截面**没有变差** ⇒ 结构性不可能有横截面 IC（如 IndexChange 是每日全市场
//	   同一个常数、SectorFlowQuantile 在同板块内共享一个值）。
//
// 两者在"无 IC 行"这一个读数下同形，而处置方向完全相反（一个去修装配，一个是预期行为）。
// 这一层只回答"值有多少、变差有多少"，不做任何判定——判据仍归调用方。
//
// English: per-factor day-level coverage/variation stats, used only to tell "no input at all"
// apart from "input exists but has no cross-sectional variation" (the latter can never yield IC).
func FactorCoverage(panels []*Panel, factorID string) FactorDayStats {
	type dayStat struct {
		first float64
		has   bool
		vary  bool
	}
	acc := make(map[string]*dayStat)
	for _, p := range panels {
		col, ok := p.Factors[factorID]
		if !ok || p.Series == nil {
			continue
		}
		for i, d := range p.Series.Dates {
			if i >= len(col) {
				break
			}
			v := col[i]
			if isNaN(v) {
				continue
			}
			st := acc[d]
			if st == nil {
				st = &dayStat{}
				acc[d] = st
			}
			if !st.has {
				st.first, st.has = v, true
			} else if v != st.first {
				st.vary = true
			}
		}
	}
	var out FactorDayStats
	for d, st := range acc {
		if st.has {
			out.ValueDays++
			// 诊断：对日期 key 直接取字典序 min/max（日期为 YYYYMMDD，字典序即时序），
			// 不必给 dayStat 加字段。
			if out.FirstDate == "" || d < out.FirstDate {
				out.FirstDate = d
			}
			if out.LastDate == "" || d > out.LastDate {
				out.LastDate = d
			}
		}
		if st.vary {
			out.VaryingDays++
		}
	}
	return out
}

// windowICByAllFactors 每窗口只装配一次（含全部候选因子），算出窗口内**所有**因子的
// 单因子 IC 行（预筛阶段，装配次数从「因子数×窗口数」降到「窗口数」）。
// 断点 stage="pre"；prog 上报窗口完成进度。stats 非 nil 时顺带累计"无 IC 行"因子的
// 覆盖/变差诊断（只在真的装配过的窗口上算；命中断点跳过的窗口没有面板，不补算）。
// English: single-factor pre-screen per window; checkpoint stage "pre", progress reported per window.
func windowICByAllFactors(db *store.DB, codes []string, fids []string, h, min int, chunks [][2]string, dates []string, ck *winCkpt, prog *stageProgress, stats map[string]FactorDayStats) map[string][]ICRow {
	out := make(map[string][]ICRow, len(fids))
	if len(fids) == 0 {
		return out
	}
	defs := windowDefs(fids)
	failed := 0
	var firstErr error
	for _, w := range chunks {
		var winAll map[string][]ICRow
		if ck.load(w, &winAll) && len(winAll) > 0 {
			for fid, rows := range winAll {
				out[fid] = append(out[fid], rows...)
			}
			prog.tick()
			continue
		}
		asmbEnd := w[1]
		for i := 0; i < h; i++ {
			asmbEnd = nextDayStr(asmbEnd)
		}
		panels, err := BuildPanels(db, codes, windowAsmStart(dates, w[0]), asmbEnd, defs)
		if err != nil {
			// §M-8/N-6 留痕：预筛缺窗照常 tick 推进进度带（避免看门狗误停），但失败计入降级行
			failed++
			if firstErr == nil {
				firstErr = err
			}
			prog.tick()
			continue
		}
		winAll = make(map[string][]ICRow, len(fids))
		for _, fid := range fids {
			rows := ICByDate(panels, fid, h, min)
			var kept []ICRow
			for _, r := range rows {
				if r.Date >= w[0] && r.Date <= w[1] {
					out[fid] = append(out[fid], r)
					kept = append(kept, r)
				}
			}
			winAll[fid] = kept
		}
		// 诊断：本窗一行 IC 都没算出来的因子，记下"有值多少日 / 有变差多少日"。
		// 只对盲因子算，正常因子一次都不多扫——全市场窗口里这是纯额外成本。
		if stats != nil {
			for _, fid := range fids {
				if len(winAll[fid]) > 0 {
					continue
				}
				st := FactorCoverage(panels, fid)
				acc := stats[fid]
				acc.ValueDays += st.ValueDays
				acc.VaryingDays += st.VaryingDays
				stats[fid] = acc
			}
		}
		ck.save(w, winAll)
		prog.tick()
	}
	noteWindowFail("单因子预筛", len(chunks), failed, firstErr)
	return out
}

// WindowFactorIC 有界导出：窗口分块计算多因子的逐日 IC 序列（键=factorID），内存~单窗口。
// §P1.3 结果集相关度去重专用——对结果内/结果间因子一次性装配算 IC，不驻留全量面板。
// 断点 key 用独立前缀，避免与发现管线缓存互相覆盖。
// English: exported, memory-bounded per-factor per-date IC series (key=factorID), ~one window in
// RAM. Used by §P1.3 results-level correlation dedup, assembling factors once without retaining
// the full panel set. Uses a dedicated prefix so checkpoints don't collide with the discovery pipe.
func WindowFactorIC(db *store.DB, codes []string, start, end string, fids []string, h, min int) map[string][]ICRow {
	out := make(map[string][]ICRow, len(fids))
	if len(fids) == 0 {
		return out
	}
	if h <= 0 {
		h = 5
	}
	if min <= 0 {
		min = 10
	}
	dates, err := db.TradeDates(start, end)
	if err != nil || len(dates) < 2 {
		return out
	}
	chunks := windowChunks(dates, windowDays)
	// §ADJ-BASIS：去重用的逐因子 IC 同样是从 HfqBars 装配出来的面板，口径位必须在 key 里。
	ck := &winCkpt{db: db, resumeKey: "pfac-dedup:" + start + ":" + end + adjBasisTag, stage: "dedup"}
	return windowICByAllFactors(db, codes, fids, h, min, chunks, dates, ck, newStageProgress(0, 1, len(chunks)), nil)
}

// windowCompositeIR 返回全区间复合 |IR|（窗口分块，断点 stage 含权重标识）。
func windowCompositeIR(db *store.DB, codes []string, factors []string, weights map[string]float64, h, min int, chunks [][2]string, dates []string, rk string) float64 {
	ck := &winCkpt{db: db, resumeKey: rk, stage: "ir|" + weightsTag(weights)}
	rows := windowCompositeIC(db, codes, factors, weights, h, min, chunks, dates, ck)
	ir := IR(rows)
	if math.IsNaN(ir) {
		return 0
	}
	return math.Abs(ir)
}

// windowCompositeICForSubsets 贪心选择的提速版：每窗口只装配一次（含 base+全部候选因子），
// 在该窗口内对每个候选子集（base+每个 cand）各算 CompositeIC 行并累积。
// 断点 stage 含 base 标识（base 集不同 = 不同缓存槽）。English: greedy-step speedup with
// per-window checkpointing keyed by the base set.
func windowCompositeICForSubsets(db *store.DB, codes []string, base, cands []string, h, min int, chunks [][2]string, dates []string, ck *winCkpt) map[string][]ICRow {
	out := make(map[string][]ICRow, len(cands))
	if len(cands) == 0 {
		return out
	}
	// 装配用的因子 = base + 全部候选
	fids := append(append([]string{}, base...), cands...)
	defs := windowDefs(fids)
	failed := 0
	var firstErr error
	for _, w := range chunks {
		var winOut map[string][]ICRow
		if ck.load(w, &winOut) && len(winOut) > 0 {
			for cand, rows := range winOut {
				out[cand] = append(out[cand], rows...)
			}
			continue
		}
		asmbEnd := w[1]
		for i := 0; i < h; i++ {
			asmbEnd = nextDayStr(asmbEnd)
		}
		panels, err := BuildPanels(db, codes, windowAsmStart(dates, w[0]), asmbEnd, defs)
		if err != nil {
			// §M-8/N-6 留痕：贪心缺窗的候选 IC 基于剩余窗口比较，收尾透出降级行
			failed++
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		winOut = make(map[string][]ICRow, len(cands))
		for _, cand := range cands {
			candFactors := append(append([]string{}, base...), cand)
			wm := map[string]float64{}
			for _, f := range candFactors {
				wm[f] = 1.0
			}
			rows := CompositeICRange(panels, candFactors, wm, h, min, w[0], w[1])
			out[cand] = append(out[cand], rows...)
			winOut[cand] = rows
		}
		ck.save(w, winOut)
	}
	noteWindowFail("贪心子集IC", len(chunks), failed, firstErr)
	return out
}

// windowReverseExtension 按窗口分块累积反推泛化的 top/rest 收益数组并做 Welch t 检验。
// 断点 stage="gen"（每窗缓存 top/rest 数组）。English: window-chunked reverse-extension with
// per-window checkpoints (stage "gen" caches top/rest arrays).
func windowReverseExtension(db *store.DB, codes []string, factors []string, dirs map[string]int, weights map[string]float64, opts DiscoverOpts, chunks [][2]string, dates []string, rk string) (float64, float64, float64, float64, float64) {
	defs := windowDefs(factors)
	ck := &winCkpt{db: db, resumeKey: rk, stage: "gen"}
	var topRets, restRets []float64
	failed := 0
	var firstErr error
	for _, w := range chunks {
		var winTR struct {
			Top  []float64 `json:"top"`
			Rest []float64 `json:"rest"`
		}
		if ck.load(w, &winTR) {
			topRets = append(topRets, winTR.Top...)
			restRets = append(restRets, winTR.Rest...)
			continue
		}
		asmbEnd := w[1]
		for i := 0; i < opts.Horizon; i++ {
			asmbEnd = nextDayStr(asmbEnd)
		}
		panels, err := BuildPanels(db, codes, windowAsmStart(dates, w[0]), asmbEnd, defs)
		if err != nil {
			// §M-8/N-6 留痕：反推缺窗照常 t 检验，但失败计入降级行
			failed++
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		// 逐日截面（限定窗口内日期），累积 top/rest 收益
		type kv struct {
			sc float64
			r  float64
		}
		for _, d := range unionDates(panels) {
			if d < w[0] || d > w[1] {
				continue
			}
			var day []kv
			for _, p := range panels {
				idx, ok := p.DateIdx[d]
				if !ok {
					continue
				}
				r := forwardReturn(p.Series, idx, opts.Horizon)
				if isNaN(r) {
					continue
				}
				sc := compositeScore(p, factors, dirs, weights, d)
				if isNaN(sc) {
					continue
				}
				day = append(day, kv{sc, r})
			}
			if len(day) < opts.MinStocks {
				continue
			}
			var sum, sum2 float64
			for _, v := range day {
				sum += v.sc
				sum2 += v.sc * v.sc
			}
			mean := sum / float64(len(day))
			std := math.Sqrt(sum2/float64(len(day)) - mean*mean)
			if std <= 0 {
				continue
			}
			for i := range day {
				day[i].sc = (day[i].sc - mean) / std
			}
			sort.Slice(day, func(i, j int) bool { return day[i].sc > day[j].sc })
			nTop := len(day) / 5
			if nTop < 1 {
				nTop = 1
			}
			for i, v := range day {
				if i < nTop {
					topRets = append(topRets, v.r)
					winTR.Top = append(winTR.Top, v.r)
				} else {
					restRets = append(restRets, v.r)
					winTR.Rest = append(winTR.Rest, v.r)
				}
			}
		}
		ck.save(w, winTR)
	}
	noteWindowFail("反推泛化", len(chunks), failed, firstErr)
	if len(topRets) == 0 || len(restRets) == 0 {
		return 0, 0, 0, 0, nan()
	}
	topMean := meanOf(topRets)
	restMean := meanOf(restRets)
	excess := topMean - restMean
	varTop := varianceOf(topRets, topMean)
	varRest := varianceOf(restRets, restMean)
	stdErr := math.Sqrt(varTop/float64(len(topRets)) + varRest/float64(len(restRets)))
	var t float64
	if stdErr > 0 {
		t = excess / stdErr
	} else {
		t = nan()
	}
	return topMean, restMean, excess, stdErr, t
}

// windowOptimizeWeights 坐标上升权重优化（窗口分块版）。复刻 OptimizeWeights 的算法，
// 但内部用 windowCompositeIC 代替全量面板的 CompositeIC。
// §WD-1 该阶段原先不打进度行，而调度器看门狗仅以"发现进度 xx%"行判活性 → 长耗时会被当
// 停滞 terminate（2026-09-20 广州 #268 实录：~336min 的真实计算被 320min 阈值反复误杀成
// 死循环）。故新增 onTrial 回调：每完成一次 trial 评估回调一次，由调用方映射成进度行喂
// 看门狗。onTrial 为 nil 时行为与旧版完全一致。
// §QRESUME（2026-10-17）trial 级断点：权重候选虽然每步都不同，但**给定权重向量的评估
// 结果是确定的**，且坐标上升的试验轨迹完全可复现（同 opts+chunks+dates → 同一串候选）。
// 因此按权重向量哈希把每个 trial 的 IC 统计落进 research_ckpts（stage "optw"）：单夜预算
// 到点被杀后，次夜从零重放同一轨迹——已评过的 trial 逐条命中缓存直达断点，只算新 trial，
// 不会再出现"每夜烧满 4h 却永远停在 69%"的死循环（现网 #427/#435 一周实录）。
// 数据时效口径与既有缓存一致：断点是加速件不是正确性件（§M-8/N-6），复权口径变更靠
// discoveryResumeKey 里的 adj 位轮换 key 失效，不靠本表删行。
// English: window-chunked coordinate-ascent weight optimization. §QRESUME adds trial-level
// checkpoints keyed by the full weight vector: although every candidate differs, the evaluation
// of a fixed vector is deterministic and the ascent trajectory is reproducible, so a night-budget
// kill resumes at the kill point instead of restarting the ascent from zero (the #427/#435
// week-long 69% death loop). Cache semantics match the existing stages — acceleration, not a
// correctness dependency; basis changes rotate the resume key.
func windowOptimizeWeights(db *store.DB, codes []string, opts OptimizeOpts, chunks [][2]string, dates []string, onTrial func(), ck *winCkpt) OptResult {
	if len(opts.Factors) == 0 {
		return OptResult{Reason: "因子池为空"}
	}
	// 参数缺省填充（Horizon/MinStocks/MaxIter/Step）。
	if opts.Horizon <= 0 {
		opts.Horizon = 5
	}
	if opts.MinStocks <= 0 {
		opts.MinStocks = 10
	}
	if opts.MaxIter <= 0 {
		opts.MaxIter = 6
	}
	if opts.Step <= 0 {
		opts.Step = 0.1
	}
	// 坐标上升贪心搜索：逐因子逐方向试探权重微调，采纳更优者直至一轮无改进。
	w := make(map[string]float64, len(opts.Factors))
	for _, f := range opts.Factors {
		w[f] = 1.0
	}
	w = cloneWeights(w)
	// §QRESUME trial 级缓存评估器：命中断点直接返回（次夜续跑不重算已评试验），
	// 未命中照常计算并落库。ck 为 nil 时与旧行为完全一致（无断点直通）。
	// English: trial-level cached evaluator — hits resume across nights, misses compute+persist;
	// a nil ck reproduces the legacy no-checkpoint behaviour exactly.
	evalCached := func(w map[string]float64) OptResult {
		if ck == nil {
			return windowEval(db, codes, opts, w, chunks, dates)
		}
		key := weightsVecTag(w)
		var row optCacheRow
		if ck.loadKeyed(key, &row) {
			return row.toOpt()
		}
		r := windowEval(db, codes, opts, w, chunks, dates)
		ck.saveKeyed(key, newOptCacheRow(r))
		return r
	}
	best := evalCached(w)
	trials := 1 // §ENH-B 试验计数（与 OptimizeWeights 同口径：初值+每次候选评估）
	if onTrial != nil {
		onTrial()
	}
	for it := 0; it < opts.MaxIter; it++ {
		improved := false
		for _, f := range opts.Factors {
			for _, delta := range []float64{opts.Step, -opts.Step} {
				cand := cloneWeights(w)
				cand[f] += delta
				if cand[f] < 0 {
					cand[f] = 0
				}
				r := evalCached(cand)
				trials++
				if onTrial != nil {
					onTrial()
				}
				if better(r, best, opts.Metric) {
					best = r
					w = cand
					improved = true
				}
			}
		}
		if !improved {
			break
		}
	}
	best.Trials = trials
	best.Weights = cloneWeights(w)
	ir := math.Abs(best.IR)
	switch {
	case len(best.Weights) == 0:
		best.PassGuard, best.Reason = false, "无有效因子"
	case best.NDays < opts.GuardMinDays:
		best.PassGuard, best.Reason = false, "有效日不足"
	case ir < opts.GuardMinIR:
		best.PassGuard, best.Reason = false, "|IR| 低于护栏"
	default:
		best.PassGuard, best.Reason = true, "通过护栏"
	}
	return best
}

// windowEval 用窗口分块计算某权重下的 IC 统计（等价 evaluate，但走窗口内核；无断点）。
func windowEval(db *store.DB, codes []string, opts OptimizeOpts, w map[string]float64, chunks [][2]string, dates []string) OptResult {
	rows := windowCompositeIC(db, codes, opts.Factors, w, opts.Horizon, opts.MinStocks, chunks, dates, nil)
	return OptResult{
		ICMean: meanIC(rows), ICStd: stdIC(rows), IR: IR(rows), NDays: len(rows),
	}
}

// DiscoverFactorsWindowed 内存可控的因子发现（窗口分块版）。
// 等价于 DiscoverFactors，但接收 db+codes+区间，内部按窗口装配，避免全量面板常驻
// （~2.8GB），峰值内存压到单窗口（900M 内）。口径与全量版一致。
// English: memory-bounded factor discovery (window-chunked). Equivalent to DiscoverFactors but takes
// db+codes+range and assembles per window internally, avoiding the ~2.8GB full-panel residency so
// peak memory stays within a single window (inside 900M). Same semantics as the full version.
func DiscoverFactorsWindowed(db *store.DB, codes []string, start, end string, opts DiscoverOpts) DiscoverResult {
	results := DiscoverFactorsWindowedN(db, codes, start, end, opts, 1)
	if len(results) == 0 {
		return DiscoverResult{Directions: map[string]int{}, Weights: map[string]float64{}, Reason: "无结果"}
	}
	return results[0]
}

// DiscoverFactorsWindowedN §S1 多解排他版因子发现：在 DiscoverFactorsWindowed 基础上支持
// topN>1 时连续求解前 N 个互异最优组合——每轮贪心求出最优组合 W 后把 W 加入排他集
// （沿用 ExcludeCombos 机制）清空重跑下一轮，产出按优劣排序的互异候选列表。
// 预筛（单因子 IR）与贪心子集 IC 的行值与排除集无关，统一用 rkBase 缓存跨排他轮复用；
// 分段/反推(gen)缓存依赖最终组合，用含排除集的 per-rerun key 保证正确性。
// English: §S1 top-N exclusive rerun discovery — with topN>1 it solves the first N mutually-distinct
// best combos by excluding each winner and re-running greedy. Pre-screen and greedy-subset IC rows are
// exclusion-independent and shared under rkBase; segment/gen caches depend on the final combo and use a
// per-rerun exclusion-sensitive key for correctness.
func DiscoverFactorsWindowedN(db *store.DB, codes []string, start, end string, opts DiscoverOpts, topN int) []DiscoverResult {
	res := DiscoverResult{Directions: map[string]int{}, Weights: map[string]float64{}}
	empty := func(reason string) []DiscoverResult {
		res.Reason = reason
		return []DiscoverResult{res}
	}
	if topN <= 0 {
		topN = 1
	}
	if opts.Horizon <= 0 {
		opts.Horizon = 5
	}
	if opts.MinStocks <= 0 {
		opts.MinStocks = 10
	}
	if opts.MaxFactors <= 0 {
		opts.MaxFactors = 8
	}
	if opts.Step <= 0 {
		opts.Step = 0.1
	}
	if opts.MinIR <= 0 {
		opts.MinIR = 0.3
	}
	if opts.MinDays <= 0 {
		opts.MinDays = 20
	}
	if opts.SplitPct <= 0 || opts.SplitPct >= 1 {
		opts.SplitPct = 0.7
	}
	if opts.MinGenT >= 0 {
		opts.MinGenT = -2
	}
	if len(opts.Factors) == 0 {
		for _, d := range factor.All() {
			opts.Factors = append(opts.Factors, d.ID)
		}
	}
	if len(codes) == 0 {
		return empty("无有效面板")
	}
	// §DATA-WINDOW-ALIGN 2026-12-07：数据期对齐。在算交易日清单之前用 SQL 探测各因子
	// 真实依赖表的最早 trade_date，取"参与因子的最晚起点"抬高评估起点，让资金流这类
	// 晚数据因子也能进池（否则样本内窗口早于数据起点 → 0 个 IC 行 → 预筛静默丢弃）。
	// strict（缺省）逐字节保持现行为；只有 align 才动 start。护栏：对齐后交易日不足
	// MinDays*2 就放弃对齐（防把窗口压到没样本）。
	// English: before building the trading-day list, raise the start to the latest first-date of
	// the factors' real source tables (strict = legacy byte-identical; align = probe & raise).
	if opts.AvailabilityPolicy == "align" {
		if a, detail := AlignedStart(db, opts.Factors, start); a != "" && a > start {
			if ds, _ := db.TradeDates(a, end); alignWindowLongEnough(len(ds), opts.MinDays) {
				log.Printf("[discover] 数据期对齐：%s → %s 依据=%v", start, a, detail)
				start = a
			} else {
				log.Printf("[discover] 数据期对齐跳过：对齐后仅 %d 交易日 < %d（保持 %s）", len(ds), opts.MinDays*2, start)
			}
		}
	}
	// 全局交易日列表 + 分段边界
	dates, err := db.TradeDates(start, end)
	if err != nil || len(dates) < 10 {
		return empty("日期过少")
	}
	splitIdx := int(float64(len(dates)) * opts.SplitPct)
	winDays := windowDays
	chunks := windowChunks(dates, winDays)
	// §GAP 二.3#4 真 hold-out：寻优只用样本内窗口（≤splitIdx），样本外留作第 4 步验证
	inChunks := windowChunks(dates[:splitIdx+1], winDays)
	splitChunks := windowChunks(dates[splitIdx:], winDays)
	headChunks := windowChunks(dates[:splitIdx+1], winDays)

	// 窗口级断点（二期）：预筛/贪心子集 IC 与排除集无关，统一用 rkBase 跨排他轮复用；
	// 分段/反推(gen)依赖最终组合，per-rerun 用含排除集的 rk 保证缓存正确。
	// English: pre-screen and greedy-subset IC rows are exclusion-independent → shared rkBase;
	// segment/gen rows depend on the final combo → per-rerun rk carrying the exclusion set.
	alignTag, wfTag, samplerTag := resumeTagsOf(opts)
	rkBase := discoveryResumeKey(start, end, opts.Horizon, opts.MinStocks, winDays, opts.Factors, codes, nil, alignTag, wfTag, samplerTag)
	log.Printf("[discover] 断点key=%s 窗口数=%d 排他重跑 topN=%d（中断续跑跳过已完成窗口）", rkBase, len(chunks), topN)

	// 1) 单因子预筛：每窗口装配一次（含全部候选因子），§GAP 二.3#4 只算样本内（≤split）|IR|
	// 进度带 5%–35%。English: single-factor pre-screen (progress band 5–35%), in-sample only.
	var pre []string
	preCk := &winCkpt{db: db, resumeKey: rkBase, stage: "pre"}
	blindStats := make(map[string]FactorDayStats)
	allIC := windowICByAllFactors(db, codes, opts.Factors, opts.Horizon, opts.MinStocks, inChunks, dates[:splitIdx+1], preCk, newStageProgress(5, 35, len(inChunks)), blindStats)
	for _, fid := range opts.Factors {
		rows := allIC[fid]
		if len(rows) < opts.MinDays {
			continue
		}
		ir := absf(IR(rows))
		if isNaN(ir) || ir < 0.05 {
			continue
		}
		pre = append(pre, fid)
	}
	// §PANEL-READOUT（2026-11-28）：预筛的"看见 / 没看见"必须落进任务日志。
	// 市场级因子在装配不带面板时是**结构性全 NaN** ⇒ 一行 IC 都没有、永远进不了候选池，
	// 而整条链照常跑完、候选照常产出、日志里一个错都不报（"接线做完了但不拿去挖战法"的现场形态）。
	// 这一行是唯一能当场分辨"没有读数"与"读数弱"的地方，别省：
	// 无IC行>0 且这些 ID 全是新接线因子 ⇒ 先查装配（BuildPanels 是否带面板），不是因子无效。
	if len(pre) < len(opts.Factors) {
		var blind []string
		for _, fid := range opts.Factors {
			if len(allIC[fid]) == 0 {
				blind = append(blind, fid)
			}
		}
		log.Printf("[discover] 预筛 通过=%d/%d 无IC行=%d %v（无 IC 行=结构性弃权：先查该因子在装配里有没有输入；"+
			"市场级因子看 BuildPanels 是否带面板）", len(pre), len(opts.Factors), len(blind), briefIDs(blind, 12))
		// §PANEL-READOUT 第二行：把"无 IC 行"的两种成因分家（2026-11-28 现场：IndexChange 是
		// 每日全市场常量 ⇒ 横截面 IC 结构性为 0；而 SectorFlowQuantile 全 NaN 是真接线缺陷）。
		// 折成一行会让人每次都去查装配，方向反了。判据只报事实，不下结论。
		if parts := blindStatParts(blind, blindStats); len(parts) > 0 {
			log.Printf("[discover] 预筛诊断 %s", strings.Join(parts, " "))
		}
	}
	if len(pre) == 0 {
		return empty("预筛后无有效因子")
	}
	// §WD-1 后段进度透出（36–99%）：贪心 / 坐标上升权重优化 / 分段泛化三个阶段原先既不写进度行、
	// 也无窗口断点，而调度器看门狗只认"发现进度 xx%"行 → 静默数小时被判停滞 kill
	//（2026-09-20 广州 #268 实录：~336min 的真实计算被 320min 阈值反复误杀成死循环）。
	// 复用 stageProgress 按真实工作单元 tick：只在该单元完成后再打一行，
	// 故"长时间无进度行"仍等价于真停滞，不削弱看门狗。
	// English: emit real progress for the previously-silent post-pre phases so the stall watchdog
	// can distinguish "still working" from "hung" (2026-09-20 Guangzhou #268 death-loop).
	postN := topN
	if postN < 1 {
		postN = 1
	}
	// 坐标上升迭代上限固定为 6（见下方 windowOptimizeWeights 调用点的 MaxIter: 6）；
	// 这里仅用它估算试验总数以划分进度带，估偏不影响正确性（tick 会钳到带上限）。
	maxIterEst := 6
	greedyProg := newStageProgress(36, 52, postN*opts.MaxFactors)
	optProg := newStageProgress(53, 88, postN*(1+maxIterEst*opts.MaxFactors*2))
	segProg := newStageProgress(89, 99, postN*3)

	var results []DiscoverResult
	// §COMBO-SEARCH 2026-12-07：搜索记忆 + FSA 骨架规避 + 新因子保护位 + 采样器。
	// 四件的关系：记忆/FSA 只**缩小**候选面（安全方向），采样器只改**排序**（grid 逐字节回归），
	// protect-new 只改**起点**（默认关）。任何一件都不得改变战法启用状态。
	// English: search memory + FSA skeleton gate + protect-new seeds + sampler. Only ordering/seeds
	// change; grid stays byte-identical.
	failExclude, _ := LoadFailures(db, failureMemoryDays)
	// §RESEARCH-ZERO-OUTPUT：历史占用组合并入排除集（不就地 append，避免改写调用方切片）。
	excludeBase := make([][]string, 0, len(opts.ExcludeCombos)+len(opts.LiveCombos))
	excludeBase = append(excludeBase, opts.ExcludeCombos...)
	excludeBase = append(excludeBase, opts.LiveCombos...)
	exclude := mergeExcludes(excludeBase, failExclude)
	skelCounts, skelTotal, _ := db.SkeletonCounts()
	fsaMaxFreq := opts.FSAMaxFreq
	fsaBlock := func(combo []string) bool { return FSABlocked(combo, skelCounts, skelTotal, fsaMaxFreq) }
	// --protect-new 必须显式打开（ProtectNewDays>0）：空 cutoff 下 FactorsSeenBefore("") 返回空集，
	// 会把**所有**因子都判成"新因子"，等于默认开保护位——那会让默认路径多选因子、
	// 破坏"默认逐字节回归老行为"（2026-12-07 实测：负制度用例从单因子变成双因子）。
	// English: protect-new is gated on ProtectNewDays>0; with an empty cutoff every factor looks new,
	// which would silently enable seeding by default and break byte-identical legacy behaviour.
	var newFactors []string
	if opts.ProtectNewDays > 0 {
		newFactors = ProtectNewSet(pre, recentFactorsSeen(db, protectNewCutoff(opts.ProtectNewDays)))
	}
	sampler := NewSampler(opts.Sampler, opts.SamplerSeed)
	complexWeight := complexityWeightOf(opts.Sampler)
	if len(failExclude) > 0 {
		log.Printf("[discover] §COMBO-SEARCH 搜索记忆：近 %d 天失败组合 %d 组并入排除集（共 %d 组）",
			failureMemoryDays, len(failExclude), len(exclude))
	}
	if fsaMaxFreq > 0 {
		log.Printf("[discover] §COMBO-SEARCH FSA 骨架规避：历史候选 %d 条 频次阈 %.2f", skelTotal, fsaMaxFreq)
	}
	if len(newFactors) > 0 {
		log.Printf("[discover] §COMBO-SEARCH 新因子保护位：%v（topN=%d）", briefIDs(newFactors, 12), topN)
	}
	// §ROBUST-4 全口径试验计数：预筛（每个候选一次）+ 贪心子集评估 + 坐标上升 + 排他轮次。
	// trialOOS 收集每个 topN 轮次的样本外 IC 行（键=排序后的因子组合），供真 CSCV PBO 使用。
	// English: full-pipeline trial count and per-round OOS rows for the true CSCV PBO.
	trialsPre := len(opts.Factors)
	trialsGreedy, trialsCoord := 0, 0
	trialOOS := map[string][]ICRow{}
	for r := 0; r < topN; r++ {
		// wfNote §WALK-FORWARD 黄牌标注：在 rolling 分支里算好，等 res.Reason 被各段护栏
		// 最后一次赋值之后再追加（否则会被 res.Reason = opt.Reason 覆盖——旧实现就是在这里丢读数的）。
		// English: WF yellow-card note, appended after the final reason assignment.
		wfNote := ""
		// 2) 贪心前向选择（等权），命中排除集（F4 已驳回 + 失败记忆 + 前几轮冠军）的组合跳过
		selected := make([]string, 0, opts.MaxFactors)
		selectedSet := map[string]bool{}
		// §COMBO-SEARCH --protect-new：第 r 轮把第 r 个新因子塞进起点，再跑坐标上升。
		// 直接针对"新因子永远选不上"：它不靠 IR 竞争，而是先占一个位置再被优化权重。
		if seed := protectNewForRound(newFactors, r); seed != "" {
			selected = append(selected, seed)
			selectedSet[seed] = true
			log.Printf("[discover] §protect-new 第%d轮强制注入新因子 %s", r+1, seed)
		}
		bestIR := -1e9
		// §RESEARCH-ZERO-OUTPUT：近 live 组合 → 强制外扩逃逸状态（仅 legacy 跨批次近似口径生效）。
		forced := false
		roundExtends := 0
		for len(selected) < opts.MaxFactors {
			var cands []string
			for _, fid := range pre {
				if !selectedSet[fid] {
					cands = append(cands, fid)
				}
			}
			if len(cands) == 0 {
				break
			}
			subsetIC := windowCompositeICForSubsets(db, codes, selected, cands, opts.Horizon, opts.MinStocks, inChunks, dates[:splitIdx+1],
				&winCkpt{db: db, resumeKey: rkBase, stage: "greedy|" + strings.Join(selected, "+")})
			greedyProg.tick()
			// 复杂度惩罚只对非 grid 采样器生效（grid 必须逐字节回归老行为）：
			// 同一深度下惩罚是常数、不改变排序；跨深度时它要求"新增因子带来的 IR 增益
			// 必须超过 0.02"才值得继续加，防止为了多一个因子而堆复杂度。
			pen := complexWeight * complexityPenalty(len(selected)+1)
			irMap := make(map[string]float64, len(cands))
			for _, fid := range cands {
				if comboExcluded(selected, fid, exclude) {
					continue
				}
				if fsaBlock(append(append([]string{}, selected...), fid)) {
					continue
				}
				if ir := absf(IR(subsetIC[fid])); !isNaN(ir) {
					irMap[fid] = ir - pen
				}
			}
			ranked := sampler.Rank(cands, irMap)
			// §COMBO-SEARCH：试验计数取采样器的诚实累计（Rank 对每个传入候选计一次，
			// 与老贪心"每步计 len(cands)"逐字节等值），DSR/Bonferroni 折减基数不再是
			// 坐标上升轮次的冒名估值。
			// English: honest trial count from the sampler (counts every ranked-in candidate).
			trialsGreedy = sampler.Tested()
			if len(ranked) == 0 {
				break
			}
			bestFid := ranked[0]
			bestCandIR := irMap[bestFid]
			if bestCandIR <= bestIR {
				// §RESEARCH-ZERO-OUTPUT：常规应停；但若当前组合会被 legacy 跨批次近似重复
				// 丢弃且最佳候选仍有正 IR，强制再扩一个因子以逃逸近似重复。
				if bestCandIR <= 0 || !historyWouldDropNear(selected, opts.LiveCombos,
					opts.DedupJaccard, opts.DedupCrossBatchExact) {
					break
				}
				forced = true
			}
			selected = append(selected, bestFid)
			selectedSet[bestFid] = true
			if bestCandIR > bestIR {
				bestIR = bestCandIR
			}
			if forced {
				roundExtends++
				if !historyWouldDropNear(selected, opts.LiveCombos,
					opts.DedupJaccard, opts.DedupCrossBatchExact) {
					forced = false
				}
			}
		}
		if len(selected) == 0 {
			break
		}
		nearLive := historyWouldDropNear(selected, opts.LiveCombos,
			opts.DedupJaccard, opts.DedupCrossBatchExact)
		if roundExtends > 0 {
			log.Printf("[discover] §NOVELTY 近历史占用→强制外扩 %d 因子（最终 %d 因子，near_live=%v）",
				roundExtends, len(selected), nearLive)
		}
		// per-rerun 断点 key（含排除集 → gen 缓存与最终组合绑定）
		rk := discoveryResumeKey(start, end, opts.Horizon, opts.MinStocks, winDays, opts.Factors, codes, exclude, alignTag, wfTag, samplerTag)

		// 3) 方向 + 权重优化
		dirs := map[string]int{}
		for _, fid := range selected {
			if d, ok := factor.Get(fid); ok {
				dirs[fid] = dirOfCat(d.Cat)
			} else {
				dirs[fid] = 1
			}
		}
		// §QRESUME 阶段 3 断点：stage "optw" 挂在 rkBase 下（与 greedy 同款排除集无关
		// 的复用位）——真正的隔离由权重向量 tag 完成（不同 selected 组合 → 不同因子名
		// → 不同 tag，不可能串缓存；即使两轮 selected 相同，评估结论也本就一致）。
		// English: stage-3 checkpoints live under rkBase like greedy; isolation comes from
		// the weight-vector tag (different selected sets ⇒ different factor names ⇒ different
		// tags, and identical vectors legitimately share results).
		optCk := &winCkpt{db: db, resumeKey: rkBase, stage: "optw"}
		opt := windowOptimizeWeights(db, codes, OptimizeOpts{
			Factors: selected, Horizon: opts.Horizon, MinStocks: opts.MinStocks,
			Metric: opts.Metric, Step: opts.Step, MaxIter: 6,
			GuardMinIR: opts.MinIR, GuardMinDays: opts.MinDays,
			End: dates[splitIdx],
		}, inChunks, dates[:splitIdx+1], optProg.tick, optCk)

		// 4) E3 分段 + 反推验证（窗口分块，IR 行与 gen 都走 per-rerun rk，跨排他轮隔离）
		irCk := func() *winCkpt { return &winCkpt{db: db, resumeKey: rk, stage: "ir|" + weightsTag(opt.Weights)} }
		inRows := windowCompositeIC(db, codes, selected, opt.Weights, opts.Horizon, opts.MinStocks, headChunks, dates, irCk())
		outRows := windowCompositeIC(db, codes, selected, opt.Weights, opts.Horizon, opts.MinStocks, splitChunks, dates, irCk())
		segProg.tick()

		// §RFIX-2 样本内方向拟合：dirOfCat 编译期先验可能与市场实际定价方向相反——复合 IC
		// 内核（CompositeICRange）不消费 dirs，带符号 IR 可为负，而 C2 落库门用带符号
		// OutsampleIR，导致 |IR| 0.8~1.3 的反向强信号被整晚清零（生产 09-19 实录）。
		// 裁决只看到样本内（与权重拟合同一纪律，杜绝未来函数）；样本外仍按带符号门
		// 检验「样本内方向是否延续」，真方向反转的信号（IS正/OOS负）fit 救不回来。
		// English: in-sample direction fitting — flip all dirs when the IS signed IR of the fitted
		// weights is negative; OOS still judges whether the fitted direction persisted.
		fitSign := fitDirsByInSampleSign(IR(inRows), dirs)
		res.InsampleIR = irOrZero(inRows) * fitSign
		res.OutsampleIR = irOrZero(outRows) * fitSign
		// §WALK-FORWARD：rolling 时用滚动折重算样本外判据（每折独立 IR 再聚合，不拼接跨折净值），
		// 并把均值/衰减/正折率写回。legacy-split（默认）下单次 70/30 切分口径逐字节不变。
		// English: when WFPolicy=rolling, re-judge OOS via rolling folds (independent per-fold IR);
		// the default legacy-split path stays byte-identical.
		if opts.WFPolicy == "rolling" {
			folds := WalkForwardFolds(dates, opts.TrainDays, opts.TestDays, opts.StepDays, opts.PurgeDays, opts.EmbargoDays)
			fe := make([]FoldEval, 0, len(folds))
			for _, f := range folds {
				trChunks := windowChunks(datesInRange(dates, f.TrainStart, f.TrainEnd), winDays)
				teChunks := windowChunks(datesInRange(dates, f.TestStart, f.TestEnd), winDays)
				tr := windowCompositeIC(db, codes, selected, opt.Weights, opts.Horizon, opts.MinStocks, trChunks, dates, irCk())
				te := windowCompositeIC(db, codes, selected, opt.Weights, opts.Horizon, opts.MinStocks, teChunks, dates, irCk())
				fe = append(fe, FoldEval{TrainRows: tr, TestRows: te})
			}
			wf := EvaluateWalkForward(fe, res.InsampleIR)
			res.WFMeanOOSIR, res.WFDecayPct = wf.MeanOOSIR, wf.DecayPct
			res.WFPositive, res.WFTotal = wf.PositiveFolds, wf.TotalFolds
			// §WALK-FORWARD 黄牌（owner 2026-12-07 裁决，方案 §11「先黄牌（只标注）」）：
			// 滚动折不达标**只写读数与 reason 标注，绝不翻 PassGuard**——硬拦会再次把候选池
			// 打成零产出（本仓 11 月已发生过一次）。衰减 >50%（OverfitSuspect）同款处理：
			// 阈值与判据一字不动，只是不再据此拒单。
			// English: WF shortfall is a yellow card only (plan §11): annotate, never flip PassGuard.
			positiveRatio := 0.0
			if wf.TotalFolds > 0 {
				positiveRatio = float64(wf.PositiveFolds) / float64(wf.TotalFolds)
			}
			var wfNotes []string
			// 只有真的评估出折（TotalFolds>0）才判"不足"：0 折时 MeanOOSIR 是零值，
			// 拿它比 MinIR 会给每一条候选都贴一条假"滚动验证不足(均值OOS IR=0)"。
			// English: judge shortfall only when at least one fold was evaluable; a zero-value
			// MeanOOSIR with TotalFolds=0 would otherwise annotate every candidate falsely.
			if wf.TotalFolds > 0 && (wf.MeanOOSIR < opts.MinIR || positiveRatio < 0.6) {
				wfNotes = append(wfNotes, "滚动验证不足(均值OOS IR="+trimFloat(wf.MeanOOSIR)+
					"，正折="+trimFloat(positiveRatio)+")")
			}
			if wf.OverfitSuspect {
				wfNotes = append(wfNotes, "滚动衰减黄牌(DecayPct="+trimFloat(wf.DecayPct)+"%)")
			}
			wfNote = strings.Join(wfNotes, "；")
		}
		if opts.MinYrSign > 0 {
			res.YearlyConsistentYears, res.YearlyTotalYears = yearlySignConsistency(outRows, 5)
		}
		res.GenTopMean, res.GenAllMean, res.GenExcess, res.GenStdErr, res.GenT =
			windowReverseExtension(db, codes, selected, dirs, opt.Weights, opts, splitChunks, dates, rk)
		segProg.tick()

		// §RFIX-3 预期触发率透出（样本内逐窗估算、拟合后方向；近似口径只进 reason 不判护栏）。
		est := windowTriggerRate(db, codes, selected, dirs, opt.Weights, opts.MinStocks, inChunks, dates[:splitIdx+1])
		res.TrigDays = est.Days
		segProg.tick()
		res.Trig70 = est.PerDay[70]
		res.Trig95 = est.PerDay[95]
		// §ENH-B 稳健性原料（与 legacy 内核同口径）：试验计数 + PBO-lite 4 块符号一致性。
		res.Trials = opt.Trials
		res.PBOConsistent, res.PBOTotal = PBOSignConsistency(outRows, 4, 5)
		// §ROBUST-4：全阶段试验数 + 样本内 IC 形状（偏度/峰度）+ 完整 DSR + Monte Carlo p 值。
		// 这些都只进 reason/params 软标注，不改变护栏判定（观察期纪律）。
		// English: full-pipeline trial count, IS IC shape, full DSR and MC p-value — soft notes only.
		trialsCoord += opt.Trials
		res.TrialsTotal = trialsTotalOf(trialsPre, trialsGreedy, trialsCoord, r+1)
		res.Skew, res.Kurt = icSkewKurt(inRows)
		res.DSR = DeflatedIRFull(res.InsampleIR, float64(res.TrialsTotal), float64(res.NDays), res.Skew, res.Kurt)
		res.MCPValue = MonteCarloPValue(res.InsampleIR, res.TrialsTotal, res.NDays, 0, 42)
		// 收集本轮的样本外 IC 行，键=排序后的因子组合（PBO 需要跨策略对齐）。
		comboKeyTrial := append([]string{}, selected...)
		sort.Strings(comboKeyTrial)
		trialOOS[strings.Join(comboKeyTrial, "+")] = outRows

		res.Factors = selected
		res.NearLive = nearLive
		res.Directions = dirs
		res.Weights = opt.Weights
		res.ICMean = opt.ICMean * fitSign
		res.IR = opt.IR * fitSign
		res.NDays = opt.NDays
		res.PassGuard = opt.PassGuard
		res.Reason = opt.Reason

		if res.OutsampleIR < opts.MinIR {
			if res.PassGuard {
				res.Reason = "样本内过护栏但样本外IR不足(" + trimFloat(res.OutsampleIR) + ")"
				res.PassGuard = false
			}
		}
		if res.PassGuard && !isNaN(res.GenT) && res.GenT < opts.MinGenT {
			res.Reason = "反推泛化不足（高分组超额" + trimFloat(res.GenExcess) + "，t=" + trimFloat(res.GenT) + "显著为负）"
			res.PassGuard = false
		}
		// §C3a 分年度 IR 符号一致性：样本外非平凡年份中与总体同号的年份不足 → 护栏不过
		if res.PassGuard && opts.MinYrSign > 0 && res.YearlyTotalYears > opts.MinYrSign &&
			res.YearlyConsistentYears < opts.MinYrSign {
			res.Reason = fmt.Sprintf("样本外分年度IR符号一致性不足(%d/%d年与总体同号)", res.YearlyConsistentYears, res.YearlyTotalYears)
			res.PassGuard = false
		}
		// §WALK-FORWARD 黄牌标注：放在所有护栏最后一次改 reason 之后，保证它不会被覆盖。
		// English: append the WF yellow-card note after every guard has had its final say.
		if wfNote != "" {
			if res.Reason == "" {
				res.Reason = wfNote
			} else {
				res.Reason += "；" + wfNote
			}
		}
		results = append(results, res)
		// 排他：把本轮最优组合加入排除集，保证下一轮产出互异组合
		exclude = append(exclude, append([]string{}, selected...))
	}
	if len(results) == 0 {
		return empty("前向选择未选出因子")
	}
	// §ROBUST-4 真 CSCV PBO：需要 ≥2 个互异组合才有意义；单组合返回 NaN，明确标注"样本不足"，
	// 绝不写成 PBO=0 冒充稳健。
	// English: true CSCV PBO across the top-N trials; a single combo yields NaN + "insufficient sample".
	pboScore, pboCombos := PBO(trialOOS, 4)
	for i := range results {
		results[i].PBOScore = pboScore
		if pboCombos == 0 {
			results[i].Reason += "；样本不足以算 PBO"
		}
	}
	return results
}

// fitDirsByInSampleSign §RFIX-2 样本内方向拟合（两内核共用）：以加权组合在样本内段的
// 带符号 IR 裁决组合方向——isIR<0 时全量翻转 dirs 并返回 -1（报告口径乘该符号；
// runner 的 w·dir·pct 贡献随之整体单调反向，等价于翻转 composite 后重算 IC：
// Spearman(-x,y)=-Spearman(x,y)）。isIR≥0 或 NaN（无观测不判定，保守）返回 +1 不动。
// 方向裁决只允许使用样本内数据（与权重拟合同一纪律，杜绝未来函数）。
// English: §RFIX-2 shared in-sample direction fit — flips all dirs and returns -1 when the
// signed in-sample IR is negative; NaN keeps +1 (no observation, no verdict).
func fitDirsByInSampleSign(isIR float64, dirs map[string]int) float64 {
	if isNaN(isIR) || isIR >= 0 {
		return 1
	}
	for f := range dirs {
		dirs[f] = -dirs[f]
	}
	return -1
}

// irOrZero 返回 IR（NaN 归 0）。English: IR with NaN → 0.
func irOrZero(rows []ICRow) float64 {
	if len(rows) == 0 {
		return 0
	}
	ir := IR(rows)
	if isNaN(ir) {
		return 0
	}
	return ir
}

// yearlySignConsistency §C3a 分年度 IR 符号一致性：按自然年分组，统计"非平凡"年份
// （样本≥minRows）中 IR 符号与总体 IR 符号一致的年份数。返回 (一致年份数, 非平凡年份总数)。
// English: §C3a yearly IR sign consistency — groups rows by calendar year and counts non-trivial
// years (≥ minRows) whose IR sign matches the overall IR sign. Returns (consistent, total).
func yearlySignConsistency(rows []ICRow, minRows int) (int, int) {
	if minRows <= 0 {
		minRows = 5
	}
	overall := irOrZero(rows)
	if overall == 0 || len(rows) < minRows {
		return 0, 0
	}
	byYear := map[string][]ICRow{}
	for _, r := range rows {
		if len(r.Date) >= 4 {
			y := r.Date[:4]
			byYear[y] = append(byYear[y], r)
		}
	}
	consistent, total := 0, 0
	for _, yrows := range byYear {
		if len(yrows) < minRows {
			continue
		}
		yir := irOrZero(yrows)
		if yir == 0 {
			continue
		}
		total++
		if (yir > 0) == (overall > 0) {
			consistent++
		}
	}
	return consistent, total
}

// storeNextDay 返回 YYYYMMDD 的次日（跨月跨年）。
// English: returns the next calendar day of a YYYYMMDD (handles month/year rollover).
func storeNextDay(yyyymmdd string) string {
	y := atoi8(yyyymmdd[0:4])
	m := atoi8(yyyymmdd[4:6])
	d := atoi8(yyyymmdd[6:8])
	// 用简单的日推进
	d++
	dim := daysInMonth(y, m)
	if d > dim {
		d = 1
		m++
		if m > 12 {
			m = 1
			y++
		}
	}
	return itoa4(y) + itoa2(m) + itoa2(d)
}

// atoi8 手写 8 位数字字符串 → int（YYYYMMDD 日期解析，避免引入 strconv 依赖）。
// English: hand-rolled 8-digit string→int (YYYYMMDD date parsing, no strconv dependency).
func atoi8(s string) int {
	v := 0
	for i := 0; i < len(s); i++ {
		v = v*10 + int(s[i]-'0')
	}
	return v
}

// daysInMonth 返回某年某月的天数（含闰年 2 月）。
// English: returns the number of days in a month (leap-year aware).
func daysInMonth(y, m int) int {
	switch m {
	case 1, 3, 5, 7, 8, 10, 12:
		return 31
	case 4, 6, 9, 11:
		return 30
	case 2:
		if (y%4 == 0 && y%100 != 0) || y%400 == 0 {
			return 29
		}
		return 28
	}
	return 30
}

// itoa4/itoa2 定宽零填充整数字符串（4 位年 / 2 位月日），供 storeNextDay 拼回 YYYYMMDD。
func itoa4(v int) string { return itoaN(v, 4) }

// itoa2 同 itoa4，宽度 2（月/日）。
func itoa2(v int) string { return itoaN(v, 2) }

// itoaN 手写整数 → 定宽数字字符串（高位补零），供 storeNextDay 拼 YYYYMMDD。
// English: hand-rolled int→zero-padded fixed-width decimal string (for storeNextDay).
func itoaN(v, w int) string {
	s := ""
	for v > 0 {
		s = string(rune('0'+v%10)) + s
		v /= 10
	}
	for len(s) < w {
		s = "0" + s
	}
	return s
}

// windowAsmStart 窗口装配起点：从 w0 左移 patternWarmupDays 个交易日补算子回看预热。
// 形态/动量类算子含 20 日级回看，若窗口头直接从 w0 装配，头部因子值为 NaN，
// 造成"窗口版 vs 全量版"系统性分歧；评估仍限定窗口内日期，口径与全量版对齐。
// English: per-window assembly start — shift back warm-up trade-days so operator lookbacks are
// fully warmed at every window head (evaluation stays restricted to the window).
func windowAsmStart(dates []string, w0 string) string {
	gi := sort.SearchStrings(dates, w0)
	lo := gi - patternWarmupDays
	if lo < 0 {
		lo = 0
	}
	return dates[lo]
}

// WindowChunks 导出版窗口切分：把交易日列表按 winDays 切成 [start,end] 窗口
// （winDays<=0 用默认 windowDays）。供 B4 全链路回测等大装配场景复用，
// 与 discover-factors 同一内存口径：峰值只装一个窗口。
// English: exported window splitter — chunks a trade-date list into [start,end] windows
// (winDays<=0 uses the default). Reused by the B4 chain backtest so peak memory stays at one window.
func WindowChunks(dates []string, winDays int) [][2]string {
	return windowChunks(dates, winDays)
}
