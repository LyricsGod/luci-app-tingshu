/**
 * 网页端 v2 接口冒烟测试（jsdom）
 *
 * 验证新服务端（tingshu-server）提供的 v2 接口在网页端的接入：
 *   - 首屏走 cgi-ts/bootstrap（进度 / 合集 / 暂停记录 / 布局一次拿齐）
 *   - 元数据走 cgi-ts/meta?format=2（封面不再塞 base64，改成 /covers/<id> 地址）
 *   - 老格式的 base64 封面仍然认（服务端升级过程中两种形状会并存）
 *   - 保存书籍时不会把服务端封面清掉
 *
 * 运行：npm test（或 npm run test:v2）
 */
'use strict';

const fs = require('fs');
const path = require('path');
const { JSDOM } = require('jsdom');
const { installFakeIDB } = require('./helpers/fake-idb.cjs');

const ROOT = path.join(__dirname, '..');
const html = fs.readFileSync(path.join(ROOT, 'index.html'), 'utf8');
const appJs = fs.readFileSync(path.join(ROOT, 'app.js'), 'utf8');

const errors = [];
process.on('unhandledRejection', (e) => errors.push('unhandledRejection: ' + ((e && e.message) || e)));

const dom = new JSDOM(html, {
  url: 'http://127.0.0.1:8686/',
  runScripts: 'outside-only',
  pretendToBeVisual: true,
});
const w = dom.window;
w.addEventListener('error', (e) => errors.push('window.error: ' + ((e.error && e.error.message) || e.message)));
installFakeIDB(w);

const hex = (s) => Buffer.from(s, 'utf8').toString('hex');

const COVER_URL = '/covers/abc123?v=1700000000000';
const LEGACY_COVER_B64 = Buffer.from('legacy-cover-bytes').toString('base64');

const BOOKS = {
  root: '/mnt/books',
  books: [
    {
      id: 'santi',
      title: '三体',
      tracks: [
        { title: '01 地球往事', path: 'santi/01.mp3' },
        { title: '02 红岸', path: 'santi/02.mp3' },
      ],
    },
    {
      id: 'ming',
      title: '明朝那些事儿',
      tracks: [
        { title: '01', path: 'ming/01.mp3' },
        { title: '02', path: 'ming/02.mp3' },
        { title: '03. 龙岭迷窟 03', path: 'ming/03.mp3' },
      ],
    },
    {
      // 不在任何合集里：书架上会有它自己的卡片，方便单独断言封面
      id: 'solo',
      title: '散装的一本',
      tracks: [{ title: '01', path: 'solo/01.mp3' }],
    },
  ],
};

/* 新服务端：bootstrap + meta v2。
   meta 里故意混一条老格式（base64 封面），确认两种形状都能处理。 */
const routes = {
  'cgi-ts/auth': { ok: true, configured: true, authenticated: true, user: 'admin', role: 'admin' },
  'cgi-ts/bootstrap': {
    ok: true,
    user: 'admin',
    role: 'admin',
    versions: { lib: 'lib-1', meta: 'meta-1', cols: 'cols-1', progress: 1, pausemarks: 1, layout: 1 },
    progress: {
      ok: true,
      items: { [hex('net:santi')]: { index: 1, time: 42, done: [0], updatedAt: 1700000000000 } },
    },
    collections: [{ id: 'c1', name: '科幻', bookIds: ['net:santi'], createdAt: 1, updatedAt: 1 }],
    pausemarks: { items: [], removed: {} },
    layout: { columns: 3 },
  },
  'cgi-ts/meta': {
    ok: true,
    items: {
      // v2：封面是地址
      [hex('net:ming')]: {
        title: '明朝那些事儿（改）',
        desc: '老简介',
        palette: 2,
        coverUrl: COVER_URL,
        coverType: 'image/jpeg',
        updatedAt: 1700000000000,
      },
      // 老格式：封面是 base64（服务端升级过程中会并存）
      [hex('net:solo')]: {
        title: '',
        desc: '',
        palette: null,
        cover: LEGACY_COVER_B64,
        coverType: 'image/jpeg',
        updatedAt: 1700000000000,
      },
    },
  },
  'library.json': BOOKS,
};

const requests = [];
const metaPushes = [];
const metaPushUrls = [];

w.fetch = (input, init) => {
  const url = typeof input === 'string' ? input : (input && input.url) || '';
  requests.push({ url, init: init || null });
  if (init && init.body && typeof init.body === 'string' && url.includes('cgi-ts/meta')) {
    metaPushUrls.push(url);
    try { metaPushes.push(JSON.parse(init.body)); } catch { /* 忽略 */ }
  }
  const key = Object.keys(routes).find((k) => url.startsWith(k));
  const body = key ? routes[key] : { ok: true };
  return Promise.resolve({
    ok: true,
    status: 200,
    json: () => Promise.resolve(body),
    text: () => Promise.resolve(JSON.stringify(body)),
    blob: () => Promise.resolve(new w.Blob(['fake-cover'], { type: 'image/jpeg' })),
  });
};

/* jsdom 没实现的浏览器能力，按需打桩 */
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

