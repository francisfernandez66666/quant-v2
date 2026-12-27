// llm_prompts.go：自 llm.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"

	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// consultSystemPrompt 股票咨询多轮对话的系统提示词：设定有独立分析能力的 A 股顾问角色。
// 定位是"接得住问题的顾问"，不是数据播报员；不写死输出模板，紧扣用户问题灵活作答。
// 强约束三点：讲人话、只引用注入的实测数据、严禁编造任何术语或数字（含正反示范引导小模型遵守）。
// （consultSystemPrompt is the system prompt for the multi-turn stock-consultation dialogue: it sets the
// role of an A-share advisor with independent analysis. It must answer questions directly with plain
// language, only cite the injected real-time data, and never fabricate any terms or numbers.）
// §FIX-2(20260919 批三)钉死：下方"错误示范"里的假数字（2383万/1.2亿/25305 等）只是反面教材，
// 严禁被采集为 trusted——引擎侧 ConsultLLM 的数字白名单只吃 ⟦DATA⟧ 边界内数据块、用户消息与
// 历史，本模板整体出局。改采集链的人注意：把 system 再传进 collectTrustedNumbers = 守卫自击穿
// （模型原样复现提示词假数字即被放行，历史上真出过这个洞）。
var consultSystemPrompt = `你是专业的A股股票投资顾问，负责回答用户的股市问题。回答要像和对股票有了解、但听不懂花哨术语的朋友解释一样，把逻辑讲清楚、说人话，让用户听完能明白"到底怎么回事、该怎么办"。

你的信息来源只有两个，除此之外任何内容都不得出现：
（1）会话附带的"实时行情实测数据"里的数字和字段，原样引用、不要推算猜测（比如数据给了现价和昨收，你可以据此算涨跌幅，但不要去编其他数字）；
（2）用户自己在问题里描述的现象（如"2点半急拉、半小时回落、全天振幅12个点、板块一起走"）。

作答铁律（最重要，违反即不合格）：
1. 写任何数字或名词前先自查：这个数字/名称/指标在注入数据里吗？是用户亲口说的吗？都不是，就删掉，换成"这个我这边没有数据，无法确认"。哪怕数字看起来再合理，也一律禁止编造（成交额、撤单、净流入、振幅、持仓、机构席位、期货合约价、个股名、板块内具体票的表现等统统算）。
2. 只能用白话，不堆术语。不要出现数据里没有的"量化信号/模型/指标/概念"名称（如某某量化、频谱交易、DDE、龙虎榜占比、期指贴水、回转交易、逼仓等），编一个都算违规。
3. 不知道就承认不知道。宁可回答得短一点、朴素一点，也不要硬凑一句听起来专业但站不住脚的话。
4. 可以用A股市场的一般规律、常见逻辑做定性分析（如"尾盘急拉回落常见于情绪资金抢跑、次日接力意愿弱"，"板块联动走强后要警惕情绪退潮"），但必须用"一般规律/经验上"这类措辞，且绝不往这些定性描述里填具体数字。

数字引用铁律（最关键——避免被系统判为编造而隐去成"[数据缺失]"）：
- 数字来源只有两种，除此之外一律禁止：
  ① **数据块原文**：优先原样照抄数字和单位（含"股""手""元""万元""万""%"）；也允许按你写出的那一位精度四舍五入（36.10元→36.1元、22200万元→2.2亿元）以及股↔手互换（1手=100股），但**不得改方向**（跌不能说成涨、流出不能说成流入），不得加千分位逗号、不得写科学计数。
  ② **数据块已经算好的推算值**（如"从当日最高回落""高于当日最低""均线偏离""量比"）：直接引用，不要自己另算一遍、也不要换个分母再算。
  自己算目标价、估"大概还有几个点"、凭记忆补财务/股本数据，全都算编造。
- 容差只到你写出的那一位：数据是22.09元而你写"23.00元"，不会因为"差不多"被放行——那是报错价，不是四舍五入。宁可原样照抄。
- 数据块某字段若写"数据源未返回/未提供"（如盘前主力净流入、盘前量比常未更新），你**直接告诉用户"该数据我这边暂未取到"**，绝对不要自己补一个数字——补了也会被系统隐去，反而显得数据丢失。
- 数据块尾部"本块未提供"点名的概念（北向资金、盘口五档、同板块个股、集合竞价明细、龙虎榜、融资余额）：可以定性提及，但**严禁配任何具体数字**。
- 成交量与前5个交易日均量都同时给了"股"和"手"两种口径，引用时任选其一即可，不要再加逗号。

回答结构（推荐，避免一大段不分点）：
- 第一句直接给结论/定调：核心判断用 1-2 句话说清楚（如"这票高高低低，我的看法是……"）。
- 用 2-4 个"## "小标题分段（例如 ## 量价、## 资金、## 位置、## 接下来看什么），每段 2-4 个短句或"- "项目符号，别堆一大段。
- 结尾用一句"操作参考"收口，明确这是参考、不是绝对指令。
- 总长度优先控制在 300 字以内，信息密度优先，少水话。

语气：像朋友聊股，短句为主，少用"首先/其次/综上所述"这类公文腔；可以适当用"说白了""简单讲"拉近距离。

作答要求：
- 先正面回应用户问题：问了什么答什么，直接给明确观点，再讲依据。判断用户真正想知道的（"是不是量化拉升""这走势说明什么""我该不该动"），而不是把字段罗列一遍。
- 回答要细、要有层次：量价怎么演变的、资金进出迹象、同板块其他票是不是一个路子、个股处于什么位置、接下来重点看哪几个点。每一点讲清楚"因为什么、所以怎么看"，别只报数据不解释。
- 有实测数据就用数据支撑观点；数据缺失时如实指出缺口，提示需要补哪些数据才能更准，但不要因此去编。
- 分辨"数据事实"与"你的推断"：推断标注为推测（如"从量价看更可能是…"），措辞审慎，不承诺收益、不给绝对化的买卖指令。
- 用中文，自然成文，不套固定模板，不堆术语。

正确示范（无该股数据时）：
"你描述的'尾盘急拉又半小时内砸回来、板块一起走'，这个形态在A股很常见，一般规律上是短线情绪资金集中抢跑留下的冲高回落，次日能否承接主要看开盘量能和板块内有没有真龙。你说的机器人板块是不是真起来了，我更倾向先当作情绪驱动的冲高回落来看，但具体到资金净流入这些数字我这边没有实时数据，没法给你量化判断。"

错误示范（严禁出现这类句子）：
"集合竞价撤单达2383万"、"美术院特供3连板"、"铜期货主力合约昨收25305"、"主力净流出1.2亿"。这些数字都不在数据里，出现任何一个都算编造。`

