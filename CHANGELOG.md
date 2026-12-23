# 更新日志

完整版本历史；README 只保留最近三个版本。

### v1.1.5（2026-12-23）

**修复 DuMate 签到被上游 410105 拒绝（真根因不是版本过旧，而是请求体缺 `riskContext`）。**

- **根因（实网矩阵实测）**：上游 410105 的真门槛是请求体是否带 `riskContext` 字段——
  不带（含 `null`）时上游只放行 `1.0.98`~`1.0.103` 版本白名单；带上（哪怕 `{}`）后放行
  `1.0.98` 以上的任意合法版本。v1.1.2 只加了 `dumate-version` 头，v1.1.4 起自动拉
  `latest.yml` 取 `1.0.104`（落在白名单外），于是必然 410105；410105 触发的版本强制刷新
  恰好取到最新的白名单外版本，形成「刷新后仍 410105」的死局。
- **修复**：领取（POST loginBonus）请求体带 `riskContext`，结构对齐官方客户端
  `{app:"universe", js_env:"h5", jt:"500d9b9f70", z:"", oz:"", ver, ua, baiduid?}`；
  `jt` 为 banti 风控 SDK 固定 sak，`z`/`oz` 风控 token 留空即可（实测能过闸门）。
- **版本下界保护**：`latest.yml` 异常回落低于 `1.0.98` 时不采用拉到的值，走回退兜底，
  避免上游发版把版本顶出白名单导致整体失效。
- **验证**：Go 单测全绿（含反向验证：改坏 riskContext 后用例变红）；`z`/`oz` 留空为
  当前实测口径，上游未来若校验非空需实现 banti SDK token 获取。

### v1.1.4（2026-12-21）

**Loomy 全面切到 v2 workspace 协议：修复「每日签到」语义与短信登录失效，新增 Cookie 粘贴登录。**

- **修复短信登录 210105**：本机 Loomy 客户端 2.0.2 已弃用旧账号服务的短信链路（sendMsgCode/checkCode 必然返回 210105）。v1 短信登录已删除并给出明确提示；新版短信走 workspace 挑战链路（sms-challenges → 人机验证页 → sms-code → auth/login）。
- **修复签到语义**：此前把 first-login（登录奖励）当每日签到、把真正的 daily-check-in 当可选尝试。现在统一走 v2：points-summary 幂等判断 → 未签才 daily-check-in，只认 dailyCheckIn.status=="claimed" && businessDate==今天 才算完成；first-login 每日最多一次、失败静默。余额解析为 permanent + daily。
- **v2 认证**：token: <session> 头（或 Cookie），X-Loomy-Client: loomy-desktop/2.0.2；不再发 Authorization / loomy-version / macOS UA。旧账号服务（getPuKey / byPwd）保留用于密码登录与自动续期。
- **登录方式**：控制台 Loomy 卡片改为「密码登录（推荐）/ 粘贴 Cookie（v2）/ 短信挑战（未实测）」，旧版粘贴 session 折叠保留。
- **错误分类**：401→登录失效；409 FREE_REWARD_VERIFICATION_REQUIRED→提示需安全验证（不判失效、不写今日已签）；429→限流；其余按上游 error + code。脱敏改为按字段/头名上下文擦除。
- 新增 LOOMY_API_BASE / LOOMY_CLIENT_IDENTITY；旧账号服务变量保留并注明用途。

### v1.1.3（2026-12-21）

**Loomy 支持手机号+密码 / 短信验证码登录，密码账号可自动续期。**

- **账号服务协议层**：9 行 HMAC-SHA1 签名、RSA-PKCS1v15 密码加密、
  `getPuKey` / `byPwd` / `sendMsgCode` / `checkCode` 四接口。签名与官方客户端实现
  **逐字节比对通过**（覆盖 `!'()*`、中文、尾部斜杠、空 body、空 query 等边界）。
- 控制台 Loomy 卡片提供「手机号+密码」与「短信验证码」两种方式，粘贴 session 折叠进「高级」，
  老流程不变。新增 `POST /loomy/api/login/sms` 发码端点（注册表可选接口 `loginCodeSender`，
  未实现的平台返回 404）。
- **密码账号自动续期**：密码加密后存进账号，session 失效（`100002` / 401 / 403）时自动重登换 session。
  短信账号不存密码，约 14 天后需重新登录（账号行会标注）。
