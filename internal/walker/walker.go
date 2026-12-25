//go:build windows

// Package walker 提供多线程并行目录树遍历与删除引擎（无界 LIFO 队列 + 引用计数自底向上收尾）。
package walker

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf16"

	"fdel/internal/safety"
	"fdel/internal/winapi"
)

// Options 配置一次删除/统计任务的并发与行为参数。
type Options struct {
	Workers    int
	Engine     string                 // "ntrel"（默认，相对句柄删除）、"win32"、"posix"
	Retries    int                    // 遇到外部占用/瞬时冲突时的前台重试次数
	DryRun     bool                   // 只统计不删除
	OnProgress func(ProgressSnapshot) // 非 nil 时内部定时推送进度快照（约每 200ms 一次）
}

// DefaultWorkers 返回默认并发度（逻辑核数/2 限制在 [3, 8]，避免 NTFS 锁竞争）。
func DefaultWorkers() int {
	n := runtime.NumCPU() / 2
	if n < 3 {
		n = 3
	}
	if n > 8 {
		n = 8
	}
	return n
}

// ProgressSnapshot 是一次进度快照。
type ProgressSnapshot struct {
	Files      int64
	Dirs       int64
	Links      int64
	Bytes      int64
	CurrentDir string
}

// Stats 记录单棵目录树的统计结果（内部计数使用原子操作，跨 goroutine 汇总安全）。
type Stats struct {
	Files       int64
	Dirs        int64
	Links       int64
	Bytes       int64
	ErrCount    int64
	DirNotEmpty int64

	mu         sync.Mutex
	errSamples []string
	curDir     atomic.Value
}

func newStats() *Stats {
	s := &Stats{}
	s.curDir.Store("")
	return s
}

// Add 把另一份 Stats 原子累加到当前统计中。
func (s *Stats) Add(other *Stats) {
	if other == nil {
		return
	}
	atomic.AddInt64(&s.Files, atomic.LoadInt64(&other.Files))
	atomic.AddInt64(&s.Dirs, atomic.LoadInt64(&other.Dirs))
	atomic.AddInt64(&s.Links, atomic.LoadInt64(&other.Links))
	atomic.AddInt64(&s.Bytes, atomic.LoadInt64(&other.Bytes))
	atomic.AddInt64(&s.ErrCount, atomic.LoadInt64(&other.ErrCount))
	atomic.AddInt64(&s.DirNotEmpty, atomic.LoadInt64(&other.DirNotEmpty))
	s.mu.Lock()
	for _, e := range other.errSamples {
		if len(s.errSamples) < 500 {
			s.errSamples = append(s.errSamples, e)
		}
	}
	s.mu.Unlock()
}

// ErrSamples 返回已收集的未删除明细样本（最多 500 条）。
func (s *Stats) ErrSamples() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.errSamples))
	copy(out, s.errSamples)
	return out
}

func (s *Stats) recordErr(path string, err error) {
	atomic.AddInt64(&s.ErrCount, 1)
	s.mu.Lock()
	if len(s.errSamples) < 500 {
		s.errSamples = append(s.errSamples, path+" -> "+err.Error())
	}
	s.mu.Unlock()
}

// taskQueue 无界 LIFO 任务栈：push 永不阻塞，杜绝固定 worker 池在“边消费边生产”时的有界队列饥饿死锁。
type taskQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	stack  []*dirTask
	closed bool
}

func newTaskQueue() *taskQueue {
	q := &taskQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *taskQueue) push(t *dirTask) {
	q.mu.Lock()
	q.stack = append(q.stack, t)
	q.mu.Unlock()
	q.cond.Signal()
}

func (q *taskQueue) pop() (*dirTask, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.stack) == 0 {
		if q.closed {
			return nil, false
		}
		q.cond.Wait()
	}
	n := len(q.stack) - 1
	t := q.stack[n]
	q.stack[n] = nil
	q.stack = q.stack[:n]
	return t, true
}

