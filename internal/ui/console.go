//go:build windows

// Package ui 负责控制台编码、格式化输出、单行进度显示与拖拽交互确认界面。
package ui

import (
	"fmt"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	kernel32DLL                     = syscall.NewLazyDLL("kernel32.dll")
	procSetConsoleTitleW            = kernel32DLL.NewProc("SetConsoleTitleW")
	procGetConsoleScreenBufferInfo  = kernel32DLL.NewProc("GetConsoleScreenBufferInfo")
	procSetConsoleOutputCP          = kernel32DLL.NewProc("SetConsoleOutputCP")
	procGetConsoleOutputCP          = kernel32DLL.NewProc("GetConsoleOutputCP")
)

// EnableUTF8Console 临时把控制台输出编码切为 UTF-8(65001)，返回恢复函数（非控制台或已是 UTF-8 时返回空函数）。
func EnableUTF8Console() func() {
	r1, _, _ := procGetConsoleOutputCP.Call()
	if r1 == 0 || r1 == 65001 {
		return func() {}
	}
	old := r1
	procSetConsoleOutputCP.Call(65001)
	return func() { procSetConsoleOutputCP.Call(old) }
}

func SetConsoleTitle(title string) {
	p, err := syscall.UTF16PtrFromString(title)
	if err != nil {
		return
	}
	procSetConsoleTitleW.Call(uintptr(unsafe.Pointer(p)))
}

func isStdoutConsole() bool {
	h, err := syscall.GetStdHandle(syscall.STD_OUTPUT_HANDLE)
	if err != nil {
		return false
	}
	var mode uint32
	return syscall.GetConsoleMode(h, &mode) == nil
}

func isStdinConsole() bool {
	h, err := syscall.GetStdHandle(syscall.STD_INPUT_HANDLE)
	if err != nil {
		return false
	}
	var mode uint32
	return syscall.GetConsoleMode(h, &mode) == nil
}

type consoleCoord struct{ X, Y int16 }
type consoleSmallRect struct{ Left, Top, Right, Bottom int16 }
type consoleBufInfo struct {
	Size              consoleCoord
	CursorPosition    consoleCoord
	Attributes        uint16
	Window            consoleSmallRect
	MaximumWindowSize consoleCoord
}

func consoleUsableWidth() int {
	h, err := syscall.GetStdHandle(syscall.STD_OUTPUT_HANDLE)
	if err != nil {
		return 100
	}
	var info consoleBufInfo
	r, _, _ := procGetConsoleScreenBufferInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&info)))
	if r == 0 || info.Size.X <= 20 {
		return 100
	}
	w := int(info.Size.X) - 2
	if w > 140 {
		w = 140
	}
	return w
}

func runeDisplayCols(r rune) int {
	if r >= 0x2E80 || r >= 0x1F000 {
		return 2
	}
	return 1
}

func stringDisplayCols(s string) int {
	c := 0
	for _, r := range s {
		c += runeDisplayCols(r)
	}
	return c
}

func fitDisplayCols(s string, maxCols int) string {
	if stringDisplayCols(s) <= maxCols {
		return s
	}
	limit := maxCols - 3
	if limit < 1 {
		limit = 1
	}
	c := 0
	out := make([]rune, 0, maxCols)
	for _, r := range s {
		rc := runeDisplayCols(r)
		if c+rc > limit {
			break
		}
		out = append(out, r)
		c += rc
	}
	return string(out) + "..."
}

func lastDirName(p string) string {
	p = strings.TrimRight(p, `\`)
	if i := strings.LastIndexByte(p, '\\'); i >= 0 && i+1 < len(p) {
		return p[i+1:]
	}
	return p
}

func FormatBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for n/div >= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

func FormatDurationCN(d time.Duration) string {
	if d >= time.Minute {
		m := int(d.Minutes())
		s := d - time.Duration(m)*time.Minute
		return fmt.Sprintf("%d分%.1f秒", m, s.Seconds())
	}
	return fmt.Sprintf("%.2f秒", d.Seconds())
}
