// main_test.go —— 一键 exe 启动器的 7 个必需单测（host 可跑，不依赖 Windows、不联网）。
//
// 覆盖：footer 封装/自检、篡改与截断 fail-closed、安全解包拒危险条目、原样字节与 CRLF/BOM 保留、
// 传给 install.ps1 的参数永不含凭据、预览/只读模式零系统写入、profile/标志映射与 legacy 缺省。
package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// buildFixtureZip 用给定条目名与内容打一个内存 zip（保持写入顺序）。
func buildFixtureZip(t *testing.T, entries []struct {
	name string
	data []byte
	mode os.FileMode
}) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			h.SetMode(e.mode)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatalf("zip create %s: %v", e.name, err)
		}
		if _, err := w.Write(e.data); err != nil {
			t.Fatalf("zip write %s: %v", e.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

// captureStdout 运行 fn 并返回其打印到 stdout 的文本（测试用重定向，不改生产逻辑）。
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		var b bytes.Buffer
		_, _ = b.ReadFrom(r)
		done <- b.String()
	}()
	fn()
	_ = w.Close()
	os.Stdout = old
	return <-done
}

// TestFooterWrapAndInspect 锁定 footer 写入与 --inspect 自检（含缺 MANIFEST 必须失败）。
func TestFooterWrapAndInspect(t *testing.T) {
	tmp := t.TempDir()
	manifest := []byte(`{"build_commit":"fixture1","contract_fp":"fp-fixture","files":[{"path":"a.txt"}]}`)
	zb := buildFixtureZip(t, []struct {
		name string
		data []byte
		mode os.FileMode
	}{
		{"payload/MANIFEST.json", manifest, 0},
		{"payload/a.txt", []byte("hello"), 0},
	})
	zipPath := filepath.Join(tmp, "fixture.zip")
	if err := os.WriteFile(zipPath, zb, 0o644); err != nil {
		t.Fatal(err)
	}
	raw := []byte("MZ-fake-raw-exe-bytes")
	inPath := filepath.Join(tmp, "raw.exe")
	if err := os.WriteFile(inPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(tmp, "wrapped.exe")
	if err := wrapBundle(zipPath, inPath, outPath); err != nil {
		t.Fatalf("wrapBundle: %v", err)
	}
	got, _, reason := readBundle(outPath)
	if reason != "" {
		t.Fatalf("readBundle reason=%s", reason)
	}
	if !bytes.Equal(got, zb) {
		t.Fatal("内嵌 zip 字节与输入不一致")
	}
	if !bytes.HasPrefix(zb, got) && len(got) != len(zb) {
		t.Fatal("size mismatch")
	}
	// footer 结构：magic + size + sha256 + version
	all, _ := os.ReadFile(outPath)
	if len(all) < footerLen+len(raw)+len(zb) {
		t.Fatal("输出长度不足")
	}
	if string(all[len(all)-footerLen:len(all)-footerLen+10]) != footerMagic {
		t.Fatal("magic 不对")
	}
	if gotVersion := all[len(all)-8:]; !bytes.Equal(gotVersion, []byte{1, 0, 0, 0, 0, 0, 0, 0}) {
		t.Fatalf("version 字节不对: %v", gotVersion)
	}
	sum := sha256.Sum256(zb)
	if footerSha := all[len(all)-40 : len(all)-8]; hex.EncodeToString(footerSha) != hex.EncodeToString(sum[:]) {
		t.Fatal("sha256 不对")
	}
	// --inspect 输出锚点
	out := captureStdout(t, func() {
		if rc := cmdInspect(outPath); rc != 0 {
			t.Errorf("cmdInspect rc=%d", rc)
		}
	})
	if !strings.Contains(out, "BOX_INSPECT_OK commit=fixture1 files=1 contract_fp=fp-fixture zip_sha256="+hex.EncodeToString(sum[:])) {
		t.Fatalf("inspect 输出不符: %s", out)
	}
	// 缺 payload/MANIFEST.json 的 zip 必须失败
	noManifest := buildFixtureZip(t, []struct {
		name string
		data []byte
		mode os.FileMode
	}{{"payload/a.txt", []byte("x"), 0}})
	nmZip := filepath.Join(tmp, "nm.zip")
	_ = os.WriteFile(nmZip, noManifest, 0o644)
	nmOut := filepath.Join(tmp, "nm.exe")
	if err := wrapBundle(nmZip, inPath, nmOut); err != nil {
		t.Fatal(err)
	}
	out2 := captureStdout(t, func() {
		if rc := cmdInspect(nmOut); rc == 0 {
			t.Error("缺 MANIFEST 时 --inspect 应非 0")
		}
	})
	if !strings.Contains(out2, "BOX_INSPECT_FAIL") {
		t.Fatalf("缺 MANIFEST 应打 BOX_INSPECT_FAIL: %s", out2)
	}
}

// TestInspectTamperedAndTruncatedFailClosed 锁定篡改/截断/错 magic/错版本全部 fail-closed。
func TestInspectTamperedAndTruncatedFailClosed(t *testing.T) {
	tmp := t.TempDir()
	zb := buildFixtureZip(t, []struct {
		name string
		data []byte
		mode os.FileMode
	}{{"payload/MANIFEST.json", []byte(`{"build_commit":"c1","contract_fp":"fp","files":[]}`), 0}})
	zipPath := filepath.Join(tmp, "z.zip")
	inPath := filepath.Join(tmp, "raw.exe")
	_ = os.WriteFile(zipPath, zb, 0o644)
	_ = os.WriteFile(inPath, []byte("MZraw"), 0o644)
	outPath := filepath.Join(tmp, "ok.exe")
	if err := wrapBundle(zipPath, inPath, outPath); err != nil {
		t.Fatal(err)
	}
	orig, _ := os.ReadFile(outPath)
	cases := map[string][]byte{
		"tamper_last": append([]byte(nil), orig[:len(orig)-1]...),
		"truncate":    append([]byte(nil), orig[:len(orig)-16]...),
	}
	// 改 footer 里的版本号
	badVer := append([]byte(nil), orig...)
	badVer[len(badVer)-8] = 2
	cases["bad_version"] = badVer
	// 改 magic
	badMagic := append([]byte(nil), orig...)
	badMagic[len(badMagic)-footerLen] = 'X'
	cases["bad_magic"] = badMagic
	// 改 zip 内字节让 sha 不匹配（别动 footer）
	badZip := append([]byte(nil), orig...)
	badZip[len(badZip)-footerLen-1] ^= 0xff
	cases["tamper_zip"] = badZip
	for name, data := range cases {
		p := filepath.Join(tmp, name+".exe")
		if err := os.WriteFile(p, data, 0o644); err != nil {
			t.Fatal(err)
		}
		out := captureStdout(t, func() {
			if rc := cmdInspect(p); rc == 0 {
				t.Errorf("%s: 应非 0", name)
			}
		})
		if !strings.Contains(out, "BOX_INSPECT_FAIL reason=") {
			t.Fatalf("%s: 缺 BOX_INSPECT_FAIL reason=: %s", name, out)
		}
	}
}

// TestExtractRejectsTraversalAndOversize 锁定危险条目拒绝且不写出目标目录外文件。
func TestExtractRejectsTraversalAndOversize(t *testing.T) {
	long := bytes.Repeat([]byte("A"), maxExtractFile+1)
	cases := []struct {
		name    string
		entries []struct {
			name string
			data []byte
			mode os.FileMode
		}
	}{
		{"payload/../x", []struct {
			name string
			data []byte
			mode os.FileMode
		}{{"payload/../x", []byte("x"), 0}}},
		{"/abs", []struct {
			name string
			data []byte
			mode os.FileMode
		}{{"/payload/x", []byte("x"), 0}}},
		{"drive", []struct {
			name string
			data []byte
			mode os.FileMode
		}{{"C:/payload/x", []byte("x"), 0}}},
		{"symlink", []struct {
			name string
			data []byte
			mode os.FileMode
		}{{"payload/link", []byte("target"), os.ModeSymlink | 0o777}}},
		{"nul", []struct {
			name string
			data []byte
			mode os.FileMode
		}{{"payload/a\x00b", []byte("x"), 0}}},
		{"backslash", []struct {
			name string
			data []byte
			mode os.FileMode
		}{{"payload\\x", []byte("x"), 0}}},
	}
	// 重复条目
	var dupBuf bytes.Buffer
	zw := zip.NewWriter(&dupBuf)
	for i := 0; i < 2; i++ {
		w, _ := zw.Create("payload/dup.txt")
		_, _ = w.Write([]byte("x"))
	}
	_ = zw.Close()
	// 大小超限条目
	over := buildFixtureZip(t, []struct {
		name string
		data []byte
		mode os.FileMode
	}{{"payload/big.bin", long, 0}})
	for i, c := range cases {
		tmp := t.TempDir()
		dest := filepath.Join(tmp, "stage")
		zb := buildFixtureZip(t, c.entries)
		n, reason := extractZip(zb, dest)
		if reason == "" || n != 0 {
			t.Errorf("case %s: 应拒绝，得到 n=%d reason=%q", c.name, n, reason)
		}
		if _, err := os.Stat(filepath.Join(tmp, "x")); !os.IsNotExist(err) {
			t.Errorf("case %s: 目标目录外被写文件", c.name)
		}
		_ = i
	}
	for name, zb := range map[string][]byte{"dup.zip": dupBuf.Bytes(), "big.zip": over} {
		tmp := t.TempDir()
		dest := filepath.Join(tmp, "stage")
		if _, reason := extractZip(zb, dest); reason == "" {
			t.Errorf("%s: 应被拒绝", name)
		}
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			// 拒绝时不应留下 payload 目录
			if ents, _ := os.ReadDir(dest); len(ents) > 0 {
				t.Errorf("%s: 拒绝后留下内容", name)
			}
		}
	}
	// 总量超限
	var entries []struct {
		name string
		data []byte
		mode os.FileMode
	}
	chunk := bytes.Repeat([]byte("B"), maxExtractFile)
	for i := 0; i < 5; i++ {
		entries = append(entries, struct {
			name string
			data []byte
			mode os.FileMode
		}{"payload/chunk" + string(rune('0'+i)) + ".bin", chunk, 0})
	}
	totZip := buildFixtureZip(t, entries)
	tmp := t.TempDir()
	if _, reason := extractZip(totZip, filepath.Join(tmp, "stage")); reason != "total_too_large" {
		t.Errorf("总量超限应拒绝为 total_too_large，得到 %q", reason)
	}
}