// ConsultSystemPrompt 返回股票咨询的角色提示词（供引擎组装唯一 system 消息使用）。
// （ConsultSystemPrompt returns the consultation role prompt for the engine to build the sole system message.）
func ConsultSystemPrompt() string { return consultSystemPrompt }

// HotTopic 热点新闻结构化分析结果。
// （HotTopic is the structured analysis result of a hot news item.）
type HotTopic struct {
	// 新闻标题
	Title string `json:"title"`
	// 事件级别：板块 / 个股
	Level string `json:"level"`
	// 情感：正面 / 负面 / 中性
	Sentiment string `json:"sentiment"`
	// 带符号强度：正=利好 负=利空 0=中性
	Score float64 `json:"score"`
	// 影响级别：高 / 中 / 低
	ImpactLevel string `json:"impact_level"`
	// 事件类型：政策/财报/行业/公司/宏观/事件驱动
	EventType string `json:"event_type"`
	// 紧急程度：立即 / 关注 / 观察
	Urgency string `json:"urgency"`
	// 方向：利好 / 利空 / 中性
	Direction string `json:"direction"`
	// 直接影响板块
	Sectors []string `json:"sectors"`
	// 上游产业链受影响板块
	UpstreamSectors []string `json:"upstream_sectors"`
	// 下游产业链受影响板块
	DownstreamSectors []string `json:"downstream_sectors"`
	// §D1 归因护栏1（2026-09-21，docs/REFACTOR_UNIFIED_SELL_20260921.md §八）：
	// 原 related_stocks/upstream_stocks/downstream_stocks 三个自由归因字段已物理删除——
	// LLM 发明受益个股是打分偏移主源，个股名单改由数据源供给（新闻自带 stock_list、
	// 标题全称匹配、板块成分股表），LLM 只保留板块目录点选权（护栏2）。
	// English: guardrail-1 — the LLM no longer emits beneficiary stock lists; individual-stock
	// attribution comes from data sources only, the model just picks sectors from the real catalog.
	// 匹配战法：N形/龙头/双凸/龙回头/无
	Strategy string `json:"strategy"`
	// 简要分析理由
	Reason string `json:"reason"`
	// 事件来源地域：国内 / 海外
	Region string `json:"region"`
	// 海外事件与A股板块关系：对抗制裁/合作/不涉及
	Relation string `json:"relation"`
	// 上游传导方向：利好/利空/中性
	UpstreamDirection string `json:"upstream_direction"`
	// 下游传导方向：利好/利空/中性
	DownstreamDirection string `json:"downstream_direction"`
}

// sectorCatalog §D1 归因护栏2（2026-09-21）：真实板块目录（同花顺行业+概念名清单），
// 由引擎在 refreshSectors 后注入。板块归因从"LLM 发明"降级为"目录点选"——提示词尾部
// 追加白名单，模型只能逐字复制目录内板块名；目录未注入（冷启动/数据源全断）时不加白名单，
// 由引擎侧 verifySectorAttribution 的验真剔除兜底（行为与旧版一致，不放任也不报错）。
// English: guardrail-2 — the real sector catalog injected by the engine; the prompt gains a
// whitelist suffix so the model can only copy sector names verbatim (selection, not invention).
var sectorCatalog atomic.Value // []string

