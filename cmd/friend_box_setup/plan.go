// plan.go —— 一键 exe 启动器的参数模型与纯函数。
//
// 本文件只做三件事：把命令行标志收敛成 Options、把 Options 转成 install.ps1 的参数切片、
// 以及定义各模式之间的互斥关系。所有判定都是纯函数，便于在非 Windows 宿主上做表驱动测试；
// 真正的提权、解包与进程拉起放在别的文件里，这里不触碰任何文件系统或网络。
package main

import (
	"fmt"
	"strconv"
	"strings"
)

// Options 汇总一次启动会用到的全部选项（不含任何凭据字段：exe 永远只传文件路径）。
type Options struct {
	// 动作模式（--wrap / --inspect / --extract 为构建/排障子命令，其余为安装流程）
	Wrap    bool   // 构建期：把 zip 追加到裸 exe 尾部
	Inspect string // 只读校验：读取 footer 与内嵌 MANIFEST.json
	Extract string // 安全解包：从 exe 提取内嵌 zip 到 --out
	Out     string // --extract 的输出目录
	ZipPath string // --wrap 输入 zip
	InPath  string // --wrap 输入裸 exe

	Preview     bool   // 只预览：不 Apply、不确认
	Apply       bool   // 跳过确认直接 Apply
	ProfilePath string // 显式 friend-box.json 路径（只传路径，Go 不读内容）
	TunnelConf  string // 显式 overlay.conf 路径（只传路径，Go 不读内容）
	NoFirewall  bool   // 不向 install.ps1 传 -EnsureFirewall
	KeepStaging bool   // PASS 后保留 staging 便于排查
	NoElevate   bool   // 仅预览/校验模式允许不提权
	Elevated    bool   // 提权后的子进程标志，避免 UAC 循环
	Instance    string // 实例预设：facai 展开完整显式参数；其它非空值作为 -InstanceName

	// install.ps1 透传参数（只有显式给了才进入参数切片，缺省交给 PS 端保持原默认）
	Pass map[string]string
}

// passthroughFlagMap 是命令行标志到 install.ps1 参数名的唯一映射表。
// 新增透传项只改这里，测试与参数拼装共用同一份真源。
var passthroughFlagMap = map[string]string{
	"--root":           "-Root",
	"--port":           "-GatewayPort",
	"--instance-name":  "-InstanceName",
	"--task-prefix":    "-TaskPrefix",
	"--export-root":    "-ExportRoot",
	"--archive-root":   "-ArchiveRoot",
	"--archive-script": "-ArchiveScript",
	"--strategy-file":  "-StrategyFile",
	"--bridge-dir":     "-BridgeDir",
	"--tools-dir":      "-ToolsDir",
	"--history-script": "-HistoryScript",
	"--source-datadir": "-SourceDataDir",
	"--target-datadir": "-TargetDataDir",
	"--qmt-root":       "-QmtRoot",
	"--python":         "-PythonExe",
	"--account":        "-Account",
	"--username":       "-Username",
	"--overlay-ip":     "-OverlayIP",
	"--decision-ip":    "-DecisionIP",
	"--base-url":       "-BaseUrl",
}

// facaiPreset 是 --instance facai 的便捷预设：全部展开为显式参数，不写 instance.env。
// 现场若路径再变，owner 可直接用显式标志覆盖任意一项。
var facaiPreset = map[string]string{
	"-Root":          "C:\\qmt\\facai\\quant-trading-v2",
	"-GatewayPort":   "8790",
	"-TaskPrefix":    "QMTFF-",
	"-InstanceName":  "facai",
	"-ToolsDir":      "C:\\qmt\\facai\\tools",
	"-ExportRoot":    "C:\\东莞证券QMT实盘交易端\\export_data",
	"-ArchiveRoot":   "C:\\qmt\\facai-archive",
	"-QmtRoot":       "C:\\东莞证券QMT实盘交易端",
	"-HistoryScript": "C:\\qmt\\facai\\tools\\sync_qmt_history.ps1",
	"-BridgeDir":     "C:\\qmt\\facai\\quant-trading-v2\\qmt_gateway",
	"-StrategyFile":  "C:\\东莞证券QMT实盘交易端\\python\\FACAI2026.py",
}

// parseArgs 把 os.Args[1:] 解析成 Options；未知参数或缺值一律 fail-closed。
func parseArgs(args []string) (*Options, error) {
	o := &Options{Pass: map[string]string{}}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch a {
		case "--wrap":
			o.Wrap = true
		case "--preview":
			o.Preview = true
		case "--apply":
			o.Apply = true
		case "--no-firewall":
			o.NoFirewall = true
		case "--keep-staging":
			o.KeepStaging = true
		case "--no-elevate":
			o.NoElevate = true
		case "--elevated":
			o.Elevated = true
		case "--inspect", "--extract", "--out", "--zip", "--in", "--profile", "--tunnel-conf", "--instance":
			if i+1 >= len(args) {
				return nil, fmt.Errorf("missing value for %s", a)
			}
			v := args[i+1]
			i++
			switch a {
			case "--inspect":
				o.Inspect = v
			case "--extract":
				o.Extract = v
			case "--out":
				o.Out = v
			case "--zip":
				o.ZipPath = v
			case "--in":
				o.InPath = v
			case "--profile":
				o.ProfilePath = v
			case "--tunnel-conf":
				o.TunnelConf = v
			case "--instance":
				o.Instance = v
			}
		default:
			if psName, ok := passthroughFlagMap[a]; ok {
				if i+1 >= len(args) {
					return nil, fmt.Errorf("missing value for %s", a)
				}
				o.Pass[psName] = args[i+1]
				i++
				continue
			}
			if strings.HasPrefix(a, "--") {
				return nil, fmt.Errorf("unknown flag %s", a)
			}
			return nil, fmt.Errorf("unexpected argument %s", a)
		}
	}
	if err := validateMode(o); err != nil {
		return nil, err
	}
	return o, nil
}

