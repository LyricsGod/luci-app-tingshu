/**
 * LuCI 管理页冒烟测试（不需要真实 LuCI）
 *
 * 用最小 mock 执行 openwrt/htdocs/luci-static/resources/view/tingshu/main.js，
 * 确认：
 *   - 页面能加载、能渲染；
 *   - 新服务端相关的选项都在（server / flush_interval / duration_workers / scan_workers / scan_stat_files）；
 *   - 默认值、可选值正确；
 *   - 装了 tingshu-server 时状态文案走「新服务」分支。
 *
 * 运行：node test/luci-view-smoke.cjs
 */
'use strict';

const fs = require('fs');
const path = require('path');

const ROOT = path.join(__dirname, '..');
const code = fs.readFileSync(path.join(ROOT, 'openwrt/htdocs/luci-static/resources/view/tingshu/main.js'), 'utf8');

const results = [];
const check = (name, cond) => results.push([cond ? 'PASS' : 'FAIL', name]);

function format(str, args) {
  let i = 0;
  return String(str).replace(/%[sd]/g, () => (i < args.length ? args[i++] : ''));
}

function makeEnv(opts) {
  const options = new Map();
  const state = { uci: Object.assign({ server: 'auto', port: '8686', books_dir: '/mnt/books' }, opts.uci || {}) };

  const _ = (s) => {
    const obj = new String(s);
    obj.format = (...args) => format(s, args);
    return obj;
  };

  const E = (tag, attrs, children) => ({ tag, attrs: attrs || {}, children: children || [] });

  const makeOption = (type, name) => {
    const o = { type, name, values: [] };
    o.value = (v, label) => { o.values.push([v, label]); return o; };
    return o;
  };

  const form = {
    Map: function (config, title, desc) {
      this.config = config;
      this.sections = [];
      this.section = (cls, name, type) => {
        const s = { options: [], option: (ctor, optName, optTitle, optDesc) => {
          const o = ctor(optName, optTitle, optDesc);
          o.title = optTitle;
          o.description = optDesc;
          s.options.push(o);
          options.set(optName, o);
          return o;
        } };
        this.sections.push(s);
        return s;
      };
      this.render = () => ({ rendered: true, sections: this.sections });
    },
    Flag: (n) => makeOption('Flag', n),
    Value: (n) => makeOption('Value', n),
    ListValue: (n) => makeOption('ListValue', n),
    DummyValue: (n) => makeOption('DummyValue', n),
    Button: (n) => makeOption('Button', n),
    NamedSection: function () {},
  };

  const uci = {
    load: () => Promise.resolve(),
    get: (cfg, sec, key) => state.uci[key],
  };

  const fsMock = {
    stat: (p) => (opts.hasBinary ? Promise.resolve({ type: 'file', size: 1234 }) : Promise.reject(new Error('ENOENT'))),
    exec: (p, args) => {
      if (p === '/usr/lib/tingshu/scanjob.sh' && args && args[0] === 'ping') {
        return opts.alive ? Promise.resolve({ code: 0, stdout: '{"ok":true}' })
                          : Promise.resolve({ code: 1, stdout: '' });
      }
      return Promise.resolve({ code: 0, stdout: '' });
    },
  };

  const ui = { addNotification: () => {} };

  const view = { extend: (obj) => obj };

  const win = {
    location: { hostname: '127.0.0.1' },
    setTimeout: () => 0,
    clearInterval: () => {},
    setInterval: () => 0,
  };

  const doc = { getElementById: () => null };

  return { _, E, form, uci, fsMock, ui, view, win, doc, options };
}

function loadView(env) {
  const body = '"use strict";\n' + code.replace(/^'require [^']+';\n/gm, '');
  const factory = new Function(
    'view', 'form', 'uci', 'fs', 'ui', '_', 'E', 'window', 'document',
    body
  );
  return factory(env.view, env.form, env.uci, env.fsMock, env.ui, env._, env.E, env.win, env.doc);
}

async function run() {
  const env = makeEnv({ hasBinary: true, alive: true, uci: { server: 'auto' } });

  const obj = loadView(env);

  check('页面对象能创建', !!obj && typeof obj.load === 'function' && typeof obj.render === 'function');

  // 执行 load（会探测二进制和控制 socket）
  await obj.load();

  const view = obj.render();
  check('页面能渲染', !!view && view.rendered === true);

  for (const name of ['server', 'flush_interval', 'duration_workers', 'scan_workers', 'scan_stat_files', '_serverinfo']) {
    check('有选项 ' + name, env.options.has(name));
  }

  const server = env.options.get('server');
  check('server 是下拉选项', server && server.type === 'ListValue');
  check('server 默认 auto', server && server.default === 'auto');
  check('server 提供 auto/go/legacy',
    server && ['auto', 'go', 'legacy'].every((v) => server.values.some(([val]) => val === v)));

  const flush = env.options.get('flush_interval');
  check('flush_interval 默认 30s', flush && flush.default === '30s');
  const dw = env.options.get('duration_workers');
  check('duration_workers 默认 3', dw && dw.default === '3');
  const sw = env.options.get('scan_workers');
  check('scan_workers 默认 4', sw && sw.default === '4');
  const stat = env.options.get('scan_stat_files');
  check('scan_stat_files 默认开启', stat && stat.default === '1');

  // 状态文案：装了二进制且 ping 通
  const info = env.options.get('_serverinfo');
  const node = info.cfgvalue();
  const text = JSON.stringify(node);
  check('状态显示新服务运行中', /新服务|tingshu-server/.test(text));

  // 没装二进制时：auto 应该提示用旧实现
  const env2 = makeEnv({ hasBinary: false, alive: false, uci: { server: 'auto' } });
  const obj2 = loadView(env2);
  await obj2.load();
  obj2.render();
  const info2 = env2.options.get('_serverinfo').cfgvalue();
  check('没二进制时提示旧实现', /旧实现/.test(JSON.stringify(info2)));

  for (const [status, name] of results) console.log(`${status}  ${name}`);
  const failed = results.filter(([s]) => s === 'FAIL').length;
  console.log(`\n总计 ${results.length - failed}/${results.length}`);
  if (failed) process.exit(1);
}

run().catch((err) => {
  console.error('测试出错:', err);
  process.exit(1);
});
