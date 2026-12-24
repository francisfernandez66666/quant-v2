// main.go —— 朋友 QMT 盒子一键 .exe 的 Go 启动器（stdlib-only）。
//
// 职责：剥离/校验尾部 zip footer；--wrap/--inspect/--extract 构建与排障子命令；
// 正常双击时提权、解包到 staging、发现同目录 sidecar 路径，然后调 install.ps1。
// 硬边界：不 import net/http、不读取 profile/ticket/conf 内容、不处理任何口令或 token。
package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"quant-trading-v2/internal/cntime"
)

// buildCommit 由构建脚本用 -ldflags "-X main.buildCommit=<sha>" 注入，与包 MANIFEST 同值。
var buildCommit = "dev"

var pidNow = os.Getpid

func main() {
	os.Exit(runMain(os.Args[1:]))
}

// runMain 是 testable 入口：解析参数、分派子命令、输出纯 ASCII 锚点并返回退出码。
func runMain(args []string) int {
	o, err := parseArgs(args)
	if err != nil {
		fmt.Printf("BOX_SETUP_RESULT=ABORT exit=3 reason=bad_args detail=%s\n", err.Error())
		return 3
	}
	// 子命令：wrap / inspect / extract 永不提权、不触碰系统目录。
	if o.Wrap {
		if err := wrapBundle(o.ZipPath, o.InPath, o.Out); err != nil {
			fmt.Printf("BOX_WRAP_FAIL reason=bundle_error detail=%s\n", err.Error())
			return 3
		}
		zb, err := os.ReadFile(o.ZipPath)
		if err != nil {
			fmt.Printf("BOX_WRAP_FAIL reason=read_back_failed\n")
			return 3
		}
		fmt.Printf("BOX_WRAP_OK zip_bytes=%d zip_sha256=%s\n", len(zb), zipSHA256Hex(sha256Sum(zb)))
		return 0
	}
	if o.Inspect != "" {
		return cmdInspect(o.Inspect)
	}
	if o.Extract != "" {
		return cmdExtract(o.Extract, o.Out)
	}
	// 安装流程：非 Windows / 预览 / 明确 --no-elevate 之外，需要管理员时重新提权。
	if !o.Elevated && !o.NoElevate && !o.Preview && !isElevated() {
		ok, code, err := relaunchElevated(os.Args[1:])
		if err != nil {
			fmt.Printf("BOX_SETUP_RESULT=ABORT exit=3 reason=elevation_failed\n")
			return 3
		}
		if ok {
			return code
		}
	}
	return runInstallFlow(o)
}

// cmdInspect 只读校验 exe 并在内存里检查内嵌 MANIFEST.json。
func cmdInspect(path string) int {
	zb, _, reason := readBundle(path)
	if reason != "" {
		fmt.Printf("BOX_INSPECT_FAIL reason=%s\n", reason)
		return 3
	}
	meta, reason := inspectZipMeta(zb)
	if reason != "" {
		fmt.Printf("BOX_INSPECT_FAIL reason=%s\n", reason)
		return 3
	}
	sum := sha256Sum(zb)
	fmt.Printf("BOX_INSPECT_OK commit=%s files=%d contract_fp=%s zip_sha256=%s\n",
		meta.BuildCommit, len(meta.Files), meta.ContractFP, zipSHA256Hex(sum))
	return 0
}

// cmdExtract 校验 footer 后安全解包内嵌 zip 到 out（目标须为空或不存在）。
func cmdExtract(path, out string) int {
	if out == "" {
		fmt.Printf("BOX_EXTRACT_FAIL reason=out_missing\n")
		return 3
	}
	zb, _, reason := readBundle(path)
	if reason != "" {
		fmt.Printf("BOX_EXTRACT_FAIL reason=%s\n", reason)
		return 3
	}
	n, reason := extractZip(zb, out)
	if reason != "" {
		fmt.Printf("BOX_EXTRACT_FAIL reason=%s\n", reason)
		return 3
	}
	fmt.Printf("BOX_EXTRACT_OK files=%d dest=%s\n", n, out)
	return 0
}

