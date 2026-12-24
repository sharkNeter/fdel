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
