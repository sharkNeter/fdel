//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"fdel/internal/logger"
	"fdel/internal/safety"
	"fdel/internal/walker"
	"fdel/internal/winapi"
)

func TestInternalTrashRejectsMissingToken(t *testing.T) {
	t.Setenv("FDEL_BG_TOKEN", "") // 无有效令牌
	base := t.TempDir()
	trashDir := filepath.Join(base, ".fdel-trash-node_modules-12345-1")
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
	trashDir := filepath.Join(base, ".fdel-trash-my_proj-99999-7")
	os.MkdirAll(filepath.Join(trashDir, "sub"), 0755)
	for i := 0; i < 20; i++ {
		os.WriteFile(filepath.Join(trashDir, "sub", fmt.Sprintf("x%d.js", i)), []byte("x"), 0644)
	}
	if !safety.IsOurTrashName(filepath.Base(trashDir)) {
		t.Fatal("测试目录名不符合垃圾目录命名规则")
	}

	log := logger.New(filepath.Join(base, "audit.log"), "测试")
	// 贴近生产后台参数（带重试），避免 CI 实时杀毒扫描瞬时锁文件造成偶发残留
	code := runBackgroundTrash([]string{trashDir}, walker.Options{Engine: "ntrel", Retries: 5, Workers: 4}, log)
	if code != 0 {
		t.Fatalf("合法后台垃圾清理返回了非零退出码: %d", code)
	}
	if _, err := os.Stat(trashDir); !os.IsNotExist(err) {
		t.Fatalf("合法后台垃圾目录未被清理干净: %v", err)
	}
}

func TestNextTrashPathMatchesStrictNameRule(t *testing.T) {
	base := t.TempDir()
	p := walker.NextTrashPath(filepath.Join(base, "node_modules"), 12345, 1)
	if !safety.IsOurTrashName(filepath.Base(p)) {
		t.Fatalf("NextTrashPath 生成的目录名未通过严格命名规则: %s", filepath.Base(p))
	}
	if !strings.Contains(filepath.Base(p), "node_modules") {
		t.Fatalf("临时改名目录名必须包含原目录名方便辨认: %s", filepath.Base(p))
	}

	// 超长中文目录名：标签应截断、合法且不以点/空格结尾，组件总长不超 Windows 255 限制
	longName := strings.Repeat("很长目录名.", 40) + ".git"
	p2 := walker.NextTrashPath(filepath.Join(base, longName), 12345, 2)
	bn := filepath.Base(p2)
	if !safety.IsOurTrashName(bn) || !strings.Contains(bn, "很长目录名") {
		t.Fatalf("超长原名生成的临时目录名不合法: %s", bn)
	}
	if len([]rune(bn)) > 100 {
		t.Fatalf("临时目录名过长: %d", len([]rune(bn)))
	}

	// 原名本身带连字符与非法字符时也应合法
	p3 := walker.NextTrashPath(filepath.Join(base, `my:bad*name-proj.`), 999, 3)
	if !safety.IsOurTrashName(filepath.Base(p3)) || !strings.Contains(filepath.Base(p3), "my_bad_name-proj") {
		t.Fatalf("含特殊字符原名清洗后不符合规则: %s", filepath.Base(p3))
	}
}

func TestTryDetachTargetAttributeErrorFailsInsteadOfDelete(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "busy_dir")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}
	ext, err := winapi.ToExtendedPath(dir)
	if err != nil {
		t.Fatal(err)
	}

	origAttr := getFileAttributesFn
	getFileAttributesFn = func(string) (uint32, error) { return 0, syscall.Errno(5) }
	defer func() { getFileAttributesFn = origAttr }()

	att := tryDetachTarget(dir, ext, 0)
	if !att.attempted || att.renamed || att.err == nil {
		t.Fatalf("属性读取失败应判定为秒释放失败而非回退删除: %+v", att)
	}
	if _, err := os.Stat(filepath.Join(dir, "keep.txt")); err != nil {
		t.Fatalf("属性读取失败时不得删除/修改目标内容: %v", err)
	}
}

