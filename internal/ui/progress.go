//go:build windows

package ui

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"fdel/internal/walker"
)

// NewProgressDisplay 创建单行不折行的进度显示器。
// 返回 (onUpdate 回调给 walker.Options.OnProgress 使用, stop 停止并清除进度行函数)。
// enabled 为 false 或 stdout 非控制台时两个函数均为空操作，不污染管道/JSON 输出。
func NewProgressDisplay(label string, enabled bool) (func(walker.ProgressSnapshot), func()) {
	if !enabled || !isStdoutConsole() {
		return func(walker.ProgressSnapshot) {}, func() {}
	}

	p := &progressDisplay{
		label:   label,
		startAt: time.Now(),
	}

	// 立即先画一次空进度，让用户马上看到反馈
	p.mu.Lock()
	p.draw(walker.ProgressSnapshot{}, true)
	p.mu.Unlock()

	onUpdate := func(snap walker.ProgressSnapshot) {
		p.mu.Lock()
		p.draw(snap, false)
		p.mu.Unlock()
	}
	stop := func() {
		p.mu.Lock()
		// 清屏空格数不得超过控制台可用列宽，防止超出窗口宽度折行后 \r 无法回到原行留下空行（刷屏隐患）
		maxW := consoleUsableWidth()
		clearCols := p.lastCols + 2
		if clearCols > maxW {
			clearCols = maxW
		}
		if clearCols < 1 {
			clearCols = 1
		}
		fmt.Printf("\r%s\r", strings.Repeat(" ", clearCols))
		p.lastCols = 0
		p.mu.Unlock()
	}
	return onUpdate, stop
}

type progressDisplay struct {
	label     string
	startAt   time.Time
	lastDraw  time.Time
	lastItems int64
	lastCols  int
	mu        sync.Mutex
}

func (p *progressDisplay) draw(snap walker.ProgressSnapshot, force bool) {
	items := snap.Files + snap.Dirs + snap.Links
	if !force && (time.Since(p.lastDraw) < 450*time.Millisecond || items == p.lastItems) {
		return
	}
	p.lastDraw = time.Now()
	p.lastItems = items

	curName := lastDirName(snap.CurrentDir)
	var line string
	if p.label == "正在统计" {
		sz := FormatBytes(snap.Bytes)
		if curName != "" {
			line = fmt.Sprintf("  %s... 已发现 %d 文件 / %d 目录（约 %s） | 当前目录: %s", p.label, snap.Files, snap.Dirs, sz, curName)
		} else {
			line = fmt.Sprintf("  %s... 已发现 %d 文件 / %d 目录（约 %s）", p.label, snap.Files, snap.Dirs, sz)
		}
	} else {
		rate := float64(snap.Files+snap.Links) / maxFloat(time.Since(p.startAt).Seconds(), 1e-6)
		if curName != "" {
			line = fmt.Sprintf("  %s... 已删 %d 文件 / %d 目录（%.0f 项/秒） | 当前目录: %s", p.label, snap.Files, snap.Dirs, rate, curName)
		} else {
			line = fmt.Sprintf("  %s... 已删 %d 文件 / %d 目录（%.0f 项/秒）", p.label, snap.Files, snap.Dirs, rate)
		}
	}

	line = fitDisplayCols(line, consoleUsableWidth())
	cols := stringDisplayCols(line)
	pad := p.lastCols - cols
	if pad < 0 {
		pad = 0
	}
	fmt.Printf("\r%s%s", line, strings.Repeat(" ", pad))
	p.lastCols = cols
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
