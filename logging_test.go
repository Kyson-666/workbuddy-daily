package main

import (
	"encoding/base64"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testClock 可推进的时钟，用于按天切割与清理的确定性测试。
type testClock struct{ t time.Time }

func (c *testClock) now() time.Time { return c.t }

func (c *testClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func fixedClock(at time.Time) *testClock { return &testClock{t: at} }

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s: %v", path, err)
	}
	return string(b)
}

func TestDailyLogWriterCreatesTodayFile(t *testing.T) {
	dir := t.TempDir()
	day := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	w, err := newDailyLogWriter(dir, time.UTC, 14)
	if err != nil {
		t.Fatalf("newDailyLogWriter: %v", err)
	}
	defer w.Close()
	w.clock = func() time.Time { return day }

	if n, err := w.Write([]byte("第一行\n")); err != nil || n != len("第一行\n") {
		t.Fatalf("Write 返回 %d, %v", n, err)
	}
	w.Write([]byte("第二行\n"))

	want := filepath.Join(dir, "checkin-2026-11-30.log")
	if got := w.CurrentFile(); got != want {
		t.Fatalf("CurrentFile = %q, 期望 %q", got, want)
	}
	if body := readFile(t, want); !strings.Contains(body, "第一行") || !strings.Contains(body, "第二行") {
		t.Fatalf("日志内容不对: %q", body)
	}
}

func TestDailyLogWriterRotatesAcrossDays(t *testing.T) {
	dir := t.TempDir()
	clock := fixedClock(time.Date(2026, 11, 30, 23, 59, 0, 0, time.UTC))
	w, err := newDailyLogWriter(dir, time.UTC, 14)
	if err != nil {
		t.Fatalf("newDailyLogWriter: %v", err)
	}
	defer w.Close()
	w.clock = clock.now

	w.Write([]byte("三十号\n"))
	clock.advance(2 * time.Minute) // 跨过午夜进入 12-01
	w.Write([]byte("一号\n"))

	d30 := filepath.Join(dir, "checkin-2026-11-30.log")
	d01 := filepath.Join(dir, "checkin-2026-12-01.log")
	if body := readFile(t, d30); strings.Contains(body, "一号") {
		t.Fatalf("三十号文件混进了一号内容: %q", body)
	}
	if body := readFile(t, d01); !strings.Contains(body, "一号") || strings.Contains(body, "三十号") {
		t.Fatalf("一号文件内容不对: %q", body)
	}
}

func TestDailyLogWriterWriteAfterCloseDoesNotPanic(t *testing.T) {
	dir := t.TempDir()
	w, err := newDailyLogWriter(dir, time.UTC, 14)
	if err != nil {
		t.Fatalf("newDailyLogWriter: %v", err)
	}
	w.Write([]byte("关闭之前\n"))
	path := w.CurrentFile()
	before := readFile(t, path)
	infoBefore, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	w.Close()
	// 关掉文件后 Write 仍要返回成功（stdout 侧照写），不能 panic 也不能报错；
	// 且不允许偷偷重开文件——Windows 上残留句柄会让测试目录都删不掉。
	if n, err := w.Write([]byte("关闭之后\n")); err != nil || n != len("关闭之后\n") {
		t.Fatalf("关闭后 Write 返回 %d, %v", n, err)
	}
	infoAfter, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if infoAfter.Size() != infoBefore.Size() || readFile(t, path) != before {
		t.Fatalf("关闭后文件不应再增长:\n前 %q\n后 %q", before, readFile(t, path))
	}
}

