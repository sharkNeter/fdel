//go:build windows

// Package safety 提供删除目标的安全边界保护、父进程识别与内部垃圾目录名严格校验。
package safety

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

// SensitiveRetryAdvice 是各界面统一使用的敏感目录拦截说明与手动改名重试指引。
const SensitiveRetryAdvice = `安全保护说明与重试建议：
  1) 上述敏感目录已被硬性保护，本工具不会删除它们本身（无任何参数可绕过此保护）。
  2) 若确需删除普通目录：请先退出占用它的程序，在资源管理器中手动【修改目录名】为普通名称后，
     再对新目录名重试（交互界面中可直接输入改名后的新路径重试）。
  3) 系统目录或磁盘根目录请勿改名，请只传入其中需要清理的普通子目录。`

// CheckTargetSafety 精确拦截敏感目录，防止手滑破坏系统或清空个人配置。
// 重要：本函数不接受任何绕过开关（没有 allow-dot 参数），敏感目录保护对 CLI 参数注入不可绕过。
// 只拦截精确根路径，不会拦截里面的普通子目录（例如允许 C:\Users\me\proj\node_modules）。
func CheckTargetSafety(input string) (string, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return "", fmt.Errorf("空路径")
	}
	cleanIn := filepath.Clean(trimmed)
	if cleanIn == "." {
		return "", fmt.Errorf("敏感目录保护：目标是当前目录 \".\"（当前工作目录不可直接删除）")
	}

	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", err
	}
	cleanAbs := filepath.Clean(abs)

	if wd, err := os.Getwd(); err == nil {
		if strings.EqualFold(cleanAbs, filepath.Clean(wd)) {
			return "", fmt.Errorf("敏感目录保护：目标是当前工作目录本身（终端或程序正在该目录下运行）")
		}
	}

	// 1) 盘符根目录（C:\）或 UNC 共享根（\\server\share）
	vol := filepath.VolumeName(cleanAbs)
	if strings.TrimRight(cleanAbs, `\`) == strings.TrimRight(vol, `\`) {
		return "", fmt.Errorf("敏感目录保护：目标是磁盘根目录 %s（删除根目录会破坏整个分区）", cleanAbs)
	}

	// 2) 系统核心目录精确保护（含 System32，但允许其内部的普通临时子目录）
	sysRoot := os.Getenv("SystemRoot")
	if sysRoot == "" {
		sysRoot = `C:\Windows`
	}
	systemDirs := []string{sysRoot, filepath.Join(sysRoot, "System32")}
	for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)", "ProgramData"} {
		if v := os.Getenv(env); v != "" {
			systemDirs = append(systemDirs, v)
		}
	}
	for _, p := range systemDirs {
		if p != "" && strings.EqualFold(cleanAbs, filepath.Clean(p)) {
			return "", fmt.Errorf("敏感目录保护：目标是系统核心目录 %s（直接删除会导致系统故障）", cleanAbs)
		}
	}

	// 3) 用户个人配置根目录保护
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		protectedUser := []string{home, filepath.Dir(home)}
		for _, p := range protectedUser {
			if p != "" && strings.EqualFold(cleanAbs, filepath.Clean(p)) {
				return "", fmt.Errorf("敏感目录保护：目标是用户主目录根 %s（直接删除会清空个人配置与数据）", cleanAbs)
			}
		}
	}

	return cleanAbs, nil
}

// IsExplorerParent 判断父进程是否是 explorer.exe（拖拽/双击启动）。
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

// GenerateInternalToken 生成加密安全的随机令牌（64 位小写 hex 字符串），仅经环境变量传递。
func GenerateInternalToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%064x", uint64(os.Getpid())*1000003+uint64(len(b)))
	}
	return hex.EncodeToString(b)
}

// IsInternalTokenEnvValid 校验后台子进程环境变量令牌格式是否有效（64 位小写 hex）。
func IsInternalTokenEnvValid(val string) bool {
	if len(val) != 64 {
		return false
	}
	for i := 0; i < len(val); i++ {
		c := val[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// CheckTrashTarget 校验后台清理目标必须通过安全黑名单且目录名严格为 .fdel-trash-<pid>-<seq>。
func CheckTrashTarget(raw string) (string, error) {
	abs, err := CheckTargetSafety(raw)
	if err != nil {
		return "", err
	}
	if !IsOurTrashName(filepath.Base(abs)) {
		return "", fmt.Errorf("拒绝非本工具临时垃圾目录命名的目标: %s", filepath.Base(abs))
	}
	return abs, nil
}
