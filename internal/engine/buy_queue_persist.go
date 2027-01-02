// buy_queue_persist.go — §M11 异步买单队列的停机落盘与启动恢复 + §503 跨日守卫/崩溃安全。
//
// 缺陷根因（docs/AUDIT_FULL_UAT_20260921C.md M11）：autoPlace 过完同步守卫后把买单投入
// buyCh（64 槽纯内存队列），旧 StopBuyDispatcher 只关 worker 不排空队列——停机瞬间已排队
// 未被消费的买单整体蒸发；且这些信号的当日翻转状态（prevPass/信号钉）不保证重启后重发，
// 丢单方向为资损。
//
// §503 §BUY-QUEUE-RESTORE-GUARD（2027-01-02）两项收口：
//  1. 跨日/陈旧守卫：恢复逐项校验 CreatedAt 的北京交易日 == 今天，且 now-CreatedAt <=
//     maxBuyQueueRestoreAge（账号级 qmt 配置 max_buy_queue_restore_age_sec，缺省 0=禁止恢复，
//     显式 >0 才允许同日恢复）；不合格项丢弃并留审计日志（signal_id/code/age/reason），
//     绝不跨日自动发。恢复项入队前按当前 signalctl 重新 Admit（确认窗探针清零，恢复单在
//     停机前已过确认），不过则丢。溢出回落 placeOrderNow 的腿同样先过守卫。
//  2. 崩溃安全：删除时机后移——恢复后保留未消费条目（buyQueuePendingSet），每笔任务被 worker
//     消费产生订单占位或明确终态后逐笔重写剩余集合（data.AtomicWrite），全部消费后才删文件；
//     崩溃后重启按文件剩余重放（配合守卫 1 防跨日），orders 表 signal_id 幂等键兜底不重复下单。
//
// 实现注：buyTask 的 req/sig 是未导出字段，encoding/json 会整体跳过——落盘用导出字段的
// 传输结构 persistedBuyTask 做双向映射（不改热路径结构体形状）。
// English: shutdown-drain persistence for the async buy queue (M11) plus the §503 restore
// guard (same-day + max age + re-admission) and crash-safe incremental file rewrite.
package engine

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sync"
	"time"

	"quant-trading-v2/internal/cntime"
	"quant-trading-v2/internal/combat_agent"
	"quant-trading-v2/internal/data"
	"quant-trading-v2/internal/signalctl"
	"quant-trading-v2/internal/trading"
)

// persistedBuyTask buyTask 的落盘表示（导出字段 + json 标签，见文件头实现注）。
type persistedBuyTask struct {
	Req trading.OrderRequest `json:"req"` // 已通过同步守卫的下单请求（SignalID=幂等键）
	Sig combat_agent.Signal  `json:"sig"` // 触发信号（worker 日志/审计上下文）
	// §503 原始行情快照时刻（RFC3339）：恢复时把 StalenessMs 按「快照时刻→当前」重算。
	SnapshotAt string `json:"snapshot_at,omitempty"`
}

// toBuyTask 落盘表示 → 运行期任务。
func (p persistedBuyTask) toBuyTask() buyTask {
	return buyTask{req: p.Req, sig: p.Sig}
}

// buyQueuePendingSet §503 崩溃安全的恢复剩余集合：逐笔消费后重写文件，清空才删文件。
type buyQueuePendingSet struct {
	mu   sync.Mutex
	path string
	keys []string
	rows []persistedBuyTask
}

// consume 标记一笔已消费并原子重写剩余集合；全部消费完删除文件。
func (p *buyQueuePendingSet) consume(key string) {
	if p == nil || key == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, k := range p.keys {
		if k == key {
			p.keys = append(p.keys[:i], p.keys[i+1:]...)
			p.rows = append(p.rows[:i], p.rows[i+1:]...)
			break
		}
	}
	if len(p.rows) == 0 {
		_ = os.Remove(p.path)
		return
	}
	raw, err := json.Marshal(p.rows)
	if err != nil {
		log.Printf("[buy-queue] §503 剩余队列序列化失败（保留旧文件待下次恢复）: %v", err)
		return
	}
	if err := data.AtomicWrite(p.path, raw, 0644); err != nil {
		log.Printf("[buy-queue] §503 剩余队列重写失败（保留旧文件待下次恢复）: %v", err)
	}
}

