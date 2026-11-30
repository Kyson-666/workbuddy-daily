/**
 * DuMate 登录助手 — background service worker（MV3）
 *
 * 职责（见 deliverables/dumate-signin-design-2026-11-13.md 3.3）：
 *   1. 接收控制台页的登录指令（含 NAS 地址）
 *   2. 打开百度登录页，用户完成登录（唯一人工动作）
 *   3. 检测到登录痕迹后打开 console 页让 BCE 完成 CAS 握手补种 bce-session/bce-sessionid
 *   4. 用 chrome.cookies 读百度系 cookie（含 httpOnly）
 *   5. 把 cookie POST 回 NAS 的 /dumate/api/login/claim（带登录密码）
 *   6. 通知控制台页结果
 *
 * 成功判据对齐 dumate-proxy：以「cookie 能否换到 app token」为准（由 NAS 端验证），
 * 扩展侧只做「有登录痕迹 → 抓取 → 回传」。
 *
 * v1.0.3 修复「登录第二个账号时页面刚打开就被关掉」（2026-11-13 线上问题）：
 *   原判据只看「有没有登录痕迹」，而上一账号的 cookie 仍在浏览器里未清，
 *   于是第一轮轮询立刻命中 → 直接跳握手并关掉标签页，回传的还是旧账号。
 *   现改为**身份签名基线比对**：启动时先记录身份类 cookie 的签名，
 *   只有签名发生变化（新账号必然改写 bce-session/BDUSS/accountid）才算登录完成。
 *
 * v1.0.5 修复「二次校验未完成就被自动关闭、且没有账号信息回调」（2026-11-17 线上问题）：
 *   1. 判据升级为 **URL + 身份签名双判据**（loginCompletionFrom）：账号密码通过后
 *      BDUSS/PTOKEN 等 cookie 就会写入并稳定，光凭签名会在二次校验（短信/滑块）
 *      完成前误判「登录完成」；登录流程走完的唯一硬信号是**标签页离开登录域**
 *      （LOGIN_URL 的 redirect 指向 console.bce.baidu.com）。稳定窗口同步翻倍到 6 秒。
 *   2. 回传/握手失败时**只回收 console 辅助页、保留登录页**（abandonLogin）：
 *      旧代码此时会关掉登录标签页，把用户留在二次校验页前的输入全部毁掉。
 *   3. 回传时先取控制台创建的登录会话 id（/dumate/api/login/current）一并提交，
 *      控制台轮询立刻拿到成功/失败回调，不再干等 30 分钟后显示「会话已过期」。
 *
 * 判据本体（IDENTITY_NAMES / identitySignature / createLoginDetector / isLoginLandingUrl
 * / loginCompletionFrom）在 identity.js，与契约测试共享同一份实现，避免「实现改了、
 * 测试里的复刻没改」。
 */

// 必须在顶层同步调用：classic service worker 通过它把判据注入 self.DumateIdentity
importScripts('identity.js');

const { identitySignature, createLoginDetector, loginCompletionFrom, isLoginLandingUrl } = self.DumateIdentity;

const LOGIN_URL = 'https://login.bce.baidu.com/?from=dumate_ext&redirect=https%3A%2F%2Fconsole.bce.baidu.com%2Fdumate%2F';
const CONSOLE_URL = 'https://console.bce.baidu.com/dumate/';
const POLL_MS = 1500;
const HANDSHAKE_MS = 40 * 1000;   // console 页 CAS 握手最长等待
const TOTAL_TIMEOUT_MS = 5 * 60 * 1000;
/**
 * 新签名需连续稳定多久才算数（排除读到写一半的过渡态）。
 * 注意：这是**时间跨度**，不是采样次数。POLL_MS(1500) < STABLE_MS(6000)，
 * 所以实际需要 4 次相同采样（0 → 1.5s → 3.0s → 4.5s → 6.0s）才会判定。
 *
 * v1.0.5 起从 2000 翻倍到 6000：二次校验（短信/滑块）期间用户看完验证码再填回去
 * 常常要几十秒，签名会多次变化；窗口太短会在校验完成前误判。此刻 URL 判据是主防线，
 * 稳定窗口只是第二道保险。
 */
