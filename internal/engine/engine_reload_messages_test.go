// engine_reload_messages_test.go — §ADJ-RERUN-NOTIFY：SIGUSR1 站内信热加载接线测试。
package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"quant-trading-v2/internal/data"
)

// TestEngineReloadMessagesDelegates 验证 Engine.ReloadMessages 委托 MessageStore.Reload：
// msgStore 缺席返回 nil；存在时外部追加消息在 GetMessages 中立即可见。
func TestEngineReloadMessagesDelegates(t *testing.T) {
	empty := &Engine{}
	if err := empty.ReloadMessages(); err != nil {
		t.Fatalf("msgStore 缺席应返回 nil, got %v", err)
	}
	path := filepath.Join(t.TempDir(), "messages.json")
	e := &Engine{msgStore: data.NewMessageStore(path)}
	e.msgStore.Sync([]data.MessageItem{{ID: "orig@提示", Level: "提示", GeneratedAt: time.Now()}})
	var disk struct {
		TradingDay string             `json:"trading_day"`
		Messages   []data.MessageItem `json:"messages"`
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	disk.Messages = append(disk.Messages, data.MessageItem{
		ID: "ops@adj-rerun-20261227@done", Level: "提示", Title: "完成", GeneratedAt: time.Now(),
	})
	raw, _ = json.MarshalIndent(disk, "", "  ")
	if err := os.WriteFile(path, raw, 0644); err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	if err := e.ReloadMessages(); err != nil {
		t.Fatalf("ReloadMessages 失败: %v", err)
	}
	found := false
	for _, m := range e.GetMessages() {
		if m.ID == "ops@adj-rerun-20261227@done" {
			found = true
		}
	}
	if !found {
		t.Fatal("Engine.ReloadMessages 后外部消息应可见")
	}
}
