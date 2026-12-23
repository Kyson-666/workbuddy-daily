package main

/* ================================================================== */
/* DuMate 客户端版本号获取与缓存                                         */
/*                                                                    */
/* 百度在 POST /api/dumate/points/loginBonus 上新增了客户端版本校验：    */
/* 上游要求请求带 `dumate-version`（客户端版本号）与                   */
/* `X-Dumate-Client-Type: desktop` 两个头，缺版本或版本过旧会返回       */
/* code=410105（「您当前版本无法参加此活动，请更新成最新版本」）。       */
/*                                                                    */
/* 最新版本号来自官方更新源（HTTP GET，纯文本 YAML）：                  */
/*   https://dumate-app-public.cdn.bcebos.com/release-info/            */
/*   artifacts-update/latest.yml                                      */
/* 响应首行形如 `version: 1.0.103`。                                   */
/*                                                                    */
/* 策略：进程内缓存 + TTL 24h；启动不强制拉取，首次签到/保活用到时才拉； */
/* 拉取失败（网络/超时/格式异常）静默回退到「上次成功值」或兜底常量，    */
/* 绝不因为拉版本失败而让签到失败。                                     */
/* ================================================================== */

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// dumateClientVersion 是内置兜底版本号（写死当前已知可用版本）。
	// 拉取 latest.yml 成功时会覆盖它；拉取失败时回退到它或上次成功值。
	dumateClientVersion = "1.0.103"

	// dumateMinClientVersion 是最低可接受的客户端版本（带 riskContext 请求体时
	// 上游放行的下界，实测 1.0.97 及以下仍会被 410105 拒绝）。
	// 版本源异常回落到该下界以下时不采用拉到的值，按拉取失败路径回退兜底。
	dumateMinClientVersion = "1.0.98"

	// dumateVersionCacheTTL 是版本缓存有效期：24 小时。
	dumateVersionCacheTTL = 24 * time.Hour

	// dumateVersionFailureBackoff 是拉取失败后的重试冷却：避免版本源故障时
	// 每一个请求都去撞一次超时（10s），退化成「一次失败后冷却 5 分钟」。
	dumateVersionFailureBackoff = 5 * time.Minute

	// dumateVersionTimeout 是拉取版本源的超时时间：10 秒。
	dumateVersionTimeout = 10 * time.Second
)

// dumateVersionSourceURL 是官方版本源（纯文本 YAML）。定义为 var 以便单测指向假服务。
var dumateVersionSourceURL = "https://dumate-app-public.cdn.bcebos.com/release-info/artifacts-update/latest.yml"

// dumateVersionRe 匹配 latest.yml 里的 `version: x.y.z` 行。
// 容忍前后空白与 \r\n（Windows 换行），版本号只允许点分数字。
var dumateVersionRe = regexp.MustCompile(`(?im)^\s*version\s*:\s*([0-9]+(?:\.[0-9]+)*)\s*$`)

// dumateVersionState 是版本缓存的内部状态（进程内单例）。
type dumateVersionState struct {
	mu        sync.Mutex
	version   string    // 当前生效版本（保证非空）
	expiresAt time.Time // 缓存到期时间（零值表示从未拉取 → 下次用到就拉）
	lastErr   error     // 最近一次拉取失败原因（仅记录，不影响返回）
}

// 进程内单例：版本号全局共用，所有 DuMate 请求共享一份缓存。
// 初始 version 就是内置兜底常量，expiresAt 为零值（首次用到时才去拉）。
var dumateVersionCache = &dumateVersionState{version: dumateClientVersion}

// dumateCurrentVersion 返回当前生效的客户端版本号（永远非空）。
//
// 缓存逻辑：
//   - 从未拉取过或缓存到期 → 尝试拉取一次；
//   - 拉取成功 → 用新版本、TTL 24h；
//   - 拉取失败 → 静默回退：有上次成功值用上次成功值，否则用兜底常量，
//     并进入 5 分钟冷却，避免版本源故障时每个请求都去撞超时。
//
// 无论拉取成功还是失败，本函数都返回可用版本号，绝不抛错。
func dumateCurrentVersion() string {
	st := dumateVersionCache
	st.mu.Lock()
	defer st.mu.Unlock()

	if st.expiresAt.IsZero() || time.Now().After(st.expiresAt) {
		st.tryFetchLocked()
	}
	return st.version
}

