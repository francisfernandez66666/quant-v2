// Package store — SQLite 历史数据存储层（B 阶段数据地基）。
// 基于纯 Go 驱动 modernc.org/sqlite（无 cgo），存放 Tushare 历史数据（日线/复权因子/
// 每日指标/涨跌停/财务指标/利润表/现金流/指数）与研究产物。
// 仅服务离线研究链路（dataload/回测/因子/自动研究），交易时段的实时数据仍走内存 JSON。
// （Package store is the SQLite historical-data persistence layer for the Phase-B data foundation,
// built on the pure-Go modernc.org/sqlite driver (no cgo). It holds Tushare history used only by the
// offline research chain; realtime trading data keeps flowing through in-memory JSON as before.）
package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	_ "modernc.org/sqlite" // 纯 Go SQLite 驱动（driver 名 "sqlite"）
)

// DB 历史数据存储句柄。
// （DB wraps the research database handle.）
type DB struct {
	db *sql.DB // SQLite 数据库连接
	// costGuardDrops §N-6（2026-09-22 傍晚批复验）：实盘对账 upsert 里「本地含费成本优先」守卫
	// 丢弃快照值的累计次数（进程内计数，重启归零）。放在实例上而非包级全局：计数与库连接同
	// 生命周期，测试可对各自 DB 独立断言。本批主题是「静默失效」——保护本身也不许静默生效。
	costGuardDrops atomic.Int64
	// eventBasisAborted §ADJ-BASIS（2026-09-23）：backtest_event_results 的口径位主键重建被
	// 「行数守恒」守卫中止（或服务启动时读到未知表形态）时置真。真 = 本库该表**没有**可用的
	// adj_basis 键列，此时读写侧一律走保守路径（见 backtest_jobs.go / emotion_matrix.go）：
	// 读恒判未命中、写直接拒绝并留痕——宁可整轮重算，也绝不把改前旧行当新结果报出去。
	// 中止只影响回测缓存命中率，不影响交易路径，故 Open 不返回错误（应用照常启动）。
	// English: set when the basis-in-PK rebuild was aborted by the row-conservation guard. Readers
	// then always miss and writers refuse, so a half-migrated cache fails toward recomputation
	// instead of serving pre-fix rows as fresh results; the app still starts.
	eventBasisAborted bool
	// eventBasisReason 中止原因（仅 eventBasisAborted 为真时有意义，日志/错误信息用）。
	eventBasisReason string
	// eventBasisWarn 口径位相关告警的日志去重（读/写/情绪矩阵各一次，防逐事件、逐请求刷屏）。
	eventBasisWarnRead   sync.Once
	eventBasisWarnWrite  sync.Once
	eventBasisWarnMatrix sync.Once
	// §FLOW-INGEST-PUSH：惰性建 5 表（按 DB 实例，不跨库共享；失败不永久缓存，可重试）。
	flowIngestMu    sync.Mutex
	flowIngestReady bool
}

