/*
 * The Postman-compatible script API. It runs inside the sandbox once per virtual machine and returns
 * a function that builds the arguments for one script. `native` holds the few functions the server offers.
 * Bytes cross the border as hex strings.
 */
(function (native) {
  'use strict';

  /* ------------------------------------------------------------ assertions */
  class AssertionError extends Error { constructor(m) { super(m); this.name = 'AssertionError'; } }

  const inspect = (v, depth) => {
    if (typeof v === 'string') return JSON.stringify(v);
    if (typeof v === 'function') return '[Function]';
    if (v instanceof Error) return `${v.name}: ${v.message}`;
    if (v instanceof RegExp || typeof v === 'symbol' || v === undefined) return String(v);
    if (v instanceof Date) return isNaN(v) ? 'Invalid Date' : v.toISOString();
    if (v === null || typeof v !== 'object') return Object.is(v, -0) ? '-0' : String(v);
    if (depth <= 0) return Array.isArray(v) ? '[Array]' : '[Object]';
    if (v instanceof Map) return `Map ${inspect([...v], depth)}`;
    if (v instanceof Set) return `Set ${inspect([...v], depth)}`;
    if (Array.isArray(v)) return v.length ? `[ ${v.slice(0, 100).map((x) => inspect(x, depth - 1)).join(', ')}${v.length > 100 ? `, … ${v.length - 100} more` : ''} ]` : '[]';
    const keys = Object.keys(v);
    return keys.length ? `{ ${keys.slice(0, 100).map((k) => `${/^[A-Za-z_$][\w$]*$/.test(k) ? k : JSON.stringify(k)}: ${inspect(v[k], depth - 1)}`).join(', ')} }` : '{}';
  };
  const show = (v) => { const s = inspect(typeof v === 'string' && v.length > 80 ? v.slice(0, 80) + '…' : v, 3); return s.length > 120 ? s.slice(0, 120) + '…' : s; };
  const typeOf = (v) => (v === null ? 'null' : Array.isArray(v) ? 'array' : v instanceof RegExp ? 'regexp' : v instanceof Date ? 'date' : typeof v);

  const deepEqual = (a, b) => {
    if (Object.is(a, b)) return true;
    if (typeof a !== 'object' || typeof b !== 'object' || !a || !b) return false;
    if (Array.isArray(a) !== Array.isArray(b)) return false;
    if (a instanceof Date && b instanceof Date) return a.getTime() === b.getTime();
    const ka = Object.keys(a);
    return ka.length === Object.keys(b).length && ka.every((k) => Object.prototype.hasOwnProperty.call(b, k) && deepEqual(a[k], b[k]));
  };

  const getPath = (obj, path) => {
    if (path == null || path === '' || path === '$') return obj;
    let cur = obj;
    const re = /\[(?:'([^']*)'|"([^"]*)"|(-?\d+))\]|([^.[\]]+)/g;
    let m;
    const p = String(path).replace(/^\$\.?/, '');
    while ((m = re.exec(p))) {
      if (cur == null) return undefined;
      const k = m[1] ?? m[2] ?? (m[3] !== undefined ? Number(m[3]) : m[4]);
      cur = typeof k === 'number' && k < 0 && Array.isArray(cur) ? cur[cur.length + k] : cur[k];
    }
    return cur;
  };

  class Assertion {
    constructor(obj, msg) { this._obj = obj; this._msg = msg; this._not = false; this._deep = false; this._nested = false; this._any = false; }
    _assert(cond, msg, negMsg) {
      if (this._not ? !cond : cond) return this;
      throw new AssertionError(`${this._msg ? this._msg + ': ' : ''}${this._not ? negMsg : msg}`);
    }
    _cmp(ok, text, negText) { const o = show(this._obj); return this._assert(ok, `expected ${o} to ${text}`, `expected ${o} to ${negText || 'not ' + text}`); }
    _len() { return this._lengthMode ? this._obj?.length : this._obj; }
    equal(v) { return this._deep ? this.eql(v) : this._cmp(this._obj === v, `equal ${show(v)}`); }
    eql(v) { return this._cmp(deepEqual(this._obj, v), `deeply equal ${show(v)}`); }
    above(n) { return this._cmp(this._len() > n, `be above ${n}`, `be at most ${n}`); }
    below(n) { return this._cmp(this._len() < n, `be below ${n}`, `be at least ${n}`); }
    least(n) { return this._cmp(this._len() >= n, `be at least ${n}`, `be below ${n}`); }
    most(n) { return this._cmp(this._len() <= n, `be at most ${n}`, `be above ${n}`); }
    within(a, b) { const v = this._len(); return this._cmp(v >= a && v <= b, `be within ${a}..${b}`); }
    closeTo(n, d) { return this._cmp(Math.abs(this._obj - n) <= d, `be close to ${n} +/- ${d}`); }
    include(v) {
      const o = this._obj;
      let ok = false;
      if (typeof o === 'string') ok = o.includes(v);
      else if (Array.isArray(o)) ok = o.some((x) => (this._deep || typeof v === 'object' ? deepEqual(x, v) : x === v));
      else if (o && typeof o === 'object' && v && typeof v === 'object') ok = Object.entries(v).every(([k, x]) => deepEqual(o[k], x));
      return this._cmp(ok, `include ${show(v)}`);
    }
    property(name, ...val) {
      const actual = this._nested ? getPath(this._obj, name) : this._obj?.[name];
      const has = this._nested ? actual !== undefined : this._obj != null && name in Object(this._obj);
      if (!val.length) this._cmp(has, `have property ${show(name)}`);
      else this._assert(has && (this._deep ? deepEqual(actual, val[0]) : actual === val[0]), `expected property ${show(name)} to be ${show(val[0])}, got ${show(actual)}`, `expected property ${show(name)} to not be ${show(val[0])}`);
      return this._not ? this : new Assertion(actual, this._msg);
    }
    lengthOf(n) { const l = this._obj?.length ?? this._obj?.size; return this._assert(l === n, `expected ${show(this._obj)} to have length ${n} but got ${l}`, `expected ${show(this._obj)} to not have length ${n}`); }
    match(re) { return this._cmp(new RegExp(re).test(String(this._obj)), `match ${re}`); }
    a(type) { return this._cmp(typeOf(this._obj) === String(type).toLowerCase(), `be a ${type}`); }
    instanceof(c) { return this._cmp(this._obj instanceof c, `be an instance of ${c.name}`); }
    oneOf(list) { return this._cmp(list.some((x) => (this._deep ? deepEqual(x, this._obj) : x === this._obj)), `be one of ${show(list)}`); }
    keys(...ks) {
      ks = ks.flat();
      const own = Object.keys(this._obj || {});
      return this._cmp(this._any ? ks.some((k) => own.includes(k)) : ks.every((k) => own.includes(k)) && own.length === ks.length, `have keys ${show(ks)}`);
    }
    members(list) { const o = this._obj || []; return this._cmp(o.length === list.length && list.every((x) => o.some((y) => deepEqual(x, y))), `have the same members as ${show(list)}`); }
    satisfy(fn) { return this._cmp(!!fn(this._obj), 'satisfy the function'); }
    throw() { let threw = false; try { this._obj(); } catch (e) { threw = true; } return this._cmp(threw, 'throw'); }
    string(s) { return this.include(s); }
  }
  const alias = { equals: 'equal', eq: 'equal', eqls: 'eql', gt: 'above', greaterThan: 'above', lt: 'below', lessThan: 'below', gte: 'least', lte: 'most', includes: 'include', contain: 'include', contains: 'include', matches: 'match', an: 'a', key: 'keys', haveOwnProperty: 'property', ownProperty: 'property', approximately: 'closeTo', throws: 'throw' };
  for (const [a, b] of Object.entries(alias)) Assertion.prototype[a] = Assertion.prototype[b];
  for (const w of ['to', 'be', 'been', 'is', 'that', 'which', 'and', 'has', 'have', 'with', 'at', 'of', 'same', 'but', 'does', 'still', 'also']) Object.defineProperty(Assertion.prototype, w, { get() { return this; } });
  for (const [name, key] of [['not', '_not'], ['deep', '_deep'], ['nested', '_nested'], ['any', '_any'], ['all', '_all'], ['own', '_own']]) Object.defineProperty(Assertion.prototype, name, { get() { this[key] = name === 'not' ? !this[key] : true; return this; } });
  // `a` and `include` work as words and as calls: to.be.an('array').that.includes(1)
  // `length` works as a call (have.length(3)) and in a chain (have.length.above(2))
  Object.defineProperty(Assertion.prototype, 'length', {
    get() {
      const fn = (n) => this.lengthOf(n);
      for (const m of ['above', 'below', 'least', 'most', 'within', 'gt', 'lt', 'gte', 'lte']) fn[m] = (...a) => { this._lengthMode = true; return this[m](...a); };
      fn.of = fn; fn.at = fn;
      return fn;
    },
  });
  const states = {
    ok: [(o) => !!o, 'be truthy'], true: [(o) => o === true, 'be true'], false: [(o) => o === false, 'be false'], null: [(o) => o === null, 'be null'],
    undefined: [(o) => o === undefined, 'be undefined'], exist: [(o) => o != null, 'exist'], NaN: [(o) => Number.isNaN(o), 'be NaN'],
    empty: [(o) => o == null || (typeof o === 'object' && !Array.isArray(o) ? Object.keys(o).length === 0 : o.length === 0), 'be empty'],
  };
  for (const [name, [fn, text]] of Object.entries(states)) Object.defineProperty(Assertion.prototype, name, { get() { return this._cmp(fn(this._obj), text); } });
  const expect = (v, msg) => new Assertion(v, msg);
  expect.fail = (m) => { throw new AssertionError(m || 'assertion failed'); };

  /* ---------------------------------------------------------------- crypto */
  class WordArray {
    constructor(hex) { this.hex = hex; this.sigBytes = hex.length / 2; }
    toString(enc) { return (enc || CryptoJS.enc.Hex).stringify(this); }
    concat(w) { this.hex += toHex(w); this.sigBytes = this.hex.length / 2; return this; }
    clone() { return new WordArray(this.hex); }
  }
  const toHex = (v) => (v instanceof WordArray ? v.hex : native.decode(String(v ?? ''), 'utf8'));
  const enc = (name) => ({ stringify: (w) => native.encode(toHex(w), name), parse: (s) => new WordArray(native.decode(String(s), name)) });
  const hash = (alg) => (m) => new WordArray(native.hash(alg, toHex(m)));
  const hmac = (alg) => (m, k) => new WordArray(native.hmac(alg, toHex(k), toHex(m)));
  const CryptoJS = {
    enc: { Hex: enc('hex'), Base64: enc('base64'), Base64url: enc('base64url'), Utf8: enc('utf8'), Latin1: enc('latin1') },
    lib: { WordArray: { create: (b) => new WordArray(b ? toHex(b) : ''), random: (n) => new WordArray(native.random(n)) } },
    MD5: hash('md5'), SHA1: hash('sha1'), SHA256: hash('sha256'), SHA384: hash('sha384'), SHA512: hash('sha512'),
    HmacMD5: hmac('md5'), HmacSHA1: hmac('sha1'), HmacSHA256: hmac('sha256'), HmacSHA384: hmac('sha384'), HmacSHA512: hmac('sha512'),
  };
  const utils = {
    uuid: () => native.uuid(),
    hmac: (alg, key, data, e = 'hex') => native.encode(native.hmac(alg, toHex(key), toHex(data)), e),
    hash: (alg, data, e = 'hex') => native.encode(native.hash(alg, toHex(data)), e),
    base64: (s) => native.encode(toHex(s), 'base64'),
    unbase64: (s) => native.encode(native.decode(String(s), 'base64'), 'utf8'),
    base64url: (s) => native.encode(toHex(s), 'base64url'),
    randomHex: (n = 16) => native.random(Math.ceil(n / 2)).slice(0, n),
    timestamp: () => Math.floor(Date.now() / 1000),
  };
  // the parts of node:crypto that signing scripts use
  const digester = (run) => { let data = ''; const d = { update(x, e) { data += typeof x === 'string' && e ? native.decode(x, e) : toHex(x); return d; }, digest: (e) => (e ? native.encode(run(data), e) : new WordArray(run(data))) }; return d; };
  const nodeCrypto = {
    createHash: (alg) => digester((d) => native.hash(alg, d)),
    createHmac: (alg, key) => digester((d) => native.hmac(alg, toHex(key), d)),
    randomUUID: () => native.uuid(), randomBytes: (n) => new WordArray(native.random(n)),
    randomInt: (a, b) => { if (b === undefined) { b = a; a = 0; } return a + Math.floor(Math.random() * (b - a)); },
  };
  const modules = { 'crypto-js': CryptoJS, crypto: nodeCrypto, uuid: { v4: () => native.uuid() }, chai: { expect } };
  const requireFn = (name) => {
    const m = modules[String(name).replace(/^node:/, '')];
    if (!m) throw new Error(`Module "${name}" is not available in ApiStorm scripts (available: ${Object.keys(modules).join(', ')})`);
    return m;
  };

  /* ---------------------------------------------------------------- timers */
  let timers = [];
  let nextTimer = 1;
  const setTimeoutFn = (fn, ms, ...args) => { timers.push({ id: nextTimer, at: Date.now() + Math.min(Math.max(Number(ms) || 0, 0), 30000), fn: () => fn(...args) }); return nextTimer++; };
  const clearTimeoutFn = (id) => { timers = timers.filter((t) => t.id !== id); };

  /* ------------------------------------------------------------- pm object */
  const str = (v) => (v == null ? '' : typeof v === 'object' ? JSON.stringify(v) : String(v));

  const scope = (name) => ({
    name,
    get: (k) => native.get(name, String(k)), has: (k) => native.get(name, String(k)) !== undefined,
    set: (k, v) => native.set(name, String(k), str(v)), unset: (k) => native.unset(name, String(k)),
    clear: () => { for (const k of Object.keys(native.all(name))) native.unset(name, k); },
    toObject: () => native.all(name), replaceIn: (s) => native.expand(String(s)),
  });

  const headerList = (list, editable) => {
    const live = () => list.filter((x) => x.enabled !== false && x.key);
    const find = (k) => list.findIndex((x) => x.key?.toLowerCase() === String(k).toLowerCase() && x.enabled !== false);
    const fromArg = (x) => (typeof x === 'string' ? { key: x.slice(0, x.indexOf(':')).trim(), value: x.slice(x.indexOf(':') + 1).trim() } : x);
    const add = (x) => { if (!editable) return; x = fromArg(x); list.push({ key: String(x.key), value: str(x.value), enabled: true }); };
    return {
      get: (k) => list[find(k)]?.value, has: (k, v) => { const i = find(k); return i >= 0 && (v === undefined || list[i].value === v); }, add, append: add,
      upsert: (x) => { if (!editable) return; x = fromArg(x); const i = find(x.key); if (i >= 0) list[i].value = str(x.value); else add(x); },
      remove: (k) => { if (!editable) return; let i; while ((i = find(k)) >= 0) list.splice(i, 1); },
      toObject: () => Object.fromEntries(live().map((x) => [x.key, x.value])), all: () => live().map((x) => ({ key: x.key, value: x.value })),
      each: (fn) => live().forEach((x) => fn({ key: x.key, value: x.value })), map: (fn) => live().map((x) => fn({ key: x.key, value: x.value })), count: () => live().length,
      one: (k) => { const i = find(k); return i < 0 ? undefined : { key: list[i].key, value: list[i].value }; },
    };
  };

  const splitQuery = (s) => s.split('&').filter(Boolean).map((p) => { const e = p.indexOf('='); return { key: e < 0 ? p : p.slice(0, e), value: e < 0 ? '' : p.slice(e + 1), enabled: true }; });

  const requestApi = (req, editable) => {
    const live = () => req.params.filter((q) => q.enabled !== false && q.key);
    const query = {
      add: (p) => { if (editable) req.params.push({ key: String(p.key), value: str(p.value), enabled: true }); },
      upsert: (p) => { if (!editable) return; const x = req.params.find((q) => q.key === p.key); if (x) x.value = str(p.value); else query.add(p); },
      remove: (k) => { if (editable) req.params = req.params.filter((q) => q.key !== k); },
      get: (k) => live().find((q) => q.key === k)?.value, has: (k) => live().some((q) => q.key === k), all: () => live().map(({ key, value }) => ({ key, value })),
      toObject: () => Object.fromEntries(live().map((q) => [q.key, q.value])), toString: () => live().map((q) => `${q.key}=${q.value ?? ''}`).join('&'),
    };
    const parts = () => /^(?:[a-z][a-z0-9+.-]*:\/\/)?([^/?#]*)([^?#]*)/i.exec(req.url) || ['', '', ''];
    const url = {
      toString: () => { const q = query.toString(); return req.url + (q ? (req.url.includes('?') ? '&' : '?') + q : ''); },
      query, getHost: () => parts()[1].replace(/:\d+$/, ''), getPath: () => parts()[2] || '/', getQueryString: () => query.toString(), getRaw: () => url.toString(),
      addQueryParams: (ps) => (typeof ps === 'string' ? splitQuery(ps) : Array.isArray(ps) ? ps : [ps]).forEach((p) => (typeof p === 'string' ? splitQuery(p).forEach(query.add) : query.add(p))),
      removeQueryParams: (ks) => [].concat(ks).forEach((k) => query.remove(k?.key ?? k)),
      update: (v) => { api.url = v; }, get raw() { return url.toString(); }, get path() { return parts()[2].split('/').filter(Boolean); }, get host() { return parts()[1].split('.'); },
    };
    const body = {
      get mode() { return req.body.mode; }, set mode(m) { if (editable) req.body.mode = m; },
      get raw() { return req.body.raw; }, set raw(v) { if (editable) req.body.raw = str(v); },
      update: (v) => { if (!editable) return; if (typeof v === 'string') req.body.raw = v; else if (v?.mode === 'raw') req.body.raw = str(v.raw); else if (v?.mode) { req.body.mode = v.mode; if (v[v.mode]) req.body.form = v[v.mode].map((x) => ({ key: x.key, value: str(x.value), enabled: !x.disabled })); } },
      get urlencoded() { return headerList(req.body.form, editable); }, get formdata() { return headerList(req.body.form, editable); },
      isEmpty: () => req.body.mode === 'none', toString: () => req.body.raw || '',
    };
    const headers = headerList(req.headers, editable);
    const api = {
      get url() { return url; },
      set url(v) { if (!editable) return; const s = String(v); const i = s.indexOf('?'); req.url = i < 0 ? s : s.slice(0, i); if (i >= 0) req.params = splitQuery(s.slice(i + 1)); },
      get method() { return req.method; }, set method(m) { if (editable) req.method = String(m).toUpperCase(); },
      get name() { return req.name; }, get id() { return req.id; }, get auth() { return req.auth; },
      headers, body, addHeader: headers.add, removeHeader: headers.remove, upsertHeader: headers.upsert,
    };
    return api;
  };

  /** Defines properties that are built at the first use: most scripts need only a few of them. */
  const lazy = (o, parts) => {
    for (const k of Object.keys(parts)) Object.defineProperty(o, k, { configurable: true, enumerable: true, get() { const v = parts[k](); Object.defineProperty(o, k, { value: v, writable: true, configurable: true, enumerable: true }); return v; }, set(v) { Object.defineProperty(o, k, { value: v, writable: true, configurable: true, enumerable: true }); } });
    return o;
  };

  const responseApi = (res) => {
    let json;
    const r = {
      code: res.code, status: res.status, responseTime: res.time, responseSize: res.size,
      text: () => res.body, reason: () => res.status,
      json: () => { if (json === undefined) { try { json = JSON.parse(res.body); } catch (e) { throw new AssertionError(`Response body is not valid JSON: ${e.message}`); } } return json; },
      cookies: { get: (n) => { for (const c of r.headers.all().filter((x) => /^set-cookie$/i.test(x.key))) { const m = /^([^=]+)=([^;]*)/.exec(c.value); if (m && m[1] === n) return m[2]; } return undefined; } },
    };
    lazy(r, { headers: () => headerList((typeof res.headers === 'string' ? JSON.parse(res.headers) : res.headers).map(([key, value]) => ({ key, value })), false) });
    const build = (not) => {
      const headers = { has: (k) => r.headers.has(k), get: (k) => r.headers.get(k) };
      const ex = (v, m) => (not ? expect(v, m).to.not : expect(v, m).to);
      const status = (test, text) => ({ enumerable: true, get: () => ex(test(r.code), `status ${r.code} to be ${text}`).be.true });
      const time = { below: (n) => ex(r.responseTime, 'response time').be.below(n), above: (n) => ex(r.responseTime, 'response time').be.above(n) };
      return lazy({}, {
        have: () => ({
          status: (s) => (typeof s === 'number' ? ex(r.code, 'status code').equal(s) : ex(r.status, 'status text').equal(s)),
          header: (k, v) => (v === undefined ? ex(headers.has(k), `header ${k} present`).be.true : ex(headers.get(k), `header ${k}`).equal(v)),
          body: (s) => (s === undefined ? ex(res.body.length > 0, 'body present').be.true : typeof s === 'string' ? ex(res.body).equal(s) : ex(res.body).match(s)),
          jsonBody: (p, v) => { const j = r.json(); if (p === undefined) return; if (typeof p === 'object') return ex(j).eql(p); if (v === undefined) return ex(getPath(j, p), p).exist; return ex(getPath(j, p), p).eql(v); },
          responseTime: time,
        }),
        be: () => Object.defineProperties({}, {
          ok: status((c) => c >= 200 && c < 300, '2xx'), success: status((c) => c >= 200 && c < 300, '2xx'), info: status((c) => c < 200, '1xx'), redirection: status((c) => c >= 300 && c < 400, '3xx'),
          error: status((c) => c >= 400, 'an error'), clientError: status((c) => c >= 400 && c < 500, '4xx'), serverError: status((c) => c >= 500, '5xx'),
          accepted: status((c) => c === 202, '202'), badRequest: status((c) => c === 400, '400'), unauthorized: status((c) => c === 401, '401'), forbidden: status((c) => c === 403, '403'),
          notFound: status((c) => c === 404, '404'), rateLimited: status((c) => c === 429, '429'),
          json: { get: () => ex(String(headers.get('content-type')), 'content-type').include('json') },
        }),
      });
    };
    return lazy(r, { to: () => lazy(build(false), { not: () => build(true) }) });
  };

  /* ---------------------------------------------------------- one script run */
  const MAX_LOGS = 200;
  let out;
  let pending;
  // these only talk to `native`, so all runs can use the same ones
  const env = Object.freeze(scope('env')), globals = Object.freeze(scope('globals')), collection = Object.freeze(scope('collection'));
  const variables = Object.freeze({ ...scope('local'), get: (k) => native.lookup(String(k)), has: (k) => native.lookup(String(k)) !== undefined, toObject: () => native.all('') });

  const start = (input, text) => {
    let request;
    const req = () => (request ??= JSON.parse(text));
    out = { tests: [], logs: [], skipRequest: false };
    pending = [];
    timers = [];
    const mine = out;
    const log = (level) => (...args) => { if (mine.logs.length < MAX_LOGS) mine.logs.push({ level, text: args.map((a) => (typeof a === 'string' ? a : inspect(a, 5))).join(' ').slice(0, 4000), at: Date.now() }); };
    const consoleApi = () => ({ log: log('log'), info: log('info'), warn: log('warn'), error: log('error'), debug: log('debug'), table: log('log'), dir: log('log'), clear() {} });
    const record = (name, pass, err) => mine.tests.push({ name: String(name), pass, error: err ? String(err.message || err) : '', source: 'script' });
    const test = (name, fn) => {
      try {
        const r = typeof fn === 'function' ? (fn.length ? new Promise((res, rej) => fn((e) => (e ? rej(e) : res()))) : fn()) : undefined;
        if (r && typeof r.then === 'function') pending.push(r.then(() => record(name, true), (e) => record(name, false, e)));
        else record(name, true);
      } catch (e) { record(name, false, e); }
      return pm;
    };
    test.skip = (name) => { mine.tests.push({ name: String(name), pass: true, skipped: true, source: 'script' }); };
    const setNext = (n) => { mine.nextRequest = n === null ? '' : String(n); mine.hasNext = true; };
    const sendRequest = (req, cb) => {
      const call = () => { const r = native.send(typeof req === 'string' ? { url: req } : { ...req, url: typeof req.url === 'string' ? req.url : req.url?.raw || String(req.url || '') }); if (r.error) throw new Error(r.error); return responseApi(r); };
      if (typeof cb !== 'function') return new Promise((res) => res(call()));
      let r = null, err = null;
      try { r = call(); } catch (e) { err = e; }
      cb(err, r);
      return undefined;
    };
    const data = input.data || {};
    const response = input.response ? responseApi(input.response) : undefined;
    const pm = {
      info: { requestName: input.name, requestId: input.id, iteration: input.iteration, iterationCount: input.iterationCount, eventName: input.phase === 'pre' ? 'prerequest' : 'test' },
      environment: env, collectionVariables: collection, globals, variables,
      iterationData: { get: (k) => data[k], has: (k) => data[k] !== undefined, toObject: () => ({ ...data }) },
      response, cookies: response ? response.cookies : { get: () => undefined }, test, expect, sendRequest,
      execution: { skipRequest: () => { mine.skipRequest = true; }, setNextRequest: setNext }, setNextRequest: setNext,
    };
    lazy(pm, { request: () => requestApi(req(), input.phase === 'pre') });
    const tests = {};
    mine.legacy = tests;
    mine.request = () => (request ? JSON.stringify(request) : '');
    const postman = () => ({
      setEnvironmentVariable: env.set, getEnvironmentVariable: env.get, clearEnvironmentVariable: env.unset,
      setGlobalVariable: globals.set, getGlobalVariable: globals.get, clearGlobalVariable: globals.unset, setNextRequest: setNext,
      getResponseHeader: (k) => response?.headers.get(k),
    });
    const legacyRequest = () => { const request = req(); return { url: request.url, method: request.method, headers: headerList(request.headers, false).toObject(), data: request.body?.raw }; };
    return lazy({
      pm, require: requireFn, CryptoJS, tests, responseBody: input.response ? input.response.body : '',
      responseCode: response && { code: response.code, name: response.status, detail: response.status }, responseTime: response?.responseTime, data, iteration: input.iteration,
      btoa: (s) => native.encode(native.decode(String(s), 'latin1'), 'base64'), atob: (s) => native.encode(native.decode(String(s), 'base64'), 'latin1'),
      setTimeout: setTimeoutFn, clearTimeout: clearTimeoutFn, sleep: (ms) => new Promise((r) => setTimeoutFn(r, ms)), utils,
    }, { postman, console: consoleApi, request: legacyRequest, responseHeaders: () => response?.headers.toObject(), environment: () => env.toObject(), globals: () => globals.toObject() });
  };

  return {
    start,
    /** Follow the script's promise and everything it left pending. */
    watch(promise) {
      const mine = out;
      mine.state = 'running';
      const settle = (left) => Promise.allSettled(left).then(() => (pending.length > left.length && out === mine ? settle(pending.slice()) : undefined));
      promise.then(() => settle(pending.slice())).then(() => { mine.state = 'done'; }, (e) => { mine.state = 'done'; mine.error = e && e.message !== undefined ? `${e.name && e.name !== 'Error' ? e.name + ': ' : ''}${e.message}` : String(e); });
    },
    /** Milliseconds until the next timer, or -1. */
    wait() { return timers.length ? Math.max(0, Math.min(...timers.map((t) => t.at)) - Date.now()) : -1; },
    fire() { const now = Date.now(); const due = timers.filter((t) => t.at <= now).sort((a, b) => a.at - b.at); timers = timers.filter((t) => t.at > now); for (const t of due) t.fn(); },
    state: () => out.state,
    /** The request as JSON when the script looked at it, else an empty text. */
    request: () => out.request(),
    result() {
      for (const [name, v] of Object.entries(out.legacy)) out.tests.push({ name, pass: !!v, error: v ? '' : 'tests[] value was falsy', source: 'script' });
      delete out.legacy;
      return JSON.stringify(out);
    },
  };
});
