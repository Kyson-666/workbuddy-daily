package main

import (
	"context"
	"strings"
	"time"
)

// StartScheduler 常驻一个 20 秒的心跳，命中配置的 HH:MM 就整体跑一轮。
// 相比真正的 cron 解析器，这里只支持「每天某时刻」，够用且不会因为时区/夏令时出错。
func (a *App) StartScheduler(ctx context.Context) {
	if len(a.cfg.Schedules) == 0 {
		logf("定时任务未启用（CRON_SCHEDULE 与 DUMATE_KEEPALIVE_SLOTS 都为空）")
		return
	}
	logf("定时任务已启用：每天 %s（%s）", strings.Join(a.cfg.Schedules, "、"), a.cfg.Loc)

	go func() {
		fired := map[string]string{} // 时间点 -> 已执行日期，防同一分钟内重复触发
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()

		check := func() {
			now := time.Now().In(a.cfg.Loc)
			slot := now.Format("15:04")
			day := now.Format("2006-01-02")

			// 先清掉昨天的记录：既保证「同一天同一时刻只跑一次」，又不会让 map 无限增长
			for k, v := range fired {
				if v != day {
					delete(fired, k)
				}
			}

			for _, want := range a.cfg.Schedules {
				if want != slot || fired[want] == day {
					continue
				}
				fired[want] = day
				// 异步分派：一轮任务可能跑很久（成长中心单账号最长 120s），
				// 同步执行会阻塞心跳、让后续时间点整分钟被错过（如 08:05 保活挤掉 08:10 签到）。
				// fired 已在分派前写入，不会重复触发；并发安全由 runScheduled 的运行锁保证。
				go a.runScheduled(want)
			}
		}

		check()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				check()
			}
		}
	}()
}

// runScheduled 按配置的时间点分派任务，优先级自高到低：
//  1. KeepaliveSlot        —— 通用令牌保活（KEEPALIVE_DAYS > 0 时才存在）
//  2. SigninSlots          —— CRON_SCHEDULE，整轮签到
//  3. DuMateKeepaliveSlots —— DuMate 专属会话保活（只读 loginBonusInfo）
//
// 时间点配重时以序号小的为准：签到永远优先于保活，绝不会因为配重而漏签。
// 运行锁串行化所有定时/手动任务；调度 goroutine 里的 panic 必须兜住，否则整个进程会死。
func (a *App) runScheduled(slot string) {
	defer func() {
		if rec := recover(); rec != nil {
			logf("   ! 定时任务 %s 内部异常已恢复: %v", slot, rec)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	if !a.waitRun(ctx) {
		logf("   ! 定时任务 %s 等待运行锁超时，本轮跳过", slot)
		return
	}
	defer a.doneRun()

	if slot == a.cfg.KeepaliveSlot {
		a.runKeepalive(ctx)
		return
	}
	if slotIn(a.cfg.SigninSlots, slot) {
		a.runSigninSlot(ctx, slot)
		return
	}
	if slotIn(a.cfg.DuMateKeepaliveSlots, slot) {
		a.runDuMateSessionKeepalive(ctx)
		return
	}
	// Schedules 由这三类时间点并集构造，理论上到不了这里；兜底按签到处理最安全。
	a.runSigninSlot(ctx, slot)
}

// runSigninSlot 跑一轮全平台签到。
func (a *App) runSigninSlot(ctx context.Context, slot string) {
	logf("⏰ 定时签到开始（%s）", slot)
	started := time.Now()

	summaries := a.runAll(ctx, false)
	for _, e := range a.regs {
		s, _ := summaries[e.p.Key()].(runSummary)
		logf("   %s 账号 %d · 签到成功 %d · 今日已签 %d · 冷却 %d · 失败 %d",
			e.p.Label(), s.Accounts, s.Checked, s.Already, s.Cooling, s.Failed)
		for _, r := range s.Results {
			if r.State == "error" || r.State == "token_dead" {
				logf("   ! %s: %s", r.Label, r.Msg)
			}
		}
	}
	logf("⏰ 定时签到结束，用时 %.1fs", time.Since(started).Seconds())
	if a.cfg.GrowthEnabled {
		ok, fail := a.wbGrowthDayStats(bjDay(time.Now().UnixMilli(), a.cfg.Loc))
		logf("   成长中心 成功 %d · 失败 %d", ok, fail)
	}
}

// wbGrowthDayStats 统计今天跑过成长中心的账号：GrowthOK 二分（成功/失败），
// 没跑过的（GrowthDate 不是今天）不计入。
func (a *App) wbGrowthDayStats(today string) (ok, fail int) {
	st := a.storeOf("wb")
	list, err := st.ListMeta()
	if err != nil {
		return 0, 0
	}
	for _, meta := range list {
		acct, err := st.Get(meta.ID)
		if err != nil || acct == nil || acct.GrowthDate != today {
			continue
		}
		if acct.GrowthOK {
			ok++
		} else {
			fail++
		}
	}
	return ok, fail
}

func slotIn(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// runKeepalive 只刷新令牌，不签到：长期不跑的账号不会因为令牌过期而变成 token_dead。
//
// 注意：Trae / WorkBuddy 的 refreshToken 都是轮换制，刷新会让官方客户端里的旧令牌
// 失效。所以这个功能默认关闭，且只处理「很久没签到」的账号。
func (a *App) runKeepalive(ctx context.Context) {
	logf("🔁 保活刷新开始（连续 %d 天未签到）", a.cfg.KeepaliveDays)
	started := time.Now()
	today := time.Now().In(a.cfg.Loc).Format("2006-01-02")

	done, skipped, failed := 0, 0, 0
	for _, e := range a.regs {
		kp, ok := e.p.(keepaliver)
		if !ok {
			continue
		}
		st := a.storeOf(e.p.Key())
		list, err := st.ListMeta()
		if err != nil {
			logf("   ! %s 读取账号列表失败: %s", e.p.Label(), err.Error())
			continue
		}
		for _, meta := range list {
			acct, err := st.Get(meta.ID)
			if err != nil || acct == nil {
				continue
			}
			if daysBetween(acct.LastOkDate, today, a.cfg.Loc) < a.cfg.KeepaliveDays {
				skipped++
				continue
			}
			if err := kp.Keepalive(ctx, a, acct); err != nil {
				failed++
				logf("   ! %s %s: %s", e.p.Label(), acct.Label, err.Error())
				continue
			}
			done++
		}
	}
	logf("🔁 保活刷新结束：刷新 %d · 跳过 %d · 失败 %d，用时 %.1fs",
		done, skipped, failed, time.Since(started).Seconds())
}