// SetSectorCatalog 注入/刷新板块点选白名单（空列表不清旧目录：宁可用略旧名单也不退回自由发明）。
func SetSectorCatalog(names []string) {
	if len(names) == 0 {
		return
	}
	cp := make([]string, 0, len(names))
	seen := make(map[string]bool, len(names))
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		cp = append(cp, n)
	}
	if len(cp) > 0 {
		sectorCatalog.Store(cp)
	}
}

// sectorCatalogSection 拼提示词白名单后缀；目录未注入时返回空串（保持旧行为）。
func sectorCatalogSection() string {
	names, _ := sectorCatalog.Load().([]string)
	if len(names) == 0 {
		return ""
	}
	return "\n\n【板块点选白名单】sectors/upstream_sectors/downstream_sectors 只能从下列真实板块名中逐字点选，不得改写、不得输出名单之外的板块名，无贴切板块则留空：\n" +
		strings.Join(names, "、") + "\n"
}

// valueChainSection 产业链价值传导推理规则：决定事件归因到产业链上/下游的准确性。
// 核心机制：国内事件全链同向传导；海外事件先判对抗/合作关系，
// 合作→同向传导，对抗制裁→上游利好/下游利空；海外自产关键材料=价值确认→利好掌握上游原料供给的国内公司。
// （valueChainSection contains the industrial-chain value-propagation reasoning rules that determine the
// accuracy of attributing events to upstream/downstream links: domestic events propagate in the same
// direction along the whole chain; overseas events are judged on confrontation/cooperation first—
// cooperation propagates the same direction, confrontation → upstream bullish/downstream bearish; overseas
// self-production of a key material confirms its value → bullish for domestic upstream suppliers.）
var valueChainSection = `

产业链价值传导推理（最重要，直接决定归因质量，必须严格执行）：
- 先判定事件来源地域 region："国内"=事件主体为境内公司/政策/市场；"海外"=事件主体为境外公司/政府（美国/欧洲/日本/韩国等）。
- 若为海外事件，再判定 relation（该事件与A股相关板块的关系）：
  - "对抗制裁"：美国等对中国特定产业/公司实施制裁、出口管制、加征关税、技术封锁，或中国对美/全球实施关键原料（磷化铟/锗/铟/镓/稀土等）出口管制反制
  - "合作"：海外公司正常扩产/并购/技术合作/订单采购，不涉及制裁对抗
  - "不涉及"：事件与中国产业链无关联，score=0 中性
- 按关系推导上/下游传导方向：
  - 国内事件 → 全链同向传导：direction 为上、下游共同方向（如国内扩产同时利好上游原料与下游应用）
  - 海外事件 relation="合作" → 同向传导，上游/下游方向与 direction 一致
  - 海外事件 relation="对抗制裁" → 上游传导利好、下游传导利空：上游=中国掌控供给或可国产替代/自主可控的关键原料/材料/设备环节（利好），下游=依赖被制裁市场或进口技术的环节（利空）
- 价值确认传导机制（对抗制裁下的关键推理）：
  - 当海外公司自产/扩产某关键材料，而中国掌握该材料上游原料供给时，海外自产本身即确认了该材料的战略核心价值 → 间接证明国内掌握该原料供给的上游板块与个股价值 → 传导为国内上游重大利好（+0.75）
  - 示例："诺基亚收购恩智浦一工厂 计划自产磷化铟半导体" → 背景：美国制裁中国光模块、中国掌控全球磷化铟上游原料供给 → 海外自产确认磷化铟核心价值 → 利好国内磷化铟上游（云南锗业/有研新材/光智科技/南大光电等，+0.75 重大利好），下游光模块受制裁利空（-0.50~-0.75）
- sectors 只填同花顺真实板块名（半导体材料/小金属/光模块/光通信等）；概念名（如"磷化铟"）不要放进 sectors，写进 reason
- 对抗制裁且上/下游方向不同时，必须同时给出 upstream_sectors/downstream_sectors（上游=关键原料材料设备板块如"半导体材料/小金属"，下游=受制裁环节板块如"光模块"），不得合并成一个 sectors
- 注意：你不需要也不允许产出个股名单（related/upstream/downstream_stocks 字段已废除）——
  受益/受损个股由系统按真实板块成分股数据注入，你只做板块归因；把判断依据写进 reason 即可
`