const STABLE_MS = 6000;

let current = null; // { nasOrigin, adminToken, startedAt, tabId, consoleTabId, status, baseline }

/** 百度系域名 */
function isBaiduDomain(d) {
  if (!d) return false;
  d = d.replace(/^\./, '');
  return d === 'baidu.com' || d.endsWith('.baidu.com');
}

/** domain 优先级：.bce.baidu.com 最具体 */
function domainScore(d) {
  d = (d || '').replace(/^\./, '');
  if (d === 'bce.baidu.com') return 3;
  if (d === 'baidu.com') return 2;
  return 1;
}

/** 读全部百度系 cookie，按名称去重保留最具体域 */
async function pickBaiduCookies() {
  const all = await chrome.cookies.getAll({});
  const byName = new Map();
  for (const c of all) {
    if (!isBaiduDomain(c.domain)) continue;
    const prev = byName.get(c.name);
    if (!prev || domainScore(c.domain) > domainScore(prev.domain)) {
      byName.set(c.name, {
        name: c.name,
        value: c.value,
        domain: c.domain,
        path: c.path,
        expires: c.expirationDate || 0,
        httpOnly: c.httpOnly,
        secure: c.secure,
      });
    }
  }
  return [...byName.values()];
}

async function openTab(url) {
  const tab = await chrome.tabs.create({ url, active: true });
  return tab.id;
}

async function closeTab(id) {
  if (id == null) return;
  try { await chrome.tabs.remove(id); } catch {}
}

/** 读登录标签页当前 URL；标签页被用户关掉时抛错（没有页面可等，继续轮询毫无意义） */
async function currentTabUrl() {
  try {
    const tab = await chrome.tabs.get(current.tabId);
    return (tab && tab.url) || '';
  } catch (e) {
    throw new Error('登录页已被关闭，请重新点一次「登录百度账号」');
  }
}

/**
 * 等待「新账号登录完成」。判据本体在 identity.js，这里只负责轮询采样并把时间喂进去。
 *
 * 双判据合取（loginCompletionFrom）：
 *   ① URL 判据：标签页已离开登录域（redirect 生效）——二次校验全程停在 login.bce.baidu.com，
 *      这是「校验到底结没结束」唯一可靠的硬信号；
 *   ② 签名判据：身份签名相对基线变化且连续稳定 STABLE_MS。
 * 任一条单独命中都不算完成：URL 变了可能是旧账号残留（①不满足），签名稳了可能只是
 * 二次校验前的半登录态（②不满足）。
 *
 * @param {string} baseline 启动时的身份签名
 */
async function waitLoginTrace(baseline) {
  const deadline = Date.now() + TOTAL_TIMEOUT_MS;
  const detector = createLoginDetector(baseline, STABLE_MS);
  let hintedVerify = false; // 二次校验提示只推一次，避免刷屏
  while (Date.now() < deadline) {
    if (!current) throw new Error('已取消');
    const cookies = await pickBaiduCookies();
    const sigDone = detector.feed(identitySignature(cookies), Date.now());
    const url = await currentTabUrl();
    if (loginCompletionFrom(url, sigDone)) return cookies;
    // 签名已经变了但 URL 仍在登录域 → 大概率撞上二次校验：提示用户去完成它
    if (sigDone && !hintedVerify && !isLoginLandingUrl(url)) {
      hintedVerify = true;
      notifyPopup('waiting', '检测到登录动作：若百度要求二次校验（短信/滑块验证），请在页面里完成——通过后本扩展会自动继续，不要关闭页面');
    }
    await new Promise(r => setTimeout(r, POLL_MS));
  }
  throw new Error('登录超时（5 分钟）。若该账号此前已在此浏览器登录过，请先在百度页面退出登录，或改用无痕窗口后再试');
}

