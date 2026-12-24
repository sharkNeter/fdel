//go:build windows

package main

import (
	"bytes"
	"debug/pe"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestIconEntriesAndICOFormat(t *testing.T) {
	entries := makeIconEntries()
	if len(entries) != 6 {
		t.Fatalf("期望 6 个图标帧，实际 %d", len(entries))
	}
	// 首帧 256x256 使用 PNG 编码
	if entries[0].width != 0 || entries[0].height != 0 {
		t.Fatalf("256px 帧宽高字段应为 0，实际 %d,%d", entries[0].width, entries[0].height)
	}
	if len(entries[0].data) < 8 || !bytes.Equal(entries[0].data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		t.Fatal("256px 帧不是有效 PNG")
	}
	// 其余帧为 32bpp DIB（biHeight = 2*h）
	for i := 1; i < len(entries); i++ {
		e := entries[i]
		if e.bitCount != 32 || len(e.data) < 40 {
			t.Fatalf("第 %d 帧 DIB 头无效", i)
		}
		biH := int32(binary.LittleEndian.Uint32(e.data[8:12]))
		if biH != int32(int(e.width)*2) {
			t.Fatalf("第 %d 帧 biHeight=%d，期望 %d", i, biH, int(e.width)*2)
		}
	}

	ico := buildICOFile(entries)
	if binary.LittleEndian.Uint16(ico[2:4]) != 1 || binary.LittleEndian.Uint16(ico[4:6]) != uint16(len(entries)) {
		t.Fatal("ICO 文件头类型或数量字段错误")
	}
	// 校验各帧偏移与长度不越界且不重叠
	for i, e := range entries {
		off := 6 + i*16
		sz := binary.LittleEndian.Uint32(ico[off+8 : off+12])
		pos := binary.LittleEndian.Uint32(ico[off+12 : off+16])
		if int(pos+sz) > len(ico) || sz != uint32(len(e.data)) {
			t.Fatalf("第 %d 帧偏移/大小越界: pos=%d sz=%d len=%d", i, pos, sz, len(ico))
		}
	}
}

func TestInjectICOIntoPEIdempotent(t *testing.T) {
	tmp := t.TempDir()
	exe := filepath.Join(tmp, "sample.exe")
	src := filepath.Join(tmp, "main.go")
	if err := os.WriteFile(src, []byte("package main\nfunc main() {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-o", exe, src)
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("编译样例 exe 失败: %v\n%s", err, out)
	}

	entries := makeIconEntries()
	if err := injectICOIntoPE(exe, entries); err != nil {
		t.Fatalf("首次注入失败: %v", err)
	}
	f1, err := pe.Open(exe)
	if err != nil {
		t.Fatalf("注入后 PE 无法解析: %v", err)
	}
	secCount1 := len(f1.Sections)
	opt1 := f1.OptionalHeader.(*pe.OptionalHeader64)
	rva1, size1 := opt1.DataDirectory[2].VirtualAddress, opt1.DataDirectory[2].Size
	f1.Close()
	if rva1 == 0 || size1 == 0 || secCount1 == 0 {
		t.Fatal("首次注入后 .rsrc 数据目录为空")
	}

	// 再次注入：节数量、资源目录 RVA/Size 不应变化（幂等）
	if err := injectICOIntoPE(exe, entries); err != nil {
		t.Fatalf("二次注入失败: %v", err)
	}
	f2, err := pe.Open(exe)
	if err != nil {
		t.Fatalf("二次注入后 PE 无法解析: %v", err)
	}
	defer f2.Close()
	opt2 := f2.OptionalHeader.(*pe.OptionalHeader64)
	if len(f2.Sections) != secCount1 {
		t.Fatalf("二次注入导致节数量变化: %d -> %d", secCount1, len(f2.Sections))
	}
	if opt2.DataDirectory[2].VirtualAddress != rva1 || opt2.DataDirectory[2].Size != size1 {
		t.Fatalf("二次注入导致资源目录变化: (%d,%d) -> (%d,%d)", rva1, size1, opt2.DataDirectory[2].VirtualAddress, opt2.DataDirectory[2].Size)
	}
}

func TestInjectICOWhileExeRunning(t *testing.T) {
	tmp := t.TempDir()
	exe := filepath.Join(tmp, "running_sample.exe")
	src := filepath.Join(tmp, "main.go")
	if err := os.WriteFile(src, []byte("package main\nimport \"time\"\nfunc main() { time.Sleep(8 * time.Second) }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-o", exe, src)
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("编译样例 exe 失败: %v\n%s", err, out)
	}

	// 启动并让其保持运行（句柄占用镜像）
	cmd := exec.Command(exe)
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动样例 exe 失败: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	defer func() {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	}()

	time.Sleep(200 * time.Millisecond) // 确保进程已加载镜像

	// 在 exe 运行期间注入图标应成功（通过改名挪开旧镜像实现）
	if err := injectICOIntoPE(exe, makeIconEntries()); err != nil {
		t.Fatalf("exe 运行期间注入图标失败: %v", err)
	}
	f, err := pe.Open(exe)
	if err != nil {
		t.Fatalf("运行中替换后的新 exe 无法解析: %v", err)
	}
	defer f.Close()
	opt := f.OptionalHeader.(*pe.OptionalHeader64)
	if opt.DataDirectory[2].VirtualAddress == 0 {
		t.Fatal("运行中替换后的新 exe 缺少 .rsrc 资源目录")
	}
}
