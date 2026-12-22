// llm_parse.go：自 llm.go 拆出的同包文件（B-01 巨型文件治理，2026-12-22；仅代码移动，不改语义）。
package llm

import (
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"strconv"

	"strings"
)

// cleanJSON 清理 LLM 返回的原始文本，使其能被 json.Unmarshal 正确解析。
// 1. 去掉 markdown 代码块（```json / ```）——很多 LLM 会用代码块包裹结构化输出。
// 2. 提取 JSON 数组边界（第一个 [ 到最后一个 ]）——有些推理模型（如 GLM-Z1）会在 JSON 前输出思考/推理过程文本。
// 3. 移除尾部多余的 . , ; 等非法字符——部分模型在 JSON 结尾后随手加上了句号或逗号。
// 注意：单条分析会正常解析，批量分析也会从整体中正确截取数组部分。
// （cleanJSON sanitizes the raw LLM output so json.Unmarshal can parse it: (1) strips markdown code
// fences, (2) extracts the JSON array bounds (first [ to last ]) to drop stray reasoning text some
// reasoning models emit before the JSON, and (3) trims trailing illegal chars like . , ; .）
func cleanJSON(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	s = strings.TrimSpace(s)
	// 提取 JSON 主体：LLM 可能输出单个对象（HotTopic）或数组（D1 评分等）。
	// 按首字符区分：'{' 提取首个 { 到末尾 } 之间；'[' 提取首个 [ 到末尾 ] 之间。
	// 若对象内嵌数组（如 "sectors":["机器人"]）时按第一个 [ 截取会把对象前半截切掉，
	// 故必须按最外层括号类型提取。
	// English: extract the JSON body — LLM may emit a single object (HotTopic) or an array
	// (D1 scoring etc.). Use the first non-space char to choose delimiters: '{' → first { to last };
	// '[' → first [ to last ]. Slicing at the first '[' would cut off an object whose fields hold
	// arrays (e.g. "sectors":["机器人"]), so we must match the outermost bracket kind.
	if start := strings.IndexAny(s, "{["); start >= 0 {
		open := s[start]
		close := byte('}')
		if open == '[' {
			close = ']'
		}
		if end := strings.LastIndexByte(s, close); end > start {
			s = s[start : end+1]
		}
	}
	// 移除尾部的非法字符（如句号、逗号）只保留 JSON 部分
	s = strings.TrimRight(s, ".,; ")
	// 清理非法 '+' 前缀数值：部分小模型输出 "score": +0.75 或 "score": 0.5（裸 + 号），
	// JSON 数字不允许 '+' 前缀，这里把冒号/逗号/左括号后的 '+' 剥掉（不影响字符串内的 '+'）。
	s = plusNumberRe.ReplaceAllString(s, "$1 ")
	// 转义字符串值中的换行符（JSON 不允许字符串内未转义的 \n）
	// 并清理非法转义：9B 推理模型常在字符串里输出 \( \) 等非法 JSON 转义，
	// 遇到反斜杠后跟非合法转义集（" \ / b f n r t u）的字符时，丢弃反斜杠保留原字符。
	var buf strings.Builder
	inStr := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '\\' && i+1 < len(s) {
			next := s[i+1]
			if !isValidJSONEscape(next) {
				// 非法转义（如 \( \））→ 只保留原字符，丢弃反斜杠
				buf.WriteByte(next)
				i++
				continue
			}
			// 合法转义（\" \\ \/ \b \f \n \r \t \u）→ 原样保留，跳过下一字节
			// 转义的引号不切换 inStr 状态（\" 不会被视为字符串结束符）
			buf.WriteByte(ch)
			buf.WriteByte(next)
			i++
			continue
		}
		if ch == '"' {
			inStr = !inStr
			buf.WriteByte(ch)
			continue
		}
		if inStr && (ch == '\n' || ch == '\r') {
			buf.WriteString("\\n")
		} else {
			buf.WriteByte(ch)
		}
	}
	return buf.String()
}

