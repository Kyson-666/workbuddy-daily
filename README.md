# Trae + WorkBuddy + Qoder + DuMate 每日签到 · 自托管 Docker 版

[![docker](https://github.com/Kyson-666/workbuddy-daily/actions/workflows/docker.yml/badge.svg)](https://github.com/Kyson-666/workbuddy-daily/actions/workflows/docker.yml)

把几个平台的每日签到搬到自己的机器上：一个容器、一个控制台、一条定时任务。
**登录完账号自动进列表，不用再复制回调链接。**

目前内置四个平台：**Trae**（抖音扫码）、**WorkBuddy**（微信扫码）、**Qoder**（官方页面登录）、
**DuMate**（百度搭子，粘贴 Cookie 登录，无需浏览器插件）。
控制台菜单、定时任务、账号存储全部由平台注册表驱动 —— 想再加一个平台，
只需要写一个文件、注册一行，见[第七节：扩展一个新平台](#七扩展一个新平台)。

- 运行时零依赖：`scratch` 镜像，只有一个静态二进制 + CA 证书，拉取约 **3 MB**（解压约 7.2 MB）
- 数据落在本地卷，令牌用 AES-256-GCM 加密，接口任何响应都不返回令牌
- 支持 amd64 / arm64（群晖、树莓派、各种小主机）

> 算法与接口来自 [`ggzhzc/workbuddy-trae-checkin`](https://github.com/ggzhzc/workbuddy-trae-checkin)（Cloudflare Worker 版）。
> 原始实现原样保留在 [`upstream/`](upstream/)，本仓库是它的自托管移植。

---

## 一、和 Cloudflare Worker 版的差别

| | Worker 版 | 本版 |
|---|---|---|
| 部署位置 | Cloudflare 云端 | 自己的 Docker（NAS / 小主机 / 本机） |
| 账号存储 | Cloudflare KV | 本地卷 `data/`，同样是加密记录 |
| 定时任务 | CF Cron Triggers | 进程内定时器（`CRON_SCHEDULE`） |
| Trae 扫码 | 复制地址栏 → 粘贴 | **容器直接接住回调，自动入库**；粘贴仅作兜底 |
| WorkBuddy 扫码 | 自动 | 自动（不变） |
| Qoder 登录 | 无 | 打开官方页面 → 自动轮询入库 |
| 镜像体积 | — | 拉取 ~3 MB / 解压 7.2 MB |
| 首次配置 | 手动建 KV / 三个 Secret | 只映射端口即可，密码与主密钥自动生成 |

---

## 二、快速开始

```bash
git clone https://github.com/Kyson-666/workbuddy-daily.git
cd workbuddy-daily
cp .env.example .env        # 可全部留空
docker compose up -d        # 直接拉已发布镜像；想自己构建加 --build
```

已发布镜像（公开，amd64 + arm64，每次 push 到 main 自动构建）：

```
ghcr.io/kyson-666/workbuddy-daily:latest
```

打开 <http://127.0.0.1:17388>，输入登录密码。

密码从哪来：

- `.env` 里填了 `ADMIN_TOKEN` → 就是你填的那个
- 没填 → 首次启动自动生成，看日志一次：
  ```bash
  docker compose logs checkin | grep "登录密码"
  ```
  同时已保存到 `data/admin_token`，下次启动不再打印。

不用 compose 也可以：

```bash
docker run -d --name checkin --restart unless-stopped \
  -p 17388:17388 \
  -v "$PWD/data:/data" \
  -e TZ=Asia/Shanghai \
  ghcr.io/kyson-666/workbuddy-daily:latest
```

---

## 三、添加账号：扫码即完成

### Trae（抖音扫码，本机访问时全自动）

1. Trae 标签页点 **「添加账号」**，弹出官网授权页
2. 抖音扫码并确认
3. 浏览器跳到 `127.0.0.1:17388/authorize?…` —— **这个请求直接打到了容器**
4. 容器用 `AuthCode` + PKCE + 设备公钥换回 refreshToken，账号写入 `data/`，页面显示「登录成功」
5. 控制台每 2 秒轮询一次登录状态，拿到结果后自动刷新列表

全程零复制粘贴。

**为什么能自动**：Trae 的授权页只允许把 AuthCode 回送到 `http://127.0.0.1:<端口>`，不认任何域名。原版 Worker 跑在云端，够不到你本机的端口，所以只能人工粘贴；本版把控制台直接跑在回调端口 `17388` 上，回调天然落在自己身上。

**只有一种情况需要粘贴**：浏览器不在容器所在的那台机器上（例如容器跑在 NAS，你在电脑上开页面）。此时 `127.0.0.1` 指向你自己的电脑，回调落不到容器，控制台会把「手动粘贴」自动展开：

- 复制那个打不开页面的**整段地址栏链接**，粘到输入框 —— 粘上即自动绑定，不用点按钮
- 想在这种场景也全自动：本机做端口转发后改从 `127.0.0.1` 打开
  ```bash
  ssh -N -L 17388:127.0.0.1:17388 用户名@NAS地址
  # 然后浏览器打开 http://127.0.0.1:17388
  ```

### WorkBuddy（微信扫码，自动）

点 **「添加账号」** → 新窗口打开官方登录页 → 微信扫码确认 → 控制台轮询到结果后自动建号并关窗。二维码由官方页面渲染，本服务不接触你的微信信息。

### Qoder（官方页面登录，自动）

点 **「添加账号」** → 新窗口打开官方的账号选择页 → 在页面里完成登录 → 控制台轮询到令牌后自动建号并关窗。

流程上是一次标准的 PKCE 设备登录：本服务本地生成 `verifier` / `challenge`（S256）和一个
`nonce`，把它拼进官方页面的地址；你在页面上登录后，本服务拿 `nonce + verifier` 去官方
接口轮询拿令牌，拿到后加密入库。**全程不经过任何第三方**。

列表里显示「累计 Credits」这一列 —— 那是本服务自己累加的领取记录；
活动当天还没下发时状态是「活动未下发」，等下轮自动重试，不会误标成已签。

> 备注名优先取账号昵称，取不到时是 `Trae-xxxx` / `账号-xxxx` / `Qoder-xxxx`，点名字或铅笔可以就地改。

### DuMate（百度搭子，粘贴 Cookie 登录）

百度搭子的「每日登录奖励」（+500 积分）走百度智能云控制台接口，只认 Cookie、没有可自动化的授权页，
所以登录方式是**粘贴 Cookie**（从 v1.0.8 起不再需要安装任何浏览器插件）：

1. 点 **「添加账号」** 创建登录会话（15 分钟内有效）；
2. 电脑浏览器打开 `https://console.bce.baidu.com` 并登录（百度账号 / 扫码均可）；
3. `F12` → **Network** 面板 → 刷新页面 → 随便点一条请求 → Request Headers →
   复制 **`Cookie:`** 后面的整段值；
4. 回控制台粘贴到输入框 → 点 **「绑定账号」**。服务端会先用这份 Cookie **只读验证一次**
   签到状态，通过才入库；无效 Cookie 会立刻告诉你原因（含上游原文）。

- **签到**：每日 +500 积分。先查 `hasIssued`，已签直接判「已签」**不发写请求**；未签才
  `POST /api/dumate/points/loginBonus`，随后复读状态确认（不轻信返回值）。
- **请求头要点**：必须带 `csrftoken`（= `bce-user-info` 的值，去外层引号）+
  `X-Requested-With: XMLHttpRequest` + `Origin/Referer: https://console.bce.baidu.com`。
  缺 `csrftoken` 会被网关**打回登录页**——这是「莫名掉线」的常见原因之一。
- **保活**：Cookie 是长期票据（`BDUSS`），**不换 token、不轮换**；默认每 4 小时只读查一次状态，
  把 24 小时内的最大空闲压到 4 小时；每天签到本身也是一次会话使用。详见「四、签到与定时任务」。
- **同账号去重**：`bce-user-info` 相同视为同一账号，重复粘贴只更新 Cookie，不重复建号。
- **粘贴容错**：整行 `Cookie:`、`Copy as cURL` 整段、`[{name,value},…]`、`{"cookies":[…]}` 都认；
  关键两条是 `BDUSS` + `bce-user-info`（游客态没有），缺了会明确告诉你缺哪条、实际解析到哪几条。
- ⚠️ DuMate 属非官方接口使用，仅限个人自用，请勿对外分发或商用。

> 备注名优先取百度账号昵称（`bce-login-display-name`），取不到时是 `DuMate-xxxx`。

---

## 四、签到与定时任务

- **立即签到**：只跑当前标签页；**全部签到**：所有平台一起跑
- 签到接口本身幂等，重复点不会重复加分

容器内置定时器，默认北京时间 **08:10** 和次日 **00:20** 各跑一次（两条互为兜底：Trae 在 0 点前后限流冷却只有 12 分钟，白天是 55 分钟）。

```env
CRON_SCHEDULE=08:10,00:20   # 逗号分隔，留空 = 关闭
```

也可以用外部定时器触发（跑的逻辑与「全部签到」一致）：

```bash
curl -X POST "http://你的地址:17388/cron" -H "X-Cron-Secret: 你的CRON_SECRET"
# 或 GET /cron?key=...
```

返回每个平台各自的汇总（`checked` / `already` / `cooling` / `failed`）。
`CRON_SECRET` 没配时回落到 `ADMIN_TOKEN`。

### 保活刷新（默认关闭）

签到的那一次运行会顺带把快过期的令牌换掉，所以正常用不需要额外做什么。
但如果你有账号长期不跑（比如只在周末开一次机器），令牌可能早就过期了，
再跑就是「令牌失效」，只能重新登录。

打开保活后，每天 `KEEPALIVE_TIME`（默认 12:30）会把「连续 `KEEPALIVE_DAYS` 天没签到成功」的
账号**只刷新令牌、不签到**：

```env
KEEPALIVE_DAYS=3      # 连续 3 天没成功签到才刷；留空或 0 = 关闭
KEEPALIVE_TIME=12:30  # 每天跑保活的时间
```

> ⚠️ 三个平台的 refreshToken 都是**轮换制**：刷新一次，官方客户端里存的那条旧令牌会立刻失效
> （表现为客户端退出登录）。**平时也在用官方客户端的话，请不要打开这个开关。**
> 另外，同一个账号不要同时在两个地方跑自动签到（比如 CF 版 + 本版、或两台机器），两边互刷会互相踢。

账号列表的「上次续期」一列可以看到令牌最近一次刷新的时间。

### DuMate 会话保活（默认开启）

DuMate 的会话就是 Cookie（`BDUSS` + `bce-user-info`），**没有可续期的 token**。参考 SigninHub 的
实测口径：保持在线 = **用带正确 `csrftoken` 的请求持续使用会话 + 每天签到**；去换 app token 是
代理类工具的需求（调用 DuMate 自有 API 用），签到用不上，反而多一条会失败的链路。

容器默认**每 4 小时**（每天 6 次）做一次只读保活：

```env
DUMATE_KEEPALIVE_SLOTS=00:05,04:05,08:05,12:05,16:05,20:05   # 逗号分隔；off = 关闭
```

1. `GET /api/dumate/points/loginBonusInfo` —— 活性判据，**绝不发** `POST /loginBonus`（那是签到），
   不写积分 / Cookie / 签到日期；
2. 失效判定按**响应结构**：`200 + HTML`（被重定向到登录页）、`200 但非 JSON`、
   `message.redirect` 非空、`401/403` → 标「登录失效」并提示重新绑定；
   `5xx` 等网关错误只记日志、**不冤枉账号**。

- **只针对 DuMate**：不会给 Trae / WorkBuddy / Qoder 发任何请求 —— 那三个平台是换令牌的
  轮换制，多发一次就可能把它们带进限流。
- 与「保活刷新」（`KEEPALIVE_DAYS`，Trae/WB/Qoder 的 refreshToken）是两个独立开关：
  这个默认开，那个默认关。

---

## 五、配置项

| 变量 | 默认 | 说明 |
|---|---|---|
| `PORT` | `17388` | 控制台端口；同时也是 Trae 的回调端口 |
| `CALLBACK_PORT` | 同 `PORT` | 想换控制台端口时，可单独指定回调端口并额外映射 |
| `DATA_DIR` | `/data` | 数据目录（compose 挂 `./data`） |
| `ADMIN_TOKEN` | 自动生成 | 控制台登录密码 |
| `MASTER_KEY` | 自动生成 | 32 字节 base64，账号记录的加密主密钥 |
| `CRON_SCHEDULE` | `08:10,00:20` | 北京时间 `HH:MM`，逗号分隔；空 = 关闭 |
| `CRON_SECRET` | 空 | `/cron` 独立口令，空则用 `ADMIN_TOKEN` |
| `KEEPALIVE_DAYS` | 空（关闭） | 连续这么久没签到成功的账号，每天只刷新令牌不签到 |
| `KEEPALIVE_TIME` | `12:30` | 每天跑保活的时间，配了 `KEEPALIVE_DAYS` 才生效 |
| `DUMATE_KEEPALIVE_SLOTS` | `00:05,04:05,08:05,12:05,16:05,20:05` | DuMate 专属会话保活时间点（每 4 小时一次）；`off` = 关闭；只影响 DuMate |
| `LOG_REQUESTS` | 空 | 填 `1` 打印每个请求的方法/路径/状态码，排查反代用 |
| `LOG_DIR` | `<DATA_DIR>/logs` | 日志文件目录（compose 场景即宿主 `./data/logs`） |
| `LOG_FILE` | 空（开启） | 填 `off` / `0` / `false` / `no` 关掉文件日志，只写容器日志 |
| `LOG_KEEP_DAYS` | `14` | 日志文件保留天数（含今天）；`0` = 全部保留不清理 |
| `WB_GROWTH_ENABLED` | 空（关闭） | WorkBuddy 成长中心：签到之外自动领任务/礼包/兑换、开盲盒、派 Buddy |
| `WB_GROWTH_MAKEUP` | 空（关闭） | 补登卡：只补「当月、今天之前、确实断签」的日期；建议观察几天后再开 |
| `WB_GROWTH_BUDGET_SECONDS` | `120` | 成长中心单账号单轮时间预算（秒），允许 30–600 |
| `TZ` | `Asia/Shanghai` | 影响「今天」的判定与定时时间 |

高级项（一般不用动）：`TRAE_CALLBACK_HOST` / `TRAE_CALLBACK_PORT`，改动后回调地址随之变化，自动回调可能失效。

> `CRON_SCHEDULE=off` 可以显式关掉定时签到；留空则等同于没配，回落到默认的 `08:10,00:20`。
> 保活刷新是独立开关，配了 `KEEPALIVE_DAYS` 就会把自己的时间点加进定时任务里。
> DuMate 会话保活默认开启（只读查签到状态），`DUMATE_KEEPALIVE_SLOTS=off` 可关。

### WorkBuddy 成长中心（默认关闭）

`WB_GROWTH_ENABLED=on` 后，每天签到成功之余自动跑一轮成长中心：领旅行礼物、每日/等级任务、
新手礼包与补偿、活动页奖励、连登兑换，开盲盒与能量盒，最后派 Buddy 旅行。约束：

- 任何失败都**不影响签到本身**；写操作一律不重试，401/403（非业务态）立即终止本轮。
- 同一账号每天最多成功跑一次；失败会在下一个时间点自动重试。
- **`?force=1` 会绕过「每天一次」重跑整轮**，包括抽奖/开盒这类不可逆写操作，请谨慎使用。
- 补登卡（`WB_GROWTH_MAKEUP`）独立开关，只补当月、今天之前、确实断签的日期，绝不碰今天。

定时任务与手动触发共用一把运行锁：已有任务在跑时，手动触发（`/cron`、`/api/run-all`、
`/<key>/api/run`）会返回 `409`，稍后再试即可；定时槽位则排队等待，不会漏签。

### 日志文件（默认开启）

所有日志（启动横幅、签到结果、DuMate 登录握手与会话保活、访问日志）在写 `docker logs`
的同时，**再双写一份到数据目录**：`<DATA_DIR>/logs/checkin-YYYY-MM-DD.log`，按天切割、
追加写入（重启不清空），默认保留 14 天，跨天自动清理更早的文件。compose 场景就是宿主
`./data/logs/`，容器重建、镜像升级都不会丢。

```bash
ls -l ./data/logs/
tail -f ./data/logs/checkin-$(date +%F).log
```

日期按 `TZ`（默认 Asia/Shanghai）计算，与定时签到同一套时区。`LOG_FILE=off` 可整体关掉，
`LOG_KEEP_DAYS=0` 表示只切割不清理。文件写不进去（只读卷、磁盘满）时自动降级为「仅容器日志」
并在启动日志里提示，不影响签到功能。

---

## 六、数据与安全

```
data/
├── master.key      # 32 字节主密钥（base64），0600
├── admin_token     # 自动生成的登录密码，0600
└── kv/             # 每条账号记录一个文件，内容是 AES-256-GCM 密文
```

- 密钥派生：`HKDF-SHA256(MASTER_KEY, 随机 16B salt, "<平台 key>-signin/v1/account")`，
  即 `trae-signin/v1/account` / `wb-signin/v1/account` / `qoder-signin/v1/account`
- 每条记录随机 salt + IV，密文格式与上游 Worker 一致（`{"v":1,"s":…,"i":…,"d":…}`），
  从 Cloudflare KV 迁移过来的记录可以直接读
- 列表接口只返回备注、状态、积分，**令牌与私钥永不下发**
- **备份 `data/` 就是备份一切**：里面既有密文也有密钥，别外传、别进 Git
- 换掉 `MASTER_KEY` = 已有账号全部解不开，只能重新扫码

---

## 七、扩展一个新平台

控制台菜单、路由、定时任务、账号存取全都是按「平台注册表」跑的，
加一个新签到平台**不需要改路由、不需要改前端**。总共两步：

### 1. 写一个文件，实现 `Platform` 接口

```go
// zcode.go
type zcodePlatform struct{}

func (p *zcodePlatform) Key() string     { return "zcode" }        // 路由前缀 + 存储前缀
func (p *zcodePlatform) Label() string   { return "ZCode" }        // 菜单标题
func (p *zcodePlatform) Flow() LoginFlow { return FlowLink }       // callback 或 link
func (p *zcodePlatform) Caps() Caps      { return Caps{} }         // 控制台据此决定显示什么
func (p *zcodePlatform) Metrics() []Metric {                       // 列表里的指标列
	return []Metric{{K: "totalCredit", Label: "累计 Credits"}}
}
func (p *zcodePlatform) Describe(acct *Account, v viewCtx) (string, string, string) {
	return "今日未领", "idle", ""          // 标签文案 / 色调 / 备注，判定都在服务端
}
func (p *zcodePlatform) StartLogin(ctx context.Context, a *App) (LoginHandle, error) { … }
func (p *zcodePlatform) PollLogin(ctx context.Context, a *App, id string) (LoginPoll, error) { … }
func (p *zcodePlatform) CompleteLogin(ctx context.Context, a *App, id string, in LoginInput) (*LoginOutcome, error) { … }
func (p *zcodePlatform) Signin(ctx context.Context, a *App, acct *Account, force bool) signinResult { … }
```

### 2. 注册一行

```go
// app.go · NewApp
a.registerPlatform(&traePlatform{})
a.registerPlatform(&wbPlatform{})
a.registerPlatform(&qoderPlatform{})
a.registerPlatform(&zcodePlatform{})   // ← 加在这里，顺序就是菜单顺序
```

做完这两步，下面这些自动就有了，不用再动任何代码：

| 自动获得 | 说明 |
|---|---|
| 控制台菜单与面板 | 标题取 `Label()`，顺序取注册顺序 |
| 路由 `/zcode/api/{list,run,login/start,login/poll,login/claim,remove,rename}` | 通用分发 |
| 「全部签到」/ `POST /cron` 的汇总 | `runAll` 遍历注册表 |
| 账号加密存储 | KV 前缀 `zcode:`，密钥派生标签 `zcode-signin/v1/account` |
| 登录卡片 | 按 `Flow()` 选模板：`callback` 带粘贴兜底，`link` 是打开页面 + 轮询 |
| 保活刷新 | 再实现一个 `Keepalive(ctx, a, acct) error` 即可（可选） |

### 某个平台接口变了怎么办

协议相关的一切都在它自己那个文件里：端点、请求头、状态码。官方改版时
只改那个文件顶部的常量块与状态码映射，其余文件零改动。
`Signin` 返回的 `signinResult.State` 统一用
`checked / already / skipped / rate / cooldown / pending / error / token_dead`，
通用层据此汇总，平台之间互不牵连。

---

## 八、镜像与构建

已发布镜像（每个版本只推 `vX.Y.Z` + `latest` 两个 tag）：

```bash
# GitHub Container Registry（推荐）
docker pull ghcr.io/kyson-666/workbuddy-daily:latest

# 固定版本
docker pull ghcr.io/kyson-666/workbuddy-daily:v1.0.1
```

```bash
# 本机架构
docker build -t workbuddy-daily:latest .

# 多架构（需要 buildx）
docker buildx build --platform linux/amd64,linux/arm64 -t <tag> --push .
```

体积实测（amd64）：Go 静态二进制 7.0 MB（gzip 后 2.9 MB）+ `ca-certificates` 0.2 MB（gzip 后 0.12 MB），
**拉取总量 3.01 MB**，解压后约 7.2 MB。运行镜像 `FROM scratch`，不含 shell、包管理器、Node、Python。

时区库用 `time/tzdata` 编进二进制，所以 `scratch` 里也能正确按 `Asia/Shanghai` 算日期。

本地开发：

```bash
go test ./...                                   # 含与上游 JS 的逐字节比对
go build -o checkin . && ADMIN_TOKEN=dev DATA_DIR=./data ./checkin
```

---

## 九、接口速查

所有管理接口认三种口令：`X-Admin-Token: <token>`、`Authorization: Bearer <token>`、`?token=<token>`。

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/` | 控制台 |
| GET | `/api/ping` | 校验密码 |
| GET | `/api/platforms` | 已注册平台列表（控制台据此生成菜单） |
| POST | `/api/run-all` | 所有平台一起签（`?force=1` 强制） |
| POST | `/cron` | 定时入口，口令走 `X-Cron-Secret` 或 `?key=` |
| GET | `/authorize` · `/oauth/callback` | Trae 授权回调（自动入库，无需口令） |

每个平台都有一套 `/<key>/api/...`，`<key>` 取 `trae` / `wb` / `qoder` / `dumate`：

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/<key>/api/list` | 账号列表（含 tag / tone / 指标 / 上次运行 / 上次续期） |
| POST | `/<key>/api/run` | 单个平台签到（`?force=1` 强制） |
| POST | `/<key>/api/login/start` | 发起登录，返回 `handle`（含 id、授权页地址） |
| GET | `/<key>/api/login/poll?id=` | 轮询登录结果：`pending` / `ok` / `expired` / `error` |
| POST | `/<key>/api/login/claim` | 登录凭据回传（Trae 粘贴回调兜底 / DuMate 粘贴 cookie） |
| POST | `/<key>/api/remove` | 删除账号 |
| POST | `/<key>/api/rename` | 改备注 |

`login/start` 的返回统一形如：

```json
{ "ok": true, "handle": { "id": "…", "flow": "link", "authUrl": "https://…", "intervalMs": 2000 } }
```

---

## 十、排错

| 现象 | 原因 / 处理 |
|---|---|
| 打不开控制台 | 端口没映射或被占用：`docker compose logs checkin`；换个 `PORT` 并同时映射 |
| 「登录密码不正确」 | `.env` 里的 `ADMIN_TOKEN` 有多余空格，或改过之后没重启容器 |
| 扫码后停在「无法访问此网站」 | 浏览器不在容器所在机器——这是正常的，复制地址栏整段链接粘到控制台即可（粘上即绑定） |
| 回调页「登录会话已过期」 | 授权链接 15 分钟有效，重新点「添加账号」 |
| Trae 显示「限流 N 分钟」 | 服务端 9074 限流，已按账号冷却，到点自动重试；0 点前后冷却只有 12 分钟 |
| Qoder 显示「活动未下发」 | 当天活动还没下发到账号，等下一轮自动重试；不会误标成已签 |
| Qoder 领取失败 | 看账号行下面的错误原文，一般是活动已过期或令牌失效 |
| 「令牌失效」 | refreshToken 被别处轮换或长期未跑，删掉账号重新登录 |
| 「缺设备密钥」 | 账号记录异常（极少见），删掉重新扫码 |
| 定时没跑 | 看日志 `定时签到已启用`；确认 `CRON_SCHEDULE` 是北京时间 `HH:MM` |
| 反向代理访问 404 | 先 `curl -sI http://127.0.0.1:17388/` 确认容器本身是 200，再查反代的主机名/端口；打开 `LOG_REQUESTS=1` 看请求到底有没有进来 |
| 想确认时区对不对 | 看 `docker logs` 行首的时间戳是否为北京时间 |
| 想看历史日志 / 容器重建后追溯 | 直接看数据目录里的 `logs/checkin-YYYY-MM-DD.log`（双写落盘，按天切割保留 14 天） |

---

## 十一、与上游同步

`upstream/worker.js` 是原项目单文件实现，本仓库的 `trae.go` / `wb.go` 与它**逐函数对齐**
（授权链接拼装、三套换令牌变体、设备证明签名、限流与待确认状态机、WorkBuddy 令牌轮换）。
Qoder 是本仓库新增的，上游没有对应实现。

这些接口都是逆向得到的，客户端升级可能改路径或参数。上游更新时：

```bash
git fetch upstream && git diff upstream/main -- upstream/worker.js
```

按 diff 同步到对应的 Go 函数即可；`go test ./...` 里的基准值（`testdata/gen_fixture.js`）也可一并重生成。

---

## 版本历史

版本号与 git tag 同名，同一条命令可核对：`docker run --rm ghcr.io/kyson-666/workbuddy-daily:v1.0.1` 的启动日志首行会打印 `版本 v1.0.1`。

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

## 致谢与声明

- 原始实现：[ggzhzc/workbuddy-trae-checkin](https://github.com/ggzhzc/workbuddy-trae-checkin)
- 本项目为非官方工具，与 Trae、WorkBuddy、Qoder 及其所属公司无任何隶属关系
- 签到接口由客户端逆向得到，平台升级可能导致失效；自动化签到可能涉及服务条款，**建议只给自己的账号使用**

### Qoder 部分的说明

Qoder 的登录与领取流程参照了社区公开实现（设备登录 + `deviceToken` 轮询、
`/sash/api/v1/me/campaigns` 与 claim 端点），并已按假上游跑通全链路测试。
**但真实账号的实测尚未完成**：端点行为、活动下发时间、刷新轮换规则若有偏差，
以真实响应为准，并会在后续提交里修正（测试与代码都集中在 `qoder.go`，改一处即可）。