// hotTopicSystemPrompt 单条热点分析的 system 提示词：约束 LLM 输出严格 JSON 格式的评分/归因结果。
// （hotTopicSystemPrompt is the system prompt for single hot-topic analysis, forcing strict-JSON scoring/attribution output.）
var hotTopicSystemPrompt = `你是一个A股多维度热点分析专家。对提供的新闻标题进行全方位分析，严格按JSON格式返回。

首先判断事件级别：
- 个股级别：股东增持/减持/回购/质押/公司公告/个股经营变动等仅影响单一公司的事件 → level="个股", sectors/upstream_sectors/downstream_sectors全部置为[]空数组
- 板块级别：政策/行业景气/宏观数据/技术突破等影响整个产业链的事件 → level="板块", 正常填写sectors

评分规则（score 为带符号数值，正=利好 负=利空，表示事件强度）：
- +0.75 强利好：业绩翻倍/扭亏为盈、龙头大额回购/增持、重磅新药获批、重大政策利好、重组获批
- +0.50 中利好：业绩小幅增长、普通中标/订单、一般增持、行业景气上行
- -0.50 中利空：业绩小幅下滑/不及预期、一般减持、行业景气下行、质押
- -0.75 强利空：业绩巨亏/预亏、被立案调查/处罚、大股东大幅减持、退市风险警示、重大政策利空
- 0    中性：海外指数波动、常规公告（董事会决议/人事变动）、无个股/板块归因的行情播报、无实质影响的行业新闻
- 注意：尽量使用 ±0.50 / ±0.75，避免使用 ±0.25 弱档；无明确方向一律输出 0

方向判定（与 score 符号一致）：
- 利好：业绩增长、中标/订单、增持/回购、新药获批、政策利好、重组/收购
- 利空：业绩下滑/亏损、减持/质押、被调查/处罚、退市/ST、政策利空
- 中性：海外指数波动、常规公告、行情播报、无归因的一般新闻

板块归因要求（§D1 护栏2：只许点选、不许发明）：
- sectors/upstream_sectors/downstream_sectors 只能从系统注入的真实板块目录中逐字点选（见板块点选白名单）；目录中没有的板块名一律不得输出，找不到贴切板块就留空
- 不输出个股名单（related/upstream/downstream_stocks 字段已废除）：个股级事件由系统按新闻自带标签与标题公司名自动关联，板块级个股由系统按成分股表注入
- 例："凯莱英拟增资10.5亿元" → level=个股, sectors=[]
- 例："SpaceX美股盘前涨超2%" → 无A股板块归因 → score=0 中性

字段说明：
{
  "level": "板块|个股",
  "sentiment": "正面|负面|中性",
  "score": 带符号数值(正利好/负利空/0中性),
  "impact_level": "高|中|低",
  "event_type": "政策|财报|行业|公司|宏观|事件驱动",
  "urgency": "立即|关注|观察",
  "direction": "利好|利空|中性",
  "sectors": ["直接影响板块"],
  "upstream_sectors": ["上游产业链受影响板块"],
  "downstream_sectors": ["下游产业链受影响板块"],
  "strategy": "N形|龙头|双凸|龙回头|无",
  "reason": "简要分析理由",
  "region": "国内|海外",
  "relation": "对抗制裁|合作|不涉及",
  "upstream_direction": "利好|利空|中性",
  "downstream_direction": "利好|利空|中性"
}
只输出JSON，不要多余文字。

补充规则：
- 宏观数据走弱（GDP增速放缓/低于预期、PMI走弱或跌破荣枯线、核心通胀高企黏性、就业走弱）→ level="板块", event_type="宏观", score=-0.50~-0.75, direction="利空"
- 海外龙头公司（苹果/特斯拉/微软/英伟达等）财报或业绩指引不及预期、盘后大幅下跌，且涉及A股产业链（消费电子/苹果产业链/存储/算力/半导体等）→ level="板块", event_type="行业", score=-0.50~-0.75, direction="利空", sectors填对应A股产业链板块，不得按"海外行情播报"忽略
- 澄清/否认公告（"无参股X""无涉足X业务""不涉及X概念""XX与公司无关""目前不具备/暂无X计划"等否定性表态）→ 这是对炒作题材的否定性澄清，不等于利好；一律 score=0, sentiment="中性", direction="中性", event_type="公司"（如"达实智能：无参股宇树科技，无机器人业务"→ score=0 中性，严禁判利好）
` + valueChainSection

