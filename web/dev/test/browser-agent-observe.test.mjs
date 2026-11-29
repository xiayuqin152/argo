// loom-observe.js (page world, document start) in real headless Chromium:
// console levels, uncaught errors, fetch/XHR records, credential redaction,
// no bodies, native-looking wrappers, stop/start. The native
// "loomObserve" message handler is a page-side stub that collects batches.
import test from 'node:test';
import assert from 'node:assert/strict';
import { openPage, serve, script } from '../browser-agent-page.mjs';

const stub = `window.__batches = []; window.webkit = { messageHandlers: { loomObserve: { postMessage(b) { window.__batches.push(JSON.parse(JSON.stringify(b))); } } } };`;
let page, server;
const settle = () => new Promise((r) => setTimeout(r, 120));
const take = async () => { await settle(); return page.evaluate('window.__batches.splice(0).flat()'); };

test.before(async () => {
  server = await serve({
    '/': '<!doctype html><meta charset="utf-8"><title>观察</title><p>页面</p>',
    '/api/list': { body: '{"items":[1,2,3]}', type: 'application/json; charset=utf-8', headers: { 'content-length': '17' } },
    '/api/missing': { status: 404, body: 'nope', type: 'text/plain' },
    '/api/broken': { destroy: true },
    '/api/slow': { body: 'ok', type: 'text/plain', delay: 80 },
    '/api/save': { status: 500, body: '{"error":"字段 name 不能为空","token":"t-1"}', type: 'application/json; charset=utf-8' },
    '/api/big': { status: 422, body: '错'.repeat(5000), type: 'text/plain; charset=utf-8' },
    '/api/image': { status: 500, body: 'PNGDATA', type: 'image/png' },
    '/api/ok': { body: '{"fine":true}', type: 'application/json' },
    '/api/stall': { status: 502, body: '{"error":"上游超时"', type: 'application/json', hold: true },
    '/api/cut': { status: 500, body: '{"error":"一半', type: 'application/json', cut: true },
    '/api/session': { status: 302, headers: { location: '/login?next=%2Fapi%2Fsession&token=abc123' }, body: '' },
    '/login': '<!doctype html><title>登录</title>',
  });
  page = await openPage({ pageScripts: [stub, script('netidle.js'), script('loom-observe.js')] });
  await page.goto(server.origin + '/');
  await take();
});
test.after(async () => { await page?.close(); await server?.close(); });

test('console levels, objects, errors; wrappers keep working and look native', async () => {
  await page.evaluate(`console.log('普通', 42, {a: 1}); console.warn('警告'); console.error(new TypeError('坏了')); console.info('信息'); console.debug('调试', [1, 2])`);
  const got = (await take()).filter((e) => e.kind === 'console');
  assert.deepEqual(got.map((e) => [e.level, e.text]), [
    ['log', '普通 42 {"a":1}'], ['warn', '警告'], ['error', 'TypeError: 坏了'], ['info', '信息'], ['debug', '调试 [1,2]'],
  ]);
  assert.ok(got.every((e) => typeof e.at === 'number'));
  assert.equal(await page.evaluate('String(console.error).includes("[native code]") && String(fetch).includes("[native code]") && String(XMLHttpRequest.prototype.open).includes("[native code]")'), true);
});

test('uncaught exceptions and unhandled rejections are errors', async () => {
  await page.evaluate(`setTimeout(() => { throw new Error('未捕获'); }); Promise.reject(new Error('没人处理')); 0`);
  const got = (await take()).filter((e) => e.kind === 'console');
  assert.ok(got.some((e) => e.level === 'error' && e.uncaught && /^Uncaught Error: 未捕获/.test(e.text)), JSON.stringify(got));
  assert.ok(got.some((e) => e.level === 'error' && e.uncaught && e.text === 'Unhandled rejection: Error: 没人处理'), JSON.stringify(got));
});

test('FT119-01: an error carries its stack (at most 20 lines), plain text does not', async () => {
  await page.evaluate(`function inner() { return new RangeError('深处'); } console.error('前缀', inner()); console.error('只有文字');
    setTimeout(function thrower() { throw new Error('未捕获栈'); }); Promise.reject(new SyntaxError('拒绝栈'));
    const deep = new Error('很深'); deep.stack = Array.from({ length: 30 }, (_, i) => 'at f' + i).join('\\n'); console.error(deep); 0`);
  const got = (await take()).filter((e) => e.kind === 'console');
  const by = (re) => got.find((e) => re.test(e.text));
  assert.match(by(/^前缀 RangeError: 深处/).stack, /inner/);
  assert.equal(by(/^只有文字$/).stack, undefined);
  assert.match(by(/未捕获栈/).stack, /thrower/);
  assert.match(by(/^Unhandled rejection: SyntaxError: 拒绝栈/).stack, /SyntaxError|拒绝栈|evaluate|eval/);
  assert.equal(by(/很深/).stack.split('\n').length, 20);
});

