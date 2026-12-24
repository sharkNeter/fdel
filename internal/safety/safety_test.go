//go:build windows

package safety

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSafetyGuardsNoBypass(t *testing.T) {
	if _, err := CheckTargetSafety(`C:\`); err == nil {
		t.Fatal("应当拒绝 C:\\ 根目录")
	}
	if _, err := CheckTargetSafety("."); err == nil {
		t.Fatal("应当拒绝当前目录 .")
	}
	if wd, err := os.Getwd(); err == nil {
		if _, err := CheckTargetSafety(wd); err == nil {
			t.Fatal("应当拒绝当前工作目录本身（无参数可绕过）")
		}
	}
	sysRoot := os.Getenv("SystemRoot")
	if sysRoot == "" {
		sysRoot = `C:\Windows`
	}
	if _, err := CheckTargetSafety(sysRoot); err == nil {
		t.Fatal("应当拒绝 Windows 目录")
	}
	if _, err := CheckTargetSafety(filepath.Join(sysRoot, "System32")); err == nil {
		t.Fatal("应当拒绝 System32 目录")
	}
	home, _ := os.UserHomeDir()
	if _, err := CheckTargetSafety(home); err == nil {
		t.Fatal("应当拒绝用户目录根")
	}
	// 允许普通子目录（包括 System32 下的普通临时子目录不被误拦）
	if _, err := CheckTargetSafety(filepath.Join(home, "proj", "node_modules")); err != nil {
		t.Fatalf("正常 node_modules 子目录不应被拦截: %v", err)
	}
	if _, err := CheckTargetSafety(filepath.Join(sysRoot, "Temp")); err != nil {
		t.Fatalf("Windows\\Temp 普通子目录不应被精确根保护误拦: %v", err)
	}

	// 验证重试指引文案包含“修改目录名”与“不可绕过”核心提示
	if !strings.Contains(SensitiveRetryAdvice, "修改目录名") || !strings.Contains(SensitiveRetryAdvice, "绕过") {
		t.Fatal("敏感目录重试建议文案缺少手动改名与不可绕过提示")
	}
}

func TestTrashNameStrictness(t *testing.T) {
	good := []string{".fdel-trash-1234-0", ".fdel-trash-1-99999"}
	bad := []string{".fdel-trash-backup", ".fdel-trash-1-2-3", ".fdel-trash-abc-1", ".fdel-trash-", ".fdel-trash-1-a"}
	for _, g := range good {
		if !IsOurTrashName(g) {
			t.Fatalf("应当识别为工具垃圾目录: %s", g)
		}
	}
	for _, b := range bad {
		if IsOurTrashName(b) {
			t.Fatalf("不应识别为工具垃圾目录（防误删用户目录）: %s", b)
		}
	}
}
