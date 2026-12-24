//go:build windows

// elevate_windows.go —— Windows UAC 提权与 UTF-8 控制台码页设置。
// 只重新拉起同一程序并附加 --elevated，避免 UAC 循环；不向子进程传递任何凭据参数。
package main

import (
	"os"
	"strings"
	"syscall"
	"unsafe"
)

var (
	modShell32          = syscall.NewLazyDLL("shell32.dll")
	procShellExecuteW   = modShell32.NewProc("ShellExecuteW")
	procIsUserAnAdmin   = modShell32.NewProc("IsUserAnAdmin")
	modKernel32         = syscall.NewLazyDLL("kernel32.dll")
	procSetConsoleCP    = modKernel32.NewProc("SetConsoleOutputCP")
	procSetConsoleOutCP = modKernel32.NewProc("SetConsoleCP")
)

// isElevated 通过 shell32.IsUserAnAdmin 判断当前进程是否管理员。
func isElevated() bool {
	r, _, _ := procIsUserAnAdmin.Call()
	return r != 0
}

// setConsoleUTF8 把控制台输入输出码页设为 UTF-8（65001），保证中文锚点/提示不乱码。
func setConsoleUTF8() {
	procSetConsoleCP.Call(65001)
	procSetConsoleOutCP.Call(65001)
}

// relaunchElevated 以 runas 动词重启自身（附加 --elevated），返回是否已启动与退出码。
func relaunchElevated(args []string) (bool, int, error) {
	exe, err := os.Executable()
	if err != nil {
		return false, 0, err
	}
	esc := make([]string, 0, len(args)+1)
	for _, a := range args {
		if a == "--elevated" {
			continue
		}
		esc = append(esc, quoteArg(a))
	}
	esc = append(esc, "--elevated")
	params, _ := syscall.UTF16PtrFromString(strings.Join(esc, " "))
	verb, _ := syscall.UTF16PtrFromString("runas")
	path, _ := syscall.UTF16PtrFromString(exe)
	r, _, e := procShellExecuteW.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(path)), uintptr(unsafe.Pointer(params)), 0, 1)
	if r <= 32 {
		return false, 0, e
	}
	return true, 0, nil
}

// quoteArg 对含空格的参数加双引号（Windows 命令行解析规则）。
func quoteArg(a string) string {
	if a == "" || !strings.ContainsAny(a, " \t\"") {
		return a
	}
	return "\"" + strings.ReplaceAll(a, "\"", "\\\"") + "\""
}
