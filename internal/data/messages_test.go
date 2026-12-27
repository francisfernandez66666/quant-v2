// messages_test.go — 消息中心持久化单元测试：验证按代码刷新名称、清除做空方向消息及墓碑/隔离逻辑。
package data

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestRefreshNameByCode 验证 RefreshNameByCode：按代码刷新股票名称并持久化，
// 其他代码/其他字段不受影响；空 code 或 name 不操作。
// English: TestRefreshNameByCode verifies RefreshNameByCode: refreshes the stock name by code and persists it,
// English: other codes/other fields are unaffected; empty code or name does nothing.
func TestRefreshNameByCode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.json")
	s := NewMessageStore(path)
	base := time.Now()
	s.Sync([]MessageItem{
		{ID: "600519@提示", Code: "600519", Name: "老名", Level: "提示", GeneratedAt: base},
		{ID: "600519@止盈", Code: "600519", Name: "", Level: "止盈", GeneratedAt: base},
		{ID: "000001", Code: "000001", Name: "平安", Level: "提示", GeneratedAt: base},
	})

	s.RefreshNameByCode("600519", "贵州茅台")

	// 600519 两条都应刷新为权威名（含空名）
	// English: both 600519 entries should be refreshed to the authoritative name (including the empty one)
	for _, m := range s.List() {
		if m.Code == "600519" {
			if m.Name != "贵州茅台" {
				t.Fatalf("600519 名称应刷新为 贵州茅台, got %q", m.Name)
			}
		}
		if m.Code == "000001" && m.Name != "平安" {
			t.Fatalf("其他代码名称不应被改动, got %q", m.Name)
		}
	}

	// 空 name 不操作：不 panic 且不受影响
	// English: empty name does nothing: no panic and no effect
	s.RefreshNameByCode("600519", "")

	// 重新从磁盘加载验证持久化
	// English: reload from disk to verify persistence
	s2 := NewMessageStore(path)
	for _, m := range s2.List() {
		if m.Code == "600519" && m.Name != "贵州茅台" {
			t.Fatalf("持久化后名称应为 贵州茅台, got %q", m.Name)
		}
	}
}

// TestPurgeShortLevel 验证 PurgeShortLevel：仅清除做空方向消息（Level/Direction=做空），
// 不写墓碑（deleted_keys），做多/其他方向消息不受影响，可持久化。
// English: TestPurgeShortLevel verifies PurgeShortLevel: only clears short-direction messages (Level/Direction=做空),
// English: writes no tombstones (deleted_keys), long/other-direction messages are unaffected, and it can be persisted.
func TestPurgeShortLevel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.json")
	s := NewMessageStore(path)
	base := time.Now()
	s.Sync([]MessageItem{
		{ID: "000001@做空", Code: "000001", Name: "平安", Level: "做空", Direction: "做空", GeneratedAt: base},
		{ID: "000002@交易信号@动量", Code: "000002", Name: "", Level: "交易信号", Direction: "做空", GeneratedAt: base},
		{ID: "600519@交易信号@动量", Code: "600519", Name: "茅台", Level: "交易信号", Direction: "做多", GeneratedAt: base},
		{ID: "000003@减仓", Code: "000003", Name: "", Level: "减仓", Direction: "提醒", GeneratedAt: base},
	})

	if n := s.PurgeShortLevel(); n != 2 {
		t.Fatalf("应清除 2 条做空, got %d", n)
	}
	got := s.List()
	if len(got) != 2 {
		t.Fatalf("应剩 2 条, got %d: %+v", len(got), got)
	}
	for _, m := range got {
		if m.Level == "做空" || m.Direction == "做空" {
			t.Fatalf("做空消息不应残留: %+v", m)
		}
	}
	if len(s.file.DeletedKeys) != 0 {
		t.Fatalf("不应写墓碑(切回可重同步), got %v", s.file.DeletedKeys)
		// English: no tombstones should be written (so it can be re-synced)
	}
	if len(s.file.Messages) != 2 {
		t.Fatalf("持久化消息数应 2, got %d", len(s.file.Messages))
	}
}

// TestMessageStoreReloadPicksExternalItem §ADJ-RERUN-NOTIFY：
// 外部进程追加站内信后 Reload() 必须增量合并可见；已删除墓碑仍生效；
// 外部文件不更新顶层 TradingDay 时，走 Sync() 才能避免误清当日「新闻」行。
func TestMessageStoreReloadPicksExternalItem(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.json")
	s := NewMessageStore(path)
	base := time.Now()
	s.Sync([]MessageItem{
		{ID: "orig@提示", Code: "600519", Name: "茅台", Level: "提示", GeneratedAt: base},
		{ID: "news@新闻", Code: "000001", Level: "新闻", Kind: KindNews, GeneratedAt: base},
	})
	// 外部（notify_watch）追加一条，且顶层 TradingDay 保持旧值
	var disk messageFile
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取持久化文件失败: %v", err)
	}
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatalf("解析持久化文件失败: %v", err)
	}
	disk.Messages = append(disk.Messages, MessageItem{
		ID: "ops@adj-rerun-20261227@progress_25", Level: "提示", Title: "进度 25%", GeneratedAt: base,
	})
	raw, _ = json.MarshalIndent(disk, "", "  ")
	if err := os.WriteFile(path, raw, 0644); err != nil {
		t.Fatalf("写入外部消息失败: %v", err)
	}
	if err := s.Reload(); err != nil {
		t.Fatalf("Reload 失败: %v", err)
	}
	found := false
	newsFound := false
	for _, m := range s.List() {
		if m.ID == "ops@adj-rerun-20261227@progress_25" {
			found = true
		}
		if m.ID == "news@新闻" {
			newsFound = true
		}
	}
	if !found {
		t.Fatal("Reload 后外部追加的站内信应可见")
	}
	if !newsFound {
		t.Fatal("Reload 走 Sync 合并，不应误清内存中当日「新闻」行")
	}
	// 墓碑仍生效：删掉后即便磁盘文件仍有该条，Reload 也不得复活
	s.Delete("ops@adj-rerun-20261227@progress_25")
	if err := s.Reload(); err != nil {
		t.Fatalf("二次 Reload 失败: %v", err)
	}
	for _, m := range s.List() {
		if m.ID == "ops@adj-rerun-20261227@progress_25" {
			t.Fatal("已删除墓碑在 Reload 后不得复活")
		}
	}
	// 直接替换 s.file 会丢 DeletedKeys 墓碑；走 Sync 合并则墓碑保留
	if len(s.file.DeletedKeys) == 0 {
		t.Fatal("Reload 应保留 DeletedKeys 墓碑（不得整体替换 s.file）")
	}
}
