/**
 * 端到端冒烟：真实 tingshu-server + 真实 app.js（jsdom）
 *
 * 验证网页端接上 v2 接口后在真实服务端上的行为：
 *   - 首屏走 bootstrap（进度 / 合集 / 暂停记录 / 布局一次拿齐）
 *   - 元数据走 meta?format=2，自定义封面变成 /covers/<id> 静态文件
 *   - 封面文件真的能取到，时长接口能算出真实 mp3 的时长
 *
 * 运行：npm run test:e2e
 *   - 需要 Go 工具链（会临时编译一份二进制），或用 TINGSHU_SERVER_BIN 指定现成的
 *   - 没有 Go 时直接跳过（CI 的 check 作业不跑这个）
 */
'use strict';

const fs = require('fs');
const os = require('os');
const path = require('path');
const { spawn, execFileSync } = require('child_process');
const { JSDOM } = require('jsdom');
const { installFakeIDB } = require('./helpers/fake-idb.cjs');

const ROOT = path.join(__dirname, '..');
const SERVER_DIR = path.join(ROOT, 'server');
const html = fs.readFileSync(path.join(ROOT, 'index.html'), 'utf8');
const appJs = fs.readFileSync(path.join(ROOT, 'app.js'), 'utf8');

/* ---- 二进制 ---- */
let bin = process.env.TINGSHU_SERVER_BIN || '';
let builtBin = false;
if (!bin) {
  try {
    bin = path.join(os.tmpdir(), `tingshu-server-e2e-${process.pid}`);
    execFileSync('go', ['build', '-o', bin, './cmd/tingshu-server'], {
      cwd: SERVER_DIR,
      stdio: 'pipe',
      env: { ...process.env, CGO_ENABLED: '0' },
    });
    builtBin = true;
  } catch (err) {
    console.log('SKIP  没有 Go 工具链，跳过端到端测试（可用 TINGSHU_SERVER_BIN 指定二进制）');
    process.exit(0);
  }
}

/* ---- 数据 ---- */
const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'tingshu-e2e-'));
const books = path.join(tmp, 'books');
const data = path.join(tmp, 'data');
const run = path.join(tmp, 'run');

const hex = (s) => Buffer.from(s, 'utf8').toString('hex');

function mp3(frames) {
  const out = Buffer.alloc(frames * 417);
  for (let i = 0; i < frames; i++) {
    out[i * 417] = 0xff;
    out[i * 417 + 1] = 0xfb;
    out[i * 417 + 2] = 0x90;
    out[i * 417 + 3] = 0x00;
  }
  return out;
}

fs.mkdirSync(path.join(books, '三体'), { recursive: true });
fs.mkdirSync(path.join(books, '明朝'), { recursive: true });
fs.mkdirSync(path.join(data, 'meta'), { recursive: true });
fs.writeFileSync(path.join(books, '三体', '001.mp3'), mp3(100));
fs.writeFileSync(path.join(books, '三体', '002.mp3'), mp3(50));
fs.writeFileSync(path.join(books, '三体', 'cover.jpg'), Buffer.concat([Buffer.from([0xff, 0xd8, 0xff, 0xe0]), Buffer.alloc(64, 0x30)]));
fs.writeFileSync(path.join(books, '明朝', '001.mp3'), mp3(80));

const COVER_BYTES = Buffer.from('fake-cover-bytes');
const META_ID = hex('net:明朝');
fs.writeFileSync(
  path.join(data, 'meta', `${META_ID}.json`),
  JSON.stringify({
    id: META_ID,
    title: '明朝那些事儿（改）',
    desc: '服务端简介',
    palette: 2,
    cover: COVER_BYTES.toString('base64'),
    coverType: 'image/jpeg',
    updatedAt: 1700000000000,
  }),
);

