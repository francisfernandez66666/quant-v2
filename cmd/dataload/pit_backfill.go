package main

import (
	"fmt"
	"log"

	"quant-trading-v2/internal/store"
)

// cmdPITBackfill 用已入库的 ths_tickers 回填 stocks 的 PIT 元数据（纯本地、零网络、幂等），
// 并在写后复读覆盖率，供 §B4-PIT 守卫自证放行。
func cmdPITBackfill(db *store.DB) error {
	res, err := db.BackfillStockMetaFromThsTickers()
	if err != nil {
		return err
	}
	st, err := db.StockMetaPITStats("")
	if err != nil {
		return fmt.Errorf("复读 PIT 统计失败: %w", err)
	}
	log.Printf("PIT_BACKFILL_OK ticker_rows=%d inserted=%d list_filled=%d skipped=%d "+
		"total=%d with_list=%d list_coverage=%.4f",
		res.TickerRows, res.Inserted, res.ListDateFilled, res.Skipped,
		st.Total, st.WithList, st.ListCoverage())
	return nil
}
