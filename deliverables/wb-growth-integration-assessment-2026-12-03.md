# WorkBuddy 成长中心能力集成可行性评估

> 调研对象：[88lin/workbuddy-auto-signin](https://github.com/88lin/workbuddy-auto-signin)（MIT，Python，2855 stars，最近提交 2026-12-02）
> 目标项目：workbuddy-daily（Go 单二进制，NAS Docker 部署，scratch 镜像）
> 评估日期：2026-12-03

---

## 结论

**可以集成，且本项目的架构比上游更适合 NAS 运行。** 关键差异：上游必须读取本机桌面端凭据文件、并调用客户端 Electron 运行时解密 `$wbEncrypted` 信封；本项目自己持有 refreshToken、可独立换取 accessToken，**不需要 Python、Node、Electron 或桌面客户端**。

可搬运的核心是「成长中心」一整套纯 HTTP 接口——鉴权仅需 `Authorization: Bearer <accessToken>` + `X-User-Id` + `UA: WorkBuddy`，**无设备签名、无 HMAC、无时间戳校验**，Go 标准库即可复刻。

但有三个前置约束必须先接受，否则不建议做：

1. **Token 刷新次数（非「互踢」）**：README 推断「刷新会让客户端旧令牌失效」，但该结论从未实测（记忆 2026-10-21 明确记载「与官方客户端是否互踢：未实测」）。现状证据方向相反：用户日常使用桌面端、服务端每日签到刷新，客户端未掉线（2026-12-03 观察：凭据文件活跃更新）。因此真正要控制的是**刷新次数**，不是功能本身——growth 复用签到那次 refresh 的 accessToken，刷新次数维持 1 次/天不变。
2. **私有接口稳定性**：接口由上游从 `app.asar` 逆向所得，服务端改版即失效，没有契约保障。
3. **工作日与真实收益**：P0 约 1–1.5 人日，全量约 3–4 人日（含测试），收益是每日若干积分/能量与实物抽奖机会。

建议：**默认关闭、opt-in 开启，先只读灰度一周，再逐步打开写操作**；growth 并入现有签到槽、复用同一次 refresh 的 accessToken，**不新增独立轮询**，token 刷新次数维持 1 次/天。

---

## 一、上游项目画像

| 维度 | 事实 |
|---|---|
| 定位 | WorkBuddy 签到 + 成长中心全自动领取；附带 Qoder 每日 100 Credits（独立脚本） |
| 运行模型 | 读取本机 `workbuddy-desktop.info` → 新版 `$wbEncrypted` / sym-v1 信封交给客户端 Electron 运行时解密 → 拿 accessToken 请求 `copilot.tencent.com` |
| Token 处理 | **不处理 refreshToken**，登录与续期完全交给客户端；因此不存在互踢 |
| 多账号 | `bind` 把当前客户端凭据快照到 `accounts/`，轮转执行（同 UID 只跑一次） |
| 调度 | Windows 计划任务 / macOS launchd：每天 00:05 + 每 4 小时（轮询兼补签） |
| 时间预算 | 签到类 420s（上限 540），轮询 180s（上限 240），超预算主动收尾保证日志落盘 |
| 写操作策略 | 查询类可重试（网络/5xx 退避），补登/抽奖/领奖等写操作**不重试** |
| 接口来源 | 桌面端 `app.asar` 逆向，README 明确声明随时可能失效 |

与 workbuddy-daily 的关系：签到（状态查询 + 领取）部分**完全重叠**；Qoder 部分本项目已用 `/sash/api/v1/me/campaigns` 实现，**无增量**。真正的增量只有成长中心。

---

## 二、成长中心接口矩阵

所有路径均以 `https://copilot.tencent.com` 为 base；标注「小程序」的请求额外带 `X-Client-Platform: miniprogram`。

| # | 功能 | 方法与路径 | 幂等性 | 备注 |
|---|---|---|---|---|
| 1 | 旅行状态 | `GET /v2/activity/growth/buddy/travel/status` | 只读 | 返回 `state`(idle/traveling/arrived)、`daily_limit_reached`、`record_id`、`location`、`arrive_at` |
| 2 | 领旅行礼物 | `POST /v2/activity/growth/buddy/travel/claim` `{record_id}` | 先查后写 | 返回 `reward_credit`；成功后状态转 idle 才允许后续开盒/派出 |
| 3 | 旅行配置 | `GET /v2/activity/growth/buddy/travel/config` | 只读 | 返回 `locations[]`，取第一个 `id` |
| 4 | 派 Buddy 出发 | `POST /v2/activity/growth/buddy/travel/depart` `{location_id}` | 每日 1 次 | `403 no active buddy` 视为跳过，不算失败 |
| 5 | 任务列表 | `GET /v2/activity/growth/tasks`（桌面 + 小程序双通道） | 只读 | 按 `task_code` 跨通道去重 |
| 6 | 批量接单 | `POST /v2/activity/growth/tasks/accept` `{task_codes:[≤20]}` | 幂等 | 按 20 个一批 |
| 7 | 领任务奖 | `POST /v2/activity/growth/tasks/{code}/claim` `{}` | 先查后写 | 返回 `credit`/`energy`/`already_claimed` |
| 8 | 等级任务列表 | `GET /activity/growth/tasks`（**无 /v2 前缀**） | 只读 | 404/400 静默跳过 |
| 9 | 领等级任务奖 | `POST /activity/growth/tasks/{code}/claim` | 先查后写 | 已领/未完成跳过 |
| 10 | 新手礼包 | `POST /billing/meter/check-gift-claimed` → `POST /billing/meter/claim-gift` | 先查后写 | `active=true && claimed=false && credit_num>0` 才领 |
| 11 | 补偿积分 | `POST /billing/meter/compensation-status` → `POST /billing/meter/claim-compensation` | 先查后写 | 同上 |
| 12 | 活动任务 | `GET /portal/activity/tasks?activity_code=X`（小程序） | 只读 | 活动码来自 banner + 内置 `campaign_reporter_2026` + 环境变量 |
| 13 | 活动领奖 | `POST /portal/activity/tasks/{code}/claim?activity_code=X`（小程序） | 先查后写 | 仅 `completed_at` 或进度达标 |
| 14 | 活动横幅 | `GET /v2/activity/workbuddy/banner` | 只读 | 解析 `activity_id` 与链接里的 `activity_code` |
| 15 | 连登状态 | `GET /v2/activity/growth/streak` | 只读 | `makeup_cards` 兼容 `{balance}` 与数字两种形状；`makeup_dates` 是**已补登**记录 |
| 16 | 活跃日历 | `GET /v2/activity/growth/heatmap` | 只读 | 断点 = 当月、今天之前、score==0 |
| 17 | 使用补登卡 | `POST /v2/activity/growth/makeup-cards/use` `{target_date}` | 每轮最多 1 张 | `400 date is not broken` 视为正常竞争 |
| 18 | 兑换概览 | `GET /v2/activity/growth/redeem/summary` | 只读 | `starter/advanced/legendary_status` |
| 19 | 连登兑换 | `POST /v2/activity/growth/redeem` `{tier:"7d"/"14d"/"28d", client_token:"u-<uuid>"}` | 先查后写 | tier **必须**是档位标识；403「天数不足」是常态 |
| 20 | 抽奖机会 | `GET /v2/activity/growth/lottery/chances` | 只读 | `balance` |
| 21 | 开盲盒 | `POST /v2/activity/growth/lottery/draw` `{client_token}` | 一轮一次 | 缺 `client_token` 直接 400；实物奖需人工填地址 |
| 22 | 能量余额 | `GET /v2/activity/growth/energy` | 只读 | 仅展示 |
| 23 | Buddy 配额 | `GET /v2/activity/growth/buddy/quota` | 只读 | `affordable`、`max_open_count` |
| 24 | 能量开 Buddy | `POST /v2/activity/growth/buddy/open` `{count, client_token}` | 一轮一次 | 仅在旅行状态明确 idle 时执行 |
| 25 | 剩余积分 | `POST /billing/meter/get-user-resource-summary` `{}` | 只读 | `TotalCredits`，仅展示 |

执行顺序（上游已验证）：旅行领礼 → 任务接单/领奖（双通道）→ 等级任务 → 礼包/补偿 → 活动领奖 → 补登 → 连登兑换 → 盲盒 → 能量开 Buddy → 派出旅行。**顺序不可随意调整**：开 Buddy 会覆盖旅行记录，必须放在领礼之后；补登必须在兑换之前，否则兑换拿到的是旧连登天数。

---

## 三、运行环境适配性评估

| 维度 | 结论 | 说明 |
|---|---|---|
| 运行时依赖 | ✅ 零新增 | 纯 `net/http` + `encoding/json`；不需要 Python / Node / Electron / 桌面客户端；scratch 镜像体积不变 |
| 鉴权 | ✅ 可复刻 | Bearer + `X-User-Id` + `UA: WorkBuddy`；无签名 |
| UID 来源 | ⚠️ 需补一环 | 本项目 `Account` 未存 uid。换 token 后调 `GET /v2/accounts`（现有 `wbFetchNickname` 已解析该响应）取 uid 落库；建议新增 `UID string json:"uid,omitempty"`，**不改任何既有 JSON tag** |
| Token 生命周期 | ⚠️ 控制刷新次数 | 自持 refreshToken，每天签到实际只刷新 1 次（当天已签则 skip）。README 的「刷新即踢客户端」为未实测推断，现状未观察到掉线。设计上 growth 必须复用签到那次 refresh 的 accessToken，刷新次数保持 1 次/天不变 |
| 调度器 | ✅ 无需改造 | 现有调度器只支持「每天 HH:MM」，但 `DUMATE_KEEPALIVE_SLOTS` 已证明「6 个固定时间点」模式可用；新增 `WB_GROWTH_SLOTS` 即可 |
| 存储 | ✅ 兼容 | 账号密文结构加 uid 字段；成长中心无额外状态文件；写操作不重试，无重复提交风险 |
| 日志 | ✅ 现成 | `logging.go` 双写 + 按天切割直接复用 |
| 时间预算 | ✅ 可控 | `runScheduled` 已有 10 分钟 ctx；单账号成长中心约 25–30 个请求，按账号分配 120–180s 预算 |
| 控制台 | ✅ 可扩展 | 列表页可加成长中心摘要（余额/连签/能量）；手动触发建议加 `POST /wb/api/growth/run` |
| 风控 | ⚠️ 不可控 | 逆向接口；并入签到槽（1–2 次/天）风险最低，不照搬上游 4 小时 7 次 |
| 上游不可搬部分 | ❌ | 凭据文件发现、sym-v1 客户端解密、`bind` 快照、多账号轮转（本项目已有账号体系）、Server酱通知（本项目无通知通道，可选加） |

### 三个必须正视的约束

1. **风险变量是刷新次数，不是功能本身**。README 声称刷新会踢客户端，但从未实测；用户日常使用桌面端 + 服务端每日刷新未掉线，证据倾向于「不互踢或多链并存」。设计原则：growth 不额外刷新，复用签到得到的 accessToken，刷新次数维持 1 次/天；不做独立 4 小时轮询。若未来实测确认会踢，再退化为「二选一」并默认关闭。
2. **补登是最复杂的一段**：`makeup_dates` 是已补登记录而非待补日期；必须用 `heatmap` 的 `score==0` 推导断点，且限定当月、今天之前、活动上线之后。上游在这块踩过坑并有专门文档，Go 复刻必须把状态机与边界条件一起搬，不能只搬请求。
3. **写操作不能重试**：盲盒、兑换、补登、领奖一旦在服务端完成而客户端超时，重试即重复提交。上游的策略是「查询可重试、写操作绝不重试」，必须原样保留。

---

## 四、集成设计（文件级改动）

| 文件 | 改动 | 规模 |
|---|---|---|
| `wb_growth.go`（新增） | 端点封装、错误分类、成长中心状态机、时间预算 | 约 600–800 行 |
| `wb.go` | 刷新令牌后取 uid 并落库；导出可复用的 accessToken 获取函数 | 约 40 行 |
| `platform.go` | `Account` 新增 `UID`（新增 tag，不动旧 tag）；新增可选接口 `growther` | 约 15 行 |
| `config.go` | `WB_GROWTH_ENABLED`（默认 off）、`WB_GROWTH_SLOTS`（默认 3 个时间点）、`WB_GROWTH_BUDGET_SECONDS` | 约 30 行 |
| `cron.go` | `runScheduled` 增加 growth 分派；`runWBGrowth` 遍历 wb 账号 | 约 50 行 |
| `routes.go` / `console.html`（可选） | 手动触发与摘要展示 | 约 60 行 |
| `wb_growth_test.go`（新增） | 鉴权头、业务码分类、幂等、补登状态机、预算、去重 | 约 25–30 项 |

配置建议：

```text
WB_GROWTH_ENABLED=off            # 默认关闭，显式开启
# 推荐：不新增时间点。growth 在 CRON_SCHEDULE 的签到跑完后顺序执行，
# 复用同一次 refresh 得到的 accessToken —— token 刷新次数维持 1 次/天不变。
# 如需更高频（每多一个槽 = 多一次 token 刷新），再显式启用：
# WB_GROWTH_SLOTS=15:05
WB_GROWTH_BUDGET_SECONDS=180     # 单账号预算
```

---

## 五、分期建议

| 阶段 | 内容 | 风险 | 预估 |
|---|---|---|---|
| **P0** | 只读探测 + 旅行领礼 + 连登兑换 + 新手礼包/补偿 + 等级任务 + 盲盒/能量盒 + 余额展示 | 低：写操作少且都是「先查后写」 | 1–1.5 人日 |
| **P1** | 任务接单/领奖（桌面 + 小程序双通道）+ 活动页领奖 + banner 活动发现 | 中：批量写 + 活动码变更 | 1 人日 |
| **P2** | 补登卡状态机（streak/heatmap/use 三接口 + 日历边界） | 高：状态推导复杂、有竞争条件 | 0.5–1 人日 |
| 可选 | Server酱 / Webhook 通知 | 低 | 0.5 人日 |

**不建议一次性全量移植。** 先 P0 观察一周，确认接口稳定性与风控表现，再决定是否继续。

---

## 六、风险与对策

| 风险 | 影响 | 对策 |
|---|---|---|
| 接口改版 | 功能整体失效 | 每个子步骤独立 try，失败只影响该段；错误分类保留原始 msg；README 声明非官方接口 |
| 客户端掉线 | 用户体验受损 | 不新增刷新：growth 并入签到槽复用 accessToken，不做独立轮询；README 的「互踢」表述待实测后修正 |
| 重复领取 | 数据异常/风控 | 写操作不重试；先查后写；`client_token` 用 UUID；一轮一次限制 |
| 补登误判 | 浪费补登卡 | 只认 heatmap 的当月零分历史日期；日历异常即停止并报警，不推测 |
| 高频轮询风控 | 账号受限 | 时间点错开、单账号串行、失败指数退避、不做并发 |
| 实物奖未填地址 | 奖品卡住 | 检测 `need_address`，在日志与列表提示用户去成长中心填写 |

---

## 七、验证计划

1. **单元测试**：鉴权头构造、业务码 → 状态映射、幂等跳过、补登状态机（含日历缺失/并发已补）、预算耗尽、`client_token` 唯一性。
2. **只读联调**：先用真实账号只跑 GET（status/streak/heatmap/tasks/banner/quota/energy），确认全部 200，再打开写操作。
3. **单账号灰度**：开 P0，关闭 P1/P2，观察 3 天日志与积分变化。
4. **回归**：`go vet` + `go test -count=1` 全过；确认既有签到、DuMate、Qoder、Trae 流程无回归。
5. **发布**：版本号走 `1.1.0`（新增功能、默认关闭、无破坏性变更），`version.go` ↔ tag 一致，显式 `refs/tags/v1.1.0`。

---

## 八、结论与建议

- **技术可行，架构适配良好**：本项目不需要上游那套「读本机凭据 + 客户端解密」的重资产路径，纯 HTTP 即可复刻成长中心，零新增运行时依赖。
- **收益明确但有限**：每日旅行礼物、任务积分、连登兑换、盲盒机会；不是数量级提升，属于「顺手多领」。
- **掉线风险的真实变量是刷新次数，不是功能本身**：现状（每天 1 次签到刷新 + 桌面端日常在线）未观察到掉线，因此只要 growth 复用同一次刷新、不新增轮询，就不会改变现状。真正需要避免的是「每 4 小时独立刷新」。
- **建议路径**：先做 P0（只读 + 低风险写），默认关闭；观察一周后再评估 P1，补登放最后。

（本报告所有接口与行为均来自上游源码与文档的静态阅读，未对生产账号发起任何请求；接口有效性需在灰度阶段实测确认。）