// markBuyQueueConsumed 消费回调：恢复任务产生订单占位或明确终态后，从剩余集合移除。
func (e *Engine) markBuyQueueConsumed(t buyTask) {
	if t.persistID == "" {
		return
	}
	e.mu.RLock()
	set := e.buyQueuePending
	e.mu.RUnlock()
	if set != nil {
		set.consume(t.persistID)
	}
}

// maxBuyQueueRestoreAge 重启恢复允许的最大陈旧时长（账号级 qmt 配置；0=禁止恢复）。
// 优先读配置管理器（生产），缺席时回退实盘控制器已生效配置（测试/最小装配）。
func (e *Engine) maxBuyQueueRestoreAge() time.Duration {
	if cm := e.cfgMgr; cm != nil {
		if q := cm.GetQMTConfigFor(e.userID); q != nil && q.MaxBuyQueueRestoreAgeSec > 0 {
			return time.Duration(q.MaxBuyQueueRestoreAgeSec) * time.Second
		}
	}
	e.mu.RLock()
	ctrl := e.qmtCtrl
	e.mu.RUnlock()
	if ctrl != nil {
		if q := ctrl.Config(); q.MaxBuyQueueRestoreAgeSec > 0 {
			return time.Duration(q.MaxBuyQueueRestoreAgeSec) * time.Second
		}
	}
	return 0
}

// persistBuyQueue 停机排空结果落盘：pending 为空时清理旧文件（防止上次未消费的残留
// 在本次干净停机后被误恢复），非空则原子写入。路径为空=纯内存模式，直接跳过。
// English: writes the drained queue atomically (or clears a stale file when nothing remains).
func (e *Engine) persistBuyQueue(pending []buyTask) {
	if e.buyQueuePath == "" {
		return
	}
	// 新落盘取代任何旧的恢复剩余集合（旧集合已不再代表当前队列）。
	e.mu.Lock()
	e.buyQueuePending = nil
	e.mu.Unlock()
	if len(pending) == 0 {
		if _, err := os.Stat(e.buyQueuePath); err == nil {
			_ = os.Remove(e.buyQueuePath)
		}
		return
	}
	rows := make([]persistedBuyTask, 0, len(pending))
	for _, t := range pending {
		rows = append(rows, persistedBuyTask{Req: t.req, Sig: t.sig, SnapshotAt: t.req.CreatedAt})
	}
	raw, err := json.Marshal(rows)
	if err != nil {
		log.Printf("[buy-queue] §M11 停机队列序列化失败（本批买单不落盘）: %v", err)
		return
	}
	ensureParentDir(e.buyQueuePath)
	if err := data.AtomicWrite(e.buyQueuePath, raw, 0644); err != nil {
		log.Printf("[buy-queue] §M11 停机队列原子写入失败: %v", err)
		return
	}
	log.Printf("[buy-queue] §M11 停机排空 %d 笔排队买单已落盘: %s", len(pending), e.buyQueuePath)
}