func TestTryDetachTargetKindsAndRename(t *testing.T) {
	base := t.TempDir()

	// 单文件不走改名
	file := filepath.Join(base, "a.txt")
	if err := os.WriteFile(file, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	extFile, _ := winapi.ToExtendedPath(file)
	if att := tryDetachTarget(file, extFile, 0); att.attempted {
		t.Fatalf("单文件不应走秒释放改名: %+v", att)
	}

	// 不存在的目标不报秒释放失败（按缺失跳过）
	missing := filepath.Join(base, "not_exist")
	extMissing, _ := winapi.ToExtendedPath(missing)
	if att := tryDetachTarget(missing, extMissing, 1); att.attempted {
		t.Fatalf("不存在目标不应判定为秒释放失败: %+v", att)
	}

	// 普通目录改名成功
	dir := filepath.Join(base, "node_modules")
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0755); err != nil {
		t.Fatal(err)
	}
	extDir, _ := winapi.ToExtendedPath(dir)
	att := tryDetachTarget(dir, extDir, 2)
	if !att.attempted || !att.renamed || att.err != nil {
		t.Fatalf("普通目录应改名成功: %+v", att)
	}
	if !safety.IsOurTrashName(filepath.Base(att.trashPath)) {
		t.Fatalf("生成临时目录名不符合规则: %s", att.trashPath)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("原路径应已释放: %v", err)
	}
	if _, err := os.Stat(att.trashPath); err != nil {
		t.Fatalf("改名后的临时目录不存在: %v", err)
	}

	// 改名失败必须返回 attempted+err，且原目录保持不动
	dir2 := filepath.Join(base, "busy_rename")
	if err := os.MkdirAll(dir2, 0755); err != nil {
		t.Fatal(err)
	}
	extDir2, _ := winapi.ToExtendedPath(dir2)
	origMove := moveRenameFn
	moveRenameFn = func(string, string) error { return syscall.Errno(32) }
	defer func() { moveRenameFn = origMove }()
	att2 := tryDetachTarget(dir2, extDir2, 3)
	if !att2.attempted || att2.renamed || att2.err == nil {
		t.Fatalf("改名失败应返回 attempted+err: %+v", att2)
	}
	if _, err := os.Stat(filepath.Join(dir2)); err != nil {
		t.Fatalf("改名失败后原目录不应被删除: %v", err)
	}
}

func TestFinishBackgroundTrashFallbackClearsPending(t *testing.T) {
	base := t.TempDir()
	trash := filepath.Join(base, ".fdel-trash-foo-12345-1")
	if err := os.MkdirAll(trash, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(trash, "x.txt"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	log := logger.New(filepath.Join(base, "audit.log"), "测试")
	orig := spawnBackgroundCleanerFn
	spawnBackgroundCleanerFn = func([]string, string) error { return syscall.Errno(5) }
	defer func() { spawnBackgroundCleanerFn = orig }()

	total := &walker.Stats{}
	got := finishBackgroundTrash([]string{trash}, walker.Options{Workers: 2, Engine: "ntrel", Retries: 1}, log, total)
	if len(got) != 0 {
		t.Fatalf("同步兜底完成后待后台列表应清空，实际 %v", got)
	}
	if _, err := os.Stat(trash); !os.IsNotExist(err) {
		t.Fatalf("兜底未同步清理临时目录: %v", err)
	}
	if total.Files < 1 {
		t.Fatalf("兜底清理统计未累加: files=%d", total.Files)
	}
}

func TestFinishBackgroundTrashSuccessKeepsPending(t *testing.T) {
	base := t.TempDir()
	trash := filepath.Join(base, ".fdel-trash-bar-12345-1")
	if err := os.MkdirAll(trash, 0755); err != nil {
		t.Fatal(err)
	}
	log := logger.New(filepath.Join(base, "audit.log"), "测试")
	orig := spawnBackgroundCleanerFn
	spawnBackgroundCleanerFn = func([]string, string) error { return nil }
	defer func() { spawnBackgroundCleanerFn = orig }()

	total := &walker.Stats{}
	got := finishBackgroundTrash([]string{trash}, walker.Options{Workers: 2, Engine: "ntrel", Retries: 1}, log, total)
	if len(got) != 1 || got[0] != trash {
		t.Fatalf("成功移交后台后应保留待后台列表: %v", got)
	}
	if _, err := os.Stat(trash); err != nil {
		t.Fatalf("成功移交后台时主进程不应同步删除目录: %v", err)
	}
}
