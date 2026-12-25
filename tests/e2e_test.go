//go:build windows

// Package e2e_test 提供纯 Go 实现的端到端黑盒测试（替代早期 Python 脚本）。
// 特点：
//   - TestMain 自动用当前源码编译最新被测二进制，并调用 tools/genicon 嵌入图标后再测试；
//   - 每个子测试独立使用 t.TempDir() 隔离目录与日志，互不污染，也可通过 -run 单独运行任一子测试；
//   - 无需 Python 解释器，不受英文/中文 Windows 控制台代码页（cp1252/gbk）影响，go test ./... 一次跑完。
package e2e_test

import (
	"debug/pe"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

var (
	projectRoot string
	testBin     string
	testWorkDir string
)

func TestMain(m *testing.M) {
	wd, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	// 向上查找 go.mod 定位项目根目录（无论测试从哪个目录启动都可靠）
	cur := wd
	for {
		if _, err := os.Stat(filepath.Join(cur, "go.mod")); err == nil {
			projectRoot = cur
			break
		}
		next := filepath.Dir(cur)
		if next == cur {
			panic("未能定位项目根目录（找不到 go.mod）")
		}
		cur = next
	}

	tmp, err := os.MkdirTemp("", "fdel-e2e-*")
	if err != nil {
		panic(err)
	}
	testWorkDir = tmp
	testBin = filepath.Join(tmp, "fdel.exe")

	// 1) 编译最新源码
	build := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", testBin, "./cli")
	build.Dir = projectRoot
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "编译被测二进制失败: %v\n%s\n", err, out)
		os.RemoveAll(tmp)
		os.Exit(1)
	}

	// 2) 嵌入自定义图标（验证图标嵌入流程真实可用，且后续 E2E 测的就是带图标的最终形态二进制）
	gen := exec.Command("go", "run", "./tools/genicon", "-ico", filepath.Join(tmp, "fdel.ico"), "-exe", testBin)
	gen.Dir = projectRoot
	if out, err := gen.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "嵌入图标失败: %v\n%s\n", err, out)
		os.RemoveAll(tmp)
		os.Exit(1)
	}

	code := m.Run()
	os.RemoveAll(tmp)
	os.Exit(code)
}

// runResult 保存子进程运行结果。
type runResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// runCapture 捕获 stdout 与 stderr 的执行器（默认清除外部 FDEL_LOG_FILE 干扰，除非 extraEnv 显式指定）。
func runCapture(t *testing.T, bin, workDir, stdin string, extraEnv []string, args ...string) runResult {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = workDir
	cmd.Stdin = strings.NewReader(stdin)

	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "FDEL_LOG_FILE=") {
			env = append(env, e)
		}
	}
	cmd.Env = append(env, extraEnv...)

	var outBuf, errBuf strings.Builder
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf

	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			code = -1
		}
	}
	return runResult{Stdout: outBuf.String(), Stderr: errBuf.String(), ExitCode: code}
}

func makeTree(t *testing.T, path string, n int) {
	t.Helper()
	deep := filepath.Join(path, "sub", "deep")
	if err := os.MkdirAll(deep, 0755); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		fp := filepath.Join(deep, fmt.Sprintf("f%d.js", i))
		if err := os.WriteFile(fp, []byte(strings.Repeat("console.log(12345);\n", 20)), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func makeJunctionE2E(link, target string) error {
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		return fmt.Errorf("mklink /J failed: %v: %s", err, string(out))
	}
	return nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func countFiles(dir string) int {
	n := 0
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && info != nil && !info.IsDir() {
			n++
		}
		return nil
	})
	return n
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	s := string(b)
	return strings.TrimPrefix(s, "\uFEFF")
}

// ==================== 一、交互模式端到端子测试 ====================

