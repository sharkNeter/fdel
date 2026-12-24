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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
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
		r := runCapture(t, testBin, sb, "n\n", nil, "-i", d)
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
		r := runCapture(t, testBin, sb, "n\n", nil, "-i", d)
		if !strings.Contains(r.Stdout, "500") || !strings.Contains(r.Stdout, "文件夹") {
			t.Fatal("未列出文件数量详情")
		}
	})

	t.Run("03_fullpath_shown_before_scan", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "t1")
		makeTree(t, d, 50)
		r := runCapture(t, testBin, sb, "n\n", nil, "-i", d)
		parts := strings.SplitN(r.Stdout, "开始只读扫描统计", 2)
		if len(parts) < 2 || !strings.Contains(parts[0], d) {
			t.Fatal("扫描前未显示完整路径")
		}
	})

	t.Run("04_enter_cancels_by_default", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "t1")
		makeTree(t, d, 50)
		runCapture(t, testBin, sb, "\n", nil, "-i", d)
		if !exists(d) {
			t.Fatal("直接回车未默认取消")
		}
	})

	t.Run("05_invalid_input_cancels", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "t1")
		makeTree(t, d, 50)
		runCapture(t, testBin, sb, "asdf\n", nil, "-i", d)
		if !exists(d) {
			t.Fatal("乱输字符未默认取消")
		}
	})

	t.Run("06_confirm_y_deletes_and_summary", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "t1")
		makeTree(t, d, 50)
		r := runCapture(t, testBin, sb, "y\n", nil, "-i", d)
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
		r := runCapture(t, testBin, sb, "y\n", nil, "-i", d, f, filepath.Join(sb, "not_exist"))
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

	t.Run("09_noninteractive_direct_delete", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "node_modules")
		makeTree(t, d, 100)
		runCapture(t, testBin, sb, "", nil, d)
		if exists(d) {
			t.Fatal("非交互模式未直接删除")
		}
	})

	t.Run("10_detach_d_releases_and_cleans_bg", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "detach_me")
		makeTree(t, d, 800)
		logp := filepath.Join(sb, "detach.log")
		runCapture(t, testBin, sb, "d\n", nil, "-i", "-l", logp, d)
		if exists(d) {
			t.Fatal("输入 d 后原目录未释放/删除")
		}
		deadline := time.Now().Add(60 * time.Second)
		var content string
		for time.Now().Before(deadline) {
			content = readLog(t, logp)
			if strings.Contains(content, "后台清理全部完成") || strings.Contains(content, "原地并行删除") {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if !strings.Contains(content, "后台清理全部完成") && !strings.Contains(content, "原地并行删除") {
			t.Fatalf("日志未记录秒释放后台或回退结果:\n%s", content)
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

	t.Run("12_sensitive_prompt_cancel_keeps_dir", func(t *testing.T) {
		prot := t.TempDir()
		makeTree(t, prot, 20)
		// 在 prot 中执行 fdel -i "." -> 当前目录属敏感保护 -> 提示改名重试 -> 回车取消
		r := runCapture(t, testBin, prot, "\n", nil, "-i", ".")
		if !exists(prot) || countFiles(prot) != 20 {
			t.Fatal("取消后敏感目录内文件未完整保留")
		}
		if !strings.Contains(r.Stdout, "敏感目录") || !strings.Contains(r.Stdout, "修改目录名") || !strings.Contains(r.Stdout, "重试") {
			t.Fatalf("缺少敏感目录改名重试提示:\n%s", r.Stdout)
		}
	})

	t.Run("13_sensitive_retry_new_path_only_deletes_new", func(t *testing.T) {
		base := t.TempDir()
		prot := filepath.Join(base, "sensitive_cwd")
		newDir := filepath.Join(base, "renamed_normal_dir")
		makeTree(t, prot, 20)
		makeTree(t, newDir, 40)

		// 第一轮 "." 被拦截 -> 输入新路径 -> 第二轮正常扫描 -> 输入 y 确认
		r := runCapture(t, testBin, prot, newDir+"\ny\n", nil, "-i", ".")
		if exists(newDir) {
			t.Fatalf("改名重试并确认后新目录应被删除:\n%s", r.Stdout)
		}
		if !exists(prot) || countFiles(prot) != 20 {
			t.Fatal("原敏感目录被误删或文件丢失！")
		}
	})

	t.Run("14_sensitive_noninteractive_no_bypass_exit1", func(t *testing.T) {
		prot := t.TempDir()
		makeTree(t, prot, 15)
		logp := filepath.Join(prot, "..", "sens.log")
		r := runCapture(t, testBin, prot, "", nil, "-l", logp, ".")
		if r.ExitCode != 1 {
			t.Fatalf("敏感目录非交互拒绝应返回退出码 1，实际 %d", r.ExitCode)
		}
		if countFiles(prot) != 15 {
			t.Fatal("拒绝后敏感目录内文件丢失")
		}
		if !strings.Contains(r.Stderr, "修改目录名") || !strings.Contains(r.Stderr, "安全保护说明") {
			t.Fatalf("CLI 敏感拒绝缺少手动改名重试建议:\n%s", r.Stderr)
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
		runCapture(t, testBin, sb, "", nil, d) // 不传 FDEL_LOG_FILE 环境变量、不传 -l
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
		runCapture(t, testBin, sb, "", nil, "--log-file", c1, d1)
		if !strings.Contains(readLog(t, c1), d1) {
			t.Fatal("--log-file 未生效")
		}

		// -l 短参数优先于环境变量 FDEL_LOG_FILE
		c2 := filepath.Join(sb, "c2.log")
		envLog := filepath.Join(sb, "env_should_not.log")
		d2 := filepath.Join(sb, "d2")
		makeTree(t, d2, 10)
		runCapture(t, testBin, sb, "", []string{"FDEL_LOG_FILE=" + envLog}, "-l", c2, d2)
		if !strings.Contains(readLog(t, c2), d2) {
			t.Fatal("-l 未写入目标日志文件")
		}
		if exists(envLog) {
			t.Fatal("显式参数存在时不应写入环境变量日志路径")
		}

		// 环境变量单独生效
		d3 := filepath.Join(sb, "d3")
		makeTree(t, d3, 10)
		runCapture(t, testBin, sb, "", []string{"FDEL_LOG_FILE=" + envLog}, d3)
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
		runCapture(t, testBin, sb, "n\n", nil, "-i", "-l", cLog1, dCancel)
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
		r := runCapture(t, testBin, sb, "", nil, "-l", cLog3, "C:\\")
		if r.ExitCode != 1 || !strings.Contains(readLog(t, cLog3), "安全策略拒绝处理") {
			t.Fatalf("安全拒绝未写日志或退出码异常: exit=%d log=%s", r.ExitCode, readLog(t, cLog3))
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
		r := runCapture(t, testBin, sb, "", nil, "-r=0", "-l", logp, lockDir)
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
	})

	t.Run("detach_foreground_and_bg_share_log", func(t *testing.T) {
		sb := t.TempDir()
		d := filepath.Join(sb, "bg_test")
		makeTree(t, d, 300)
		logp := filepath.Join(sb, "both.log")
		runCapture(t, testBin, sb, "", nil, "-d", "-l", logp, d)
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

func tailString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