// runInstallFlow 执行完整安装流程：解包 → 预览/确认 → Apply → 判读日志。
func runInstallFlow(o *Options) int {
	dir := exeDir()
	profile, tunnel := discoverSidecars(dir, o.ProfilePath, o.TunnelConf)
	mode := "interactive"
	if profile != "" {
		mode = "profile"
	}
	fmt.Printf("BOX_SETUP_MODE=%s\n", mode)
	if profile != "" {
		fmt.Printf("BOX_PROFILE_FOUND=1 path=%s\n", profile)
	}
	if tunnel != "" {
		fmt.Printf("BOX_TUNNEL_CONF_FOUND=1 path=%s\n", tunnel)
	}
	// 解包校验：读自身尾部 footer 并取得内嵌 zip。
	self, err := os.Executable()
	if err != nil {
		fmt.Printf("BOX_SETUP_RESULT=ABORT exit=3 reason=self_exe_unavailable\n")
		return 3
	}
	zb, _, reason := readBundle(self)
	if reason != "" {
		fmt.Printf("BOX_SETUP_RESULT=ABORT exit=3 reason=%s\n", reason)
		return 3
	}
	meta, reason := inspectZipMeta(zb)
	if reason != "" {
		fmt.Printf("BOX_SETUP_RESULT=ABORT exit=3 reason=%s\n", reason)
		return 3
	}
	commit := meta.BuildCommit
	now := cntime.Now()
	stage, logPath := stagingPaths("", commit, pidNow(), now)
	if err := ensureDir(filepath.Dir(logPath)); err != nil {
		fmt.Printf("BOX_SETUP_RESULT=ABORT exit=3 reason=log_dir_failed stage=%s\n", stage)
		return 3
	}
	// staging 若已存在（极端 pid 复用）由解包拒绝，避免覆盖。
	if _, reason := extractZip(zb, stage); reason != "" {
		fmt.Printf("BOX_SETUP_RESULT=ABORT exit=3 reason=extract_%s stage=%s\n", reason, stage)
		return 3
	}
	script := filepath.Join(stage, "payload", "tools", "install.ps1")
	if _, err := os.Stat(script); err != nil {
		fmt.Printf("BOX_SETUP_RESULT=ABORT exit=3 reason=install_script_absent stage=%s\n", stage)
		return 3
	}
	// --preview：只调用 install.ps1 预览（不带 -Apply），不确认、不写系统。
	if o.Preview {
		args := buildPSArgs(o, script, logPath, profile, tunnel)
		rc, err := runInstall(script, args)
		if err != nil {
			fmt.Printf("BOX_SETUP_RESULT=ABORT exit=3 reason=powershell_unavailable\n")
			return 3
		}
		if rc != 0 {
			fmt.Printf("BOX_SETUP_RESULT=ABORT exit=%d log=%s stage=%s\n", rc, logPath, stage)
			return rc
		}
		fmt.Printf("BOX_SETUP_RESULT=DRYRUN commit=%s log=%s stage=%s\n", commit, logPath, stage)
		return 0
	}
	// 非 --apply：先预览再确认。profile 模式 5 秒倒计时自动继续（Ctrl+C 取消退出 2），
	// 交互模式要求输入 Y；确认前不改动系统。
	if !o.Apply {
		pv := buildPSArgs(o, script, logPath, profile, tunnel)
		rc, err := runInstall(script, pv)
		if err != nil {
			fmt.Printf("BOX_SETUP_RESULT=ABORT exit=3 reason=powershell_unavailable\n")
			return 3
		}
		if rc != 0 {
			fmt.Printf("BOX_SETUP_RESULT=ABORT exit=%d log=%s stage=%s\n", rc, logPath, stage)
			return rc
		}
		if mode == "profile" {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			for i := 5; i > 0; i-- {
				fmt.Printf("[auto-continue in %ds, Ctrl+C to cancel]\n", i)
				select {
				case <-ctx.Done():
					fmt.Printf("BOX_SETUP_RESULT=CANCELLED exit=2\n")
					return 2
				case <-time.After(time.Second):
				}
			}
		} else {
			if !confirmInteractive() {
				fmt.Printf("BOX_SETUP_RESULT=CANCELLED exit=2\n")
				return 2
			}
		}
	}
	// Apply 阶段：同一 staging 与脚本，带 -Apply；日志由 install.ps1 写入 -LogPath。
	ap := buildPSArgsWithApply(o, script, logPath, profile, tunnel)
	rc, err := runInstall(script, ap)
	if err != nil {
		fmt.Printf("BOX_SETUP_RESULT=ABORT exit=3 reason=powershell_unavailable stage=%s\n", stage)
		return 3
	}
	res := parseInstallLog(logPath)
	if rc != 0 || res.Status == "ABORT" || res.Status == "" {
		fmt.Printf("BOX_SETUP_RESULT=ABORT exit=%d log=%s stage=%s step=%s reason=%s\n",
			rc, logPath, stage, res.Step, res.Reason)
		return rc
	}
	if res.Status == "PASS" {
		if !o.KeepStaging {
			_ = os.RemoveAll(stage)
		}
		fmt.Printf("BOX_SETUP_RESULT=PASS commit=%s contract_fp=%s log=%s\n", commit, meta.ContractFP, logPath)
		return 0
	}
	fmt.Printf("BOX_SETUP_RESULT=%s commit=%s log=%s stage=%s\n", res.Status, commit, logPath, stage)
	return 0
}

// buildPSArgsWithApply 在已有选项副本上强制带 -Apply 构造参数切片（供确认后阶段使用）。
func buildPSArgsWithApply(o *Options, script, logPath, profile, tunnel string) []string {
	cp := *o
	cp.Apply = true
	return buildPSArgs(&cp, script, logPath, profile, tunnel)
}

// sha256Sum 对字节切片计算 SHA-256（避免调用方重复 import）。
func sha256Sum(b []byte) [32]byte {
	return sha256.Sum256(b)
}

// 确保 strings 在无其他引用时仍被使用（保持 import 稳定）。
var _ = strings.TrimSpace
