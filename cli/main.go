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
	fmt.Printf("fdel v%s — Windows 快速删除工具\n\n", version)

	fmt.Print(`用法:
  fdel [选项] 目录1 [目录2 ...]   并行删除一个或多个目录/文件
  fdel -- 目录1 [目录2 ...]       用 -- 分隔选项与路径（删除以 - 开头的目录名时使用）

  也可以把文件夹或文件直接拖到 fdel.exe 图标上：
  会先列出完整路径与大小详情，经二次确认后才开始删除，并实时显示进度。

`)

	// 分组选项：label 固定按 20 字符宽度对齐（均为纯 ASCII），说明统一从第 24 列开始，续行对齐到同一列
	opt := func(label, desc string) {
		fmt.Printf("  %-20s  %s\n", label, desc)
	}
	cont := func(desc string) {
		fmt.Printf("  %-20s  %s\n", "", desc)
	}

	opt("-d, --detach", "秒释放模式：普通目录同目录改名为 .fdel-trash-<原名>-<pid>-<序号>，")
	cont("瞬间腾出原路径（可马上重装依赖），真实文件由后台隐藏进程删除。")
	cont("改名失败说明秒释放未生效：直接报错返回退出码 1，不回退原地删除。")
	cont("单文件或符号链接/Junction 不改名，直接删除文件/链接本身。")
	opt("-n, --dry-run", "只统计不删除：查看文件数、目录数、链接数、逻辑大小和纯枚举速度。")
	opt("-j, --workers N", fmt.Sprintf("并发线程数（默认 %d：逻辑核数的一半，限制在 3~8 之间）。", walker.DefaultWorkers()))
	opt("--engine MODE", "删除引擎：")
	cont("ntrel（默认）  相对句柄删除（类 unlinkat 模型，最快）")
	cont("win32         传统 DeleteFileW 全路径删除（兼容对比用）")
	cont("posix         句柄删除并忽略只读属性（适合只读文件）")

	opt("-i, --interactive", "交互确认模式：删除前显示详情并二次确认（拖拽图标自动开启）。")
	opt("-r, --retries N", "遇到文件占用时的前台重试次数（默认 2，毫秒级退避不卡死）。")
	opt("--clean-trash", "清理同级遗留的 .fdel-trash-<原名>-<pid>-<序号> 临时目录。")
	opt("-q, --quiet", "静默模式：屏幕只输出错误（注意：审计日志仍然写文件）。")
	opt("--json", "输出 JSON 结果到屏幕（含 errors/elapsed_ms，日志仍写文件）。")
	opt("-l, --log-file PATH", "指定审计日志文件路径（长参数 --log-file 与短参数 -l 等效）。")
	opt("--log", "兼容保留参数：日志现在始终记录，加不加效果相同。")
	opt("--version", "显示版本号。")

	fmt.Print(`

安全与退出码:
  - 敏感目录根本身一律拒绝并说明原因与提示（不可绕过；普通子目录如 .git/Temp 不受影响）：
    磁盘根、Windows/System32/SysWOW64、Program Files、ProgramData、用户根及 C:\Users、
    桌面/文档/下载/图片等个人目录根本身、AppData 三根、OneDrive 根、
    当前工作目录本身及上级、程序自身所在目录；已防 8.3 短名/\\?\ 前缀/尾点空格绕过。
  - 符号链接 / Junction 只删除链接本身，绝不删除链接指向的真实目录。
  - 永久删除不进回收站；个别文件被占用未删净时默认仍返回退出码 0，
    脚本如需严格判断请使用 --json 检查输出中的 errors 字段。
  - 以下失败情况返回退出码 1：敏感目录被安全拦截、-d 模式目录改名失败、路径解析失败等。
  - 安全警示：切勿传入不可信路径或拼接外部参数；不要在不可信进程可并发改写
    目录结构的场景下运行（TOCTOU 固有风险，详见 README 安全声明）。

`)

	fmt.Println("示例:")
	ex := func(cmd, desc string) {
		fmt.Printf("  %-40s  %s\n", cmd, desc)
	}
	ex("fdel node_modules .venv venv", "并行删除多个目录")
	ex("fdel -d node_modules && npm install", "目录改名腾出原路径后立即安装依赖")
	ex("fdel --dry-run node_modules", "只统计大小和文件数，不删除")
	ex("fdel -i node_modules", "先列出详情并二次确认后再删")
	ex(`fdel -l "D:\logs\fdel.log" node_modules`, "指定本次日志写入的自定义路径")
	ex("fdel --engine win32 node_modules", "使用传统 DeleteFileW 引擎删除")
	ex("fdel --json node_modules", "输出 JSON 结果，方便脚本调用")
}

