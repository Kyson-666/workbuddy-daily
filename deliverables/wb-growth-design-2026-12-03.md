# WorkBuddy 成长中心集成设计方案

> 项目：workbuddy-daily
> 版本基线：`a7cc814` / `v1.0.8`（工作区干净时开始）
> 设计日期：2026-12-03
> 状态：待评审 → 开发 → 回归 → 交叉验证（**不推镜像、不打 tag、不改 version.go**）

---

## 1. 目标与边界

### 1.1 目标

在现有 WorkBuddy 签到流程之后，顺序执行成长中心自动领取，**复用同一次 `token/refresh` 得到的 accessToken**，不新增 token 刷新次数。

覆盖模块：Buddy 旅行（状态/领礼/配置/派出）、成长任务（桌面 + 小程序双通道）、等级任务、新手礼包、补偿积分、活动页任务、补登卡（默认关闭）、连登兑换、盲盒、能量开 Buddy、余额/能量展示。

### 1.2 明确不做

| 不做 | 原因 |
|---|---|
| 独立 4 小时轮询 | 会让 token 刷新次数翻 3 倍，无必要 |
| 独立 token 刷新 | 复用签到那次刷新即可 |
| 读本机桌面端凭据 / Electron 解密 | NAS 无桌面端，本项目自持 refreshToken |
| Python / Node 依赖 | 纯 Go 标准库 |
| Server酱通知 | 非核心，后续可选 |
| 多账号 bind 快照 | 本项目已有账号体系 |
| 推送镜像 / 打 tag / 改版本号 | 用户明确要求本轮不发布 |

### 1.3 不干扰既有功能的硬性要求

- `WB_GROWTH_ENABLED=off`（默认）时，**行为必须与 v1.0.8 完全一致**：签到流程零新增请求、零新增落库字段写入。
- 成长中心任何失败都不得改变签到结果（`LastState` / `LastOkDate` / `LastMsg` 保持签到语义）。
- 成长中心异常必须被 recover 捕获，不能让 panic 打死进程。

---

## 2. 关键设计决策

| 编号 | 决策 | 理由 |
|---|---|---|
| D1 | growth 在 `wbSigninOne` 内、签到之后执行 | 复用同一次 refresh 的 accessToken，刷新次数不变 |
| D2 | 每天最多一次（按 `GrowthDate` + `GrowthOK` 判定） | 降低请求量与风控暴露 |
| D3 | 失败可重试：`GrowthDate=今天 && GrowthOK=false` 时不跳过 | 08:10 失败可由 00:20 兜底槽重试 |
| D4 | 查询可重试（网络/5xx），**写操作绝不重试** | 避免重复领奖/重复抽奖 |
| D5 | 401/403 终止本轮 growth，但**不标记 token_dead** | 签到已成功说明 token 有效，403 多为业务权限 |
| D6 | uid 懒加载：`Account.UID` 为空时调 `GET /v2/accounts` 取，取不到则跳过 growth | 成长中心必须带 `X-User-Id` |
| D7 | 补登单独开关 `WB_GROWTH_MAKEUP`（默认 off） | 状态机最复杂、写操作不可逆 |
| D8 | 请求头对齐上游验证过的组合：`Bearer` + `X-User-Id` + `UA: WorkBuddy` | 上游实测可用；不额外加 `X-Domain` |
| D9 | 单账号预算 120s，单请求 15s | 与现有 10 分钟调度 ctx 兼容 |
| D10 | 不新增 UI：摘要写入 `GrowthMsg`，在 `Describe` 的备注里拼接展示 | 零前端改动，避免影响既有列表 |

---

## 3. 数据模型

`platform.go` 的 `Account` **只做新增字段**，不修改任何既有 JSON tag（硬约束）：

```go
// 成长中心（WorkBuddy 专属，其余平台留空）
UID            string   `json:"uid,omitempty"`            // 成长中心 X-User-Id
GrowthDate     string   `json:"growthDate,omitempty"`     // 最近一次尝试日期 YYYY-MM-DD
GrowthOK       bool     `json:"growthOk,omitempty"`       // 该日期是否全部成功
GrowthMsg      string   `json:"growthMsg,omitempty"`      // 最近一次摘要（控制台展示）
GrowthCredit   *float64 `json:"growthCredit,omitempty"`   // 本次领到积分
GrowthEnergy   *float64 `json:"growthEnergy,omitempty"`   // 能量余额
GrowthStreak   *float64 `json:"growthStreak,omitempty"`   // 连签天数
GrowthBalance  *float64 `json:"growthBalance,omitempty"`  // 积分余额
```

