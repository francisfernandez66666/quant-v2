// early_attr_test.go §EARLY-NEWS-ATTRIB：早窗口 context 标记的配对测试。
//
// 标记本身只是 context value；真正的行为腿是 engine.go 买入块的
// `if !EarlyAttrOf(ctx) { dispatchLiveSource(...) }`（门禁 §299 ⑦ 静态锁 + 塞雷 3 验红）。
// 这里锁住 helper 的语义，避免"标记读不到"导致保险闸静默失效。
package engine

import (
	"context"
	"testing"
)

// TestEarlyAttrOfDefaultFalse 未标记的 ctx（含 nil）一律 false——
// 保证非早窗口的所有现有调用点行为逐字不变。
func TestEarlyAttrOfDefaultFalse(t *testing.T) {
	if EarlyAttrOf(context.Background()) {
		t.Fatal("裸 Background 不得带早窗口标记")
	}
	if EarlyAttrOf(nil) {
		t.Fatal("nil ctx 不得带早窗口标记")
	}
}

// TestEarlyAttrRoundTrip WithEarlyAttr 派生后标记可读，且父 ctx 不受污染。
func TestEarlyAttrRoundTrip(t *testing.T) {
	parent := context.Background()
	child := WithEarlyAttr(parent)
	if !EarlyAttrOf(child) {
		t.Fatal("子 ctx 应带早窗口标记")
	}
	if EarlyAttrOf(parent) {
		t.Fatal("父 ctx 不得被子 ctx 的标记污染")
	}
}

// TestEarlyAttrWithNilFn nil 输入不 panic（派生走 Background）。
func TestEarlyAttrWithNilFn(t *testing.T) {
	if !EarlyAttrOf(WithEarlyAttr(nil)) {
		t.Fatal("WithEarlyAttr(nil) 应产出带标记的 ctx")
	}
}