// Open 打开（必要时创建）研究数据库并初始化表结构。
// （Open opens (creating if needed) the research DB and initializes the schema.）
func Open(dbPath string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("store mkdir: %v", err)
	}
	// §ADJ-OPS 并发迁移串行化（2026-12-26 生产复盘）：quant 与 quant-research 同时重启时
	// 两进程并发执行 Open 的建表/补列迁移，SQLite 会报 duplicate column / schema changed /
	// database is locked，导致 quant 整个研究库接入失败。以库旁 .migrate.lock 的跨进程 flock
	// 串行化整段 Open 迁移（含 ensure*Column 与 schemaVersion 盖戳）；后到者等待后看到最新列面。
	lockPath := dbPath + ".migrate.lock"
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("store migrate lock open %s: %v", lockPath, err)
	}
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		_ = lockFile.Close()
		return nil, fmt.Errorf("store migrate lock flock %s: %v", lockPath, err)
	}
	defer func() {
		_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
		_ = lockFile.Close()
	}()
	// busy_timeout 避免多进程（dataload 与回测）并发写时报 database is locked；
	// WAL 提升并发读写吞吐。English: busy_timeout avoids "database is locked" across the
	// dataload/backtest processes; WAL boosts concurrent read/write throughput.
	// §W4-c journal_size_limit：WAL 收尾后自动截断到 64MB，防夜间大批量装载后 -wal 滞留膨胀
	dsn := dbPath + "?_pragma=busy_timeout(30000)&_pragma=journal_mode(WAL)&_pragma=journal_size_limit(67108864)&_txlock=immediate"
	// §TEST-JOURNAL（2026-10-24 本机实录，测试缝）：沙箱/安全中心策略把**一切 file-delete** 拦掉时，
	// WAL 的 -wal/-shm 文件删不掉 ⇒ 任何 SQLite 写操作都报 `disk I/O error`（10 / 扩展码 2570），
	// 连系统 `sqlite3` CLI 执行 `create table` 都同样失败——是文件系统策略问题，不是 Go 侧缺陷。
	// 现场判据：stderr 里出现 `delete …/xxx.db-journal (rule: …)` 就是这一族。
	// 处置：显式设置 `QT_SQLITE_JOURNAL_MODE=MEMORY|OFF` 时改用不落 journal 文件的模式（这两档
	// 不产生额外文件，因而没有删除动作）。**只接受这两个值**，其余一律忽略并保持 WAL——
	// 防止有人拿它当"随便调 journal"的旋钮。生产环境不设该变量，行为与改前逐字相同。
	// 代价（写清楚，别当免费午餐）：MEMORY/OFF 下进程崩溃会丢掉未提交事务的原子性保证，
	// 只适合测试与一次性脚本，绝不能用于带真实持仓的运行实例。
	// English: §TEST-JOURNAL — when the sandbox forbids every file-delete, WAL's -wal/-shm cannot be
	// removed and *any* SQLite write fails with disk I/O error (also reproduced with the system
	// `sqlite3` CLI, so it is a filesystem-policy problem, not a Go bug). Setting
	// QT_SQLITE_JOURNAL_MODE=MEMORY|OFF switches to a mode that writes no journal file. Only those two
	// values are honoured; unset (production) keeps WAL byte-for-byte. MEMORY/OFF trades away
	// crash-atomicity — test/one-shot use only.
	if jm := strings.ToLower(strings.TrimSpace(os.Getenv("QT_SQLITE_JOURNAL_MODE"))); jm == "memory" || jm == "off" {
		// 事务起点统一 immediate（§FLOW-INGEST-PUSH：ingest 必须先取写锁再读状态/写批次），
		// 避免 deferred 事务读升级写时在 WAL 下互相撞 SQLITE_BUSY。
		dsn = dbPath + "?_pragma=busy_timeout(30000)&_pragma=journal_mode(" + strings.ToUpper(jm) + ")&_txlock=immediate"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store open %s: %v", dbPath, err)
	}
	// 连接池收敛为少量连接：SQLite 单写者模型下并发连接反而放大锁竞争。
	db.SetMaxOpenConns(4)
	d := &DB{db: db}
	if err := d.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	// §CANCEL-STATE：老库补三列（幂等）。放在 Open 里而不是各写路径里，避免"只在某条路径才建列"的半态。
	if err := d.ensureOrderCancelColumns(); err != nil {
		db.Close()
		return nil, err
	}
	// §ORDER-STATE-PULL（2026-10-30）：重发闸列（终态信号的当日重发禁令），与撤单留痕同批补列。
	if err := d.ensureOrderRetryBlockColumn(); err != nil {
		db.Close()
		return nil, err
	}
	// §P1-1（2026-10-30）：signal_decisions 补在途占用明细列（老库）。
	if err := d.ensureSignalDecisionColumns(); err != nil {
		db.Close()
		return nil, err
	}
	// §SIGNAL-WATCH（2026-12-16）：信号活性登记表（惰性 DDL，不动 schemaVersion）。
	if err := d.ensureSignalLiveTable(); err != nil {
		db.Close()
		return nil, err
	}
	// §SCHEMA-VERSION（2026-10-26，旧审计 F10）：所有迁移都是幂等加列；用 PRAGMA user_version
	// 给库一个可读版本号。旧库(0)自动抬到当前；未来版本(>current)拒绝启动，避免旧二进制
	// 对着新 schema 静默跑。English: stamp PRAGMA user_version after idempotent migrations;
	// refuse to open a DB written by a newer schema.
	if err := d.ensureSchemaVersion(); err != nil {
		db.Close()
		return nil, err
	}
	// §L2 F2-①（2026-11-13 owner 裁决「要全部做完」）：遗留全局桶归档迁移——
	// 把 real_positions 里 user_id='' 的历史串号温床整批搬进留档表（**不是删库**：
	// 行一字不改地留档，可随时人工回查），主表此后不再有全局行。
	// 放在所有 ensure*Column 之后：SELECT * 的列面此时才完整。幂等：无全局行即 no-op。
	// 写入侧同步封口（scopedWrite 403 / strict reconcile 不 claim 全局行 / ApplyRealFill
	// 归属必带账号），主表不会再长出新的 user_id='' 行；CHECK 约束需整表重建，
	// 本批不做（live.db 上周五盘日重建风险 > 收益），写入侧强制已达成同一目标。
	if err := d.archiveLegacyGlobalRealPositions(); err != nil {
		db.Close()
		return nil, fmt.Errorf("store migrate archive legacy global positions: %w", err)
	}
	// §D-5（GAP_VERIFY_20260917_PM）库文件权限 0600：trading.db/live.db 含 LLM 密钥池与 QMT token
	// 的 KV 快照，默认 0644 在共享主机/备份外泄面过大。auth.json 0600 先例（§A3）同口径收口。
	// -wal/-shm 旁文件同样处理（WAL 下常驻）。个别平台 chmod 不支持时静默跳过。
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		_ = os.Chmod(p, 0o600)
	}
	return d, nil
}

