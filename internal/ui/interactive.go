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

// sensitiveBlock 记录一条被敏感目录保护拦截的输入及其原因。
type sensitiveBlock struct {
	input  string
	reason string
}

// RunInteractiveConfirm 展示目标详情并等待用户二次确认。
// 返回 (最终确认的目标绝对路径列表, 模式字符串)：
//   - 模式为 "y"（立即并行删除）或 "d"（秒释放后删除）时，列表非空且已剔除所有敏感目录/用户取消项；
//   - 模式为 ""（取消，默认回车/EOF 均取消）时，列表为 nil，调用方不得执行任何删除。
// 若返回的确认列表里包含用户在“敏感目录重试提示”中现场输入的新路径，主程序必须使用该列表而非原始入参执行。
func RunInteractiveConfirm(rawArgs []string, log *logger.Logger) ([]string, string) {
	SetConsoleTitle("fdel 快速删除工具 - 请确认")

	fmt.Println("==============================================================")
	fmt.Println("  fdel — 快速删除工具（安全确认模式）")
	fmt.Println("==============================================================")

	// 共用一个 reader 处理“敏感目录重试输入”与最终“确认删除输入”，避免多个 bufio.Reader 争抢缓冲导致丢行
	reader := bufio.NewReader(os.Stdin)
	pendingRaw := append([]string(nil), rawArgs...)

	const maxSensitiveRetries = 3
	for attempt := 0; attempt <= maxSensitiveRetries; attempt++ {
		items, sensBlocks, ordinarySkips := scanAndClassifyTargets(pendingRaw, log)
		if len(items) == 0 && len(sensBlocks) == 0 {
			_ = ordinarySkips
			log.Event("结束", "交互模式无可处理的有效目标（仅非敏感跳过项），未删除任何文件")
			fmt.Println()
			fmt.Println("没有可删除的有效目标，程序结束。")
			return nil, ""
		}

		// 打印敏感目录拦截提示（无论部分还是全部拦截都清晰说明原因与改名建议）
		if len(sensBlocks) > 0 {
			fmt.Println()
			printSensitiveBlocks(sensBlocks, log)
		}

		// 全部有效目标都被敏感保护拦截了：进入“手动改名后输入新路径重试”环节
		if len(items) == 0 {
			if attempt >= maxSensitiveRetries {
				log.Event("结束", "敏感目录改名重试次数已用完，仍未获得有效普通目标，安全退出")
				fmt.Println("\n已达到最大重试次数，未执行任何删除操作，安全退出。")
				return nil, ""
			}
			fmt.Println()
			fmt.Println("------------------------------------------------------------")
			fmt.Println("本次输入的目标均被敏感保护拦截，未删除任何内容。")
			fmt.Println("请先在资源管理器中【手动修改目录名】后，把【新路径】粘贴到下面重试；")
			fmt.Println("也可以直接输入另一个普通目录的完整路径。")
			fmt.Println("（直接按回车或输入 n 取消退出，绝不触碰上述敏感目录。）")
			fmt.Print("请输入新的目录路径（直接回车取消）: ")

			line, _ := reader.ReadString('\n')
			if !isStdinConsole() {
				fmt.Println()
			}
			trimmed := strings.TrimSpace(line)
			log.Event("重试", "用户在敏感目录拦截后尝试重试 | 输入新路径=%q", trimmed)

			if trimmed == "" || strings.EqualFold(trimmed, "n") || strings.EqualFold(trimmed, "no") {
				log.Event("确认", "用户在敏感目录重试提示中取消（输入=%q），未删除任何文件", line)
				fmt.Println("已取消操作，没有删除或修改任何文件。")
				return nil, ""
			}
			pendingRaw = []string{trimmed}
			continue
		}

		// 存在正常可删除目标：展示详情并二次确认（若同时有敏感拦截，明确提示它们已被剔除）
		if len(sensBlocks) > 0 {
			fmt.Println()
			fmt.Println("注：上述敏感目录已被自动剔除、不会执行删除；如想改删改名后的目录，请直接回车取消后手动改名再拖入。")
		}

		fmt.Printf("共 %d 个待处理目标：\n\n", len(items))
		printPreviewItems(items)

		fmt.Println()
		fmt.Println("--------------------------------------------------------------")
		var totalFiles, totalLinks int64
		var totalSize uint64
		for _, it := range items {
			totalFiles += it.files
			totalLinks += it.links
			totalSize += it.size
		}
		fmt.Printf("  合计: %d 个文件、链接 %d 个，逻辑总大小约 %s\n", totalFiles, totalLinks, FormatBytes(int64(totalSize)))
		fmt.Println("  警告：以上是直接从磁盘永久删除，不会放进回收站，删除后无法恢复！")
		fmt.Println("--------------------------------------------------------------")
		fmt.Println()
		fmt.Println("请选择下一步操作（输入对应字母后按回车）：")
		fmt.Println("  [y] 立即删除      —— 并行极速删除，实时显示删除进度")
		fmt.Println("  [d] 秒释放后删除  —— 先移走让原位置立刻可用，后台慢慢删文件（推荐在装依赖前用）")
		fmt.Println("  [n / 直接回车] 取消 —— 什么都不删除，安全退出（默认）")
		fmt.Println()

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
			fmt.Println("已开始删除，请稍候（下方实时显示进度）...")
			return confirmedPaths, "y"
		case "d", "detach":
			log.Event("确认", "用户选择【秒释放后删除】| 原始输入=%q | 确认目标列表=%s", line, strings.Join(confirmedPaths, " | "))
			fmt.Println("已选择秒释放模式，正在立即移出目标目录...")
			return confirmedPaths, "d"
		default:
			log.Event("确认", "用户选择【取消删除】（输入=%q，回车/取消/EOF 均视为取消）", line)
			fmt.Println("已取消操作，没有删除任何文件。")
			return nil, ""
		}
	}
	return nil, ""
}

