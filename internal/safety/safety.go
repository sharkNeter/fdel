//go:build windows

// Package safety 提供删除目标的安全边界保护、父进程识别与内部垃圾目录名严格校验。
package safety

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

// CheckTargetSafety 精确拦截磁盘根目录、Windows 目录、用户主目录根与当前工作目录，防止误删。
// 只拦截精确根路径，不会拦截里面的正常子目录（例如允许 C:\Users\me\proj\node_modules）。
func CheckTargetSafety(input string, allowDot bool) (string, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return "", fmt.Errorf("空路径")
	}
	if !allowDot {
		cleanIn := filepath.Clean(trimmed)
		if cleanIn == "." {
			return "", fmt.Errorf("拒绝删除当前目录 \".\"（如确需删除当前目录请加 --allow-dot 并退出该目录后再运行）")
		}
	}

	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", err
	}
	cleanAbs := filepath.Clean(abs)

	if !allowDot {
		if wd, err := os.Getwd(); err == nil {
			if strings.EqualFold(cleanAbs, filepath.Clean(wd)) {
				return "", fmt.Errorf("拒绝删除当前工作目录本身（请退出到上级目录后指定目录名删除）")
			}
		}
	}

	// 1) 盘符根目录（C:\）或 UNC 共享根（\\server\share）
	vol := filepath.VolumeName(cleanAbs)
	if strings.TrimRight(cleanAbs, `\`) == strings.TrimRight(vol, `\`) {
		return "", fmt.Errorf("拒绝删除磁盘根目录 %s", cleanAbs)
	}

	// 2) 系统与用户根目录精确保护
	protected := []string{}
	if v := os.Getenv("SystemRoot"); v != "" {
		protected = append(protected, v)
	} else {
		protected = append(protected, `C:\Windows`)
	}
	for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)", "ProgramData"} {
		if v := os.Getenv(env); v != "" {
			protected = append(protected, v)
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		protected = append(protected, home)
		protected = append(protected, filepath.Dir(home))
	}
	for _, p := range protected {
		if p != "" && strings.EqualFold(cleanAbs, filepath.Clean(p)) {
			return "", fmt.Errorf("出于安全保护，拒绝删除系统/用户核心目录：%s", cleanAbs)
		}
	}

	return cleanAbs, nil
}

// IsExplorerParent 判断父进程是否是 explorer.exe（拖拽/双击启动）。
// 用于自动开启交互确认与完成后暂停窗口；在 cmd/脚本/终端里运行返回 false 不阻塞。
func IsExplorerParent() bool {
	snapshot, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(snapshot)

	var pe syscall.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	if err := syscall.Process32First(snapshot, &pe); err != nil {
		return false
	}
	ppid := uint32(os.Getppid())
	for {
		if pe.ProcessID == ppid {
			name := syscall.UTF16ToString(pe.ExeFile[:])
			return strings.EqualFold(name, "explorer.exe")
		}
		if err := syscall.Process32Next(snapshot, &pe); err != nil {
			return false
		}
	}
}

// IsOurTrashName 严格校验 ".fdel-trash-<纯数字>-<纯数字>" 格式，防止误清理用户自己命名的目录。
func IsOurTrashName(name string) bool {
	const prefix = ".fdel-trash-"
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	rest := name[len(prefix):]
	parts := strings.Split(rest, "-")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return false
	}
	for _, p := range parts {
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				return false
			}
		}
	}
	return true
}