func TestDailyLogWriterCleanupByKeepDays(t *testing.T) {
	dir := t.TempDir()
	day := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)

	// 预置文件：keepDays=14 → 保留 2026-11-17 ~ 11-30，删 11-16 及更早。
	mk := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{
		"checkin-2026-01-01.log", // 太旧，删
		"checkin-2026-11-16.log", // 刚好在保留窗口外一天，删
		"checkin-2026-11-17.log", // 窗口边界（含今天共 14 天），留
		"checkin-2026-11-29.log", // 留
		"checkin-not-a-date.log", // 解析不出日期，留
		"checkin-2026-11-30.txt", // 后缀不对，留
		"other.txt",              // 不是日志，留
	} {
		mk(name)
	}
	if err := os.MkdirAll(filepath.Join(dir, "checkin-2020-01-01.log"), 0o755); err != nil {
		t.Fatal(err)
	}

	w, err := newDailyLogWriterWithClock(dir, time.UTC, 14, func() time.Time { return day })
	if err != nil {
		t.Fatalf("newDailyLogWriter: %v", err)
	}
	defer w.Close()

	for _, name := range []string{"checkin-2026-01-01.log", "checkin-2026-11-16.log"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("%s 应被清理，实际还在", name)
		}
	}
	for _, name := range []string{
		"checkin-2026-11-17.log", "checkin-2026-11-29.log", "checkin-2026-11-30.log",
		"checkin-not-a-date.log", "checkin-2026-11-30.txt", "other.txt",
	} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s 应保留，实际没了: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "checkin-2020-01-01.log")); err != nil {
		t.Errorf("同名目录不应被清理: %v", err)
	}
}

func TestDailyLogWriterKeepDaysZeroKeepsAll(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "checkin-2020-01-01.log"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	w, err := newDailyLogWriter(dir, time.UTC, 0)
	if err != nil {
		t.Fatalf("newDailyLogWriter: %v", err)
	}
	defer w.Close()
	if _, err := os.Stat(filepath.Join(dir, "checkin-2020-01-01.log")); err != nil {
		t.Fatalf("keepDays=0 应保留全部，实际删了: %v", err)
	}
}

func TestSetupFileLoggingDualWrite(t *testing.T) {
	dir := t.TempDir()

	// 截获 os.Stdout，验证「容器日志」与「日志文件」两边都落。
	oldStdout := os.Stdout
	cap, err := os.CreateTemp(t.TempDir(), "stdout-*")
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = cap
	t.Cleanup(func() {
		os.Stdout = oldStdout
		_ = cap.Close()
		log.SetOutput(os.Stderr)
	})

	path, closeFn, err := setupFileLogging(dir, time.UTC, 14)
	if err != nil {
		t.Fatalf("setupFileLogging: %v", err)
	}
	if closeFn == nil {
		t.Fatal("closeFn 不应为空")
	}
	defer closeFn()

	logf("双写验证行 %s", "DUAL-WRITE")
	logf("无参数纯文本行")

	fileBody := readFile(t, path)
	for _, want := range []string{"DUAL-WRITE", "无参数纯文本行"} {
		if !strings.Contains(fileBody, want) {
			t.Errorf("日志文件缺 %q: %q", want, fileBody)
		}
	}
	_ = cap.Sync()
	stdoutBody := readFile(t, cap.Name())
	for _, want := range []string{"DUAL-WRITE", "无参数纯文本行"} {
		if !strings.Contains(stdoutBody, want) {
			t.Errorf("stdout 缺 %q: %q", want, stdoutBody)
		}
	}
}

