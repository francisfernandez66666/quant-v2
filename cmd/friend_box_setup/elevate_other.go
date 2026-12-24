//go:build !windows

// elevate_other.go —— 非 Windows 宿主的最小桩：构建自证与 Go 测试在 Linux/macOS 跑。
// 非 Windows 不做 UAC 提权，直接视为无需提权；真正的安装流程只在 Windows 执行。
package main

// isElevated 在非 Windows 宿主恒为 true（无需 UAC）。
func isElevated() bool { return true }

// relaunchElevated 在非 Windows 宿主不做任何事，返回 false 表示未重启。
func relaunchElevated(args []string) (bool, int, error) { return false, 0, nil }
