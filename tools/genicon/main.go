//go:build windows

// 工具：生成 fdel 图标（.ico）并嵌入 Windows PE 可执行文件（.rsrc 资源节）。
// 纯 Go 标准库实现，不依赖任何外部工具（无需 windres / rc / goversioninfo / 网络下载）。
//
// 用法：
//   go run ./tools/genicon -ico assets/fdel.ico -exe fdel.exe
//   go run ./tools/genicon -ico assets/fdel.ico -gen-only      # 只生成 .ico 图标文件
package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"time"
)

type icoEntry struct {
	width, height    byte // 0 表示 256
	planes, bitCount uint16
	data             []byte
}

func main() {
	icoPath := flag.String("ico", "assets/fdel.ico", "输出 .ico 图标文件路径")
	exePath := flag.String("exe", "fdel.exe", "要嵌入图标的 exe 路径")
	genOnly := flag.Bool("gen-only", false, "只生成 .ico 文件，不注入 exe")
	flag.Parse()

	entries := makeIconEntries()
	icoBytes := buildICOFile(entries)
	if err := os.MkdirAll(filepath.Dir(*icoPath), 0755); err != nil {
		fatal("创建图标目录失败: %v", err)
	}
	if err := os.WriteFile(*icoPath, icoBytes, 0644); err != nil {
		fatal("写入 .ico 失败: %v", err)
	}
	fmt.Printf("已生成图标文件: %s（%d 个尺寸帧，%d 字节）\n", *icoPath, len(entries), len(icoBytes))

	if !*genOnly {
		if err := injectICOIntoPE(*exePath, entries); err != nil {
			fatal("嵌入图标到 exe 失败: %v", err)
		}
		fmt.Printf("已将自定义图标嵌入可执行文件: %s\n", *exePath)
	}
}

func fatal(format string, a ...interface{}) {
	fmt.Fprintf(os.Stderr, "[genicon 错误] "+format+"\n", a...)
	os.Exit(1)
}

// ==================== 1. 图标绘制（4x4 超采样抗锯齿） ====================

// 设计：明亮青蓝圆角方块底 + 深暗影 + 金黄闪电标识，代表“极速删除”。
// 小尺寸下轮廓清晰，在浅色和深色资源管理器背景下都有高对比度。

var boltPts = [][2]float64{
	{0.58, 0.10},
	{0.24, 0.54},
	{0.45, 0.54},
	{0.37, 0.90},
	{0.77, 0.44},
	{0.55, 0.44},
	{0.68, 0.10},
}

func renderIcon(size int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	const ss = 4 // 4x4 超采样

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			var accR, accG, accB, accA float64
			for sy := 0; sy < ss; sy++ {
				for sx := 0; sx < ss; sx++ {
					nx := (float64(x) + (float64(sx)+0.5)/ss) / float64(size)
					ny := (float64(y) + (float64(sy)+0.5)/ss) / float64(size)

					// 圆角矩形有符号距离（外部留白，四角圆润）
					d := sdRoundRect(nx, ny, 0.50, 0.50, 0.455, 0.19)
					cov := clamp01(0.5 - d*float64(size))
					if cov <= 0 {
						continue
					}

					// 底色：从上到下青蓝渐变 (#0E7490 -> #155E75)
					t := ny
					bgR := lerp(14, 21, t)
					bgG := lerp(116, 94, t)
					bgB := lerp(144, 117, t)

					// 细内描边高光（圆角内圈）
					dInner := math.Abs(d + 0.028)
					ringAlpha := clamp01((0.012-dInner)*float64(size)) * 0.35
					bgR = lerp(bgR, 103, ringAlpha)
					bgG = lerp(bgG, 232, ringAlpha)
					bgB = lerp(bgB, 249, ringAlpha)

					// 闪电阴影（右下微偏移，增强立体感）
					if pointInPoly(nx-0.016, ny-0.02, boltPts) {
						bgR = lerp(bgR, 15, 0.35)
						bgG = lerp(bgG, 23, 0.35)
						bgB = lerp(bgB, 42, 0.35)
					}

					// 主体金黄闪电（带柔和垂直渐变）
					if pointInPoly(nx, ny, boltPts) {
						bt := (ny - 0.1) / 0.8
						bgR = lerp(254, 245, clamp01(bt))
						bgG = lerp(230, 158, clamp01(bt))
						bgB = lerp(71, 11, clamp01(bt))
					}

					accR += bgR * cov
					accG += bgG * cov
					accB += bgB * cov
					accA += 255.0 * cov
				}
			}
			n := float64(ss * ss)
			i := img.PixOffset(x, y)
			img.Pix[i+0] = uint8(accR/n + 0.5)
			img.Pix[i+1] = uint8(accG/n + 0.5)
			img.Pix[i+2] = uint8(accB/n + 0.5)
			img.Pix[i+3] = uint8(accA/n + 0.5)
		}
	}
	return img
}

