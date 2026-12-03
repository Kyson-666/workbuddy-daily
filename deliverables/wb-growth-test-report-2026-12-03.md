# 测试报告：WorkBuddy 成长中心集成

> 项目：workbuddy-daily
> 基线：commit `a7cc814` / tag `v1.0.8`
> 测试日期：2026-12-03
> 范围：设计文档 `deliverables/wb-growth-design-2026-12-03.md` 全量实现 + 回归
> 发布状态：**未推镜像、未打 tag、未改 version.go**（按要求）

---

## 0. 摘要

| 项目 | 结果 |
|---|---|
| `go vet ./...` | 通过（无输出） |
| `go test -count=1 ./...` | **113 通过 / 0 失败** |
| 基线用例（改动前） | 75 项，全部通过 |
| 新增用例 | 38 项，全部通过 |
| 构建 | `go build` 成功（11 MB Windows 可执行文件） |
| 真实账号请求 | **0 次**（全部 httptest 模拟） |
| 仓库状态 | 4 个既有文件 +85/-3；2 个新文件；version.go 未改 |

---

## 1. 环境与基线

| 项 | 值 |
|---|---|
| OS | Windows（win32） |
| Go | go1.24.7 windows/amd64 |
| GOROOT | `C:/Users/19625/.workbuddy/binaries/go/go` |
| GOCACHE | `C:/Users/19625/.workbuddy/binaries/go/cache` |
| 仓库 HEAD | `a7cc814596128c3adfdfdfa65e5e43e62c2aa12d` |
| 工作区 | 有未提交改动（本次新增/修改），未提交、未推送 |
| 网络 | 测试不联网；仅 `httptest` 本地回环 |

> 说明：`loadConfig` 测试已显式设置 `DATA_DIR=<t.TempDir>` 且关闭 CRON/DuMate 保活/日志文件，避免触碰默认 `/data`。

---

## 2. 变更清单

| 文件 | 类型 | 规模 | 说明 |
|---|---|---|---|
| `wb_growth.go` | 新增 | 1309 行 | 成长中心全部端点、状态机、错误分类、预算、uid、client_token |
| `wb_growth_test.go` | 新增 | 1133 行 | 38 项测试，全部离线 |
| `wb.go` | 修改 | +41/-3 | 签到后调用 growth；`wbCatchUpGrowth`；`Describe` 追加摘要 |
| `platform.go` | 修改 | +12 | `Account` 新增 UID / Growth* 字段（**未改任何既有 tag**） |
| `config.go` | 修改 | +28 | `WB_GROWTH_ENABLED` / `WB_GROWTH_MAKEUP` / `WB_GROWTH_BUDGET_SECONDS` + `isTruthyEnv` |
| `main.go` | 修改 | +7 | 启动横幅（仅开启时打印） |

未改动：`version.go`、`cron.go`、`routes.go`、`console.html`、`Dockerfile`、`docker-compose.yml`、CI 工作流。

---

## 3. 设计决策与实现对照

| 决策 | 实现位置 | 验证用例 |
|---|---|---|
| D1 复用同一次 refresh 的 accessToken | `wb.go` `wbSigninOne` 末尾调用 `wbGrowOne(tokens.AccessToken)` | `TestGrowthRunsAfterSigninAndReusesSingleRefresh`（断言 refresh 仅 1 次） |
| D2 每天最多一次 | `GrowthDate + GrowthOK` 判定 | `TestGrowthSkipsWhenDoneToday` |
| D3 失败可重试 | `growthDue = enabled && !(date==today && ok)` | `TestGrowthCatchUpOnlyRefreshesOnce`、`TestGrowthServerErrorRetriesNextRun` |
| D4 写操作不重试 | `growthRun.post` 固定 `retry=false` | `TestGrowthWriteNotRetried`（500 只调用 1 次） |
| D5 认证失败终止但不动签到 | `abortIfAuth` + `runWBGrowth` 外层隔离 | `TestGrowthAuthAbortStopsRest`、`TestGrowthFailureDoesNotAffectSignin` |
| D6 uid 懒加载 | `wbEnsureUID` | `TestGrowthUIDFromAccounts`、`TestGrowthUIDMissingSkipsAllRequests`、`TestGrowthUsesStoredUIDWithoutLookup` |
| D7 补登独立开关 | `cfg.GrowthMakeup` | `TestGrowthMakeupOffDoesNotTouchHeatmap` 等 5 项 |
| D8 请求头对齐上游 | `growthHeaders` | `TestGrowthHeaders` |
| D9 预算 120s / 单请求 15s | `deadline` + `outOfBudget` | `TestGrowthBudgetExhausted` |
| D10 零前端改动 | `Describe` 拼接 `成长中心：` | `TestWBDescribeAppendsGrowthMsg` |