func TestE2E_Interactive(t *testing.T) {
	// 每个用例独立沙盒，互不依赖
	t.Run("01_cancel_n_preserves_folder", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "t1")
		makeTree(t, d, 500)
		r := runCapture(t, testBin, sb, "n\n", nil, d)
		if !exists(d) {
			t.Fatal("输入 n 后目标未被保留")
		}
		if !strings.Contains(r.Stdout, "已取消") {
			t.Fatal("缺少取消提示")
		}
	})

	t.Run("02_preview_lists_file_count", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "t1")
		makeTree(t, d, 500)
		r := runCapture(t, testBin, sb, "n\n", nil, d)
		if !strings.Contains(r.Stdout, "500") || !strings.Contains(r.Stdout, "文件夹") {
			t.Fatal("未列出文件数量详情")
		}
	})

	t.Run("03_fullpath_shown_before_scan", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "t1")
		makeTree(t, d, 50)
		r := runCapture(t, testBin, sb, "n\n", nil, d)
		parts := strings.SplitN(r.Stdout, "正在只读统计", 2)
		if len(parts) < 2 || !strings.Contains(parts[0], d) {
			t.Fatal("统计前未显示完整路径")
		}
	})

	t.Run("04_enter_cancels_by_default", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "t1")
		makeTree(t, d, 50)
		runCapture(t, testBin, sb, "\n", nil, d)
		if !exists(d) {
			t.Fatal("直接回车未默认取消")
		}
	})

	t.Run("05_invalid_input_cancels", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "t1")
		makeTree(t, d, 50)
		runCapture(t, testBin, sb, "asdf\n", nil, d)
		if !exists(d) {
			t.Fatal("乱输字符未默认取消")
		}
	})

	t.Run("06_confirm_y_deletes_and_summary", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "t1")
		makeTree(t, d, 50)
		r := runCapture(t, testBin, sb, "y\n", nil, d)
		if exists(d) {
			t.Fatal("输入 y 后目录未删除")
		}
		if !strings.Contains(r.Stdout, "处理结果汇总") || !strings.Contains(r.Stdout, "所有目标均已彻底删除干净") {
			t.Fatalf("缺少完成汇总:\n%s", r.Stdout)
		}
	})

	t.Run("07_multi_targets_mixed_types", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "dir1")
		f := filepath.Join(sb, "file1.txt")
		makeTree(t, d, 30)
		os.WriteFile(f, []byte("hello"), 0644)
		r := runCapture(t, testBin, sb, "y\n", nil, d, f, filepath.Join(sb, "not_exist"))
		if exists(d) || exists(f) {
			t.Fatal("多目标未删干净")
		}
		if !strings.Contains(r.Stdout, "不存在") {
			t.Fatal("未正确跳过不存在路径")
		}
	})

	t.Run("08_dry_run_counts_dirs_no_delete", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "t3")
		makeTree(t, d, 50) // 2 个子目录：sub 与 deep
		r := runCapture(t, testBin, sb, "", nil, "--dry-run", d)
		if !strings.Contains(r.Stdout, "2 个目录") {
			t.Fatalf("dry-run 目录数不正确: %s", r.Stdout)
		}
		if !exists(d) {
			t.Fatal("dry-run 不应删除文件")
		}
	})

	t.Run("09_force_direct_delete", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "node_modules")
		makeTree(t, d, 100)
		runCapture(t, testBin, sb, "", nil, "-f", d)
		if exists(d) {
			t.Fatal("非交互模式未直接删除")
		}
	})

	t.Run("10_detach_d_releases_and_cleans_bg", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "detach_me")
		makeTree(t, d, 800)
		logp := filepath.Join(sb, "detach.log")
		runCapture(t, testBin, sb, "d\n", nil, "-l", logp, d)
		if exists(d) {
			t.Fatal("输入 d 后原目录未释放/删除")
		}
		deadline := time.Now().Add(60 * time.Second)
		var content string
		for time.Now().Before(deadline) {
			content = readLog(t, logp)
			if strings.Contains(content, "后台清理全部完成") {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if !strings.Contains(content, "后台清理全部完成") || !strings.Contains(content, ".fdel-trash-detach_me-") {
			t.Fatalf("日志未记录秒释放后台结果或临时目录名未包含原目录名:\n%s", content)
		}
	})

	t.Run("11_allow_dot_flag_removed", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "keep_me")
		makeTree(t, d, 10)
		r := runCapture(t, testBin, sb, "", nil, "--allow-dot", d)
		if r.ExitCode == 0 {
			t.Fatal("--allow-dot 应已移除并导致参数解析失败")
		}
		if !exists(d) {
			t.Fatal("非法 --allow-dot 调用不应删除目录")
		}
	})

	t.Run("15_removed_i_flag_rejected", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "keep_no_i")
		makeTree(t, d, 10)
		r := runCapture(t, testBin, sb, "y\n", nil, "-i", d)
		if r.ExitCode == 0 {
			t.Fatal("已移除的 -i 参数应被当作未知参数拒绝（非零退出码）")
		}
		if !exists(d) || countFiles(d) != 10 {
			t.Fatal("非法 -i 调用不应删除目录")
		}
	})

	t.Run("12_sensitive_prompt_enter_cancel_keeps_dir", func(t *testing.T) {
		prot := t.TempDir()
		makeTree(t, prot, 20)
		// 在 prot 中执行 fdel "."（默认交互）-> 敏感保护拦截 -> 只显示原因与对应提示 -> 直接回车取消退出
		r := runCapture(t, testBin, prot, "\n", nil, ".")
		if !exists(prot) || countFiles(prot) != 20 {
			t.Fatal("取消后敏感目录内文件未完整保留")
		}
		for _, want := range []string{"安全拦截", "原因：", "提示：", "按回车键退出"} {
			if !strings.Contains(r.Stdout, want) {
				t.Fatalf("输出缺少 %q:\n%s", want, r.Stdout)
			}
		}
		for _, bad := range []string{"请输入新的目录路径", "修改目录名", "当前保护上下文"} {
			if strings.Contains(r.Stdout, bad) {
				t.Fatalf("冗余提示不应再出现 %q:\n%s", bad, r.Stdout)
			}
		}
	})

	t.Run("13_sensitive_prompt_never_accepts_new_path", func(t *testing.T) {
		base := t.TempDir()
		prot := filepath.Join(base, "sensitive_cwd")
		newDir := filepath.Join(base, "another_normal_dir")
		makeTree(t, prot, 20)
		makeTree(t, newDir, 40)

		// 即使 stdin 里预先塞入了后续路径和 y，敏感全拦截也只读一次回车即退出，绝不读取或删除后续目标
		r := runCapture(t, testBin, prot, "\n"+newDir+"\ny\n", nil, ".")
		if r.ExitCode != 0 {
			t.Fatalf("敏感全拦截回车取消应正常退出码 0，实际 %d:\n%s", r.ExitCode, r.Stdout)
		}
		if !exists(newDir) || countFiles(newDir) != 40 {
			t.Fatalf("取消流程误删了后续路径对应的新目录！\n%s", r.Stdout)
		}
		if !exists(prot) || countFiles(prot) != 20 {
			t.Fatal("原敏感目录被误删或文件丢失！")
		}
		if strings.Contains(r.Stdout, "请输入新的目录路径") || strings.Contains(r.Stdout, "正在只读统计") {
			t.Fatalf("敏感全拦截不应出现路径重试或扫描:\n%s", r.Stdout)
		}
	})

	t.Run("14_sensitive_noninteractive_no_bypass_exit1", func(t *testing.T) {
		prot := t.TempDir()
		makeTree(t, prot, 15)
		logp := filepath.Join(prot, "..", "sens.log")
		r := runCapture(t, testBin, prot, "", nil, "-f", "-l", logp, ".")
		if r.ExitCode != 1 {
			t.Fatalf("敏感目录非交互拒绝应返回退出码 1，实际 %d", r.ExitCode)
		}
		if countFiles(prot) != 15 {
			t.Fatal("拒绝后敏感目录内文件丢失")
		}
		if !strings.Contains(r.Stderr, "原因：") || !strings.Contains(r.Stderr, "提示：") {
			t.Fatalf("CLI 敏感拒绝缺少简短原因与对应提示:\n%s", r.Stderr)
		}
	})
}

