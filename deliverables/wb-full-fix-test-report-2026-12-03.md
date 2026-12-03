# workbuddy-daily 全量修复 · 最终测试报告

> 日期：2026-12-03
> 依据：《workbuddy-daily 代码审查报告》（桌面，2026-12-03）
> 基线：`a7cc814` / v1.0.8 + 未提交成长中心改动；本轮在其上完成审查问题全量修复
> 约束遵守：未提交 / 未推送 / 未打 tag / 未改 version.go；测试全部走 httptest 假上游，未触碰真实账号

---

## 1. 验证结果总览

| 验证项 | 结果 |
|---|---|
| `go vet ./...` | **通过**（无输出） |
| `go test -count=1 -v ./...` | **135 PASS / 0 FAIL / 0 SKIP**（修复前 113，新增 22） |
| 新增并发/时序测试 `-count=3` 重复跑 | **3 遍全过**，无抖动 |
| `go test -race` | 本机无 gcc（cgo 不可用），**无法执行**；并发正确性由运行锁语义测试 + atomic 计数测试覆盖，建议在有 gcc 的环境（如 NAS/Linux）补跑一次 |
| growth off 请求序列与 v1.0.8 一致 | `TestGrowthOffKeepsSigninRequestSet` 仍通过（逐项断言 3 个请求） |
| 旧密文记录兼容 | `TestLegacyAccountRecordStillOpens` / `TestLegacySealedRecords` 仍通过 |

---

## 2. 修复清单（对照审查报告编号）

### P1 —— 灰度前必修（4/4 完成）

| # | 问题 | 修复 | 回归测试 |
|---|---|---|---|
| 1.1 | UID 从不落库，每轮多打 `/v2/accounts` | `wbEnsureUID` 取到 uid 后写回 `acct.UID`，由外层 `wbPut` 持久化；之后各轮（含同日补跑）零 accounts 调用 | `TestGrowthUIDPersistedAndReused`（落盘断言 + 二轮零调用） |
| 1.2 | 轮换后 refreshToken 延迟落盘，growth 把断链窗口拉长到分钟级 | `wbSigninOne` 与 `wbCatchUpGrowth` 刷新成功后**立即** `wbPut`（与 Trae/Qoder 对齐），注释同步修正 | `TestWBRotatedTokenPersistedBeforeGrowth`、`TestWBCatchUpPersistsTokenBeforeGrowth`（在 growth 首个请求处理器内读磁盘断言新 RT） |
| 1.3 | 非 JSON 的 401/403 不终止本轮 | `authRejected` 先判 HTTP Code 再看 Err；`req` 错误路径保留 `Code=res.Status` | `TestGrowthAuthAbortOnNonJSONAuthError`（401/403 + HTML body，后续端点零调用） |
| 1.4 | 等级任务/活动页领奖失败被吞噬 | 两处补 `abortIfAuth` + 失败分类：5xx/网络 → 硬失败（当天可重试），400/403/404 → 静默 | `TestGrowthLevelTaskClaimFailure`（500 计失败且不重试 / 401 终止）、`TestGrowthActivityClaimFailureCounts` |

### 批次 2 —— 全项目调度与并发（3/3 完成）

| # | 问题 | 修复 | 回归测试 |
|---|---|---|---|
| 2.1 | 调度器同步阻塞 + 精确分钟匹配 → 可能整天漏签 | 槽位改 `go a.runScheduled(want)` 异步分派（fired 先写防重入）；`runScheduled` 内阻塞等待运行锁（受 10min ctx 约束），保活跑再久也不会挤掉签到槽 | `TestRunScheduledWaitsForRunLock`（占锁期间零请求，释放后恰好执行 1 次） |
| 2.2 | 账号读-改-写无并发互斥 | App 增加全局运行锁（`sync.Once` 懒初始化 chan 信号量，零值可用）：定时路径 `waitRun` 排队；手动路径 `/cron`、`/api/run-all`、`/<key>/api/run` `tryRun` 拿不到即 **409** | `TestManualRunReturns409WhenBusy`（三个入口 409，释放后 200） |
| 2.4 | 管理密码/cron 口令经 URL query 明文进访问日志 | `redactRequestURI`：日志中 `token`/`key` 参数值替换为 `***` | `TestRedactRequestURI` |

### P2 —— 行为偏差与健壮性（9/9 完成）

| # | 问题 | 修复 | 回归测试 |
|---|---|---|---|
| 2.1(P2) | 礼包状态查询 5xx 静默跳过 | `stepGifts` 状态查询 `hardFailure()` 计硬失败，400/403/404 仍静默 | `TestGrowthGiftStatusServerErrorCounts` |
| 2.2(P2) | HTTP 200 + 业务 code≠0 无法观察 | `describe()` 输出附带业务 `code=`（灰度期收集信封语义用）；required 查询 code≠0 本就计失败，维持 | `TestGrowthDescribeIncludesBizCode` |
| 2.3(P2) | 403 白名单只认「天数不足」 | 放宽为含「不足」（对齐设计 §4.3），「积分不足」等业务态不再误终止整轮 | `TestGrowthRedeem403InsufficientVariantNotAuth` |
| 2.4(P2) | `max_open_count` 显式 0 仍强行开盒 | 区分「字段缺失」（兜底 1）与「显式 <1」（尊重配额跳过，不发写请求） | `TestGrowthBuddyOpenZeroMaxSkips` |
| 2.5(P2) | 补登开启时 streak 查两次 | `stepMakeup` 缓存 days 供展示复用；**补登成功后置空缓存强制重查**（天数已变） | `TestGrowthMakeupReusesStreakForDisplay`（1 次）、`TestGrowthMakeupSuccessRequeriesStreak`（2 次） |
| 2.6(P2) | 预算只在入口检查，重试可超 deadline | 单次请求超时与重试等待均按 `time.Until(deadline)` 截断，预算耗尽不再发起网络 IO | `TestGrowthBudgetExhausted` 仍通过 |
| 2.7(P2) | GrowthCredit 为 0 时显示旧值 | `wbGrowOne` 无收益时置 nil | `TestGrowthCreditClearedWhenZero` |
| 2.8(P2) | cron 缺成长中心汇总行 | `runSigninSlot` 末尾输出「成长中心 成功 N · 失败 K」（GrowthOK 二分，未跑不计）；设计文档的「部分」态在二分模型下不存在，以本报告为准 | `TestWBGrowthDayStats` |
| 2.9(P2) | force 重跑整轮（含不可逆写）未明示 | `wbSigninOne` 注释 + README 成长中心小节明确 force 副作用 | 文档项 |

