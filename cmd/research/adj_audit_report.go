// adj_audit_report.go §ADJ-OPS（2026-12-26）：复权数据质量只读看板 CLI。
//
// 用法：research [--db <db>] adj-audit-report [--json] [--as-of YYYYMMDD]
//
// 边界：
//  1. 纯只读：在 cmd/research/main.go 的 store.Open 之前分派；SQLite 以 mode=ro&_pragma=query_only(1)
//     打开，不建目录、不跑迁移、不写任何表；
//  2. 输出与 GET /api/data_quality/adj 同一份 store.AdjQualitySnapshot（schema adj-quality/v1）；
//  3. 缺库/读失败直接返回错误（非零退出），不伪造空快照或健康读数。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"quant-trading-v2/internal/store"
)

// adjAuditReportOptions 解析后的子命令参数。
type adjAuditReportOptions struct {
	JSON bool
	AsOf string
}

// openAdjReportRO 以 SQLite 只读 DSN 打开已有库文件（mode=ro&_pragma=query_only(1)）。
// 文件不存在时返回错误，绝不创建新文件。
func openAdjReportRO(dbPath string) (*store.DB, error) {
	p := strings.TrimSpace(dbPath)
	if p == "" {
		return nil, fmt.Errorf("缺少 --db 路径")
	}
	if _, err := os.Stat(p); err != nil {
		return nil, fmt.Errorf("数据库不存在或不可读: %w", err)
	}
	dsn := "file:" + filepath.ToSlash(p) + "?mode=ro&_pragma=query_only(1)"
	return store.OpenReadOnlyDSN(dsn)
}

// runAdjAuditReport 执行只读快照查询并写出 JSON；返回快照与错误。
func runAdjAuditReport(dbPath string, args []string, out *os.File) (store.AdjQualitySnapshot, error) {
	fs := flag.NewFlagSet("adj-audit-report", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	jsonOut := fs.Bool("json", true, "输出 JSON（当前唯一格式，保留开关兼容契约）")
	asOf := fs.String("as-of", "", "可选基准日 YYYYMMDD（缺省为北京墙钟今日）")
	// 解析参数并只读打开数据库，按 as-of 生成快照 JSON 输出。
	if err := fs.Parse(args); err != nil {
		return store.AdjQualitySnapshot{}, err
	}
	_ = jsonOut
	db, err := openAdjReportRO(dbPath)
	if err != nil {
		return store.AdjQualitySnapshot{}, err
	}
	defer db.Close()
	snap, err := db.AdjQualitySnapshot(strings.TrimSpace(*asOf))
	if err != nil {
		return snap, err
	}
	if out == nil {
		out = os.Stdout
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(snap); err != nil {
		return snap, err
	}
	return snap, nil
}

// cmdAdjAuditReport 是 main 分派入口：错误由 main 统一打日志并非零退出。
func cmdAdjAuditReport(dbPath string, args []string) error {
	_, err := runAdjAuditReport(dbPath, args, os.Stdout)
	return err
}