// restoreBuyQueue 启动恢复：读文件 → 跨日/年龄/准入守卫 → 重算快照陈旧度 → 重新入队。
// 文件不存在=无残留，静默返回；解析失败=坏文件丢弃并记日志；守卫丢弃项逐条留审计行。
// English: restores the persisted queue with same-day/age/admission guards and crash-safe
// remaining-set bookkeeping (file removed only after every restored task is consumed).
func (e *Engine) restoreBuyQueue(ch chan buyTask) {
	if e.buyQueuePath == "" || ch == nil {
		return
	}
	raw, err := os.ReadFile(e.buyQueuePath)
	if err != nil {
		return // 文件不存在/不可读：无停机残留，正常启动
	}
	var rows []persistedBuyTask
	if err := json.Unmarshal(raw, &rows); err != nil {
		log.Printf("[buy-queue] §M11 停机队列文件解析失败（丢弃不再回放）: %v", err)
		_ = os.Remove(e.buyQueuePath)
		return
	}
	now := e.nowTime()
	maxAge := e.maxBuyQueueRestoreAge()
	today := cntime.In(now).Format("20060102")
	ctl := e.SignalCtl()
	acct := e.liveOwner()
	pol := e.liveSignalPolicy()
	// 恢复单在停机前已通过确认窗；复核只看准入闸（白名单/黑名单/技术过滤），不再重走探针。
	pol.Discipline.BuyConfirmMin = 0
	pol.Discipline.BuyConfirmHighSec = 0
	seen := make(map[string]bool, len(rows))
	kept := make([]persistedBuyTask, 0, len(rows))
	for _, row := range rows {
		t := row.toBuyTask()
		sid := t.req.SignalID
		if sid != "" {
			if seen[sid] {
				continue // §M11 恢复集内同键去重（停机前双通道重复入队的同一买单只恢复一份）
			}
			seen[sid] = true
		}
		created, perr := time.Parse(time.RFC3339, t.req.CreatedAt)
		if perr != nil {
			log.Printf("[buy-queue] §503 恢复丢弃 signal_id=%s code=%s reason=bad_created_at", sid, t.req.Code)
			continue
		}
		if cntime.In(created).Format("20060102") != today {
			log.Printf("[buy-queue] §503 恢复丢弃 signal_id=%s code=%s reason=cross_day age=%s",
				sid, t.req.Code, now.Sub(created))
			continue
		}
		if maxAge <= 0 || now.Sub(created) > maxAge {
			log.Printf("[buy-queue] §503 恢复丢弃 signal_id=%s code=%s reason=too_old age=%s max_age=%s",
				sid, t.req.Code, now.Sub(created), maxAge)
			continue
		}
		if d := ctl.Admit(signalctl.ChannelLive, acct, t.sig, pol, now); d.Verdict != signalctl.VerdictPass {
			log.Printf("[buy-queue] §503 恢复丢弃 signal_id=%s code=%s reason=admission:%s", sid, t.req.Code, d.Reason)
			continue
		}
		snap, serr := time.Parse(time.RFC3339, row.SnapshotAt)
		if serr != nil {
			snap = created
		}
		if extra := now.Sub(snap).Milliseconds(); extra > 0 {
			row.Req.StalenessMs = t.req.StalenessMs + extra
		}
		kept = append(kept, row)
	}
	if len(kept) == 0 {
		_ = os.Remove(e.buyQueuePath)
		return
	}
	// 先把「校验后的剩余集合」原子写回文件（崩溃后按此重放），再入队逐笔消费。
	set := &buyQueuePendingSet{path: e.buyQueuePath, rows: kept, keys: make([]string, len(kept))}
	for i := range kept {
		set.keys[i] = fmt.Sprintf("%d", i)
	}
	if raw2, merr := json.Marshal(kept); merr == nil {
		ensureParentDir(e.buyQueuePath)
		if werr := data.AtomicWrite(e.buyQueuePath, raw2, 0644); werr != nil {
			log.Printf("[buy-queue] §503 剩余集合写回失败: %v", werr)
		}
	}
	e.mu.Lock()
	e.buyQueuePending = set
	e.mu.Unlock()
	restored := 0
	for i, row := range kept {
		t := row.toBuyTask()
		t.persistID = set.keys[i]
		select {
		case ch <- t:
			restored++
		default:
			// 极端场景（恢复数 > 队列容量）：回落同步下单，与 FIX#8 满队语义一致，宁阻塞不丢单。
			e.placeOrderNow(t.req, t.sig)
			set.consume(t.persistID)
			restored++
		}
	}
	if restored > 0 {
		log.Printf("[buy-queue] §M11 启动恢复停机排队买单 %d 笔（SignalID 去重后，原 %d 笔）", restored, len(rows))
	}
}