// ==================== 二、审计日志端到端子测试 ====================

func TestE2E_Logging(t *testing.T) {
	t.Run("default_persistent_log_written", func(t *testing.T) {
		// 默认日志应写到被测二进制所在目录下的 logs/fdel.log（非 Temp），无需 --log 参数
		sb := t.TempDir()
		d := filepath.Join(sb, "auto_target")
		makeTree(t, d, 50)
		runCapture(t, testBin, sb, "", nil, "-f", d) // 不传 FDEL_LOG_FILE 环境变量、不传 -l
		defaultLog := filepath.Join(filepath.Dir(testBin), "logs", "fdel.log")
		txt := readLog(t, defaultLog)
		if !strings.Contains(txt, d) || !strings.Contains(txt, "主程序执行完毕") {
			t.Fatalf("默认持久日志未记录本次删除:\n%s", tailString(txt, 1500))
		}
	})

	t.Run("custom_log_file_flags_and_env", func(t *testing.T) {
		sb := t.TempDir()

		// --log-file 参数
		c1 := filepath.Join(sb, "c1.log")
		d1 := filepath.Join(sb, "d1")
		makeTree(t, d1, 10)
		runCapture(t, testBin, sb, "", nil, "-f", "--log-file", c1, d1)
		if !strings.Contains(readLog(t, c1), d1) {
			t.Fatal("--log-file 未生效")
		}

		// -l 短参数优先于环境变量 FDEL_LOG_FILE
		c2 := filepath.Join(sb, "c2.log")
		envLog := filepath.Join(sb, "env_should_not.log")
		d2 := filepath.Join(sb, "d2")
		makeTree(t, d2, 10)
		runCapture(t, testBin, sb, "", []string{"FDEL_LOG_FILE=" + envLog}, "-f", "-l", c2, d2)
		if !strings.Contains(readLog(t, c2), d2) {
			t.Fatal("-l 未写入目标日志文件")
		}
		if exists(envLog) {
			t.Fatal("显式参数存在时不应写入环境变量日志路径")
		}

		// 环境变量单独生效
		d3 := filepath.Join(sb, "d3")
		makeTree(t, d3, 10)
		runCapture(t, testBin, sb, "", []string{"FDEL_LOG_FILE=" + envLog}, "-f", d3)
		if !strings.Contains(readLog(t, envLog), d3) {
			t.Fatal("环境变量 FDEL_LOG_FILE 未生效")
		}
	})

	t.Run("cancel_and_dry_run_and_safety_reject_logged", func(t *testing.T) {
		sb := t.TempDir()

		// 交互取消
		dCancel := filepath.Join(sb, "cancel_dir")
		makeTree(t, dCancel, 10)
		cLog1 := filepath.Join(sb, "cancel.log")
		runCapture(t, testBin, sb, "n\n", nil, "-l", cLog1, dCancel)
		if !exists(dCancel) || !strings.Contains(readLog(t, cLog1), "用户取消") {
			t.Fatal("取消操作未记入日志或误删了目录")
		}

		// dry-run
		dDry := filepath.Join(sb, "dry_dir")
		makeTree(t, dDry, 10)
		cLog2 := filepath.Join(sb, "dry.log")
		runCapture(t, testBin, sb, "", nil, "--dry-run", "-l", cLog2, dDry)
		if !exists(dDry) || !strings.Contains(readLog(t, cLog2), "dry-run 只统计不删除") {
			t.Fatal("dry-run 日志记录异常")
		}

		// 安全拦截 C:\
		cLog3 := filepath.Join(sb, "reject.log")
		r := runCapture(t, testBin, sb, "", nil, "-f", "-l", cLog3, "C:\\")
		if r.ExitCode != 1 || !strings.Contains(readLog(t, cLog3), "安全策略拒绝处理") {
			t.Fatalf("安全拒绝未写日志或退出码异常: exit=%d log=%s", r.ExitCode, readLog(t, cLog3))
		}

		// 桌面目录本身同样拒绝（返回退出码 1，绝不进入删除流程）
		home, _ := os.UserHomeDir()
		desktop := filepath.Join(home, "Desktop")
		cLog4 := filepath.Join(sb, "desktop.log")
		rDesk := runCapture(t, testBin, sb, "", nil, "-f", "-l", cLog4, desktop)
		if rDesk.ExitCode != 1 || !strings.Contains(rDesk.Stderr, "桌面") || !strings.Contains(rDesk.Stderr, "提示：") {
			t.Fatalf("桌面目录本身应被安全拦截: exit=%d stderr=%s", rDesk.ExitCode, rDesk.Stderr)
		}
	})

	t.Run("locked_files_detail_200_vs_screen_12", func(t *testing.T) {
		sb := t.TempDir()
		lockDir := filepath.Join(sb, "locked")
		os.MkdirAll(lockDir, 0755)

		var handles []syscall.Handle
		var names []string
		t.Cleanup(func() {
			for _, h := range handles {
				syscall.CloseHandle(h)
			}
		})
		for i := 0; i < 20; i++ {
			name := fmt.Sprintf("locked_%02d.dll", i)
			fp := filepath.Join(lockDir, name)
			os.WriteFile(fp, []byte("locked"), 0644)
			p16, _ := syscall.UTF16PtrFromString(fp)
			// 只共享读，不允许删除共享（FILE_SHARE_READ=1），制造真实 Windows 文件锁
			h, err := syscall.CreateFile(p16, syscall.GENERIC_READ, syscall.FILE_SHARE_READ, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
			if err != nil {
				t.Fatalf("加锁失败: %v", err)
			}
			handles = append(handles, h)
			names = append(names, name)
		}

		logp := filepath.Join(sb, "lock.log")
		r := runCapture(t, testBin, sb, "", nil, "-f", "-r=0", "-l", logp, lockDir)
		txt := readLog(t, logp)
		for _, n := range names {
			if !strings.Contains(txt, n) {
				t.Fatalf("日志缺少被锁文件 %s", n)
			}
		}
		detailLines := 0
		for _, ln := range strings.Split(txt, "\n") {
			if strings.Contains(ln, "    - ") && strings.Contains(ln, "locked_") {
				detailLines++
			}
		}
		screenLines := 0
		for _, ln := range strings.Split(r.Stderr, "\n") {
			if strings.HasPrefix(strings.TrimSpace(ln), "- ") {
				screenLines++
			}
		}
		if detailLines < 20 {
			t.Fatalf("日志明细行数不足: %d < 20", detailLines)
		}
		if screenLines > 12 {
			t.Fatalf("屏幕明细超过 12 条: %d", screenLines)
		}
		if !strings.Contains(r.Stderr, "未完全删净") || !strings.Contains(r.Stderr, "非空目录") {
			t.Fatalf("警告应同时说明未删文件/链接与非空残留目录:\n%s", r.Stderr)
		}
	})

	t.Run("detach_foreground_and_bg_share_log", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "bg_test")
		makeTree(t, d, 300)
		logp := filepath.Join(sb, "both.log")
		runCapture(t, testBin, sb, "", nil, "-f", "-d", "-l", logp, d)
		if exists(d) {
			t.Fatal("-d 未立即释放目录")
		}
		deadline := time.Now().Add(40 * time.Second)
		var txt string
		for time.Now().Before(deadline) {
			txt = readLog(t, logp)
			if strings.Contains(txt, "后台清理全部完成") {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if !strings.Contains(txt, "[主程序]") || !strings.Contains(txt, "[后台清理]") || !strings.Contains(txt, "后台清理全部完成") {
			t.Fatalf("前后台未写入同一日志或角色标记缺失:\n%s", tailString(txt, 1500))
		}
	})
}

// ==================== 三、图标资源嵌入验证 ====================

func TestE2E_IconResourceEmbedded(t *testing.T) {
	f, err := pe.Open(testBin)
	if err != nil {
		t.Fatalf("PE 解析失败: %v", err)
	}
	defer f.Close()

	opt, ok := f.OptionalHeader.(*pe.OptionalHeader64)
	if !ok {
		t.Fatal("OptionalHeader 不是 PE32+")
	}
	// IMAGE_DIRECTORY_ENTRY_RESOURCE = 2
	if opt.DataDirectory[2].VirtualAddress == 0 || opt.DataDirectory[2].Size == 0 {
		t.Fatal("PE 数据目录未注册图标资源 (.rsrc)")
	}

	var rsrcSec *pe.Section
	for _, s := range f.Sections {
		if s.Name == ".rsrc" {
			rsrcSec = s
			break
		}
	}
	if rsrcSec == nil {
		t.Fatal("缺少 .rsrc 节")
	}
	b, err := rsrcSec.Data()
	if err != nil || len(b) < 32 {
		t.Fatalf("读取 .rsrc 节内容失败: %v", err)
	}
	idCount := binary.LittleEndian.Uint16(b[14:16])
	if idCount < 2 {
		t.Fatalf("资源根目录类型项数量不足: %d < 2（应含 RT_ICON=3 与 RT_GROUP_ICON=14）", idCount)
	}
	firstType := binary.LittleEndian.Uint32(b[16:20])
	secondType := binary.LittleEndian.Uint32(b[24:28])
	if firstType != 3 || secondType != 14 {
		t.Fatalf("资源类型不符合预期（期望 RT_ICON=3, RT_GROUP_ICON=14）: got %d, %d", firstType, secondType)
	}
	t.Log("图标资源验证通过：.rsrc 节存在，RT_ICON 与 RT_GROUP_ICON 均已正确嵌入被测 exe。")
}

// ==================== 四、-d 改名语义与新增敏感目录保护验证 ====================

func TestE2E_DetachAndSafetyGuards(t *testing.T) {
	t.Run("detach_rename_failure_no_fallback_no_delete", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "busy_dir")
		makeTree(t, d, 50)

		// 模拟真实场景：目录内一个文件被以 GENERIC_READ 且不共享删除（不含 FILE_SHARE_DELETE）的方式占用，
		// Windows NTFS 会拒绝父目录改名（对应资源管理器提示“文件夹正在使用中”）
		lockedFile := filepath.Join(d, "sub", "deep", "f0.js")
		p16, err := syscall.UTF16PtrFromString(lockedFile)
		if err != nil {
			t.Fatal(err)
		}
		h, err := syscall.CreateFile(p16, syscall.GENERIC_READ, syscall.FILE_SHARE_READ /* 不含 FILE_SHARE_DELETE */, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
		if err != nil {
			t.Fatalf("加锁文件失败: %v", err)
		}
		defer syscall.CloseHandle(h)

		logp := filepath.Join(sb, "detach_fail.log")
		r := runCapture(t, testBin, sb, "", nil, "-f", "-d", "-l", logp, d)
		if r.ExitCode != 1 {
			t.Fatalf("改名失败必须返回退出码 1，实际 %d\nstdout=%s\nstderr=%s", r.ExitCode, r.Stdout, r.Stderr)
		}
		if !exists(d) || countFiles(d) != 50 {
			t.Fatalf("改名失败后严禁回退原地删除！目录存在=%v 剩余文件=%d", exists(d), countFiles(d))
		}
		if !strings.Contains(r.Stderr, "秒释放失败") || !strings.Contains(r.Stderr, "失败原因") {
			t.Fatalf("stderr 未清晰报告秒释放改名失败原因:\n%s", r.Stderr)
		}
		if strings.Contains(r.Stdout, "原地并行删除") || strings.Contains(r.Stdout, "[完成]") {
			t.Fatalf("改名失败后不应执行原地删除:\n%s", r.Stdout)
		}
		entries, _ := os.ReadDir(sb)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".fdel-trash-") {
				t.Fatalf("改名失败后不应留下临时目录: %s", e.Name())
			}
		}
	})

	t.Run("ancestor_parent_directory_blocked", func(t *testing.T) {
		base := t.TempDir()
		parentDir := filepath.Join(base, "proj_root")
		cwdDir := filepath.Join(parentDir, "node_modules")
		makeTree(t, cwdDir, 15)
		markerInParent := filepath.Join(parentDir, "keep.txt")
		os.WriteFile(markerInParent, []byte("important"), 0644)
		logp := filepath.Join(base, "anc.log")

		// 在 cwdDir 中传 ".."（指向 parentDir），应作为当前工作目录的上级被拦截
		r := runCapture(t, testBin, cwdDir, "", nil, "-f", "-l", logp, "..")
		if r.ExitCode != 1 {
			t.Fatalf("上级目录 .. 必须返回退出码 1，实际 %d", r.ExitCode)
		}
		if !exists(markerInParent) || countFiles(cwdDir) != 15 {
			t.Fatal("上级目录或当前目录内文件在拦截后丢失！")
		}
		if !strings.Contains(r.Stderr, "上级目录") {
			t.Fatalf("stderr 应说明是上级目录拦截:\n%s", r.Stderr)
		}

		// 但 cwdDir 内部自己的普通子目录允许正常删除（保护不误伤子目录）
		subInCwd := filepath.Join(cwdDir, "deep")
		r2 := runCapture(t, testBin, cwdDir, "", nil, "-f", "-l", logp, subInCwd)
		if r2.ExitCode != 0 || exists(subInCwd) {
			t.Fatalf("当前目录下的普通子目录应允许正常删除: exit=%d out=%s", r2.ExitCode, r2.Stdout)
		}
	})

	t.Run("exe_dir_and_cwd_protected_under_explorer_cwd", func(t *testing.T) {
		// 场景 A：模拟拖拽“程序所在文件夹本身”（如日志中拖入 H:\workspace\fast_delete）
		sb := t.TempDir()
		exeDir := filepath.Dir(testBin)
		r := runCapture(t, testBin, sb, "", nil, "-f", exeDir)
		if r.ExitCode != 1 || !exists(testBin) {
			t.Fatalf("程序自身所在目录必须被硬保护拒绝删除: exit=%d err=%s", r.ExitCode, r.Stderr)
		}
		if !strings.Contains(r.Stderr, "程序自身所在目录") {
			t.Fatalf("拦截原因未明确指出程序自身所在目录:\n%s", r.Stderr)
		}

		// 场景 B：模拟 Explorer 拖拽把 CWD 设为打开文件夹 parentDir：CWD 本身被拦，里面拖来的子目录放行
		parentDir := filepath.Join(sb, "opened_folder")
		child := filepath.Join(parentDir, "target_child")
		makeTree(t, parentDir, 5)
		makeTree(t, child, 10)
		rCwd := runCapture(t, testBin, parentDir, "", nil, "-f", parentDir)
		if rCwd.ExitCode != 1 || !exists(parentDir) {
			t.Fatalf("进程工作目录本身必须被拦截: exit=%d", rCwd.ExitCode)
		}
		rChild := runCapture(t, testBin, parentDir, "", nil, "-f", child)
		if rChild.ExitCode != 0 || exists(child) || !exists(filepath.Join(parentDir, "sub")) {
			t.Fatalf("父目录（CWD）受保护时不应影响其普通子目录删除: exit=%d out=%s", rChild.ExitCode, rChild.Stdout)
		}

		// 场景 C：交互（拖拽等价）模式下仅显示原因+对应提示并回车退出，目录完好
		rI := runCapture(t, testBin, parentDir, "\n", nil, ".", parentDir)
		if !exists(parentDir) {
			t.Fatal("交互模式被拦截的 CWD 目录被误删")
		}
		if !strings.Contains(rI.Stdout, "原因：") || !strings.Contains(rI.Stdout, "提示：") || !strings.Contains(rI.Stdout, "按回车键退出") {
			t.Fatalf("交互模式敏感拦截未按要求显示原因与提示:\n%s", rI.Stdout)
		}
	})
}

