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

	"fdel/internal/winapi"
)

var (
	kernel32                       = syscall.NewLazyDLL("kernel32.dll")
	procGetLongPathNameW           = kernel32.NewProc("GetLongPathNameW")
	procGetFinalPathNameByHandleW  = kernel32.NewProc("GetFinalPathNameByHandleW")
	procQueryFullProcessImageNameW = kernel32.NewProc("QueryFullProcessImageNameW")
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
	r, _, _ := procGetLongPathNameW.Call(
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

// hasDeviceNamespacePrefix 识别 Win32 设备命名空间路径（\\.\ 与 \\?\GLOBALROOT），
// 这类路径可绕过普通驱动器路径规范化，安全校验阶段显式拒绝。
func hasDeviceNamespacePrefix(p string) bool {
	norm := strings.ToUpper(strings.ReplaceAll(p, "/", `\`))
	return strings.HasPrefix(norm, `\\.\`) ||
		strings.HasPrefix(norm, `\\?\GLOBALROOT\`) ||
		norm == `\\?\GLOBALROOT`
}

const (
	safetyFileReadAttributes = 0x0080 // FILE_READ_ATTRIBUTES
	safetyFileShareAll       = 0x00000007
	safetyOpenExisting       = 3
	safetyFileFlagBackup     = 0x02000000 // FILE_FLAG_BACKUP_SEMANTICS
)

// finalPathByHandle 返回已打开句柄对应的真实最终路径（由内核解析全部祖先重解析点/驱动器映射）。
func finalPathByHandle(h syscall.Handle) string {
	buf := make([]uint16, 512)
	for {
		r, _, _ := procGetFinalPathNameByHandleW.Call(
			uintptr(h),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(buf)),
			0, // VOLUME_NAME_DOS + FILE_NAME_NORMALIZED
		)
		if r == 0 {
			return ""
		}
		if int(r) < len(buf) {
			p := syscall.UTF16ToString(buf[:int(r)])
			return canonicalPath(stripKnownPrefixes(p))
		}
		buf = make([]uint16, int(r)+1)
	}
}

// openResolvedHandle 以只读属性权限打开已存在的路径（目录自动带 BACKUP_SEMANTICS），
// 不传 OPEN_REPARSE_POINT，因此内核会解析祖先和最终项上的联接/符号链接。
func openResolvedHandle(p string) (syscall.Handle, error) {
	ext, err := winapi.ToExtendedPath(p)
	if err != nil {
		return syscall.InvalidHandle, err
	}
	p16, err := syscall.UTF16PtrFromString(ext)
	if err != nil {
		return syscall.InvalidHandle, err
	}
	return syscall.CreateFile(p16, safetyFileReadAttributes, safetyFileShareAll, nil, safetyOpenExisting, safetyFileFlagBackup, 0)
}

// resolveDirReal 解析目录的真实路径；目录尚不存在时向上取最近存在的祖先解析后再拼回剩余段。
func resolveDirReal(dir string) (string, bool) {
	var suffix []string
	cur := dir
	for {
		if h, err := openResolvedHandle(cur); err == nil {
			real := finalPathByHandle(h)
			syscall.CloseHandle(h)
			if real != "" {
				for i := len(suffix) - 1; i >= 0; i-- {
					real = filepath.Join(real, suffix[i])
				}
				return canonicalPath(real), true
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
}

// resolveRealPath 解析路径中所有祖先目录的真实落点，但【不跟随最后一项自身的重解析点】：
// 返回“真实父目录 + 原最后一段名称”。这样删除链接本身不会被误判为删除其保护目标，
// 而通过目录联接/subst 等别名到达受保护目录本身的情形仍会被准确识别。
func resolveRealPath(p string) string {
	p = canonicalPath(stripKnownPrefixes(p))
	if p == "" {
		return ""
	}
	dir, base := filepath.Dir(p), filepath.Base(p)
	if dir == p || base == "" || base == "." || base == `\` {
		return p
	}
	if real, ok := resolveDirReal(dir); ok {
		return canonicalPath(filepath.Join(real, base))
	}
	return p
}

// resolveExistingRealDir 解析一个存在的目录的真实完整路径（会跟随最终项重解析点）。
func resolveExistingRealDir(p string) string {
	p = canonicalPath(stripKnownPrefixes(p))
	if p == "" {
		return ""
	}
	if h, err := openResolvedHandle(p); err == nil {
		real := finalPathByHandle(h)
		syscall.CloseHandle(h)
		if real != "" {
			return canonicalPath(real)
		}
	}
	return resolveRealPath(p)
}

// IsParentSameExecutable 校验当前进程的父进程是否为同一个 fdel 可执行文件（防止外部直接调用内部后台模式）。
func IsParentSameExecutable() bool {
	self, err := os.Executable()
	if err != nil || self == "" {
		return false
	}
	ppid := os.Getppid()
	if ppid <= 0 {
		return false
	}
	const processQueryLimitedInformation = 0x1000
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(ppid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	buf := make([]uint16, 32768)
	n := uint32(len(buf))
	r, _, _ := procQueryFullProcessImageNameW.Call(
		uintptr(h),
		0,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&n)),
	)
	if r == 0 || n == 0 {
		return false
	}
	parent := syscall.UTF16ToString(buf[:n])
	norm := func(p string) string {
		c := canonicalForCompare(p)
		return strings.ToLower(resolveRealPath(canonicalPath(c)))
	}
	return norm(parent) == norm(self)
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
	if hasDeviceNamespacePrefix(trimmed) {
		return "", sensErr("设备命名空间路径", "不支持 \\\\.\\ 或 \\\\?\\GLOBALROOT 设备命名空间路径，请改用普通驱动器路径（如 D:\\work\\node_modules）。")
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
	// resolvedReal 解析目录联接/subst 等祖先别名后的真实落点（不跟随最后一项自身的链接），用于拦截别名绕过。
	// 三者共同覆盖同一目标的等价路径形态；实际删除仍严格使用 cleanOrig，保证“检什么删什么”。
	cleanOrig := canonicalPath(abs)
	cleanLong := expandLongPath(cleanOrig)
	resolvedReal := resolveRealPath(cleanOrig)
	resolvedLong := expandLongPath(resolvedReal)

	// 1) 盘符根目录（C:\）或 UNC 共享根（\\server\share）——含别名解析后的真实路径
	for _, p := range []string{cleanOrig, cleanLong, resolvedReal, resolvedLong} {
		if p == "" {
			continue
		}
		vol := filepath.VolumeName(p)
		if vol != "" && strings.TrimRight(p, `\`) == strings.TrimRight(vol, `\`) {
			return "", sensErr("磁盘分区根目录或共享根目录", "删除整个分区根目录会破坏所有数据，请只选择其中具体的子文件夹。")
		}
	}

	// 2) 静态黑名单根（系统核心目录、用户根、已知个人文件夹、AppData 根、OneDrive 根）——比对时统一用展开长名与真实别名路径
	staticRulesOnce.Do(func() {
		staticRules = buildStaticRules()
	})
	candCompare := make([]string, 0, 4)
	addCand := func(c string) {
		if c == "" {
			return
		}
		for _, e := range candCompare {
			if strings.EqualFold(e, c) {
				return
			}
		}
		candCompare = append(candCompare, c)
	}
	for _, c := range []string{cleanLong, cleanOrig, resolvedReal, resolvedLong} {
		addCand(c)
	}
	for _, cand := range candCompare {
		for _, r := range staticRules {
			if strings.EqualFold(cand, r.path) || strings.EqualFold(cand, canonicalPath(r.path)) {
				return "", sensErr(r.reason, r.tip)
			}
		}
	}

	// 3) 当前工作目录本身 + 它的所有上级（祖先）目录（含别名解析后的真实路径）
	if wd, err := os.Getwd(); err == nil && wd != "" {
		wdRefs := []string{canonicalForCompare(wd), canonicalPath(wd), resolveExistingRealDir(wd)}
		for _, cand := range candCompare {
			for _, ref := range wdRefs {
				if ref == "" {
					continue
				}
				if strings.EqualFold(cand, ref) {
					return "", sensErr("当前工作目录本身", "该目录正在被程序/终端作为工作目录使用，请改选其下的具体子目录。")
				}
				if isSameOrAncestorDir(cand, ref) {
					return "", sensErr("当前工作目录的上级目录", "上级目录包含当前正在使用的环境，请改选需要清理的具体子目录。")
				}
			}
		}
	}

	// 4) 程序自身（fdel.exe）所在目录本身（含别名解析后的真实路径）
	if exePath, err := os.Executable(); err == nil && exePath != "" {
		exeDir := filepath.Dir(exePath)
		exeRefs := []string{canonicalForCompare(exeDir), canonicalPath(exeDir), resolveExistingRealDir(exeDir)}
		for _, ref := range exeRefs {
			if ref == "" {
				continue
			}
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