### 小问题（3/3 完成）

| # | 问题 | 修复 | 回归测试 |
|---|---|---|---|
| 2.3(全项目) | KV 过期删除无写锁，可能误删刚续期记录 | 删除挪到写锁内并**重读校验**仍过期才删 | `TestKVExpiredDeleteKeepsRenewed` |
| 2.5(全项目) | 调度 goroutine 无 panic 隔离 | `runScheduled` 顶层 recover + `runPlatform` 单账号 `signinSafe` recover（记 error 继续） | `TestSigninSafeRecoversPanic`（panic 平台两账号均被隔离为 error） |
| 2.6(全项目) | 日志清理非 UTC 时区边界差一天 | cutoff 改用 UTC 构造，与 `parseLogFileDay` 同参照系 | `TestDailyLogWriterCleanupNonUTCBoundary`（UTC-5 边界保留） |
| 2.6(全项目) | qoder 用字符串匹配判定 401 | 新增 `qoderTokenError` 类型，刷新 401/403 与活动查询 401 均返回类型化错误，`errors.As` 判定 | `TestQoderCampaigns401RefreshRetry`、`TestQoderCampaigns401RefreshDead` |

### 文档

- `.env.example`：补 `WB_GROWTH_ENABLED` / `WB_GROWTH_MAKEUP` / `WB_GROWTH_BUDGET_SECONDS` 三项及说明。
- `README.md`：配置表补三行；新增「WorkBuddy 成长中心」小节（约束、force 语义、409 运行锁行为）。

### 明确不改的项（审查已判定可接受）

- `jwtExp` 解析失败按「不过期」先用再靠 401 自愈；Trae 三组 clientID 刷新顺序与上游对齐；前端转义与加密实现无问题；P3 灰度验证项（UA/X-Domain、多账号 uid 歧义、真实接口联调）不属于代码缺陷。

---

## 3. 新增测试清单（22 项）

**wb_growth_test.go（13）**：UIDPersistedAndReused · RotatedTokenPersistedBeforeGrowth · CatchUpPersistsTokenBeforeGrowth · AuthAbortOnNonJSONAuthError · LevelTaskClaimFailure（含 2 子测试）· ActivityClaimFailureCounts · BuddyOpenZeroMaxSkips · GiftStatusServerErrorCounts · CreditClearedWhenZero · MakeupReusesStreakForDisplay · MakeupSuccessRequeriesStreak · Redeem403InsufficientVariantNotAuth · DescribeIncludesBizCode

**cron_test.go（新文件，6）**：ManualRunReturns409WhenBusy · RunScheduledWaitsForRunLock · SigninSafeRecoversPanic · WBGrowthDayStats · RedactRequestURI · KVExpiredDeleteKeepsRenewed

**qoder_test.go（2）**：Campaigns401RefreshRetry · Campaigns401RefreshDead

**logging_test.go（1）**：DailyLogWriterCleanupNonUTCBoundary

---

## 4. 行为变化提示（部署前知悉）

1. **手动触发可能收到 409**：定时任务执行期间，`/cron`、`/api/run-all`、`/<key>/api/run` 返回「已有签到任务在执行」；外部 cron 若把非 200 当失败告警，需把 409 视为「稍后重试」。
2. **失败口径变严**：等级任务/活动页领奖、礼包状态查询的 5xx 现在计硬失败 → `GrowthOK=false` → 下一时间点自动重试。灰度初期失败计数可能上升，这是把原先静默丢失的奖励暴露出来，属预期。
3. **日志格式**：失败描述多了 `code=` 字段；访问日志中 token/key 显示为 `***`（URL 编码后为 `%2A%2A%2A`）。
4. **定时汇总**多一行「成长中心 成功 N · 失败 K」（仅开启 growth 时）。
5. 每轮 growth 少 1 次 `/v2/accounts`（uid 落库后）；补登未用卡时少 1 次 streak 查询。

## 5. 遗留事项

- `-race` 需在有 gcc 的环境补跑（本机 Windows 无 cgo 工具链）。
- 真实服务端灰度仍按「只读探测 → P0 写 → 补登」推进；灰度期用新增的 `code=` 日志确认业务信封语义后，再决定是否把 HTTP 200 + 认证类 code 纳入终止条件。
- 全部改动仍在工作区未提交（含上一轮成长中心改动），提交/推送/打 tag 由你决定。

## 6. 复现命令

```powershell
$env:GOROOT='C:/Users/19625/.workbuddy/binaries/go/go'
$env:GOCACHE='C:/Users/19625/.workbuddy/binaries/go/cache'
$env:PATH="C:\Users\19625\.workbuddy\binaries\go\go\bin;$env:PATH"
go -C 'D:\文档\github\workbuddy-daily' vet ./...
go -C 'D:\文档\github\workbuddy-daily' test -count=1 -v ./...
```