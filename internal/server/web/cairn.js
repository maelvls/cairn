/*
 * cairn.js — client library for artifacts hosted on a Cairn server.
 *
 * Served at /cairn.js and inside every version's URL space, so artifacts can
 * load it with a relative <script src="./cairn.js"></script>.
 *
 * Two backends, same API:
 *  - remote: the page is served by Cairn under /artifacts/{id}/{vid}/ (or
 *    /{slug}/, the artifact named by <meta name="cairn:artifact">) and all
 *    calls proxy to the server APIs (auth travels with the session cookie).
 *    Under /artifacts/{id}/latest/ the page pins itself to the version that
 *    was newest when it loaded, so a push made while it is open never points
 *    this page's code at another version's database or files.
 *  - debug: the page runs outside a Cairn server (local dev server, file://).
 *    Data lives in an in-browser SQLite (sql.js/WebAssembly) persisted to
 *    browser storage (IndexedDB), and the user is {id: 0, name: "Debug"}.
 *
 * API:
 *   cairn.mode                    'remote' | 'debug'
 *   await cairn.ready()           wait for the backend to be usable
 *   await cairn.me()              current user or null (anonymous)
 *   await cairn.users()           global user directory [{id,name,email}]
 *   await cairn.artifact()        artifact metadata
 *   await cairn.versions()        version list (newest first)
 *   await cairn.db.query(sql, params?, {version}?)  → {columns,types,rows,...}
 *   await cairn.db.batch([{sql,params}...])         atomic transaction
 *   await cairn.db.migrate(name, [{sql,params}...]) run-once schema migration
 *   await cairn.files.list({version}?)        [{path, size, modifiedAt}]
 *   await cairn.files.upload(path, data)      store a file (Blob/File/string)
 *   await cairn.files.download(path, {version}?)  → Blob, or null when absent
 *   await cairn.files.remove(path)            delete a file
 *   cairn.files.url(path, {version}?)         direct URL (remote; null in debug)
 *   await cairn.ai.ask(prompt, {system, maxTokens, model}?)    → text (Claude)
 *   await cairn.ai.chat([{role, content}...], {system, maxTokens, model}?) → text
 *   await cairn.ai.complete({prompt|messages, system, max_tokens, model})
 *                                 → {text, model, usage, stop_reason}
 *   await cairn.ai.status()       {enabled, model, remaining, ...}; null signed out
 *     (cairn.ai uses the server's Anthropic key: signed-in users only, daily
 *     quota; errors carry .status: 401 signed out, 429 quota, 503 no key)
 *   cairn.login()               redirect to the login page and back
 */