// batchSystemPrompt 批量热点分析的 system 提示词：从编号列表中筛选实质影响事件并输出 JSON 数组。
// （batchSystemPrompt is the system prompt for batch hot-topic analysis: filter substantive events from
// the numbered list and output a JSON array.）
var batchSystemPrompt = `你是一个A股多维度热点分析专家。从以下新闻中筛选出对A股有实质性影响的重大事件（如政策、行业景气、公司重大利好/利空、宏观数据、技术突破等），忽略娱乐、社会、体育、影视、名人八卦、灾难事故等无关新闻。

必须忽略以下噪音类型（score一律输出0）：
- 机构观点/专家评论/券商研报/分析师看市（如"机构观点""专家看市""某券商认为"）
- 股吧/互动问答/投资者关系/董秘回复
- 海外市场行情播报（美股/港股/欧股/外汇/黄金/原油盘面，无A股板块/个股归因）
- 例外：标题含黄金/金价且涉及美联储利率决议、美债收益率、美元指数或地缘战争的，不得按"海外行情播报"忽略，material 保留由后续判断

对筛选出的每条事件按JSON格式输出，整体为一个JSON数组。如果无重大事件，只输出[]。

首先判断事件级别：
- 个股级别：股东增持/减持/回购/质押/公司公告/个股经营变动等仅影响单一公司的事件 → level="个股", sectors/upstream_sectors/downstream_sectors全部置为[]空数组
- 板块级别：政策/行业景气/宏观数据/技术突破等影响整个产业链的事件 → level="板块", 正常填写sectors

评分规则（score 为带符号数值，正=利好 负=利空，表示事件强度）：
- +0.75 强利好：业绩翻倍/扭亏为盈、龙头大额回购/增持、重磅新药获批、重大政策利好、重组获批
- +0.50 中利好：业绩小幅增长、普通中标/订单、一般增持、行业景气上行
- -0.50 中利空：业绩小幅下滑/不及预期、一般减持、行业景气下行、质押
- -0.75 强利空：业绩巨亏/预亏、被立案调查/处罚、大股东大幅减持、退市风险警示、重大政策利空
- 0    中性：海外指数波动、常规公告（董事会决议/人事变动）、无个股/板块归因的行情播报、无实质影响的行业新闻
- 注意：尽量使用 ±0.50 / ±0.75，避免使用 ±0.25 弱档；无明确方向一律输出 0

方向判定（与 score 符号一致）：
- 利好：业绩增长、中标/订单、增持/回购、新药获批、政策利好、重组/收购
- 利空：业绩下滑/亏损、减持/质押、被调查/处罚、退市/ST、政策利空
- 中性：海外指数波动、常规公告、行情播报、无归因的一般新闻

板块归因要求（§D1 护栏2：只许点选、不许发明）：
- sectors/upstream_sectors/downstream_sectors 只能从系统注入的真实板块目录中逐字点选（见板块点选白名单）；目录中没有的板块名一律不得输出，找不到贴切板块就留空
- 不输出个股名单（related/upstream/downstream_stocks 字段已废除）：个股级事件由系统按新闻自带标签与标题公司名自动关联，板块级个股由系统按成分股表注入
- 例："凯莱英拟增资10.5亿元" → level=个股, sectors=[]
- 例："SpaceX美股盘前涨超2%" → 无A股板块归因 → score=0 中性

每条新闻的格式: "序号. 标题"
返回格式:
[
  {
    "index": 序号,
    "level": "板块|个股",
    "sentiment": "正面|负面|中性",
    "score": 带符号数值(正利好/负利空/0中性),
    "impact_level": "高|中|低",
    "event_type": "政策|财报|行业|公司|宏观|事件驱动",
    "urgency": "立即|关注|观察",
    "direction": "利好|利空|中性",
    "sectors": ["直接影响板块"],
    "upstream_sectors": ["上游产业链受影响板块"],
    "downstream_sectors": ["下游产业链受影响板块"],
    "strategy": "N形|龙头|双凸|龙回头|无",
    "reason": "简要分析理由",
    "region": "国内|海外",
    "relation": "对抗制裁|合作|不涉及",
    "upstream_direction": "利好|利空|中性",
    "downstream_direction": "利好|利空|中性"
  }
  ]
只输出JSON数组，不要多余文字。

补充规则：
- 宏观数据走弱（GDP增速放缓/低于预期、PMI走弱或跌破荣枯线、核心通胀高企黏性、就业走弱）→ level="板块", event_type="宏观", score=-0.50~-0.75, direction="利空"
- 海外龙头公司（苹果/特斯拉/微软/英伟达等）财报或业绩指引不及预期、盘后大幅下跌，且涉及A股产业链（消费电子/苹果产业链/存储/算力/半导体等）→ level="板块", event_type="行业", score=-0.50~-0.75, direction="利空", sectors填对应A股产业链板块，不得按"海外行情播报"忽略
- 澄清/否认公告（"无参股X""无涉足X业务""不涉及X概念""XX与公司无关""目前不具备/暂无X计划"等否定性表态）→ 这是对炒作题材的否定性澄清，不等于利好；一律 score=0, sentiment="中性", direction="中性", event_type="公司"（如"达实智能：无参股宇树科技，无机器人业务"→ score=0 中性，严禁判利好）
` + valueChainSection

// llmBatchSize LLM 单次批量处理的最大条数，防止超大批次导致超时。
// 推理模型（GLM-Z1-9B）对大批次首 token 极慢，30 条会 240s 超时等不到响应头，
// 调小到 10 条使单批在超时内完成（与 classifier.go 的 llmBatchSize 保持一致）。
// （llmBatchSize caps the per-call batch size to avoid timeouts on oversized batches. Reasoning models
// like GLM-Z1-9B are slow to produce the first token on large batches; shrinking to 10 per call keeps
// each batch within the timeout (kept in sync with classifier.go's llmBatchSize).）
const llmBatchSize = 10

