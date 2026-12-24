// extract.go —— 内嵌 zip 的安全解包。
//
// 安全边界同样写成断言：只允许 payload/ 前缀；拒绝 ..、绝对路径、盘符、NUL、符号链接、
// 重复条目；单文件 ≤20MB、总量 ≤80MB、条目 ≤500；目标目录必须为空或不存在；
// 写出时按原始字节，不做换行转换（.bat 的 CRLF 与 .ps1 的 BOM 必须逐字节保留）。
package main

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const (
	maxExtractFile  = 20 << 20
	maxExtractTotal = 80 << 20
	maxExtractFiles = 500
)

// extractZip 把 zip 字节安全解包到 dest，返回写出的普通文件数与空字符串 reason（成功时）。
func extractZip(zb []byte, dest string) (int, string) {
	// 目标目录存在且非空直接拒绝，避免覆盖历史 staging 或用户目录。
	if st, err := os.Stat(dest); err == nil {
		if !st.IsDir() {
			return 0, "dest_not_dir"
		}
		ents, err := os.ReadDir(dest)
		if err != nil {
			return 0, "dest_unreadable"
		}
		if len(ents) > 0 {
			return 0, "dest_not_empty"
		}
	} else if !os.IsNotExist(err) {
		return 0, "dest_unreadable"
	}
	zr, err := zip.NewReader(bytes.NewReader(zb), int64(len(zb)))
	if err != nil {
		return 0, "zip_unreadable"
	}
	if len(zr.File) > maxExtractFiles {
		return 0, "too_many_entries"
	}
	seen := map[string]bool{}
	var total uint64
	type outFile struct {
		abs  string
		data []byte
	}
	var files []outFile
	absDest, err := filepath.Abs(dest)
	if err != nil {
		return 0, "dest_invalid"
	}
	payloadRoot := filepath.Join(absDest, "payload")
	for _, f := range zr.File {
		name := f.Name
		if strings.ContainsRune(name, 0) {
			return 0, "name_nul"
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return 0, "symlink_rejected"
		}
		// zip 规范允许 / 作为分隔符；反斜杠一律按危险名拒绝。
		if strings.Contains(name, "\\") {
			return 0, "name_backslash"
		}
		clean := path.Clean(name)
		if strings.HasPrefix(name, "/") || (len(name) >= 2 && name[1] == ':') || strings.HasPrefix(clean, "/") {
			return 0, "absolute_path"
		}
		if clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/../") {
			return 0, "path_traversal"
		}
		if !strings.HasPrefix(clean, "payload/") && clean != "payload" {
			return 0, "outside_payload"
		}
		if strings.HasSuffix(name, "/") || f.FileInfo().IsDir() {
			continue
		}
		if clean == "payload" || clean == "" {
			return 0, "invalid_name"
		}
		if seen[clean] {
			return 0, "duplicate_entry"
		}
		seen[clean] = true
		if f.UncompressedSize64 > maxExtractFile {
			return 0, "file_too_large"
		}
		rc, err := f.Open()
		if err != nil {
			return 0, "entry_unreadable"
		}
		b, err := io.ReadAll(io.LimitReader(rc, maxExtractFile+1))
		rc.Close()
		if err != nil {
			return 0, "entry_unreadable"
		}
		if len(b) > maxExtractFile {
			return 0, "file_too_large"
		}
		total += uint64(len(b))
		if total > maxExtractTotal {
			return 0, "total_too_large"
		}
		rel := strings.TrimPrefix(clean, "payload/")
		if rel == "" || strings.HasPrefix(rel, "../") || strings.Contains(rel, "/../") {
			return 0, "path_traversal"
		}
		final := filepath.Join(payloadRoot, filepath.FromSlash(rel))
		if final != payloadRoot && !strings.HasPrefix(final, payloadRoot+string(os.PathSeparator)) {
			return 0, "path_traversal"
		}
		files = append(files, outFile{abs: final, data: b})
	}
	// 所有校验通过后才动磁盘，拒绝时不留下半份解包结果。
	if err := os.MkdirAll(payloadRoot, 0o755); err != nil {
		return 0, "mkdir_failed"
	}
	n := 0
	for _, of := range files {
		if err := os.MkdirAll(filepath.Dir(of.abs), 0o755); err != nil {
			return 0, "mkdir_failed"
		}
		if err := os.WriteFile(of.abs, of.data, 0o644); err != nil {
			return 0, "write_failed"
		}
		n++
	}
	return n, ""
}