(function (global) {
  'use strict';

  // Under /{slug}/ (an artifact's short address) the path names no
  // artifact: Cairn puts it in <meta name="cairn:artifact"> instead.
  function pageMeta(name) {
    var el = global.document && document.querySelector('meta[name="cairn:' + name + '"]');
    return el ? el.getAttribute('content') : null;
  }
  var match = location.pathname.match(/^\/(?:artifacts|shared)\/([^\/]+)\/([^\/]+)\/?/);
  if (!match && pageMeta('artifact')) match = [null, pageMeta('artifact'), pageMeta('version') || 'latest'];
  var isRemote = location.protocol !== 'file:' && !!match;
  var artifactId = isRemote ? match[1] : 'debug-artifact';
  var versionId = isRemote ? match[2] : 'debug-version';
  var LATEST = 'latest';

  // ------------------------------------------------------------------ remote
  function api(path, options) {
    return fetch(path, options).then(function (resp) {
      if (resp.status === 401) return null;
      if (!resp.ok) {
        return resp.json().catch(function () { return {}; }).then(function (body) {
          throw new Error(body.error || ('HTTP ' + resp.status));
        });
      }
      return resp.json();
    });
  }

  function post(path, body) {
    return api(path, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    });
  }

  // pinVersion resolves the "latest" alias to a real version id, once: the
  // page keeps talking to the version it was loaded from. Until (or unless)
  // the lookup succeeds, calls use the alias and the server resolves it.
  var pinning = null;
  function pinVersion() {
    if (versionId !== LATEST) return Promise.resolve(versionId);
    if (!pinning) {
      pinning = api('/api/artifacts/' + artifactId + '/versions/' + LATEST).then(function (v) {
        if (!v || !v.id) return LATEST; // anonymous on a private artifact
        versionId = v.id;
        if (global.cairn) {
          global.cairn.versionId = v.id;
          global.cairn.db.downloadURL = dbDownloadURL();
        }
        return v.id;
      }, function () {
        pinning = null; // transient failure: retry on the next call
        return LATEST;
      });
    }
    return pinning;
  }

  // versionFor returns the version a call targets: an explicit {version}
  // option, else the page's own (pinned) version.
  function versionFor(opts) {
    return (opts && opts.version) ? Promise.resolve(opts.version) : pinVersion();
  }

  function dbDownloadURL() {
    return '/api/artifacts/' + artifactId + '/versions/' + versionId + '/db/download';
  }

  // fileURL builds the storage URL for a file path, encoding each segment.
  function fileURL(path, vid) {
    return '/api/artifacts/' + artifactId + '/versions/' + (vid || versionId) +
      '/files/' + String(path).split('/').map(encodeURIComponent).join('/');
  }

  var remote = {
    ready: function () { return pinVersion().then(function () {}); },
    me: function () { return api('/api/me'); },
    users: function () { return api('/api/users') || []; },
    artifact: function () { return api('/api/artifacts/' + artifactId); },
    versions: function () { return api('/api/artifacts/' + artifactId + '/versions'); },
    query: function (sql, params, opts) {
      return versionFor(opts).then(function (vid) {
        return post('/api/artifacts/' + artifactId + '/versions/' + vid + '/db/query',
          { sql: sql, params: params || [] });
      });
    },
    batch: function (statements) {
      return pinVersion().then(function (vid) {
        return post('/api/artifacts/' + artifactId + '/versions/' + vid + '/db/batch',
          { statements: statements });
      });
    },
    listFiles: function (opts) {
      return versionFor(opts).then(function (vid) {
        return api('/api/artifacts/' + artifactId + '/versions/' + vid + '/files');
      });
    },
    downloadFile: function (path, opts) {
      return versionFor(opts).then(function (vid) {
        return fetch(fileURL(path, vid));
      }).then(function (resp) {
        if (resp.status === 404) return null;
        if (!resp.ok) throw new Error('HTTP ' + resp.status);
        return resp.blob();
      });
    },
    uploadFile: function (path, data) {
      return pinVersion().then(function (vid) {
        return api(fileURL(path, vid), { method: 'PUT', body: data });
      });
    },
    removeFile: function (path) {
      return pinVersion().then(function (vid) {
        return api(fileURL(path, vid), { method: 'DELETE' });
      }).then(function () { return true; });
    },
  };

  // aiPost calls the server's Claude proxy. Unlike api(), a 401 is an error
  // (the caller needs to sign in), and every error carries the HTTP status.
  function aiPost(body) {
    if (!isRemote) {
      return Promise.reject(new Error('cairn.ai needs a Cairn server: it calls Claude ' +
        'with the server\'s API key, which debug mode does not have'));
    }
    return fetch('/api/artifacts/' + artifactId + '/ai', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    }).then(function (resp) {
      return resp.json().catch(function () { return {}; }).then(function (data) {
        if (resp.ok) return data;
        var err = new Error(data.error || ('HTTP ' + resp.status));
        err.status = resp.status;
        throw err;
      });
    });
  }

  // aiBody adds the camelCase options of ask/chat to a request body.
  function aiBody(body, opts) {
    opts = opts || {};
    if (opts.system) body.system = opts.system;
    if (opts.maxTokens) body.max_tokens = opts.maxTokens;
    if (opts.model) body.model = opts.model;
    return body;
  }

  // ------------------------------------------------------------------- debug
  var DEBUG_USER = { id: 0, name: 'Debug', email: 'debug@localhost', isAdmin: true };
  var SQLJS_CDN = 'https://cdnjs.cloudflare.com/ajax/libs/sql.js/1.13.0/';
  var dbKey = 'db:' + location.pathname;

  function idb() {
    return new Promise(function (resolve, reject) {
      var req = indexedDB.open('cairn-debug', 1);
      req.onupgradeneeded = function () { req.result.createObjectStore('kv'); };
      req.onsuccess = function () { resolve(req.result); };
      req.onerror = function () { reject(req.error); };
    });
  }
  function idbGet(key) {
    return idb().then(function (db) {
      return new Promise(function (resolve, reject) {
        var tx = db.transaction('kv').objectStore('kv').get(key);
        tx.onsuccess = function () { resolve(tx.result); };
        tx.onerror = function () { reject(tx.error); };
      });
    });
  }
  function idbSet(key, value) {
    return idb().then(function (db) {
      return new Promise(function (resolve, reject) {
        var tx = db.transaction('kv', 'readwrite').objectStore('kv').put(value, key);
        tx.onsuccess = function () { resolve(); };
        tx.onerror = function () { reject(tx.error); };
      });
    });
  }
  function idbDel(key) {
    return idb().then(function (db) {
      return new Promise(function (resolve, reject) {
        var tx = db.transaction('kv', 'readwrite').objectStore('kv').delete(key);
        tx.onsuccess = function () { resolve(); };
        tx.onerror = function () { reject(tx.error); };
      });
    });
  }
  // idbPrefix lists keys and values under a key prefix (both in key order).
  function idbPrefix(prefix) {
    return idb().then(function (db) {
      return new Promise(function (resolve, reject) {
        var store = db.transaction('kv').objectStore('kv');
        var range = IDBKeyRange.bound(prefix, prefix + '\uffff');
        var keysReq = store.getAllKeys(range);
        var valsReq = store.getAll(range);
        var done = 0;
        function step() { if (++done === 2) resolve({ keys: keysReq.result, values: valsReq.result }); }
        keysReq.onsuccess = valsReq.onsuccess = step;
        keysReq.onerror = valsReq.onerror = function (e) { reject(e.target.error); };
      });
    });
  }

  function loadScript(src) {
    return new Promise(function (resolve, reject) {
      var el = document.createElement('script');
      el.src = src;
      el.onload = resolve;
      el.onerror = function () { reject(new Error('failed to load ' + src)); };
      document.head.appendChild(el);
    });
  }

  // Locates sql.js: already present > next to cairn.js > IndexedDB cache >
  // CDN (cached for offline reuse afterwards).
  function loadSqlJs() {
    if (global.initSqlJs) return Promise.resolve(global.initSqlJs);
    var localJs = new URL('sql-wasm.js', location.href).href;
    var localWasm = new URL('sql-wasm.wasm', location.href).href;
    return loadScript(localJs)
      .then(function () {
        loadSqlJs.locate = function () { return localWasm; };
        return global.initSqlJs;
      })
      .catch(function () {
        return Promise.all([idbGet('asset:sql-wasm.js'), idbGet('asset:sql-wasm.wasm')])
          .then(function (cached) {
            if (cached[0] && cached[1]) {
              var jsURL = URL.createObjectURL(new Blob([cached[0]], { type: 'text/javascript' }));
              var wasmURL = URL.createObjectURL(new Blob([cached[1]], { type: 'application/wasm' }));
              loadSqlJs.locate = function () { return wasmURL; };
              return loadScript(jsURL).then(function () { return global.initSqlJs; });
            }
            // Fetch from CDN and cache both assets for offline use.
            return Promise.all([
              fetch(SQLJS_CDN + 'sql-wasm.js').then(function (r) { return r.text(); }),
              fetch(SQLJS_CDN + 'sql-wasm.wasm').then(function (r) { return r.arrayBuffer(); }),
            ]).then(function (assets) {
              idbSet('asset:sql-wasm.js', assets[0]);
              idbSet('asset:sql-wasm.wasm', assets[1]);
              var jsURL = URL.createObjectURL(new Blob([assets[0]], { type: 'text/javascript' }));
              var wasmURL = URL.createObjectURL(new Blob([assets[1]], { type: 'application/wasm' }));
              loadSqlJs.locate = function () { return wasmURL; };
              return loadScript(jsURL).then(function () { return global.initSqlJs; });
            });
          });
      });
  }

  var debugDb = null;
  var debugReady = null;
  var persistTimer = null;

  function debugInit() {
    if (debugReady) return debugReady;
    debugReady = loadSqlJs()
      .then(function (initSqlJs) {
        return initSqlJs({ locateFile: loadSqlJs.locate || function (f) { return SQLJS_CDN + f; } });
      })
      .then(function (SQL) {
        return idbGet(dbKey).then(function (saved) {
          debugDb = saved ? new SQL.Database(new Uint8Array(saved)) : new SQL.Database();
          console.info('[cairn] debug mode: local SQLite, user ' + JSON.stringify(DEBUG_USER.name));
        });
      })
      .catch(function (err) {
        throw new Error('[cairn] debug mode needs sql.js: serve sql-wasm.js/.wasm ' +
          'next to cairn.js, or be online once so it can be cached. (' + err.message + ')');
      });
    return debugReady;
  }

  function debugPersist() {
    clearTimeout(persistTimer);
    persistTimer = setTimeout(function () {
      try {
        var bytes = debugDb.export();
        idbSet(dbKey, bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength));
      } catch (e) { console.warn('[cairn] persist failed', e); }
    }, 200);
  }

  function debugRun(sql, params) {
    var stmt = debugDb.prepare(sql);
    try {
      stmt.bind(params || []);
      var rows = [];
      while (stmt.step()) rows.push(stmt.get());
      var columns = [];
      try { columns = stmt.getColumnNames(); } catch (e) { /* non-SELECT */ }
      var rowsAffected = debugDb.getRowsModified();
      var last = debugDb.exec('SELECT last_insert_rowid()');
      return {
        columns: columns,
        types: columns.map(function () { return ''; }),
        rows: rows,
        rowsAffected: rowsAffected,
        lastInsertId: last.length ? last[0].values[0][0] : 0,
      };
    } finally {
      stmt.free();
    }
  }

  var debug = {
    ready: debugInit,
    me: function () { return debugInit().then(function () { return DEBUG_USER; }); },
    users: function () { return debugInit().then(function () { return [DEBUG_USER]; }); },
    artifact: function () {
      return Promise.resolve({
        id: artifactId, name: document.title || 'debug artifact',
        description: 'local debug artifact', public: false, resources: [],
      });
    },
    versions: function () {
      return Promise.resolve([{ id: versionId, artifactId: artifactId, seq: 1, name: 'debug' }]);
    },
    query: function (sql, params, opts) {
      return debugInit().then(function () {
        // Cross-version reads have no meaning locally: same database.
        var res = debugRun(sql, params);
        debugPersist();
        return res;
      });
    },
    batch: function (statements) {
      return debugInit().then(function () {
        debugDb.exec('BEGIN');
        try {
          var results = statements.map(function (s) { return debugRun(s.sql, s.params); });
          debugDb.exec('COMMIT');
          debugPersist();
          return results;
        } catch (e) {
          try { debugDb.exec('ROLLBACK'); } catch (_) { }
          throw e;
        }
      });
    },
    listFiles: function () {
      return idbPrefix(fileKeyPrefix).then(function (r) {
        return r.keys.map(function (k, i) {
          var v = r.values[i] || {};
          return {
            path: String(k).slice(fileKeyPrefix.length),
            size: v.data ? v.data.byteLength : 0,
            modifiedAt: v.modifiedAt || '',
          };
        });
      });
    },
    downloadFile: function (path) {
      return idbGet(fileKeyPrefix + path).then(function (v) {
        return v ? new Blob([v.data], { type: v.type || '' }) : null;
      });
    },
    uploadFile: function (path, data) {
      if (!validFilePath(path)) return Promise.reject(new Error('invalid file path'));
      return fileBytes(data).then(function (b) {
        var entry = { data: b.buf, type: b.type, modifiedAt: new Date().toISOString() };
        return idbSet(fileKeyPrefix + path, entry).then(function () {
          return { path: path, size: b.buf.byteLength, modifiedAt: entry.modifiedAt };
        });
      });
    },
    removeFile: function (path) {
      return idbGet(fileKeyPrefix + path).then(function (v) {
        if (v === undefined) throw new Error('file not found');
        return idbDel(fileKeyPrefix + path).then(function () { return true; });
      });
    },
  };

  var fileKeyPrefix = 'file:' + location.pathname + ':';

  // validFilePath mirrors the server rule: clean, relative, slash-separated.
  function validFilePath(p) {
    if (typeof p !== 'string' || !p || p.indexOf('\\') !== -1) return false;
    var parts = p.split('/');
    for (var i = 0; i < parts.length; i++) {
      if (!parts[i] || parts[i] === '.' || parts[i] === '..') return false;
    }
    return true;
  }

  // fileBytes normalizes upload input (Blob/File/ArrayBuffer/string) to bytes.
  function fileBytes(data) {
    var blob = (data instanceof Blob) ? data : new Blob([data]);
    return new Promise(function (resolve, reject) {
      var fr = new FileReader();
      fr.onload = function () { resolve({ buf: fr.result, type: blob.type }); };
      fr.onerror = function () { reject(fr.error); };
      fr.readAsArrayBuffer(blob);
    });
  }

  // ------------------------------------------------------------------ facade
  var backend = isRemote ? remote : debug;

  function migrate(name, statements) {
    var claim = [{
      sql: 'INSERT INTO _migrations (name, applied_at) VALUES (?, ?)',
      params: [name, new Date().toISOString()],
    }].concat(statements);
    return backend.batch([{
      sql: 'CREATE TABLE IF NOT EXISTS _migrations (name TEXT PRIMARY KEY, applied_at TEXT NOT NULL)',
    }]).then(function () {
      // The claim insert and the migration run in ONE transaction: if another
      // client applied it first, the unique constraint rolls everything back.
      return backend.batch(claim).then(
        function () { return true; },
        function (err) {
          if (/UNIQUE|constraint/i.test(err.message)) return false;
          throw err;
        });
    });
  }

  global.cairn = {
    mode: isRemote ? 'remote' : 'debug',
    artifactId: artifactId,
    versionId: versionId,
    ready: function () { return backend.ready(); },
    me: function () { return backend.me(); },
    users: function () { return backend.users(); },
    artifact: function () { return backend.artifact(); },
    versions: function () { return backend.versions(); },
    login: function () {
      location.href = '/login?next=' + encodeURIComponent(location.pathname + location.search);
    },
    db: {
      query: function (sql, params, opts) { return backend.query(sql, params, opts); },
      batch: function (statements) { return backend.batch(statements); },
      migrate: migrate,
      downloadURL: isRemote ? dbDownloadURL() : null,
    },
    files: {
      list: function (opts) { return backend.listFiles(opts); },
      download: function (path, opts) { return backend.downloadFile(path, opts); },
      upload: function (path, data) { return backend.uploadFile(path, data); },
      remove: function (path) { return backend.removeFile(path); },
      url: function (path, opts) {
        return isRemote ? fileURL(path, opts && opts.version) : null;
      },
    },
    ai: {
      ask: function (prompt, opts) {
        if (prompt == null) return Promise.reject(new Error('cairn.ai.ask needs a prompt'));
        return aiPost(aiBody({ prompt: String(prompt) }, opts)).then(function (r) { return r.text; });
      },
      chat: function (messages, opts) {
        return aiPost(aiBody({ messages: messages }, opts)).then(function (r) { return r.text; });
      },
      complete: function (body) {
        // Accept the camelCase spelling ask/chat use; the server refuses
        // unknown fields.
        var b = Object.assign({}, body);
        if (b.maxTokens !== undefined) {
          if (b.max_tokens === undefined) b.max_tokens = b.maxTokens;
          delete b.maxTokens;
        }
        return aiPost(b);
      },
      status: function () {
        if (!isRemote) return Promise.resolve({ enabled: false });
        return api('/api/me/ai');
      },
    },
  };

  // Pin as early as possible, so the pinned version is the one this page was
  // actually loaded from.
  if (isRemote) pinVersion();
})(window);
