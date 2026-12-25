//go:build windows

// Package winapi 封装 Windows Win32 / NTFS 底层系统调用、路径规范化与目录枚举。
// 纯标准库 syscall 实现，零外部依赖。
package winapi

import (
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

// 对外暴露的文件属性常量
const (
	FileAttributeReadonly     = 0x00000001
	FileAttributeDirectory    = 0x00000010
	FileAttributeReparsePoint = 0x00000400
)

// 包内常量
const (
	// FindExInfoBasic = 1：枚举目录时不查询 8.3 短文件名，减少额外的 NTFS 信息类查询。
	findExInfoBasic = 1
	// FIND_FIRST_EX_LARGE_FETCH：让内核一次返回更大的目录项批次，减少系统调用次数。
	findFirstExLargeFetch = 0x00000002

	deleteAccess             = 0x00010000 // DELETE (0x00010000)
	fileShareRead            = 0x00000001
	fileShareWrite           = 0x00000002
	fileShareDelete          = 0x00000004
	openExisting             = 3
	fileFlagBackupSemantics  = 0x02000000 // 打开目录必须带此标志
	fileFlagOpenReparsePoint = 0x00200000 // 关键安全标志：只打开链接本身，绝不跟随目标

	// FILE_INFO_BY_HANDLE_CLASS 中 FileDispositionInfoEx = 21（Windows 10 1607+）
	fileDispositionInfoEx = 21
	fileDispositionInfo   = 4 // 经典 FileDispositionInfo（兼容兜底用）

	// 刻意不使用 FILE_DISPOSITION_FLAG_POSIX_SEMANTICS (0x2)：实测在安全过滤驱动环境下会内核级长时间阻塞。
	fileDispositionFlagDelete         = 0x00000001
	fileDispositionFlagIgnoreReadonly = 0x00000010

	getFileExInfoStandard = 0

	errNotFound1    syscall.Errno = 2 // ERROR_FILE_NOT_FOUND
	errNotFound3    syscall.Errno = 3 // ERROR_PATH_NOT_FOUND
	ErrAccessDenied syscall.Errno = 5 // ERROR_ACCESS_DENIED
)

var (
	Kernel32                       = syscall.NewLazyDLL("kernel32.dll")
	procFindFirstFileExW           = Kernel32.NewProc("FindFirstFileExW")
	procSetFileInformationByHandle = Kernel32.NewProc("SetFileInformationByHandle")
	procMoveFileExW                = Kernel32.NewProc("MoveFileExW")
	procDeleteFileW                = Kernel32.NewProc("DeleteFileW")
	procRemoveDirectoryW           = Kernel32.NewProc("RemoveDirectoryW")
	procSetFileAttributesW         = Kernel32.NewProc("SetFileAttributesW")
	procCreateFileW                = Kernel32.NewProc("CreateFileW")
)

// ScratchBuf 是每个 worker goroutine 私有的 UTF-16 与目录枚举复用缓冲区（无需加锁）。
// 消除“每删 1 个文件就做一次堆分配”的 GC 压力。
type ScratchBuf struct {
	u       []uint16
	enumBuf []uint16 // NtQueryDirectoryFile 复用缓冲（64KB）
}

func NewScratch() *ScratchBuf {
	return &ScratchBuf{
		u:       make([]uint16, 512),
		enumBuf: make([]uint16, 32*1024), // 32768 * 2 = 64KB
	}
}

func (s *ScratchBuf) ptr(p string) uintptr {
	n := 0
	for i := 0; i < len(p); {
		if n+2 >= len(s.u) {
			newLen := len(s.u) * 2
			if newLen < n+64 {
				newLen = n + 64
			}
			nu := make([]uint16, newLen)
			copy(nu, s.u[:n])
			s.u = nu
		}
		r, size := utf8.DecodeRuneInString(p[i:])
		i += size
		if r <= 0xFFFF {
			s.u[n] = uint16(r)
			n++
		} else {
			r1, r2 := utf16.EncodeRune(r)
			s.u[n] = uint16(r1)
			s.u[n+1] = uint16(r2)
			n += 2
		}
	}
	s.u[n] = 0
	return uintptr(unsafe.Pointer(&s.u[0]))
}

// CallErr 从 proc.Call 返回的 e1 提取 errno。
// 注意 Go 在 Windows 的经典坑：proc.Call 成功时 e1 也是非 nil 的 Errno(0)，必须先判断返回值 r1。
func CallErr(e1 error) error {
	if errno, ok := e1.(syscall.Errno); ok {
		if errno == 0 {
			return syscall.EINVAL
		}
		return errno
	}
	if e1 != nil {
		return e1
	}
	return syscall.EINVAL
}

func IsNotFoundErr(err error) bool {
	return err == errNotFound1 || err == errNotFound3 || err == syscall.Errno(123) // ERROR_INVALID_NAME
}

// ToExtendedPath 转成 \\?\ 扩展长度路径，绕过 Win32 MAX_PATH=260 限制。
// 注意 \\?\ 关闭路径规范化，必须先统一反斜杠且去掉末尾多余反斜杠（防末尾带 \ 跟随 junction）。
func ToExtendedPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	abs = strings.ReplaceAll(abs, "/", "\\")
	var ext string
	if strings.HasPrefix(abs, `\\?\`) {
		ext = abs
	} else if strings.HasPrefix(abs, `\\`) {
		ext = `\\?\UNC\` + abs[2:]
	} else {
		ext = `\\?\` + abs
	}
	if len(ext) == 7 && ext[5] == ':' {
		return ext, nil // 保留盘符根 C:\ 末尾反斜杠
	}
	return strings.TrimRight(ext, `\`), nil
}

// GetFileAttributes 直接获取文件属性（不打开文件、不解析链接目标）。
func GetFileAttributes(pExt string) (uint32, error) {
	p, err := syscall.UTF16PtrFromString(pExt)
	if err != nil {
		return 0, err
	}
	var data syscall.Win32FileAttributeData
	if err := syscall.GetFileAttributesEx(p, getFileExInfoStandard, (*byte)(unsafe.Pointer(&data))); err != nil {
		return 0, err
	}
	return data.FileAttributes, nil
}

func findFirstFileEx(pattern string, data *syscall.Win32finddata) (syscall.Handle, error) {
	p, err := syscall.UTF16PtrFromString(pattern)
	if err != nil {
		return syscall.InvalidHandle, err
	}
	r1, _, e1 := procFindFirstFileExW.Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(findExInfoBasic),
		uintptr(unsafe.Pointer(data)),
		uintptr(0),
		0,
		findFirstExLargeFetch,
	)
	h := syscall.Handle(r1)
	if h == syscall.InvalidHandle {
		return h, CallErr(e1)
	}
	return h, nil
}

// ForEachEntry 流式枚举目录项，不额外分配大切片，直接利用枚举返回的 dwFileAttributes（免 lstat）。
func ForEachEntry(dirExt string, fn func(name string, attr uint32, size uint64) bool) error {
	var data syscall.Win32finddata
	h, err := findFirstFileEx(dirExt+`\*`, &data)
	if err != nil {
		return err
	}
	defer syscall.FindClose(h)
	for {
		name := syscall.UTF16ToString(data.FileName[:])
		if name != "." && name != ".." {
			size := uint64(data.FileSizeHigh)<<32 | uint64(data.FileSizeLow)
			if !fn(name, data.FileAttributes, size) {
				return nil
			}
		}
		err = syscall.FindNextFile(h, &data)
		if err != nil {
			if err == syscall.ERROR_NO_MORE_FILES {
				return nil
			}
			return err
		}
	}
}

func removeByHandleDisposition(pExt string, isDir bool, sb *ScratchBuf) error {
	pp := sb.ptr(pExt)
	flags := uint32(fileFlagOpenReparsePoint)
	if isDir {
		flags |= fileFlagBackupSemantics
	}
	rh, _, e1 := procCreateFileW.Call(
		pp,
		uintptr(deleteAccess),
		uintptr(fileShareRead|fileShareWrite|fileShareDelete),
		0,
		uintptr(openExisting),
		uintptr(flags),
		0,
	)
	h := syscall.Handle(rh)
	if h == syscall.InvalidHandle {
		return CallErr(e1)
	}
	defer syscall.CloseHandle(h)

	dispFlags := uint32(fileDispositionFlagDelete | fileDispositionFlagIgnoreReadonly)
	r1, _, e2 := procSetFileInformationByHandle.Call(
		uintptr(h),
		uintptr(fileDispositionInfoEx),
		uintptr(unsafe.Pointer(&dispFlags)),
		4,
	)
	if r1 != 0 {
		return nil
	}
	classic := byte(1)
	r1, _, _ = procSetFileInformationByHandle.Call(uintptr(h), uintptr(fileDispositionInfo), uintptr(unsafe.Pointer(&classic)), 1)
	if r1 != 0 {
		return nil
	}
	return CallErr(e2)
}

// RemoveLeaf 删除单个叶子项（普通文件、符号链接、Junction）。只读属性自动忽略/清除。
func RemoveLeaf(pExt string, attr uint32, engine string, sb *ScratchBuf) error {
	isDir := attr&FileAttributeDirectory != 0
	isLink := attr&FileAttributeReparsePoint != 0

	if engine == "posix" {
		err := removeByHandleDisposition(pExt, isDir, sb)
		if IsNotFoundErr(err) {
			return nil
		}
		return err
	}

	// win32 路径
	if isDir && isLink {
		r1, _, e1 := procRemoveDirectoryW.Call(sb.ptr(pExt))
		if r1 != 0 {
			return nil
		}
		err := CallErr(e1)
		if IsNotFoundErr(err) {
			return nil
		}
		return removeByHandleDisposition(pExt, true, sb)
	}

	r1, _, e1 := procDeleteFileW.Call(sb.ptr(pExt))
	if r1 != 0 {
		return nil
	}
	err := CallErr(e1)
	if IsNotFoundErr(err) {
		return nil
	}
	if err == ErrAccessDenied {
		// 调 SetFileAttributesW 前必须重读实时属性确认目标当前不是链接（防止窗口内被替换为链接后误改外部目标属性）
		curAttr := attr
		if realAttr, aerr := GetFileAttributes(pExt); aerr == nil {
			curAttr = realAttr
		}
		if curAttr&FileAttributeReparsePoint == 0 {
			// 仅对确认为普通非链接文件调 SetFileAttributes（它会跟随符号链接改目标属性）
			sa, _, _ := procSetFileAttributesW.Call(sb.ptr(pExt), uintptr(curAttr&^uint32(FileAttributeReadonly)))
			if sa != 0 {
				r1, _, _ := procDeleteFileW.Call(sb.ptr(pExt))
				if r1 != 0 {
					return nil
				}
			}
		}
		return removeByHandleDisposition(pExt, isDir, sb)
	}
	return err
}

// RemoveDir 删除已清空的目录。
func RemoveDir(pExt string, engine string, sb *ScratchBuf) error {
	r1, _, e1 := procRemoveDirectoryW.Call(sb.ptr(pExt))
	if r1 != 0 {
		return nil
	}
	err := CallErr(e1)
	if IsNotFoundErr(err) {
		return nil
	}
	if err == ErrAccessDenied {
		if herr := removeByHandleDisposition(pExt, true, sb); herr == nil || IsNotFoundErr(herr) {
			return nil
		} else {
			// 返回句柄兜底的真实错误，避免把 ERROR_DIR_NOT_EMPTY 等关键归因覆盖成原始 ACCESS_DENIED
			return herr
		}
	}
	return err
}

// MoveRename 同卷原子改名（MoveFileExW flags=0），只改 MFT 与目录索引，与文件数量无关。
func MoveRename(fromExt, toExt string) error {
	from, err := syscall.UTF16PtrFromString(fromExt)
	if err != nil {
		return err
	}
	to, err := syscall.UTF16PtrFromString(toExt)
	if err != nil {
		return err
	}
	r1, _, e1 := procMoveFileExW.Call(
		uintptr(unsafe.Pointer(from)),
		uintptr(unsafe.Pointer(to)),
		0,
	)
	if r1 == 0 {
		return CallErr(e1)
	}
	return nil
}