兼容性：旧密文记录缺少这些字段时 `json.Unmarshal` 得到零值，无需迁移；新版本写入的字段旧版本读取时忽略。

---

## 4. 接口契约

Base：`https://copilot.tencent.com`。响应信封兼容 `data` / `result` / `resp` 包裹。

### 4.1 鉴权与请求头

```
Accept: application/json
Authorization: Bearer <accessToken>
Content-Type: application/json
X-User-Id: <uid>
User-Agent: WorkBuddy
```

小程序通道额外：`X-Client-Platform: miniprogram`。

### 4.2 端点清单

| 模块 | 方法 | 路径 | 请求体 | 关键响应 |
|---|---|---|---|---|
| uid | GET | `/v2/accounts` | — | `data.accounts[].uid`（兼容 `userId` / `id`） |
| 旅行状态 | GET | `/v2/activity/growth/buddy/travel/status` | — | `state`、`daily_limit_reached`、`record_id`、`location.name`、`arrive_at` |
| 旅行领礼 | POST | `/v2/activity/growth/buddy/travel/claim` | `{"record_id":...}` | `reward_credit` |
| 旅行配置 | GET | `/v2/activity/growth/buddy/travel/config` | — | `locations[].id` |
| 旅行派出 | POST | `/v2/activity/growth/buddy/travel/depart` | `{"location_id":...}` | `location.name`、`duration_hours` |
| 任务列表 | GET | `/v2/activity/growth/tasks` | — | `tasks[]`：`task_code`、`title`、`accept_status`、`locked`、`claimed`、`progress`、`reward_credit`、`valid_end` |
| 接单 | POST | `/v2/activity/growth/tasks/accept` | `{"task_codes":[...≤20]}` | `results[]` |
| 领任务奖 | POST | `/v2/activity/growth/tasks/{code}/claim` | `{}` | `credit`、`energy`、`already_claimed` |
| 等级任务 | GET | `/activity/growth/tasks`（**无 /v2**） | — | `tasks[]`：`code`/`task_code`、`status` |
| 领等级奖 | POST | `/activity/growth/tasks/{code}/claim` | `{}` | `credit`、`already_claimed` |
| 新手礼包状态 | POST | `/billing/meter/check-gift-claimed`（**无 /v2**） | `{}` | `active`、`claimed`、`credit_num` |
| 新手礼包领取 | POST | `/billing/meter/claim-gift`（**无 /v2**） | `{}` | `credit` |
| 补偿状态 | POST | `/billing/meter/compensation-status`（**无 /v2**） | `{}` | `active`、`claimed`、`credit_num` |
| 补偿领取 | POST | `/billing/meter/claim-compensation`（**无 /v2**） | `{}` | `credit` |
| 活动任务 | GET | `/portal/activity/tasks?activity_code=X`（小程序头） | — | `tasks[]`、`progress[]` |
| 活动领奖 | POST | `/portal/activity/tasks/{code}/claim?activity_code=X`（小程序头） | `{}` | `credit` |
| 活动横幅 | GET | `/v2/activity/workbuddy/banner` | — | `activity_id`、`action.url/fallback_url` |
| 连登状态 | GET | `/v2/activity/growth/streak` | — | `streak.days`、`streak.makeup_dates`、`makeup_cards`、`launch_date`、`redemption_status.tiers[]` |
| 活跃日历 | GET | `/v2/activity/growth/heatmap` | — | `today.date`、`cells[]`：`date`、`score` |
| 用补登卡 | POST | `/v2/activity/growth/makeup-cards/use` | `{"target_date":"YYYY-MM-DD"}` | `makeup_cards.balance` |
| 兑换概览 | GET | `/v2/activity/growth/redeem/summary` | — | `starter_status`、`advanced_status`、`legendary_status` |
| 连登兑换 | POST | `/v2/activity/growth/redeem` | `{"tier":"7d","client_token":"u-<uuid>"}` | `credit_granted` |
| 抽奖机会 | GET | `/v2/activity/growth/lottery/chances` | — | `balance` |
| 开盲盒 | POST | `/v2/activity/growth/lottery/draw` | `{"client_token":"u-<uuid>"}` | `prize_name`、`need_address` |
| 能量余额 | GET | `/v2/activity/growth/energy` | — | `balance` |
| Buddy 配额 | GET | `/v2/activity/growth/buddy/quota` | — | `affordable`、`max_open_count` |
| 能量开 Buddy | POST | `/v2/activity/growth/buddy/open` | `{"count":N,"client_token":"u-<uuid>"}` | `buddy`/`name` |
| 积分余额 | POST | `/billing/meter/get-user-resource-summary`（**无 /v2**） | `{}` | `TotalCredits` |