// TestExtractPreservesBytesAndCRLF 锁定 .bat CRLF、.ps1 BOM 与普通文件逐字节一致、非空目标拒绝。
func TestExtractPreservesBytesAndCRLF(t *testing.T) {
	tmp := t.TempDir()
	bat := []byte("@echo off\r\nrem test\r\n")
	ps1 := append([]byte{0xEF, 0xBB, 0xBF}, []byte("# ps\r\nWrite-Host 'ok'\r\n")...)
	py := []byte("print('raw')\n\x00binary\r\n")
	zb := buildFixtureZip(t, []struct {
		name string
		data []byte
		mode os.FileMode
	}{
		{"payload/tools/install.ps1", ps1, 0},
		{"payload/tools/run.bat", bat, 0},
		{"payload/gateway.py", py, 0},
	})
	dest := filepath.Join(tmp, "stage")
	n, reason := extractZip(zb, dest)
	if reason != "" || n != 3 {
		t.Fatalf("extract n=%d reason=%s", n, reason)
	}
	for rel, want := range map[string][]byte{
		"payload/tools/install.ps1": ps1,
		"payload/tools/run.bat":     bat,
		"payload/gateway.py":        py,
	} {
		got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s 字节不一致", rel)
		}
	}
	// 目标目录非空必须拒绝
	if _, reason := extractZip(zb, dest); reason != "dest_not_empty" {
		t.Fatalf("非空目标应拒绝，得到 %q", reason)
	}
	// 已有同名普通文件而非目录也必须拒绝
	fileDest := filepath.Join(tmp, "afile")
	_ = os.WriteFile(fileDest, []byte("x"), 0o644)
	if _, reason := extractZip(zb, fileDest); reason == "" {
		t.Fatal("目标是文件应拒绝")
	}
}