// isValidJSONEscape 判断字节是否为合法 JSON 转义字符（反斜杠后的有效转义序列首字符）。
// （isValidJSONEscape reports whether b is the leading char of a valid JSON escape sequence.）
func isValidJSONEscape(b byte) bool {
	switch b {
	case '"', '\\', '/', 'b', 'f', 'n', 'r', 't', 'u':
		return true
	}
	return false
}

// plusNumberRe 匹配冒号/逗号/左括号后的 '+' 前缀（数值位置），用于剥离非法 '+'。
// （plusNumberRe matches a '+' prefix after a colon/comma/left bracket (number positions) to strip illegal '+'.）
var plusNumberRe = regexp.MustCompile(`([:,\[])\s*\+`)

// stage2Row Stage2 批量返回的单行（容错：index 兼容字符串）。
// （stage2Row is one row of the Stage2 batch response (fault-tolerant: index also accepts strings).）
type stage2Row struct {
	// 序号
	Index flexInt `json:"index"`
	// 事件级别（个股/板块/行业/宏观）
	Level string `json:"level"`
	// 情绪（正面/负面/中性）
	Sentiment string `json:"sentiment"`
	// 置信/影响分
	Score flexibleFloat `json:"score"`
	// 影响级别（高/中/低）
	ImpactLevel string `json:"impact_level"`
	// 事件类型
	EventType string `json:"event_type"`
	// 紧迫度
	Urgency string `json:"urgency"`
	// 方向（利好/利空）
	Direction string `json:"direction"`
	// 相关板块
	Sectors []string `json:"sectors"`
	// 上游板块
	UpstreamSectors []string `json:"upstream_sectors"`
	// 下游板块
	DownstreamSectors []string `json:"downstream_sectors"`
	// §D1 护栏1：related/upstream/downstream_stocks 已从解析层删除——
	// 即使存量模型照旧吐出这三键也直接丢弃（物理不透传，防旧习惯复活自由归因）。
	// 策略建议
	Strategy string `json:"strategy"`
	// 归因理由
	Reason string `json:"reason"`
	// 地域（国内/海外）
	Region string `json:"region"`
	// 关联关系
	Relation string `json:"relation"`
	// 上游方向
	UpstreamDirection string `json:"upstream_direction"`
	// 下游方向
	DownstreamDirection string `json:"downstream_direction"`
}

// flexInt 兼容 JSON 中整数为数字或字符串（1 / "1"）的解析。
// （flexInt parses integers that may be numbers or strings in JSON (1 / "1").）
type flexInt int

// UnmarshalJSON 实现 json.Unmarshaler：数字或字符串（允许 + 前缀/空白）都能解析。
// （UnmarshalJSON implements json.Unmarshaler, accepting numbers or quoted-strings; parsed to int,
// defaulting to 0 on parse failure.）
func (f *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(strings.Trim(string(b), `"`))
	if s == "" {
		*f = 0
		return nil
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		*f = 0
	}
	*f = flexInt(v)
	return nil
}

// parseHotTopicBatch 两段式解析 Stage2 批量响应：整体数组解析失败 → 逐对象扫描抢救。
// 单坏对象只丢该条；整体+逐对象都抢救不出才返回错误（触发重试队列）。
// （parseHotTopicBatch parses the Stage2 batch response in two passes: a whole-array parse, then a
// per-object salvage scan if that fails. A single bad object only drops that item; an error is returned
// only if both passes fail (triggering the retry queue).）
func parseHotTopicBatch(resp string) ([]stage2Row, error) {
	var raw []stage2Row
	if err := json.Unmarshal([]byte(resp), &raw); err == nil {
		return raw, nil
	}
	var out []stage2Row
	for _, obj := range extractObjects(resp) {
		obj = strings.ReplaceAll(obj, `':''`, `":"`)
		obj = llmTrailingJunkRe.ReplaceAllString(obj, `"$1`)
		obj = llmEmptyValueRe.ReplaceAllString(obj, `$1""`)
		var one stage2Row
		if err := json.Unmarshal([]byte(obj), &one); err == nil {
			out = append(out, one)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("批次JSON整体解析失败且逐对象抢救无效")
	}
	log.Printf("LLM[%d] 整体解析失败, 逐对象抢救成功 %d 条", len(out), len(out))
	return out, nil
}

// extractObjects 用花括号配对扫描提取字符串中所有独立 JSON 对象 `{...}`（含嵌套、无视排版）。
// （extractObjects scans the string with brace-pair matching to extract every standalone JSON object
// `{...}` (including nested ones, ignoring whitespace/layout).）
func extractObjects(s string) []string {
	var objs []string
	start := -1
	depth := 0
	inStr := false
	esc := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if esc {
			esc = false
			continue
		}
		if c == '\\' {
			esc = true
			continue
		}
		if c == '"' {
			inStr = !inStr
			continue
		}
		if inStr {
			continue
		}
		switch c {
		case '{':
			if depth == 0 {
				start = i
			}
			depth++
		case '}':
			depth--
			if depth == 0 && start >= 0 {
				objs = append(objs, s[start:i+1])
				start = -1
			}
		}
	}
	return objs
}

