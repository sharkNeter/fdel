//go:build windows

package ui

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"time"

	"fdel/internal/logger"
	"fdel/internal/safety"
	"fdel/internal/walker"
	"fdel/internal/winapi"
)

type previewItem struct {
	path  string
	kind  string
	files int64
	dirs  int64
	links int64
	size  uint64
	note  string
}

// sensitiveBlock 记录一条被敏感目录保护拦截的输入、简短原因与对应提示。
type sensitiveBlock struct {
	input  string
	reason string
	tip    string
}

// RunInteractiveConfirm 展示目标详情并等待用户二次确认。
// 返回 (最终确认的目标绝对路径列表, 模式字符串)：
//   - 模式为 "y"（立即并行删除）或 "d"（秒释放后删除）时，列表非空且已剔除敏感拦截项；
//   - 模式为 ""（取消）时，列表为 nil，调用方不得执行任何删除。
//     注意：取消路径已在本函数内完成一次“按回车退出”等待，调用方取消分支无需再次 pause。
func RunInteractiveConfirm(rawArgs []string, log *logger.Logger) ([]string, string) {
	SetConsoleTitle("fdel 快速删除工具 - 安全确认")

	fmt.Println("fdel — 安全删除确认")
	fmt.Println("--------------------------------------------------------------")

	// 共用一个 reader 处理确认输入与退出回车，避免多个 bufio.Reader 争抢缓冲丢行
	reader := bufio.NewReader(os.Stdin)

	// 先做纯内存安全预分类（不打印路径列表）：若没有任何可进入扫描的候选目标，直接精简显示拦截原因与提示
	var preSensBlocks []sensitiveBlock
	for _, raw := range rawArgs {
		if _, err := safety.CheckTargetSafety(raw); err != nil {
			reason, tip := safety.DescribeError(err)
			log.Event("安全拦截", "交互预检拦截敏感/异常输入 | 原始=%s | 原因=%s", raw, reason)
			preSensBlocks = append(preSensBlocks, sensitiveBlock{input: raw, reason: reason, tip: tip})
		}
	}
	if len(preSensBlocks) == len(rawArgs) && len(rawArgs) > 0 {
		printSensitiveBlocks(preSensBlocks)
		log.Event("安全拦截", "全部目标均被敏感保护拦截（%d 项），回车取消退出", len(preSensBlocks))
		return cancelAndWait(reader, log)
	}

	items, sensBlocks, _ := scanAndClassifyTargets(rawArgs, log)
	if len(items) == 0 {
		if len(sensBlocks) > 0 {
			printSensitiveBlocks(sensBlocks)
		} else {
			fmt.Println("没有可删除的有效目标（路径不存在或无法访问），未执行任何操作。")
		}
		return cancelAndWait(reader, log)
	}

	// 部分目标正常、部分被拦截：敏感项仅说明原因和提示并自动跳过，只对正常目标做确认
	if len(sensBlocks) > 0 {
		printSensitiveBlocks(sensBlocks)
		fmt.Println("以上受保护目录已自动跳过（不会删除），仅确认下方正常目标。")
		fmt.Println()
	}

	fmt.Printf("共 %d 个待处理目标：\n\n", len(items))
	printPreviewItems(items)

	var totalFiles, totalLinks int64
	var totalSize uint64
	for _, it := range items {
		totalFiles += it.files
		totalLinks += it.links
		totalSize += it.size
	}
	fmt.Println()
	fmt.Printf("合计: %d 个文件、%d 个链接，逻辑大小约 %s（永久删除不进回收站）\n", totalFiles, totalLinks, FormatBytes(int64(totalSize)))
	fmt.Println("  y = 立即删除   d = 秒释放后删除   n / 直接回车 = 取消（默认）")
	fmt.Print("请输入选择 (y / d / n) [默认 n]: ")
	line, _ := reader.ReadString('\n')
	if !isStdinConsole() {
		fmt.Println()
	}
	choice := strings.ToLower(strings.TrimSpace(line))

	confirmedPaths := make([]string, len(items))
	for i, it := range items {
		confirmedPaths[i] = it.path
	}

	switch choice {
	case "y", "yes":
		log.Event("确认", "用户选择【立即删除】| 原始输入=%q | 确认目标列表=%s", line, strings.Join(confirmedPaths, " | "))
		fmt.Println("开始并行删除...")
		return confirmedPaths, "y"
	case "d", "detach":
		log.Event("确认", "用户选择【秒释放后删除】| 原始输入=%q | 确认目标列表=%s", line, strings.Join(confirmedPaths, " | "))
		fmt.Println("开始对目录执行同目录改名腾出原路径...")
		return confirmedPaths, "d"
	default:
		log.Event("确认", "用户选择【取消删除】（输入=%q，回车/取消/EOF 均视为取消）", line)
		return cancelAndWait(reader, log)
	}
}

// cancelAndWait 统一完成取消提示与一次回车等待（stdin 管道 EOF 时立即返回不阻塞）。
// 审计日志照常写文件，但取消屏幕不再打印日志路径，保持最简界面。
func cancelAndWait(reader *bufio.Reader, log *logger.Logger) ([]string, string) {
	fmt.Print("已取消，未删除任何文件。按回车键退出...")
	_, _ = reader.ReadString('\n')
	fmt.Println()
	log.Event("结束", "用户在确认阶段取消退出，未删除任何文件")
	return nil, ""
}

