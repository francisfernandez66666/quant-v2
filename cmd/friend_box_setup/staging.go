// staging.go —— staging 与日志路径选择。
//
// 规则：staging = %ProgramData%\QuantFriend\staging\<commit>-<pid>；
// 日志 = %ProgramData%\QuantFriend\logs\install-<ts>-<pid>.log（经 -LogPath 传给 install.ps1）。
// staging 与日志目录分离，PASS 删 staging 时日志仍保留用于排障。
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// programDataRoot 返回 ProgramData 根目录；非 Windows 宿主回落到临时目录便于测试。
func programDataRoot() string {
	if v := os.Getenv("ProgramData"); v != "" {
		return v
	}
	if v := os.Getenv("PROGRAMDATA"); v != "" {
		return v
	}
	return os.TempDir()
}

// stagingPaths 生成一次安装的 staging 目录与日志文件绝对路径。
func stagingPaths(baseDir, commit string, pid int, now time.Time) (stage, logPath string) {
	root := baseDir
	if root == "" {
		root = programDataRoot()
	}
	stage = filepath.Join(root, "QuantFriend", "staging", fmt.Sprintf("%s-%d", sanitizeCommit(commit), pid))
	logPath = filepath.Join(root, "QuantFriend", "logs", fmt.Sprintf("install-%s-%d.log", now.Format("20060102150405"), pid))
	return
}

// sanitizeCommit 只保留 commit 的字母数字短串，避免路径穿越。
func sanitizeCommit(c string) string {
	if c == "" {
		return "unknown"
	}
	out := make([]byte, 0, len(c))
	for i := 0; i < len(c); i++ {
		ch := c[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' {
			out = append(out, ch)
		}
	}
	if len(out) == 0 {
		return "unknown"
	}
	return string(out)
}

// ensureDir 创建目录（供实际运行路径使用，预览/校验模式不调用）。
func ensureDir(dir string) error {
	return os.MkdirAll(dir, 0o755)
}
