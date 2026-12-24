'use strict';

/* 极简 IndexedDB：jsdom 不带，而 app.js 的进度 / 设置 / 元数据都走它。
   只实现用到的 API，让持久化路径在测试里也真正被执行。
   web-smoke.cjs 与 web-smoke-v2.cjs 共用。 */

function installFakeIDB(win) {
  const stores = new Map();

  const later = (fn) => {
    const req = {};
    setTimeout(() => {
      try {
        req.result = fn();
        if (req.onsuccess) req.onsuccess();
      } catch (err) {
        req.error = err;
        if (req.onerror) req.onerror();
      }
    }, 0);
    return req;
  };

  const storeApi = (name) => {
    const bucket = () => stores.get(name);
    return {
      get: (key) => later(() => bucket().data.get(key)),
      getAll: () => later(() => Array.from(bucket().data.values())),
      put: (value, key) => later(() => {
        const k = key !== undefined ? key : (bucket().keyPath ? value[bucket().keyPath] : undefined);
        bucket().data.set(k, value);
        return k;
      }),
      delete: (key) => later(() => { bucket().data.delete(key); }),
      clear: () => later(() => { bucket().data.clear(); }),
    };
  };

  win.indexedDB = {
    open() {
      const db = {
        objectStoreNames: { contains: (n) => stores.has(n) },
        createObjectStore: (n, opt) => {
          stores.set(n, { keyPath: opt && opt.keyPath, data: new Map() });
        },
        transaction: (n) => ({ objectStore: () => storeApi(n) }),
        close() {},
      };
      const req = {};
      setTimeout(() => {
        req.result = db;
        if (req.onupgradeneeded) req.onupgradeneeded();
        if (req.onsuccess) req.onsuccess();
      }, 0);
      return req;
    },
  };
}

module.exports = { installFakeIDB };