func TestE2E_BypassVariantsAndDryClean(t *testing.T) {
	t.Run("bypass_variants_rejected_noninteractive", func(t *testing.T) {
		sb := t.TempDir()
		logp := filepath.Join(sb, "bypass.log")
		badInputs := []string{`\\?\C:\Windows`, `C:\Windows.`, `C:`}
		// 8.3 短名测试必须基于“系统真实开启了 8.3 且存在该短名”的前提，不能写死 PROGRA~1（GitHub runner 默认关闭 8.3）
		if short := shortPathOf(`C:\Program Files`); short != "" {
			badInputs = append(badInputs, short)
		} else {
			t.Log("当前卷未开启 8.3 短名或无短路径，跳过短名端到端项（短名单元测试亦按环境自适应跳过）")
		}
		for _, in := range badInputs {
			r := runCapture(t, testBin, sb, "", nil, "-f", "-l", logp, in)
			if r.ExitCode != 1 {
				t.Fatalf("绕过变体 %q 应返回退出码 1，实际 %d\nstdout=%s\nstderr=%s", in, r.ExitCode, r.Stdout, r.Stderr)
			}
			if !strings.Contains(r.Stderr, "原因：") || !strings.Contains(r.Stderr, "提示：") {
				t.Fatalf("变体拦截提示格式不符 (%q):\n%s", in, r.Stderr)
			}
		}
		// 确认 Windows 目录本身仍在（从未进入删除流程）
		if !exists(`C:\Windows\System32\kernel32.dll`) {
			t.Fatal("kernel32.dll 不存在（检查环境异常）")
		}
	})

	t.Run("clean_trash_with_dry_run_does_not_delete_stale", func(t *testing.T) {
		sb := t.TempDir()
		target := filepath.Join(sb, "target_dir")
		makeTree(t, target, 5)
		stale := filepath.Join(sb, ".fdel-trash-stale_test-12345-1")
		makeTree(t, stale, 7)
		logp := filepath.Join(sb, "dryclean.log")

		r := runCapture(t, testBin, sb, "", nil, "--dry-run", "--clean-trash", "-l", logp, target)
		if r.ExitCode != 0 {
			t.Fatalf("dry-run 应返回 0: %d\n%s", r.ExitCode, r.Stdout)
		}
		if !exists(target) || !exists(stale) || countFiles(stale) != 7 {
			t.Fatal("dry-run + --clean-trash 不应删除历史临时目录或目标文件！")
		}
		if strings.Contains(readLog(t, logp), "顺手清理同级历史秒释放") {
			t.Fatal("dry-run 下不应打出已顺手清理日志")
		}
	})

	t.Run("detach_rename_failure_json_errors_positive", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "busy_json_dir")
		makeTree(t, d, 20)
		lockedFile := filepath.Join(d, "sub", "deep", "f0.js")
		p16, _ := syscall.UTF16PtrFromString(lockedFile)
		h, err := syscall.CreateFile(p16, syscall.GENERIC_READ, syscall.FILE_SHARE_READ, nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer syscall.CloseHandle(h)

		r := runCapture(t, testBin, sb, "", nil, "-f", "-d", "--json", "-l", filepath.Join(sb, "j.log"), d)
		if r.ExitCode != 1 {
			t.Fatalf("改名失败应返回退出码 1，实际 %d", r.ExitCode)
		}
		var parsed struct {
			Errors  int64 `json:"errors"`
			Results []struct {
				Target string `json:"target"`
				Error  string `json:"error"`
			} `json:"results"`
		}
		// stdout 中 JSON 单独成行输出
		lines := strings.Split(strings.TrimSpace(r.Stdout), "\n")
		jsonLine := lines[len(lines)-1]
		if err := json.Unmarshal([]byte(jsonLine), &parsed); err != nil {
			t.Fatalf("stdout 不是有效 JSON: %v\n%s", err, r.Stdout)
		}
		if parsed.Errors < 1 || len(parsed.Results) != 1 || parsed.Results[0].Error == "" {
			t.Fatalf("JSON errors 或 error 字段未如实反映改名失败: %+v", parsed)
		}
		if countFiles(d) != 20 {
			t.Fatal("改名失败仍不应回退删除文件")
		}
	})
}