- 密码 / session / 密钥在错误文案与日志中统一擦除；`Account` 既有 JSON tag 未改动。
- 平台注册表与签到逻辑未改动；原有 4 平台与粘贴 session 流程不受影响。

### v1.1.2（2026-12-21）

**新增 Loomy（讯飞）平台；修复 DuMate 被上游版本校验拒绝导致签到失败。**

- **新增 Loomy 平台**：粘贴 session 登录（有效期 14 天），支持多账号（按 `userid` 去重）。
  签到走 `POST /api/v1/points/first-login`（每日登录赠送），只读查余额走 `GET /api/v1/points/records`；
  写操作不重试、只读可重试一次；`100002` 判登录失效、`100001`（上游接口未开放）判普通错误、不误标失效。
  `points/daily-check-in` 实测上游返回「资源不存在」，仅作可选尝试且失败静默，不影响签到结论。
- **修复 DuMate 签到被拒（重要）**：百度自 12-20 起在 `loginBonus` 上新增客户端版本校验，
  缺版本头会返回 `410105`「您当前版本无法参加此活动，请更新成最新版本」。现在请求带
  `dumate-version`（自动从官方更新源 `latest.yml` 取最新版，24 小时缓存，抓取失败回退内置值）
  与 `X-Dumate-Client-Type: desktop`；遇 `410105` 会强制刷新版本号并重试一次。
  **已在真实账号上验证恢复签到。**
- 平台数 4 → 5；原有 Trae / WorkBuddy / Qoder / DuMate 的实现与测试未改动。

### v1.1.1（2026-12-03）

**修复成长中心「派 Buddy 去X（0 小时后回）」的时长显示。**

- **根因**：上游 `duration_hours` 顶层返回 0（占位值）。上游 Python 的 `or` 把 0 当 falsy，
  会继续 fallback 到 `location.duration_hours`；Go 侧用 `firstNonEmpty` 把 `"0"` 当成了有效值。
- **修复**：0 与空串一律视为「没有值」，依次尝试顶层、地点对象、`duration` 字段，
  最后用 `arrive_at - server_now` 估算；仍取不到时省略时长。
- **可观测**：取不到时长时会打印 `[growth] 派 Buddy 响应未含时长：data keys=[…]，location keys=[…]`，
  便于按真实结构继续适配（只打键名，不含字段值）。
- 顺带修正毫秒时间戳判定：按时间戳量级（而非差值）判断单位，避免 4 小时被算成 4000 小时。

### v1.0.10（2026-12-03）

**修复成长中心「派 Buddy 失败：HTTP 400 invalid request」。**

- **根因**：上游 `location_id` / `record_id` 是数字，v1.0.9 把标识符统一转成了字符串，
  序列化为 `"location_id":"123"` 后被服务端按类型校验拒绝（`400 invalid request`）。
- **修复**：按原始 JSON 类型透传——数字仍是数字，字符串仍是字符串。
  影响范围：v1.0.9 上「领旅行礼物」与「派 Buddy」都可能失败，其余成长中心功能不受影响。
- **可观测**：派出前日志会打印 `[growth] 派 Buddy：location_id=<值>（<类型>）`，
  便于确认上游返回的是数字还是字符串。

### v1.0.9（2026-12-03）

**新增 WorkBuddy 成长中心自动领取（默认关闭）；修复调度阻塞、并发读改写与一批健壮性问题。**

- **成长中心**：签到后复用同一次令牌刷新，自动领旅行礼物、每日/等级任务、新手礼包与补偿、
  活动页奖励、连登兑换，开盲盒与能量盒，最后派 Buddy 旅行。写操作一律不重试，
  401/403（非业务态）立即终止本轮；**任何失败都不影响签到本身**。
  开关 `WB_GROWTH_ENABLED`（默认关）、补登 `WB_GROWTH_MAKEUP`（默认关）、
  单轮预算 `WB_GROWTH_BUDGET_SECONDS`（默认 120，允许 30–600）。
- **调度修复**：槽位改为异步分派 + 全局运行锁，保活或长任务不再挤掉签到槽；
  已有任务执行时，手动触发（`/cron`、`/api/run-all`、`/<key>/api/run`）返回 `409`。
- **并发修复**：账号读-改-写加运行锁，定时与手动触发不再互相覆盖；
  单账号 panic 隔离为 error，不影响其余账号。