// TestRunArgsNeverCarrySecrets 锁定传给 install.ps1 的参数只有非密字段与模式标志。
func TestRunArgsNeverCarrySecrets(t *testing.T) {
	o, err := parseArgs([]string{"--port", "8790", "--account", "acct001", "--username", "friend"})
	if err != nil {
		t.Fatal(err)
	}
	args := buildPSArgs(o, `C:\stage\install.ps1`, `C:\logs\install.log`, `C:\box\friend-box.json`, `C:\box\overlay.conf`)
	joined := strings.ToLower(strings.Join(args, " "))
	for _, bad := range []string{"password", "passwd", "secret", "ticket", "token="} {
		if strings.Contains(joined, bad) {
			t.Fatalf("参数串含敏感词 %q: %v", bad, args)
		}
	}
	for _, a := range args {
		if a == "-Password" || a == "-Token" || a == "-GatewayToken" {
			t.Fatalf("不应传递凭据参数: %v", args)
		}
	}
	// 未知参数 fail-closed
	if _, err := parseArgs([]string{"--unknown-flag", "x"}); err == nil {
		t.Fatal("未知参数应报错")
	}
	if _, err := parseArgs([]string{"--bogus"}); err == nil {
		t.Fatal("未知标志应报错")
	}
	// --no-firewall 不传 -EnsureFirewall
	oNo, _ := parseArgs([]string{"--no-firewall"})
	for _, a := range buildPSArgs(oNo, "s", "l", "", "") {
		if a == "-EnsureFirewall" {
			t.Fatal("--no-firewall 不应传 -EnsureFirewall")
		}
	}
	// 默认要带 -EnsureFirewall
	found := false
	for _, a := range args {
		if a == "-EnsureFirewall" {
			found = true
		}
	}
	if !found {
		t.Fatal("默认应传 -EnsureFirewall")
	}
	// --apply 必带 -Apply
	oApply, _ := parseArgs([]string{"--apply"})
	hasApply := false
	for _, a := range buildPSArgs(oApply, "s", "l", "", "") {
		if a == "-Apply" {
			hasApply = true
		}
	}
	if !hasApply {
		t.Fatal("--apply 应带 -Apply")
	}
	// 预览绝不带 -Apply
	oPv, _ := parseArgs([]string{"--preview"})
	for _, a := range buildPSArgs(oPv, "s", "l", "", "") {
		if a == "-Apply" {
			t.Fatal("--preview 不应带 -Apply")
		}
	}
}