func TestE2E_AliasBypassAndInternalGuard(t *testing.T) {
	t.Run("junction_alias_cannot_bypass_cwd_guard", func(t *testing.T) {
		base := t.TempDir()
		real := filepath.Join(base, "real")
		child := filepath.Join(real, "child")
		if err := os.MkdirAll(child, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(child, "keep.txt"), []byte("keep"), 0644); err != nil {
			t.Fatal(err)
		}
		alias := filepath.Join(base, "alias")
		if err := makeJunctionE2E(alias, base); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(alias, "real", "child")
		r := runCapture(t, testBin, child, "", nil, "-f", target)
		if r.ExitCode != 1 {
			t.Fatalf("别名指向 CWD 必须被拦截返回退出码 1，实际 %d\nstdout=%s\nstderr=%s", r.ExitCode, r.Stdout, r.Stderr)
		}
		if !strings.Contains(r.Stderr, "当前工作目录") {
			t.Fatalf("缺少 CWD 保护说明:\n%s", r.Stderr)
		}
		if _, err := os.Stat(filepath.Join(child, "keep.txt")); err != nil {
			t.Fatal("别名绕过导致 CWD 内文件被删！")
		}
	})

	t.Run("internal_trash_rejects_external_invocation", func(t *testing.T) {
		sb := t.TempDir()
		trashDir := filepath.Join(sb, ".fdel-trash-user_data-12345-1")
		if err := os.MkdirAll(trashDir, 0755); err != nil {
			t.Fatal(err)
		}
		keep := filepath.Join(trashDir, "keep.txt")
		if err := os.WriteFile(keep, []byte("keep"), 0644); err != nil {
			t.Fatal(err)
		}
		// 1) 无令牌：整体拒绝
		r1 := runCapture(t, testBin, sb, "", []string{"FDEL_BG_TOKEN="}, "--internal-trash", trashDir)
		if r1.ExitCode == 0 || !exists(keep) {
			t.Fatalf("无令牌内部模式应被拒绝: exit=%d keep=%v stderr=%s", r1.ExitCode, exists(keep), r1.Stderr)
		}
		// 2) 有合法格式令牌，但父进程不是同一个 fdel 可执行文件（测试进程直接启动）
		token := strings.Repeat("a", 64)
		r2 := runCapture(t, testBin, sb, "", []string{"FDEL_BG_TOKEN=" + token}, "--internal-trash", "--engine=posix", trashDir)
		if r2.ExitCode == 0 || !exists(keep) {
			t.Fatalf("外部直接调用内部模式应被拒绝: exit=%d keep=%v stderr=%s", r2.ExitCode, exists(keep), r2.Stderr)
		}
		if !strings.Contains(r2.Stderr, "父进程") {
			t.Fatalf("应说明父进程校验失败:\n%s", r2.Stderr)
		}
	})
}

