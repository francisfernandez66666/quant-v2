package data

import "sort"

// filterStocksBySector 按板块代码过滤成分股列表。
// filterStocksBySector filters a constituent list by sector code.
func filterStocksBySector(stocks []StockInfo, sectorCode string) []StockInfo {
	var out []StockInfo
	for _, s := range stocks {
		if s.Code == sectorCode {
			out = append(out, s)
		}
	}
	return out
}

// sortSectorByChange 按涨跌幅降序排列板块。
// sortSectorByChange sorts sectors by ChangePct descending.
func sortSectorByChange(sectors []SectorInfo) {
	sort.Slice(sectors, func(i, j int) bool {
		return sectors[i].ChangePct > sectors[j].ChangePct
	})
}

// sortStockByChange 按涨跌幅降序排列股票。
// sortStockByChange sorts stocks by ChangePct descending.
func sortStockByChange(stocks []StockInfo) {
	sort.Slice(stocks, func(i, j int) bool {
		return stocks[i].ChangePct > stocks[j].ChangePct
	})
}
