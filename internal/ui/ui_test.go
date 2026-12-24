//go:build windows

package ui

import (
	"testing"
	"unicode/utf8"
)

func TestDisplayColWidthAndFit(t *testing.T) {
	s := "中文（abc）" // 中2 文2 （2 a1 b1 c1 ）2 = 11 列
	if got := stringDisplayCols(s); got != 11 {
		t.Fatalf("显示列宽计算错误: got %d want 11", got)
	}

	long := "  正在统计... 已发现 3339 文件 / 1785 目录（约 100.00 MB） | 当前目录: node_modules中文超长目录名测试abcdefg"
	maxW := 90
	fitted := fitDisplayCols(long, maxW)
	cols := stringDisplayCols(fitted)
	if cols > maxW {
		t.Fatalf("截断后显示宽度超过限制: got %d > max %d", cols, maxW)
	}
	if !utf8.ValidString(fitted) {
		t.Fatalf("截断破坏了 UTF-8 编码: %q", fitted)
	}

	if name := lastDirName(`E:\workspace\ts_web\node_modules`); name != "node_modules" {
		t.Fatalf("lastDirName 结果不符: got %q", name)
	}
}
