// The mock enforces the same auth and path rules as the contract, so the UI
// is developed against the real boundaries. node --test web/dev/test/*.test.mjs
import test, { after, before } from 'node:test';
import assert from 'node:assert/strict';
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import http from 'node:http';
import { fileURLToPath } from 'node:url';
import { seed } from '../seed.mjs';
import { createProjectFixture } from '../project-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
let home, roots, mock, info, base, wsId, host;
const H = () => ({ Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' });
const get = (p) => fetch(base + p, { headers: H() });
const post = (p, body, method = 'POST') => fetch(base + p, { method, headers: H(), body: JSON.stringify(body) });

// raw request so Host/Origin can be forged (fetch forbids setting Host)
function raw(method, p, headers = {}, body) {
  return new Promise((resolve, reject) => {
    const r = http.request({ host: '127.0.0.1', port: info.port, method, path: p, headers }, (res) => {
      let d = ''; res.on('data', (c) => { d += c; }); res.on('end', () => resolve({ status: res.statusCode, headers: res.headers, body: d }));
    });
    r.on('upgrade', (res, socket) => { socket.destroy(); resolve({ status: res.statusCode, headers: res.headers, body: '' }); });
    r.on('error', reject);
    if (body) r.end(body); else r.end();
  });
}
const upgrade = (p, extra = {}) => raw('GET', p, { Host: host, Connection: 'Upgrade', Upgrade: 'websocket', 'Sec-WebSocket-Key': 'dGhlIHNhbXBsZSBub25jZQ==', 'Sec-WebSocket-Version': '13', ...extra });
function subscribeOnce(frame, ms = 300) {
  return new Promise((resolve, reject) => {
    const ws = new WebSocket(`ws://${host}/api/events`, { headers: { Authorization: 'Bearer ' + info.token, Origin: 'http://' + host } });
    const got = [];
    ws.onmessage = (e) => got.push(JSON.parse(e.data));
    ws.onopen = () => { ws.send(JSON.stringify(frame)); setTimeout(() => { ws.close(); resolve(got); }, ms); };
    ws.onerror = reject;
  });
}

before(async () => {
  home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-sec-home-'));
  roots = seed(home);
  mock = spawn(process.execPath, [path.join(DIR, '..', 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
  info = await new Promise((r) => mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) r(JSON.parse(m[1])); }));
  base = `http://127.0.0.1:${info.port}`;
  host = '127.0.0.1:' + info.port;
  const w = await createProjectFixture((p,b,m)=>post(p,b,m).then(r=>r.json()), 't', [roots.container, roots.api, roots.apiWt, roots.web, roots.webWt, roots.tools]);
  wsId = w.id;
});
after(() => { mock.kill(); fs.rmSync(home, { recursive: true, force: true }); });

test('no token / wrong token → 401', async () => {
  assert.equal((await fetch(base + '/api/health')).status, 401);
  assert.equal((await fetch(base + '/api/health', { headers: { Authorization: 'Bearer ' + 'f'.repeat(64) } })).status, 401);
  assert.equal((await fetch(base + '/')).status, 401);
  assert.equal((await get('/api/health')).status, 200);
});
test('?t= sets an HttpOnly SameSite=Strict cookie named loom_<port>; other port names are not accepted', async () => {
  const r = await raw('GET', '/?t=' + info.token, { Host: host });
  assert.equal(r.status, 303);
  assert.match(r.headers.location, /^\/#loom-key=[0-9a-f]{64}$/, 'the page key travels only in the fragment');
  assert.match(r.headers['set-cookie'][0], new RegExp(`^loom_${info.port}=[0-9a-f]{64}; HttpOnly; SameSite=Strict; Path=/`));
  const sid = r.headers['set-cookie'][0].match(/=([0-9a-f]{64});/)[1];
  const key = r.headers.location.split('=')[1];
  assert.notEqual(sid, info.token, 'the cookie is a session id, not the token (audit M2)');
  assert.equal((await raw('GET', '/?t=' + 'a'.repeat(64), { Host: host })).status, 401);
  const page = { 'Sec-Fetch-Site': 'same-origin' };
  assert.equal((await raw('GET', '/', { Host: host, ...page, Cookie: `loom_${info.port}=${sid}` })).status, 200, 'HTML page loads with cookie so it can recover pageKey');
  assert.equal((await raw('GET', '/api/health', { Host: host, ...page, Cookie: `loom_${info.port}=${sid}` })).status, 401, 'Bug #09: cookie-only GET /api/* requires X-Loom-Session');
  assert.equal((await raw('GET', '/api/health', { Host: host, ...page, Cookie: `loom_${info.port}=${sid}`, 'X-Loom-Session': key })).status, 200, 'cookie + X-Loom-Session authorizes GET /api/*');
  assert.equal((await raw('GET', '/api/health', { Host: host, Cookie: `loom_${info.port}=${sid}`, 'X-Loom-Session': key })).status, 401, 'no fetch metadata: not a browser (BG10-01)');
  assert.equal((await raw('GET', '/api/health', { Host: host, ...page, Cookie: `loom_${info.port}=${info.token}`, 'X-Loom-Session': key })).status, 401, 'an old token cookie');
  assert.equal((await raw('GET', '/api/health', { Host: host, Cookie: `loom_${info.port}=${sid}`, 'Sec-Fetch-Site': 'same-site', 'X-Loom-Session': key })).status, 401, 'another 127.0.0.1 port');
  assert.equal((await raw('GET', '/api/health', { Host: host, Cookie: `loom=${sid}`, 'X-Loom-Session': key })).status, 401);
  assert.equal((await raw('GET', '/api/health', { Host: host, Cookie: `loom_1=${sid}`, 'X-Loom-Session': key })).status, 401);
});
test('non-loopback Host → 403', async () => {
  assert.equal((await raw('GET', '/api/health', { Host: 'evil.example:80', Authorization: 'Bearer ' + info.token })).status, 403);
});
test('state change with ?t= only → 401; forged Origin → 403', async () => {
  const body = JSON.stringify({ ws: wsId, cwd: roots.api, context: 'root:' + roots.api });
  assert.equal((await raw('POST', '/api/terminals?t=' + info.token, { Host: host, 'Content-Type': 'application/json' }, body)).status, 401);
  assert.equal((await raw('POST', '/api/terminals', { Host: host, Authorization: 'Bearer ' + info.token, Origin: 'http://evil.example' }, body)).status, 403);
  const link = await raw('GET', '/?t=' + info.token, { Host: host });
  const sid = link.headers['set-cookie'][0].match(/=([0-9a-f]{64});/)[1];
  const key = link.headers.location.split('=')[1];
  const page = { Host: host, Cookie: `loom_${info.port}=${sid}`, Origin: 'http://' + host, 'Sec-Fetch-Site': 'same-origin' };
  assert.equal((await raw('POST', '/api/terminals', page, body)).status, 401, 'the cookie alone does not change anything (BG10-01)');
  assert.equal((await raw('POST', '/api/terminals', { ...page, 'X-Loom-Session': key }, body)).status, 200);
  // Bug #09: media-key endpoint and narrow ?mk= enforcement.
  assert.equal((await raw('POST', '/api/auth/media-key', page)).status, 401, 'media-key requires X-Loom-Session');
  assert.equal((await raw('POST', '/api/auth/media-key', { Host: host, Authorization: 'Bearer ' + info.token })).status, 400, 'media-key is only for browser sessions');
  const mediaRes = await raw('POST', '/api/auth/media-key', { ...page, 'X-Loom-Session': key });
  assert.equal(mediaRes.status, 200);
  const media = JSON.parse(mediaRes.body).key;
  assert.match(media, /^[0-9a-f]{64}$/);
  assert.notEqual(media, key);

  const artifactPath = `/api/artifact?ws=${wsId}&path=${encodeURIComponent(roots.api + '/go.mod')}`;
  assert.equal((await raw('GET', artifactPath, page)).status, 401, 'cookie-only GET /api/artifact denied');
  assert.equal((await raw('GET', `${artifactPath}&mk=${media}`, page)).status, 200, 'narrow subresource accepts ?mk=mediaKey');
  assert.equal((await raw('GET', `${artifactPath}&mk=${key}`, page)).status, 401, 'pageKey cannot be used as ?mk=');
  assert.equal((await raw('GET', `/api/health?mk=${media}`, page)).status, 401, '?mk= does not open general GET /api/*');
  assert.equal((await raw('GET', '/api/health', { ...page, 'X-Loom-Session': media })).status, 401, 'mediaKey cannot be used as X-Loom-Session');
  assert.equal((await raw('POST', '/api/terminals', { ...page, 'X-Loom-Session': media }, body)).status, 401, 'mediaKey cannot authorize writes');

  // F01/F07: /api/ext/* JSON APIs are never opened to ?mk= via Accept: text/event-stream,
  // and raw request path rejects dot-segment traversal, %2F/%2E/%5C/%00, and trailing slashes.
  assert.equal((await raw('GET', '/api/ext/example/psm', { ...page, 'X-Loom-Session': key })).status, 200, 'ext JSON route works with X-Loom-Session');
  assert.equal((await raw('GET', `/api/ext/example/psm?mk=${media}`, { ...page, Accept: 'text/event-stream' })).status, 401, 'F01: Accept: text/event-stream must not open /api/ext/* JSON APIs to ?mk=');
  assert.equal((await raw('GET', `/api/ext/?mk=${media}`, { ...page, Accept: 'text/event-stream' })).status, 401, 'F07: trailing slash /api/ext/ rejected for ?mk=');
  assert.equal((await raw('GET', `/api/workspaces/../image?ws=${wsId}&path=${encodeURIComponent(roots.api + '/go.mod')}&mk=${media}`, page)).status, 401, 'F07: dot-segment traversal rejected for ?mk=');
  assert.equal((await raw('GET', `/api/hosts/%2e%2e/image?ws=${wsId}&path=${encodeURIComponent(roots.api + '/go.mod')}&mk=${media}`, page)).status, 401, 'F07: percent-encoded %2e%2e traversal rejected for ?mk=');
  assert.equal((await raw('GET', `/api/terminals/a%2fb/chat/image?mk=${media}`, page)).status, 401, 'F07: percent-encoded %2f inside segment rejected for ?mk=');
  assert.equal((await raw('GET', `/api/artifact/?ws=${wsId}&path=${encodeURIComponent(roots.api + '/go.mod')}&mk=${media}`, page)).status, 401, 'F07: trailing slash rejected for ?mk=');
  assert.equal((await raw('GET', `/api/review/events?ws=${wsId}&mk=${media}`, page)).status, 401, 'SSE allowlist requires Accept: text/event-stream');
  assert.notEqual((await raw('GET', `/api/review/events?ws=${wsId}&mk=${media}`, { ...page, Accept: 'text/event-stream' })).status, 401, 'exact /api/review/events passes ?mk= auth with Accept: text/event-stream');
  assert.notEqual((await raw('GET', `/api/cleanup/events?mk=${media}`, { ...page, Accept: 'text/event-stream' })).status, 401, 'exact /api/cleanup/events passes ?mk= auth with Accept: text/event-stream');
});
test('paths outside the roots → 403 (../, symlink, absolute) for stat and terminal cwd', async () => {
  const stat = (p) => get(`/api/stat?ws=${wsId}&path=${encodeURIComponent(p)}`);
  assert.equal((await stat(roots.api + '/../../../../../secret/token.txt')).status, 403);
  assert.equal((await stat(roots.web + '/escape-link/token.txt')).status, 403);
  assert.equal((await stat('/etc/passwd')).status, 403);
  assert.equal((await stat(roots.api + '/go.mod')).status, 200);
  assert.equal((await post('/api/terminals', { ws: wsId, cwd: roots.web + '/escape-link' })).status, 403);
  assert.equal((await post('/api/terminals', { ws: wsId, cwd: '/tmp' })).status, 403);
  assert.equal((await post('/api/agents', { ws: wsId, cwd: roots.outside, profile: 'claude' })).status, 403);
});
test('container creation is rejected; explicit parent never discovers children', async () => {
  for (const container of ['/tmp', roots.container, 'relative/dir']) {
    const r = await post('/api/workspaces', { name: 'x', container });
    assert.equal(r.status, 400);
    assert.match((await r.json()).error, /不支持的字段 container/);
  }
  const parent = await (await post('/api/projects', { name: '手选普通父目录', path: roots.container })).json();
  assert.deepEqual(parent.workspace.roots.map(r => r.path), [roots.container]);
  assert.equal(parent.workspace.projectId, parent.project.id);
  const twin = await (await post('/api/workspaces', { name: '同路径', projectId: parent.project.id })).json();
  assert.notEqual(twin.id, parent.workspace.id);
  assert.deepEqual(twin.roots, parent.workspace.roots);
});
test('roots and text reads are limited to the selected workspace', async () => {
  for (const p of ['/api/git/status', '/api/index/status']) {
    assert.equal((await get(`${p}?ws=${wsId}&roots=${encodeURIComponent(roots.api)}`)).status, 200);
    assert.equal((await get(`${p}?ws=${wsId}&roots=${encodeURIComponent('/etc')}`)).status, 403);
    assert.equal((await get(`${p}?ws=${wsId}&roots=${encodeURIComponent(roots.api + '/internal')}`)).status, 403);
  }
  const source = file => get(`/api/files/text?ws=${wsId}&path=${encodeURIComponent(file)}`);
  assert.equal((await source(roots.outside + '/token.txt')).status, 403);
  const file = path.join(roots.api, 'go.mod');
  const snapshot = await (await source(file)).json();
  assert.equal(snapshot.text, fs.readFileSync(file, 'utf8'));
  assert.match(snapshot.revision, /^[a-f0-9]{64}$/);
});
test('WebSocket upgrades need auth', async () => {
  assert.equal((await upgrade('/api/events')).status, 401);
  assert.equal((await upgrade('/api/events', { Authorization: 'Bearer ' + 'f'.repeat(64) })).status, 401);
  assert.equal((await upgrade('/api/events?t=' + info.token, { Origin: 'http://evil.example' })).status, 403);
  assert.equal((await upgrade('/api/events?t=' + info.token)).status, 401, 'no token in a WebSocket URL (SEC-L5)');
  const bearer = { Authorization: 'Bearer ' + info.token };
  assert.equal((await upgrade('/api/events', bearer)).status, 101);
});
test('window socket: subscriptions are validated server-side (unknown feed, workspace, roots)', async () => {
  const code = (got) => got.find((f) => f.type === 'error')?.code;
  assert.equal(code(await subscribeOnce({ type: 'subscribe', src: 'nope', ws: wsId, sub: 1 })), 'unsupported');
  assert.equal(code(await subscribeOnce({ type: 'subscribe', src: 'ui', ws: wsId })), 'invalid', 'a subscription carries its sub');
  assert.equal(code(await subscribeOnce({ type: 'subscribe', src: 'ui', sub: 1 })), 'invalid', 'a subscription names its workspace');
  assert.equal(code(await subscribeOnce({ type: 'subscribe', src: 'ui', ws: 'no-such-workspace', sub: 1 })), 'notfound');
  assert.equal(code(await subscribeOnce({ type: 'subscribe', src: 'watch', ws: wsId, sub: 1, roots: ['/etc'] })), 'forbidden', 'watch roots must be roots of the workspace');
  const ok = await subscribeOnce({ type: 'subscribe', src: 'watch', ws: wsId, sub: 1, roots: [roots.api] });
  assert.equal(code(ok), undefined);
});
test('terminals: context is stored and filtered; GET one returns cwdNow that follows cd', async () => {
  const t = await (await post('/api/terminals', { ws: wsId, cwd: roots.tools, context: 'root:' + roots.tools })).json();
  assert.equal(t.context, 'root:' + roots.tools);
  assert.equal(t.cwdNow, roots.tools);
  await post(`/api/terminals/${t.id}/input`, { data: 'cd /tmp\r' });
  const t2 = await (await get(`/api/terminals/${t.id}`)).json();
  assert.equal(fs.realpathSync(t2.cwdNow), fs.realpathSync('/tmp')); // reported even outside the roots…
  assert.equal(t2.cwd, roots.tools);
  assert.equal((await post('/api/terminals', { ws: wsId, cwd: t2.cwdNow })).status, 403); // …but not usable as a cwd
  const list = await (await get(`/api/terminals?ws=${wsId}&context=${encodeURIComponent('root:' + roots.tools)}`)).json();
  assert.ok(list.length >= 1 && list.every((x) => x.context === 'root:' + roots.tools));
});
test('explicit task worktrees retain destination validation and rollback', async () => {
  const tasks='/api/workspaces/'+wsId+'/tasks';
  const r=await post(tasks,{name:'feat/x',repos:[roots.api,roots.web]});assert.equal(r.status,200);
  const result=await r.json();assert.deepEqual(result.workspace.tasks.find(t=>t.name==='feat-x').roots,[path.join(roots.container,'repos/svc-api/worktrees/feat-x'),path.join(roots.container,'repos/svc-web/worktrees/feat-x')]);
  assert.equal((await post(tasks,{name:'feat/x',repos:[roots.api]})).status,409);
  assert.equal((await post(tasks,{name:'-rf',repos:[roots.api]})).status,400);
  fs.mkdirSync(path.join(roots.container,'repos/svc-web/worktrees/feat-y'),{recursive:true});
  assert.equal((await post(tasks,{name:'feat/y',repos:[roots.api,roots.web]})).status,409);
  assert.ok(!fs.existsSync(path.join(roots.container,'repos/svc-api/worktrees/feat-y')));
  assert.equal(execFileSync('git',['branch','--list','feat/y'],{cwd:roots.api,encoding:'utf8'}).trim(),'');
});