---

## 4. 测试结果

### 4.1 执行命令

```bash
export GOROOT="C:/Users/19625/.workbuddy/binaries/go/go"
export PATH="/c/Users/19625/.workbuddy/binaries/go/go/bin:$PATH"
export GOCACHE="C:/Users/19625/.workbuddy/binaries/go/cache"

cd D:/文档/github/workbuddy-daily
go vet ./...
go test -count=1 ./...
go build -o "$TEMP/wbd-growth-check.exe" .
```

### 4.2 结果

```
go vet ./...                 → 无输出（通过）
go test -count=1 ./...       → ok  github.com/Kyson-666/workbuddy-daily  2.9s
--- PASS 计数                → 113
--- FAIL 计数                → 0
go build                     → 成功，11 MB
```

### 4.3 新增用例清单（38 项）

**A. 开关与幂等（4）**

| 用例 | 验证点 |
|---|---|
| `TestGrowthDisabledKeepsSkipBehavior` | 开关关闭 + 已签 → 零请求，完全保持 v1.0.8 |
| `TestGrowthSkipsWhenDoneToday` | 当天已成功 → 零请求 |
| `TestGrowthRunsAfterSigninAndReusesSingleRefresh` | 签到后执行 growth；**refresh 仅 1 次**；签到字段不被污染 |
| `TestGrowthCatchUpOnlyRefreshesOnce` | 签到已完成但 growth 未跑 → 只补跑，不重复签到；refresh 仍 1 次 |

**B. uid（4）**

| 用例 | 验证点 |
|---|---|
| `TestGrowthUIDFromAccounts` | uid 缺失时从 `/v2/accounts` 解析 `userId`，并作为 `X-User-Id` |
| `TestGrowthUsesStoredUIDWithoutLookup` | 已有 UID 时不再查 `/v2/accounts` |
| `TestGrowthUIDMissingSkipsAllRequests` | 取不到 uid → 记失败并跳过，后续端点零调用 |
| `TestGrowthHeaders` | `Bearer` / `X-User-Id` / `UA: WorkBuddy` 三项正确 |

**C. 旅行（3）**

| 用例 | 验证点 |
|---|---|
| `TestGrowthTravelClaim` | `arrived` → claim 带 `record_id`；积分累加；领取成功后允许派出 |
| `TestGrowthTravelDailyLimitSkipsDepart` | 名额用完 → 不派出；**能量开盒不受影响**（与上游一致） |
| `TestGrowthTravelUnknownStateIsHardFailure` | 未知状态 → 硬失败且不 open/depart |

**D. 任务（3）**

| 用例 | 验证点 |
|---|---|
| `TestGrowthTasksBatchAndClaim` | 26 个待接单 → 20+6 两批；完成/进度达标各领 1 次；小程序 403 不算失败 |
| `TestGrowthTasksSkipLockedAndClaimed` | locked / claimed / accept_status=claimed 全部跳过 |
| `TestGrowthLevelTasksMissingIsSilent` | 等级任务 404 → 静默，不算失败 |

**E. 礼包 / 补偿（2）**