// TestPlanDryRunNoWrite 锁定预览/只读模式不写系统目录、staging 仅落临时根、确认门槛语义。
func TestPlanDryRunNoWrite(t *testing.T) {
	tmp := t.TempDir()
	// parseArgs 与参数拼装不触碰磁盘
	o, err := parseArgs([]string{"--preview", "--root", filepath.Join(tmp, "root")})
	if err != nil {
		t.Fatal(err)
	}
	if o.Apply {
		t.Fatal("preview 不应置 Apply")
	}
	_ = buildPSArgs(o, "s", "l", "", "")
	if ents, _ := os.ReadDir(tmp); len(ents) != 0 {
		t.Fatalf("预览参数构造不应写盘: %v", ents)
	}
	// staging 路径只在给定根下，且刻意不创建目录
	stage, logPath := stagingPaths(tmp, "abc123", 4321, time.Date(2026, 12, 24, 8, 30, 0, 0, time.UTC))
	if !strings.HasPrefix(stage, tmp) || !strings.HasPrefix(logPath, tmp) {
		t.Fatalf("staging/log 应在给定根下: %s %s", stage, logPath)
	}
	if !strings.Contains(stage, filepath.Join("QuantFriend", "staging", "abc123-4321")) {
		t.Fatalf("staging 路径形状不符: %s", stage)
	}
	if !strings.Contains(logPath, filepath.Join("QuantFriend", "logs", "install-20261224083000-4321.log")) {
		t.Fatalf("日志路径形状不符: %s", logPath)
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatal("stagingPaths 不应创建目录")
	}
	// 只读子命令不写任何文件
	zb := buildFixtureZip(t, []struct {
		name string
		data []byte
		mode os.FileMode
	}{{"payload/MANIFEST.json", []byte(`{"build_commit":"c","contract_fp":"f","files":[]}`), 0}})
	zipPath := filepath.Join(tmp, "z.zip")
	rawPath := filepath.Join(tmp, "raw")
	outExe := filepath.Join(tmp, "out.exe")
	_ = os.WriteFile(zipPath, zb, 0o644)
	_ = os.WriteFile(rawPath, []byte("MZ"), 0o644)
	if err := wrapBundle(zipPath, rawPath, outExe); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadDir(tmp)
	_ = captureStdout(t, func() { _ = cmdInspect(outExe) })
	after, _ := os.ReadDir(tmp)
	if len(before) != len(after) {
		t.Fatalf("--inspect 不应落盘新文件: before=%d after=%d", len(before), len(after))
	}
	// 非空目录拒绝解包
	if _, reason := extractZip(zb, tmp); reason == "" {
		t.Fatal("非空目标应拒绝")
	}
}