/* ---- 启动服务 ---- */
const port = 18000 + Math.floor(Math.random() * 2000);
const base = `http://127.0.0.1:${port}`;
const srv = spawn(bin, [
  '-listen', `127.0.0.1:${port}`,
  '-books', books,
  '-data', data,
  '-static', path.join(ROOT, 'openwrt', 'src', 'www'),
  '-run', run,
  '-legacy-www', path.join(run, 'www'),
  '-ctl', path.join(run, 'ctl.sock'),
  '-flush', '1s',
], { stdio: ['ignore', 'pipe', 'pipe'] });

let srvLog = '';
srv.stdout.on('data', (d) => { srvLog += d; });
srv.stderr.on('data', (d) => { srvLog += d; });

const cleanup = () => {
  try { srv.kill(); } catch { /* 已退出 */ }
  try { fs.rmSync(tmp, { recursive: true, force: true }); } catch { /* 忽略 */ }
  if (builtBin) { try { fs.rmSync(bin, { force: true }); } catch { /* 忽略 */ } }
};
process.on('exit', cleanup);

/* ---- 带 cookie 的请求封装（jsdom 没有 cookie 罐，node fetch 也不管 cookie） ---- */
const jar = new Map();
function cookieHeader() {
  return [...jar.entries()].map(([k, v]) => `${k}=${v}`).join('; ');
}
async function api(pathname, init = {}) {
  const headers = { ...(init.headers || {}) };
  if (jar.size) headers.Cookie = cookieHeader();
  const res = await fetch(base + pathname, { ...init, headers });
  const setCookies = typeof res.headers.getSetCookie === 'function'
    ? res.headers.getSetCookie()
    : (res.headers.get('set-cookie') ? [res.headers.get('set-cookie')] : []);
  for (const c of setCookies) {
    const pair = c.split(';')[0];
    const i = pair.indexOf('=');
    if (i > 0) jar.set(pair.slice(0, i).trim(), pair.slice(i + 1).trim());
  }
  return res;
}

const wait = (ms) => new Promise((r) => setTimeout(r, ms));

async function waitFor(fn, what, timeoutMs = 15000) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    try {
      if (await fn()) return true;
    } catch { /* 还没起来 */ }
    if (Date.now() > deadline) throw new Error(`等待超时：${what}\n服务端日志：\n${srvLog}`);
    await wait(100);
  }
}

const results = [];
const check = (name, cond) => results.push([cond ? 'PASS' : 'FAIL', name]);
const errors = [];