| 用例 | 验证点 |
|---|---|
| `TestGrowthGiftInactiveOrClaimedSkipsClaim` | 未激活 / 已领 → 不发领取请求 |
| `TestGrowthGiftClaimed` | 激活且未领 → 领取 1 次并累计积分 |

**F. 活动页（1）**

| 用例 | 验证点 |
|---|---|
| `TestGrowthActivityClaim` | 只领进度达标且未领的任务；请求带 `activity_code` |

**G. 补登（5）**

| 用例 | 验证点 |
|---|---|
| `TestGrowthMakeupOffDoesNotTouchHeatmap` | 关闭时不查日历；streak 仅展示步骤调用 1 次 |
| `TestGrowthMakeupNoCardsSkipsHeatmap` | 无卡不查日历 |
| `TestGrowthMakeupCandidates` | 当月、今天前、score==0、排除已补登、排除上月与今天 |
| `TestGrowthMakeupNotNeededIsNotFailure` | 400 `date is not broken` → 不算失败 |
| `TestGrowthMakeupInvalidCalendarIsHardFailure` | 缺 today → 硬失败且**不消耗补登卡** |

**H. 兑换 / 抽奖 / Buddy（6）**

| 用例 | 验证点 |
|---|---|
| `TestGrowthRedeemTierAndToken` | tier=`7d`；`client_token` 为 `u-` 前缀 UUID；只兑换可兑换档 |
| `TestGrowthRedeemLocked403DoesNotAbort` | 403 天数不足 → 跳过该档，继续下一档与后续步骤 |
| `TestGrowthLotteryDrawOnce` | 有 3 次机会也只抽 1 次；实物奖提示填地址 |
| `TestGrowthLotteryNoChanceSkipsDraw` | 0 次机会不发抽奖请求 |
| `TestGrowthBuddyOpenCount` | `affordable=2, max=3` → `count=2` |
| `TestGrowthDepartNoBuddyIsNotFailure` | `403 no active buddy` → 不算失败 |

**I. 失败隔离与重试（5）**

| 用例 | 验证点 |
|---|---|
| `TestGrowthWriteNotRetried` | 写接口 500 只调用 1 次 |
| `TestGrowthAuthAbortStopsRest` | 401 后任务/兑换端点零调用 |
| `TestGrowthFailureDoesNotAffectSignin` | growth 500 时签到仍 checked，`LastMsg` 不变 |
| `TestGrowthServerErrorRetriesNextRun` | 失败后同日允许重试 |
| `TestGrowthBudgetExhausted` | 预算耗尽返回 `errGrowthBudget`，不发请求 |

**J. 其他与兼容性（5）**

| 用例 | 验证点 |
|---|---|
| `TestGrowthClientTokenFormat` | UUID 5 段、不重复 |
| `TestWBDescribeAppendsGrowthMsg` | 列表同时显示签到与成长中心摘要 |
| `TestGrowthConfigParsing` | on/off/预算解析；非法预算报错 |
| `TestGrowthOffKeepsSigninRequestSet` | **关闭时请求序列与 v1.0.8 逐项一致**（refresh → checkin → status） |
| `TestLegacyAccountRecordStillOpens` | 旧密文（无新字段）可正常解密，新字段为零值 |

> 分组计数：4+4+3+3+2+1+5+6+5+5 = 38 项，与 `go test -list` 一致。

---

## 5. 回归验证结论

| 验证项 | 结果 |
|---|---|
| 既有 75 项测试 | 全部通过 |
| 平台注册数 | 仍为 4（`platform_test.go` 断言通过） |
| 签到请求序列（growth off） | 与 v1.0.8 完全一致，仅 3 个请求 |
| 签到字段隔离 | growth 失败时 `LastState/LastMsg/LastOkDate` 不变 |
| 旧账号密文 | 可解密，新字段零值，无需迁移 |
| 加密标签 | 未改动（`TestSealInfoMatchesUpstream` 通过） |
| 构建 | 成功 |

**结论：本次改动不干扰既有签到功能。**

---

## 6. 未覆盖项与风险

