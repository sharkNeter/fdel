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

// RunInteractiveConfirm 展示目标详情并等待用户二次确认。
// 返回模式字符串："y"=立即并行删除，"d"=秒释放后删除，""=取消（默认回车/EOF 均取消）。
func RunInteractiveConfirm(rawArgs []string, log *logger.Logger) string {
	SetConsoleTitle("fdel 快速删除工具 - 请确认")

	fmt.Println("==============================================================")
	fmt.Println("  fdel — 快速删除工具（安全确认模式）")
	fmt.Println("==============================================================")
	fmt.Println()

	// 只读扫描前先完整列出拖入的原始全名
	fmt.Printf("本次收到的原始目标（共 %d 项）：\n", len(rawArgs))
	for i, raw := range rawArgs {
		abs := raw
		if a, err := safety.CheckTargetSafety(raw, false); err == nil {
			abs = a
		}
		fmt.Printf("  [%d] %s\n", i+1, abs)
	}
	log.Event("交互", "交互确认窗口打开，收到 %d 个原始目标：%s", len(rawArgs), strings.Join(rawArgs, " | "))
	fmt.Println()
	fmt.Println("开始只读扫描统计大小与文件数（不会删除任何内容）...")

	showProg := isStdoutConsole()
	var items []previewItem

	for scanIdx, raw := range rawArgs {
		abs, err := safety.CheckTargetSafety(raw, false)
		if err != nil {
			log.Event("跳过", "交互扫描安全跳过 | 原始=%s | 原因=%v", raw, err)
			fmt.Printf("  [安全跳过] %s -> %v\n", raw, err)
			continue
		}
		ext, err := winapi.ToExtendedPath(abs)
		if err != nil {
			log.Event("跳过", "交互扫描路径解析失败 | 原始=%s", raw)
			fmt.Printf("  [跳过] %s -> 路径解析失败\n", raw)
			continue
		}
		attr, err := winapi.GetFileAttributes(ext)
		if err != nil {
			if winapi.IsNotFoundErr(err) {
				log.Event("跳过", "交互扫描目标不存在已跳过: %s", abs)
				fmt.Printf("  [跳过] %s（该路径已不存在）\n", abs)
			} else {
				log.Event("跳过", "交互扫描目标无法访问: %s 原因=%v", abs, err)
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

	fmt.Println()
	if len(items) == 0 {
		log.Event("结束", "交互模式无可处理的有效目标，未删除任何文件")
		fmt.Println("没有可删除的有效目标，程序结束。")
		fmt.Printf("操作日志已记录: %s\n", log.Path())
		return ""
	}

	fmt.Printf("共 %d 个待处理目标：\n\n", len(items))
	var totalSize uint64
	var totalFiles, totalLinks int64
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
			totalFiles += it.files
		case "链接/Junction":
			fmt.Printf("  [%d] [链接] %s\n", i+1, it.path)
			fmt.Printf("       说明: %s\n", it.note)
			totalLinks += it.links
		default:
			fmt.Printf("  [%d] [文件] %s（大小: %s）\n", i+1, it.path, FormatBytes(int64(it.size)))
			totalFiles += it.files
		}
		totalSize += it.size
	}

	fmt.Println()
	fmt.Println("--------------------------------------------------------------")
	fmt.Printf("  合计: %d 个文件、链接 %d 个，逻辑总大小约 %s\n", totalFiles, totalLinks, FormatBytes(int64(totalSize)))
	fmt.Println("  警告：以上是直接从磁盘永久删除，不会放进回收站，删除后无法恢复！")
	fmt.Println("--------------------------------------------------------------")
	fmt.Println()
	fmt.Println("请选择下一步操作（输入对应字母后按回车）：")
	fmt.Println("  [y] 立即删除      —— 并行极速删除，实时显示删除进度")
	fmt.Println("  [d] 秒释放后删除  —— 先移走让原位置立刻可用，后台慢慢删文件（推荐在装依赖前用）")
	fmt.Println("  [n / 直接回车] 取消 —— 什么都不删除，安全退出（默认）")
	fmt.Println()

	reader := bufio.NewReader(os.Stdin)
	fmt.Print("请输入选择 (y / d / n) [默认 n]: ")
	line, readErr := reader.ReadString('\n')
	if !isStdinConsole() {
		fmt.Println()
	}
	choice := strings.ToLower(strings.TrimSpace(line))

	switch choice {
	case "y", "yes":
		log.Event("确认", "用户选择【立即删除】| 原始输入=%q（读取错误=%v）", line, readErr)
		fmt.Println("已开始删除，请稍候（下方实时显示进度）...")
		return "y"
	case "d", "detach":
		log.Event("确认", "用户选择【秒释放后删除】| 原始输入=%q（读取错误=%v）", line, readErr)
		fmt.Println("已选择秒释放模式，正在立即移出目标目录...")
		return "d"
	default:
		log.Event("确认", "用户选择【取消删除】（输入=%q，回车/取消/EOF 均视为取消）", line)
		fmt.Println("已取消操作，没有删除任何文件。")
		fmt.Printf("操作日志已写入: %s\n", log.Path())
		return ""
	}
}
