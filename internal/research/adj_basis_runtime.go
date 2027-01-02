// adj_basis_runtime.go — §ADJ-DYN-BASIS 复权口径动态 tag（静态语义基线 + 运行时 data_version/events_hash）。
//
// 设计目标：既保留可静态门禁的语义基线常量（全仓唯一 const 定义），又让历史事件重述/重建
// 导致 data_version 变化时无需发版即自动失效所有断点键、形态缓存、应用戳与自动审批资格。
// 纯尾部追加不改 data_version，因此不会每天把所有 applied 判 stale。
package research

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"quant-trading-v2/internal/store"
)

// AdjBaselineVersion 静态语义基线：**改动 store.HfqBars/RawBars 的取数语义时必须 bump**。
// 全仓只允许本文件一处 const 定义（§423 门禁锁定）。
const AdjBaselineVersion = "hfq-forward-fill-2"

// AdjMarkerPrefix 口径位在各断点 resume_key 中的前缀（"|adj="）。
const AdjMarkerPrefix = "|adj="

// ErrAdjBasisUnavailable 当前复权口径不可判定（data_versions 缺失/非法/尚未刷新）。
var ErrAdjBasisUnavailable = errors.New("research: current adj basis unavailable")

// AdjBasis 复权口径三元组与拼装结果。
type AdjBasis struct {
	Baseline    string
	DataVersion string
	EventsHash  string
	Tag         string // Baseline + ":dv=" + DataVersion + ":ev=" + EventsHash[:8]
	Marker      string // "|adj=" + Tag
}

// validAdjToken 校验 token 字符集（[A-Za-z0-9._-]）；非法返回 false（不静默清洗）。
func validAdjToken(s string) bool {
	if s == "" || len(s) > 160 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// NewAdjBasis 构造并校验动态口径；任何字段非法/缺失都返回错误（fail-closed）。
func NewAdjBasis(baseline, dataVersion, eventsHash string) (AdjBasis, error) {
	baseline = strings.TrimSpace(baseline)
	dataVersion = strings.TrimSpace(dataVersion)
	eventsHash = strings.TrimSpace(eventsHash)
	if !validAdjToken(baseline) {
		return AdjBasis{}, fmt.Errorf("%w: invalid baseline %q", ErrAdjBasisUnavailable, baseline)
	}
	if !validAdjToken(dataVersion) {
		return AdjBasis{}, fmt.Errorf("%w: invalid data_version %q", ErrAdjBasisUnavailable, dataVersion)
	}
	if eventsHash == "" {
		return AdjBasis{}, fmt.Errorf("%w: events_hash missing", ErrAdjBasisUnavailable)
	}
	if !validAdjToken(eventsHash) || len(eventsHash) < 8 {
		return AdjBasis{}, fmt.Errorf("%w: invalid events_hash %q", ErrAdjBasisUnavailable, eventsHash)
	}
	ev8 := strings.ToLower(eventsHash)[:8]
	b := AdjBasis{
		Baseline:    baseline,
		DataVersion: dataVersion,
		EventsHash:  strings.ToLower(eventsHash),
		Tag:         baseline + ":dv=" + dataVersion + ":ev=" + ev8,
	}
	b.Marker = AdjMarkerPrefix + b.Tag
	return b, nil
}

// String 返回完整动态 tag。
func (b AdjBasis) String() string { return b.Tag }

// Legacy 是否为旧口径（空 baseline 或 hfq-forward-fill-1）。
func (b AdjBasis) Legacy() bool {
	return b.Baseline == "" || b.Baseline == "hfq-forward-fill-1"
}

// ResolveAdjBasis 解析当前动态口径：§514 盒端主源激活时取 data_versions(qmt_adj_factor)，
// 否则取 ths_adj_factor（ActiveAdjDataVersion 单点路由）；缺失/非法一律报错。
func ResolveAdjBasis(db *store.DB) (AdjBasis, error) {
	if db == nil {
		return AdjBasis{}, fmt.Errorf("%w: nil store", ErrAdjBasisUnavailable)
	}
	dv, err := db.ActiveAdjDataVersion()
	if err != nil {
		return AdjBasis{}, fmt.Errorf("%w: %v", ErrAdjBasisUnavailable, err)
	}
	return NewAdjBasis(AdjBaselineVersion, dv.Version, dv.EventsHash)
}

// 进程当前口径（供无 DB 句柄的 Load*/IsAdjBasisStale/Apply* 使用）。
var (
	adjBasisMu      sync.RWMutex
	adjBasisCurrent AdjBasis
	adjBasisHas     bool
	adjBasisLastErr error
)

// RefreshAdjBasis 从 DB 重新解析当前口径：成功原子替换；失败清空当前值并返回错误（fail-closed）。
func RefreshAdjBasis(db *store.DB) error {
	b, err := ResolveAdjBasis(db)
	adjBasisMu.Lock()
	defer adjBasisMu.Unlock()
	if err != nil {
		adjBasisCurrent = AdjBasis{}
		adjBasisHas = false
		adjBasisLastErr = err
		return err
	}
	adjBasisCurrent = b
	adjBasisHas = true
	adjBasisLastErr = nil
	return nil
}

// ConfigureAdjBasis 显式注入当前口径（仅测试/启动装配使用）。
func ConfigureAdjBasis(b AdjBasis) {
	adjBasisMu.Lock()
	adjBasisCurrent = b
	adjBasisHas = b.Tag != ""
	adjBasisLastErr = nil
	adjBasisMu.Unlock()
}

// ResetAdjBasis 清空当前口径（测试隔离用）。
func ResetAdjBasis() {
	adjBasisMu.Lock()
	adjBasisCurrent = AdjBasis{}
	adjBasisHas = false
	adjBasisLastErr = nil
	adjBasisMu.Unlock()
}

// CurrentAdjBasis 返回已刷新/注入的当前口径；未配置或刷新失败时 ok=false（fail-closed）。
func CurrentAdjBasis() (AdjBasis, bool) {
	adjBasisMu.RLock()
	defer adjBasisMu.RUnlock()
	if !adjBasisHas {
		return AdjBasis{}, false
	}
	return adjBasisCurrent, true
}

// AdjBasisResolutionError 返回最近一次 RefreshAdjBasis 的错误（无错误返回 nil）。
func AdjBasisResolutionError() error {
	adjBasisMu.RLock()
	defer adjBasisMu.RUnlock()
	return adjBasisLastErr
}

// IsAdjBasisStaleTag 动态比较：未配置/空戳/纯基线/旧 dv 或 ev 一律 stale。
func IsAdjBasisStaleTag(stored string) bool {
	cur, ok := CurrentAdjBasis()
	if !ok {
		return true
	}
	return stored != cur.Tag
}
