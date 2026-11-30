/**
 * 扩展「登录判据」的契约测试（不依赖 Chrome API）。
 *
 * 与扩展共享同一份实现：require('../extension/identity.js')，
 * 即 background.js 通过 importScripts 加载的那一个文件。
 * 因此本测试守护的是**实现代码**，而不是语义副本：
 * 改 IDENTITY_NAMES、改签名算法、改完成判据的时间语义，这里都会跟着动。
 *
 * 另有一道结构性守护（场景11）：若有人把判据又内联回 background.js、
 * 让它与本模块脱钩，测试直接失败。
 *
 * 背景（2026-11-13 线上问题）：原判据只看「有没有登录痕迹」，
 * 已登录账号 A 时再添加 B，第一轮轮询立刻命中 A 的残留 cookie，
 * 于是直接进握手并关掉标签页，回传的仍是 A。
 */
const path = require('path');
const fs = require('fs');

const EXT_DIR = path.join(__dirname, '..', 'extension');
const {
  IDENTITY_NAMES, identitySignature, createLoginDetector,
  LOGIN_HOSTS, LANDING_HOSTS, hostOfUrl, isLoginLandingUrl, loginCompletionFrom,
} = require(path.join(EXT_DIR, 'identity.js'));

// 判据状态机的稳定窗口（单测用值，与 background.js 的 STABLE_MS 相互独立：
// 状态机语义由参数决定，background 的取值由场景 15 的结构守护校验）
const STABLE_MS = 2000;
const POLL_MS = 1500;
// background.js 的稳定窗口下限：二次校验期间签名会多次变化，太短会提前误判
const BG_STABLE_MS_MIN = 5000;

let pass = 0, fail = 0;
function check(name, cond) {
  if (cond) { pass++; console.log('  PASS', name); }
  else { fail++; console.log('  FAIL', name); }
}

const accountA = [
  { name: 'BDUSS', value: 'AAA' },
  { name: 'bce-session', value: 'sessA' },
  { name: 'bce-sessionid', value: 'sidA' },
  { name: 'bce-login-accountid', value: 'acctA' },
  { name: 'HMACCOUNT', value: 'h1' },
];
const accountB = [
  { name: 'BDUSS', value: 'BBB' },
  { name: 'bce-session', value: 'sessB' },
  { name: 'bce-sessionid', value: 'sidB' },
  { name: 'bce-login-accountid', value: 'acctB' },
  { name: 'HMACCOUNT', value: 'h2' },
];
/** 登录过程中的中间态：只换了一部分身份 cookie */
const intermediate = [
  { name: 'BDUSS', value: 'BBB' },
  { name: 'bce-session', value: 'sessA' },
  { name: 'bce-sessionid', value: 'sidA' },
  { name: 'bce-login-accountid', value: 'acctA' },
];

/**
 * 造一个「连续时钟」的采样器：调用之间时间不重置，模拟真实的 setTimeout 轮询。
 * 注意 POLL_MS(1500) < STABLE_MS(2000)，所以两次相同采样不足以满足稳定要求，
 * 实际需要 3 次（跨度 3000ms 才 ≥ 2000ms）。
 */
function makeFeeder(detector) {
  let t = 0;
  return function (...samples) {
    for (let i = 0; i < samples.length; i++) {
      if (detector.feed(identitySignature(samples[i]), t)) return i;
      t += POLL_MS;
    }
    return -1;
  };
}

console.log('=== 场景1: 共享模块导出完整 ===');
{
  check('IDENTITY_NAMES 是 Set', IDENTITY_NAMES instanceof Set);
  check('identitySignature 是函数', typeof identitySignature === 'function');
  check('createLoginDetector 是函数', typeof createLoginDetector === 'function');
}

