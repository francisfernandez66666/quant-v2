// tushare_adj_shadow.go 第二供应商复权因子影子源（只读）。
//
// §5.12：影子源只用于对账，**绝不写生产 adj_factor / ths_adj_factor**。
// 数据来源（优先级从高到低）：
//  1. 运维落盘的只读归档：$DATA_DIR/raw/shadow/adj_factor/<date>.csv|.parquet
//     （<date> 为 yyyyMMdd 或 yyyy-mm-dd；CSV 列为 ts_code,trade_date,adj_factor）
//  2. 环境变量注入的 Tushare 只读 API 凭据（TUSHARE_TOKEN），仅在归档缺失时按需拉取；
//     凭据绝不进日志/错误串。
//
// 两者都不可用（无归档且无凭据/网络失败）时返回 ErrTushareAdjShadowUnavailable，
// 调用方须把 shadow_status 记为 "unavailable"（不得伪造成 "ok"）。
package data

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/parquet-go/parquet-go"
)

const (
	// TushareAdjShadowProvider 影子 provider 名称（写入 ths_adj_audit_runs.shadow_provider）。
	TushareAdjShadowProvider = "tushare_adj_factor_shadow"
	// TushareTokenEnv 环境变量名（由 /etc/quant.env 注入，不落日志）。
	TushareTokenEnv = "TUSHARE_TOKEN"
	// ShadowAdjDirRel 影子归档相对 DATA_DIR 的路径。
	ShadowAdjDirRel = "raw/shadow/adj_factor"
)

// ErrTushareAdjShadowUnavailable 影子源不可用（无归档、无凭据或网络失败）。
var ErrTushareAdjShadowUnavailable = errors.New("data: tushare adj shadow unavailable")

// ShadowAdjRow 影子复权因子行（只读解析结果）。
type ShadowAdjRow struct {
	TsCode    string
	TradeDate string // yyyyMMdd
	AdjFactor float64
}

// TushareAdjShadow 只读影子源。
type TushareAdjShadow struct {
	DataDir    string
	Token      string
	HTTPClient *http.Client
	// APIEndpoint 仅测试可注入；默认 tushareAPI。
	APIEndpoint string
}

// NewTushareAdjShadow 构造只读影子源；DataDir 为空时仅依赖环境凭据。
// 凭据只从环境变量读取，不做任何日志输出。
func NewTushareAdjShadow(dataDir string) *TushareAdjShadow {
	return &TushareAdjShadow{
		DataDir: dataDir,
		Token:   strings.TrimSpace(os.Getenv(TushareTokenEnv)),
	}
}

// ProviderName 返回影子 provider 名称。
func (p *TushareAdjShadow) ProviderName() string { return TushareAdjShadowProvider }

// shadowDir 返回影子归档目录。
func (p *TushareAdjShadow) shadowDir() string {
	if p == nil || strings.TrimSpace(p.DataDir) == "" {
		return ""
	}
	return filepath.Join(p.DataDir, filepath.FromSlash(ShadowAdjDirRel))
}

// Available 判断影子源在当前配置下是否可能可用（不发起网络请求）：
// 有归档目录内的文件或存在凭据。真正可用性由 Load 的错误判定。
func (p *TushareAdjShadow) Available(from, to string) bool {
	if p == nil {
		return false
	}
	if p.Token != "" {
		return true
	}
	files, _ := p.archiveFiles(from, to)
	return len(files) > 0
}

// archiveFiles 列出 [from,to] 范围内的归档文件。
func (p *TushareAdjShadow) archiveFiles(from, to string) ([]string, error) {
	dir := p.shadowDir()
	if dir == "" {
		return nil, nil
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	fromN := normalizeShadowDate(from)
	toN := normalizeShadowDate(to)
	var out []string
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		ext := strings.ToLower(filepath.Ext(name))
		if ext != ".csv" && ext != ".parquet" {
			continue
		}
		d := normalizeShadowDate(strings.TrimSuffix(name, filepath.Ext(name)))
		if d == "" {
			continue
		}
		if fromN != "" && d < fromN {
			continue
		}
		if toN != "" && d > toN {
			continue
		}
		out = append(out, filepath.Join(dir, name))
	}
	sort.Strings(out)
	return out, nil
}