func printSensitiveBlocks(blocks []sensitiveBlock, log *logger.Logger) {
	fmt.Println("⚠ 以下输入属于受保护的【敏感目录】，已被安全拦截（绝不会删除）：")
	for _, b := range blocks {
		fmt.Printf("  ✗ %s\n      原因：%s\n", b.input, b.reason)
	}
	fmt.Println("------------------------------------------------------------")
	fmt.Print(safety.SensitiveRetryAdvice)
	fmt.Println()
	log.Event("安全拦截", "交互模式拦截敏感目录 %d 个（硬保护不可绕过）", len(blocks))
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
			fmt.Printf("  |  大小约: %s\n", FormatBytes(int64(it.size)))
			fmt.Printf("       (%s)\n", it.note)
		case "链接/Junction":
			fmt.Printf("  [%d] [链接] %s\n", i+1, it.path)
			fmt.Printf("       说明: %s\n", it.note)
		default:
			fmt.Printf("  [%d] [文件] %s（大小: %s）\n", i+1, it.path, FormatBytes(int64(it.size)))
		}
	}
}

// scanAndClassifyTargets 先完整列出原始目标全名，再做安全分类与只读统计扫描。
func scanAndClassifyTargets(rawArgs []string, log *logger.Logger) (items []previewItem, sensBlocks []sensitiveBlock, ordinarySkips []string) {
	fmt.Println()
	fmt.Printf("本次收到的原始目标（共 %d 项）：\n", len(rawArgs))
	for i, raw := range rawArgs {
		abs := raw
		if a, err := safety.CheckTargetSafety(raw); err == nil {
			abs = a
		}
		fmt.Printf("  [%d] %s\n", i+1, abs)
	}
	log.Event("交互", "交互确认扫描开始，收到 %d 个原始目标：%s", len(rawArgs), strings.Join(rawArgs, " | "))
	fmt.Println()
	fmt.Println("开始只读扫描统计大小与文件数（不会删除任何内容）...")

	showProg := isStdoutConsole()

	for scanIdx, raw := range rawArgs {
		abs, err := safety.CheckTargetSafety(raw)
		if err != nil {
			log.Event("安全拦截", "交互扫描拦截敏感/异常输入 | 原始=%s | 原因=%v", raw, err)
			sensBlocks = append(sensBlocks, sensitiveBlock{input: raw, reason: err.Error()})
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
				fmt.Printf("  [跳过] %s（该路径已不存在）\n", abs)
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
			it.note = "只删除链接本身，不会删除它指向的真实文件夹"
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
			fmt.Printf("  -> 正在统计 [%d/%d]：%s\n", scanIdx+1, len(rawArgs), abs)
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
			it.note = fmt.Sprintf("扫描用时 %s", scanDur)
			log.Event("统计", "交互扫描文件夹完成 [%d/%d]: %s | 文件=%d 子目录=%d 链接=%d 大小=%s 扫描耗时=%s",
				scanIdx+1, len(rawArgs), abs, it.files, it.dirs, it.links, FormatBytes(int64(it.size)), scanDur)
		}
		items = append(items, it)
	}
	return items, sensBlocks, ordinarySkips
}