console.log('\n=== 场景2: 身份 cookie 清单守护（误删会退化成「有痕迹即完成」）===');
{
  for (const n of ['bce-session', 'bce-sessionid', 'BDUSS', 'bce-login-accountid']) {
    check('清单包含 ' + n, IDENTITY_NAMES.has(n));
  }
  // 非身份类 cookie 不应进入签名，否则统计类抖动会被误判为换账号
  check('签名不含非身份类 cookie(HMACCOUNT)', !identitySignature(accountA).includes('HMACCOUNT'));
}

console.log('\n=== 场景3: 首登（浏览器无任何百度 cookie）===');
{
  const baseline = identitySignature([]);
  check('空 cookie 的基线为空串', baseline === '');
  const d = createLoginDetector(baseline, STABLE_MS);
  check('首个采样不立即判定', d.feed(identitySignature(accountA), 0) === false);
  check('稳定 2s 后判定完成', d.feed(identitySignature(accountA), STABLE_MS) === true);
}

console.log('\n=== 场景4: 已登录 A，再登录 B（本次修复的核心）===');
{
  const baseline = identitySignature(accountA);
  check('基线为账号A的签名', baseline.includes('acctA'));
  const feed = makeFeeder(createLoginDetector(baseline, STABLE_MS));
  check('A 的残留再多轮采样也不判完成', feed(accountA, accountA, accountA, accountA) === -1);
  check('换成 B：第 1 次采样不判完成', feed(accountB) === -1);
  check('换成 B：第 2 次采样跨度仅 1.5s，仍不判完成', feed(accountB) === -1);
  check('换成 B：第 3 次采样跨度到 3s，判完成', feed(accountB) === 0);
}

console.log('\n=== 场景5: 过渡态不得提前判定 ===');
{
  const baseline = identitySignature(accountA);
  const d = createLoginDetector(baseline, STABLE_MS);
  // 中间态出现 → 换回 A → 再出现中间态：每次变化都重置计时
  check('中间态只出现一轮不判定', d.feed(identitySignature(intermediate), 0) === false);
  check('回到基线后计时重置', d.feed(identitySignature(accountA), POLL_MS) === false);
  check('中间态重现但不足 2s 不判定', d.feed(identitySignature(intermediate), POLL_MS * 2) === false);
  check('中间态持续满 2s 才判定', d.feed(identitySignature(intermediate), POLL_MS * 2 + STABLE_MS) === true);
}

console.log('\n=== 场景6: 身份 cookie 被清空不得判为登录成功 ===');
{
  const baseline = identitySignature(accountA);
  const feed = makeFeeder(createLoginDetector(baseline, STABLE_MS));
  const empty = [{ name: 'HMACCOUNT', value: 'h9' }]; // 只剩非身份类
  check('签名变空不判定完成', feed(empty, empty, empty) === -1);
}

console.log('\n=== 场景7: 仅非身份类 cookie 变化不误判 ===');
{
  const baseline = identitySignature(accountA);
  const feed = makeFeeder(createLoginDetector(baseline, STABLE_MS));
  const noise = [...accountA, { name: 'HMACCOUNT', value: 'changed' }];
  check('统计类 cookie 抖动不判定完成', feed(noise, noise, noise) === -1);
}

console.log('\n=== 场景8: 签名顺序无关 ===');
{
  const reordered = [...accountA].reverse();
  check('cookie 顺序变化 签名不变', identitySignature(reordered) === identitySignature(accountA));
}

console.log('\n=== 场景9: 稳定性边界 ===');
{
  const baseline = '';
  const d1 = createLoginDetector(baseline, STABLE_MS);
  d1.feed(identitySignature(accountB), 0);
  check('差 1ms 不判定', d1.feed(identitySignature(accountB), STABLE_MS - 1) === false);
  const d2 = createLoginDetector(baseline, STABLE_MS);
  d2.feed(identitySignature(accountB), 0);
  check('刚好 stableMs 判定', d2.feed(identitySignature(accountB), STABLE_MS) === true);
}