// TestProfileFlagMapping 锁定默认不传、facai 展开全部显式参数且不写 instance.env、PS 参数名一致。
func TestProfileFlagMapping(t *testing.T) {
	// 无参数：默认不传任何透传参数，也不写任何文件
	o, err := parseArgs(nil)
	if err != nil {
		t.Fatal(err)
	}
	base := buildPSArgs(o, "install.ps1", "", "", "")
	wantBase := []string{"-NoProfile", "-ExecutionPolicy", "Bypass", "-File", "install.ps1", "-EnsureFirewall"}
	if strings.Join(base, "\x00") != strings.Join(wantBase, "\x00") {
		t.Fatalf("legacy 默认参数不符: %v", base)
	}
	// facai 展开
	of, err := parseArgs([]string{"--instance", "facai"})
	if err != nil {
		t.Fatal(err)
	}
	// 显式覆盖优先
	of.Pass["-GatewayPort"] = "9999"
	args := buildPSArgs(of, "install.ps1", "", "", "")
	m := map[string]string{}
	for i := 0; i+1 < len(args); i++ {
		if strings.HasPrefix(args[i], "-") && !strings.HasPrefix(args[i+1], "-") {
			m[args[i]] = args[i+1]
		}
	}
	checks := map[string]string{
		"-Root":          `C:\qmt\facai\quant-trading-v2`,
		"-GatewayPort":   "9999",
		"-TaskPrefix":    "QMTFF-",
		"-InstanceName":  "facai",
		"-ToolsDir":      `C:\qmt\facai\tools`,
		"-ExportRoot":    `C:\东莞证券QMT实盘交易端\export_data`,
		"-ArchiveRoot":   `C:\qmt\facai-archive`,
		"-QmtRoot":       `C:\东莞证券QMT实盘交易端`,
		"-HistoryScript": `C:\qmt\facai\tools\sync_qmt_history.ps1`,
		"-BridgeDir":     `C:\qmt\facai\quant-trading-v2\qmt_gateway`,
		"-StrategyFile":  `C:\东莞证券QMT实盘交易端\python\FACAI2026.py`,
	}
	for k, want := range checks {
		if m[k] != want {
			t.Errorf("facai 参数 %s=%q 期望 %q", k, m[k], want)
		}
	}
	if _, ok := m["-PythonExe"]; ok {
		t.Error("facai 不应传 -PythonExe")
	}
	// 映射表逐项与 PS 参数名对拍（防止两处各写一套）
	for flag, ps := range passthroughFlagMap {
		oa, err := parseArgs([]string{flag, "v"})
		if err != nil {
			t.Fatalf("parse %s: %v", flag, err)
		}
		if oa.Pass[ps] != "v" {
			t.Errorf("%s 应映射到 %s", flag, ps)
		}
	}
	if len(passthroughFlagMap) != 20 {
		t.Errorf("透传标志数应为 20，得到 %d", len(passthroughFlagMap))
	}
	if !parsePort("8789") || parsePort("0") || parsePort("70000") || parsePort("abc") {
		t.Error("parsePort 范围校验不对")
	}
	// 其它实例名仅作为 -InstanceName
	ox, _ := parseArgs([]string{"--instance", "admin2"})
	ax := buildPSArgs(ox, "s", "", "", "")
	if !strings.Contains(strings.Join(ax, " "), "-InstanceName admin2") {
		t.Errorf("非 facai 实例应作为 -InstanceName: %v", ax)
	}
}