func printSensitiveBlocks(blocks []sensitiveBlock) {
	fmt.Printf("安全拦截：以下 %d 项属于受保护目录（不会删除）：\n", len(blocks))
	for _, b := range blocks {
		fmt.Printf("  - %s\n", b.input)
		fmt.Printf("    原因：%s\n", b.reason)
		fmt.Printf("    提示：%s\n", b.tip)
	}
	fmt.Println()
}

func printPreviewItems(items []previewItem) {
	for i, it := range items {
		switch it.kind {
		case "文件夹":
			fmt.Printf("  [%d] [文件夹] %s\n", i+1, it.path)
			fmt.Printf("       包含: %d 个文件, %d 个子目录", it.files, it.dirs)
			if it.links > 0 {
				fmt.Printf(", %d 个链接", it.links)
			}
			fmt.Printf("  |  大小约: %s（%s）\n", FormatBytes(int64(it.size)), it.note)
		case "链接/Junction":
			fmt.Printf("  [%d] [链接] %s —— %s\n", i+1, it.path, it.note)
		default:
			fmt.Printf("  [%d] [文件] %s（大小: %s）\n", i+1, it.path, FormatBytes(int64(it.size)))
		}
	}
}

// scanAndClassifyTargets 先完整列出原始目标全名，再做安全分类与只读统计扫描（敏感项不做扫描直接拦截）。
func scanAndClassifyTargets(rawArgs []string, log *logger.Logger) (items []previewItem, sensBlocks []sensitiveBlock, ordinarySkips []string) {
	fmt.Printf("本次收到的目标（共 %d 项）：\n", len(rawArgs))
	for i, raw := range rawArgs {
		abs := raw
		if a, err := safety.CheckTargetSafety(raw); err == nil {
			abs = a
		}
		fmt.Printf("  [%d] %s\n", i+1, abs)
	}
	fmt.Println()
	log.Event("交互", "交互确认扫描开始，收到 %d 个原始目标：%s", len(rawArgs), strings.Join(rawArgs, " | "))

	showProg := isStdoutConsole()

	for scanIdx, raw := range rawArgs {
		abs, err := safety.CheckTargetSafety(raw)
		if err != nil {
			reason, tip := safety.DescribeError(err)
			log.Event("安全拦截", "交互拦截敏感/异常输入 | 原始=%s | 原因=%s", raw, reason)
			sensBlocks = append(sensBlocks, sensitiveBlock{input: raw, reason: reason, tip: tip})
			continue
		}
		ext, err := winapi.ToExtendedPath(abs)
		if err != nil {
			ordinarySkips = append(ordinarySkips, abs)
			fmt.Printf("  [跳过] %s -> 路径解析失败\n", raw)
			continue
		}
		attr, err := winapi.GetFileAttributes(ext)
		if err != nil {
			ordinarySkips = append(ordinarySkips, abs)
			if winapi.IsNotFoundErr(err) {
				fmt.Printf("  [跳过] %s（该路径不存在）\n", abs)
			} else {
				fmt.Printf("  [跳过] %s（无法访问: %v）\n", abs, err)
			}
			continue
		}

		it := previewItem{path: abs}
		switch {
		case attr&winapi.FileAttributeReparsePoint != 0:
			it.kind = "链接/Junction"
			it.links = 1
			it.note = "只删除链接本身，不删除指向的真实文件夹"
			log.Event("统计", "交互扫描链接: %s（仅删除链接本身）", abs)
		case attr&winapi.FileAttributeDirectory == 0:
			it.kind = "文件"
			it.files = 1
			if st, serr := os.Stat(abs); serr == nil {
				it.size = uint64(st.Size())
			}
			log.Event("统计", "交互扫描单个文件: %s | 大小=%s", abs, FormatBytes(int64(it.size)))
		default:
			it.kind = "文件夹"
			fmt.Printf("  正在只读统计 [%d/%d]：%s\n", scanIdx+1, len(rawArgs), abs)
			t0 := time.Now()
			onUpdate, stopProg := NewProgressDisplay("正在统计", showProg)
			_, st := walker.DeleteSingleRoot(ext, walker.Options{
				Workers:    walker.DefaultWorkers(),
				Engine:     "ntrel",
				DryRun:     true,
				Retries:    0,
				OnProgress: onUpdate,
			})
			stopProg()
			it.files = st.Files
			it.dirs = st.Dirs
			it.links = st.Links
			it.size = uint64(st.Bytes)
			scanDur := FormatDurationCN(time.Since(t0))
			it.note = fmt.Sprintf("统计用时 %s", scanDur)
			log.Event("统计", "交互扫描文件夹完成 [%d/%d]: %s | 文件=%d 子目录=%d 链接=%d 大小=%s 扫描耗时=%s",
				scanIdx+1, len(rawArgs), abs, it.files, it.dirs, it.links, FormatBytes(int64(it.size)), scanDur)
		}
		items = append(items, it)
	}
	return items, sensBlocks, ordinarySkips
}
