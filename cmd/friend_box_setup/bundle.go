// bundle.go —— exe 尾部封装（footer）的唯一实现。
//
// 格式：裸 exe 字节 + zip 字节 + footer（58 字节）：
//
//	magic "QMTBOXEXE1"(10) + uint64 LE zipSize + [32]byte sha256(zip) + uint64 LE formatVersion(1)。
//
// 构建脚本与运行时共用本文件的读写与校验，禁止第二处抄写 magic/字节序。
package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// 尾部格式常量：magic、版本与长度都在此唯一定义。
const (
	footerMagic   = "QMTBOXEXE1"
	footerVersion = uint64(1)
	footerLen     = 10 + 8 + 32 + 8
	maxBundleSize = 1 << 30 // 1 GiB 上限，防坏 footer 导致巨额分配
)

// footer 解析后的元数据。
type footer struct {
	ZipSize  uint64
	ZipSHA   [32]byte
	Version  uint64
	ZipStart int64
}

// wrapBundle 读取裸 exe 与 zip，校验 zip 是合法压缩包后追加 footer 写出。
func wrapBundle(zipPath, inPath, outPath string) error {
	raw, err := os.ReadFile(inPath)
	if err != nil {
		return fmt.Errorf("read input: %w", err)
	}
	zb, err := os.ReadFile(zipPath)
	if err != nil {
		return fmt.Errorf("read zip: %w", err)
	}
	if len(zb) == 0 {
		return fmt.Errorf("zip empty")
	}
	if _, err := zip.NewReader(bytes.NewReader(zb), int64(len(zb))); err != nil {
		return fmt.Errorf("invalid zip: %w", err)
	}
	sum := sha256.Sum256(zb)
	var f [footerLen]byte
	copy(f[0:10], footerMagic)
	binary.LittleEndian.PutUint64(f[10:18], uint64(len(zb)))
	copy(f[18:50], sum[:])
	binary.LittleEndian.PutUint64(f[50:58], footerVersion)
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}
	out, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := out.Write(raw); err != nil {
		return err
	}
	if _, err := out.Write(zb); err != nil {
		return err
	}
	if _, err := out.Write(f[:]); err != nil {
		return err
	}
	return out.Close()
}

// readBundle 从 exe 路径读取并校验 footer 与 zip 字节，返回 zip 内容。
// 任何一步不符都返回 ASCII reason，由调用方统一打印 BOX_INSPECT_FAIL / BOX_EXTRACT_FAIL。
func readBundle(path string) ([]byte, *footer, string) {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return nil, nil, "file_unreadable"
	}
	size := st.Size()
	if size < footerLen {
		return nil, nil, "footer_truncated"
	}
	fh, err := os.Open(path)
	if err != nil {
		return nil, nil, "file_unreadable"
	}
	defer fh.Close()
	var f [footerLen]byte
	if _, err := fh.ReadAt(f[:], size-footerLen); err != nil {
		return nil, nil, "footer_truncated"
	}
	if string(f[0:10]) != footerMagic {
		return nil, nil, "footer_magic"
	}
	zipped := binary.LittleEndian.Uint64(f[10:18])
	var want [32]byte
	copy(want[:], f[18:50])
	ver := binary.LittleEndian.Uint64(f[50:58])
	if ver != footerVersion {
		return nil, nil, "footer_version"
	}
	if zipped == 0 || zipped > uint64(size-footerLen) || zipped > maxBundleSize {
		return nil, nil, "zip_size_invalid"
	}
	zb := make([]byte, zipped)
	start := size - footerLen - int64(zipped)
	if _, err := fh.ReadAt(zb, start); err != nil {
		return nil, nil, "zip_read_failed"
	}
	got := sha256.Sum256(zb)
	if got != want {
		return nil, nil, "zip_sha_mismatch"
	}
	return zb, &footer{ZipSize: zipped, ZipSHA: want, Version: ver, ZipStart: start}, ""
}

// manifestMeta 是 --inspect 需要的 MANIFEST.json 子集。
type manifestMeta struct {
	BuildCommit string     `json:"build_commit"`
	ContractFP  string     `json:"contract_fp"`
	Files       []struct{} `json:"files"`
}

// inspectZipMeta 在内存中打开 zip，读取 payload/MANIFEST.json 元数据（不落盘、不做逐文件 SHA）。
func inspectZipMeta(zb []byte) (*manifestMeta, string) {
	zr, err := zip.NewReader(bytes.NewReader(zb), int64(len(zb)))
	if err != nil {
		return nil, "zip_unreadable"
	}
	for _, f := range zr.File {
		if f.Name != "payload/MANIFEST.json" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, "manifest_invalid"
		}
		b, err := io.ReadAll(io.LimitReader(rc, 8<<20))
		rc.Close()
		if err != nil {
			return nil, "manifest_invalid"
		}
		var m manifestMeta
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, "manifest_invalid"
		}
		if m.BuildCommit == "" || m.ContractFP == "" {
			return nil, "manifest_invalid"
		}
		return &m, ""
	}
	return nil, "manifest_missing"
}

// zipSHA256Hex 统一把 32 字节摘要转成小写十六进制。
func zipSHA256Hex(sum [32]byte) string {
	return hex.EncodeToString(sum[:])
}