func TestE2E_DefaultInteractiveMode(t *testing.T) {
	t.Run("cli_default_prompts_and_deletes_on_y", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "cli_default_target")
		makeTree(t, d, 30)
		// 不传 -i 也不传 -f：默认应进入交互确认
		r := runCapture(t, testBin, sb, "y\n", nil, d)
		if !strings.Contains(r.Stdout, "请输入选择") {
			t.Fatalf("命令行默认未进入交互确认界面:\n%s", r.Stdout)
		}
		if exists(d) {
			t.Fatal("默认交互确认输入 y 后应执行删除")
		}
	})

	t.Run("cli_default_enter_or_eof_cancels", func(t *testing.T) {
		sb := t.TempDir()
		for _, tc := range []struct {
			name  string
			stdin string
		}{{"enter", "\n"}, {"n_input", "n\n"}, {"eof_empty", ""}} {
			d := filepath.Join(sb, "keep_"+tc.name)
			makeTree(t, d, 10)
			r := runCapture(t, testBin, sb, tc.stdin, nil, d)
			if !exists(d) || countFiles(d) != 10 {
				t.Fatalf("%s：未确认时不应删除任何文件", tc.name)
			}
			if r.ExitCode != 0 {
				t.Fatalf("%s：用户取消应返回退出码 0，实际 %d", tc.name, r.ExitCode)
			}
		}
	})

	t.Run("force_and_dryrun_skip_but_json_does_not", func(t *testing.T) {
		sb := t.TempDir()

		dForce := filepath.Join(sb, "by_force_long")
		makeTree(t, dForce, 10)
		r1 := runCapture(t, testBin, sb, "", nil, "--force", dForce)
		if exists(dForce) || strings.Contains(r1.Stdout, "请输入选择") {
			t.Fatalf("--force 应跳过确认直接删除: exists=%v\n%s", exists(dForce), r1.Stdout)
		}

		// --json 不带 -f：不得跳过确认（回车取消则不删；输入 y 确认后才删并输出 JSON）
		dJSONKeep := filepath.Join(sb, "by_json_keep")
		makeTree(t, dJSONKeep, 10)
		rKeep := runCapture(t, testBin, sb, "\n", nil, "--json", dJSONKeep)
		if !exists(dJSONKeep) || !strings.Contains(rKeep.Stdout, "请输入选择") {
			t.Fatalf("--json 不带 -f 时也必须先交互确认（回车取消不删）: exists=%v\n%s", exists(dJSONKeep), rKeep.Stdout)
		}

		dJSONYes := filepath.Join(sb, "by_json_yes")
		makeTree(t, dJSONYes, 10)
		rYes := runCapture(t, testBin, sb, "y\n", nil, "--json", dJSONYes)
		if exists(dJSONYes) || !strings.Contains(rYes.Stdout, `"files"`) {
			t.Fatalf("--json 确认 y 后应删除并输出 JSON: exists=%v\n%s", exists(dJSONYes), rYes.Stdout)
		}

		// -f --json：跳过确认直接输出纯 JSON
		dJSONF := filepath.Join(sb, "by_json_force")
		makeTree(t, dJSONF, 10)
		r2 := runCapture(t, testBin, sb, "", nil, "-f", "--json", dJSONF)
		if exists(dJSONF) || !strings.Contains(r2.Stdout, `"files"`) || strings.Contains(r2.Stdout, "请输入选择") {
			t.Fatalf("-f --json 应跳过确认输出纯 JSON: exists=%v\n%s", exists(dJSONF), r2.Stdout)
		}

		dDry := filepath.Join(sb, "by_dryrun_auto")
		makeTree(t, dDry, 10)
		r3 := runCapture(t, testBin, sb, "", nil, "--dry-run", dDry)
		if !exists(dDry) || strings.Contains(r3.Stdout, "请输入选择") || !strings.Contains(r3.Stdout, "10 个文件") {
			t.Fatalf("--dry-run 只统计不删除，应自动跳过确认: exists=%v\n%s", exists(dDry), r3.Stdout)
		}
	})
}

// shortPathOf 返回指定目录的真实 8.3 短路径；若系统/卷未开启 8.3（返回长路径本身）则返回空串。
func shortPathOf(p string) string {
	p16, err := syscall.UTF16PtrFromString(p)
	if err != nil {
		return ""
	}
	buf := make([]uint16, 1024)
	r, _, _ := syscall.NewLazyDLL("kernel32.dll").NewProc("GetShortPathNameW").Call(
		uintptr(unsafe.Pointer(p16)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
	)
	if r == 0 || r >= uintptr(len(buf)) {
		return ""
	}
	s := syscall.UTF16ToString(buf[:r])
	if strings.Contains(s, "~") {
		return s
	}
	return ""
}

func tailString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
