//go:build windows

// fdel 命令行入口：只负责参数解析、模式组装、审计日志串联与结果输出，具体逻辑下沉到 internal 各包。
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"fdel/internal/logger"
	"fdel/internal/safety"
	"fdel/internal/ui"
	"fdel/internal/walker"
	"fdel/internal/winapi"
)

const version = "1.7.0"

func printUsage() {
	fmt.Printf(`fdel v%s — Windows 原生并行极速删除工具（专治 node_modules / venv / .git）

用法:
  fdel [选项] 目录1 [目录2 ...]        并行删除一个或多个目录
  fdel                                查看帮助
  （可以把文件夹或文件拖到 fdel.exe 图标上：会先列出完整路径与详情并二次确认，确认后才删并实时显示进度）

常用选项:
  -d, --detach         【秒释放模式】先把目录同卷改名移走、立刻返回（可马上重新 npm install），
                       再由后台隐藏子进程慢慢清理真实文件（自动耐心重试被临时占用的文件）。
  -n, --dry-run        只枚举统计、不删除，查看文件数、大小和纯枚举速度。
  -j, --workers N      并发线程数（默认 %d；按逻辑核数/2 并限制在 3~8 之间，避免 NTFS 锁竞争）
      --engine MODE    删除引擎：ntrel（默认，NtOpenFile 父目录相对删除，对应 Linux unlinkat 模型，最快）
                       win32（传统 DeleteFileW 全路径删除，兼容对比用）、posix（句柄忽略只读删除）
  -r, --retries N      遇到文件被临时占用时的前台重试次数（默认 2；绝不无脑长退避卡死）
      --clean-trash    顺便清理同级目录下以前遗留的 .fdel-trash-* 后台垃圾目录
      --allow-dot      允许删除 "." 等非常规目标（默认拒绝防止手滑）
  -i, --interactive    交互确认模式：删除前列出目标详情并二次确认（拖拽到图标时自动启用）
  -q, --quiet          静默模式：屏幕只输出错误（注意：审计日志仍然会写文件）
      --json           输出 JSON 统计到屏幕（审计日志仍写文件，不会污染屏幕 JSON）

日志配置（默认始终写日志到持久目录，不会被 Temp 清理）:
  默认日志路径: fdel.exe 所在目录下的 logs\fdel.log（若 exe 目录无写权限回退 %%LOCALAPPDATA%%\fdel\logs\fdel.log）
  修改日志路径优先级（从高到低）:
    1) 命令行参数 -l "路径" 或 --log-file "路径"
    2) 环境变量 FDEL_LOG_FILE（适合永久自定义默认位置）
    3) 上述默认持久目录
  其它说明:
    - 所有运行、取消、统计、拒绝、后台清理都写入同一日志；每条事件实时追加写盘。
    - 超过 10MB 自动轮转为 fdel.log.old；--log 参数保留兼容（不加它也始终写日志）。

工程化构建:
  go build -o fdel.exe ./cmd/fdel
  或直接双击运行 scripts\build.bat（自动执行 vet + 单元测试 + 编译）

示例:
  fdel node_modules .venv venv
  fdel -d --log node_modules && npm install    # 秒释放，前台与后台记录都进同一日志
  fdel -l "D:\logs\fdel.log" node_modules      # 指定日志文件路径
  fdel --dry-run node_modules                  # 只统计不删，日志照样记录
`, version, walker.DefaultWorkers())
}