/** 等 console 页完成 CAS 握手：bce-session / bce-sessionid 出现或超时 */
async function waitHandshake() {
  const deadline = Date.now() + HANDSHAKE_MS;
  while (Date.now() < deadline) {
    if (!current) throw new Error('已取消');
    const cookies = await pickBaiduCookies();
    if (cookies.some(c => c.name === 'bce-session' || c.name === 'bce-sessionid')) {
      return cookies;
    }
    await new Promise(r => setTimeout(r, POLL_MS));
  }
  // 超时也返回现有 cookie——交给 NAS 端以「能否换 token」判定
  return pickBaiduCookies();
}

/**
 * 取控制台当前打开的登录会话 id（best-effort）。
 * 控制台「添加账号」时会创建会话并轮询 /login/poll；扩展回传时带上这个 id，
 * 服务端就能把成功/失败写回该会话，控制台立刻有回调。
 * 旧版服务没有这个端点（404）时返回空串，行为与以前一致（账号照常入库）。
 */
async function currentLoginSession() {
  try {
    const resp = await fetch(current.nasOrigin + '/dumate/api/login/current', {
      headers: { 'X-Admin-Token': current.adminToken },
    });
    if (!resp.ok) return '';
    const json = await resp.json().catch(() => null);
    return (json && typeof json.id === 'string') ? json.id : '';
  } catch (e) {
    return '';
  }
}

/** 回传 cookie 到 NAS（需先确保已申请该 origin 的 host 权限） */
async function submitToNAS(cookies) {
  const body = { cookies };
  const sid = await currentLoginSession();
  if (sid) body.id = sid;
  const resp = await fetch(current.nasOrigin + '/dumate/api/login/claim', {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      'X-Admin-Token': current.adminToken,
    },
    body: JSON.stringify(body),
  });
  const text = await resp.text();
  let json = null;
  try { json = JSON.parse(text); } catch {}
  if (!resp.ok || !json || json.ok !== true) {
    const msg = (json && (json.error || json.message)) || ('HTTP ' + resp.status);
    throw new Error('回传失败：' + msg);
  }
  return json;
}

/**
 * 由 origin 生成 match pattern。
 * Chrome 匹配模式不支持端口，host 权限本身覆盖该主机全部端口，故只用 scheme + hostname。
 */
function patternOf(origin) {
  try {
    const u = new URL(origin);
    if (u.protocol !== 'http:' && u.protocol !== 'https:') return null;
    return u.protocol + '//' + u.hostname + '/*';
  } catch (e) {
    return null;
  }
}

/**
 * 检查 NAS origin 的 host 权限。
 * 注意：这里**只检查不申请** —— permissions.request 必须在用户手势内调用，
 * 由 popup 的点击处理器发起；service worker 里调用会报
 * "This function must be called during a user gesture"。
 */
async function hasNASPermission(nasOrigin) {
  const pattern = patternOf(nasOrigin);
  if (!pattern) return false;
  return chrome.permissions.contains({ origins: [pattern] });
}

/** 主流程 */
async function runLogin(cfg) {
  if (!(await hasNASPermission(cfg.nasOrigin))) {
    throw new Error('缺少访问 ' + cfg.nasOrigin + ' 的权限，请回到扩展弹窗重新点一次「登录百度账号」并允许访问');
  }
  // ★ 关键修复：启动时先记录基线签名，之后只有签名变化才算登录成功
  const baseline = identitySignature(await pickBaiduCookies());
  current = { ...cfg, status: 'opening', startedAt: Date.now(), baseline };
  notifyPopup('opening', '正在打开百度登录页…');

  current.tabId = await openTab(LOGIN_URL);
  current.status = 'waiting';
  notifyPopup('waiting', '请在打开的页面中登录百度账号（若当前浏览器已登录其他号，请先退出或使用无痕窗口）。若百度要求二次校验（短信/滑块），请完成它，通过后本扩展会自动继续');

  await waitLoginTrace(baseline);

  current.status = 'handshake';
  notifyPopup('handshake', '检测到新登录，正在完成会话握手（约 30~40 秒）…');
  current.consoleTabId = await openTab(CONSOLE_URL);
  await waitHandshake();

  current.status = 'submitting';
  notifyPopup('submitting', '正在回传登录信息…');
  const cookies = await pickBaiduCookies();
  if (cookies.length === 0) throw new Error('未读到百度 cookie');

  const res = await submitToNAS(cookies);

  current.status = 'ok';
  notifyPopup('ok', '登录成功：' + ((res.label || '账号') + ' 已保存到签到服务'));
  await closeTab(current.tabId);
  await closeTab(current.consoleTabId);
  current = null;
  return { ok: true, label: res.label || '', id: res.id || '' };
}

