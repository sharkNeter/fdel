//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"fdel/internal/logger"
	"fdel/internal/safety"
	"fdel/internal/walker"
)

func TestInternalTrashRejectsMissingToken(t *testing.T) {
	t.Setenv("FDEL_BG_TOKEN", "") // 无有效令牌
	base := t.TempDir()
	trashDir := filepath.Join(base, ".fdel-trash-12345-1")
	os.MkdirAll(trashDir, 0755)
	os.WriteFile(filepath.Join(trashDir, "data.js"), []byte("keep"), 0644)

	log := logger.New(filepath.Join(base, "audit.log"), "测试")
	code := runBackgroundTrash([]string{trashDir}, walker.Options{}, log)
	if code != 2 {
		t.Fatalf("无令牌时应返回退出码 2，实际 %d", code)
	}
	if _, err := os.Stat(filepath.Join(trashDir, "data.js")); err != nil {
		t.Fatalf("拒绝执行时不应删除任何文件: %v", err)
	}
}

func TestInternalTrashRejectsArbitraryPathEvenWithToken(t *testing.T) {
	t.Setenv("FDEL_BG_TOKEN", safety.GenerateInternalToken()) // 模拟有效格式令牌，但传入普通目录参数
	base := t.TempDir()
	importantDir := filepath.Join(base, "important_user_data")
	os.MkdirAll(importantDir, 0755)
	os.WriteFile(filepath.Join(importantDir, "keep.txt"), []byte("precious"), 0644)

	log := logger.New(filepath.Join(base, "audit.log"), "测试")
	code := runBackgroundTrash([]string{importantDir}, walker.Options{}, log)
	if code != 3 {
		t.Fatalf("传入非 .fdel-trash-* 目录时应返回退出码 3，实际 %d", code)
	}
	if _, err := os.Stat(filepath.Join(importantDir, "keep.txt")); err != nil {
		t.Fatalf("外部普通目录被误删了！%v", err)
	}

	// 系统核心目录更应拒绝（同时验证绕过黑名单防御）
	code = runBackgroundTrash([]string{`C:\Windows`}, walker.Options{}, log)
	if code != 3 {
		t.Fatalf("传入 C:\\Windows 时应返回退出码 3，实际 %d", code)
	}
}

func TestInternalTrashValidTokenAndTrashDirWorks(t *testing.T) {
	t.Setenv("FDEL_BG_TOKEN", safety.GenerateInternalToken())
	base := t.TempDir()
	trashDir := filepath.Join(base, ".fdel-trash-99999-7")
	os.MkdirAll(filepath.Join(trashDir, "sub"), 0755)
	for i := 0; i < 20; i++ {
		os.WriteFile(filepath.Join(trashDir, "sub", fmt.Sprintf("x%d.js", i)), []byte("x"), 0644)
	}
	if !safety.IsOurTrashName(filepath.Base(trashDir)) {
		t.Fatal("测试目录名不符合垃圾目录命名规则")
	}

	log := logger.New(filepath.Join(base, "audit.log"), "测试")
	code := runBackgroundTrash([]string{trashDir}, walker.Options{}, log)
	if code != 0 {
		t.Fatalf("合法后台垃圾清理返回了非零退出码: %d", code)
	}
	if _, err := os.Stat(trashDir); !os.IsNotExist(err) {
		t.Fatalf("合法后台垃圾目录未被清理干净: %v", err)
	}
}

func TestNextTrashPathMatchesStrictNameRule(t *testing.T) {
	p := walker.NextTrashPath(filepath.Join(t.TempDir(), "node_modules"), 12345, 1)
	if !safety.IsOurTrashName(filepath.Base(p)) {
		t.Fatalf("NextTrashPath 生成的目录名未通过严格命名规则: %s", filepath.Base(p))
	}
}