### 4.3 业务码语义

| 场景 | 判定 | 处理 |
|---|---|---|
| 认证/权限拒绝 | 401，或非业务 403 | 终止本轮 growth，记录原因；不改签到状态 |
| 档位未解锁 | 403 且 msg 含「天数不足」/「不足」 | 跳过该档，不算失败 |
| 无 Buddy | 403 且 msg == `no active buddy` | 跳过派出，不算失败 |
| 无抽奖次数 | 400/业务码且 msg 含 `insufficient|not enough` + `chance|balance`，或 `no chance` | 常态，不算失败 |
| 日期无需补登 | 400 且 msg == `date is not broken, no makeup needed` | 跳过，不算失败 |
| 服务端抖动 | 5xx / 网络错误 | 硬失败，计入 `GrowthOK=false` |
| 预算耗尽 | 本地判定 | 停止后续，计入硬失败 |

### 4.4 client_token

`"u-" + UUIDv4`，由 `crypto/rand` 生成（16 字节，设置 version/variant 位）。服务端只做幂等去重，不校验格式；**缺失会导致抽奖 400**。

---

## 5. 执行流程与顺序

```
runWBGrowth(ctx, acct, accessToken):
  1. 若 !cfg.GrowthEnabled → 直接返回（零请求）
  2. 若 acct.GrowthDate == today && acct.GrowthOK → 跳过（零请求）
  3. uid := ensureUID()；为空 → 记录失败并返回（不影响签到）
  4. travel := stepTravel()        // status；arrived 则 claim
  5. stepTasks()                   // 桌面 + 小程序，accept ≤20/批，逐个 claim
  6. stepLevelTasks()              // 无 /v2
  7. stepGifts()                   // 新手礼包 + 补偿
  8. stepActivities()              // banner → activity_code → 任务领奖
  9. if cfg.GrowthMakeup → stepMakeup()   // 默认关闭
 10. stepRedeem()                  // 7d/14d/28d
 11. stepLottery()                 // 一轮最多 1 次
 12. if travel == idle → stepBuddyOpen()   // 能量开 Buddy
 13. if travel == idle && !dailyLimit → stepDepart()
 14. stepDisplay()                // energy / streak / 余额
 15. 汇总：GrowthDate=today；GrowthOK=(hardFailures==0)；GrowthMsg=摘要
```

**顺序不可调整的原因**：

- 开 Buddy 会覆盖旅行记录 → 必须晚于「领旅行礼物」。
- 补登会改变连登天数 → 必须早于「连登兑换」，否则兑换用旧天数判断档位。
- 抽奖机会来自连登兑换 → 兑换在前、抽奖在后。
- 派出旅行必须在最后，否则会覆盖在途/待领礼物。

### 5.1 各步骤实现要点

**stepTravel**
- `state` 仅接受 `idle` / `traveling` / `arrived`；无法识别 → 记录硬失败，并禁用 open/depart。
- `arrived`：用 `record_id` 调 claim；成功后把 state 视为 `idle`。
- `daily_limit_reached=true && idle` → 跳过**派出**，记录「今日名额已用完」；能量开 Buddy 不受影响（消耗的是能量，与旅行名额无关，对齐上游行为）。

**stepTasks**
- 桌面通道必须成功；小程序通道 400/403/404 视为「该通道不可用」，跳过。
- 去重键：`task_code`（跨通道只处理一次）。
- accept：`accept_status == "not_accepted" && !locked`，每批 ≤20。
- claim：`!locked && !claimed && accept_status != "claimed"`，且 `accept_status == "completed"` 或 `progress.current >= progress.target (>0)`。
- 单条失败不中断整段；认证失败才终止。

**stepLevelTasks**
- 404/400 静默跳过；`status in (claimed, locked)` 跳过；未完成跳过。

**stepGifts**
- 状态接口必须 `active == true` 且 `claimed in (false,0)` 且 `credit_num > 0` 才发领取请求。
- 400/403/404 静默跳过（企业号可能不支持）。

**stepActivities**
- 活动码来源：`banner.activity_id` + banner 链接中的 `activity_code` + 内置 `campaign_reporter_2026`。
- 仅处理 `enabled != 0` 且（`completed_at` 非空 或 进度 ≥ 目标）且 `claimed_at` 为空的任务。