// schemaVersion 当前 schema 版本（迁移全部幂等加列，版本号用于读侧自证与防旧二进制开新库）。
//
// 规则（§W-05，2026-10-29）：**每次新增列/表/或语义变更必须 +1；只加索引不加。**
// 从 1 起一直没动过而迁移一直在加列 ⇒ "拒绝旧代码开新库"这道守卫此前从未生效
// （旧二进制 + 新 schema 静默共存）。2 = 本批（T 回合新增 regime/vol/stop 字段的语义位）。
// English: bump on incompatible/semantic migrations (new column/table/semantics); index-only changes do not bump.
const schemaVersion = 2

// ensureSchemaVersion 读 PRAGMA user_version：旧库抬到当前；新库直接拒绝。
func (d *DB) ensureSchemaVersion() error {
	var cur int
	if err := d.db.QueryRow(`PRAGMA user_version`).Scan(&cur); err != nil {
		return fmt.Errorf("store schema version read: %w", err)
	}
	if cur > schemaVersion {
		return fmt.Errorf("store schema version %d 高于本二进制支持的 %d（拒绝旧代码开新库）", cur, schemaVersion)
	}
	if cur == schemaVersion {
		return nil
	}
	if _, err := d.db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
		return fmt.Errorf("store schema version set: %w", err)
	}
	// §W-05 自检：写完必须读回等于当前版本。放在这里而不是 migrate() 末尾——调用顺序是
	// migrate() → ensureOrderCancelColumns() → 本函数，migrate 结束时版本号还没写，放那儿必然误报。
	// 这条挡的是"PRAGMA 静默没生效"（只读库/被包装的驱动），那会让下一轮又当老库重跑迁移。
	var after int
	if err := d.db.QueryRow(`PRAGMA user_version`).Scan(&after); err != nil {
		return fmt.Errorf("store schema version verify: %w", err)
	}
	if after != schemaVersion {
		return fmt.Errorf("store schema version 写入未生效：期望 %d 实得 %d", schemaVersion, after)
	}
	return nil
}

// SchemaVersion 返回库当前 schema 版本（0=未标记/老库）。
func (d *DB) SchemaVersion() int {
	var v int
	if err := d.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return 0
	}
	return v
}

// Close 关闭数据库。
// （Close closes the database.）
func (d *DB) Close() error { return d.db.Close() }

// Ping 只读探活（§F-13 /readyz 的 db 依赖位）。SQLite 本地文件，正常情况下立即返回。
func (d *DB) Ping() error { return d.db.Ping() }