// validateMode 做模式互斥与必需参数校验（不做任何 I/O）。
func validateMode(o *Options) error {
	n := 0
	if o.Wrap {
		n++
	}
	if o.Inspect != "" {
		n++
	}
	if o.Extract != "" {
		n++
	}
	if n > 1 {
		return fmt.Errorf("modes wrap/inspect/extract are mutually exclusive")
	}
	if o.Wrap {
		if o.ZipPath == "" || o.InPath == "" || o.Out == "" {
			return fmt.Errorf("wrap requires --zip, --in and --out")
		}
		return nil
	}
	if o.Inspect != "" {
		if o.Apply || o.Preview {
			return fmt.Errorf("inspect cannot be combined with install modes")
		}
		return nil
	}
	if o.Extract != "" {
		if o.Out == "" {
			return fmt.Errorf("extract requires --out")
		}
		if o.Apply || o.Preview {
			return fmt.Errorf("extract cannot be combined with install modes")
		}
		return nil
	}
	if o.ZipPath != "" || o.InPath != "" {
		return fmt.Errorf("--zip/--in only valid with --wrap")
	}
	if o.Preview && o.Apply {
		return fmt.Errorf("preview and apply are mutually exclusive")
	}
	return nil
}

// expandInstance 把 --instance 映射为透传参数：facai 展开预设（保留显式参数优先），
// admin/空为默认，其它非空字符串作为 -InstanceName。
func expandInstance(o *Options) {
	v := strings.TrimSpace(o.Instance)
	if v == "" || v == "admin" {
		return
	}
	if v == "facai" {
		for k, val := range facaiPreset {
			if _, exists := o.Pass[k]; !exists {
				o.Pass[k] = val
			}
		}
		return
	}
	if _, exists := o.Pass["-InstanceName"]; !exists {
		o.Pass["-InstanceName"] = v
	}
}

// psArgOrder 固定 install.ps1 参数拼装顺序，避免 map 迭代随机导致日志/测试抖动。
var psArgOrder = []string{
	"-Root", "-GatewayPort", "-InstanceName", "-TaskPrefix", "-ExportRoot",
	"-ArchiveRoot", "-ArchiveScript", "-StrategyFile", "-BridgeDir", "-ToolsDir",
	"-HistoryScript", "-SourceDataDir", "-TargetDataDir", "-QmtRoot", "-PythonExe",
	"-Account", "-Username", "-OverlayIP", "-DecisionIP", "-BaseUrl",
}

// buildPSArgs 生成传给 install.ps1 的参数切片（不含 -File 脚本路径本身）。
// 所有值都是路径/非密配置，绝不包含 password/token/key 字段。
func buildPSArgs(o *Options, scriptPath, logPath, profilePath, tunnelPath string) []string {
	expandInstance(o)
	args := []string{"-NoProfile", "-ExecutionPolicy", "Bypass", "-File", scriptPath}
	seen := map[string]bool{}
	for _, k := range psArgOrder {
		if v, ok := o.Pass[k]; ok && v != "" {
			args = append(args, k, v)
			seen[k] = true
		}
	}
	// 兜底：expandInstance / 透传表之外的参数也不丢（顺序按字典序稳定）。
	var extra []string
	for k := range o.Pass {
		if !seen[k] && o.Pass[k] != "" {
			extra = append(extra, k)
		}
	}
	sortStrings(extra)
	for _, k := range extra {
		args = append(args, k, o.Pass[k])
	}
	if profilePath != "" {
		args = append(args, "-ProfilePath", profilePath)
	}
	if tunnelPath != "" {
		args = append(args, "-TunnelConfPath", tunnelPath)
	}
	if logPath != "" {
		args = append(args, "-LogPath", logPath)
	}
	if o.Apply {
		args = append(args, "-Apply")
	}
	if !o.NoFirewall {
		args = append(args, "-EnsureFirewall")
	}
	return args
}

// sortStrings 简单插入排序，避免为小切片引入额外 import 或依赖 map 顺序。
func sortStrings(a []string) {
	for i := 1; i < len(a); i++ {
		for j := i; j > 0 && a[j] < a[j-1]; j-- {
			a[j], a[j-1] = a[j-1], a[j]
		}
	}
}

// parsePort 校验 --port 为 1..65535 的有效端口字符串（只做静态范围检查）。
func parsePort(s string) bool {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	return err == nil && n >= 1 && n <= 65535
}
