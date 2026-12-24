// run.go —— 调起 install.ps1 的进程封装与日志判读。
//
// 绝不经过 cmd /c 或 shell 拼字符串：所有参数走 exec.Command 切片；stdin/stdout/stderr
// 继承给父进程，保留交互式 Read-Host 与屏幕输出，不重定向、不缓存凭据。
package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// psPath 返回 powershell.exe 的路径；非 Windows 宿主回落到 PATH 查找（仅用于测试/排障）。
func psPath() (string, error) {
	if runtime.GOOS == "windows" {
		root := os.Getenv("SystemRoot")
		if root == "" {
			root = `C:\Windows`
		}
		p := filepath.Join(root, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	if p, err := exec.LookPath("powershell.exe"); err == nil {
		return p, nil
	}
	if p, err := exec.LookPath("powershell"); err == nil {
		return p, nil
	}
	return "", errors.New("powershell not found")
}

// runInstall 运行 install.ps1 并返回其退出码。交互流直接继承。
func runInstall(scriptPath string, args []string) (int, error) {
	ps, err := psPath()
	if err != nil {
		return 3, err
	}
	_ = scriptPath
	cmd := exec.Command(ps, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	err = cmd.Run()
	if err == nil {
		return 0, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	return 3, err
}

// installLogResult 从 -LogPath 日志读取 LEG_INSTALL 结果行（只看脱敏输出）。
type installLogResult struct {
	Status     string // PASS / ABORT / DRYRUN / ""
	Step       string
	Reason     string
	Commit     string
	ContractFP string
}

// parseInstallLog 读取日志并解析最后一条 LEG_INSTALL 行。
func parseInstallLog(path string) installLogResult {
	var res installLogResult
	fh, err := os.Open(path)
	if err != nil {
		return res
	}
	defer fh.Close()
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "LEG_INSTALL=") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		head := strings.TrimPrefix(fields[0], "LEG_INSTALL=")
		r := installLogResult{Status: head}
		for _, f := range fields[1:] {
			if strings.HasPrefix(f, "step=") {
				r.Step = strings.TrimPrefix(f, "step=")
			} else if strings.HasPrefix(f, "reason=") {
				r.Reason = strings.TrimPrefix(f, "reason=")
			} else if strings.HasPrefix(f, "commit=") {
				r.Commit = strings.TrimPrefix(f, "commit=")
			} else if strings.HasPrefix(f, "contract_fp=") {
				r.ContractFP = strings.TrimPrefix(f, "contract_fp=")
			}
		}
		res = r
	}
	return res
}

// confirmInteractive 交互模式确认：必须读 stdin 的一行 Y 才继续，其它一律取消。
func confirmInteractive() bool {
	fmt.Print("Proceed with installation? [y/N]: ")
	rd := bufio.NewReader(os.Stdin)
	line, _ := rd.ReadString('\n')
	s := strings.ToUpper(strings.TrimSpace(line))
	return s == "Y" || s == "YES"
}