async function cancelLogin() {
  if (current) {
    await closeTab(current.tabId);
    await closeTab(current.consoleTabId);
    notifyPopup('canceled', '已取消');
    current = null;
  }
}

/**
 * 流程失败时的退出：**只回收 console 辅助页，保留登录标签页**。
 *
 * 2026-11-17 线上问题：二次校验期间被误判「登录完成」→ 打开 console 页 → 握手/回传失败
 * → 旧代码连登录页一起关掉，用户填了一半的二次校验被毁，且看不到任何失败原因。
 * 保留登录页后，用户可以在原页面完成（或重做）登录，再点一次「登录百度账号」重试。
 */
async function abandonLogin() {
  const old = current;
  current = null; // 先清状态，用户才可以立即重试
  if (old) await closeTab(old.consoleTabId);
}

/** 通知 popup（可能没开，忽略错误） */
function notifyPopup(status, message) {
  chrome.runtime.sendMessage({ type: 'login-status', status, message }).catch(() => {});
}

/* ---------------- 消息入口 ---------------- */

const KEY_PENDING = 'dumate_pending_login';
let starting = false; // 同步互斥：覆盖 runLogin 首个 await 之前的窗口

/**
 * 统一入口。两条触发路径（弹窗回调 / permissions.onAdded）都会走到这里，
 * 用同步标志位去重，避免权限确认框关闭弹窗后重复启动。
 */
function startLogin(cfg) {
  if (current) return Promise.reject(new Error('已有登录进行中，请先完成或取消'));
  if (starting) return Promise.resolve({ ok: true, deduped: true });
  starting = true;
  chrome.storage.session.remove(KEY_PENDING).catch(() => {});
  return runLogin(cfg).finally(() => { starting = false; });
}

/**
 * 安全网：权限确认框是模态的，会关掉扩展弹窗，弹窗里的回调随之丢失。
 * 权限授予成功后由这里接手，保证登录流程一定启动。
 */
chrome.permissions.onAdded.addListener(async () => {
  let pending = null;
  try {
    const v = await chrome.storage.session.get(KEY_PENDING);
    pending = v[KEY_PENDING] || null;
  } catch (e) {
    return;
  }
  if (!pending || !pending.nasOrigin) return;
  try {
    await startLogin({ nasOrigin: pending.nasOrigin, adminToken: pending.adminToken });
  } catch (e) {
    if (e && e.message) notifyPopup('error', e.message);
  }
});

chrome.runtime.onMessage.addListener((msg, sender, sendResponse) => {
  if (msg.type === 'start-login') {
    startLogin({ nasOrigin: msg.nasOrigin, adminToken: msg.adminToken })
      .then(res => sendResponse(res))
      .catch(e => {
        // 失败不毁尸：保留登录页，只提示原因与重试办法
        const why = (e && e.message) || String(e);
        notifyPopup('error', why + '（百度登录页已保留：可在原页面完成登录后，再点一次「登录百度账号」重试）');
        sendResponse({ ok: false, error: why });
        abandonLogin();
      });
    return true; // async response
  }
  if (msg.type === 'cancel-login') {
    cancelLogin().then(() => sendResponse({ ok: true }));
    return true;
  }
  if (msg.type === 'login-state') {
    sendResponse({ active: !!current, status: current ? current.status : 'idle' });
    return false;
  }
});
