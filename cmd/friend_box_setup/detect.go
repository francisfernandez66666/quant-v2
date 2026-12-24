// detect.go —— 只读环境探测建议（交互提示用；最终判定归 install.ps1）。
//
// 这里不写任何文件，也不在 profile 模式下探测身份字段；只给出候选路径与是否管理员的接口。
package main

import (
	"os"
	"os/exec"
	"path/filepath"
)

// candidateQmtRoots 返回常见 QMT 安装目录候选（仅用于交互模式提示）。
func candidateQmtRoots() []string {
	var out []string
	drives := []string{"C:", "D:", "E:"}
	names := []string{"东莞证券QMT实盘交易端", "QMT实盘交易端", "QMT"}
	// 在常见盘符下逐个探测候选目录，只收集真实存在的 QMT 安装目录。
	for _, d := range drives {
		for _, n := range names {
			p := filepath.Join(d+string(os.PathSeparator), n)
			if st, err := os.Stat(p); err == nil && st.IsDir() {
				out = append(out, p)
			}
		}
	}
	pf := filepath.Join("C:", "Program Files (x86)")
	if ents, err := os.ReadDir(pf); err == nil {
		for _, e := range ents {
			if e.IsDir() && containsFold(e.Name(), "QMT") {
				out = append(out, filepath.Join(pf, e.Name()))
			}
		}
	}
	return out
}

// candidatePythons 返回 Python 可执行文件候选（--python 显式值优先）。
func candidatePythons(explicit string) []string {
	var out []string
	if explicit != "" {
		out = append(out, explicit)
	}
	for _, p := range []string{`C:\Python312\python.exe`, `C:\Python311\python.exe`} {
		if _, err := os.Stat(p); err == nil {
			out = append(out, p)
		}
	}
	if lp, err := exec.LookPath("python"); err == nil {
		out = append(out, lp)
	}
	return out
}

// containsFold 简单大小写不敏感子串判断。
func containsFold(s, sub string) bool {
	if len(sub) == 0 {
		return true
	}
	ls, lsub := []rune(s), []rune(sub)
	for i := 0; i+len(lsub) <= len(ls); i++ {
		ok := true
		for j := range lsub {
			a, b := ls[i+j], lsub[j]
			if a >= 'A' && a <= 'Z' {
				a += 'a' - 'A'
			}
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if a != b {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}
