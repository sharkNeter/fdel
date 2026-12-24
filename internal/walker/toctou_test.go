//go:build windows

package walker

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"fdel/internal/winapi"
)

func makeDirJunction(t *testing.T, link, target string) {
	t.Helper()
	if err := makeJunction(link, target); err != nil {
		t.Fatal(err)
	}
}

// TestChildSwapToJunctionNeverFollowed 精确复现“子目录枚举后入队，在排队窗口内被外部进程替换为指向外部目录的 Junction”。
// 验证 openDirTaskHandle 通过父句柄相对打开后能识别出重解析点，拒绝进入目标目录。
func TestChildSwapToJunctionNeverFollowed(t *testing.T) {
	base := t.TempDir()
	canary := filepath.Join(base, "canary_outside")
	os.MkdirAll(canary, 0755)
	os.WriteFile(filepath.Join(canary, "do_not_delete.txt"), []byte("SAFE"), 0644)
	for i := 0; i < 100; i++ {
		os.WriteFile(filepath.Join(canary, fmt.Sprintf("c%d.dat", i)), []byte("keep"), 0644)
	}

	target := filepath.Join(base, "target")
	victim := filepath.Join(target, "victim")
	os.MkdirAll(victim, 0755)
	os.WriteFile(filepath.Join(victim, "old.js"), []byte("x"), 0644)

	// 打开父目录句柄
	sb := winapi.NewScratch()
	extTarget, _ := winapi.ToExtendedPath(target)
	hParent, err := winapi.OpenRootHandleNoFollow(extTarget, sb)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.CloseHandle(hParent)
	parentTask := &dirTask{hDir: hParent, pending: 100} // pending 保持正数，防止测试手动收尾时提前关闭父句柄

	childExt := extTarget + `\victim`
	// 模拟父目录枚举时入队的子任务（记录枚举时它是普通目录）
	childTask := &dirTask{path: childExt, name: "victim", parent: parentTask, pending: 1}

	// 模拟 TOCTOU 窗口内不可信代理把 victim 移走并在原位置放 Junction 指向外部 canary
	movedAway := filepath.Join(target, "victim_moved")
	if err := os.Rename(victim, movedAway); err != nil {
		t.Fatal(err)
	}
	makeDirJunction(t, victim, canary)

	s := newStats()
	proceed := (&Options{Workers: 4, Engine: "ntrel", Retries: 0}).openDirTaskHandle(childTask, s, sb)
	if proceed {
		t.Fatal("安全失败：被替换为 Junction 的子目录仍然被当成普通目录放行了！")
	}
	if childTask.hDir != 0 {
		t.Fatal("安全失败：跳过的子目录句柄未正确关闭")
	}

	// 外部诱饵目录必须一个文件都不少
	if _, err := os.Stat(filepath.Join(canary, "do_not_delete.txt")); err != nil {
		t.Fatalf("灾难：外部诱饵文件被越界删除！%v", err)
	}
	entries, _ := os.ReadDir(canary)
	if len(entries) != 101 {
		t.Fatalf("外部诱饵目录文件数变化：期望 101，实际 %d", len(entries))
	}
	// 原本被移走的真实子目录文件也不能被这次相对打开误删
	if _, err := os.Stat(filepath.Join(movedAway, "old.js")); err != nil {
		t.Fatalf("被替换移走的原目录文件不应被越界删除: %v", err)
	}
	t.Log("子目录 TOCTOU 替换为 Junction 测试通过：识别重解析点并拒绝跟随，外部目录 0 损失。")
}