// dumateForceRefreshVersion 忽略缓存 TTL 强制刷新版本号。
// 用于上游返回 410105（版本被拒）时，立刻拉取最新版本再重试一次。
// 刷新失败不改变当前生效版本，也不返回错误（绝不允许因版本刷新失败而让签到失败）。
func dumateForceRefreshVersion() {
	st := dumateVersionCache
	st.mu.Lock()
	defer st.mu.Unlock()
	st.tryFetchLocked()
}

// tryFetchLocked 执行一次版本源拉取（调用方必须持有锁）。
// 成功：更新 version，缓存 TTL 24h；失败：保留原 version，进入失败冷却期。
func (st *dumateVersionState) tryFetchLocked() {
	version, err := fetchDumateVersion()
	if err != nil {
		st.lastErr = err
		st.expiresAt = time.Now().Add(dumateVersionFailureBackoff)
		return
	}
	st.version = version
	st.lastErr = nil
	st.expiresAt = time.Now().Add(dumateVersionCacheTTL)
}

// fetchDumateVersion 向版本源发一次 HTTP GET 并解析 `version:` 行。
// 任何失败（网络/超时/非 200/格式异常）都返回 error，由调用方决定回退。
func fetchDumateVersion() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dumateVersionTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dumateVersionSourceURL, nil)
	if err != nil {
		return "", fmt.Errorf("构造版本请求失败: %w", err)
	}
	req.Header.Set("User-Agent", dumateUA)

	res, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("请求版本源失败: %w", err)
	}
	defer res.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("读取版本源失败: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("版本源返回 HTTP %d", res.StatusCode)
	}

	version, ok := parseDumateVersion(string(raw))
	if !ok {
		return "", fmt.Errorf("版本源内容里没找到 version 行: %q", truncate(string(raw), 120))
	}
	if compareDumateVersion(version, dumateMinClientVersion) < 0 {
		// 版本源异常回落到最低可接受版本以下：不采用拉到的值，按拉取失败回退
		// （调用方回退到上次成功值 / 兜底常量），不让签到失败。
		return "", fmt.Errorf("版本源返回版本 %s 低于最低可接受版本 %s", version, dumateMinClientVersion)
	}
	return version, nil
}

// compareDumateVersion 按点分数字逐段比较两个版本号：段数不足按 0 补齐。
// a < b 返回负数，a == b 返回 0，a > b 返回正数。版本串由 dumateVersionRe
// 保证只含点分数字，这里只对每段做纯数字解析（非法段按 0 处理，保证不 panic）。
func compareDumateVersion(a, b string) int {
	as := strings.Split(a, ".")
	bs := strings.Split(b, ".")
	n := len(as)
	if len(bs) > n {
		n = len(bs)
	}
	for i := 0; i < n; i++ {
		var sa, sb int
		if i < len(as) {
			sa, _ = strconv.Atoi(strings.TrimSpace(as[i]))
		}
		if i < len(bs) {
			sb, _ = strconv.Atoi(strings.TrimSpace(bs[i]))
		}
		if sa != sb {
			if sa < sb {
				return -1
			}
			return 1
		}
	}
	return 0
}

// parseDumateVersion 从 latest.yml 文本里解析出版本号。
// 只解析 `version: x.y.z` 这一行（不引入 YAML 依赖），容忍 \r\n 与前后空白。
// 解析不到时返回 ok=false（调用方负责回退兜底值）。
func parseDumateVersion(text string) (string, bool) {
	m := dumateVersionRe.FindStringSubmatch(text)
	if m == nil {
		return "", false
	}
	v := strings.TrimSpace(m[1])
	if v == "" {
		return "", false
	}
	return v, true
}
