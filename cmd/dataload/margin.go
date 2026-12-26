// margin.go — §5.15 融资融券/借券 loader 接口（默认关闭；无外部数据源即 unavailable）。
//
// 当前生产没有可用的融资融券/借券数据源：本文件只定义可注入的 loader 接口、默认关闭状态与
// 显式 unavailable 结果，不发起任何网络请求、不伪造 0 费率/可借标志。
// 未来接入真实源时实现 MarginSource 并由上层显式 Enabled=true 调用。
// English: margin/short-borrow loader interface; disabled by default, unavailable without a real source.
package main

import (
	"fmt"

	"quant-trading-v2/internal/store"
)

// MarginSource 外部融资融券/借券数据源接口（当前无实现；测试可用 fake）。
type MarginSource interface {
	FetchShortBorrowRows(start, end string) ([]store.ShortBorrowDailyRow, error)
	FetchShortFeeRows(start, end string) ([]store.ShortFeeRateDailyRow, error)
	FetchStockBorrowableRows() ([]store.StockBorrowableRow, error)
}

// MarginLoader 借券数据装载器；默认 Enabled=false（不触库、不发请求）。
type MarginLoader struct {
	Enabled bool
	Source  MarginSource
}

// MarginLoadResult loader 本次运行结果；无源/关闭时 Available=false 且给出原因。
type MarginLoadResult struct {
	Enabled           bool   `json:"enabled"`
	Available         bool   `json:"available"`
	UnavailableReason string `json:"unavailable_reason,omitempty"`
	BorrowRows        int64  `json:"borrow_rows"`
	FeeRows           int64  `json:"fee_rows"`
	BorrowableRows    int64  `json:"borrowable_rows"`
}

// NewMarginLoader 构造 loader；enabled 缺省 false，source 可为 nil。
func NewMarginLoader(enabled bool, source MarginSource) *MarginLoader {
	return &MarginLoader{Enabled: enabled, Source: source}
}

// DefaultMarginLoader 返回默认关闭的 loader（生产缺省形态：无源即 unavailable）。
func DefaultMarginLoader() *MarginLoader {
	return &MarginLoader{Enabled: false}
}

// Load 执行借券装载。关闭或缺少数据源时不碰 DB，返回 Available=false + 原因（err=nil）。
// 有真实源时先幂等建表，再 upsert 三表；任一拉取失败显式返回错误，不写半批假数据。
func (l *MarginLoader) Load(db *store.DB, start, end string) (MarginLoadResult, error) {
	res := MarginLoadResult{Enabled: l != nil && l.Enabled}
	if l == nil || !l.Enabled {
		res.UnavailableReason = "margin_loader_disabled"
		return res, nil
	}
	if l.Source == nil {
		res.UnavailableReason = "margin_source_unavailable"
		return res, nil
	}
	if db == nil {
		res.UnavailableReason = "store_unavailable"
		return res, nil
	}
	borrowRows, err := l.Source.FetchShortBorrowRows(start, end)
	if err != nil {
		res.UnavailableReason = "margin_source_error"
		return res, fmt.Errorf("margin loader fetch short_borrow: %w", err)
	}
	feeRows, err := l.Source.FetchShortFeeRows(start, end)
	if err != nil {
		res.UnavailableReason = "margin_source_error"
		return res, fmt.Errorf("margin loader fetch short_fee: %w", err)
	}
	borrowableRows, err := l.Source.FetchStockBorrowableRows()
	if err != nil {
		res.UnavailableReason = "margin_source_error"
		return res, fmt.Errorf("margin loader fetch stock_borrowable: %w", err)
	}
	if len(borrowRows) == 0 && len(feeRows) == 0 && len(borrowableRows) == 0 {
		res.UnavailableReason = "margin_source_empty"
		return res, nil
	}
	if err := db.EnsureShortBorrowSchema(); err != nil {
		res.UnavailableReason = "margin_schema_error"
		return res, err
	}
	n1, err := db.UpsertShortBorrowDailyRows(borrowRows)
	if err != nil {
		return res, err
	}
	n2, err := db.UpsertShortFeeRateDailyRows(feeRows)
	if err != nil {
		return res, err
	}
	n3, err := db.UpsertStockBorrowableRows(borrowableRows)
	if err != nil {
		return res, err
	}
	res.BorrowRows, res.FeeRows, res.BorrowableRows = n1, n2, n3
	res.Available = true
	return res, nil
}