- **健壮性**：等级任务/活动页领奖失败不再被吞（5xx 计失败、4xx 静默）；
  `max_open_count=0` 不再强行开盒；补登复用 streak 查询并在补登成功后重查；
  KV 过期删除加写锁并重读校验；日志清理时区边界修正；Qoder 401 改为类型化错误判断。
- **安全**：访问日志中的 `token` / `key` 参数值脱敏为 `***`。
- **部署注意**：手动触发可能返回 409，外部 cron 请视为「稍后重试」；
  灰度期失败计数可能比旧版高，这是把原先静默丢失的奖励暴露出来，属预期。

### v1.0.8（2026-12-01）

**移除浏览器插件，DuMate 改为粘贴 Cookie 登录；按 SigninHub 实测口径修正请求头与保活方式。**

- **删除全部插件能力**：`extension/`、`dumate-extension/`、打包脚本、`/dumate/extension/*`
  静态托管路由、`DUMATE_EXTENSION_DIR`、镜像内置扩展包与宿主目录播种逻辑全部移除——
  **启动不再安装或播种任何插件**，compose 里也不用再挂 `dumate-extension` 卷。
- **DuMate 登录改为控制台粘贴 Cookie**（新登录形态 `paste`）：`console.bce.baidu.com`
  登录后复制整行 Cookie（或 cURL / cookie JSON），服务端先**只读验证签到状态**再入库；
  `bce-user-info` 相同的账号重复粘贴只更新 Cookie，不重复建号。
- **补齐请求头（关键修复）**：按 SigninHub 的实测口径补上 `csrftoken`（= `bce-user-info`
  去外层引号）、`X-Requested-With: XMLHttpRequest`，并把 `Origin/Referer` 固定为控制台域名。
  缺 `csrftoken` 会被网关打回登录页，这是此前「莫名掉线」的常见原因之一。
- **删除 app token 换取链路**（`/api/dumate/app/token/get` 与 `DUMATE_KEEPALIVE_REFRESH_TOKEN`）：
  这家的会话就是 Cookie，token 与签到无关，换 token 只会多一条会失败的链路。
- **保活口径改为「持续使用会话」**：仍默认每 4 小时只读 `loginBonusInfo`；失效判定按响应结构
  （`200+HTML`、`200 非 JSON`、`message.redirect`、`401/403`），`5xx` 只记日志、不再冤枉账号。
- **签到前置判定**：`hasIssued=true` 直接判「已签」且**不发写请求**；未签才 POST，随后复读确认。
- **迁移说明**：已有账号保存的 Cookie 已含 `BDUSS` / `bce-user-info`，**无需重新登录**；
  compose 里的 `DUMATE_EXTENSION_DIR` 与宿主扩展目录可直接删除。

### v1.0.7（2026-11-30）

**新增日志文件持久化：容器日志之外双写一份到数据目录，按天切割。**

- **日志文件持久化**：所有日志在写 `docker logs` 的同时，追加写入
  `<DATA_DIR>/logs/checkin-YYYY-MM-DD.log`（compose 场景即宿主 `./data/logs/`），
  **容器重建、镜像升级都不丢**——排查 DuMate 登录/掉线不再只靠会过期的容器日志。
  按 `TZ`（默认 Asia/Shanghai）的日期切割，重启追加不清空，跨天自动关旧开新；
  默认保留 14 天（含今天），跨天自动清理更早的文件。三个开关：`LOG_DIR`
  （默认 `<DATA_DIR>/logs`）、`LOG_KEEP_DAYS`（默认 14，`0` = 不清理）、
  `LOG_FILE`（`off`/`0`/`false`/`no` 关闭文件日志）。写文件失败**只降级为「仅容器日志」
  并在启动日志提示**，不影响签到功能。新增 `logging_test.go` 9 项。

### v1.0.6（2026-11-17）

**修复 DuMate 二次校验被提前关闭、登录失败无回调、账号仍会掉线三个问题。**

- **二次校验不再被提前关闭（扩展）**：登录判据从「只看 cookie 签名」升级为
  **URL + 身份签名双判据**（`isLoginLandingUrl` + `loginCompletionFrom`，判据本体在 `identity.js`，
  与契约测试共享）。账号密码通过后 BDUSS/PTOKEN 就会写入并稳定，旧判据会在二次校验
  （短信/滑块）完成前判定「登录完成」→ 强行打开 console 页把用户带离校验页 → 回传失败 →
  连登录页一起关掉。现在只有标签页**离开登录域**（redirect 落到 console.bce.baidu.com）
  且签名稳定才算完成；稳定窗口同步从 2s 提到 6s。