// llmEmptyValueRe / llmTrailingJunkRe 与 newsagent 的修复规则同源，修复模型畸形输出。
// （llmEmptyValueRe / llmTrailingJunkRe share their origin with newsagent's fix rules for malformed model output.）
var llmEmptyValueRe = regexp.MustCompile(`("(?:[^"\\]|\\.)*"\s*:)\s*[}\]]`)
var llmTrailingJunkRe = regexp.MustCompile(`"\s*[\)']+\s*([,}\]]|$)`)

// flexibleFloat 兼容 JSON 中字段为数字或字符串（如 "0.75" / "+0.75"）的浮点解析。
// 部分小模型会把数值输出成带符号字符串，导致标准 json.Unmarshal 失败，这里做容错。
// （flexibleFloat parses floats that may be numbers or strings in JSON (e.g. "0.75" / "+0.75"). Some
// small models emit signed string numbers, failing standard json.Unmarshal; this adds tolerance.）
type flexibleFloat float64

// UnmarshalJSON 实现 json.Unmarshaler：数字或字符串（允许 + 前缀/空白）都能解析。
// （UnmarshalJSON implements json.Unmarshaler, accepting numbers or strings (allowing a + prefix/whitespace).）
func (f *flexibleFloat) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(strings.Trim(string(b), `"`))
	if s == "" {
		*f = 0
		return nil
	}
	s = strings.TrimPrefix(s, "+")
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		// 解析失败时按 0 处理，避免整批 JSON 因单个坏值被丢弃
		*f = 0
		return nil
	}
	*f = flexibleFloat(v)
	return nil
}

// minInt 返回两个整数中的较小值（用于截断日志输出长度）。
// （minInt returns the smaller of two ints (used to truncate log output length).）
func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// SectorTag 解析后的板块标签，含置信度权重。
// （SectorTag is a parsed sector tag with a confidence weight.）
type SectorTag struct {
	// 板块名
	Name string
	// 置信度 0~1（无后缀时=1.0）
	Confidence float64
}

// ParseSectors 解析 LLM 返回的 sectors 列表。
// 格式1: "固态电池" → {Name:"固态电池", Confidence:1.0}
// 格式2: "固态电池(0.8)" → {Name:"固态电池", Confidence:0.8}
// 复合: "半导体(1.0)/芯片(0.7)" → split后分别解析
// （ParseSectors parses the sectors list returned by the LLM. Format 1: "固态电池" → Confidence 1.0;
// format 2: "固态电池(0.8)" → Confidence 0.8; compound "半导体(1.0)/芯片(0.7)" → split and parse each.）
func ParseSectors(sectors []string) []SectorTag {
	var result []SectorTag
	re := regexp.MustCompile(`^(.+?)\(([\d.]+)\)$`)
	for _, s := range sectors {
		// 兼容 "/" 分隔的复合格式，逐段解析
		for _, part := range strings.Split(s, "/") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			st := SectorTag{Name: part, Confidence: 1.0}
			// 形如 "固态电池(0.8)" 时提取名称与置信度，解析失败回退默认 1.0
			if m := re.FindStringSubmatch(part); len(m) == 3 {
				st.Name = strings.TrimSpace(m[1])
				if f, err := fmt.Sscanf(m[2], "%f", &st.Confidence); err != nil || f != 1 {
					st.Confidence = 1.0
				}
				// 置信度钳制到 [0,1]
				if st.Confidence > 1 {
					st.Confidence = 1
				}
				if st.Confidence < 0 {
					st.Confidence = 0
				}
			}
			result = append(result, st)
		}
	}
	return result
}

