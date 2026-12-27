// fakebin_test.go：跨平台假研究/数据二进制（取代 POSIX shell 脚本）�?
// 被调度器以子进程拉起时，测试二进制自身通过 TestMain 拦截并模拟脚本行为，
// 这样 Windows 无需 /bin/sh 也能完整跑通 worker 行为测试。
package scheduler

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

const schedulerFakeHelperEnv = "SCHEDULER_FAKE_HELPER"

func TestMain(m *testing.M) {
	if os.Getenv(schedulerFakeHelperEnv) == "1" {
		os.Exit(runSchedulerFakeHelper())
	}
	os.Exit(m.Run())
}

func fakeSleepFromEnv() {
	raw := os.Getenv("FAKE_SLEEP")
	if raw == "" {
		return
	}
	sec, err := strconv.ParseFloat(raw, 64)
	if err != nil || sec <= 0 {
		return
	}
	time.Sleep(time.Duration(sec * float64(time.Second)))
}

// runSchedulerFakeHelper 是测试用子进程入口：按 FAKE 环境变量模拟任务输出与休眠退出。
func runSchedulerFakeHelper() int {
	args := strings.Join(os.Args[1:], " ")
	if logPath := os.Getenv("SCHEDULER_FAKE_LOG"); logPath != "" {
		if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			_, _ = f.WriteString("FAKE " + args + "\n")
			_ = f.Close()
		}
	}
	switch os.Getenv("SCHEDULER_FAKE_MODE") {
	case "sleep_non_run":
		if !strings.Contains(args, "run-task") {
			fakeSleepFromEnv()
		}
	case "fail_task1":
		if strings.Contains(args, "run-task") && strings.Contains(args, "--task-id 1") {
			return 2
		}
	case "fail_run":
		if strings.Contains(args, "run-task") {
			fmt.Fprintln(os.Stderr, "FATAL 数据缺失: stock_daily 20260822 分区")
			return 2
		}
	case "fail_run_rotate":
		if strings.Contains(args, "run-task") {
			cntPath := os.Getenv("SCHEDULER_FAKE_CNT")
			n := 0
			if raw, err := os.ReadFile(cntPath); err == nil {
				n, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
			}
			n++
			_ = os.WriteFile(cntPath, []byte(strconv.Itoa(n)), 0o644)
			fmt.Fprintf(os.Stderr, "TRANSIENT 网络抖动 第 %d 次原因各不相同\n", n)
			return 2
		}
	case "sleep_run_300":
		if strings.Contains(args, "run-task") {
			time.Sleep(300 * time.Second)
		}
	default:
		fakeSleepFromEnv()
	}
	return 0
}

func configureFakeHelper(t *testing.T, logPath, mode string) string {
	t.Helper()
	t.Setenv(schedulerFakeHelperEnv, "1")
	t.Setenv("SCHEDULER_FAKE_LOG", logPath)
	t.Setenv("SCHEDULER_FAKE_MODE", mode)
	return os.Args[0]
}