// TestChildSwapToRegularFileHandledSafely 验证入队后子目录被替换为普通文件时，只删除该文件自身而不报错/不遍历。
func TestChildSwapToRegularFileHandledSafely(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "target")
	victim := filepath.Join(target, "victim")
	os.MkdirAll(victim, 0755)

	sb := winapi.NewScratch()
	extTarget, _ := winapi.ToExtendedPath(target)
	hParent, err := winapi.OpenRootHandleNoFollow(extTarget, sb)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.CloseHandle(hParent)
	parentTask := &dirTask{hDir: hParent, pending: 100}
	childExt := extTarget + `\victim`
	childTask := &dirTask{path: childExt, name: "victim", parent: parentTask, pending: 1}

	// 替换为普通文件
	os.RemoveAll(victim)
	if err := os.WriteFile(victim, []byte("i am a regular file now"), 0644); err != nil {
		t.Fatal(err)
	}

	s := newStats()
	proceed := (&Options{Workers: 4, Engine: "ntrel", Retries: 0}).openDirTaskHandle(childTask, s, sb)
	if proceed {
		t.Fatal("被替换成普通文件的子任务不应继续当目录遍历")
	}
	if _, err := os.Stat(victim); !os.IsNotExist(err) {
		t.Fatalf("被替换的普通文件应被直接清理掉，但仍存在: %v", err)
	}
	t.Log("子目录被替换为普通文件测试通过：仅删除该文件本身，未误当目录处理。")
}

// TestRootAncestorPathSwapDoesNotEscapeToCanary 模拟删除整棵大树期间，外部把【根目录】改名移走并在原路径创建指向外部 canary 的 Junction。
// 全路径删除工具在后续按全路径打开时会钻进 canary；句柄锚定的 ntrel 引擎必须始终只处理原物理目录，绝不进入 canary。
func TestRootAncestorPathSwapDoesNotEscapeToCanary(t *testing.T) {
	base := t.TempDir()
	rootDir := filepath.Join(base, "node_modules")
	movedRoot := filepath.Join(base, "node_modules_moved")
	canary := filepath.Join(base, "canary_external")

	os.MkdirAll(canary, 0755)
	const canaryFiles = 300
	for i := 0; i < canaryFiles; i++ {
		os.WriteFile(filepath.Join(canary, fmt.Sprintf("canary_%03d.txt", i)), []byte("important external data"), 0644)
	}

	// 构造较大的树（80 个目录 x 100 文件 = 8,000 文件），给并发遍历留出窗口让替换发生
	for d := 0; d < 80; d++ {
		sub := filepath.Join(rootDir, fmt.Sprintf("pkg_%03d", d), "lib")
		os.MkdirAll(sub, 0755)
		for f := 0; f < 100; f++ {
			os.WriteFile(filepath.Join(sub, fmt.Sprintf("m_%03d.js", f)), []byte("module.exports = 1;\n"), 0644)
		}
	}
	extRoot, _ := winapi.ToExtendedPath(rootDir)

	swapDone := make(chan bool, 1)
	go func() {
		// 等删除已经开始跑（至少删掉一部分文件）再替换祖先路径
		time.Sleep(15 * time.Millisecond)
		ok := false
		for retry := 0; retry < 100; retry++ {
			err := os.Rename(rootDir, movedRoot)
			if err == nil {
				// 在原来的根路径上放指向外部 canary 的 Junction
				if mkErr := makeJunctionErr(rootDir, canary); mkErr == nil {
					ok = true
				}
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		swapDone <- ok
	}()

	ok, st := DeleteSingleRoot(extRoot, Options{Workers: 4, Engine: "ntrel", Retries: 0})
	swapped := <-swapDone

	// 1) 无论如何外部 canary 里的 300 个文件必须 100% 完好！
	entries, err := os.ReadDir(canary)
	if err != nil {
		t.Fatalf("外部 canary 目录被删了？！%v", err)
	}
	if len(entries) != canaryFiles {
		t.Fatalf("灾难：根路径被替换为 Junction 后，外部 canary 文件被越界删除！期望 %d 个，剩余 %d 个", canaryFiles, len(entries))
	}

	t.Logf("根祖先路径替换测试完成: swapped=%v, 删除返回 ok=%v, ErrCount=%d, 原树已删文件=%d, 外部 canary 完好文件数=%d",
		swapped, ok, st.ErrCount, st.Files, len(entries))
	if !swapped {
		t.Log("（提示：外部 Rename 在极高速删除完成前未抢到窗口，但 canary 完好性断言已通过）")
	}
}

func makeJunctionErr(link, target string) error {
	return exec.Command("cmd", "/c", "mklink", "/J", link, target).Run()
}
