//go:build windows

package walker

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"fdel/internal/winapi"
)

func runDeleteDir(t *testing.T, dir string, opt Options) (bool, *Stats, time.Duration) {
	t.Helper()
	ext, err := winapi.ToExtendedPath(dir)
	if err != nil {
		t.Fatalf("ToExtendedPath: %v", err)
	}
	start := time.Now()
	ok, st := DeleteSingleRoot(ext, opt)
	return ok, st, time.Since(start)
}

func TestLongPathReadonlyUnicode(t *testing.T) {
	base := t.TempDir()
	engines := []string{"win32", "posix", "ntrel"}
	for _, eng := range engines {
		testDir := base + "_test_" + eng
		if err := createDeepTree(testDir); err != nil {
			t.Fatal(err)
		}
		ok, st, dur := runDeleteDir(t, testDir, Options{Workers: 8, Engine: eng, Retries: 2})
		if !ok || atomic.LoadInt64(&st.ErrCount) != 0 {
			t.Fatalf("引擎 %s 删除报错: ok=%v errs=%d samples=%v", eng, ok, st.ErrCount, st.ErrSamples())
		}
		ext, _ := winapi.ToExtendedPath(testDir)
		if _, err := os.Stat(ext); err == nil {
			t.Fatalf("引擎 %s 删除后目录仍存在", eng)
		}
		t.Logf("引擎 %-5s 删除 >300 字符中文/emoji/只读树耗时: %s", eng, dur)
	}
}

func createDeepTree(root string) error {
	cur := root
	for i := 0; i < 10; i++ {
		cur = filepath.Join(cur, fmt.Sprintf("超长中文包名_%d_%s", i, strings.Repeat("pkg", 8)))
		extDir, err := winapi.ToExtendedPath(cur)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(extDir, 0755); err != nil {
			return err
		}
		for _, name := range []string{"索引.js", "📦package.json", "index.js"} {
			fp := filepath.Join(extDir, name)
			if err := os.WriteFile(fp, []byte("console.log(1)"), 0644); err != nil {
				return err
			}
			if name == "index.js" {
				os.Chmod(fp, 0444)
			}
		}
	}
	return nil
}

func makeJunction(link, target string) error {
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		return fmt.Errorf("mklink /J failed: %v: %s", err, string(out))
	}
	return nil
}

func TestJunctionSafety(t *testing.T) {
	base := t.TempDir()
	canary := filepath.Join(base, "canary_external")
	if err := os.MkdirAll(filepath.Join(canary, "important"), 0755); err != nil {
		t.Fatal(err)
	}
	precious := filepath.Join(canary, "important", "do_not_delete.txt")
	if err := os.WriteFile(precious, []byte("PRECIOUS"), 0644); err != nil {
		t.Fatal(err)
	}

	for _, eng := range []string{"win32", "ntrel"} {
		nmX := filepath.Join(base, "node_modules_"+eng)
		if err := os.MkdirAll(filepath.Join(nmX, "pkgA"), 0755); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(nmX, "pkgA", "index.js"), []byte("1"), 0644)
		if err := makeJunction(filepath.Join(nmX, "junction_to_canary"), canary); err != nil {
			t.Fatal(err)
		}
		ok, st, _ := runDeleteDir(t, nmX, Options{Workers: 8, Engine: eng, Retries: 2})
		if !ok || atomic.LoadInt64(&st.Links) != 1 {
			t.Fatalf("引擎 %s 期望删除 1 个链接，实际 links=%d errs=%d samples=%v", eng, st.Links, st.ErrCount, st.ErrSamples())
		}
		if _, err := os.Stat(precious); err != nil {
			t.Fatalf("灾难：Junction 指向的外部文件被误删了！%v", err)
		}
	}

	rootLink := filepath.Join(base, "root_junction")
	if err := makeJunction(rootLink, canary); err != nil {
		t.Fatal(err)
	}
	ok, _, _ := runDeleteDir(t, rootLink, Options{Workers: 4, Engine: "ntrel", Retries: 2})
	if !ok {
		t.Fatal("删除根 Junction 返回失败")
	}
	if _, err := os.Stat(precious); err != nil {
		t.Fatalf("灾难：根 Junction 指向的目标被误删！%v", err)
	}
}

