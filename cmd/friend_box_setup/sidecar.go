// sidecar.go —— 同目录 sidecar 发现（只 Stat，不读内容）。
//
// friend-box.json 与 overlay.conf 只按 exe 所在目录做存在性判断；不打开文件、不解析内容、
// 不打印内容。显式 --profile / --tunnel-conf 优先于自动发现。
package main

import (
	"os"
	"path/filepath"
)

// discoverSidecars 返回 profile 与 tunnel conf 的路径（不存在则为空）。
func discoverSidecars(exeDir, explicitProfile, explicitTunnel string) (profile, tunnel string) {
	if explicitProfile != "" {
		if st, err := os.Stat(explicitProfile); err == nil && !st.IsDir() {
			profile = explicitProfile
		}
	} else {
		p := filepath.Join(exeDir, "friend-box.json")
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			profile = p
		}
	}
	if explicitTunnel != "" {
		if st, err := os.Stat(explicitTunnel); err == nil && !st.IsDir() {
			tunnel = explicitTunnel
		}
	} else {
		t := filepath.Join(exeDir, "overlay.conf")
		if st, err := os.Stat(t); err == nil && !st.IsDir() {
			tunnel = t
		}
	}
	return
}

// exeDir 返回当前可执行文件所在目录（拿不到时用当前工作目录）。
func exeDir() string {
	if exe, err := os.Executable(); err == nil {
		return filepath.Dir(exe)
	}
	wd, _ := os.Getwd()
	return wd
}