// StockCodeMap 股票名称→代码硬编码映射。
// 不依赖 LLM prompt 格式，纯后处理。
// （StockCodeMap is the hardcoded stock-name-to-code mapping, independent of the LLM prompt format—pure post-processing.）
var StockCodeMap = map[string]string{
	// 半导体/芯片
	"中芯国际": "688981.SH", "北方华创": "002371.SZ", "韦尔股份": "603501.SH",
	"南大光电": "300346.SZ", "中微公司": "688012.SH", "中微半导体": "688012.SH",
	"华大九天": "301269.SZ", "长电科技": "600584.SH", "兆易创新": "603986.SH",
	"卓胜微": "300782.SZ", "紫光国微": "002049.SZ", "三安光电": "600703.SH",
	"士兰微": "600460.SH", "华虹公司": "688347.SH",
	// AI/算力
	"科大讯飞": "002230.SZ", "寒武纪": "688256.SH", "浪潮信息": "000977.SZ",
	"中科曙光": "603019.SH", "海光信息": "688041.SH", "中际旭创": "300308.SZ",
	"新易盛": "300502.SZ", "天孚通信": "300394.SZ", "工业富联": "601138.SH",
	// 消费电子
	"歌尔股份": "002241.SZ", "立讯精密": "002475.SZ", "京东方A": "000725.SZ",
	"TCL科技": "000100.SZ", "传音控股": "688036.SH",
	// 金融
	"平安银行": "000001.SZ", "工商银行": "601398.SH", "建设银行": "601939.SH",
	"招商银行": "600036.SH", "中国平安": "601318.SH", "中国人寿": "601628.SH",
	"东方财富": "300059.SZ", "中信证券": "600030.SH", "华泰证券": "601688.SH",
	"同花顺": "300033.SZ", "中国银行": "601988.SH", "农业银行": "601288.SH",
	// 新能源/汽车
	"宁德时代": "300750.SZ", "比亚迪": "002594.SZ", "阳光电源": "300274.SZ",
	"隆基绿能": "601012.SH", "赣锋锂业": "002460.SZ", "天齐锂业": "002466.SZ",
	"华友钴业": "600516.SH", "容百科技": "688005.SH", "亿纬锂能": "300014.SZ",
	"恩捷股份": "002812.SZ", "先导智能": "300450.SZ", "长城汽车": "601633.SH",
	"上汽集团": "600104.SH", "赛力斯": "601127.SH", "江淮汽车": "600418.SH",
	"国轩高科": "002074.SZ", "华域汽车": "600741.SH", "宁波华翔": "002048.SZ",
	// 军工
	"航发动力": "600893.SH", "中航沈飞": "600760.SH", "中航西飞": "000768.SZ",
	"中国船舶": "600150.SH", "中航光电": "002179.SZ",
	// 医药
	"恒瑞医药": "600276.SH", "药明康德": "603259.SH", "迈瑞医疗": "300760.SZ",
	"智飞生物": "300122.SZ", "长春高新": "000661.SZ",
	// 白酒/消费
	"贵州茅台": "600519.SH", "五粮液": "000858.SZ", "泸州老窖": "000568.SZ",
	"山西汾酒": "600809.SH", "伊利股份": "600887.SH", "海天味业": "603288.SH",
	"中国中免": "601888.SH",
	// 基建/地产
	"中国建筑": "601668.SH", "中国中铁": "601390.SH", "中国交建": "601800.SH",
	"保利发展": "600048.SH", "万科A": "000002.SZ",
	// 软件/互联网
	"用友网络": "600588.SH", "金山办公": "688111.SH", "恒生电子": "600570.SH",
	"广联达": "002410.SZ",
	// 机器人/自动化/工业母机/人形机器人
	"埃斯顿": "002747.SZ", "汇川技术": "300124.SZ", "绿的谐波": "688017.SH",
	"华工科技": "000988.SZ",
	"三花智控": "002050.SZ", "拓普集团": "601689.SH", "双环传动": "002472.SZ",
	"鸣志电器": "603728.SH", "禾川科技": "688320.SH", "昊志机电": "300503.SZ",
	"中大力德": "002896.SZ", "丰立智能": "301368.SZ", "步科股份": "688160.SH",
	"秦川机床": "000837.SZ", "五洲新春": "603667.SH", "长盛轴承": "300718.SZ",
	// 特斯拉供应链
	"旭升集团": "603305.SH", "岱美股份": "603730.SH", "爱柯迪": "600933.SH",
	// 通信/5G
	"中兴通讯": "000063.SZ", "烽火通信": "600498.SH",
	// 有色/化工
	"紫金矿业": "601899.SH", "洛阳钼业": "603993.SH", "万华化学": "600309.SH",
	"宝钢股份": "600019.SH",
	// 电力/能源
	"长江电力": "600900.SH", "中国核电": "601985.SH", "中国石油": "601857.SH",
	"中国海油": "600938.SH", "中国神华": "601088.SH",
}