func main() {
	restoreConsole := ui.EnableUTF8Console()
	defer restoreConsole()

	var (
		detach      = flag.Bool("d", false, "秒释放模式：先改名移走立即返回，后台清理")
		detachLong  = flag.Bool("detach", false, "秒释放模式（同 -d）")
		dryRun      = flag.Bool("n", false, "只统计不删除")
		dryRunLong  = flag.Bool("dry-run", false, "只统计不删除（同 -n）")
		workers     = flag.Int("j", walker.DefaultWorkers(), "并发线程数")
		workersLong = flag.Int("workers", 0, "并发线程数（同 -j）")
		engine      = flag.String("engine", "ntrel", "删除引擎 ntrel(默认,相对句柄)|win32|posix")
		retries     = flag.Int("r", 2, "瞬时占用重试次数")
		retriesLong = flag.Int("retries", -1, "瞬时占用重试次数（同 -r）")
		cleanTrash  = flag.Bool("clean-trash", false, "清理同级遗留 .fdel-trash-* 目录")
		allowDot    = flag.Bool("allow-dot", false, "允许删除当前目录等非常规目标")
		quiet       = flag.Bool("q", false, "静默模式")
		quietLong   = flag.Bool("quiet", false, "静默模式（同 -q）")
		jsonOut     = flag.Bool("json", false, "以 JSON 格式输出统计结果（方便脚本调用）")
		interact    = flag.Bool("i", false, "交互确认模式：删除前列出目标详情并二次确认")
		interactLng = flag.Bool("interactive", false, "交互确认模式（同 -i）")
		logCompat   = flag.Bool("log", false, "兼容参数：现在始终写日志，无需显式加此参数")
		logFileFlg  = flag.String("log-file", "", "指定日志文件路径（默认 fdel.exe 同目录 logs\\fdel.log）")
		logShort    = flag.String("l", "", "指定日志文件路径（同 --log-file）")
		ver         = flag.Bool("version", false, "显示版本")

		// 内部参数：后台隐藏子进程模式
		internalTrash = flag.Bool("internal-trash", false, "")
	)
	_ = logCompat
	flag.Usage = printUsage
	flag.Parse()

	isInternal := *internalTrash
	q := *quiet || *quietLong
	baseOpt := walker.Options{
		Workers: *workers,
		Engine:  strings.ToLower(*engine),
		Retries: *retries,
		DryRun:  *dryRun || *dryRunLong,
	}
	if *workersLong > 0 {
		baseOpt.Workers = *workersLong
	}
	if *retriesLong >= 0 {
		baseOpt.Retries = *retriesLong
	}
	useDetach := *detach || *detachLong
	if baseOpt.Engine != "win32" && baseOpt.Engine != "posix" && baseOpt.Engine != "ntrel" {
		fmt.Fprintf(os.Stderr, "[错误] 未知 engine: %s（可选 ntrel、win32 或 posix）\n", baseOpt.Engine)
		os.Exit(1)
	}
	if baseOpt.Workers < 1 {
		baseOpt.Workers = 1
	}
	if baseOpt.Workers > 256 {
		baseOpt.Workers = 256
	}

	if *ver {
		fmt.Printf("fdel v%s\n", version)
		return
	}

	flagLogPath := *logFileFlg
	if flagLogPath == "" {
		flagLogPath = *logShort
	}
	resolvedLogPath := logger.ResolveLogPath(flagLogPath)
	logRole := "主程序"
	if isInternal {
		logRole = "后台清理"
	}
	log := logger.New(resolvedLogPath, logRole)

	explorerLaunch := safety.IsExplorerParent()
	launchWay := "终端命令行直接执行"
	if explorerLaunch {
		launchWay = "资源管理器拖拽/双击启动"
	}
	exePath, _ := os.Executable()
	wd, _ := os.Getwd()
	log.Event("启动", "fdel v%s 开始运行 | 启动方式: %s | 可执行文件: %s\n原始命令行参数: %s\n工作目录: %s\n运行参数配置: engine=%s workers=%d retries=%d detach=%v dryRun=%v cleanTrash=%v json=%v\n本次日志文件: %s",
		version, launchWay, exePath, strings.Join(os.Args, " "), wd, baseOpt.Engine, baseOpt.Workers, baseOpt.Retries, useDetach, baseOpt.DryRun, *cleanTrash, *jsonOut, resolvedLogPath)

	if isInternal {
		code := runBackgroundTrash(flag.Args(), baseOpt, log)
		log.Event("结束", "后台清理子进程退出，退出码=%d", code)
		os.Exit(code)
	}

	args := flag.Args()
	if len(args) == 0 {
		log.Event("结束", "未传入删除目标，仅显示帮助，未执行任何删除")
		printUsage()
		pauseIfExplorer(false)
		return
	}

	interactiveMode := !*jsonOut && (explorerLaunch || *interact || *interactLng)
	if interactiveMode {
		log.Event("模式", "进入交互确认模式，等待用户二次确认...")
		choice := ui.RunInteractiveConfirm(args, log)
		if choice == "" {
			log.Event("结束", "主程序退出（用户取消删除），未删除任何目标")
			if !*jsonOut && !q {
				fmt.Printf("操作日志已写入: %s\n", resolvedLogPath)
			}
			pauseIfExplorer(false)
			return
		}
		useDetach = (choice == "d")
	} else {
		log.Event("模式", "非交互模式直接执行（未弹确认界面）")
	}

	startAll := time.Now()
	totalStats := &walker.Stats{}
	hadFatal := false
	var bgTrashList []string
	type targetResult struct {
		Target    string  `json:"target"`
		Files     int64   `json:"files"`
		Dirs      int64   `json:"dirs"`
		Links     int64   `json:"links"`
		Bytes     int64   `json:"bytes"`
		Errors    int64   `json:"errors"`
		ElapsedMs float64 `json:"elapsed_ms"`
		Detached  bool    `json:"detached,omitempty"`
	}
	var results []targetResult
	showLiveProgress := interactiveMode && !q

	for i, rawTarget := range args {
		absPath, err := safety.CheckTargetSafety(rawTarget, *allowDot)
		if err != nil {
			log.Event("拒绝", "安全策略拒绝处理第 %d 个目标 | 原始输入: %s | 原因: %v", i+1, rawTarget, err)
			fmt.Fprintf(os.Stderr, "[拒绝] %s: %v\n", rawTarget, err)
			hadFatal = true
			continue
		}
		extPath, err := winapi.ToExtendedPath(absPath)
		if err != nil {
			log.Event("错误", "路径解析失败: 原始输入=%s 原因=%v", rawTarget, err)
			fmt.Fprintf(os.Stderr, "[错误] %s: %v\n", rawTarget, err)
			hadFatal = true
			continue
		}

		if *cleanTrash {
			cleaned, st := walker.CollectStaleTrash(absPath, baseOpt)
			for _, cp := range cleaned {
				log.Event("清理", "顺手清理同级历史秒释放垃圾目录: %s", cp)
			}
			totalStats.Add(st)
		}

		if useDetach && !baseOpt.DryRun {
			if attr, gerr := winapi.GetFileAttributes(extPath); gerr == nil && attr&winapi.FileAttributeReparsePoint == 0 && attr&winapi.FileAttributeDirectory != 0 {
				trashPath := walker.NextTrashPath(absPath, os.Getpid(), i)
				trashExt, terr := winapi.ToExtendedPath(trashPath)
				if terr == nil {
					t0 := time.Now()
					if merr := winapi.MoveRename(extPath, trashExt); merr == nil {
						bgTrashList = append(bgTrashList, trashPath)
						renDur := time.Since(t0)
						log.Event("秒释放", "目标 [%d/%d] 同卷改名移走成功 | 原路径: %s -> 临时垃圾目录: %s | 改名耗时: %s | 路径已立即可重建，等待后台子进程清理真实文件",
							i+1, len(args), absPath, trashPath, renDur.String())
						results = append(results, targetResult{
							Target: absPath, Detached: true,
							ElapsedMs: float64(renDur.Nanoseconds()) / 1e6,
						})
						if !q && !*jsonOut {
							fmt.Printf("[秒释放] %s -> 已移出原路径（耗时 %s），后台正在清理...\n", absPath, renDur.Round(time.Microsecond))
						}
						continue
					} else {
						log.Event("回退", "目标 [%d/%d] 秒释放改名失败 (%v)，转为原地并行删除: %s", i+1, len(args), merr, absPath)
						if !q {
							fmt.Printf("[提示] %s 改名移走失败（%v），转为原地并行删除\n", absPath, merr)
						}
					}
				}
			}
		}

		actDesc := "原地并行删除"
		if baseOpt.DryRun {
			actDesc = "dry-run 只统计不删除"
		}
		log.Event("执行", "开始处理目标 [%d/%d]: %s（动作: %s）", i+1, len(args), absPath, actDesc)

		runOpt := baseOpt
		var stopProg func()
		if showLiveProgress {
			var onUpdate func(walker.ProgressSnapshot)
			onUpdate, stopProg = ui.NewProgressDisplay("正在删除", true)
			runOpt.OnProgress = onUpdate
		}

		t0 := time.Now()
		ok, st := walker.DeleteSingleRoot(extPath, runOpt)
		if stopProg != nil {
			stopProg()
		}
		elapsed := time.Since(t0)
		totalStats.Add(st)

		results = append(results, targetResult{
			Target: absPath, Files: st.Files, Dirs: st.Dirs, Links: st.Links,
			Bytes: st.Bytes, Errors: st.ErrCount + st.DirNotEmpty,
			ElapsedMs: float64(elapsed.Nanoseconds()) / 1e6,
		})

		logResult(log, i, len(args), absPath, ok, st, elapsed)

		items := st.Files + st.Links
		rate := float64(items) / maxFloat(elapsed.Seconds(), 1e-6)

		if baseOpt.DryRun {
			if !q && !*jsonOut {
				fmt.Printf("[统计] %s: %d 个文件, %d 个目录, %d 个链接, 逻辑大小 %s | 枚举耗时 %s (%.0f 项/秒)\n",
					absPath, st.Files, st.Dirs, st.Links, ui.FormatBytes(st.Bytes), elapsed.Round(time.Microsecond), rate)
			}
			continue
		}

		if !q && !*jsonOut {
			fmt.Printf("[完成] %s: 删除 %d 文件 + %d 目录 + %d 链接（%s），耗时 %s（%.0f 项/秒）\n",
				absPath, st.Files, st.Dirs, st.Links, ui.FormatBytes(st.Bytes), elapsed.Round(time.Millisecond), rate)
		}
		if !ok && !*jsonOut {
			fmt.Fprintf(os.Stderr, "[警告] %s 有 %d 个文件/链接未能删除（通常是被进程/杀软临时占用），剩余目录结构已保留以便稍后重删。\n", absPath, st.ErrCount)
		}
	}

	bgLogDisplay := resolvedLogPath
	if len(bgTrashList) > 0 {
		if err := spawnBackgroundCleaner(bgTrashList, log.Path()); err != nil {
			log.Event("错误", "启动后台清理子进程失败 (%v)，改为当前进程直接清理 %d 个移出目录", err, len(bgTrashList))
			fmt.Fprintf(os.Stderr, "[警告] 启动后台清理进程失败（%v），将在前台直接删除遗留垃圾目录\n", err)
			for _, tp := range bgTrashList {
				if ext, err := winapi.ToExtendedPath(tp); err == nil {
					_, st := walker.DeleteSingleRoot(ext, baseOpt)
					totalStats.Add(st)
					log.Event("结果", "主进程兜底清理 %s: 文件 %d 目录 %d 未删 %d", tp, st.Files, st.Dirs, st.ErrCount)
				}
			}
		} else {
			log.Event("后台清理", "已启动无窗口后台清理子进程处理 %d 个移出目录（写入同一日志文件，标记 [后台清理]）", len(bgTrashList))
			if !q && !*jsonOut {
				fmt.Printf("提示：后台清理完成后可查看同一日志确认结果：%s\n", bgLogDisplay)
			}
		}
	}

	if *jsonOut {
		summary := map[string]interface{}{
			"files":      totalStats.Files,
			"dirs":       totalStats.Dirs,
			"links":      totalStats.Links,
			"bytes":      totalStats.Bytes,
			"errors":     totalStats.ErrCount,
			"dir_left":   totalStats.DirNotEmpty,
			"bg_pending": len(bgTrashList),
			"elapsed_ms": float64(time.Since(startAll).Nanoseconds()) / 1e6,
			"results":    results,
		}
		b, _ := json.Marshal(summary)
		fmt.Println(string(b))
	}

	if !*jsonOut && totalStats.ErrCount > 0 && len(bgTrashList) == 0 {
		fmt.Fprintf(os.Stderr, "\n未删除项示例（最多显示 12 条，完整明细见日志 %s）：\n", resolvedLogPath)
		samples := totalStats.ErrSamples()
		shown := 0
		for _, s := range samples {
			if shown >= 12 {
				break
			}
			fmt.Fprintf(os.Stderr, "  - %s\n", strings.TrimPrefix(s, `\\?\`))
			shown++
		}
	}

	if interactiveMode && !baseOpt.DryRun && !*jsonOut {
		fmt.Println()
		fmt.Println("==============================================================")
		fmt.Println("  处理结果汇总")
		fmt.Println("==============================================================")
		fmt.Printf("  本次共删除: %d 个文件, %d 个目录, %d 个链接\n", totalStats.Files, totalStats.Dirs, totalStats.Links)
		fmt.Printf("  释放逻辑大小: %s\n", ui.FormatBytes(totalStats.Bytes))
		fmt.Printf("  前台总用时: %s\n", ui.FormatDurationCN(time.Since(startAll)))
		if totalStats.ErrCount == 0 && len(bgTrashList) == 0 {
			fmt.Println("  状态: 所有目标均已彻底删除干净！")
		} else if len(bgTrashList) > 0 {
			fmt.Println("  状态: 原路径已立即释放可重新安装依赖，后台正在继续清理剩余真实文件。")
		} else {
			fmt.Printf("  状态: 大部分已删除，但有 %d 个文件被占用或权限不足未删掉。\n", totalStats.ErrCount)
			fmt.Println("  建议: 关闭正在使用这些文件的程序（如编辑器、终端、运行中的服务）后，")
			fmt.Println("        重新把文件夹拖到 fdel 图标上再删一次即可清理干净。")
		}
		fmt.Printf("  详细操作日志: %s\n", resolvedLogPath)
	} else if !*jsonOut && !q {
		fmt.Printf("日志已记录: %s\n", resolvedLogPath)
	}

	exitCode := 0
	if hadFatal {
		exitCode = 1
	}
	log.Event("结束", "主程序执行完毕 | 总耗时: %s | 共删文件 %d / 目录 %d / 链接 %d | 未删文件 %d | 退出码 %d",
		time.Since(startAll).Round(time.Millisecond).String(), totalStats.Files, totalStats.Dirs, totalStats.Links, totalStats.ErrCount, exitCode)

	if hadFatal {
		pauseIfExplorer(false)
		os.Exit(exitCode)
	}
	pauseIfExplorer(false)
}

func logResult(log *logger.Logger, idx, total int, absPath string, ok bool, st *walker.Stats, elapsed time.Duration) {
	items := st.Files + st.Links
	rate := float64(items) / maxFloat(elapsed.Seconds(), 1e-6)
	var al strings.Builder
	fmt.Fprintf(&al, "目标 [%d/%d] 处理结束: %s\n  结果: 删除文件 %d 个, 目录 %d 个, 链接 %d 个, 逻辑大小 %s\n  耗时: %.1f ms（%.0f 项/秒）, 完全删净=%v\n",
		idx+1, total, absPath, st.Files, st.Dirs, st.Links, ui.FormatBytes(st.Bytes), elapsed.Seconds()*1000, rate, ok)
	if st.ErrCount > 0 || st.DirNotEmpty > 0 {
		fmt.Fprintf(&al, "  未删净统计: 未删文件/链接 %d 个, 因内部残留保留的目录 %d 个\n", st.ErrCount, st.DirNotEmpty)
	}
	samples := st.ErrSamples()
	if len(samples) > 0 {
		n := len(samples)
		if n > 200 {
			n = 200
		}
		fmt.Fprintf(&al, "  未删除明细（显示前 %d 条样本）:", n)
		for _, s := range samples[:n] {
			al.WriteString("\n    - " + strings.TrimPrefix(s, `\\?\`))
		}
	}
	log.Event("结果", "%s", al.String())
}

func pauseIfExplorer(isInternal bool) {
	if !isInternal && safety.IsExplorerParent() {
		fmt.Print("\n按回车键关闭窗口...")
		_, _ = bufio.NewReader(os.Stdin).ReadBytes('\n')
	}
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func spawnBackgroundCleaner(trashPaths []string, logPath string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	bgWorkers := runtime.NumCPU() / 2
	if bgWorkers < 2 {
		bgWorkers = 2
	}
	args := []string{
		"--internal-trash",
		"--engine=posix",
		"-r=40",
		fmt.Sprintf("-j=%d", bgWorkers),
		"--log-file=" + logPath,
	}
	args = append(args, trashPaths...)

	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
		HideWindow:    true,
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func runBackgroundTrash(trashPaths []string, opt walker.Options, log *logger.Logger) int {
	opt.OnProgress = nil
	dirSet := map[string]bool{}
	for _, p := range trashPaths {
		abs, err := filepath.Abs(p)
		if err == nil {
			dirSet[filepath.Dir(abs)] = true
		}
	}
	targetSet := map[string]bool{}
	var targets []string
	for _, p := range trashPaths {
		ext, err := winapi.ToExtendedPath(p)
		if err == nil && !targetSet[ext] {
			targetSet[ext] = true
			targets = append(targets, ext)
		}
	}
	for dir := range dirSet {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !safety.IsOurTrashName(e.Name()) {
				continue
			}
			ext, err := winapi.ToExtendedPath(filepath.Join(dir, e.Name()))
			if err == nil && !targetSet[ext] {
				targetSet[ext] = true
				targets = append(targets, ext)
			}
		}
	}

	log.Event("后台清理", "后台子进程开始执行清理，待处理目录树数量=%d（含历史残留目录自动归并）", len(targets))

	total := &walker.Stats{}
	start := time.Now()
	for i, ext := range targets {
		t0 := time.Now()
		_, st := walker.DeleteSingleRoot(ext, opt)
		total.Add(st)
		el := time.Since(t0)
		cleanPath := strings.TrimPrefix(ext, `\\?\`)
		log.Event("后台结果", "后台清理第 %d/%d 棵目录树完成: %s | 文件 %d 目录 %d 链接 %d | 未删残留文件 %d | 耗时 %s",
			i+1, len(targets), cleanPath, st.Files, st.Dirs, st.Links, st.ErrCount, el.Round(time.Millisecond).String())
	}
	el := time.Since(start)
	rate := float64(total.Files+total.Links) / maxFloat(el.Seconds(), 1e-6)
	log.Event("后台汇总", "后台清理全部完成 | 累计删除: %d 文件, %d 目录, %d 链接 | 未删残留项: %d | 后台总耗时: %s（%.0f 文件/秒）",
		total.Files, total.Dirs, total.Links, total.ErrCount, el.Round(time.Millisecond).String(), rate)
	return 0
}
