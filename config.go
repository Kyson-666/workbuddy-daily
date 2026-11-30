package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // 内嵌时区库：scratch 镜像里没有 zoneinfo，也要能 LoadLocation("Asia/Shanghai")
)

// Config 汇总所有部署参数，全部来自环境变量（docker compose 的 .env 即可）。
type Config struct {
	Port         string   // 控制台端口，默认 17388（与 Trae 回调端口一致，扫码天然全自动）
	CallbackPort string   // 只承接 /authorize 的端口，默认同 Port
	DataDir      string   // 数据目录，默认 /data（compose 挂卷）
	AdminToken   string   // 控制台登录密码
	AdminGen     bool     // 密码是首启自动生成的
	CronSecret   string   // /cron 独立口令，缺省回落到 AdminToken
	MasterKey    []byte   // 32 字节，AES/HKDF 主密钥
	Schedules    []string // 北京时间 "HH:MM" 列表，空 = 不自动签到
	Loc          *time.Location
	TraeCallback string // 交给 Trae 的回调地址，必须是 127.0.0.1

	KeepaliveDays int    // 连续这么久没签到成功的账号，定时只刷新令牌（0 = 关闭保活）
	KeepaliveSlot string // 保活时间点，非空时一并进 Schedules

	SigninSlots          []string // CRON_SCHEDULE 解析出的「纯签到」时间点
	DuMateKeepaliveSlots []string // DuMate 独立会话保活时间点，空 = 关闭

	// DuMateKeepaliveRefreshToken：保活时是否顺带用 cookie 换一次 app token。
	// 默认 true —— 与 buddy-proxy 的 DuMate 渠道巡检机制对齐（那边正是靠
	// 「token 只是缓存、过期前用 cookie 重换」做到账号不掉线）。
	// 填 off / 0 / false / no 可关掉，回到纯只读 loginBonusInfo。
	DuMateKeepaliveRefreshToken bool

	LogRequests bool // LOG_REQUESTS=1 时打印每个请求，用于排查反代

	// 日志文件：stdout 之外双写一份到数据目录，按天切割（checkin-YYYY-MM-DD.log）。
	// 默认开启 —— NAS 上排查 DuMate 登录/掉线不能再只靠 docker logs（容器重建即丢失）。
	LogDir      string // 日志目录，默认 <DATA_DIR>/logs
	LogKeepDays int    // 保留天数（含今天），默认 14；0 = 不清理
	LogFileOff  bool   // LOG_FILE=off/0/false/no 时关闭文件日志，只写容器日志

	ExtDir string // DuMate 扩展包托管目录（容器内），默认 /data/extension
}