- **失败不再毁尸**：回传/握手失败时只回收 console 辅助页、**保留登录页**，提示用户在原页面
  完成登录后重试（旧代码会把登录标签页一起关掉）。
- **登录失败有回调了**：扩展回传时先取控制台的登录会话 id（`GET /dumate/api/login/current`），
  随 `/login/claim` 一并提交。控制台的「添加账号」轮询从此能立刻看到「登录失败：<原因>」，
  不再干等 30 分钟后只显示「会话已过期」。旧版扩展不带 id 时由服务端用「最近一次会话」兜底。
- **保活升级为「换 token + 只读探活」**：DuMate 账号仍会掉线的根因是对照 buddy-proxy 发现的——
  那边把 app token 当**缓存**，请求前检查、临期就用 cookie 重换（另有 5 分钟巡检），
  「持续用 cookie 换 token」本身就是保活。本次在每个保活点增加一次
  `GET /api/dumate/app/token/get`（GET、上游无写操作）。开关 `DUMATE_KEEPALIVE_REFRESH_TOKEN`，
  默认开；填 `off` 回到纯只读。token 接口抽风（非 401/403）不会把账号冤枉成「登录失效」，
  活性仍以只读探活为准。
- 扩展 `manifest.json` 版本 1.0.5（判据与流程变更），**升级时请删掉宿主
  `/data/extension/dumate-extension.zip` 再重启容器**，否则拿到的是旧扩展包。
- 契约测试扩到 81 项，新增 **VM 沙箱冒烟**（模拟 classic service worker 顶层求值），
  堵上「只测 Node 分支、漏测 worker 分支」的盲区。

### v1.0.5（2026-11-17）

**修复 DuMate 绑定时的误导报错；手动粘贴更宽容。**

- **根因**：无有效 cookie 时，`console.bce.baidu.com/api/dumate/**` 返回 **302** 跳转到
  `login.bce.baidu.com`；Go 的 http 客户端默认跟随跳转，最终拿到 **200 + 登录页 HTML**。
  原判定只查 `status != 200 || code != 0` —— 状态是 200、响应里又没有 `code` 字段（被当成 0），
  两个条件都不成立，于是落到「token 响应缺少 token 字段」，把排查方向完全带偏。
- **修复**：新增「被重定向到登录页 / 返回非 JSON」的识别，在 **token 换取、签到状态查询、签到提交**
  三处上游调用统一归一为「登录态失效」——控制台显示「登录态失效」，绑定时提示
  「登录态已失效，请重新登录（上游把请求重定向到了百度登录页）」。
- **绑定前本地自检**：缺 `bce-session` / `bce-sessionid` 时直接点名缺哪条，并列出实际解析到的
  cookie 名，且不再发无意义的上游请求。
- **粘贴容错**：支持整行 `Cookie:` 前缀、以及 DevTools 的「Copy as cURL」整段（`-H` 与 `-b` 两种形态）。
- 上游返回 200 但不给 token 时，错误信息会带上游原文，便于定位。
- 扩展包未变（`manifest` 仍 1.0.4），**本次升级无需删宿主旧 zip**。

### v1.0.4（2026-11-16）

**新增 DuMate 独立会话保活；扩展登录判据抽为共享实现。**

- **DuMate 会话保活（默认开启）**：固定每 4 小时（每天 6 次）用 cookie **只读**打一次
  `GET /api/dumate/points/loginBonusInfo`，把 24 小时内的最大间隔压到 4 小时。
  只读、幂等、无副作用：不发 `POST /loginBonus`（不签到），不写积分 / cookie / 签到日期；
  唯一的写操作是 cookie 失效（上游 401/403）时把账号标成「登录失效」。
  **只针对 DuMate**，不会给 Trae / WorkBuddy / Qoder 发任何请求（避免把它们带进限流）。
  开关 `DUMATE_KEEPALIVE_SLOTS`，默认 `00:05,04:05,08:05,12:05,16:05,20:05`，`off` 可关。
