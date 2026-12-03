// early_attr.go §EARLY-NEWS-ATTRIB（owner 2026-12-03）
//
// 早归因窗口的 context 标记：主循环 06:30–08:30 触发的引擎轮次带此标记，
// Run 末尾据此跳过实盘买入分发——那段时间只做新闻归因、D1 打分与资讯闸快照落盘，
// 不投实盘单、也不烧掉当日唯一的影子读数行（留给 08:30 正式盘前轮）。
//
// 为什么用 context value 而不是给 TryAsyncRun/Run 加参数：
//   - TryAsyncRun(ctx, since) / Run(ctx, since) 的签名被多处调用与测试依赖，
//     加参数会牵动一大片；ctx 本来就是"本轮语义"的载体，透传零成本。
//   - 保险闸是"与"关系：它关不掉 qmt.enabled 那道硬闸，只是多一层早窗口保护。
//
// English: context marker for the early news-attribution window. Rounds triggered
// between 06:30 and 08:30 carry it; the main loop's live-dispatch block skips
// real orders while attribution/scoring/snapshot persistence still run.
package engine

import "context"

// earlyAttrKey 是本包私有的 context key 类型——不用裸 string，避免与外部包的
// 同名 key 撞车（context 的 key 比较是类型+值双重比较）。
type earlyAttrKey struct{}

// WithEarlyAttr 派生一个带"早归因轮"标记的子 ctx。
// 主循环早窗口分支调用；其它时段不调用 ⇒ 行为逐字不变。
func WithEarlyAttr(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, earlyAttrKey{}, true)
}

// EarlyAttrOf 读 ctx 是否带早归因标记。缺省（无标记/nil）一律 false。
func EarlyAttrOf(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(earlyAttrKey{}).(bool)
	return v
}