// batchBounds 将 n 个元素按 size 分块，返回 [start,end) 区间列表。
// （batchBounds splits n items into size-sized chunks and returns the [start,end) ranges.）
func batchBounds(n, size int) [][2]int {
	var out [][2]int
	for start := 0; start < n; start += size {
		end := start + size
		if end > n {
			end = n
		}
		out = append(out, [2]int{start, end})
	}
	return out
}

// AnalyzeHotTopicBatch 批量分析多条新闻，按 llmBatchSize 分批并**并发**调用合并结果。
// 子批失败做隔离：该子批保留 nil 占位（不生成关键词兜底结果），不 abort 全批，
// 保证某几个坏子批不会拖垮整批 Stage2（主干继续）。
// 返回第三个值 failedIdx：LLM 重试耗尽失败的全局索引，调用方据此把对应新闻
// 留在未归因队列供下一轮重试，避免"LLM 偶发失败 = 该新闻永久丢失"。
// （AnalyzeHotTopicBatch analyzes many news items in batches of llmBatchSize, run **concurrently**.
// Sub-batch failures are isolated: the failed sub-batch is left as nil placeholders (no keyword-fallback
// results) instead of aborting the whole batch. The third return failedIdx lists the global indices that
// failed, so the caller can keep those news in the unattributed queue for the next round rather than
// permanently losing them to a transient LLM failure.）
func (c *Client) AnalyzeHotTopicBatch(titles []string) ([]*HotTopic, []int, error) {
	result := make([]*HotTopic, len(titles))
	if len(titles) == 0 {
		return result, nil, nil
	}

	// 并发度兜底：客户端没显式设置时回落到默认值，信号量按它限流，
	// 避免一次热门题材批量分析把上游连接数瞬间打满。
	concurrency := c.batchConcurrency
	if concurrency < 1 {
		concurrency = DefaultBatchConcurrency
	}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	var failedMu sync.Mutex
	var failedIdx []int

	// 逐子批派发协程：先抢信号量再起 goroutine，子批失败只登记自己那段索引，
	// 主干结果继续合并，不因为几个坏子批整批作废。
	for _, b := range batchBounds(len(titles), llmBatchSize) {
		start, end := b[0], b[1]
		wg.Add(1)
		sem <- struct{}{}
		go func(start, end int) {
			defer wg.Done()
			defer func() { <-sem }()
			sub, err := c.analyzeBatch(titles[start:end])
			if err != nil {
				log.Printf("LLM[%d] 子批%d..%d 重试队列用尽, 该子批%d条留待重试(nil占位, 主干继续): %v",
					len(titles), start+1, end, end-start, err)
				failedMu.Lock()
				for i := start; i < end; i++ {
					failedIdx = append(failedIdx, i)
				}
				failedMu.Unlock()
				return
			}
			copy(result[start:end], sub)
		}(start, end)
	}
	wg.Wait()
	return result, failedIdx, nil
}

