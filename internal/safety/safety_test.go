//go:build windows

package safety

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

// shortPathForTest 获取目标真实存在的 8.3 短路径（未开启 8.3 时返回空串）。
func shortPathForTest(p string) string {
	p16, err := syscall.UTF16PtrFromString(p)
	if err != nil {
		return ""
	}
	buf := make([]uint16, 1024)
	r, _, _ := syscall.NewLazyDLL("kernel32.dll").NewProc("GetShortPathNameW").Call(
		uintptr(unsafe.Pointer(p16)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
	)
	if r == 0 || r >= uintptr(len(buf)) {
		return ""
	}
	s := syscall.UTF16ToString(buf[:r])
	if strings.Contains(s, "~") {
		return s
	}
	return ""
}

func TestSafetyGuardsNoBypass(t *testing.T) {
	if _, err := CheckTargetSafety(`C:\`); err == nil {
		t.Fatal("应当拒绝 C:\\ 根目录")
	}
	if _, err := CheckTargetSafety("."); err == nil {
		t.Fatal("应当拒绝当前目录 .")
	}
	if wd, err := os.Getwd(); err == nil {
		if _, err := CheckTargetSafety(wd); err == nil {
			t.Fatal("应当拒绝当前工作目录本身（无参数可绕过）")
		}
	}
	sysRoot := os.Getenv("SystemRoot")
	if sysRoot == "" {
		sysRoot = `C:\Windows`
	}
	if _, err := CheckTargetSafety(sysRoot); err == nil {
		t.Fatal("应当拒绝 Windows 目录")
	}
	if _, err := CheckTargetSafety(filepath.Join(sysRoot, "System32")); err == nil {
		t.Fatal("应当拒绝 System32 目录")
	}
	home, _ := os.UserHomeDir()
	if _, err := CheckTargetSafety(home); err == nil {
		t.Fatal("应当拒绝用户目录根")
	}
	// 允许普通子目录（包括 System32 下的普通临时子目录不被误拦）
	if _, err := CheckTargetSafety(filepath.Join(home, "proj", "node_modules")); err != nil {
		t.Fatalf("正常 node_modules 子目录不应被拦截: %v", err)
	}
	if _, err := CheckTargetSafety(filepath.Join(sysRoot, "Temp")); err != nil {
		t.Fatalf("Windows\\Temp 普通子目录不应被精确根保护误拦: %v", err)
	}

	// 桌面目录本身必须拦截，桌面内的普通子文件/子目录不误拦
	desktopChecked := false
	for _, dp := range desktopPaths() {
		if _, err := CheckTargetSafety(dp); err == nil {
			t.Fatalf("应当拒绝删除桌面目录本身: %s", dp)
		}
		desktopChecked = true
	}
	if !desktopChecked {
		t.Fatal("desktopPaths 不应为空")
	}
	homeDir, _ := os.UserHomeDir()
	if _, err := CheckTargetSafety(filepath.Join(homeDir, "Desktop", "some_folder")); err != nil {
		t.Fatalf("桌面下的普通子目录不应被误拦: %v", err)
	}

	// 验证每类敏感拦截都提供“简短原因 + 对应提示”，且不重复冗长路径套话
	if _, err := CheckTargetSafety(`C:\`); err != nil {
		r, tip := DescribeError(err)
		if r == "" || tip == "" || strings.Contains(r, "C:\\") {
			t.Fatalf("敏感错误应返回简短原因和对应提示: reason=%q tip=%q", r, tip)
		}
	}
}

func TestSafetyBypassVariantsAndExtraFolders(t *testing.T) {
	sysRoot := os.Getenv("SystemRoot")
	if sysRoot == "" {
		sysRoot = `C:\Windows`
	}

	// 1) 路径变体绕过全部应拒绝
	variants := []string{
		`\\?\` + filepath.Join(sysRoot),          // 扩展长度路径前缀绕过
		filepath.Join(sysRoot, "System32") + `.`, // 组件尾部点绕过
		filepath.Join(sysRoot, "System32") + ` `, // 组件尾部空格绕过
		`. `,                                     // 点后带空格视为当前目录
		`.. `,                                    // 点两点后带空格视为上级目录
		`C:`,                                     // 裸盘符在 Windows 代表 C 盘当前目录而非根目录，拒绝歧义输入
		`d:`,
	}
	for _, v := range variants {
		if got, err := CheckTargetSafety(v); err == nil {
			t.Fatalf("路径变体绕过未被拦截: input=%q -> returned %q", v, got)
		}
	}

	// 8.3 短文件名绕过测试（仅当目标真实存在 8.3 短名时才测，兼容未开启 8.3 的 CI 环境）
	for _, target := range []string{`C:\Program Files`, filepath.Join(sysRoot)} {
		short := shortPathForTest(target)
		if short == "" {
			continue
		}
		if _, err := os.Stat(short); err != nil {
			continue
		}
		if got, err := CheckTargetSafety(short); err == nil {
			t.Fatalf("8.3 短名 %s 绕过了保护 (%s): returned %q", short, target, got)
		}
	}

	// 2) 新增已知个人文件夹根本身拦截 + 其下普通文件/子目录放行
	home, _ := os.UserHomeDir()
	for _, sub := range []string{"Documents", "Downloads", "Pictures"} {
		root := filepath.Join(home, sub)
		if _, err := CheckTargetSafety(root); err == nil {
			t.Fatalf("个人文件夹根本身应被拦截: %s", root)
		}
		inner := filepath.Join(root, "user_item_1")
		if _, err := CheckTargetSafety(inner); err != nil {
			t.Fatalf("个人文件夹内部具体子项不应被误拦: %s -> %v", inner, err)
		}
	}

	// 3) AppData 根本身拦截，但 Temp 子目录必须放行
	la := os.Getenv("LOCALAPPDATA")
	if la != "" {
		if _, err := CheckTargetSafety(la); err == nil {
			t.Fatalf("LocalAppData 根本身应被拦截: %s", la)
		}
		if _, err := CheckTargetSafety(filepath.Join(la, "Temp")); err != nil {
			t.Fatalf("LocalAppData\\Temp 子目录不应被误拦: %v", err)
		}
	}
	if _, err := CheckTargetSafety(filepath.Join(sysRoot, "SysWOW64")); err == nil {
		t.Fatal("SysWOW64 根本身应被拦截")
	}
	if od := os.Getenv("OneDrive"); od != "" {
		if _, err := CheckTargetSafety(od); err == nil {
			t.Fatalf("OneDrive 根目录应被拦截: %s", od)
		}
	}
}

func TestTrashNameStrictness(t *testing.T) {
	good := []string{
		".fdel-trash-node_modules-1234-0",
		".fdel-trash-1-99999-0", // 原名段叫 "1" 也合法（非空标签 + 末尾两段纯数字）
		".fdel-trash-my-proj-1-99999",
		".fdel-trash-.git-88-3",
	}
	bad := []string{
		".fdel-trash-1234-0",  // 旧格式无原名段，严格拒绝
		".fdel-trash-backup",  // 无数字段
		".fdel-trash-1-2-3-a", // 末段非数字
		".fdel-trash-abc-1",   // 缺 pid 数字段
		".fdel-trash-",        // 空
		".fdel-trash-1-a",     // 无原名段
		".fdel-trash-..-1-2",  // 原名段为 .. 非法
		`.fdel-trash-a\b-1-2`, // 原名段含路径分隔符非法
		".fdel-trash-..-1",    // 无原名段
		".fdel-trash- -1-2",   // 原名段只有空格
		"important_user_data", // 普通用户目录
	}
	for _, g := range good {
		if !IsOurTrashName(g) {
			t.Fatalf("应当识别为工具改名临时目录: %s", g)
		}
	}
	for _, b := range bad {
		if IsOurTrashName(b) {
			t.Fatalf("不应识别为工具改名临时目录（防误删用户目录）: %s", b)
		}
	}
}

func TestSafetyAncestorAndExeDirProtection(t *testing.T) {
	// 1) 程序自身所在目录必须拦截
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exeDir := filepath.Dir(exe)
	if _, err := CheckTargetSafety(exeDir); err == nil {
		t.Fatalf("应当拒绝删除程序自身所在目录: %s", exeDir)
	} else if !strings.Contains(err.Error(), "程序自身所在目录") {
		t.Fatalf("程序自身目录拦截原因文案不符: %v", err)
	}
	// 但 exeDir 里的普通子目录不应被拦截
	if _, err := CheckTargetSafety(filepath.Join(exeDir, "some_normal_subdir")); err != nil {
		t.Fatalf("程序所在目录下的普通子目录不应被误拦: %v", err)
	}

	// 2) 上级目录保护：把进程 CWD 临时切到临时目录下的 a/b/c，验证 "."、".." 以及 a、b 绝对路径全部拦截，兄弟目录放行
	base := t.TempDir()
	a := filepath.Join(base, "a")
	b := filepath.Join(a, "b")
	c := filepath.Join(b, "c")
	sibling := filepath.Join(a, "sibling_dir")
	siblingLikePrefix := filepath.Join(a, "b_plus_sibling") // 测试名字以 b 开头但不是上级
	for _, d := range []string{c, sibling, siblingLikePrefix} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(c); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = os.Chdir(oldWd)
	}()

	for _, target := range []string{".", "..", b, a, base} {
		if _, err := CheckTargetSafety(target); err == nil {
			t.Fatalf("当前工作目录本身或上级目录应被拦截: %s", target)
		}
	}
	if _, err := CheckTargetSafety(sibling); err != nil {
		t.Fatalf("上级目录下的兄弟子目录不应被误拦: %v", err)
	}
	if _, err := CheckTargetSafety(siblingLikePrefix); err != nil {
		t.Fatalf("名字前缀相近的兄弟目录（b_plus_sibling）不应被前缀误拦: %v", err)
	}
}

func makeJunctionSafety(t *testing.T, link, target string) error {
	t.Helper()
	out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput()
	if err != nil {
		return err
	}
	_ = out
	return nil
}

func TestSafetyBlocksAliasPathBypass(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	child := filepath.Join(real, "child")
	sibling := filepath.Join(real, "sibling")
	for _, d := range []string{child, sibling} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(base, "alias")
	if err := makeJunctionSafety(t, alias, base); err != nil {
		t.Fatalf("创建目录联接失败: %v", err)
	}

	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(child); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldWd) }()

	// 通过联接别名到达 CWD 本身 / CWD 上级目录，必须拦下
	for _, target := range []string{
		filepath.Join(alias, "real", "child"), // 实际就是 CWD 本身
		filepath.Join(alias, "real"),          // 实际是 CWD 的上级目录
	} {
		if got, err := CheckTargetSafety(target); err == nil {
			t.Fatalf("目录联接别名绕过了 CWD 保护: input=%s got=%q", target, got)
		} else {
			r, _ := DescribeError(err)
			if !strings.Contains(r, "当前工作目录") {
				t.Fatalf("CWD 别名拦截原因不符: %s", r)
			}
		}
	}
	// 未受保护的普通兄弟目录通过别名仍应允许
	if _, err := CheckTargetSafety(filepath.Join(alias, "real", "sibling")); err != nil {
		t.Fatalf("普通兄弟目录不应被误拦: %v", err)
	}

	// 静态保护根（用户主目录）经别名同样拦截
	home, err := os.UserHomeDir()
	if err == nil && home != "" {
		homeAlias := filepath.Join(base, "users_alias")
		if mkErr := makeJunctionSafety(t, homeAlias, filepath.Dir(home)); mkErr != nil {
			t.Logf("当前环境无法创建指向用户目录上级的联接，跳过该子项: %v", mkErr)
		} else {
			blocked := filepath.Join(homeAlias, filepath.Base(home))
			if got, err := CheckTargetSafety(blocked); err == nil {
				t.Fatalf("目录联接别名绕过了用户主目录保护: input=%s got=%q", blocked, got)
			}
			// 仅删除联接链接自身不涉及目标内容，应允许
			if _, err := CheckTargetSafety(homeAlias); err != nil {
				t.Fatalf("仅删除联接自身不应被拦截: %v", err)
			}
		}
	}
}

func TestSafetyRejectsDeviceNamespace(t *testing.T) {
	inputs := []string{
		`\\.\C:\Windows`,
		`//./C:/Windows`,
		`\\?\GLOBALROOT\Device\HarddiskVolume3\Windows`,
		`\\?\GLOBALROOT`,
	}
	for _, in := range inputs {
		if got, err := CheckTargetSafety(in); err == nil {
			t.Fatalf("设备命名空间路径应被拒绝: input=%q got=%q", in, got)
		} else {
			r, _ := DescribeError(err)
			if !strings.Contains(r, "设备命名空间") {
				t.Fatalf("设备命名空间拦截原因不符 (%q): %s", in, r)
			}
		}
	}
}

func TestSafetyBlocksSubstAlias(t *testing.T) {
	base := t.TempDir()
	child := filepath.Join(base, "real", "child")
	if err := os.MkdirAll(child, 0755); err != nil {
		t.Fatal(err)
	}
	drive := ""
	for c := 'Z'; c >= 'R'; c-- {
		cand := string(c) + ":\\"
		if _, err := os.Stat(cand); err != nil {
			drive = string(c)
			break
		}
	}
	if drive == "" {
		t.Skip("无空闲盘符，跳过 subst 别名测试")
	}
	if out, err := exec.Command("cmd", "/c", "subst", drive+":", base).CombinedOutput(); err != nil {
		t.Skipf("当前环境无法创建 subst 虚拟盘: %v %s", err, string(out))
	}
	defer exec.Command("cmd", "/c", "subst", drive+":", "/D").Run()

	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(child); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldWd) }()

	target := drive + `:\real\child`
	if got, err := CheckTargetSafety(target); err == nil {
		t.Fatalf("subst 虚拟盘别名绕过了 CWD 保护: input=%s got=%q", target, got)
	} else {
		r, _ := DescribeError(err)
		if !strings.Contains(r, "当前工作目录") {
			t.Fatalf("subst 别名拦截原因不符: %s", r)
		}
	}
}