func loadConfig() (*Config, error) {
	cfg := &Config{
		Port:    envOr("PORT", "17388"),
		DataDir: envOr("DATA_DIR", "/data"),
	}

	if !filepath.IsAbs(cfg.DataDir) {
		if abs, err := filepath.Abs(cfg.DataDir); err == nil {
			cfg.DataDir = abs
		}
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("数据目录不可用（%s）: %w", cfg.DataDir, err)
	}

	cfg.CallbackPort = envOr("CALLBACK_PORT", cfg.Port)

	tz := envOr("TZ", "Asia/Shanghai")
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("时区 %q 无法加载: %w", tz, err)
	}
	cfg.Loc = loc

	key, err := loadMasterKey(cfg.DataDir, os.Getenv("MASTER_KEY"))
	if err != nil {
		return nil, err
	}
	cfg.MasterKey = key

	token, gen, err := loadAdminToken(cfg.DataDir, os.Getenv("ADMIN_TOKEN"))
	if err != nil {
		return nil, err
	}
	cfg.AdminToken, cfg.AdminGen = token, gen
	cfg.CronSecret = strings.TrimSpace(os.Getenv("CRON_SECRET"))

	// 定时任务时间（北京时间）。上游推荐 08:10 + 次日 00:20，两次机会互为兜底。
	raw := envOr("CRON_SCHEDULE", "08:10,00:20")
	if strings.EqualFold(strings.TrimSpace(os.Getenv("CRON_SCHEDULE")), "off") {
		raw = ""
	}
	for _, part := range strings.Split(raw, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if _, err := time.Parse("15:04", p); err != nil {
			return nil, fmt.Errorf("CRON_SCHEDULE 里的 %q 不是 HH:MM 格式", p)
		}
		cfg.SigninSlots = append(cfg.SigninSlots, p)
	}
	cfg.Schedules = append(cfg.Schedules, cfg.SigninSlots...)

	// 保活：默认关闭。开启后每天固定时间把「很久没签到」的账号只刷新令牌。
	if raw := strings.TrimSpace(os.Getenv("KEEPALIVE_DAYS")); raw != "" {
		if n, err := strconv.Atoi(raw); err != nil || n <= 0 {
			return nil, fmt.Errorf("KEEPALIVE_DAYS 需要是正整数，当前 %q", raw)
		} else {
			cfg.KeepaliveDays = n
			slot := envOr("KEEPALIVE_TIME", "12:30")
			if _, err := time.Parse("15:04", slot); err != nil {
				return nil, fmt.Errorf("KEEPALIVE_TIME 里的 %q 不是 HH:MM 格式", slot)
			}
			cfg.KeepaliveSlot = slot
			cfg.Schedules = append(cfg.Schedules, slot)
		}
	}

	// DuMate 独立会话保活：固定每 4 小时（每天 6 次）用 cookie 打一次
	// GET /api/dumate/points/loginBonusInfo（只读），把 24 小时内最大间隔压到 4 小时。
	// 同时（默认）用 cookie 换一次 app token —— 与 buddy-proxy 的巡检同构，
	// 那是目前唯一被实测「账号不掉线」的机制；换 token 本身也是 GET、无上游写副作用。
	// 只针对 DuMate，不给 Trae / WorkBuddy / Qoder 发任何请求。
	// 默认给推荐值直接生效；显式填 off 可关闭。
	dkRaw := envOr("DUMATE_KEEPALIVE_SLOTS", "00:05,04:05,08:05,12:05,16:05,20:05")
	if strings.EqualFold(strings.TrimSpace(os.Getenv("DUMATE_KEEPALIVE_SLOTS")), "off") {
		dkRaw = ""
	}
	for _, part := range strings.Split(dkRaw, ",") {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		if _, err := time.Parse("15:04", p); err != nil {
			return nil, fmt.Errorf("DUMATE_KEEPALIVE_SLOTS 里的 %q 不是 HH:MM 格式", p)
		}
		cfg.DuMateKeepaliveSlots = append(cfg.DuMateKeepaliveSlots, p)
	}

	cfg.DuMateKeepaliveRefreshToken = !isFalsyEnv(os.Getenv("DUMATE_KEEPALIVE_REFRESH_TOKEN"))

	// 定时器只认 Schedules：三类时间点并集去重；分派优先级见 runScheduled。
	cfg.Schedules = dedupeSlots(append(cfg.Schedules, cfg.DuMateKeepaliveSlots...))

	cfg.LogRequests = os.Getenv("LOG_REQUESTS") == "1"

	// 日志文件落盘。目录默认跟在数据目录后面（compose 挂了卷就能在 NAS 上直接看），
	// LOG_FILE=off/0/false/no 可整体关掉，只保留容器日志。
	cfg.LogFileOff = isFalsyEnv(os.Getenv("LOG_FILE"))
	cfg.LogDir = envOr("LOG_DIR", filepath.Join(cfg.DataDir, "logs"))
	if !filepath.IsAbs(cfg.LogDir) {
		if abs, err := filepath.Abs(cfg.LogDir); err == nil {
			cfg.LogDir = abs
		}
	}
	cfg.LogKeepDays = 14
	if raw := strings.TrimSpace(os.Getenv("LOG_KEEP_DAYS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			return nil, fmt.Errorf("LOG_KEEP_DAYS 需要是非负整数（0 = 保留全部不清理），当前 %q", raw)
		}
		cfg.LogKeepDays = n
	}

	// DuMate 扩展包托管目录：镜像内置初始版本，宿主 volume 持久化，替换文件即可更新扩展
	cfg.ExtDir = envOr("DUMATE_EXTENSION_DIR", filepath.Join(cfg.DataDir, "extension"))

	// Trae 只认 http://127.0.0.1:<端口> 作为回调，换域名会直接「网络错误」。
	cbHost := envOr("TRAE_CALLBACK_HOST", "127.0.0.1")
	cbPort := envOr("TRAE_CALLBACK_PORT", cfg.CallbackPort)
	cfg.TraeCallback = fmt.Sprintf("http://%s:%s/authorize", cbHost, cbPort)

	return cfg, nil
}

// dedupeSlots 按首次出现顺序去重，避免启动日志与定时器里出现重复时间点。
func dedupeSlots(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// isFalsyEnv 判定「显式关闭」类取值：空串返回 false（未配置 = 保持默认开启）。
func isFalsyEnv(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off", "0", "false", "no":
		return true
	}
	return false
}

// duMateKeepaliveIntervalHours DuMate 保活时间点的间隔小时数（含跨天回环）。
// 只用于日志展示：把「24 小时内最大空闲间隔」讲清楚，便于判断账号掉线风险。
func (c *Config) duMateKeepaliveIntervalHours() int {
	slots := c.DuMateKeepaliveSlots
	if len(slots) == 0 {
		return 0
	}
	if len(slots) == 1 {
		return 24
	}
	mins := make([]int, 0, len(slots))
	for _, s := range slots {
		t, err := time.Parse("15:04", s)
		if err != nil {
			continue
		}
		mins = append(mins, t.Hour()*60+t.Minute())
	}
	if len(mins) < 2 {
		return 24
	}
	sort.Ints(mins)
	maxGap := 24*60 - (mins[len(mins)-1] - mins[0])
	for i := 1; i < len(mins); i++ {
		if g := mins[i] - mins[i-1]; g > maxGap {
			maxGap = g
		}
	}
	h := (maxGap + 30) / 60 // 四舍五入到小时
	if h < 1 {
		h = 1
	}
	return h
}

func addrOf(port string) string {
	if strings.Contains(port, ":") {
		return port
	}
	return ":" + port
}