func TestSetupFileLoggingBadDirDegrades(t *testing.T) {
	dir := t.TempDir()
	notADir := filepath.Join(dir, "这是一个文件")
	if err := os.WriteFile(notADir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	path, closeFn, err := setupFileLogging(filepath.Join(notADir, "logs"), time.UTC, 14)
	if err == nil {
		t.Fatal("目录不可用时应返回错误")
	}
	if path != "" || closeFn != nil {
		t.Fatalf("失败时不应返回路径/关闭函数: path=%q closeFn!=nil=%v", path, closeFn != nil)
	}
	// 降级后 logf 仍要能正常工作（不 panic）。
	logf("降级后仍可写日志")
}

func TestLogConfigDefaultsAndOverrides(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("DATA_DIR", dataDir)
	t.Setenv("MASTER_KEY", base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	t.Setenv("ADMIN_TOKEN", "test-token")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if want := filepath.Join(dataDir, "logs"); cfg.LogDir != want {
		t.Errorf("LogDir = %q, 期望 %q", cfg.LogDir, want)
	}
	if cfg.LogKeepDays != 14 {
		t.Errorf("LogKeepDays = %d, 期望 14", cfg.LogKeepDays)
	}
	if cfg.LogFileOff {
		t.Error("默认不应关闭文件日志")
	}

	t.Setenv("LOG_FILE", "OFF")
	t.Setenv("LOG_DIR", "自定义-logs")
	t.Setenv("LOG_KEEP_DAYS", "30")
	cfg2, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig(2): %v", err)
	}
	if !cfg2.LogFileOff {
		t.Error("LOG_FILE=OFF 应关闭文件日志")
	}
	if !filepath.IsAbs(cfg2.LogDir) || !strings.HasSuffix(cfg2.LogDir, "自定义-logs") {
		t.Errorf("LOG_DIR 应转为绝对路径: %q", cfg2.LogDir)
	}
	if cfg2.LogKeepDays != 30 {
		t.Errorf("LogKeepDays = %d, 期望 30", cfg2.LogKeepDays)
	}

	t.Setenv("LOG_FILE", "")
	t.Setenv("LOG_KEEP_DAYS", "0")
	cfg3, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig(3): %v", err)
	}
	if cfg3.LogFileOff || cfg3.LogKeepDays != 0 {
		t.Errorf("LOG_FILE 置空应恢复默认、0 天应被接受: %+v", cfg3)
	}

	for _, bad := range []string{"abc", "-1", "1.5"} {
		t.Setenv("LOG_KEEP_DAYS", bad)
		if _, err := loadConfig(); err == nil {
			t.Errorf("LOG_KEEP_DAYS=%q 应报错", bad)
		}
	}
}

func TestParseLogFileDay(t *testing.T) {
	cases := []struct {
		name string
		want string // 期望日期（空 = 应判否）
	}{
		{"checkin-2026-11-30.log", "2026-11-30"},
		{"checkin-2026-01-01.log", "2026-01-01"},
		{"checkin-2026-11-30.txt", ""},
		{"checkin-not-a-date.log", ""},
		{"checkin-2026-1-1.log", ""},
		{"other.log", ""},
		{"checkin-2026-11-30.log.bak", ""},
	}
	for _, c := range cases {
		got, ok := parseLogFileDay(c.name)
		if c.want == "" {
			if ok {
				t.Errorf("%q 应判否，实际解析成 %v", c.name, got)
			}
			continue
		}
		if !ok {
			t.Errorf("%q 应解析成功", c.name)
			continue
		}
		if got.Format("2006-01-02") != c.want {
			t.Errorf("%q 解析成 %s, 期望 %s", c.name, got.Format("2006-01-02"), c.want)
		}
	}
}

// 非 UTC 时区（UTC-5）下清理边界不得差一天：文件名日期是日历日，
// cutoff 必须与 parseLogFileDay 同一参照系（UTC）构造。
func TestDailyLogWriterCleanupNonUTCBoundary(t *testing.T) {
	dir := t.TempDir()
	loc := time.FixedZone("UTC-5", -5*3600)
	day := time.Date(2026, 11, 30, 10, 0, 0, 0, loc)

	for _, name := range []string{
		"checkin-2026-11-16.log", // 窗口外一天，删
		"checkin-2026-11-17.log", // 窗口边界（含今天共 14 天），留
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	w, err := newDailyLogWriterWithClock(dir, loc, 14, func() time.Time { return day })
	if err != nil {
		t.Fatalf("newDailyLogWriter: %v", err)
	}
	defer w.Close()

	if _, err := os.Stat(filepath.Join(dir, "checkin-2026-11-16.log")); !os.IsNotExist(err) {
		t.Error("窗口外的日志应被清理")
	}
	if _, err := os.Stat(filepath.Join(dir, "checkin-2026-11-17.log")); err != nil {
		t.Errorf("UTC-5 时区下边界日志被误删: %v", err)
	}
}