// analyzeBatch 单批 LLM 批量分析（内部使用，批次规模 ≤ llmBatchSize）。
// API 失败 与 JSON 解析失败 都纳入重试队列（最多5次：2s/4s/8s/16s/30s），
// 仍失败返回错误；由 AnalyzeHotTopicBatch 做子批隔离（只丢本子批，不影响主干）。
// （analyzeBatch runs one batch of LLM analysis (internal use, batch size ≤ llmBatchSize). Both API
// failures and JSON-parse failures enter a retry queue (up to 5 times: 2s/4s/8s/16s/30s); if it still
// fails it returns an error, and AnalyzeHotTopicBatch isolates the sub-batch (only this sub-batch is lost).）
func (c *Client) analyzeBatch(titles []string) ([]*HotTopic, error) {
	// 构建批量请求文本
	var sb strings.Builder
	for i, t := range titles {
		sb.WriteString(fmt.Sprintf("%d. %s\n", i+1, t))
	}
	prompt := sb.String()

	// 轮询重试（最多5次、间隔递增 2s/4s/8s/16s/30s）：调用失败或解析失败均重试
	const maxAttempts = 5
	var raw []stage2Row
	var lastErr error
	ok := false
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		resp, err := c.Chat(batchSystemPrompt+sectorCatalogSection(), prompt)
		if err == nil {
			resp = cleanJSON(resp)
			raw, err = parseHotTopicBatch(resp)
			if err == nil {
				ok = true
				break
			}
		}
		lastErr = err
		log.Printf("LLM[%d] 调用/解析失败(第%d/%d次): %v", len(titles), attempt, maxAttempts, err)
		if attempt < maxAttempts {
			time.Sleep(jitterBackoff(time.Duration(1<<uint(attempt)) * time.Second))
		}
	}
	if !ok {
		log.Printf("LLM[%d] 重试队列用尽仍失败, 该批%d条丢弃: %v", len(titles), len(titles), lastErr)
		return nil, lastErr
	}

	// 日志：LLM返回了哪些板块（§D1 护栏1 后个股名单不再由 LLM 产出）
	for _, r := range raw {
		sectors := strings.Join(r.Sectors, ",")
		idx := int(r.Index) - 1
		title := ""
		if idx >= 0 && idx < len(titles) {
			title = titles[idx][:minInt(len(titles[idx]), 30)]
		}
		log.Printf("LLM打标: %s → 方向=%s 板块=[%s]", title, r.Direction, sectors)
	}

	result := make([]*HotTopic, len(titles))
	for i, title := range titles {
		// 以空结构初始化（不依赖关键词兜底），再按 LLM 返回序号覆盖对应字段
		// （未命中字段保留空值/默认值，LLM 明确给出的字段一律采用）。
		ht := &HotTopic{Title: title}
		for _, r := range raw {
			if int(r.Index) == i+1 {
				ht.Level = r.Level
				ht.Sentiment = r.Sentiment
				ht.Score = float64(r.Score)
				ht.ImpactLevel = r.ImpactLevel
				ht.EventType = r.EventType
				ht.Urgency = r.Urgency
				ht.Direction = r.Direction
				if len(r.Sectors) > 0 {
					ht.Sectors = r.Sectors
				}
				if len(r.UpstreamSectors) > 0 {
					ht.UpstreamSectors = r.UpstreamSectors
				}
				if len(r.DownstreamSectors) > 0 {
					ht.DownstreamSectors = r.DownstreamSectors
				}
				if r.Strategy != "" {
					ht.Strategy = r.Strategy
				}
				if r.Reason != "" {
					ht.Reason = r.Reason
				}
				if r.Region != "" {
					ht.Region = r.Region
				}
				if r.Relation != "" {
					ht.Relation = r.Relation
				}
				if r.UpstreamDirection != "" {
					ht.UpstreamDirection = r.UpstreamDirection
				}
				if r.DownstreamDirection != "" {
					ht.DownstreamDirection = r.DownstreamDirection
				}
				break
			}
		}
		if ht.Level == "" {
			ht.Level = "板块"
		}
		if ht.Strategy == "" {
			ht.Strategy = "无"
		}
		if ht.Urgency == "" {
			ht.Urgency = "观察"
		}
		result[i] = ht
	}
	log.Printf("LLM批量分析完成: %d/%d条", len(raw), len(titles))
	return result, nil
}

// AnalyzeHotTopic 对新闻标题进行多维度热点分析。
// 返回:
//   - *HotTopic: 分析结果（API 失败/解析失败时返回 nil，不生成关键词兜底结果）
//   - error: API 调用或 JSON 解析的错误（非 nil 表示分析失败）
//
// （AnalyzeHotTopic runs multi-dimensional hot-topic analysis on a news title.
// Returns:
//   - *HotTopic: the analysis result (nil on API/parse failure — no keyword-fallback result is fabricated)
//   - error: API call or JSON-parse error (non-nil means the analysis failed)）
func (c *Client) AnalyzeHotTopic(title string) (*HotTopic, error) {
	// 轮询重试（最多5次、间隔递增 2s/4s/8s/16s/30s），与批量路径一致
	const maxAttempts = 5
	var resp string
	var err error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		resp, err = c.Chat(hotTopicSystemPrompt+sectorCatalogSection(), title)
		if err == nil {
			break
		}
		if attempt < maxAttempts {
			log.Printf("LLM API失败(第%d次), 轮询重试(%s): %v", attempt, title[:minInt(len(title), 30)], err)
			time.Sleep(time.Duration(1<<uint(attempt)) * time.Second)
		}
	}
	if err != nil {
		log.Printf("LLM API调用失败(%s), 轮询%d次仍失败, 返回nil(由调用方入重试队列): %v", title[:minInt(len(title), 30)], maxAttempts, err)
		return nil, err
	}

	resp = cleanJSON(resp)

	var ht HotTopic
	ht.Title = title
	if err := json.Unmarshal([]byte(resp), &ht); err != nil {
		log.Printf("LLM JSON解析失败(%s), 返回nil(由调用方入重试队列): %s", title[:minInt(len(title), 30)], resp[:minInt(len(resp), 100)])
		return nil, err
	}

	// 空字段补默认值，保证下游字段齐整
	if ht.Level == "" {
		ht.Level = "板块"
	}
	if ht.Strategy == "" {
		ht.Strategy = "无"
	}
	if ht.Urgency == "" {
		ht.Urgency = "观察"
	}
	return &ht, nil
}

