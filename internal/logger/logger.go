//go:build windows

// Package logger 提供常驻审计日志：默认写持久目录、实时追加落盘、多进程安全追加、超量自动轮转。
package logger

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const logMaxBytesBeforeRotate = 10 * 1024 * 1024 // 超过 10MB 在下次启动时轮转为 .old

// Logger 是一个并发安全的审计日志写入器（角色如 "主程序" / "后台清理"）。
type Logger struct {
	path string
	role string
	pid  int
	mu   sync.Mutex
}

// defaultLogFile 返回默认持久日志路径（不用 Temp，避免存储感知/清理软件误删）：
// 优先 exe 同目录 logs\fdel.log；若 exe 目录不可写自动回退 %LOCALAPPDATA%\fdel\logs\fdel.log。
func defaultLogFile() string {
	var candidates []string
	if exe, err := os.Executable(); err == nil && exe != "" {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "logs", "fdel.log"))
	}
	if la := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); la != "" {
		candidates = append(candidates, filepath.Join(la, "fdel", "logs", "fdel.log"))
	}
	candidates = append(candidates, filepath.Join(os.TempDir(), "fdel-logs", "fdel.log"))

	for _, cand := range candidates {
		if err := os.MkdirAll(filepath.Dir(cand), 0755); err != nil {
			continue
		}
		f, err := os.OpenFile(cand, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		if err == nil {
			_ = f.Close()
			if abs, aerr := filepath.Abs(cand); aerr == nil {
				return abs
			}
			return cand
		}
	}
	return filepath.Join(os.TempDir(), "fdel-logs", "fdel.log")
}

// ResolveLogPath 计算日志路径：-l/--log-file 参数 > 环境变量 FDEL_LOG_FILE > 默认持久目录。
func ResolveLogPath(flagPath string) string {
	p := strings.TrimSpace(flagPath)
	if p == "" {
		p = strings.TrimSpace(os.Getenv("FDEL_LOG_FILE"))
	}
	if p == "" {
		return defaultLogFile()
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	return p
}

func New(path, role string) *Logger {
	l := &Logger{path: path, role: role, pid: os.Getpid()}
	l.rotateIfNeeded()
	return l
}

func (l *Logger) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}

func (l *Logger) rotateIfNeeded() {
	l.mu.Lock()
	defer l.mu.Unlock()
	st, err := os.Stat(l.path)
	if err != nil || st.Size() <= logMaxBytesBeforeRotate {
		return
	}
	// 只轮转确实像本工具日志的文件，避免把 -l 指向的任意大文件改名为 .old 并删除既有 .old（数据破坏副作用）
	if !looksLikeFdelLog(l.path) {
		return
	}
	oldPath := l.path + ".old"
	_ = os.Remove(oldPath)
	_ = os.Rename(l.path, oldPath)
}

// looksLikeFdelLog 通过文件头判断是否为本工具写入的审计日志（可选 UTF-8 BOM + "[YYYY-MM-DD HH:MM:SS..."）。
func looksLikeFdelLog(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 32)
	n, _ := f.Read(buf)
	b := buf[:n]
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		b = b[3:]
	}
	return len(b) >= 12 && b[0] == '[' && b[5] == '-' && b[8] == '-' && b[11] == ' '
}

// Event 立即把一条审计记录追加写盘（多行文本每行加时间戳/角色/PID 前缀）。
// 日志写入失败静默降级，绝不影响主流程删除。
func (l *Logger) Event(level, format string, a ...interface{}) {
	if l == nil || l.path == "" {
		return
	}
	msg := fmt.Sprintf(format, a...)

	l.mu.Lock()
	defer l.mu.Unlock()

	if dir := filepath.Dir(l.path); dir != "." && dir != "" {
		_ = os.MkdirAll(dir, 0755)
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		return
	}
	defer f.Close()

	if st, err := f.Stat(); err == nil && st.Size() == 0 {
		_, _ = f.Write([]byte{0xEF, 0xBB, 0xBF}) // UTF-8 BOM
	}

	ts := time.Now().Format("2006-01-02 15:04:05.000")
	prefix := fmt.Sprintf("[%s] [%s] [pid=%d] [%s] ", ts, l.role, l.pid, level)
	lines := strings.Split(strings.TrimRight(msg, "\n"), "\n")
	var sb strings.Builder
	sb.Grow(len(msg) + len(prefix)*len(lines) + len(lines)*2)
	for _, ln := range lines {
		sb.WriteString(prefix)
		sb.WriteString(ln)
		sb.WriteString("\r\n")
	}
	_, _ = f.WriteString(sb.String())
}