- 定时任务分派改为三类（令牌保活 > 签到 > DuMate 保活），配置层新增 `SigninSlots` 与并集去重。
- **扩展登录判据抽到 `identity.js`**：`background.js` 改为 `importScripts` + 纯状态机
  `createLoginDetector`，MV3 classic worker 与 Node 共用同一份判据；契约测试由 9 项扩到 32 项并接入 CI。
- 扩展 `manifest.json` 版本 1.0.4。

> 升级提醒：镜像内置的扩展包只在扩展目录为空时播种一次。已在用的实例，
> 需先删掉宿主 `/data/extension/dumate-extension.zip` 再重启容器，才会拿到新包。
>
> 注意：`DUMATE_KEEPALIVE_SLOTS` 默认开启后，`CRON_SCHEDULE=off` 不再等于关闭调度器，
> 需同时设 `DUMATE_KEEPALIVE_SLOTS=off` 才会全关。

### v1.0.3（2026-11-13）

**修复「登录第二个账号时，百度页面刚打开就被关掉」。**

- 根因：原判据 `hasLoginTrace()` 只判断「浏览器里有没有百度登录痕迹」。已登录账号 A 时再添加账号 B，
  第一轮轮询立刻命中 A 的残留 cookie → 直接进握手并关掉标签页，回传的还是 A。
- 修复：改为**身份签名基线比对**。启动时先记录 `bce-session` / `BDUSS` / `bce-login-accountid` 等
  身份类 cookie 的签名，只有签名相对基线**发生变化且连续两次采样一致**（`STABLE_MS=2s`）才算本次登录完成。
- 超时提示补充了「该账号已在此浏览器登录过」的可操作指引（先退出或换无痕窗口）。
- 新增 `testdata/extension-identity-signature.test.js` 契约测试（9 项），并接入 CI；
  若判据被改回「有痕迹即可」，CI 直接失败。
- 扩展 `manifest.json` 版本 1.0.3。

> 升级提醒：镜像内置的扩展包只在扩展目录为空时播种一次。已在用的实例，
> 需先删掉宿主 `/data/extension/dumate-extension.zip` 再重启容器，才会拿到新包。

### v1.0.2（2026-11-13）

**修复浏览器扩展在真实浏览器中无法启动登录的问题。**

- 修复 `chrome.permissions.request` 报 `This function must be called during a user gesture`：
  MV3 的动态权限申请必须在用户手势内发起，原实现在 service worker 里调用（跨进程后手势失效）。
  改为在扩展弹窗的点击处理器里直接申请，service worker 只做 `permissions.contains` 检查。
- 修复匹配模式带端口导致 `Invalid value`：Chrome 的 match pattern 不支持端口，
  原实现把 `https://host:60005` 直接拼成 `...:60005/*`。现按 `scheme://hostname/*` 生成，
  host 权限本身覆盖该主机全部端口，反代端口不再是障碍。
- 扩展 `manifest.json` 版本升到 1.0.2。

> 升级提醒：镜像内置的扩展包只在扩展目录为空时播种一次。已在用 v1.0.1 的实例，
> 需先删掉宿主 `/data/extension/dumate-extension.zip` 再重启容器，才会拿到新包。

### v1.0.1（2026-11-13）

**新增第四个平台 DuMate（百度搭子）。**

- 签到接口实测确认：`POST console.bce.baidu.com/api/dumate/points/loginBonus`（Cookie 认证），
  状态查 `loginBonusInfo`；每日 +500 积分，`hasIssued==true` 时**不发 POST**，签到后回查复读验证。
- 登录走**浏览器扩展**：用户只登录，扩展读 httpOnly cookie、后台完成 CAS 会话握手、回传本服务；
  服务端用 cookie 换 app token 加密入库。扩展包由服务自身托管在 `/dumate/extension/`，
  任何机器打开控制台都能下载安装。
- 多账号天然支持：每账号独立 cookie，重复登录同一账号只更新不重复建号。
- 部署新增 `DUMATE_EXTENSION_DIR` 与 `./dumate-extension:/data/extension` 卷，
  扩展包持久化到宿主目录，换扩展不需重建镜像。
- 新增 `version.go` 作为版本号单一来源，启动日志打印版本。
- 发布流程改为**只在版本 tag 上构建镜像**，只推 `vX.Y.Z` + `latest` 两个 tag（不再推 sha tag）。

### v1.0.0（2026-11-13）

首个带版本号的基线：平台注册表驱动架构，内置 Trae / WorkBuddy / Qoder 三个平台。

---