// Load 只读加载 [from,to] 区间、scope（空=全部）的影子因子行。
// 本地归档优先；无归档时若存在凭据则尝试只读 API；均不可用返回
// ErrTushareAdjShadowUnavailable。任何情况下不写生产表、不落任何文件。
func (p *TushareAdjShadow) Load(from, to string, scope []string) ([]ShadowAdjRow, error) {
	if p == nil {
		return nil, ErrTushareAdjShadowUnavailable
	}
	files, err := p.archiveFiles(from, to)
	if err != nil {
		return nil, fmt.Errorf("%w: read archive dir: %v", ErrTushareAdjShadowUnavailable, err)
	}
	if len(files) > 0 {
		want := make(map[string]bool, len(scope))
		for _, c := range scope {
			want[normalizeShadowCode(c)] = true
		}
		var rows []ShadowAdjRow
		for _, f := range files {
			var part []ShadowAdjRow
			if strings.EqualFold(filepath.Ext(f), ".parquet") {
				part, err = ParseShadowAdjParquet(f)
			} else {
				var fh *os.File
				fh, err = os.Open(f)
				if err == nil {
					part, err = ParseShadowAdjCSV(fh)
					_ = fh.Close()
				}
			}
			if err != nil {
				return nil, fmt.Errorf("%w: parse %s: %v", ErrTushareAdjShadowUnavailable, filepath.Base(f), err)
			}
			for _, r := range part {
				r.TsCode = normalizeShadowCode(r.TsCode)
				r.TradeDate = normalizeShadowDate(r.TradeDate)
				if r.TsCode == "" || r.TradeDate == "" || !isFinitePositive(r.AdjFactor) {
					continue
				}
				if len(want) > 0 && !want[r.TsCode] {
					continue
				}
				if from != "" && r.TradeDate < normalizeShadowDate(from) {
					continue
				}
				if to != "" && r.TradeDate > normalizeShadowDate(to) {
					continue
				}
				rows = append(rows, r)
			}
		}
		if len(rows) > 0 {
			return rows, nil
		}
		// 归档存在但区间无有效行：若没有凭据则按不可用处理（不伪造 ok）。
		if p.Token == "" {
			return nil, ErrTushareAdjShadowUnavailable
		}
	}
	if p.Token == "" {
		return nil, ErrTushareAdjShadowUnavailable
	}
	rows, err := p.fetchAPI(from, to, scope)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTushareAdjShadowUnavailable, err)
	}
	if len(rows) == 0 {
		return nil, ErrTushareAdjShadowUnavailable
	}
	return rows, nil
}

// fetchAPI 只读调用 Tushare adj_factor 接口（POST，token 仅在 body）。
func (p *TushareAdjShadow) fetchAPI(from, to string, scope []string) ([]ShadowAdjRow, error) {
	endpoint := p.APIEndpoint
	if endpoint == "" {
		endpoint = tushareAPI
	}
	client := p.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	query := func(params map[string]string) ([]ShadowAdjRow, error) {
		payload := map[string]any{
			"api_name": "adj_factor",
			"token":    p.Token,
			"params":   params,
			"fields":   "ts_code,trade_date,adj_factor",
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(string(body)))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("http request failed")
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, fmt.Errorf("read response failed")
		}
		var tr tushareResponse
		if err := json.Unmarshal(raw, &tr); err != nil {
			return nil, fmt.Errorf("invalid response")
		}
		if tr.Code != 0 {
			// 不回显上游 msg（可能包含用户信息）；只给业务错误码。
			return nil, fmt.Errorf("tushare adj_factor failed code=%d", tr.Code)
		}
		idx := map[string]int{}
		for i, f := range tr.Data.Fields {
			idx[strings.ToLower(f)] = i
		}
		out := make([]ShadowAdjRow, 0, len(tr.Data.Items))
		for _, item := range tr.Data.Items {
			get := func(col string) string {
				i, ok := idx[col]
				if !ok || i >= len(item) || item[i] == nil {
					return ""
				}
				switch v := item[i].(type) {
				case string:
					return v
				case json.Number:
					return v.String()
				default:
					return fmt.Sprintf("%v", v)
				}
			}
			f, _ := strconv.ParseFloat(strings.TrimSpace(get("adj_factor")), 64)
			r := ShadowAdjRow{
				TsCode:    normalizeShadowCode(get("ts_code")),
				TradeDate: normalizeShadowDate(get("trade_date")),
				AdjFactor: f,
			}
			if r.TsCode == "" || r.TradeDate == "" || !isFinitePositive(r.AdjFactor) {
				continue
			}
			out = append(out, r)
		}
		return out, nil
	}
	if len(scope) > 0 {
		var all []ShadowAdjRow
		for _, code := range scope {
			params := map[string]string{"ts_code": strings.TrimSpace(code)}
			if from != "" {
				params["start_date"] = normalizeShadowDate(from)
			}
			if to != "" {
				params["end_date"] = normalizeShadowDate(to)
			}
			part, err := query(params)
			if err != nil {
				return nil, err
			}
			all = append(all, part...)
		}
		return all, nil
	}
	params := map[string]string{}
	if from != "" {
		params["start_date"] = normalizeShadowDate(from)
	}
	if to != "" {
		params["end_date"] = normalizeShadowDate(to)
	}
	return query(params)
}