(async () => {
  /* 1) 服务就绪 → 走真实的首次初始化流程建管理员 */
  await waitFor(async () => (await api('/cgi-ts/auth?action=status')).ok, '服务启动');
  const setup = await api('/cgi-ts/auth?action=setup', {
    method: 'POST',
    headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
    body: 'u=admin&p=password123',
  });
  const setupBody = await setup.json();
  check('首次初始化管理员成功', setup.ok && setupBody.ok === true && !!setupBody.token);
  check('登录 cookie 已下发', jar.has('tingshu_session'));

  /* 2) 等首轮扫描完成（library.json 可用） */
  await waitFor(async () => (await api('/library.json')).ok, '首轮扫描');

  /* 3) 在 jsdom 里跑真实 app.js，请求打到真实服务 */
  const dom = new JSDOM(html, { url: base + '/', runScripts: 'outside-only', pretendToBeVisual: true });
  const w = dom.window;
  w.addEventListener('error', (e) => errors.push('window.error: ' + ((e.error && e.error.message) || e.message)));
  installFakeIDB(w);

  const requests = [];
  const metaPushes = [];
  const metaPushUrls = [];
  w.fetch = (input, init = {}) => {
    const url = typeof input === 'string' ? input : (input && input.url) || '';
    requests.push(url);
    if (init.body && typeof init.body === 'string' && url.includes('cgi-ts/meta')) {
      metaPushUrls.push(url);
      try { metaPushes.push(JSON.parse(init.body)); } catch { /* 忽略 */ }
    }
    const headers = { ...(init.headers || {}) };
    if (jar.size) headers.Cookie = cookieHeader();
    // node 的 fetch 不认 cache / credentials / keepalive，交给浏览器缓存的语义这里不需要
    const { cache, credentials, keepalive, ...rest } = init;
    return fetch(new URL(url, base + '/').toString(), { ...rest, headers });
  };

  w.matchMedia = (query) => ({ matches: false, media: query, addEventListener() {}, removeEventListener() {} });
  w.URL.createObjectURL = () => 'blob:fake-' + Math.random().toString(36).slice(2);
  w.URL.revokeObjectURL = () => {};
  w.scrollTo = () => {};
  w.TextEncoder = TextEncoder;
  w.TextDecoder = TextDecoder;
  w.HTMLCanvasElement.prototype.getContext = () => null;
  w.HTMLMediaElement.prototype.play = function () { return Promise.resolve(); };
  w.HTMLMediaElement.prototype.pause = function () {};
  w.HTMLMediaElement.prototype.load = function () {};
  Object.defineProperty(w.HTMLElement.prototype, 'clientWidth', { get() { return 300; } });
  Object.defineProperty(w.HTMLElement.prototype, 'clientHeight', { get() { return 300; } });

  process.on('unhandledRejection', (e) => errors.push('unhandledRejection: ' + ((e && e.message) || e)));

  try {
    w.eval(appJs);
  } catch (err) {
    errors.push('eval: ' + err.message);
  }
  await wait(1500);

  const $ = (s) => w.document.querySelector(s);
  const $$ = (s) => Array.from(w.document.querySelectorAll(s));
  const click = (el) => el.dispatchEvent(new w.MouseEvent('click', { bubbles: true }));

  /* ---- 首屏请求形状 ---- */
  check('书架渲染出 2 本书', $$('.book-card').length === 2);
  check('请求了 library.json', requests.some((u) => u.startsWith('library.json')));
  check('请求了 bootstrap', requests.some((u) => u.startsWith('cgi-ts/bootstrap')));
  check('元数据请求带 format=2',
    requests.some((u) => u.startsWith('cgi-ts/meta') && u.includes('format=2')));
  check('首屏没有单独拉进度 / 合集 / 暂停记录 / 布局',
    !requests.some((u) => u.startsWith('cgi-ts/progress')
      || u.startsWith('cgi-ts/collections')
      || u.startsWith('cgi-ts/pausemarks')
      || u.startsWith('cgi-ts/layout')));

  /* ---- v2 元数据与封面 ---- */
  const mingCard = $$('.book-card').find((c) => c.dataset.id === 'net:明朝');
  check('找到《明朝》卡片', !!mingCard);
  check('书名被服务端元数据覆盖',
    !!mingCard && mingCard.querySelector('.card-title').textContent === '明朝那些事儿（改）');

  const img = mingCard && mingCard.querySelector('.book-cover img');
  const coverSrc = img ? img.getAttribute('src') : '';
  check('自定义封面指向 /covers/<id>', coverSrc.startsWith(`/covers/${META_ID}`));

  const coverRes = await api(coverSrc || '/covers/none');
  const coverBlob = Buffer.from(await coverRes.arrayBuffer());
  check('封面文件能取到且内容一致',
    coverRes.ok && coverBlob.equals(COVER_BYTES));
  check('封面响应带缓存头',
    /immutable/.test(coverRes.headers.get('cache-control') || ''));

  /* ---- 服务端接口本身（真实数据） ---- */
  const metaRes = await api('/cgi-ts/meta?format=2');
  const metaBody = await metaRes.json();
  const metaItem = (metaBody.items || {})[META_ID] || {};
  check('meta v2 不含封面 base64', metaItem.cover === undefined && !!metaItem.coverUrl);

  const durRes = await api('/cgi-ts/durations?b=' + encodeURIComponent('三体'));
  const durBody = await durRes.json();
  const durItems = durBody.items || {};
  check('时长接口算出 2 章', Object.keys(durItems).length === 2);
  check('时长数值合理（100 帧 ≈ 2.6 秒）',
    Object.values(durItems).every((v) => v > 1 && v < 4));

  const bootRes = await api('/cgi-ts/bootstrap');
  const bootBody = await bootRes.json();
  check('bootstrap 结构完整',
    bootBody.ok === true && !!bootBody.versions && !!bootBody.progress
    && Array.isArray(bootBody.collections) && !!bootBody.pausemarks && !!bootBody.layout);

  /* ---- 网页端保存：v2 写入，封面不能被抹掉 ---- */
  const mingCard2 = $$('.book-card').find((c) => c.dataset.id === 'net:明朝');
  click(mingCard2.querySelector('.card-edit'));
  await wait(150);
  $('#editDesc').value = '端到端新简介';
  click($('#editSave'));
  await wait(600);

  check('保存走 v2 写入（format=2）', metaPushUrls.some((u) => u.includes('format=2')));
  check('v2 写入不带封面 base64', metaPushes.length > 0 && metaPushes.every((b) => b.cover === undefined));
  check('只改文字时没有碰 /covers', !requests.some((u) => u.startsWith('/covers/')));

  const legacyAfter = await (await api('/cgi-ts/meta?b=' + META_ID)).json();
  const legacyItem = (legacyAfter.items || {})[META_ID] || {};
  check('保存后简介已更新', legacyItem.desc === '端到端新简介');
  check('保存后封面没被抹掉（旧格式仍有 base64）',
    legacyItem.cover === COVER_BYTES.toString('base64'));

  /* ---- 服务端 v2 写入接口 ---- */
  const NEW_COVER = Buffer.from('e2e-new-cover-bytes');
  const putRes = await api('/covers/' + META_ID, {
    method: 'PUT',
    headers: { 'Content-Type': 'image/png' },
    body: NEW_COVER,
  });
  const putBody = await putRes.json();
  check('PUT /covers 成功并返回地址',
    putRes.ok && putBody.ok === true && String(putBody.coverUrl || '').startsWith('/covers/' + META_ID));

  const legacyPut = await (await api('/cgi-ts/meta?b=' + META_ID)).json();
  check('PUT 后旧格式同步了新封面',
    ((legacyPut.items || {})[META_ID] || {}).cover === NEW_COVER.toString('base64'));

  const newCoverRes = await api(putBody.coverUrl);
  const newCoverBlob = Buffer.from(await newCoverRes.arrayBuffer());
  check('新封面文件内容正确', newCoverRes.ok && newCoverBlob.equals(NEW_COVER));

  const keepRes = await api('/cgi-ts/meta?format=2', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ id: META_ID, title: '明朝那些事儿（改）', desc: '再改一次', palette: 2, updatedAt: 1700000009000 }),
  });
  check('v2 只改文字成功', keepRes.ok);
  const legacyKeep = await (await api('/cgi-ts/meta?b=' + META_ID)).json();
  const keepItem = (legacyKeep.items || {})[META_ID] || {};
  check('v2 只改文字不会动封面',
    keepItem.cover === NEW_COVER.toString('base64') && keepItem.desc === '再改一次');

  const delRes = await api('/covers/' + META_ID, { method: 'DELETE' });
  check('DELETE /covers 成功', delRes.ok);
  const legacyDel = await (await api('/cgi-ts/meta?b=' + META_ID)).json();
  check('DELETE 后旧格式里没有封面', ((legacyDel.items || {})[META_ID] || {}).cover === undefined);
  const goneRes = await api('/covers/' + META_ID);
  check('DELETE 后封面文件 404', goneRes.status === 404);

  check('没有未捕获异常', errors.length === 0);

  for (const [status, name] of results) console.log(`${status}  ${name}`);
  const failed = results.filter(([s]) => s === 'FAIL').length;
  console.log(`\n总计 ${results.length - failed}/${results.length}`);
  if (failed) {
    console.log('失败项:');
    for (const [, name] of results.filter(([st]) => st === 'FAIL')) console.log(' -', name);
    if (errors.length) console.log('异常:', errors);
    if (srvLog) console.log('服务端日志:\n' + srvLog);
    cleanup();
    process.exit(1);
  }
  cleanup();
  process.exit(0);
})().catch((err) => {
  console.error('端到端测试出错:', err.message);
  if (srvLog) console.error('服务端日志:\n' + srvLog);
  cleanup();
  process.exit(1);
});
