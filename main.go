package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	log.SetFlags(log.LstdFlags)
	log.SetOutput(os.Stdout)

	cfg, err := loadConfig()
	if err != nil {
		log.Fatalf("启动失败: %v", err)
	}

	// 日志文件落盘：stdout 之外双写一份到数据目录，按天切割。
	// 失败只降级为「仅容器日志」并提示，绝不阻断启动（日志本身不该成为故障源）。
	var closeLogFile func()
	logFilePath := ""
	if !cfg.LogFileOff {
		path, closeFn, lerr := setupFileLogging(cfg.LogDir, cfg.Loc, cfg.LogKeepDays)
		if lerr != nil {
			logf("日志文件不可用（%s），本次仅输出到容器日志: %v", cfg.LogDir, lerr)
		} else {
			closeLogFile, logFilePath = closeFn, path
			if closeLogFile != nil {
				defer closeLogFile()
			}
		}
	}

	app, err := NewApp(cfg)
	if err != nil {
		log.Fatalf("初始化数据目录失败: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	handler := withRequestLog(cfg.LogRequests, app)

	mainAddr := addrOf(cfg.Port)
	srv := &http.Server{
		Addr:              mainAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logf("HTTP 服务异常: %v", err)
			stop()
		}
	}()

	// 控制台端口与 Trae 回调端口分开时，再起一个（两个端口都指向同一个 handler）
	var cbSrv *http.Server
	if cfg.CallbackPort != "" && addrOf(cfg.CallbackPort) != mainAddr {
		cbSrv = &http.Server{
			Addr:              addrOf(cfg.CallbackPort),
			Handler:           handler,
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			if err := cbSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logf("回调端口 %s 监听失败: %v", cfg.CallbackPort, err)
			}
		}()
	}

	app.StartScheduler(ctx)

	logf("──────────────────────────────────────────────")
	logf("签到控制台已启动")
	logf("  版本       v%s", appVersion)
	logf("  访问地址   http://<本机 IP>:%s", cfg.Port)
	if cbSrv != nil {
		logf("  回调端口   %s（Trae 授权跳转专用）", cfg.CallbackPort)
	}
	logf("  数据目录   %s", cfg.DataDir)
	logf("  回调地址   %s", cfg.TraeCallback)
	if cfg.AdminGen {
		logf("  登录密码   %s  （本次自动生成，已存到 %s/admin_token）", cfg.AdminToken, cfg.DataDir)
	} else {
		logf("  登录密码   已从 ADMIN_TOKEN / 数据目录读取")
	}
	if len(cfg.SigninSlots) > 0 {
		logf("  定时签到   %v", cfg.SigninSlots)
	}
	if cfg.KeepaliveSlot != "" {
		logf("  令牌保活   每天 %s（连续 %d 天未签到才刷）", cfg.KeepaliveSlot, cfg.KeepaliveDays)
	}
	if len(cfg.DuMateKeepaliveSlots) > 0 {
		logf("  DuMate 保活 %v（只读 loginBonusInfo，间隔约 %d 小时）",
			cfg.DuMateKeepaliveSlots, cfg.duMateKeepaliveIntervalHours())
	}
	if cfg.GrowthEnabled {
		makeup := "off"
		if cfg.GrowthMakeup {
			makeup = "on"
		}
		logf("  成长中心   已开启（签到后执行，复用同次令牌，预算 %ds；补登 %s）", cfg.GrowthBudgetSec, makeup)
	}
	if cfg.LogRequests {
		logf("  访问日志   已开启（LOG_REQUESTS=1）")
	}
	if !cfg.LogFileOff && logFilePath != "" {
		logf("  日志文件   %s（按天切割，保留 %d 天；LOG_FILE=off 可关闭）", logFilePath, cfg.LogKeepDays)
	}
	if cfg.TraeCallback != "http://127.0.0.1:"+cfg.CallbackPort+"/authorize" {
		logf("  提示       自定义回调地址后，扫码需要手动粘贴回调链接")
	}
	logf("──────────────────────────────────────────────")

	<-ctx.Done()
	logf("收到退出信号，正在关闭…")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	if cbSrv != nil {
		_ = cbSrv.Shutdown(shutdownCtx)
	}
	logf("已退出")
}