const $ = (s) => w.document.querySelector(s);
const $$ = (s) => Array.from(w.document.querySelectorAll(s));
const click = (el) => el.dispatchEvent(new w.MouseEvent('click', { bubbles: true }));
const wait = (ms) => new Promise((r) => setTimeout(r, ms));

const results = [];
const check = (name, cond) => results.push([cond ? 'PASS' : 'FAIL', name]);

(async () => {
  try {
    w.eval(appJs);
  } catch (err) {
    errors.push('eval: ' + err.message);
  }
  await wait(600);

  /* ---- 首屏请求形状 ---- */
  check('首屏请求了 bootstrap', requests.some((r) => r.url.startsWith('cgi-ts/bootstrap')));
  check('首屏没有再单独拉进度', !requests.some((r) => r.url.startsWith('cgi-ts/progress')));
  check('首屏没有再单独拉合集', !requests.some((r) => r.url.startsWith('cgi-ts/collections')));
  check('首屏没有再单独拉暂停记录', !requests.some((r) => r.url.startsWith('cgi-ts/pausemarks')));
  check('首屏没有再单独拉布局', !requests.some((r) => r.url.startsWith('cgi-ts/layout')));
  check('元数据请求带 format=2',
    requests.some((r) => r.url.startsWith('cgi-ts/meta') && r.url.includes('format=2')));

  /* ---- bootstrap 里的数据都生效 ---- */
  check('布局来自 bootstrap（每行 3 本）', $('#bookGrid').style.gridTemplateColumns.includes('3'));
  check('进度来自 bootstrap（继续收听卡片出现）', !$('#resumeHero').hidden);
  check('合集来自 bootstrap（书架有合集卡片）', !!$('.collection-card'));

  /* ---- meta v2 / 老格式两种封面 ---- */
  const mingCard = $$('.book-card').find((c) => c.dataset.id === 'net:ming');
  const soloCard = $$('.book-card').find((c) => c.dataset.id === 'net:solo');
  check('找到《明朝那些事儿》卡片', !!mingCard);
  check('书名被 meta 覆盖', !!mingCard && mingCard.querySelector('.card-title').textContent === '明朝那些事儿（改）');

  const mingImg = mingCard && mingCard.querySelector('.book-cover img');
  check('v2 封面直接用服务端地址', !!mingImg && mingImg.getAttribute('src') === COVER_URL);

  const soloImg = soloCard && soloCard.querySelector('.book-cover img');
  check('老格式 base64 封面仍然识别', !!soloImg && String(soloImg.getAttribute('src')).startsWith('blob:'));

  /* ---- 只改简介：v2 写入不带封面，也不该去动 /covers ---- */
  const before = metaPushes.length;
  click(mingCard.querySelector('.card-edit'));
  await wait(120);
  check('编辑器打开', !$('#editSheet').hidden);

  const preview = $('#editCover img');
  check('编辑器预览显示服务端封面', !!preview && preview.getAttribute('src') === COVER_URL);

  $('#editDesc').value = '新简介';
  click($('#editSave'));
  await wait(400);

  const pushed = metaPushes.slice(before);
  const pushedUrls = metaPushUrls.slice(before);
  check('保存后推送了元数据', pushed.length === 1);
  check('推送走 v2（format=2）', pushedUrls.length === 1 && pushedUrls[0].includes('format=2'));

  const body = pushed[0] || {};
  check('v2 推送不带封面 base64', body.cover === undefined && body.coverType === undefined);
  check('封面没动时不带 coverAction', body.coverAction === undefined);
  check('推送里的书名 / 简介正确', body.title === '明朝那些事儿（改）' && body.desc === '新简介');
  check('只改文字时不去碰 /covers', !requests.some((r) => r.url.startsWith('/covers/')));

  const afterImg = $$('.book-card').find((c) => c.dataset.id === 'net:ming').querySelector('.book-cover img');
  check('保存后卡片仍显示服务端封面', !!afterImg && afterImg.getAttribute('src') === COVER_URL);

  /* ---- 明确放弃封面：v2 写入带 coverAction=clear ---- */
  const beforeClear = metaPushes.length;
  click($$('.book-card').find((c) => c.dataset.id === 'net:ming').querySelector('.card-edit'));
  await wait(120);
  click($('#resetCoverBtn'));
  await wait(60);
  click($('#editSave'));
  await wait(400);

  const cleared = metaPushes.slice(beforeClear);
  check('放弃封面后推送了元数据', cleared.length === 1);
  check('放弃封面走 coverAction=clear', (cleared[0] || {}).coverAction === 'clear');
  check('放弃封面仍然不带 base64', (cleared[0] || {}).cover === undefined);
  const clearedCard = $$('.book-card').find((c) => c.dataset.id === 'net:ming');
  check('放弃封面后卡片不再显示自定义封面', !clearedCard.querySelector('.book-cover img'));

  check('没有未捕获异常', errors.length === 0);

  for (const [status, name] of results) console.log(`${status}  ${name}`);
  const failed = results.filter(([s]) => s === 'FAIL').length;
  console.log(`\n总计 ${results.length - failed}/${results.length}`);
  if (failed) {
    console.log('失败项:');
    for (const [s, name] of results.filter(([st]) => st === 'FAIL')) console.log(' -', name);
    if (errors.length) console.log('异常:', errors);
    process.exit(1);
  }
})();