func (q *taskQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.cond.Broadcast()
}

// dirTask 代表删除一个目录内容的任务。
// hDir 所有权规则：
//   - 根任务在进入 worker 前已打开 hDir；子任务初始 hDir 为 0，由自己的 processDir 相对父句柄打开。
//   - 父目录的 pending 在任何一个子任务完成 finishDir 之前始终 >= 1，因此子任务使用 t.parent.hDir 时父句柄必定未关闭。
//   - hDir 只在 finishDir 中当 d.pending 递减到 0（所有子任务均已完成、不再访问 d.hDir）时关闭。
type dirTask struct {
	path       string
	name       string // 子目录在父目录中的名称（仅用于相对父句柄打开）
	parent     *dirTask
	pending    int32
	hDir       syscall.Handle
	skipRemove bool // 发生链接替换/类型变化等特殊情况时，收尾阶段不再按路径删目录
}

type runState struct {
	q      *taskQueue
	active int32
	done   chan struct{}
}

func isTransient(err error) bool {
	return err == syscall.Errno(32) ||
		err == winapi.ErrAccessDenied ||
		err == syscall.ERROR_DIR_NOT_EMPTY ||
		err == syscall.Errno(995)
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (o *Options) retryDelay(attempt int) {
	if o.Retries < 10 {
		time.Sleep(time.Duration(3<<uint(minInt(attempt, 3))) * time.Millisecond)
		return
	}
	d := time.Duration(10<<uint(minInt(attempt, 4))) * time.Millisecond
	if d > 150*time.Millisecond {
		d = 150 * time.Millisecond
	}
	time.Sleep(d)
}

func (o *Options) removeLeafRetry(path string, attr uint32, s *Stats, sb *winapi.ScratchBuf) {
	for i := 0; ; i++ {
		err := winapi.RemoveLeaf(path, attr, o.Engine, sb)
		if err == nil {
			if attr&winapi.FileAttributeReparsePoint != 0 {
				atomic.AddInt64(&s.Links, 1)
			} else {
				atomic.AddInt64(&s.Files, 1)
			}
			return
		}
		if i >= o.Retries || !isTransient(err) {
			s.recordErr(path, err)
			return
		}
		o.retryDelay(i)
	}
}

func (o *Options) removeDirRetry(t *dirTask, s *Stats, sb *winapi.ScratchBuf) {
	for i := 0; ; i++ {
		err := winapi.RemoveDir(t.path, o.Engine, sb)
		if err == nil {
			atomic.AddInt64(&s.Dirs, 1)
			return
		}
		if i >= o.Retries {
			if err == syscall.ERROR_DIR_NOT_EMPTY {
				atomic.AddInt64(&s.DirNotEmpty, 1)
			} else {
				s.recordErr(t.path, err)
			}
			return
		}
		o.retryDelay(i)
	}
}

func (o *Options) removeRelDirRetry(parentH syscall.Handle, name, path string, s *Stats, sb *winapi.ScratchBuf) {
	for i := 0; ; i++ {
		// 相对仍打开的祖父【列表权限】句柄删除空目录自身：不受祖先路径改名/链接替换影响，且句柄内检查不跟随链接
		err := winapi.RemoveLeafRelative(parentH, name, winapi.FileAttributeDirectory, sb)
		if err == nil || winapi.IsNotFoundErr(err) {
			atomic.AddInt64(&s.Dirs, 1)
			return
		}
		if i >= o.Retries || !isTransient(err) {
			// 最后回退一次传统按路径 RemoveDirectory（对链接也只删链接本身），仍失败才如实记录
			if ferr := winapi.RemoveDir(path, "win32", sb); ferr == nil || winapi.IsNotFoundErr(ferr) {
				atomic.AddInt64(&s.Dirs, 1)
				return
			}
			if err == syscall.ERROR_DIR_NOT_EMPTY {
				atomic.AddInt64(&s.DirNotEmpty, 1)
			} else {
				s.recordErr(path, err)
			}
			return
		}
		o.retryDelay(i)
	}
}

func (o *Options) finishDir(t *dirTask, s *Stats, sb *winapi.ScratchBuf) {
	for d := t; d != nil; d = d.parent {
		if atomic.AddInt32(&d.pending, -1) != 0 {
			break
		}
		// d.pending == 0：所有子任务已完成且不再访问 d.hDir。先关闭 d 自己的列表句柄，再删除 d 空目录。
		if d.hDir != 0 {
			syscall.CloseHandle(d.hDir)
			d.hDir = 0
		}
		if !d.skipRemove && !o.DryRun {
			if o.Engine == "ntrel" && d.parent != nil && d.parent.hDir != 0 {
				// 相对仍打开的父列表句柄删除 d（父句柄无 DELETE 权限，不会阻塞子目录删除）
				o.removeRelDirRetry(d.parent.hDir, d.name, d.path, s, sb)
			} else {
				// 根目录或回退分支：此时目录内容已全部清空，按路径删除空目录（遇链接也只删链接不跟随）
				o.removeDirRetry(d, s, sb)
			}
		}
	}
}

func (o *Options) removeLeafRelRetry(hDir syscall.Handle, parentPath, name string, attr uint32, s *Stats, sb *winapi.ScratchBuf) {
	for i := 0; ; i++ {
		err := winapi.RemoveLeafRelative(hDir, name, attr, sb)
		if err == nil {
			if attr&winapi.FileAttributeReparsePoint != 0 {
				atomic.AddInt64(&s.Links, 1)
			} else {
				atomic.AddInt64(&s.Files, 1)
			}
			return
		}
		if i >= o.Retries || !isTransient(err) {
			childPath := parentPath + `\` + name
			// 按路径兜底删除前重读实时属性，若已被替换为链接则按链接处理（RemoveLeaf 对链接只删链接本身不跟随）
			curAttr := attr
			if realAttr, aerr := winapi.GetFileAttributes(childPath); aerr == nil {
				curAttr = realAttr
			}
			if ferr := winapi.RemoveLeaf(childPath, curAttr, "win32", sb); ferr == nil || winapi.IsNotFoundErr(ferr) {
				if curAttr&winapi.FileAttributeReparsePoint != 0 {
					atomic.AddInt64(&s.Links, 1)
				} else {
					atomic.AddInt64(&s.Files, 1)
				}
				return
			}
			s.recordErr(childPath, err)
			return
		}
		o.retryDelay(i)
	}
}

// openDirTaskHandle 为子任务打开并校验目录句柄。返回 true 表示确认为普通目录可正常遍历删除。
// 若句柄打开失败、或排队期间被替换成了链接/普通文件，均安全处理并返回 false（同时设置 skipRemove 防止二次按路径删）。
func (o *Options) openDirTaskHandle(t *dirTask, s *Stats, sb *winapi.ScratchBuf) bool {
	if t.hDir == 0 {
		h, err := winapi.OpenRelativeAnyType(t.parent.hDir, t.name, sb)
		if err != nil {
			s.recordErr(t.path, fmt.Errorf("相对父句柄打开子目录失败: %w", err))
			t.skipRemove = true
			return false
		}
		t.hDir = h
	}

	attr, err := winapi.GetHandleAttributes(t.hDir)
	if err != nil {
		s.recordErr(t.path, fmt.Errorf("读取句柄属性失败: %w", err))
		syscall.CloseHandle(t.hDir)
		t.hDir = 0
		t.skipRemove = true
		return false
	}

	// 排队窗口内被替换成了链接/Junction：绝不跟随进入目标目录，安全跳过并告警
	if attr&winapi.FileAttributeReparsePoint != 0 {
		s.recordErr(t.path, fmt.Errorf("安全拦截：子目录在遍历期间被替换为链接/Junction，已拒绝跟随并保留该链接"))
		syscall.CloseHandle(t.hDir)
		t.hDir = 0
		t.skipRemove = true
		return false
	}

	// 排队窗口内被替换成了普通文件：相对父列表句柄直接删除该文件本身
	if attr&winapi.FileAttributeDirectory == 0 {
		syscall.CloseHandle(t.hDir)
		t.hDir = 0
		t.skipRemove = true
		err := winapi.RemoveLeafRelative(t.parent.hDir, t.name, attr, sb)
		if err == nil || winapi.IsNotFoundErr(err) {
			atomic.AddInt64(&s.Files, 1)
		} else {
			s.recordErr(t.path, err)
		}
		return false
	}

	return true
}

func (o *Options) processDir(t *dirTask, st *runState, s *Stats, sb *winapi.ScratchBuf) {
	if o.OnProgress != nil {
		s.curDir.Store(strings.TrimPrefix(t.path, `\\?\`))
	}

	enqueueSubdir := func(childPath, name string) {
		if o.DryRun {
			atomic.AddInt64(&s.Dirs, 1)
		}
		atomic.AddInt32(&t.pending, 1)
		atomic.AddInt32(&st.active, 1)
		st.q.push(&dirTask{path: childPath, name: name, parent: t, pending: 1})
	}

	var enErr error
	if o.Engine == "ntrel" && !o.DryRun {
		if o.openDirTaskHandle(t, s, sb) {
			// 句柄级遍历：全程只使用已打开的 t.hDir，绝不按路径字符串重解析祖先目录
			enErr = winapi.ForEachEntryRel(t.hDir, sb, func(name string, attr uint32, size uint64) bool {
				isLink := attr&winapi.FileAttributeReparsePoint != 0
				isDir := attr&winapi.FileAttributeDirectory != 0
				if isDir && !isLink {
					enqueueSubdir(t.path+`\`+name, name)
					return true
				}
				if !isLink {
					atomic.AddInt64(&s.Bytes, int64(size))
				}
				o.removeLeafRelRetry(t.hDir, t.path, name, attr, s, sb)
				return true
			})
		}
	} else {
		enErr = winapi.ForEachEntry(t.path, func(name string, attr uint32, size uint64) bool {
			return o.processLeafFullPath(t, enqueueSubdir, name, attr, size, s, sb)
		})
	}

	if enErr != nil {
		s.recordErr(t.path, enErr)
	}
	o.finishDir(t, s, sb)

	if atomic.AddInt32(&st.active, -1) == 0 {
		st.q.close()
		close(st.done)
	}
}

func (o *Options) processLeafFullPath(t *dirTask, enqueueSubdir func(string, string), name string, attr uint32, size uint64, s *Stats, sb *winapi.ScratchBuf) bool {
	isLink := attr&winapi.FileAttributeReparsePoint != 0
	isDir := attr&winapi.FileAttributeDirectory != 0
	childPath := t.path + `\` + name
	if isDir && !isLink {
		enqueueSubdir(childPath, name)
		return true
	}
	if !isLink {
		atomic.AddInt64(&s.Bytes, int64(size))
	}
	if !o.DryRun {
		o.removeLeafRetry(childPath, attr, s, sb)
	} else if isLink {
		atomic.AddInt64(&s.Links, 1)
	} else {
		atomic.AddInt64(&s.Files, 1)
	}
	return true
}

// DeleteSingleRoot 处理单个目标（目录、普通文件、符号链接/Junction）。
func DeleteSingleRoot(targetExt string, opt Options) (bool, *Stats) {
	s := newStats()

	// 默认 ntrel 引擎：根目录以【仅列表权限 + OPEN_REPARSE_POINT】打开一次句柄，读句柄真实属性后直接用该句柄遍历（父目录链接替换不影响根句柄）。
	if opt.Engine == "ntrel" && !opt.DryRun {
		sb := winapi.NewScratch()
		hRoot, err := winapi.OpenRootHandleNoFollow(targetExt, sb)
		if err != nil {
			if winapi.IsNotFoundErr(err) {
				return true, s
			}
			// 若是普通文件（非目录打开失败），直接按普通文件删除（不跟随链接）
			if ferr := winapi.RemoveLeaf(targetExt, 0, "win32", sb); ferr == nil || winapi.IsNotFoundErr(ferr) {
				atomic.AddInt64(&s.Files, 1)
				return true, s
			}
			s.recordErr(targetExt, err)
			return false, s
		}
		attr, err := winapi.GetHandleAttributes(hRoot)
		if err != nil {
			syscall.CloseHandle(hRoot)
			s.recordErr(targetExt, err)
			return false, s
		}

		// 根目标是链接或普通文件（非普通目录）：关闭列表句柄后走叶子删除（链接只删链接本身，普通文件含只读处理）
		if attr&winapi.FileAttributeReparsePoint != 0 || attr&winapi.FileAttributeDirectory == 0 {
			syscall.CloseHandle(hRoot)
			derr := winapi.RemoveLeaf(targetExt, attr, "win32", sb)
			if derr != nil {
				s.recordErr(targetExt, derr)
				return false, s
			}
			if attr&winapi.FileAttributeReparsePoint != 0 {
				atomic.AddInt64(&s.Links, 1)
			} else {
				atomic.AddInt64(&s.Files, 1)
			}
			return true, s
		}

		// 真实目录：使用已打开的列表权限句柄 hRoot 启动并行遍历（根 hRoot 在所有子任务收尾完成前不关闭，防止外部改名根路径影响遍历）
		return runParallelTree(&dirTask{path: targetExt, hDir: hRoot, pending: 1}, opt, s)
	}

	// win32 / posix / dryRun：按属性判断后走对应路径
	attr, err := winapi.GetFileAttributes(targetExt)
	if err != nil {
		if winapi.IsNotFoundErr(err) {
			return true, s
		}
		s.recordErr(targetExt, err)
		return false, s
	}

	if attr&winapi.FileAttributeReparsePoint != 0 {
		before := atomic.LoadInt64(&s.ErrCount)
		if opt.DryRun {
			atomic.AddInt64(&s.Links, 1)
		} else {
			opt.removeLeafRetry(targetExt, attr, s, winapi.NewScratch())
		}
		return atomic.LoadInt64(&s.ErrCount) == before, s
	}
	if attr&winapi.FileAttributeDirectory == 0 {
		before := atomic.LoadInt64(&s.ErrCount)
		if opt.DryRun {
			atomic.AddInt64(&s.Files, 1)
		} else {
			opt.removeLeafRetry(targetExt, attr, s, winapi.NewScratch())
		}
		return atomic.LoadInt64(&s.ErrCount) == before, s
	}

	return runParallelTree(&dirTask{path: targetExt, pending: 1}, opt, s)
}

func runParallelTree(rootTask *dirTask, opt Options, s *Stats) (bool, *Stats) {
	var stopProg func()
	if opt.OnProgress != nil {
		stopCh := make(chan struct{})
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			ticker := time.NewTicker(200 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopCh:
					return
				case <-ticker.C:
					cur, _ := s.curDir.Load().(string)
					opt.OnProgress(ProgressSnapshot{
						Files:      atomic.LoadInt64(&s.Files),
						Dirs:       atomic.LoadInt64(&s.Dirs),
						Links:      atomic.LoadInt64(&s.Links),
						Bytes:      atomic.LoadInt64(&s.Bytes),
						CurrentDir: cur,
					})
				}
			}
		}()
		stopProg = func() {
			close(stopCh)
			<-finished
		}
	}

	st := &runState{q: newTaskQueue(), active: 1, done: make(chan struct{})}
	workers := opt.Workers
	if workers < 1 {
		workers = 1
	}

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			sb := winapi.NewScratch()
			for {
				t, ok := st.q.pop()
				if !ok {
					return
				}
				opt.processDir(t, st, s, sb)
			}
		}()
	}
	st.q.push(rootTask)

	<-st.done
	wg.Wait()
	if stopProg != nil {
		stopProg()
	}

	return atomic.LoadInt64(&s.ErrCount) == 0 && atomic.LoadInt64(&s.DirNotEmpty) == 0, s
}

// NextTrashPath 生成同级目录下的临时改名目录路径（格式 .fdel-trash-<原目录名>-<pid>-<序号>）。
// 目录名中包含原目录名方便辨认，严格满足 IsOurTrashName 校验；同目录改名保证同卷原子操作。
func NextTrashPath(targetAbs string, pid, seq int) string {
	parent := filepath.Dir(targetAbs)
	label := SanitizeTrashLabel(filepath.Base(targetAbs))
	for k := 0; k < 10000; k++ {
		name := fmt.Sprintf(".fdel-trash-%s-%d-%d", label, pid, seq*10000+k)
		p := filepath.Join(parent, name)
		ext, err := winapi.ToExtendedPath(p)
		if err != nil {
			continue
		}
		if _, err := winapi.GetFileAttributes(ext); winapi.IsNotFoundErr(err) {
			return p
		}
	}
	// 兜底同样保持“原名段 + 两段纯数字”格式，兼容 IsOurTrashName 与后台清理校验
	for k := 0; k < 1000; k++ {
		name := fmt.Sprintf(".fdel-trash-%s-%d-%d", label, pid, time.Now().UnixNano()%1000000000+int64(k))
		p := filepath.Join(parent, name)
		ext, err := winapi.ToExtendedPath(p)
		if err == nil {
			if _, err := winapi.GetFileAttributes(ext); winapi.IsNotFoundErr(err) {
				return p
			}
		}
	}
	return filepath.Join(parent, fmt.Sprintf(".fdel-trash-%s-%d-%d", label, pid, time.Now().UnixNano()%1000000000))
}

// SanitizeTrashLabel 把原目录名清洗为适合嵌入临时目录名的标签：
// 替换 Windows 非法字符、去掉首尾点与空格、按 UTF-16 码元数截断（最多 60 码元），
// 避免原目录名过长（如 200 字符）导致拼接后超过单路径组件 255 字符上限而使改名失败。
func SanitizeTrashLabel(name string) string {
	name = filepath.Base(name)
	var b strings.Builder
	for _, r := range name {
		switch {
		case r < 32:
			b.WriteByte('_')
		case strings.ContainsRune(`\/:*?"<>|`, r):
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	label := strings.Trim(b.String(), ". ")
	u16 := utf16.Encode([]rune(label))
	if len(u16) > 60 {
		label = string(utf16.Decode(u16[:60]))
	}
	label = strings.Trim(label, ". ")
	if label == "" {
		return "dir"
	}
	return label
}

// CollectStaleTrash 清理同级目录下以前残留的 .fdel-trash-<原目录名>-<pid>-<序号> 目录（严格校验名称与黑名单）。
func CollectStaleTrash(targetAbs string, opt Options) ([]string, *Stats) {
	total := newStats()
	if opt.DryRun {
		// dry-run 只统计，不清理也不返回“已清理”列表，避免主程序打出误导性的“已顺手清理”日志
		return nil, total
	}
	var cleaned []string
	parent := filepath.Dir(targetAbs)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return cleaned, total
	}
	for _, e := range entries {
		if !safety.IsOurTrashName(e.Name()) {
			continue
		}
		p := filepath.Join(parent, e.Name())
		if _, serr := safety.CheckTrashTarget(p); serr != nil {
			continue
		}
		ext, err := winapi.ToExtendedPath(p)
		if err != nil {
			continue
		}
		_, st := DeleteSingleRoot(ext, opt)
		total.Add(st)
		cleaned = append(cleaned, p)
	}
	return cleaned, total
}