func sdRoundRect(x, y, cx, cy, half, r float64) float64 {
	dx := math.Abs(x-cx) - (half - r)
	dy := math.Abs(y-cy) - (half - r)
	ox := math.Max(dx, 0)
	oy := math.Max(dy, 0)
	return math.Hypot(ox, oy) + math.Min(math.Max(dx, dy), 0) - r
}

func pointInPoly(x, y float64, poly [][2]float64) bool {
	inside := false
	n := len(poly)
	j := n - 1
	for i := 0; i < n; i++ {
		xi, yi := poly[i][0], poly[i][1]
		xj, yj := poly[j][0], poly[j][1]
		intersect := ((yi > y) != (yj > y)) && (x < (xj-xi)*(y-yi)/(yj-yi)+xi)
		if intersect {
			inside = !inside
		}
		j = i
	}
	return inside
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func lerp(a, b, t float64) float64 { return a + (b-a)*t }

// ==================== 2. 编码 ICO 格式（小帧 DIB 32bpp + 256 帧 PNG） ====================

func makeIconEntries() []icoEntry {
	sizes := []int{256, 64, 48, 32, 24, 16}
	var out []icoEntry
	for _, sz := range sizes {
		img := renderIcon(sz)
		wByte, hByte := byte(sz), byte(sz)
		if sz == 256 {
			wByte, hByte = 0, 0 // ICO 规范中 0 代表 256
			var buf bytes.Buffer
			if err := png.Encode(&buf, img); err != nil {
				fatal("PNG 编码失败: %v", err)
			}
			out = append(out, icoEntry{width: wByte, height: hByte, planes: 1, bitCount: 32, data: buf.Bytes()})
		} else {
			out = append(out, icoEntry{width: wByte, height: hByte, planes: 1, bitCount: 32, data: encodeDIB32(img)})
		}
	}
	return out
}

func encodeDIB32(img *image.NRGBA) []byte {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	andStride := ((w + 31) / 32) * 4
	buf := make([]byte, 40+w*h*4+h*andStride)

	// BITMAPINFOHEADER（40 字节，biHeight = 2*h 表示颜色位图 + 透明掩码）
	putU32(buf[0:], 40)
	putU32(buf[4:], uint32(w))
	putU32(buf[8:], uint32(2*h))
	putU16(buf[12:], 1)
	putU16(buf[14:], 32)
	putU32(buf[16:], 0) // BI_RGB
	putU32(buf[20:], uint32(w*h*4))

	// 像素数据：自底向上 BGRA
	off := 40
	for y := h - 1; y >= 0; y-- {
		for x := 0; x < w; x++ {
			c := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
			buf[off+0] = c.B
			buf[off+1] = c.G
			buf[off+2] = c.R
			buf[off+3] = c.A
			off += 4
		}
	}

	// AND 透明掩码（alpha < 128 的像素标为透明位 1）
	maskBase := off
	for y := h - 1; y >= 0; y-- {
		rowIdx := (h - 1 - y)
		rowStart := maskBase + rowIdx*andStride
		for x := 0; x < w; x++ {
			_, _, _, a := img.At(x, y).RGBA()
			if a>>8 < 128 {
				buf[rowStart+x/8] |= 1 << uint(7-(x%8))
			}
		}
	}
	return buf
}

func buildICOFile(entries []icoEntry) []byte {
	buf := make([]byte, 6+16*len(entries))
	putU16(buf[2:], 1) // 类型 1 = 图标
	putU16(buf[4:], uint16(len(entries)))
	offset := 6 + 16*len(entries)
	for i, e := range entries {
		o := 6 + i*16
		buf[o+0] = e.width
		buf[o+1] = e.height
		buf[o+2] = 0
		buf[o+3] = 0
		putU16(buf[o+4:], e.planes)
		putU16(buf[o+6:], e.bitCount)
		putU32(buf[o+8:], uint32(len(e.data)))
		putU32(buf[o+12:], uint32(offset))
		offset += len(e.data)
	}
	for _, e := range entries {
		buf = append(buf, e.data...)
	}
	return buf
}

// ==================== 3. 构建 PE .rsrc 资源节数据 ====================

func alignUp(n, align int) int {
	if align <= 0 {
		return n
	}
	return (n + align - 1) / align * align
}

func buildRsrcSectionData(sectionRVA uint32, entries []icoEntry) []byte {
	n := len(entries)

	// 资源目录层级（3 级）：
	// L1 根目录（2 个类型项：RT_ICON=3, RT_GROUP_ICON=14）
	// L2 类型目录（RT_ICON 下 N 个 ID 子目录；RT_GROUP_ICON 下 1 个 ID=1 子目录）
	// L3 语言目录（各含 1 个指向 IMAGE_RESOURCE_DATA_ENTRY 的项）
	rootOff := 0
	iconTypeOff := 32
	iconLeafOff := make([]int, n)
	cur := iconTypeOff + 16 + 8*n
	for i := 0; i < n; i++ {
		iconLeafOff[i] = cur
		cur += 24
	}
	groupTypeOff := cur
	groupLeafOff := groupTypeOff + 24
	dataEntriesOff := groupLeafOff + 24
	dataEntriesEnd := dataEntriesOff + (n+1)*16

	// 各原始资源数据块（对齐到 8 字节边界）偏移
	blobOffsets := make([]int, n)
	cur = alignUp(dataEntriesEnd, 8)
	for i := 0; i < n; i++ {
		blobOffsets[i] = cur
		cur = alignUp(cur+len(entries[i].data), 8)
	}

	// GRPICONDIR 内容：6 字节头 + N 个 14 字节紧凑条目（严格逐字段写入 14 字节，不能用带 padding 的 Go struct）
	groupBlob := make([]byte, 6+14*n)
	putU16(groupBlob[2:], 1) // idType = 1 (icon)
	putU16(groupBlob[4:], uint16(n))
	for i, e := range entries {
		o := 6 + i*14
		groupBlob[o+0] = e.width
		groupBlob[o+1] = e.height
		groupBlob[o+2] = 0 // bColorCount
		groupBlob[o+3] = 0 // bReserved
		putU16(groupBlob[o+4:], e.planes)
		putU16(groupBlob[o+6:], e.bitCount)
		putU32(groupBlob[o+8:], uint32(len(e.data)))
		putU16(groupBlob[o+12:], uint16(i+1)) // 对应 RT_ICON 资源 ID
	}
	groupBlobOff := cur
	totalSize := alignUp(groupBlobOff+len(groupBlob), 8)
	buf := make([]byte, totalSize)

	writeDirHeader := func(off, idCount int) {
		// IMAGE_RESOURCE_DIRECTORY 前 12 字节保持 0（Characteristics/TimeDateStamp/Version）
		putU16(buf[off+12:], 0) // NumberOfNamedEntries
		putU16(buf[off+14:], uint16(idCount))
	}
	writeDirEntry := func(pos int, name uint32, offset uint32) {
		putU32(buf[pos:], name)
		putU32(buf[pos+4:], offset)
	}

	// L1 根目录（按 ID 升序：3 然后 14）
	writeDirHeader(rootOff, 2)
	writeDirEntry(rootOff+16, 3, 0x80000000|uint32(iconTypeOff))
	writeDirEntry(rootOff+24, 14, 0x80000000|uint32(groupTypeOff))

	// L2 图标类型目录（按 ID 1..N 升序）
	writeDirHeader(iconTypeOff, n)
	for i := 0; i < n; i++ {
		writeDirEntry(iconTypeOff+16+i*8, uint32(i+1), 0x80000000|uint32(iconLeafOff[i]))
	}

	// L3 各图标语言目录 + DataEntry
	for i := 0; i < n; i++ {
		writeDirHeader(iconLeafOff[i], 1)
		writeDirEntry(iconLeafOff[i]+16, 0, uint32(dataEntriesOff+i*16)) // 高位不带 0x80000000 表示直接指向 DataEntry

		de := dataEntriesOff + i*16
		putU32(buf[de:], sectionRVA+uint32(blobOffsets[i])) // OffsetToData 为 RVA
		putU32(buf[de+4:], uint32(len(entries[i].data)))
		copy(buf[blobOffsets[i]:], entries[i].data)
	}

	// 图标组目录与 DataEntry
	writeDirHeader(groupTypeOff, 1)
	writeDirEntry(groupTypeOff+16, 1, 0x80000000|uint32(groupLeafOff))
	writeDirHeader(groupLeafOff, 1)
	writeDirEntry(groupLeafOff+16, 0, uint32(dataEntriesOff+n*16))

	gde := dataEntriesOff + n*16
	putU32(buf[gde:], sectionRVA+uint32(groupBlobOff))
	putU32(buf[gde+4:], uint32(len(groupBlob)))
	copy(buf[groupBlobOff:], groupBlob)

	return buf
}

// ==================== 4. PE .rsrc 节注入 ====================

func injectICOIntoPE(exePath string, entries []icoEntry) error {
	data, err := os.ReadFile(exePath)
	if err != nil {
		return fmt.Errorf("读取 exe 失败: %w", err)
	}
	if len(data) < 0x400 || data[0] != 'M' || data[1] != 'Z' {
		return fmt.Errorf("不是有效的 PE 文件（缺少 MZ 头）")
	}
	peOff := int(binary.LittleEndian.Uint32(data[0x3C:]))
	if peOff+24 > len(data) || string(data[peOff:peOff+4]) != "PE\x00\x00" {
		return fmt.Errorf("无效的 PE 签名")
	}

	numSec := int(binary.LittleEndian.Uint16(data[peOff+6:]))
	optSize := int(binary.LittleEndian.Uint16(data[peOff+20:]))
	optStart := peOff + 24
	if optSize < 136 {
		return fmt.Errorf("OptionalHeader 大小异常（需要 PE32+）")
	}
	sectAlign := int(binary.LittleEndian.Uint32(data[optStart+32:]))
	fileAlign := int(binary.LittleEndian.Uint32(data[optStart+36:]))
	sizeHeaders := int(binary.LittleEndian.Uint32(data[optStart+60:]))
	secTable := optStart + optSize

	maxEndRVA := 0
	rsrcIdx := -1
	rsrcVA := 0
	for i := 0; i < numSec; i++ {
		sh := secTable + i*40
		name := stringsTrimNul(data[sh : sh+8])
		vs := int(binary.LittleEndian.Uint32(data[sh+8:]))
		va := int(binary.LittleEndian.Uint32(data[sh+12:]))
		sr := int(binary.LittleEndian.Uint32(data[sh+16:]))
		end := va + vs
		if sr > vs {
			end = va + sr
		}
		if end > maxEndRVA {
			maxEndRVA = end
		}
		if name == ".rsrc" {
			rsrcIdx = i
			rsrcVA = va
		}
	}

	isNewSection := rsrcIdx == -1
	if isNewSection {
		if sectAlign <= 0 || fileAlign <= 0 {
			return fmt.Errorf("节对齐参数无效")
		}
		if secTable+(numSec+1)*40 > sizeHeaders {
			return fmt.Errorf("PE 头部空间不足，无法追加新的节表项")
		}
		rsrcVA = alignUp(maxEndRVA, sectAlign)
	} else {
		// 已存在 .rsrc 节（重复执行幂等）：复用其 VirtualAddress，避免打乱现有 VA 排序
		maxEndRVA = rsrcVA
	}

	rsrcData := buildRsrcSectionData(uint32(rsrcVA), entries)
	rawLen := len(rsrcData)

	// 原始数据追加到文件末尾并按 FileAlignment 对齐
	rawOffset := alignUp(len(data), fileAlign)
	padded := make([]byte, rawOffset-len(data))
	data = append(data, padded...)
	data = append(data, rsrcData...)
	sizeOfRaw := uint32(alignUp(len(data), fileAlign) - rawOffset)
	data = append(data, make([]byte, alignUp(len(data), fileAlign)-len(data))...)

	if isNewSection {
		sh := secTable + numSec*40
		for j := 0; j < 40; j++ {
			data[sh+j] = 0
		}
		copy(data[sh:sh+8], ".rsrc")
		putU32(data[sh+8:], uint32(rawLen))
		putU32(data[sh+12:], uint32(rsrcVA))
		putU32(data[sh+16:], sizeOfRaw)
		putU32(data[sh+20:], uint32(rawOffset))
		putU32(data[sh+36:], 0x40000040) // IMAGE_SCN_CNT_INITIALIZED_DATA | IMAGE_SCN_MEM_READ
		numSec++
		putU16(data[peOff+6:], uint16(numSec))
		// 更新 SizeOfInitializedData
		sid := binary.LittleEndian.Uint32(data[optStart+8:])
		putU32(data[optStart+8:], sid+sizeOfRaw)
	} else {
		sh := secTable + rsrcIdx*40
		putU32(data[sh+8:], uint32(rawLen))
		putU32(data[sh+16:], sizeOfRaw)
		putU32(data[sh+20:], uint32(rawOffset))
		putU32(data[sh+36:], 0x40000040)
	}

	// 重新计算全部节的 SizeOfImage 最大值
	maxSizeImageEnd := 0
	for i := 0; i < numSec; i++ {
		sh := secTable + i*40
		vs := int(binary.LittleEndian.Uint32(data[sh+8:]))
		va := int(binary.LittleEndian.Uint32(data[sh+12:]))
		sr := int(binary.LittleEndian.Uint32(data[sh+16:]))
		end := va + vs
		if sr > vs {
			end = va + sr
		}
		if end > maxSizeImageEnd {
			maxSizeImageEnd = end
		}
	}
	putU32(data[optStart+56:], uint32(alignUp(maxSizeImageEnd, sectAlign))) // SizeOfImage
	putU32(data[optStart+64:], 0)                                           // CheckSum 置 0

	// Data Directory[2] = IMAGE_DIRECTORY_ENTRY_RESOURCE（位于 OptionalHeader 偏移 112 + 2*8 = 128）
	putU32(data[optStart+128:], uint32(rsrcVA))
	putU32(data[optStart+132:], uint32(rawLen))

	tmpPath := exePath + ".icon_tmp"
	if err := os.WriteFile(tmpPath, data, 0755); err != nil {
		return fmt.Errorf("写入临时 exe 失败: %w", err)
	}
	if err := replaceExeFile(tmpPath, exePath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("替换 exe 失败（请确认文件未被只读锁定）: %w", err)
	}
	return nil
}

// replaceExeFile 将写好的临时 exe 替换到目标位置。
// Windows 下正在运行（如资源管理器窗口尚未关闭）的 exe 禁止“覆盖式替换”，但允许“先改名挪开”：
// 因此当直接 os.Rename 失败时，先把旧 exe 改名到 .old 再让新文件落位，并对杀软扫描造成的瞬时占用做短重试。
// 旧 .old 若仍被运行中进程占用则保留（下次构建/注入时自动清理），不影响已运行进程也不影响新文件。
func replaceExeFile(tmpPath, exePath string) error {
	primaryOld := exePath + ".old"
	// 先尽力清理历史遗留的 .old（若未被占用则删除）
	_ = os.Remove(primaryOld)

	var lastErr error
	for attempt := 0; attempt < 6; attempt++ {
		if attempt > 0 {
			time.Sleep(120 * time.Millisecond)
			_ = os.Remove(primaryOld)
		}
		// 快路径：目标未运行时直接原子替换
		if err := os.Rename(tmpPath, exePath); err == nil {
			_ = os.Remove(primaryOld)
			return nil
		} else {
			lastErr = err
		}

		// 挑选本次挪开的备用位置（若 .old 被其它运行窗口占用则换带 pid 的唯一名）
		oldPath := primaryOld
		if _, err := os.Stat(oldPath); err == nil {
			oldPath = fmt.Sprintf("%s.%d.old", exePath, os.Getpid())
		}
		// 回退路径：先把现有 exe 挪到 .old，再把新文件改名落位
		if err := os.Rename(exePath, oldPath); err != nil {
			lastErr = err
			continue
		}
		if err := os.Rename(tmpPath, exePath); err != nil {
			// 回滚，确保原 exe 不会丢失
			_ = os.Rename(oldPath, exePath)
			lastErr = err
			continue
		}
		_ = os.Remove(oldPath) // 若仍被运行进程占用则暂时留下，下次运行自动清理
		return nil
	}
	return lastErr
}

func stringsTrimNul(b []byte) string {
	n := len(b)
	for n > 0 && b[n-1] == 0 {
		n--
	}
	return string(b[:n])
}

func putU16(b []byte, v uint16) { binary.LittleEndian.PutUint16(b, v) }
func putU32(b []byte, v uint32) { binary.LittleEndian.PutUint32(b, v) }