// ParseShadowAdjCSV 解析影子因子 CSV（表头可选；列序 ts_code,trade_date,adj_factor）。
func ParseShadowAdjCSV(r io.Reader) ([]ShadowAdjRow, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.TrimLeadingSpace = true
	first := true
	colCode, colDate, colFactor := 0, 1, 2
	hasHeader := false
	var out []ShadowAdjRow
	for {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(rec) == 0 {
			continue
		}
		for i := range rec {
			rec[i] = strings.TrimSpace(strings.TrimPrefix(rec[i], "\ufeff"))
		}
		if first {
			first = false
			lower := make([]string, len(rec))
			for i, c := range rec {
				lower[i] = strings.ToLower(c)
			}
			if len(rec) >= 3 && (lower[0] == "ts_code" || strings.Contains(lower[0], "code") ||
				lower[1] == "trade_date" || lower[2] == "adj_factor") {
				hasHeader = true
				colCode, colDate, colFactor = -1, -1, -1
				for i, c := range lower {
					switch c {
					case "ts_code", "code", "symbol":
						colCode = i
					case "trade_date", "date":
						colDate = i
					case "adj_factor", "factor":
						colFactor = i
					}
				}
				if colCode < 0 || colDate < 0 || colFactor < 0 {
					colCode, colDate, colFactor = 0, 1, 2
				}
				continue
			}
		}
		if len(rec) <= colCode || len(rec) <= colDate || len(rec) <= colFactor {
			continue
		}
		f, err := strconv.ParseFloat(rec[colFactor], 64)
		if err != nil {
			continue
		}
		out = append(out, ShadowAdjRow{
			TsCode:    normalizeShadowCode(rec[colCode]),
			TradeDate: normalizeShadowDate(rec[colDate]),
			AdjFactor: f,
		})
	}
	_ = hasHeader
	return out, nil
}

// shadowAdjParquetRow 影子 parquet 物理行（列名与归档 schema 一致）。
type shadowAdjParquetRow struct {
	TsCode    string  `parquet:"ts_code"`
	TradeDate string  `parquet:"trade_date"`
	AdjFactor float64 `parquet:"adj_factor"`
}

// ParseShadowAdjParquet 流式解析影子因子 parquet（只读）。
func ParseShadowAdjParquet(path string) ([]ShadowAdjRow, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	rd := parquet.NewReader(f)
	var out []ShadowAdjRow
	for {
		var raw shadowAdjParquetRow
		if err := rd.Read(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			// parquet-go 可能返回字符串 EOF；兼容旧写法。
			if err.Error() == "EOF" {
				break
			}
			return nil, err
		}
		if strings.TrimSpace(raw.TsCode) == "" {
			continue
		}
		out = append(out, ShadowAdjRow{
			TsCode:    normalizeShadowCode(raw.TsCode),
			TradeDate: normalizeShadowDate(raw.TradeDate),
			AdjFactor: raw.AdjFactor,
		})
	}
	return out, nil
}

func normalizeShadowDate(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, "/", "")
	if len(s) >= 8 && isAllDigits(s[:8]) {
		s = s[:8]
	}
	if len(s) != 8 || !isAllDigits(s) {
		return ""
	}
	return s
}

func normalizeShadowCode(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isFinitePositive(f float64) bool {
	return f > 0 && f == f && f <= 1e12 && f >= 1e-12
}