test('fetch: status, size, type, duration, failures; never bodies or request headers', async () => {
  await page.evaluate(`(async () => {
    await fetch('/api/list?page=2', { headers: { Authorization: 'Bearer secret-value' } }).then(r => r.json());
    await fetch('/api/missing', { method: 'post', body: 'password=hunter2' });
    await fetch('/api/broken').catch(() => 0);
    await fetch('/api/slow');
  })()`);
  const got = (await take()).filter((e) => e.kind === 'network');
  assert.equal(got.length, 4, JSON.stringify(got));
  // A failed response is recorded once its body head is read: find by URL.
  const at = (path) => got.find((e) => e.url.endsWith(path));
  const [list, missing, broken, slow] = [at('/api/list?page=2'), at('/api/missing'), at('/api/broken'), at('/api/slow')];
  assert.deepEqual([list.type, list.method, list.url, list.status, list.ok, list.size, list.contentType],
    ['fetch', 'GET', server.origin + '/api/list?page=2', 200, true, 17, 'application/json']);
  assert.deepEqual([missing.method, missing.status, missing.ok], ['POST', 404, false]);
  assert.deepEqual([broken.status, broken.ok, broken.error], [0, false, 'TypeError']);
  assert.ok(slow.duration >= 70, `duration ${slow.duration}`);
  const allowed = new Set(['kind', 'type', 'method', 'url', 'status', 'ok', 'duration', 'size', 'contentType', 'error', 'at', 'body']);
  assert.equal(missing.body, 'nope', 'a failed text response brings its head (FT119-02)');
  for (const e of got) for (const k of Object.keys(e)) assert.ok(allowed.has(k), `unexpected field ${k}`);
  assert.doesNotMatch(JSON.stringify(got), /secret-value|hunter2|items/);
});

// FT119-02: a failed (>=400) text response brings at most its first 4096
// characters; successes, binary types and network errors bring none. The
// Mac decides which hosts may keep it and redacts it.
test('FT119-02: failed text responses carry the head of their body', async () => {
  await page.evaluate(`(async () => {
    await fetch('/api/save', { method: 'POST' }).then((r) => r.status);
    await fetch('/api/big');
    await fetch('/api/image');
    await fetch('/api/ok').then((r) => r.json());
    await new Promise((resolve) => { const x = new XMLHttpRequest(); x.open('PUT', '/api/save'); x.onloadend = resolve; x.send(); });
    await new Promise((resolve) => { const x = new XMLHttpRequest(); x.responseType = 'json'; x.open('PUT', '/api/save'); x.onloadend = resolve; x.send(); });
  })()`);
  assert.equal(await page.evaluate(`fetch('/api/save').then((r) => r.json()).then((j) => j.error)`), '字段 name 不能为空', 'the page still reads its own body');
  await settle();
  const got = (await take()).filter((e) => e.kind === 'network');
  const by = (pathname, type = 'fetch') => got.filter((e) => e.url.endsWith(pathname) && e.type === type);
  assert.equal(by('/api/save')[0].body, '{"error":"字段 name 不能为空","token":"t-1"}');
  assert.equal(by('/api/big')[0].body, '错'.repeat(4096), 'the head only, whole characters');
  assert.equal(by('/api/image')[0].body, undefined, 'binary types bring nothing');
  assert.equal(by('/api/ok')[0].body, undefined, 'successes bring nothing');
  assert.deepEqual(by('/api/save', 'xhr').map((e) => e.body), ['{"error":"字段 name 不能为空","token":"t-1"}', '{"error":"字段 name 不能为空","token":"t-1"}']);
});

// BG240-01: a failed response whose body stalls or breaks is still recorded,
// in response order: the body head gets 500 ms, then the record goes as is.
test('BG240-01: a stalled or broken failed body never holds its record back', async () => {
  await page.evaluate(`(async () => {
    await fetch('/api/stall');
    await fetch('/api/cut');
    await fetch('/api/ok');
  })()`);
  await new Promise((r) => setTimeout(r, 900));
  const got = (await take()).filter((e) => e.kind === 'network');
  assert.deepEqual(got.map((e) => e.url.slice(server.origin.length)), ['/api/stall', '/api/cut', '/api/ok'], 'in response order');
  assert.equal(got[0].body, '{"error":"上游超时"', 'what came within the wait');
  assert.deepEqual([got[1].status, got[1].body], [500, undefined], 'a body that broke brings nothing');
});

