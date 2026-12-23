# Trae + WorkBuddy + Qoder + DuMate + Loomy 每日签到 · 自托管 Docker 版

[![docker](https://github.com/Kyson-666/workbuddy-daily/actions/workflows/docker.yml/badge.svg)](https://github.com/Kyson-666/workbuddy-daily/actions/workflows/docker.yml)

把几个平台的每日签到搬到自己的机器上：一个容器、一个控制台、一条定时任务。
**登录完账号自动进列表，不用再复制回调链接。**

目前内置五个平台：**Trae**（抖音扫码）、**WorkBuddy**（微信扫码）、**Qoder**（官方页面登录）、
**DuMate**（百度搭子，粘贴 Cookie 登录，无需浏览器插件）、**Loomy**（讯飞，密码登录为主，Cookie / session 粘贴备用）。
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

### Loomy（讯飞，密码登录为主，Cookie / session 粘贴备用）

v2 统一走 `https://loomy.xunfei.cn/api/workspace/` 会话协议：**所有账号（含存量 v1 账号）的签到、余额、会话校验都走 v2**。旧 `/api/v1/points/*` 接口已废弃/删除——其中 `daily-check-in` 端点实测不存在（`100001 资源不存在`），`first-login` 与 v2 返回完全相同的内容（v1 只是兼容层），v1 session 在 v2 上直接可用。

**方式一 · 手机号 + 密码（主推，已实测可用）**

1. 在控制台填手机号与密码，点「密码登录」；
2. 服务端走旧账号服务 `getPuKey` → RSA 加密密码 → `byPwd` 换会话，再用 v2 `auth/me` 只读校验一次，通过才入库；
3. **密码账号自动续期**：会话失效时会自动用密码重新登录，无需人工干预。
   ⚠️ 账号需先在讯飞账号中心设过密码（客户端内无设密入口）。

**方式二 · 粘贴 Cookie（备用）**

1. 电脑浏览器打开 `https://loomy.xunfei.cn` 并登录；
2. `F12` → **Network** → 刷新页面 → 任选一条 `/api/workspace/` 请求 → 复制 `Cookie:` 请求头整段；
3. 粘贴到控制台点「绑定账号」（粘上即自动绑定）。服务端先按 v2 会话只读验证一次，通过才入库。

**方式三 · 粘贴 session（备用）**

从 Loomy 客户端或抓包拿到 session 字符串粘贴即可，按 v2 会话校验入库。该方式没有密码，会话失效后需重新粘贴。

**方式四 · 手机号短信验证（未实测，可选）**

⚠️ 该方式**未实测**。流程是：填手机号 → 点「获取安全验证链接」→ 在打开的官方验证页完成人机验证 → 控制台自动轮询，短信发出后填 6 位验证码登录。

- 短信登录依赖官方验证页的人机验证（该页可能携带客户端专属 `__Host-loomy_sms_owner` cookie），**普通浏览器可能无法完成**；卡住时请改用密码登录。
- 前端只持有服务端返回的会话标识（handle），`challengeId` / `claimToken` / `messageId` 均由服务端保存，不下发、不进日志；轮询总时长上限 5 分钟，失败即停。

**签到与会话限制**

- **签到判定**：以服务端结构化状态为准（`dailyCheckIn.status=claimed` 且业务日期为今天），不轻信返回文案；先读 `points-summary` 幂等判定，未签才 `daily-check-in`（写操作不重试），`first-login` 每日最多一次、失败静默。
- **余额**：`permanent + daily`（来自 `points-summary`）。
- **v2 会话无自动续期**：Cookie / session 账号的会话过期后需重新登录；密码账号由系统自动用密码续期，不受此限。
- **签到可能返回需要安全验证**：若服务端要求人机验证 / 设备取证（HTTP 409），自动化无法完成，控制台会给出明确提示；需先在 Loomy 客户端完成一次验证后再重试。
- **多账号**：按用户 ID 去重，同一账号重复登录只更新会话。
- ⚠️ Loomy 属非官方接口使用，仅限个人自用。Cookie / session / 密钥在错误文案与日志中统一擦除。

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
| `LOOMY_API_BASE` | `https://loomy.xunfei.cn` | Loomy v2 workspace 接口基址 |
| `LOOMY_CLIENT_IDENTITY` | `loomy-desktop/2.0.2` | Loomy v2 客户端身份头 `X-Loomy-Client` |
| `LOOMY_ACCOUNT_BASE` | `https://account.xfinfr.com` | 旧账号服务基址：密码登录与自动续期使用 |
| `LOOMY_AK_ID` | 内置公开客户端凭据 | 旧账号服务 AK ID：密码登录与自动续期使用 |
| `LOOMY_AK_SECRET` | 内置公开客户端凭据 | 旧账号服务 AK Secret：密码登录与自动续期使用 |
| `LOOMY_APPID` | `GM3LOOMY` | 旧账号服务应用 AppID：密码登录与自动续期使用 |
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
| Loomy 短信验证页卡住 / 提示需验证 | 验证页可能缺客户端专属 cookie，普通浏览器未必能完成；改用方式一密码登录 |
| Loomy 粘贴 Cookie / session 提示无效或已过期 | 会话已失效，重新在浏览器（或客户端）登录后复制最新凭据；不要复制游客态 |
| Loomy 签到提示需要安全验证 | 服务端要求人机验证 / 设备取证，自动化无法完成；先在 Loomy 客户端完成一次验证再重试 |
| Loomy 非密码账号突然掉线 | v2 会话无自动续期，Cookie / session 过期后需重新登录；密码账号会自动续期 |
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

> 更早的版本（v1.1.2 及以前）见 [CHANGELOG.md](CHANGELOG.md)。

## 致谢与声明

- 原始实现：[ggzhzc/workbuddy-trae-checkin](https://github.com/ggzhzc/workbuddy-trae-checkin)
- 本项目为非官方工具，与 Trae、WorkBuddy、Qoder 及其所属公司无任何隶属关系
- 签到接口由客户端逆向得到，平台升级可能导致失效；自动化签到可能涉及服务条款，**建议只给自己的账号使用**

### Qoder 部分的说明

Qoder 的登录与领取流程参照了社区公开实现（设备登录 + `deviceToken` 轮询、
`/sash/api/v1/me/campaigns` 与 claim 端点），并已按假上游跑通全链路测试。
**但真实账号的实测尚未完成**：端点行为、活动下发时间、刷新轮换规则若有偏差，
以真实响应为准，并会在后续提交里修正（测试与代码都集中在 `qoder.go`，改一处即可）。