1. **真实接口未联调**：所有端点契约来自上游源码静态阅读，未对任何真实账号发起请求。`X-User-Id` 必填性、UA 是否被接受、`/v2/accounts` 返回结构需灰度确认。
2. **多账号 uid 歧义**：`/v2/accounts` 若返回多个条目，当前取第一个非空 uid；灰度若发现取错，需按昵称/邮箱匹配。
3. **补登真实扣卡路径**：仅验证候选推导与拒绝分支，未验证成功扣卡（避免消耗真实补登卡）。
4. **预算行为**：仅在单元层验证「超预算不发请求」，未验证 120s 内跑完 25+ 请求的真实耗时。
5. **未做 race 检测**：Windows 环境缺少 gcc，未跑 `-race`；代码为单账号串行，无并发共享状态。
6. **未在 NAS 实机验证**：镜像未构建、未部署。

---

## 7. 交叉验证指引

建议其他模型按以下顺序复核：

### 7.1 复现测试

```bash
export GOROOT="C:/Users/19625/.workbuddy/binaries/go/go"
export PATH="/c/Users/19625/.workbuddy/binaries/go/go/bin:$PATH"
export GOCACHE="C:/Users/19625/.workbuddy/binaries/go/cache"
cd D:/文档/github/workbuddy-daily
go vet ./...
go test -count=1 -v ./... | grep -c '^--- PASS'   # 期望 113
go test -count=1 -v ./... | grep -c '^--- FAIL'   # 期望 0
```

### 7.2 重点审查点

| 编号 | 审查点 | 文件与位置 | 期望 |
|---|---|---|---|
| 1 | 写操作是否真的不重试 | `wb_growth.go` `growthRun.post` → `req(..., retry=false)` | 所有 POST 走 `post`，不出现 `get` |
| 2 | 开关关闭是否零新增请求 | `wb.go` `wbSigninOne` 的 `growthDue` | `GrowthEnabled=false` 时 skip 分支原样返回 |
| 3 | 签到字段是否可能被污染 | `wb_growOne` | 只写 `Growth*`，不碰 `LastState/LastMsg/LastOkDate` |
| 4 | 401/403 归类是否正确 | `growthResp.authRejected` | 401 终止；403 业务白名单（天数不足 / no active buddy）不终止 |
| 5 | 补登边界是否与官方一致 | `growthMakeupCandidates` | 当月、今天前、`score==0`、排除 `makeup_dates`、倒序、每轮 1 张 |
| 6 | 顺序依赖是否满足 | `runWBGrowth` 调用顺序 | 领礼 → 任务 → 等级 → 礼包 → 活动 → 补登 → 兑换 → 抽奖 → 开 Buddy → 派出 |
| 7 | 账号结构是否只新增 | `platform.go` | 既有 JSON tag 一个都没改 |
| 8 | 配置是否默认关闭 | `config.go` | 空值 → `GrowthEnabled=false` |

### 7.3 反向验证建议

- 把 `growthRun.post` 改成 `retry=true`，`TestGrowthWriteNotRetried` 应失败。
- 把 `authRejected` 的 403 白名单删掉，`TestGrowthRedeemLocked403DoesNotAbort` 应失败。
- 把 `wbGrowOne` 里加一行 `acct.LastMsg = res.Msg`，`TestGrowthFailureDoesNotAffectSignin` 应失败。
- 把 `growthMakeupCandidates` 的 `score == 0` 改成 `score != 0`，`TestGrowthMakeupCandidates` 应失败。

---

## 8. 结论

- 实现与设计文档一致，113 项测试全部通过，vet 干净，构建成功。
- 已用两个独立用例证明「开关关闭时请求序列与 v1.0.8 完全一致」「旧密文可直接读取」。
- 建议进入灰度：先只读、再开 P0 写操作、最后开补登；灰度前需确认 `X-User-Id` 与 UA 的真实接受度。
- 本轮**未推镜像、未打 tag、未改 version.go**，符合要求。