func TestLockedFileNonBlockingAndConcurrentBuild(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "node_modules")
	if err := os.MkdirAll(filepath.Join(target, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	const fileCount = 3000
	for i := 0; i < fileCount; i++ {
		p := filepath.Join(target, "sub", fmt.Sprintf("f%d.js", i))
		if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	lockedPath := filepath.Join(target, "locked.dll")
	if err := os.WriteFile(lockedPath, []byte("locked"), 0644); err != nil {
		t.Fatal(err)
	}

	p16, _ := syscall.UTF16PtrFromString(lockedPath)
	h, err := syscall.CreateFile(p16, syscall.GENERIC_READ, syscall.FILE_SHARE_READ, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("加锁失败: %v", err)
	}

	opt := Options{Workers: 16, Engine: "ntrel", Retries: 1}
	start := time.Now()
	extTarget, _ := winapi.ToExtendedPath(target)
	ok, st := DeleteSingleRoot(extTarget, opt)
	dur := time.Since(start)
	syscall.CloseHandle(h)

	if ok {
		t.Fatal("文件被锁时不应报告 100% 全删成功")
	}
	if dur > 25*time.Second {
		t.Fatalf("有锁文件时耗时过长（疑似卡死重试）: %s", dur)
	}
	if atomic.LoadInt64(&st.ErrCount) != 1 {
		t.Fatalf("期望恰好 1 个文件失败，实际 %d (samples=%v)", st.ErrCount, st.ErrSamples())
	}
	if atomic.LoadInt64(&st.Files) < fileCount-1 {
		t.Fatalf("期望其余文件全部删掉，实际删除 %d / %d", st.Files, fileCount)
	}

	ok, st, _ = runDeleteDir(t, target, Options{Workers: 8, Engine: "ntrel", Retries: 2})
	if !ok || st.Files != 1 {
		t.Fatalf("解锁后补删未删净: ok=%v files=%d samples=%v", ok, st.Files, st.ErrSamples())
	}
}

func TestParallelRefCountStress(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "stress")
	var wg sync.WaitGroup
	for top := 0; top < 40; top++ {
		wg.Add(1)
		go func(top int) {
			defer wg.Done()
			for sub := 0; sub < 10; sub++ {
				d := filepath.Join(root, fmt.Sprintf("pkg_%d_%d", top, sub), "a", "b", "c")
				os.MkdirAll(d, 0755)
				for f := 0; f < 40; f++ {
					os.WriteFile(filepath.Join(d, fmt.Sprintf("m%d.js", f)), []byte("module.exports=1"), 0644)
				}
			}
		}(top)
	}
	wg.Wait()

	ok, st, dur := runDeleteDir(t, root, Options{Workers: 32, Engine: "ntrel", Retries: 2})
	if !ok {
		t.Fatalf("压测出现未删净项: errCount=%d dirNotEmpty=%d samples=%v", st.ErrCount, st.DirNotEmpty, st.ErrSamples())
	}
	wantFiles := int64(40 * 10 * 40)
	if st.Files != wantFiles {
		t.Fatalf("删除文件数不符: got %d want %d", st.Files, wantFiles)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("根目录未消失: %v", err)
	}
	t.Logf("1.6 万文件高并发压测通过：删除 %d 文件、%d 目录，耗时 %s", st.Files, st.Dirs, dur)
}

func TestNtQueryDirEquivalence(t *testing.T) {
	base := t.TempDir()
	sub := filepath.Join(base, "子目录_A")
	os.MkdirAll(sub, 0755)
	os.WriteFile(filepath.Join(base, "普通文件.js"), []byte("12345"), 0644)
	os.WriteFile(filepath.Join(base, "📦emoji文件.json"), []byte("abcdefgh"), 0644)
	roPath := filepath.Join(base, "只读.txt")
	os.WriteFile(roPath, []byte("ro"), 0444)
	os.Chmod(roPath, 0444)
	longName := strings.Repeat("长文件名测试", 30) + ".js"
	os.WriteFile(filepath.Join(base, longName), []byte("longname"), 0644)
	canary := t.TempDir()
	makeJunction(filepath.Join(base, "一个链接"), canary)

	ext, err := winapi.ToExtendedPath(base)
	if err != nil {
		t.Fatal(err)
	}
	type item struct {
		attr uint32
		size uint64
	}
	m1 := map[string]item{}
	winapi.ForEachEntry(ext, func(name string, attr uint32, size uint64) bool {
		m1[name] = item{attr, size}
		return true
	})

	sb := winapi.NewScratch()
	hDir, err := winapi.OpenDirForRelative(ext, sb)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.CloseHandle(hDir)
	m2 := map[string]item{}
	if err := winapi.ForEachEntryRel(hDir, sb, func(name string, attr uint32, size uint64) bool {
		if _, dup := m2[name]; dup {
			t.Fatalf("ForEachEntryRel 返回重复条目: %s", name)
		}
		m2[name] = item{attr, size}
		return true
	}); err != nil {
		t.Fatalf("ForEachEntryRel 报错: %v", err)
	}

	if len(m1) != len(m2) {
		t.Fatalf("条目数不一致: ForEachEntry=%d, ForEachEntryRel=%d", len(m1), len(m2))
	}
	for name, v1 := range m1 {
		v2, ok := m2[name]
		if !ok || v1 != v2 {
			t.Fatalf("条目 %s 不一致: %+v vs %+v", name, v1, v2)
		}
	}
}

func TestRemoveDirRetryDoesNotRetryNonTransientError(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(base, "not_a_dir.txt")
	if err := os.WriteFile(file, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	ext, err := winapi.ToExtendedPath(file)
	if err != nil {
		t.Fatal(err)
	}
	s := newStats()
	sb := winapi.NewScratch()
	start := time.Now()
	(&Options{Retries: 40, Engine: "win32"}).removeDirRetry(&dirTask{path: ext}, s, sb)
	dur := time.Since(start)
	if dur > 500*time.Millisecond {
		t.Fatalf("非瞬时错误不应按 Retries=40 重试（耗时 %s）", dur)
	}
	if atomic.LoadInt64(&s.ErrCount) != 1 {
		t.Fatalf("应记录 1 条删除错误，实际 %d", s.ErrCount)
	}
}

// TestRemoveLeafRelNoPathFallback 验证相对句柄删除失败时不再回退按 parentPath 拼接的全路径删除，
// 避免祖先被改名/替换为链接后误删别名目的地里的同名文件。
func TestRemoveLeafRelNoPathFallback(t *testing.T) {
	base := t.TempDir()
	actualDir := filepath.Join(base, "actual")
	decoyDir := filepath.Join(base, "decoy")
	if err := os.MkdirAll(actualDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(decoyDir, 0755); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(actualDir, "target.txt")
	if err := os.WriteFile(locked, []byte("locked"), 0644); err != nil {
		t.Fatal(err)
	}
	decoy := filepath.Join(decoyDir, "target.txt")
	if err := os.WriteFile(decoy, []byte("SAFE-DECOY"), 0644); err != nil {
		t.Fatal(err)
	}
	p16, _ := syscall.UTF16PtrFromString(locked)
	hLock, err := syscall.CreateFile(p16, syscall.GENERIC_READ, syscall.FILE_SHARE_READ, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.CloseHandle(hLock)

	actualExt, _ := winapi.ToExtendedPath(actualDir)
	sb := winapi.NewScratch()
	hDir, err := winapi.OpenDirForRelative(actualExt, sb)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.CloseHandle(hDir)

	s := newStats()
	(&Options{Retries: 0, Engine: "ntrel"}).removeLeafRelRetry(hDir, decoyDir, "target.txt", 0, s, sb)
	if atomic.LoadInt64(&s.ErrCount) != 1 {
		t.Fatalf("被占用文件应记录 1 条错误，实际 %d（files=%d）", s.ErrCount, s.Files)
	}
	if b, err := os.ReadFile(decoy); err != nil || string(b) != "SAFE-DECOY" {
		t.Fatalf("回退全路径误删了 decoy 文件: %q err=%v", string(b), err)
	}
}

// TestRemoveRelDirEmptyAndNotEmpty 验证相对句柄删除空目录成功、非空目录如实返回 DirNotEmpty 而非误报成功。
func TestRemoveRelDirEmptyAndNotEmpty(t *testing.T) {
	base := t.TempDir()
	parent := filepath.Join(base, "parent")
	emptyDir := filepath.Join(parent, "empty_dir")
	nonEmptyDir := filepath.Join(parent, "nonempty_dir")
	for _, d := range []string{emptyDir, nonEmptyDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(nonEmptyDir, "keep.txt"), []byte("keep"), 0644); err != nil {
		t.Fatal(err)
	}
	ext, _ := winapi.ToExtendedPath(parent)
	sb := winapi.NewScratch()
	hParent, err := winapi.OpenDirForRelative(ext, sb)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.CloseHandle(hParent)

	s := newStats()
	opt := &Options{Retries: 0, Engine: "ntrel"}
	opt.removeRelDirRetry(hParent, "empty_dir", emptyDir, s, sb)
	opt.removeRelDirRetry(hParent, "nonempty_dir", nonEmptyDir, s, sb)
	if atomic.LoadInt64(&s.Dirs) != 1 {
		t.Fatalf("应恰好删除 1 个空目录，实际 %d（nonempty 存在=%v）", s.Dirs, existsPath(nonEmptyDir))
	}
	if atomic.LoadInt64(&s.DirNotEmpty) != 1 || atomic.LoadInt64(&s.ErrCount) != 0 {
		t.Fatalf("非空目录应记 1 次 DirNotEmpty 且不记错误, 实际 DirNotEmpty=%d ErrCount=%d samples=%v",
			s.DirNotEmpty, s.ErrCount, s.ErrSamples())
	}
	if existsPath(emptyDir) {
		t.Fatal("空目录应已被删除")
	}
	if !existsPath(nonEmptyDir) || !existsPath(filepath.Join(nonEmptyDir, "keep.txt")) {
		t.Fatal("非空目录及其文件不应被误删")
	}
}

func existsPath(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// TestRemoveRelDirNoPathFallback 验证相对目录删除失败时不回退按 path 删除，避免误删别名路径上的空目录。
func TestRemoveRelDirNoPathFallback(t *testing.T) {
	base := t.TempDir()
	actualParent := filepath.Join(base, "actual_parent")
	sub := filepath.Join(actualParent, "sub")
	decoyDir := filepath.Join(base, "decoy_empty")
	for _, d := range []string{sub, decoyDir} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	// 以不共享模式占用 sub 目录句柄，使相对句柄删除必然失败
	sub16, _ := syscall.UTF16PtrFromString(sub)
	hLock, err := syscall.CreateFile(sub16, syscall.GENERIC_READ, 0, nil, syscall.OPEN_EXISTING, 0x02000000 /* FILE_FLAG_BACKUP_SEMANTICS */, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.CloseHandle(hLock)

	ext, _ := winapi.ToExtendedPath(actualParent)
	sb := winapi.NewScratch()
	hParent, err := winapi.OpenDirForRelative(ext, sb)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.CloseHandle(hParent)

	s := newStats()
	(&Options{Retries: 0, Engine: "ntrel"}).removeRelDirRetry(hParent, "sub", decoyDir, s, sb)
	if atomic.LoadInt64(&s.ErrCount) != 1 {
		t.Fatalf("被占用目录应记录 1 条错误，实际 %d (dirNotEmpty=%d, dirs=%d)", s.ErrCount, s.DirNotEmpty, s.Dirs)
	}
	if _, err := os.Stat(decoyDir); err != nil {
		t.Fatalf("回退全路径误删了 decoy 空目录: %v", err)
	}
}