**stepMakeup（默认关闭）**
- `makeup_cards` 兼容 `{balance:N}` 与数字两种形状。
- 无卡直接跳过，不查日历。
- `today` 取 heatmap 的服务端日期；`start = max(当月1日, launch_date, 2026-06-17)`。
- 候选：`start <= date < today && score == 0 && date ∉ makeup_dates`，倒序（最近优先）。
- 每轮最多 1 张；写请求不重试；`date is not broken` 视为正常竞争并停止本轮补登。
- 结构异常（缺 today/cells、分数非法、同日期冲突）→ 停止补登并记硬失败，**不猜测**。

**stepRedeem**
- tier 固定 `7d` / `14d` / `28d`；状态字段 `starter_status` / `advanced_status` / `legendary_status`。
- 状态为空、`claimed`、`locked` 都跳过；其余视为可兑换尝试。
- `403 天数不足` 先于认证判断，避免误终止整轮。

**stepLottery**
- `balance <= 0` 跳过；`> 0` 只抽 1 次；实物奖（`need_address`）在摘要里提示用户去填地址。

**stepBuddyOpen**
- 仅 `travel == idle` 才执行；`count = min(affordable, max_open_count)`，且 ≥1。

**stepDepart**
- 仅 `travel == idle && !daily_limit`；取 `locations[0].id`；`no active buddy` 跳过。

---

## 6. 集成点

### 6.1 `wb.go` — `wbSigninOne`

```
today := bjDay(...)
needGrowth := a.cfg.GrowthEnabled && !(acct.GrowthDate == today && acct.GrowthOK)

if !force && acct.LastOkDate == today && acct.LastState != "error" {
    if !needGrowth {
        return skipped            // 与 v1.0.8 完全一致
    }
    // 仅补跑 growth：refresh 一次，不签到
    tokens := refresh()
    if refresh 失败 → 保持 skipped 语义，记录 growth 失败，不标 token_dead
    runGrowth(tokens.AccessToken)
    wbPut
    return skipped（msg 带 growth 摘要）
}

tokens := refresh()              // 原有逻辑
...签到...
if a.cfg.GrowthEnabled {
    runGrowth(tokens.AccessToken)   // 复用同一 accessToken
}
wbPut
```

**关键点**：`runGrowth` 用 `defer recover` 包裹；任何返回都不修改 `LastState/LastMsg/LastOkDate`。

### 6.2 `wb.go` — `Describe`

```
SignedToday 分支：
  msg := acct.LastMsg
  if acct.GrowthMsg != "" { msg = joinNonEmpty(msg, acct.GrowthMsg) }
  return "已签", "ok", msg
```

不改前端，不新增指标列。

### 6.3 `config.go`

```go
GrowthEnabled      bool   // WB_GROWTH_ENABLED，默认 false
GrowthMakeup       bool   // WB_GROWTH_MAKEUP，默认 false
GrowthBudgetSecond int    // WB_GROWTH_BUDGET_SECONDS，默认 120
```

校验：预算范围 30–600，非法值报错退出（与现有配置风格一致）。

### 6.4 `cron.go`

- `runSigninSlot` 在 wb 汇总后输出一行：`成长中心 成功 N · 部分 M · 失败 K`。
- 不新增调度槽，不新增 ticker。

### 6.5 `main.go`

启动横幅增加一行（仅当开启）：`成长中心   已开启（签到后执行，预算 120s；补登 off）`。

---

## 7. 幂等与重试

| 操作 | 可重试 | 说明 |
|---|---|---|
| 所有 GET | 是（网络/5xx，最多 2 次退避） | 只读 |
| accept / claim / draw / redeem / makeup / depart / open | **否** | 服务端可能已处理 |
| growth 整轮 | 是（下一签到槽） | 依据 `GrowthDate + GrowthOK` |
| 同日重复触发 | 跳过 | `GrowthOK=true` 时；`force=1` 可强制 |

---

## 8. 失败与告警

- 硬失败（记 `GrowthOK=false`，次日/下一槽重试）：5xx、网络错误、预算耗尽、结构异常、uid 缺失。
- 业务常态（不计失败）：天数不足、无 Buddy、无抽奖次数、无需补登、通道不支持、礼包不活跃。
- 认证失败：终止本轮，日志给出明确原因；不修改签到状态。
- 日志前缀统一 `[growth]`，摘要包含：领礼积分、任务数、兑换档位、盲盒结果、能量、连签、余额、失败原因。

---

## 9. 回滚

| 层级 | 操作 |
|---|---|
| 功能级 | `WB_GROWTH_ENABLED=off` → 回到 v1.0.8 行为（skip 分支零请求） |
| 补登级 | `WB_GROWTH_MAKEUP=off`（本来就是默认） |
| 代码级 | 新增字段为可选，旧二进制读取新记录不受影响；可直接回退镜像 |

