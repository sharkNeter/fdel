//go:build windows

package logger

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveLogPathPriority(t *testing.T) {
	t.Setenv("FDEL_LOG_FILE", "")
	p0 := ResolveLogPath("")
	if filepath.Base(p0) != "fdel.log" || filepath.Base(filepath.Dir(p0)) != "logs" {
		t.Fatalf("默认日志路径应位于 logs\\fdel.log 持久目录，实际为: %s", p0)
	}
	probe := filepath.Join(filepath.Dir(p0), ".write_probe_test")
	if err := os.WriteFile(probe, []byte("ok"), 0644); err != nil {
		t.Fatalf("默认日志目录不可写: %v", err)
	}
	_ = os.Remove(probe)

	tmpDir := t.TempDir()
	t.Setenv("FDEL_LOG_FILE", filepath.Join(tmpDir, "env.log"))
	p1 := ResolveLogPath("")
	if !strings.HasSuffix(p1, "env.log") {
		t.Fatalf("环境变量 FDEL_LOG_FILE 未生效: %s", p1)
	}

	p2 := ResolveLogPath(filepath.Join(tmpDir, "flag.log"))
	if !strings.HasSuffix(p2, "flag.log") {
		t.Fatalf("命令行参数未优先于环境变量: %s", p2)
	}
}

func TestRotateOnlyFdelLogFile(t *testing.T) {
	tmp := t.TempDir()

	// 1) 任意大文件（非本工具日志）不得被改名为 .old，也不得删除既有 .old
	victim := filepath.Join(tmp, "big.bin")
	if err := os.WriteFile(victim, []byte("NOT A LOG FILE"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(victim, logMaxBytesBeforeRotate+1); err != nil {
		t.Fatal(err)
	}
	oldSentinel := victim + ".old"
	if err := os.WriteFile(oldSentinel, []byte("keep-old"), 0644); err != nil {
		t.Fatal(err)
	}
	_ = New(victim, "测试")
	head := make([]byte, 14)
	f, err := os.Open(victim)
	if err != nil {
		t.Fatalf("非日志文件不应被轮转改名: %v", err)
	}
	_, _ = f.Read(head)
	_ = f.Close()
	if string(head) != "NOT A LOG FILE" {
		t.Fatalf("非日志文件内容被改动: %q", string(head))
	}
	if b, err := os.ReadFile(oldSentinel); err != nil || string(b) != "keep-old" {
		t.Fatalf("非日志文件的既有 .old 不应被删除: %q err=%v", string(b), err)
	}

	// 2) 真正的 fdel 日志超过阈值时正常轮转
	logPath := filepath.Join(tmp, "fdel.log")
	header := append([]byte{0xEF, 0xBB, 0xBF}, []byte("[2026-12-25 10:00:00.000] [主程序] [pid=1] [启动] old\r\n")...)
	if err := os.WriteFile(logPath, header, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(logPath, logMaxBytesBeforeRotate+1); err != nil {
		t.Fatal(err)
	}
	l := New(logPath, "主程序")
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("超过阈值的 fdel 日志应被轮转移走: %v", err)
	}
	if st, err := os.Stat(logPath + ".old"); err != nil || st.Size() != logMaxBytesBeforeRotate+1 {
		t.Fatalf("轮转后的 .old 文件异常: st=%v err=%v", st, err)
	}
	l.Event("启动", "new run")
	data, err := os.ReadFile(logPath)
	if err != nil || !strings.Contains(string(data), "new run") {
		t.Fatalf("轮转后新日志应正常写入: %v data=%q", err, string(data))
	}
}
