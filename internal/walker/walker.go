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

	"fdel/internal/safety"
	"fdel/internal/winapi"
)

// Options 配置一次删除/统计任务的并发与行为参数。
type Options struct {
	Workers    int
	Engine     string // "ntrel"（默认，相对句柄删除）、"win32"、"posix"
	Retries    int    // 遇到外部占用/瞬时冲突时的前台重试次数
	DryRun     bool   // 只统计不删除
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
	CurrentDir string // 去掉 \\?\ 前缀的当前处理目录路径
}

// Stats 记录单棵目录树的统计结果（内部计数使用原子操作，跨 goroutine 汇总安全）。
type Stats struct {
	Files      int64 // 删除（或 dry-run 统计）的普通文件数
	Dirs       int64 // 删除的目录数（dry-run 模式下为发现的子目录数）
	Links      int64 // 删除的符号链接 / Junction 数
	Bytes      int64 // 文件总逻辑大小（字节）
	ErrCount   int64 // 真正未能删除的“文件/链接”数量
	DirNotEmpty int64 // 因内部仍有未删文件而留下的目录数（不重复计为文件失败）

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

// dirTask 代表删除一个目录内容的任务；pending 引用计数保证只有所有文件和子目录都移除后才删自己。
type dirTask struct {
	path    string
	parent  *dirTask
	pending int32
}

type runState struct {
	q      *taskQueue
	active int32
	done   chan struct{}
}

func isTransient(err error) bool {
	return err == syscall.Errno(32) || // ERROR_SHARING_VIOLATION
		err == winapi.ErrAccessDenied ||
		err == syscall.ERROR_DIR_NOT_EMPTY ||
		err == syscall.Errno(995) // ERROR_OPERATION_ABORTED
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (o *Options) retryDelay(attempt int) {
	if o.Retries < 10 {
		d := time.Duration(3<<uint(minInt(attempt, 3))) * time.Millisecond // 3, 6, 12, 24ms
		time.Sleep(d)
		return
	}
	// 后台清理模式（Retries >= 10）更耐心：10~150ms 退避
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

func (o *Options) finishDir(t *dirTask, s *Stats, sb *winapi.ScratchBuf) {
	for d := t; d != nil; d = d.parent {
		if atomic.AddInt32(&d.pending, -1) != 0 {
			break
		}
		if !o.DryRun {
			o.removeDirRetry(d, s, sb)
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
			// 懒拼接全路径：只在失败兜底/记日志分支拼接
			childPath := parentPath + `\` + name
			if ferr := winapi.RemoveLeaf(childPath, attr, "win32", sb); ferr == nil || winapi.IsNotFoundErr(ferr) {
				if attr&winapi.FileAttributeReparsePoint != 0 {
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

func (o *Options) processDir(t *dirTask, st *runState, s *Stats, sb *winapi.ScratchBuf) {
	if o.OnProgress != nil {
		s.curDir.Store(strings.TrimPrefix(t.path, `\\?\`))
	}

	enqueueSubdir := func(childPath string) {
		if o.DryRun {
			atomic.AddInt64(&s.Dirs, 1)
		}
		// 顺序铁律：先加父 pending 与全局 active 再 push
		atomic.AddInt32(&t.pending, 1)
		atomic.AddInt32(&st.active, 1)
		st.q.push(&dirTask{path: childPath, parent: t, pending: 1})
	}

	var enErr error
	if o.Engine == "ntrel" && !o.DryRun {
		if hd, err := winapi.OpenDirForRelative(t.path, sb); err == nil {
			defer syscall.CloseHandle(hd)
			// 枚举和删除在同一个 hDir 句柄上完成，全程不拼接全路径
			enErr = winapi.ForEachEntryRel(hd, sb, func(name string, attr uint32, size uint64) bool {
				isLink := attr&winapi.FileAttributeReparsePoint != 0
				isDir := attr&winapi.FileAttributeDirectory != 0
				if isDir && !isLink {
					enqueueSubdir(t.path + `\` + name)
					return true
				}
				if !isLink {
					atomic.AddInt64(&s.Bytes, int64(size))
				}
				o.removeLeafRelRetry(hd, t.path, name, attr, s, sb)
				return true
			})
		} else {
			enErr = winapi.ForEachEntry(t.path, func(name string, attr uint32, size uint64) bool {
				return o.processLeafFullPath(t, enqueueSubdir, name, attr, size, s, sb)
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

func (o *Options) processLeafFullPath(t *dirTask, enqueueSubdir func(string), name string, attr uint32, size uint64, s *Stats, sb *winapi.ScratchBuf) bool {
	isLink := attr&winapi.FileAttributeReparsePoint != 0
	isDir := attr&winapi.FileAttributeDirectory != 0
	childPath := t.path + `\` + name
	if isDir && !isLink {
		enqueueSubdir(childPath)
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
// targetExt 应为带 \\?\ 前缀的扩展路径（通过 winapi.ToExtendedPath 转换）。
// 返回 (是否完全删除成功, 统计结果)。如果 opt.OnProgress 非 nil，内部定时调用它推送进度，返回前停止并回收推送 goroutine。
func DeleteSingleRoot(targetExt string, opt Options) (bool, *Stats) {
	s := newStats()
	attr, err := winapi.GetFileAttributes(targetExt)
	if err != nil {
		if winapi.IsNotFoundErr(err) {
			return true, s // 本来就不存在视为成功
		}
		s.recordErr(targetExt, err)
		return false, s
	}

	// 根目标本身是链接：只删链接本身，绝不进入遍历！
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

	// 真实目录：可选启动进度快照推送 goroutine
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
	st.q.push(&dirTask{path: targetExt, pending: 1})

	<-st.done
	wg.Wait()
	if stopProg != nil {
		stopProg()
	}

	return atomic.LoadInt64(&s.ErrCount) == 0 && atomic.LoadInt64(&s.DirNotEmpty) == 0, s
}

// NextTrashPath 生成同级目录下的临时垃圾目录名（同卷，保证 rename 是原子 MFT 操作）。
func NextTrashPath(targetAbs string, pid, seq int) string {
	parent := filepath.Dir(targetAbs)
	for k := 0; k < 1000; k++ {
		name := fmt.Sprintf(".fdel-trash-%d-%d", pid, seq*1000+k)
		p := filepath.Join(parent, name)
		ext, err := winapi.ToExtendedPath(p)
		if err != nil {
			continue
		}
		if _, err := winapi.GetFileAttributes(ext); winapi.IsNotFoundErr(err) {
			return p
		}
	}
	return filepath.Join(parent, fmt.Sprintf(".fdel-trash-%d-%d-%d", pid, seq, time.Now().UnixNano()))
}

// CollectStaleTrash 清理同级目录下以前残留的 .fdel-trash-<pid>-<seq> 目录。
// 返回本次清理的目录路径列表与累计统计，由调用方负责写日志。
func CollectStaleTrash(targetAbs string, opt Options) ([]string, *Stats) {
	total := newStats()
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