// ResolveStocks 将 LLM 返回的 stocks 列表解析为股票代码列表。
// 每元素先按 "/" split 处理复合格式（LLM 常用 "中芯国际/北方华创/韦尔股份"）。
// 解析优先级：硬编码表 > 正则提取 (XXXXXX) > 纯6位数字自动补后缀。
// 返回 (已解析代码列表, 未解析的名称列表)。
// （ResolveStocks parses the stocks list from the LLM into stock codes. Each element is first split by
// "/" to handle compound formats (e.g. "中芯国际/北方华创/韦尔股份"). Priority: hardcoded table >
// regex (XXXXXX) > bare 6-digit code with auto suffix. Returns (resolved codes, unresolved names).）
func ResolveStocks(stocks []string) (codes []string, unresolved []string) {
	re := regexp.MustCompile(`[（(]([A-Za-z0-9]{6})[）)]`)
	seen := make(map[string]bool)
	for _, s := range stocks {
		for _, part := range strings.Split(s, "/") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			// 跳过 LLM 占位符
			if strings.Contains(part, "×") || strings.Contains(part, "×") || strings.Contains(part, "待") || strings.Contains(part, "无") {
				unresolved = append(unresolved, part)
				continue
			}
			// 正则提取 (XXXXXX)
			if m := re.FindStringSubmatch(part); len(m) == 2 {
				code := autoSuffix(m[1])
				if !seen[code] {
					codes = append(codes, code)
					seen[code] = true
				}
				continue
			}
			// 查硬编码表
			if code, ok := StockCodeMap[part]; ok {
				if !seen[code] {
					codes = append(codes, code)
					seen[code] = true
				}
				continue
			}
			// 纯6位数字代码
			if len(part) == 6 && isAlphaNumeric(part) {
				code := autoSuffix(part)
				if !seen[code] {
					codes = append(codes, code)
					seen[code] = true
				}
				continue
			}
			unresolved = append(unresolved, part)
		}
	}
	return
}

// autoSuffix 根据 A 股代码首位数字自动补交易所后缀：
// 6/9 开头→上海(.SH)，0/3/2 开头→深圳(.SZ)，4/8 开头→北交所(.BJ)。
// （autoSuffix appends the exchange suffix by the first digit: 6/9 → .SH, 0/3/2 → .SZ, 4/8 → .BJ.）
func autoSuffix(code string) string {
	if len(code) != 6 {
		return code
	}
	switch code[0] {
	case '6', '9':
		return code + ".SH"
	case '0', '3', '2':
		return code + ".SZ"
	case '4', '8':
		return code + ".BJ"
	}
	return code
}

// isAlphaNumeric 判断字符串是否全部由字母或数字组成。
// （isAlphaNumeric reports whether s consists only of letters and digits.）
func isAlphaNumeric(s string) bool {
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
			return false
		}
	}
	return true
}