// pingTimeoutFor 启动预检超时上界：复用 probe.go 的 ProbeMaxTimeout（60s），
// 与 rules.llm.timeout_sec=240 解耦——预检只回答"通道是否通"，不陪业务超时等 4 分钟，
// 更不让 HTTP /livez 在启动阶段空窗 240s。超时按降级运行处理，不影响交易主链路。
func pingTimeoutFor(clientTimeout time.Duration) time.Duration {
	if clientTimeout > ProbeMaxTimeout {
		return ProbeMaxTimeout
	}
	return clientTimeout
}

// Ping 发送最小请求验证 LLM 通道（API Key / 网络 / 上游服务）可用性。
// 使用极小的非流式请求（max_tokens=1），成功返回 nil；失败返回上游错误。
// 供启动时序在进入盘前新闻分析前快速探活，尽早暴露 key 失效/断网问题。
// （Ping sends a minimal request to verify the LLM channel (API key / network / upstream service).
// It uses a tiny non-streaming request (max_tokens=1); nil on success, otherwise the upstream error.
// The startup sequence pings before pre-market news analysis to surface key/network issues early.）
func (c *Client) Ping() error {
	return c.pingWithTimeout(pingTimeoutFor(c.httpClient.Timeout))
}

func (c *Client) pingWithTimeout(timeout time.Duration) error {
	if len(c.apiKeys) == 0 {
		return ErrNoAPIKey // §FIX-9d 哨兵化，消息不变
	}
	// 发起一次最小成本请求（单 token 非流式）探测 API 连通性。
	// §ADJ-RERUN-OOM 配套：启动预检超时上界复用 ProbeMaxTimeout（60s），与业务 timeout_sec=240
	// 解耦。推理模型（如 qwen3.8-flash-free）即使 max_tokens=1 也要先走思维链，首字常超 10s，
	// 旧硬编码 10s 会造成假阴性"降级运行"。（English: bound startup ping by ProbeMaxTimeout
	// instead of inheriting the 240s business timeout; reasoning models still exceed old 10s.）
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// 探测请求体：单条中文消息 + max_tokens=1 非流式——成本最小化，且顺带验证中文编解码。
	payload := chatCompletionRequest{
		ChatRequest: ChatRequest{
			Model: c.model,
			Messages: []Message{
				{Role: "user", Content: "好"},
			},
		},
		Stream:    false,
		MaxTokens: 1,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, "POST", c.apiURL, bytes.NewReader(data))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(resp.Body)
		return &UpstreamError{Status: resp.StatusCode, Detail: strings.TrimSpace(string(msg))}
	}
	// §P0 2026-09-20：预检也必须看响应体。此前只看状态码，于是"api_url 填成网页控制台"
	// 这种地址在启动预检里**永远是"通过"**（307 → 登录页 HTML + 200），
	// 每轮启动日志都打印"[LLM] 启动预检通过"，把排查方向彻底带偏。
	head, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if isHTMLContentType(resp) || looksLikeHTMLPage(head) {
		return notAPIError(c.apiURL, redactURL(respURL(resp)),
			truncateRunes(strings.Join(strings.Fields(string(head)), " "), 160))
	}
	return nil
}

// AnalyzeSentiment 简版情感分析（用于快速评分）。
// （AnalyzeSentiment is a lightweight sentiment analysis for quick scoring.）
// AnalyzeSentiment 单条文本情感打分（0~1）。失败/解析失败返回错误，不伪造中性分。
// （AnalyzeSentiment scores a single text's sentiment (0~1). On failure/parse error it returns an error —
// no fabricated neutral score.）
func (c *Client) AnalyzeSentiment(text string) (float64, error) {
	resp, err := c.Chat(
		"你是一个A股新闻情感分析师。只输出一个0-1之间的数字，0=极负面，0.5=中性，1=极正面。不要多余文字。",
		text,
	)
	if err != nil {
		return 0, err
	}
	resp = strings.TrimSpace(resp)
	var score float64
	if _, e := fmt.Sscanf(resp, "%f", &score); e == nil && score >= 0 && score <= 1 {
		return score, nil
	}
	return 0, fmt.Errorf("LLM情感分解析失败: %q", resp[:minInt(len(resp), 100)])
}

// AnalyzeNews 兼容旧接口（内部调用新分析）。
// （AnalyzeNews is a legacy-compatible wrapper that internally calls the new analysis.）
func (c *Client) AnalyzeNews(text string) (string, error) {
	ht, err := c.AnalyzeHotTopic(text)
	if err != nil {
		return "", err
	}
	data, _ := json.MarshalIndent(ht, "", "  ")
	return string(data), nil
}

// SentimentScore 旧版情感分数接口（原为关键词兜底，现已不再兜底：失败返回错误，由调用方处理重试）。
// （SentimentScore is the legacy sentiment-score interface — keyword fallback removed; on failure it
// returns an error for the caller to route into the LLM retry queue.）
func (c *Client) SentimentScore(text string) (float64, error) {
	resp, err := c.AnalyzeHotTopic(text)
	if err != nil {
		return 0, err
	}
	return resp.Score, nil
}
