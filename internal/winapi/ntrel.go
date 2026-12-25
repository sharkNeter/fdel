//go:build windows

package winapi

import (
	"encoding/binary"
	"syscall"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

// NT 原生 API（ntdll.dll）相对句柄删除与枚举：
// 1) 父目录句柄只打开一次，删除子项用 OBJECT_ATTRIBUTES.RootDirectory 相对打开（对应 Linux unlinkat 模型）；
// 2) 枚举直接用 NtQueryDirectoryFile 在同一 hDir 上完成（对应 Linux getdents64 模型），一个目录只开一个句柄；
// 3) 始终带 OPEN_REPARSE_POINT，对符号链接 / Junction 只操作链接本身，绝不触碰目标目录。

const (
	synchronizeAccess  = 0x00100000 // SYNCHRONIZE（用 FILE_SYNCHRONOUS_IO_NONALERT 时必须一起申请）
	objCaseInsensitive = 0x00000040

	// NtOpenFile 的 OpenOptions（注意与 Win32 CreateFile 常量数值不同）
	ntOptSynchronousIoNonalert = 0x00000020
	ntOptNonDirectoryFile      = 0x00000040
	ntOptDeleteOnClose         = 0x00001000
	ntOptOpenReparsePoint      = 0x00200000

	ntStatusNoMoreFiles = 0x80000006
	ntStatusEndOfFile   = 0xC0000011
	// FileFullDirectoryInformation = 2（含属性/大小/文件名，不含 8.3 短文件名）
	fileFullDirectoryInfoClass = 2
)

type ntUnicodeString struct {
	Length        uint16
	MaximumLength uint16
	Buffer        *uint16
}

type ntObjectAttributes struct {
	Length             uint32
	RootDirectory      syscall.Handle
	ObjectName         *ntUnicodeString
	Attributes         uint32
	SecurityDescriptor uintptr
	SecurityQoS        uintptr
}

type ntIoStatusBlock struct {
	Status      int32
	_           uint32
	Information uintptr
}

var (
	ntdll                     = syscall.NewLazyDLL("ntdll.dll")
	procNtOpenFile            = ntdll.NewProc("NtOpenFile")
	procNtQueryDirectoryFile  = ntdll.NewProc("NtQueryDirectoryFile")
	procRtlNtStatusToDosError = ntdll.NewProc("RtlNtStatusToDosError")
)

func ntStatusToWinErr(status uintptr) error {
	dos, _, _ := procRtlNtStatusToDosError.Call(uintptr(uint32(status)))
	if dos == 0 {
		return syscall.EINVAL
	}
	return syscall.Errno(uint32(dos))
}

// ForEachEntryRel 直接通过已打开的目录句柄 hDir 调用 NtQueryDirectoryFile 枚举（64KB 复用缓冲）。
// FILE_FULL_DIR_INFORMATION 在 x64 上的字节布局（已用内存 Hex 转储核实）：
// [0]NextEntryOffset(4) [4]FileIndex(4) [8..48]5个时间戳(40) [40..48]EndOfFile [48..56]AllocationSize
// [56]FileAttributes(4) [60]FileNameLength(4) [64]EaSize(4) [68]FileName(UTF-16)
func ForEachEntryRel(hDir syscall.Handle, sb *ScratchBuf, fn func(name string, attr uint32, size uint64) bool) error {
	buf := sb.enumBuf
	bufBytesLen := len(buf) * 2
	b := unsafe.Slice((*byte)(unsafe.Pointer(&buf[0])), bufBytesLen)

	restart := true
	for {
		var iosb ntIoStatusBlock
		restartFlag := uintptr(0)
		if restart {
			restartFlag = 1
		}
		r1, _, _ := procNtQueryDirectoryFile.Call(
			uintptr(hDir),
			0, 0, 0,
			uintptr(unsafe.Pointer(&iosb)),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(bufBytesLen),
			uintptr(fileFullDirectoryInfoClass),
			0, // ReturnSingleEntry = FALSE
			0, // FileName filter = NULL
			restartFlag,
		)
		restart = false

		st := uint32(r1)
		if st == ntStatusNoMoreFiles || st == ntStatusEndOfFile {
			return nil
		}
		if st&0xC0000000 == 0xC0000000 {
			return ntStatusToWinErr(r1)
		}
		if iosb.Information == 0 || int64(iosb.Information) < 0 {
			return nil
		}

		got := int(iosb.Information)
		if got > bufBytesLen {
			got = bufBytesLen
		}
		const nameOffset = 68
		offset := 0
		for offset+nameOffset <= got {
			entry := b[offset:got]
			nextOffset := int(binary.LittleEndian.Uint32(entry[0:4]))
			size := binary.LittleEndian.Uint64(entry[40:48])
			attr := binary.LittleEndian.Uint32(entry[56:60])
			nameLenBytes := int(binary.LittleEndian.Uint32(entry[60:64]))

			if nameLenBytes >= 0 && nameOffset+nameLenBytes <= len(entry) {
				u16s := unsafe.Slice((*uint16)(unsafe.Pointer(&entry[nameOffset])), nameLenBytes/2)
				name := syscall.UTF16ToString(u16s)
				if name != "." && name != ".." {
					if !fn(name, attr, size) {
						return nil
					}
				}
			}
			if nextOffset == 0 {
				break
			}
			offset += nextOffset
		}
	}
}

func (s *ScratchBuf) u16Of(p string) (*uint16, uint16) {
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
	return &s.u[0], uint16(n * 2)
}

// OpenDirForRelative 打开目录句柄用于后续 RootDirectory 相对操作（只需 FILE_LIST_DIRECTORY 权限）。
func OpenDirForRelative(pExt string, sb *ScratchBuf) (syscall.Handle, error) {
	pp := sb.ptr(pExt)
	rh, _, e1 := procCreateFileW.Call(
		pp,
		0x0001, // FILE_LIST_DIRECTORY
		fileShareRead|fileShareWrite|fileShareDelete,
		0,
		openExisting,
		fileFlagBackupSemantics,
		0,
	)
	h := syscall.Handle(rh)
	if h == syscall.InvalidHandle {
		return syscall.InvalidHandle, CallErr(e1)
	}
	return h, nil
}

func ntOpenRelative(hDir syscall.Handle, us *ntUnicodeString, desired uint32, opts uint32) (syscall.Handle, error) {
	oa := ntObjectAttributes{
		Length:        uint32(unsafe.Sizeof(ntObjectAttributes{})),
		RootDirectory: hDir,
		ObjectName:    us,
		Attributes:    objCaseInsensitive,
	}
	var iosb ntIoStatusBlock
	var h syscall.Handle
	r1, _, _ := procNtOpenFile.Call(
		uintptr(unsafe.Pointer(&h)),
		uintptr(desired),
		uintptr(unsafe.Pointer(&oa)),
		uintptr(unsafe.Pointer(&iosb)),
		uintptr(fileShareRead|fileShareWrite|fileShareDelete),
		uintptr(opts),
	)
	if int32(uint32(r1)) < 0 {
		return syscall.InvalidHandle, ntStatusToWinErr(r1)
	}
	return h, nil
}

// RemoveLeafRelative 在父目录句柄 hDir 下删除名为 name 的叶子项（文件/链接优先 2 次系统调用关闭即删）。
// 目录不采用 FILE_DELETE_ON_CLOSE 快路径：打开/关闭句柄阶段无法拿到“目录非空”错误，会静默误报删除成功；
// 统一通过 FileDispositionInfoEx 同步取回 STATUS_DIRECTORY_NOT_EMPTY 等真实结果。
func RemoveLeafRelative(hDir syscall.Handle, name string, attr uint32, sb *ScratchBuf) error {
	p16, byteLen := sb.u16Of(name)
	us := ntUnicodeString{Length: byteLen, MaximumLength: byteLen, Buffer: p16}

	isDir := attr&FileAttributeDirectory != 0
	isLink := attr&FileAttributeReparsePoint != 0

	desired := uint32(deleteAccess | synchronizeAccess)
	opts := uint32(ntOptSynchronousIoNonalert | ntOptOpenReparsePoint)
	if !isLink && !isDir {
		opts |= ntOptNonDirectoryFile
	}

	if !isDir {
		h, err := ntOpenRelative(hDir, &us, desired, opts|ntOptDeleteOnClose)
		if err == nil {
			syscall.CloseHandle(h)
			return nil
		}
		if IsNotFoundErr(err) {
			return nil
		}
	}

	h2, err2 := ntOpenRelative(hDir, &us, desired, opts)
	if err2 != nil {
		if IsNotFoundErr(err2) {
			return nil
		}
		return err2
	}
	defer syscall.CloseHandle(h2)

	dispFlags := uint32(fileDispositionFlagDelete | fileDispositionFlagIgnoreReadonly)
	r1, _, _ := procSetFileInformationByHandle.Call(
		uintptr(h2),
		uintptr(fileDispositionInfoEx),
		uintptr(unsafe.Pointer(&dispFlags)),
		4,
	)
	if r1 != 0 {
		return nil
	}
	classic := byte(1)
	r1, _, e3 := procSetFileInformationByHandle.Call(uintptr(h2), uintptr(fileDispositionInfo), uintptr(unsafe.Pointer(&classic)), 1)
	if r1 != 0 {
		return nil
	}
	return CallErr(e3)
}

// OpenRootHandleNoFollow 以【仅列目录权限 FILE_LIST_DIRECTORY】打开根目录句柄（带 OPEN_REPARSE_POINT 绝不跟随链接）。
// 安全与并发关键：保持打开的目录句柄【绝不能申请 DELETE 权限】！NTFS 规定目录被 DELETE 句柄打开期间，
// 会锁定其目录索引导致内部子项无法删除或改名；这里只申请列表权限，所有子项删除各自通过短句柄完成。
func OpenRootHandleNoFollow(pExt string, sb *ScratchBuf) (syscall.Handle, error) {
	pp := sb.ptr(pExt)
	rh, _, e1 := procCreateFileW.Call(
		pp,
		0x0001|0x0080, // FILE_LIST_DIRECTORY | FILE_READ_ATTRIBUTES（无 DELETE）
		uintptr(fileShareRead|fileShareWrite|fileShareDelete),
		0,
		uintptr(openExisting),
		uintptr(fileFlagBackupSemantics|fileFlagOpenReparsePoint),
		0,
	)
	h := syscall.Handle(rh)
	if h == syscall.InvalidHandle {
		return syscall.InvalidHandle, CallErr(e1)
	}
	return h, nil
}

// OpenRelativeAnyType 相对已打开的父目录句柄以【仅列表权限】打开对象（供后续枚举及作为子项打开的锚点）。
// 带 FILE_OPEN_REPARSE_POINT 且不强加目录类型标志：即使外部在排队窗口内把它换成链接或普通文件，
// 打开的也是该对象本身而非外部目标；调用方用 GetHandleAttributes 检查句柄真实属性决定后续动作。
func OpenRelativeAnyType(parentH syscall.Handle, name string, sb *ScratchBuf) (syscall.Handle, error) {
	p16, byteLen := sb.u16Of(name)
	us := ntUnicodeString{Length: byteLen, MaximumLength: byteLen, Buffer: p16}
	// 必须包含 FILE_READ_ATTRIBUTES(0x80)，否则 NtOpenFile 直开句柄查 GetFileInformationByHandle 会报 Access denied；
	// 不带 DELETE，因此保持父句柄打开不会锁定子目录的删除/改名。
	desired := uint32(synchronizeAccess | 0x0001 | 0x0080)
	opts := uint32(ntOptSynchronousIoNonalert | ntOptOpenReparsePoint)
	return ntOpenRelative(parentH, &us, desired, opts)
}

// GetHandleAttributes 从已打开句柄读取其指向对象的真实属性（不通过路径二次解析）。
func GetHandleAttributes(h syscall.Handle) (uint32, error) {
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(h, &info); err != nil {
		return 0, err
	}
	return info.FileAttributes, nil
}
