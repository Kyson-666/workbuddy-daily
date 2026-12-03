package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 日志文件落盘：容器日志（stdout）之外，再双写一份到数据目录，按天切割。
//
// 背景：NAS 上排查 DuMate 登录/掉线只能靠 docker logs，容器一重建日志就没了，
// 用户明确要求「目录里面能看到日志文件」。这里保持 logf 用法不变——
// 所有已有点位（启动横幅、签到结果、保活、登录握手）自动双写，无需逐个改调用方。
//
// 设计约束：
//   - 只按天切割、不按大小轮转：签到类应用一天就几十行，按天足够，文件名也更好认。
//   - 日期按 TZ（默认 Asia/Shanghai）计算，与定时签到同一套时区。
//   - 写文件失败绝不影响主流程：stdout 仍是权威出口，文件侧失败静默降级。
//   - 同一进程内只有一个 dailyLogWriter（log 包是全局单例），用锁保护。
const (
	logFilePrefix = "checkin-"
	logFileSuffix = ".log"
	logFileLayout = "2006-01-02"
)

// dailyLogWriter 实现 io.Writer：同一天 append 到同一文件，跨天自动关旧开新，
// 并在「开新文件」时清理超过保留天数的旧日志。
type dailyLogWriter struct {
	mu       sync.Mutex
	dir      string
	loc      *time.Location
	keepDays int

	clock    func() time.Time // 默认 time.Now，测试可注入
	fileName string           // 当前打开的文件名（不含目录）
	file     *os.File
	closed   bool // Close 之后不再重开文件（写路径降级为只 stdout）
}

// newDailyLogWriter 建目录并立即打开当天的日志文件（追加模式，重启不清空）。
func newDailyLogWriter(dir string, loc *time.Location, keepDays int) (*dailyLogWriter, error) {
	return newDailyLogWriterWithClock(dir, loc, keepDays, time.Now)
}

// newDailyLogWriterWithClock 同上，但时钟可注入：清理/切割测试必须用固定日期，
// 否则用例会随「今天」漂移（曾因跨天导致断言失败）。
func newDailyLogWriterWithClock(dir string, loc *time.Location, keepDays int, clock func() time.Time) (*dailyLogWriter, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("日志目录为空")
	}
	if loc == nil {
		loc = time.Local
	}
	if keepDays < 0 {
		keepDays = 0
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("创建日志目录失败: %w", err)
	}
	if clock == nil {
		clock = time.Now
	}
	w := &dailyLogWriter{dir: dir, loc: loc, keepDays: keepDays, clock: clock}
	now := w.clock().In(loc)
	if err := w.rotateLocked(now); err != nil {
		return nil, err
	}
	w.cleanupLocked(now)
	return w, nil
}

// CurrentFile 当前日志文件的完整路径（用于启动横幅展示）。
func (w *dailyLogWriter) CurrentFile() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fileName == "" {
		return ""
	}
	return filepath.Join(w.dir, w.fileName)
}

// Close 关闭当前文件；之后再 Write 只写 stdout 侧（MultiWriter 的另一路仍在）。
func (w *dailyLogWriter) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}
}

func (w *dailyLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return len(p), nil
	}
	now := w.clock().In(w.loc)
	// 跨天先换文件；换文件失败时保留旧句柄继续写，绝不丢 stdout 之外的日志以外的流程。
	_ = w.rotateLocked(now)
	if w.file != nil {
		_, _ = w.file.Write(p)
	}
	return len(p), nil
}

// rotateLocked 日期变了就关旧开新。先开新的再关旧的：新文件开失败时旧句柄还能继续写。
func (w *dailyLogWriter) rotateLocked(now time.Time) error {
	name := logFilePrefix + now.Format(logFileLayout) + logFileSuffix
	if w.file != nil && name == w.fileName {
		return nil
	}
	if w.closed {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(w.dir, name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("打开日志文件失败: %w", err)
	}
	old := w.file
	w.file, w.fileName = f, name
	if old != nil {
		_ = old.Close()
	}
	w.cleanupLocked(now)
	return nil
}

// cleanupLocked 删掉超过保留天数的旧日志；keepDays<=0 表示不清理（全部保留）。
func (w *dailyLogWriter) cleanupLocked(now time.Time) {
	if w.keepDays <= 0 {
		return
	}
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		return
	}
	// 文件名里的日期是「日历日」，parseLogFileDay 按 UTC 解析；
	// 这里也用 UTC 构造 cutoff，避免非 UTC 时区（如 UTC-5）下保留窗口差一天。
	// now 已换算到 w.loc，Year/Month/Day 取的就是本地日历日。
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	cutoff := today.AddDate(0, 0, -(w.keepDays - 1))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		day, ok := parseLogFileDay(e.Name())
		if !ok || !day.Before(cutoff) {
			continue
		}
		_ = os.Remove(filepath.Join(w.dir, e.Name()))
	}
}

// parseLogFileDay 从 checkin-YYYY-MM-DD.log 解析出日期；不是本类文件返回 false。
func parseLogFileDay(name string) (time.Time, bool) {
	if !strings.HasPrefix(name, logFilePrefix) || !strings.HasSuffix(name, logFileSuffix) {
		return time.Time{}, false
	}
	mid := strings.TrimSuffix(strings.TrimPrefix(name, logFilePrefix), logFileSuffix)
	day, err := time.ParseInLocation(logFileLayout, mid, time.UTC)
	if err != nil {
		return time.Time{}, false
	}
	return day, true
}

// setupFileLogging 把默认 logger 接到 stdout + 按天切割的日志文件上（双写）。
// 返回当前日志文件路径与关闭函数；任何失败都只降级为「仅 stdout」并返回错误，
// 由调用方决定是否在启动日志里提示——绝不阻断启动。
func setupFileLogging(dir string, loc *time.Location, keepDays int) (string, func(), error) {
	w, err := newDailyLogWriter(dir, loc, keepDays)
	if err != nil {
		return "", nil, err
	}
	log.SetOutput(io.MultiWriter(os.Stdout, w))
	return w.CurrentFile(), w.Close, nil
}