test('XHR success and failure', async () => {
  await page.evaluate(`new Promise((resolve) => {
    const a = new XMLHttpRequest(); a.open('GET', '/api/list'); a.onloadend = () => {
      const b = new XMLHttpRequest(); b.open('DELETE', '/api/broken'); b.onloadend = resolve; b.send();
    }; a.send();
  })`);
  const got = (await take()).filter((e) => e.kind === 'network');
  assert.deepEqual(got.map((e) => [e.type, e.method, e.status, e.ok, e.error || '']), [
    ['xhr', 'GET', 200, true, ''], ['xhr', 'DELETE', 0, false, 'error'],
  ]);
  assert.equal(got[0].contentType, 'application/json');
});

test('a redirected request records where it ended (a sign-in page), others record nothing extra', async () => {
  await page.evaluate(`(async () => {
    await fetch('/api/session'); await fetch('/api/list');
    await new Promise((resolve) => { const x = new XMLHttpRequest(); x.open('GET', '/api/session#top'); x.onloadend = resolve; x.send(); });
    await new Promise((resolve) => { const x = new XMLHttpRequest(); x.open('GET', '/api/list'); x.onloadend = resolve; x.send(); });
  })()`);
  const got = (await take()).filter((e) => e.kind === 'network');
  assert.equal(got.length, 4, JSON.stringify(got));
  const [fetched, plain, xhr, xhrPlain] = got;
  assert.match(fetched.redirect, /\/login\?next=%2Fapi%2Fsession&token=\*\*\*$/, 'redirect URLs are redacted like request URLs');
  assert.equal(plain.redirect, undefined);
  assert.match(xhr.redirect, /\/login\?next=/);
  assert.equal(xhrPlain.redirect, undefined);
  assert.equal(fetched.status, 200);
});

test('credential-like URL parameters, fragments and userinfo are redacted', async () => {
  const jwt = 'eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2lnbmF0dXJl';
  await page.evaluate(`(async () => {
    await fetch('/api/list?access_token=abc123&page=2&q=' + encodeURIComponent('普通 查询') + '&Signature=zz&next=${jwt}').catch(() => 0);
    await fetch('/api/list?api_key=k&X-Amz-Credential=cred&id=7#id_token=tok&state=s').catch(() => 0);
    await fetch('/api/list?blob=AbCdEfGhIjKlMnOpQrStUvWxYz0123456789').catch(() => 0);
  })()`);
  const urls = (await take()).filter((e) => e.kind === 'network').map((e) => e.url.slice(server.origin.length));
  assert.deepEqual(urls, [
    '/api/list?access_token=***&page=2&q=%E6%99%AE%E9%80%9A%20%E6%9F%A5%E8%AF%A2&Signature=***&next=***',
    '/api/list?api_key=***&X-Amz-Credential=***&id=7#id_token=***&state=s',
    '/api/list?blob=***',
  ]);
  // userinfo is dropped (fetch refuses credentials in URLs, so XHR shows it).
  await page.evaluate(`new Promise((r) => { const x = new XMLHttpRequest(); x.open('GET', '${server.origin.replace('http://', 'http://user:pw@')}/api/list?code=c'); x.onloadend = r; x.send(); })`);
  const [userinfo] = (await take()).filter((e) => e.kind === 'network');
  assert.equal(userinfo.url, server.origin + '/api/list?code=***');
});

test('stop() discards and records nothing; start() resumes; a second install only resumes', async () => {
  await page.evaluate(`globalThis[Symbol.for('loom.observe')].stop(); console.error('停止后'); fetch('/api/list')`);
  assert.deepEqual(await take(), []);
  await page.evaluate(script('loom-observe.js'));
  await page.evaluate(`console.error('恢复后')`);
  const got = await take();
  assert.deepEqual(got.map((e) => e.text), ['恢复后'], 'one record: no double wrapping');
});

test('a burst is bounded and reports how much it dropped', async () => {
  await page.evaluate(`for (let i = 0; i < 500; i++) console.log('刷屏', i)`);
  const got = await take();
  const logs = got.filter((e) => e.kind === 'console');
  const dropped = got.find((e) => e.kind === 'dropped');
  assert.equal(logs.length, 200);
  assert.equal(dropped.count, 300);
});