console.log('\n=== 场景10: 对照旧判据（仅作反例，非发布代码）===');
{
  // v1.0.2 及更早的判据，保留在这里是为了说明「为什么必须比对基线」
  const TRACE_NAMES_OLD = new Set([
    'bce-session', 'bce-sessionid', 'bce-long-term-sessionid',
    'bce-user-info', 'BDUSS', 'bce-login-accountid',
  ]);
  const isCompleteOld = cs => cs.some(c => TRACE_NAMES_OLD.has(c.name));
  check('旧判据会把 A 的残留误判为完成', isCompleteOld(accountA));
  const feed = makeFeeder(createLoginDetector(identitySignature(accountA), STABLE_MS));
  check('新判据不会误判', feed(accountA, accountA, accountA) === -1);
}

console.log('\n=== 场景11: 结构性守护 —— 判据必须来自共享模块 ===');
{
  const bg = fs.readFileSync(path.join(EXT_DIR, 'background.js'), 'utf8');
  check('background.js 通过 importScripts 加载 identity.js',
    /importScripts\(\s*['"]identity\.js['"]\s*\)/.test(bg));
  check('background.js 从 self.DumateIdentity 取判据',
    /self\.DumateIdentity/.test(bg));
  check('background.js 未内联 identitySignature 实现',
    !/function\s+identitySignature\s*\(/.test(bg));
  check('background.js 未内联 IDENTITY_NAMES 清单',
    !/(const|let|var)\s+IDENTITY_NAMES\s*=/.test(bg));
  check('background.js 使用联合判据 loginCompletionFrom',
    /loginCompletionFrom\s*\(/.test(bg));
  check('background.js 使用 URL 判据 isLoginLandingUrl',
    /isLoginLandingUrl\s*\(/.test(bg));
  const m = bg.match(/const\s+STABLE_MS\s*=\s*(\d+)\s*;/);
  check('background.js 定义了 STABLE_MS', !!m);
  check('STABLE_MS ≥ ' + BG_STABLE_MS_MIN + '（二次校验期间不提前误判）',
    !!m && Number(m[1]) >= BG_STABLE_MS_MIN);
  check('background.js 失败路径保留登录页（abandonLogin 只关 console 页）',
    /function\s+abandonLogin\s*\(/.test(bg) && !/closeTab\(old\.tabId\)/.test(bg));
  check('background.js 回传前先取登录会话 id',
    /currentLoginSession\s*\(/.test(bg) && /login\/current/.test(bg));
  const id = fs.readFileSync(path.join(EXT_DIR, 'identity.js'), 'utf8');
  check('identity.js 用 IIFE 包裹（importScripts 注入全局时不泄漏顶层声明）',
    /\(function\s*\(root/.test(id));
}

/* ---------------- v1.0.5：URL 判据（二次校验不提前关闭） ----------------
 * 2026-11-17 线上问题：百度要二次校验时，账号密码通过后 BDUSS/PTOKEN 就已写入并
 * 趋于稳定，仅凭 cookie 判据会在校验完成前判定「登录完成」→ 打开 console 页把用户
 * 带离校验页 → 回传失败 → 登录页还被关掉。登录流程走完的唯一硬信号是 URL 离开登录域。
 */

console.log('\n=== 场景12: URL 判据 —— 登录域内一律不判完成 ===');
{
  check('LOGIN_HOSTS 覆盖 login.bce.baidu.com', LOGIN_HOSTS.has('login.bce.baidu.com'));
  check('LANDING_HOSTS 覆盖 console.bce.baidu.com', LANDING_HOSTS.has('console.bce.baidu.com'));
  const stillLoggingIn = [
    'https://login.bce.baidu.com/?from=dumate_ext&redirect=…',   // 账号密码输入
    'https://login.bce.baidu.com/verify?type=sms',               // 二次校验：短信
    'https://passport.baidu.com/v2/?login',                      // 老入口
    'https://wappass.baidu.com/slider',                          // 二次校验：滑块
    'https://hm.baidu.com/',                                     // 异常验证
  ];
  for (const u of stillLoggingIn) {
    check('仍在登录流程不判完成: ' + u, isLoginLandingUrl(u) === false);
  }
  const landed = [
    'https://console.bce.baidu.com/dumate/',
    'https://console.bce.baidu.com/',                            // redirect 落地根路径
    'https://bce.baidu.com/',                                    // 落地域裸域
  ];
  for (const u of landed) {
    check('已落地判完成: ' + u, isLoginLandingUrl(u) === true);
  }
  check('空 URL 不判完成', isLoginLandingUrl('') === false);
  check('坏 URL 不判完成', isLoginLandingUrl('not-a-url') === false);
  check('非 http(s) 不判完成', isLoginLandingUrl('ftp://console.bce.baidu.com/') === false);
  check('第三方域不判完成', isLoginLandingUrl('https://www.baidu.com/') === false);
  check('登录域大小写/前导点归一', isLoginLandingUrl('https://LOGIN.BCE.BAIDU.COM/') === false
    && hostOfUrl('https://a.b.com/') === 'a.b.com');
}

console.log('\n=== 场景13: 联合判据 —— 两条同时满足才算完成 ===');
{
  check('URL 未落地时签名再稳也不算完成', loginCompletionFrom('https://login.bce.baidu.com/verify', true) === false);
  check('URL 落地但签名未稳也不算完成', loginCompletionFrom('https://console.bce.baidu.com/dumate/', false) === false);
  check('URL 落地且签名稳定才完成', loginCompletionFrom('https://console.bce.baidu.com/dumate/', true) === true);
  check('拿不到 URL 时保守不完成', loginCompletionFrom('', true) === false);
}

console.log('\n=== 场景14: 二次校验全时序模拟（2026-11-17 线上问题回归） ===');
{
  // 用户在浏览器已登录 A 的情况下新登录 B，且 B 撞上二次校验
  const baseline = identitySignature(accountA);
  const detector = createLoginDetector(baseline, STABLE_MS);
  let t = 0;
  const feed = sig => { const done = detector.feed(identitySignature(sig), t); t += POLL_MS; return done; };
  // ① 账号密码通过：部分身份 cookie 先变（BDUSS 已下发），但页面仍在登录域等二次校验
  const halfLoggedIn = [
    { name: 'BDUSS', value: 'BBB' },               // 半登录态：先换了 BDUSS
    { name: 'bce-session', value: 'sessA' },        // console 会话还没换
    { name: 'bce-sessionid', value: 'sidA' },
    { name: 'bce-login-accountid', value: 'acctA' },
  ];
  // ② 用户读短信、回填验证码的几十秒里，半登录态持续稳定（旧代码正是在这里误判）
  for (let i = 0; i < 10; i++) {
    const sigDone = feed(halfLoggedIn);
    const landed = loginCompletionFrom('https://login.bce.baidu.com/verify?type=sms', sigDone);
    check('第 ' + (i + 1) + ' 轮半登录态稳定也不判完成', landed === false);
  }
  // ③ 二次校验通过：URL 跳到 console 落地域，签名随后也完成稳定
  const fullLogin = [
    { name: 'BDUSS', value: 'BBB' },
    { name: 'bce-session', value: 'sessB' },
    { name: 'bce-sessionid', value: 'sidB' },
    { name: 'bce-login-accountid', value: 'acctB' },
  ];
  const consoleUrl = 'https://console.bce.baidu.com/dumate/';
  check('URL 落地但签名刚开始变化：不算完成', loginCompletionFrom(consoleUrl, feed(fullLogin)) === false);
  check('URL 落地、签名第 2 次采样（1.5s）：不算完成', loginCompletionFrom(consoleUrl, feed(fullLogin)) === false);
  check('URL 落地、签名稳定满 2s：判定完成', loginCompletionFrom(consoleUrl, feed(fullLogin)) === true);
}

console.log('\n=== 场景15: 首登（无基线）也不会被二次校验坑 ===');
{
  // 浏览器本就没有任何百度 cookie：baseline 为空串
  const detector = createLoginDetector('', STABLE_MS);
  let t = 0;
  const feed = sig => { const done = detector.feed(identitySignature(sig), t); t += POLL_MS; return done; };
  const half = [{ name: 'BDUSS', value: 'BBB' }, { name: 'HMACCOUNT', value: 'x' }];
  for (let i = 0; i < 6; i++) {
    check('首登半登录态不提前完成', loginCompletionFrom('https://login.bce.baidu.com/', feed(half)) === false);
  }
  const full = [
    { name: 'BDUSS', value: 'BBB' },
    { name: 'bce-session', value: 'sessB' },
    { name: 'bce-login-accountid', value: 'acctB' },
  ];
  const consoleUrl = 'https://console.bce.baidu.com/dumate/';
  feed(full); feed(full);
  check('首登落地且稳定后完成', loginCompletionFrom(consoleUrl, feed(full)) === true);
}

/* ---------------- v1.0.5：classic service worker 分支冒烟 ----------------
 * 2026-11-17 复盘发现的测试盲区：本文件此前只用 require() 走 Node 分支 + 正则守护
 * background.js，从未验证 classic worker 里 importScripts 之后 self.DumateIdentity
 * 真的可用。而 v1.0.4「点登录没反应」正属这一类故障（SW 求值失败 → 注册失败）。
 * 这里用 vm 造一个最小 classic worker 沙箱，把顶层求值与消息入口跑一遍。
 */
console.log('\n=== 场景16: classic service worker 冒烟（vm 沙箱）===');
{
  const vm = require('vm');
  const bgSrc = fs.readFileSync(path.join(EXT_DIR, 'background.js'), 'utf8');
  const idSrc = fs.readFileSync(path.join(EXT_DIR, 'identity.js'), 'utf8');

  let msgListener = null;
  const sandbox = {
    console,
    self: {},
    setTimeout, clearTimeout,
    fetch: () => Promise.reject(new Error('test sandbox: no network')),
    importScripts(file) {
      if (file !== 'identity.js') throw new Error('unexpected importScripts: ' + file);
      vm.runInContext(idSrc, ctx);
    },
    chrome: {
      cookies: { getAll: async () => [] },
      tabs: {
        create: async () => ({ id: 1 }),
        get: async () => ({ id: 1, url: '' }),
        remove: async () => {},
      },
      permissions: {
        contains: async () => true,
        request: () => {},
        onAdded: { addListener() {} },
      },
      runtime: {
        onMessage: { addListener(fn) { msgListener = fn; } },
        sendMessage: async () => ({}),
        lastError: null,
      },
      storage: {
        local: { get: async () => ({}), set: async () => {} },
        session: { get: async () => ({}), set: async () => {}, remove: async () => {} },
      },
    },
  };
  const ctx = vm.createContext(sandbox);
  let evalOk = true, evalErr = '';
  try {
    vm.runInContext(bgSrc, ctx); // 顶层求值：真实浏览器里这步失败 = 注册失败 = 「点了没反应」
  } catch (e) {
    evalOk = false;
    evalErr = String((e && e.message) || e);
  }
  check('background.js 在 classic worker 沙箱里顶层求值不抛错' + (evalOk ? '' : '（' + evalErr + '）'), evalOk);
  check('importScripts 后 self.DumateIdentity 可用', !!sandbox.self.DumateIdentity
    && typeof sandbox.self.DumateIdentity.isLoginLandingUrl === 'function');
  check('消息入口已注册', typeof msgListener === 'function');
  let reply = null;
  if (msgListener) msgListener({ type: 'login-state' }, {}, r => { reply = r; });
  check('login-state 同步回 idle', !!reply && reply.status === 'idle');
}

console.log(`\n合计: ${pass} pass / ${fail} fail`);
if (fail) process.exit(1);
