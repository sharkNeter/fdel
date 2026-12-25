//go:build windows

// Package safety 提供删除目标的安全边界保护、父进程识别与内部垃圾目录名严格校验。
package safety

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

// SensitiveError 表示敏感目录拦截错误，携带简短原因（Reason）与针对该原因的提示（Tip）。
type SensitiveError struct {
	Reason string
	Tip    string
}

func (e *SensitiveError) Error() string { return e.Reason }

func sensErr(reason, tip string) error {
	return &SensitiveError{Reason: reason, Tip: tip}
}

// DescribeError 提取适合直接展示给用户的“简短原因 + 对应提示”，不重复冗长路径与前缀套话。
func DescribeError(err error) (reason, tip string) {
	var se *SensitiveError
	if errors.As(err, &se) {
		return se.Reason, se.Tip
	}
	return err.Error(), "请确认输入路径有效、可访问。"
}

// isSameOrAncestorDir 判断 targetAbs 是否等于 refDir 或为 refDir 的上级（祖先）目录。
// 两边统一补尾部反斜杠后做小写前缀匹配，天然规避 D:\proj 与 D:\proj2 的前缀误判以及盘根问题。
func isSameOrAncestorDir(targetAbs, refDir string) bool {
	t := strings.ToLower(strings.TrimRight(targetAbs, `\`) + `\`)
	r := strings.ToLower(strings.TrimRight(refDir, `\`) + `\`)
	return strings.HasPrefix(r, t)
}

type protectedDir struct {
	path   string
	reason string
	tip    string
}

var (
	staticRulesOnce sync.Once
	staticRules     []protectedDir
)

// stripKnownPrefixes 去掉 \\?\ 或 \\?\UNC\ 扩展长度前缀，防止用 \\?\C:\Windows 绕过普通路径字符串比对。
func stripKnownPrefixes(p string) string {
	upper := strings.ToUpper(p)
	if strings.HasPrefix(upper, `\\?\UNC\`) {
		return `\\` + p[len(`\\?\UNC\`):]
	}
	if strings.HasPrefix(upper, `\\?\`) {
		return p[len(`\\?\`):]
	}
	return p
}

// canonicalPath 规范化路径：统一反斜杠、逐组件去除 Windows 会忽略的尾部点与空格，并再次 Clean（消掉尾部为 ".. " 之类穿越段）。
func canonicalPath(p string) string {
	p = strings.ReplaceAll(p, "/", `\`)
	p = filepath.Clean(p)
	parts := strings.Split(p, `\`)
	for i, c := range parts {
		parts[i] = strings.TrimRight(c, ". ")
	}
	return filepath.Clean(strings.Join(parts, `\`))
}

// expandLongPath 调用 GetLongPathNameW 展开 8.3 短文件名（如 PROGRA~1 -> Program Files）。路径不存在或失败时返回原串。
func expandLongPath(p string) string {
	p16, err := syscall.UTF16PtrFromString(p)
	if err != nil {
		return p
	}
	buf := make([]uint16, 32768)
	r, _, _ := syscall.NewLazyDLL("kernel32.dll").NewProc("GetLongPathNameW").Call(
		uintptr(unsafe.Pointer(p16)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
	)
	if r > 0 && r < uintptr(len(buf)) {
		return canonicalPath(syscall.UTF16ToString(buf[:r]))
	}
	return p
}

// canonicalForCompare 对路径做统一规范化并展开 8.3 长名，保证比对路径与实际删除路径一致。
func canonicalForCompare(p string) string {
	return expandLongPath(canonicalPath(stripKnownPrefixes(strings.TrimSpace(p))))
}

// buildStaticRules 构造静态黑名单根目录表（系统目录、用户根、已知个人文件夹、AppData 根、OneDrive 根）。
func buildStaticRules() []protectedDir {
	var rules []protectedDir
	add := func(p, reason, tip string) {
		if strings.TrimSpace(p) == "" {
			return
		}
		rules = append(rules, protectedDir{path: canonicalForCompare(p), reason: reason, tip: tip})
	}

	// 系统核心目录
	sysRoot := os.Getenv("SystemRoot")
	if sysRoot == "" {
		sysRoot = `C:\Windows`
	}
	for _, p := range []string{sysRoot, filepath.Join(sysRoot, "System32"), filepath.Join(sysRoot, "SysWOW64")} {
		add(p, "Windows 系统核心目录", "直接删除会导致系统故障；如需清理临时文件，请只选其中的 Temp 等普通子目录。")
	}
	for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)", "ProgramData"} {
		if v := os.Getenv(env); v != "" {
			add(v, "系统程序/公共数据核心目录", "直接删除会破坏软件安装与系统公共数据，请只选择具体的某个子目录。")
		}
	}

	// 用户个人配置根目录
	home, _ := os.UserHomeDir()
	if home != "" {
		add(home, "用户个人配置根目录", "该目录存放个人配置与数据，请只选择其中的具体项目或子文件夹。")
		add(filepath.Dir(home), "用户个人配置根目录", "该目录存放个人配置与数据，请只选择其中的具体项目或子文件夹。")
	}

	// 已知个人文件夹根本身（Windows 资源管理器本身也不允许直接删除这些 Known Folder；兼容重定向/OneDrive 路径）
	type kfSpec struct {
		csidl  uint32 // 0 表示下载目录需用 SHGetKnownFolderPath
		name   string
		folder string // 默认 %USERPROFILE%\<folder>
		tip    string
	}
	kfs := []kfSpec{
		{csidl: 0x0010, name: "桌面目录本身", folder: "Desktop", tip: "桌面存放着你的快捷方式和文件，如需清理请只选择桌面上具体的某个文件或文件夹。"},
		{csidl: 0x0005, name: "文档（Documents）目录本身", folder: "Documents", tip: "文档根目录受系统保护，请只选择 Documents 下具体的某个文件夹。"},
		{csidl: 0, name: "下载（Downloads）目录本身", folder: "Downloads", tip: "下载目录根本身受保护，请只选择 Downloads 里具体的文件或子文件夹进行清理。"},
		{csidl: 0x0027, name: "图片（Pictures）目录本身", folder: "Pictures", tip: "图片根目录受系统保护，请只选择其中具体的相册或子文件夹。"},
		{csidl: 0x000D, name: "音乐（Music）目录本身", folder: "Music", tip: "音乐根目录受系统保护，请只选择其中具体的子文件夹。"},
		{csidl: 0x000E, name: "视频（Videos）目录本身", folder: "Videos", tip: "视频根目录受系统保护，请只选择其中具体的子文件夹。"},
		{csidl: 0x0006, name: "收藏夹（Favorites）目录本身", folder: "Favorites", tip: "收藏夹根目录受系统保护，请只选择其中具体的子文件夹。"},
	}
	for _, k := range kfs {
		if k.csidl != 0 {
			if p := shGetFolderPath(k.csidl); p != "" {
				add(p, k.name, k.tip)
			}
		} else if p := shGetDownloadsKnownFolder(); p != "" {
			add(p, k.name, k.tip)
		}
		if home != "" {
			add(filepath.Join(home, k.folder), k.name, k.tip)
		}
	}

	// AppData 三根（Roaming / Local / LocalLow）——只拦根本身，Temp 等子目录照常放行
	appDataReason := "应用配置根目录（AppData）"
	appDataTip := "删除 AppData 根目录会清空大量软件配置，请只选择其中的具体软件缓存子目录（如 Temp）。"
	for _, env := range []string{"APPDATA", "LOCALAPPDATA"} {
		if v := os.Getenv(env); v != "" {
			add(v, appDataReason, appDataTip)
		}
	}
	if home != "" {
		add(filepath.Join(home, "AppData", "LocalLow"), appDataReason, appDataTip)
	}

	// OneDrive 根目录（防止本地删根触发云端同步删除）
	oneDriveReason := "OneDrive 云同步根目录"
	oneDriveTip := "删除 OneDrive 根目录可能触发云端数据同步删除，请只选择其中具体的某个子文件夹。"
	for _, env := range []string{"OneDrive", "OneDriveCommercial"} {
		if v := os.Getenv(env); v != "" {
			add(v, oneDriveReason, oneDriveTip)
		}
	}
	return rules
}

func shGetFolderPath(csidl uint32) string {
	shell32 := syscall.NewLazyDLL("shell32.dll")
	proc := shell32.NewProc("SHGetFolderPathW")
	var buf [syscall.MAX_PATH]uint16
	r, _, _ := proc.Call(0, uintptr(csidl), 0, 0, uintptr(unsafe.Pointer(&buf[0])))
	if r == 0 { // S_OK
		if p := syscall.UTF16ToString(buf[:]); p != "" {
			return p
		}
	}
	return ""
}

type winGUID struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

// shGetDownloadsKnownFolder 通过 SHGetKnownFolderPath(FOLDERID_Downloads) 获取真实下载目录路径。
func shGetDownloadsKnownFolder() string {
	// {374DE290-123F-4565-9164-39C4925E467B}
	g := winGUID{Data1: 0x374DE290, Data2: 0x123F, Data3: 0x4565, Data4: [8]byte{0x91, 0x64, 0x39, 0xC4, 0x92, 0x5E, 0x46, 0x7B}}
	shell32 := syscall.NewLazyDLL("shell32.dll")
	ole32 := syscall.NewLazyDLL("ole32.dll")
	proc := shell32.NewProc("SHGetKnownFolderPath")
	var outPtr *uint16
	r, _, _ := proc.Call(
		uintptr(unsafe.Pointer(&g)),
		0, // KF_FLAG_DEFAULT
		0, // hToken = NULL（当前用户）
		uintptr(unsafe.Pointer(&outPtr)),
	)
	if r != 0 || outPtr == nil {
		return ""
	}
	defer ole32.NewProc("CoTaskMemFree").Call(uintptr(unsafe.Pointer(outPtr)))
	n := 0
	for *(*uint16)(unsafe.Pointer(uintptr(unsafe.Pointer(outPtr)) + uintptr(n)*2)) != 0 {
		n++
	}
	return syscall.UTF16ToString(unsafe.Slice(outPtr, n))
}

// desktopPaths 返回需要保护的桌面目录绝对路径列表（供测试与校验使用）。
func desktopPaths() []string {
	var dirs []string
	if p := shGetFolderPath(0x0010); p != "" {
		dirs = append(dirs, canonicalPath(p))
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dirs = append(dirs, canonicalPath(filepath.Join(home, "Desktop")))
	}
	return dirs
}

// CheckTargetSafety 精确拦截敏感目录与防路径变体绕过（8.3 短名、\\?\ 前缀、组件尾点/空格、裸盘符）。
// 重要：本函数不接受任何绕过开关，所有返回给调用方的路径都与实际参与黑名单比对的路径完全一致（检什么就删什么）。
// 只拦截精确根路径与上下文目录，不会拦截里面的普通子目录。
func CheckTargetSafety(input string) (string, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return "", sensErr("空路径", "请拖入或输入有效的文件、文件夹路径。")
	}
	// 剥离 \\?\ / \\?\UNC\ 前缀后再规范化，防止前缀绕过
	trimmed = stripKnownPrefixes(trimmed)

	// 裸盘符（如 "C:"）在 Windows 下是“该盘当前目录”而非根目录，极易误判，直接拒绝
	cleanBare := strings.TrimRight(strings.TrimSpace(trimmed), `\/`)
	if len(cleanBare) == 2 && cleanBare[1] == ':' {
		return "", sensErr("不完整的盘符相对路径（如 C:）", "C: 在系统中代表 C 盘当前目录而非根目录，请使用完整路径（如 D:\\work\\node_modules 或 C:\\...）。")
	}

	cleanIn := canonicalPath(trimmed)
	if cleanIn == "." || cleanIn == ".." {
		return "", sensErr("当前目录或上级目录（. / ..）", "当前工作目录及其上级目录受保护，请改选其中需要清理的具体子目录。")
	}

	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", err
	}
	// cleanOrig 用于返回与显示（去前缀与尾点空格、保留用户原路径书写形式）；cleanLong 用于黑名单精确比对（展开 8.3 短名）。
	// 两者在 NT 中指向同一物理目录，因此“检查的目标”与“实际删除的目标”严格一致。
	cleanOrig := canonicalPath(abs)
	cleanLong := expandLongPath(cleanOrig)

	// 1) 盘符根目录（C:\）或 UNC 共享根（\\server\share）
	for _, p := range []string{cleanOrig, cleanLong} {
		vol := filepath.VolumeName(p)
		if strings.TrimRight(p, `\`) == strings.TrimRight(vol, `\`) {
			return "", sensErr("磁盘分区根目录或共享根目录", "删除整个分区根目录会破坏所有数据，请只选择其中具体的子文件夹。")
		}
	}

	// 2) 静态黑名单根（系统核心目录、用户根、已知个人文件夹、AppData 根、OneDrive 根）——比对时统一用展开长名
	staticRulesOnce.Do(func() {
		staticRules = buildStaticRules()
	})
	candCompare := []string{cleanLong}
	if !strings.EqualFold(cleanOrig, cleanLong) {
		candCompare = append(candCompare, cleanOrig)
	}
	for _, cand := range candCompare {
		for _, r := range staticRules {
			if strings.EqualFold(cand, r.path) || strings.EqualFold(cand, canonicalPath(r.path)) {
				return "", sensErr(r.reason, r.tip)
			}
		}
	}

	// 3) 当前工作目录本身 + 它的所有上级（祖先）目录（两种形态都比对）
	if wd, err := os.Getwd(); err == nil && wd != "" {
		cleanWdLong := canonicalForCompare(wd)
		cleanWdOrig := canonicalPath(wd)
		for _, cand := range candCompare {
			for _, ref := range []string{cleanWdLong, cleanWdOrig} {
				if strings.EqualFold(cand, ref) {
					return "", sensErr("当前工作目录本身", "该目录正在被程序/终端作为工作目录使用，请改选其下的具体子目录。")
				}
				if isSameOrAncestorDir(cand, ref) {
					return "", sensErr("当前工作目录的上级目录", "上级目录包含当前正在使用的环境，请改选需要清理的具体子目录。")
				}
			}
		}
	}

	// 4) 程序自身（fdel.exe）所在目录本身
	if exePath, err := os.Executable(); err == nil && exePath != "" {
		for _, ref := range []string{canonicalForCompare(filepath.Dir(exePath)), canonicalPath(filepath.Dir(exePath))} {
			for _, cand := range candCompare {
				if strings.EqualFold(cand, ref) {
					return "", sensErr("程序自身所在目录", "删除它会连同 fdel.exe 本身一起删除；如需清理其中某个目录，请只拖入那个子目录。")
				}
			}
		}
	}

	return cleanOrig, nil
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

// IsOurTrashName 严格校验 ".fdel-trash-<原目录名>-<pid>-<序号>" 格式：
// 前缀固定为 .fdel-trash-，随后是非空原目录名标签（不含路径分隔符、不只是点或空格），
// 末尾严格为两段纯数字（从右往左取最后两个 '-'，因此原名本身含 '-' 也不会误判）。
// 不含原名段的旧式 ".fdel-trash-123-0" 或普通用户目录一律不匹配，防止误清理。
func IsOurTrashName(name string) bool {
	const prefix = ".fdel-trash-"
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	rest := name[len(prefix):]
	idx1 := strings.LastIndex(rest, "-")
	if idx1 <= 0 || idx1 == len(rest)-1 {
		return false
	}
	seqStr := rest[idx1+1:]
	rem := rest[:idx1]
	idx0 := strings.LastIndex(rem, "-")
	if idx0 <= 0 {
		return false
	}
	pidStr := rem[idx0+1:]
	label := rem[:idx0]

	if label == "." || label == ".." || strings.Trim(label, ". ") == "" || strings.ContainsAny(label, `\/`) {
		return false
	}
	for _, num := range []string{pidStr, seqStr} {
		if num == "" {
			return false
		}
		for i := 0; i < len(num); i++ {
			if num[i] < '0' || num[i] > '9' {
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

// CheckTrashTarget 校验后台清理目标必须通过安全黑名单且目录名严格为 .fdel-trash-<原目录名>-<pid>-<序号>。
func CheckTrashTarget(raw string) (string, error) {
	abs, err := CheckTargetSafety(raw)
	if err != nil {
		return "", err
	}
	if !IsOurTrashName(filepath.Base(abs)) {
		return "", fmt.Errorf("拒绝非本工具临时改名目录命名的目标: %s（应为 .fdel-trash-<原目录名>-<pid>-<序号>）", filepath.Base(abs))
	}
	return abs, nil
}