func main() {
	restoreConsole := ui.EnableUTF8Console()
	defer restoreConsole()

	var (
		detach      = flag.Bool("d", false, "秒释放模式：普通目录同目录改名腾出原路径，后台删除真实文件（改名失败报错退出码1，不回退原地删除）")
		detachLong  = flag.Bool("detach", false, "秒释放模式（同 -d）")
		dryRun      = flag.Bool("n", false, "只统计不删除")
		dryRunLong  = flag.Bool("dry-run", false, "只统计不删除（同 -n）")
		workers     = flag.Int("j", walker.DefaultWorkers(), "并发线程数")
		workersLong = flag.Int("workers", 0, "并发线程数（同 -j）")
		engine      = flag.String("engine", "ntrel", "删除引擎 ntrel(默认,相对句柄)|win32|posix")
		retries     = flag.Int("r", 2, "瞬时占用重试次数")
		retriesLong = flag.Int("retries", -1, "瞬时占用重试次数（同 -r）")
		cleanTrash  = flag.Bool("clean-trash", false, "清理同级遗留 .fdel-trash-* 目录")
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
		confirmedTargets, choice := ui.RunInteractiveConfirm(args, log)
		if choice == "" || len(confirmedTargets) == 0 {
			log.Event("结束", "主程序退出（用户取消删除），未删除任何目标")
			// RunInteractiveConfirm 取消时已打印日志路径并完成一次回车退出等待，这里不再重复输出或 pause
			return
		}
		useDetach = (choice == "d")
		// 使用确认界面最终核定的目标列表执行（包含用户改名重试输入的新路径，且已剔除敏感拦截项）
		args = confirmedTargets
	} else {
		log.Event("模式", "非交互模式直接执行（未弹确认界面）")
	}

	startAll := time.Now()
	totalStats := &walker.Stats{}
	hadFatal := false
	failedTargets := int64(0) // 因安全拦截、路径解析失败、-d 改名失败而未执行的目标数（计入 JSON errors）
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
		Error     string  `json:"error,omitempty"`
	}
	var results []targetResult
	showLiveProgress := interactiveMode && !q

	for i, rawTarget := range args {
		absPath, err := safety.CheckTargetSafety(rawTarget)
		if err != nil {
			reason, tip := safety.DescribeError(err)
			log.Event("安全拦截", "安全策略拒绝处理第 %d 个目标 | 原始输入: %s | 原因: %s", i+1, rawTarget, reason)
			fmt.Fprintf(os.Stderr, "[安全拦截] 目标 %s\n  原因：%s\n  提示：%s\n", rawTarget, reason, tip)
			hadFatal = true
			failedTargets++
			continue
		}
		extPath, err := winapi.ToExtendedPath(absPath)
		if err != nil {
			log.Event("错误", "路径解析失败: 原始输入=%s 原因=%v", rawTarget, err)
			fmt.Fprintf(os.Stderr, "[错误] %s: %v\n", rawTarget, err)
			hadFatal = true
			failedTargets++
			continue
		}

		if *cleanTrash {
			cleaned, st := walker.CollectStaleTrash(absPath, baseOpt)
			for _, cp := range cleaned {
				log.Event("清理", "顺手清理同级历史秒释放临时改名目录: %s", cp)
			}
			totalStats.Add(st)
		}

		// -d 秒释放：仅对普通目录执行同目录原子改名。改名失败即代表秒释放无法生效，
		// 直接报错并标记退出码 1，绝不回退为原地并行删除（避免违背“先释放路径”的语义）。
		if useDetach && !baseOpt.DryRun {
			if attr, gerr := winapi.GetFileAttributes(extPath); gerr == nil && attr&winapi.FileAttributeReparsePoint == 0 && attr&winapi.FileAttributeDirectory != 0 {
				t0 := time.Now()
				trashPath := walker.NextTrashPath(absPath, os.Getpid(), i)
				trashExt, terr := winapi.ToExtendedPath(trashPath)
				var merr error
				if terr != nil {
					merr = terr
				} else {
					merr = winapi.MoveRename(extPath, trashExt)
				}
				renDur := time.Since(t0)
				if merr != nil {
					log.Event("秒释放失败", "目标 [%d/%d] 目录改名失败（秒释放未生效，未执行改名也未删除任何文件，不回退原地删除） | 原路径: %s | 目标临时路径: %s | 失败原因: %v",
						i+1, len(args), absPath, trashPath, merr)
					fmt.Fprintf(os.Stderr, "[秒释放失败] 目录改名未成功，秒释放无法生效（未对原目录做任何删除或修改）：%s\n  失败原因：%v\n  处理建议：请关闭正在占用该目录的程序（如终端、IDE、命令行、资源管理器窗口）后重试；若不需要秒释放，可去掉 -d 使用原地并行删除。\n", absPath, merr)
					results = append(results, targetResult{
						Target:    absPath,
						Errors:    1,
						ElapsedMs: float64(renDur.Nanoseconds()) / 1e6,
						Error:     merr.Error(),
					})
					hadFatal = true
					failedTargets++
					continue
				}
				bgTrashList = append(bgTrashList, trashPath)
				log.Event("秒释放", "目标 [%d/%d] 同目录原子改名成功 | 原路径: %s -> 改名后临时目录: %s | 改名耗时: %s | 原路径已立即可重建，等待后台子进程删除真实文件",
					i+1, len(args), absPath, trashPath, renDur.String())
				results = append(results, targetResult{
					Target: absPath, Detached: true,
					ElapsedMs: float64(renDur.Nanoseconds()) / 1e6,
				})
				if !q && !*jsonOut {
					fmt.Printf("[秒释放] 完成：%s\n         -> %s（耗时 %s），后台正在删除真实文件...\n", absPath, trashPath, renDur.Round(time.Microsecond))
				}
				continue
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
			log.Event("错误", "启动后台清理子进程失败 (%v)，改为当前进程直接删除 %d 个已改名临时目录", err, len(bgTrashList))
			fmt.Fprintf(os.Stderr, "[警告] 启动后台清理子进程失败（%v）。原路径已通过改名腾出，将在当前进程直接删除这些临时目录\n", err)
			for _, tp := range bgTrashList {
				if ext, err := winapi.ToExtendedPath(tp); err == nil {
					_, st := walker.DeleteSingleRoot(ext, baseOpt)
					totalStats.Add(st)
					log.Event("结果", "主进程兜底清理 %s: 文件 %d 目录 %d 未删 %d", tp, st.Files, st.Dirs, st.ErrCount)
				}
			}
		} else {
			log.Event("后台清理", "已启动无窗口后台清理子进程删除 %d 个已改名临时目录（写入同一日志文件，标记 [后台清理]）", len(bgTrashList))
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
			"errors":     totalStats.ErrCount + totalStats.DirNotEmpty + failedTargets,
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
		if hadFatal {
			fmt.Println("  状态: 部分目标未处理（如安全拦截或 -d 改名失败），失败目标未执行删除，具体原因见上方报错与日志。")
		} else if len(bgTrashList) > 0 {
			fmt.Println("  状态: 原路径已改名腾出、可立即重新安装依赖，后台正在继续删除真实文件。")
		} else if totalStats.ErrCount == 0 {
			fmt.Println("  状态: 所有目标均已彻底删除干净！")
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
	// 安全关键：内部令牌仅通过环境变量传递，绝不出现在命令行参数里，防止外部参数注入伪造后台模式
	token := safety.GenerateInternalToken()
	cmd.Env = append(os.Environ(), "FDEL_BG_TOKEN="+token)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
		HideWindow:    true,
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// runBackgroundTrash 后台清理子进程入口。
// 双重防线（对应不可信参数注入威胁模型）：
//  1) 必须携带父进程通过环境变量传入的有效令牌（外部仅能注入命令行参数时无法提供该环境令牌）；
//  2) 每个待清理目录都必须通过安全黑名单检查且目录名严格为 .fdel-trash-<原目录名>-<数字>-<数字>，
//     任何外部伪造的普通目录路径都直接整体拒绝执行（不删除任何文件），并返回非零退出码。
func runBackgroundTrash(trashPaths []string, opt walker.Options, log *logger.Logger) int {
	opt.OnProgress = nil
	if !safety.IsInternalTokenEnvValid(os.Getenv("FDEL_BG_TOKEN")) {
		log.Event("拒绝", "检测到 --internal-trash 缺少有效内部环境令牌，疑似外部参数注入，已整体拒绝执行")
		fmt.Fprintln(os.Stderr, "[拒绝] 后台清理内部模式需要有效的内部令牌，已拒绝执行。")
		return 2
	}

	var checkedTargets []string
	targetSet := map[string]bool{}
	dirSet := map[string]bool{}
	for _, p := range trashPaths {
		abs, err := safety.CheckTrashTarget(p)
		if err != nil {
			log.Event("拒绝", "后台清理目标未通过安全校验，已整体拒绝执行 | 输入=%s | 原因=%v", p, err)
			fmt.Fprintf(os.Stderr, "[拒绝] 后台清理拒绝非临时垃圾目录目标: %s（%v）\n", p, err)
			return 3
		}
		dirSet[filepath.Dir(abs)] = true
		ext, err := winapi.ToExtendedPath(abs)
		if err == nil && !targetSet[ext] {
			targetSet[ext] = true
			checkedTargets = append(checkedTargets, ext)
		}
	}

	var targets []string = checkedTargets
	for dir := range dirSet {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !safety.IsOurTrashName(e.Name()) {
				continue
			}
			// 顺带归并的历史残留目录同样过一遍严格校验
			if _, serr := safety.CheckTrashTarget(filepath.Join(dir, e.Name())); serr != nil {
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
	if total.ErrCount > 0 || total.DirNotEmpty > 0 {
		log.Event("后台残留", "后台清理结束仍有未删净项（未删文件/链接 %d，非空目录 %d），残留保留在原 .fdel-trash 目录下，将在下次 -d 或 --clean-trash 时归并清理", total.ErrCount, total.DirNotEmpty)
		return 4
	}
	return 0
}
