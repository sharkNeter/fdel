//go:build windows

package safety

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSafetyGuards(t *testing.T) {
	if _, err := CheckTargetSafety(`C:\`, false); err == nil {
		t.Fatal("应当拒绝 C:\\ 根目录")
	}
	if _, err := CheckTargetSafety(".", false); err == nil {
		t.Fatal("应当拒绝当前目录 .")
	}
	sysRoot := os.Getenv("SystemRoot")
	if sysRoot == "" {
		sysRoot = `C:\Windows`
	}
	if _, err := CheckTargetSafety(sysRoot, false); err == nil {
		t.Fatal("应当拒绝 Windows 目录")
	}
	home, _ := os.UserHomeDir()
	if _, err := CheckTargetSafety(home, false); err == nil {
		t.Fatal("应当拒绝用户目录根")
	}
	if _, err := CheckTargetSafety(filepath.Join(home, "proj", "node_modules"), false); err != nil {
		t.Fatalf("正常 node_modules 子目录不应被拦截: %v", err)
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