---

## 10. 测试口径（交叉验证用）

### 10.1 单元测试（新增 `wb_growth_test.go`，目标 ≥ 25 项）

1. 开关关闭 → 零请求（mock server 记录调用次数为 0）。
2. `GrowthDate=today && GrowthOK` → 跳过，零请求。
3. uid 已存在 → 不调 `/v2/accounts`。
4. uid 缺失 → 调 `/v2/accounts` 并解析 `uid` / `userId` / `id` 三种字段。
5. uid 取不到 → 跳过 growth，签到结果不受影响。
6. 请求头：`Authorization`、`X-User-Id`、`UA: WorkBuddy`、`Accept`。
7. 旅行 arrived → claim 带 `record_id`，积分累加。
8. 旅行 idle + daily_limit → 不发 open/depart。
9. 旅行 state 非法 → 硬失败且不 open/depart。
10. 任务 accept 分批（25 个 → 20 + 5）。
11. 任务 claim 条件：completed 可领、进度达标可领、locked 跳过、claimed 跳过。
12. 小程序通道 403 → 跳过且不算失败。
13. 等级任务 404 → 静默跳过。
14. 礼包 `active=false` → 不发领取请求。
15. 礼包 `claimed=true` → 不发领取请求。
16. 补偿 `credit_num=0` → 不发领取请求。
17. 活动任务：`claimed_at` 非空跳过；进度达标才领。
18. 补登关闭 → 不调 streak/heatmap。
19. 补登无卡 → 不调 heatmap。
20. 补登候选：当月、今天前、score==0、排除 makeup_dates，倒序取 1 张。
21. 补登 `date is not broken` → 不算失败。
22. 补登日历结构异常 → 记硬失败且不发写请求。
23. 兑换：`claimed/locked/空` 跳过；可兑换发 `tier:"7d"`。
24. 兑换 403 天数不足 → 跳过该档，不终止其他档。
25. 抽奖 balance=0 → 不发 draw；balance>0 → 只抽 1 次。
26. 抽奖缺 client_token → 断言请求体包含非空 `client_token`。
27. 能量开 Buddy：affordable=0 → 不发；travel!=idle → 不发。
28. 派出：daily_limit → 不发；`no active buddy` → 不计失败。
29. 预算耗尽 → 停止后续请求。
30. 写操作不重试：mock 返回 500，断言只调用 1 次。
31. 5xx → `GrowthOK=false`；同日再跑会重试。
32. 401 → 终止本轮，后续端点零调用。
33. growth 失败不影响签到的 `LastState/LastOkDate/LastMsg`。
34. `Describe` 拼接 GrowthMsg 不影响原有「已签」语义。

### 10.2 回归

- `go vet ./...` 干净。
- `go test -count=1 ./...` 全量通过（基线 75 项 + 新增）。
- 平台数断言仍为 4。
- `WB_GROWTH_ENABLED=off` 下 `wbSigninOne` 的请求序列与 v1.0.8 一致（用 mock 断言调用路径集合）。
- 既有 Trae/Qoder/DuMate 用例全部通过。

### 10.3 不做

- 不访问真实账号（避免擅自杀签/领奖）。
- 不推镜像、不打 tag、不改 version.go。
- 不做真实接口联调（留待用户灰度）。

---

## 11. 交付物

| 交付物 | 路径 |
|---|---|
| 设计文档 | `deliverables/wb-growth-design-2026-12-03.md` |
| 实现 | `wb_growth.go` + `wb.go` / `platform.go` / `config.go` / `cron.go` / `main.go` 改动 |
| 单元测试 | `wb_growth_test.go` |
| 测试报告 | `deliverables/wb-growth-test-report-2026-12-03.md` |

## 12. 未决与风险

1. **UA 差异**：上游用 `WorkBuddy`，本项目签到用 `workbuddy-signin-worker/1.0`。growth 采用上游口径；若灰度出现 401，优先尝试补 `X-Domain: copilot.tencent.com`。
2. **`/v2/accounts` 多账号歧义**：响应可能包含同一登录态下的多个账号；实现取第一个非空 uid，若灰度发现取错，再按昵称/邮箱匹配。
3. **接口稳定性**：全部为逆向接口，改版即失效；每个步骤独立降级，不影响签到。
4. **无法离线验证真实服务端**：本轮全部用 httptest 模拟，接口契约以源码阅读为准，灰度阶段需逐端点确认。
