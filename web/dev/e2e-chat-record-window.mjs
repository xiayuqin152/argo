#!/usr/bin/env node
// Whole-record server cursors + bounded local block windows, against a private
// daemon, private PTYs and fake Claude writer. No real CLI is used.
import fs from 'node:fs';
import assert from 'node:assert/strict';
import path from 'node:path';
import { spawn, execFileSync } from 'node:child_process';
import { pathToFileURL } from 'node:url';
import { chromePath, disposeAll, finishResources, loomdBinary, opt, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';
import { registerDisposer } from './test-resources.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { freePort } from './cdp.mjs';

const argv = process.argv.slice(2);
const engine = opt(argv, '--engine', 'chromium');
const evidence = opt(argv, '--shots', '/tmp/argo-chat-record-window-20261113');
fs.mkdirSync(evidence, { recursive: true });
const base = fs.mkdtempSync('/tmp/argo-chat-record-window-e2e-');
const env = { ...process.env };
for (const k of Object.keys(env)) if (/^(LOOM_|ORCA_|CODEX_HOME$|CLAUDE_CONFIG_DIR$|ARGO_CLI_COMMAND$|https?_proxy$|all_proxy$|HTTPS?_PROXY$|ALL_PROXY$)/.test(k)) delete env[k];
Object.assign(env, { HOME: `${base}/home`, XDG_CONFIG_HOME: `${base}/config`, XDG_STATE_HOME: `${base}/state`, XDG_CACHE_HOME: `${base}/cache`, XDG_DATA_HOME: `${base}/data`, XDG_RUNTIME_DIR: `${base}/runtime`, SHELL: '/bin/bash', LANG: 'C.UTF-8', PATH: safePath(`${base}/bin`), LOOM_CLI_PATH: `${base}/bin` });
for (const key of ['HOME', 'XDG_CONFIG_HOME', 'XDG_STATE_HOME', 'XDG_CACHE_HOME', 'XDG_DATA_HOME', 'XDG_RUNTIME_DIR']) fs.mkdirSync(env[key], { recursive: true, mode: 0o700 });
fs.mkdirSync(`${base}/bin`, { mode: 0o700 });
fs.mkdirSync(`${env.XDG_CONFIG_HOME}/loom`, { mode: 0o700 });
trackTestEnv(env);
fs.writeFileSync(`${base}/bin/fake-chat`, String.raw`#!/usr/bin/env python3
import os,sys,json,uuid,tty,time
if '--version' in sys.argv or '--help' in sys.argv or not os.isatty(0):
 print('Native record-window fixture 1.0');sys.exit(0)
sid=sys.argv[sys.argv.index('--session-id')+1] if '--session-id' in sys.argv else str(uuid.uuid4())
cwd=os.getcwd();label=os.path.basename(cwd);home=os.environ['HOME']
d=home+'/.claude/projects/'+''.join(c if c.isascii() and c.isalnum() else '-' for c in cwd)
os.makedirs(d,exist_ok=True)
file=d+'/'+sid+'.jsonl'
with open(file,'w') as f:
 json.dump({'type':'assistant','uuid':label+'-initial','sessionId':sid,'cwd':cwd,'message':{'role':'assistant','content':[{'type':'text','text':label+'-Block'+str(i)} for i in range(301 if label=='zero' else 299)]}},f);f.write('\n')
with open(home+'/'+label+'-path','w') as f:json.dump({'path':file,'session':sid,'cwd':cwd},f)
tty.setraw(0)
sys.stdout.write('\x1b[2J\x1b[HPrivate native record fixture\r\n\u276f ');sys.stdout.flush()
while True:time.sleep(1)
`, { mode: 0o700 });
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ ext: false, gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'RecordFixture', engine: 'claude', command: 'fake-chat' }] }));
const bin = loomdBinary(argv, base), port = await freePort();
const log = fs.openSync(`${base}/daemon.log`, 'a');
let browser, auth, page;
const checks = [], errors = [], reads = [];
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
async function until(fn, label, ms = 30000) {
  const deadline = Date.now() + ms; let last;
  while (Date.now() < deadline) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(80);
  }
  throw Error(`${label}: ${JSON.stringify(last)}`);
}
function pass(label) { checks.push(label); console.log('PASS', label); }
async function api(method, url, body) {
  const r = await fetch(`http://127.0.0.1:${port}${url}`, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await r.text(); assert.ok(r.ok, `${url}: ${r.status} ${text}`);
  return text ? JSON.parse(text) : null;
}
const dispose = registerDisposer(async () => {
  await disposeAll([
    () => browser?.close(),
    async () => {
      const owned = recordOwned(env);
      try { execFileSync(bin, ['stop'], { env, stdio: 'ignore', timeout: 10000 }); } catch { /* exact private identities are checked below */ }
      const left = await stopOwned(owned, env); assert.equal(left.length, 0, 'all private processes cleaned');
    },
    () => { fs.closeSync(log); fs.copyFileSync(`${base}/daemon.log`, path.join(evidence, 'record-window-daemon.log')); },
  ]);
});
async function state(id) {
  return page.evaluate(id => {
    const c = __loom.term.paneOf(id).chat;
    return { ids: [...c.items.keys()], texts: [...c.items.values()].map(x => x.text), rendered: [...c.list.querySelectorAll('.chat-message .sv-text')].map(x => x.textContent),
      count: c.items.size, dom: c.list.querySelectorAll('.chat-message').length, earlier: !c.earlier.hidden, next: !c.next.hidden, mode: c.mode, end: c.end,
      top: c.scroller.scrollTop, stuck: c.stuck, loading: c.loading, cached: c.windowPage.items.length, session: c.identity?.session, note: c.notice.textContent };
  }, id);
}
async function settled(id) { await until(async () => !(await state(id)).loading, 'read settled'); }
async function click(id, selector) {
  await settled(id);
  await page.locator(`.pane[data-term="${id}"] ${selector}`).evaluate(el => el.click());
  await settled(id);
}
function bounded(s) { assert.ok(s.count <= 300 && s.dom <= 300, `bounded window: ${s.count}/${s.dom}`); assert.deepEqual(s.rendered, s.texts); }
async function walk(id, dir) {
  const seen = []; let pages = 0;
  while (true) {
    const s = await state(id); bounded(s); seen.push(...s.texts);
    if (!(dir === 'before' ? s.earlier : s.next)) return seen;
    assert.ok(++pages < 30, 'bounded page walk');
    await click(id, dir === 'before' ? '.chat-earlier' : '.chat-next');
  }
}
function append(fixture, prefix, count) {
  const rec = { type: 'assistant', uuid: prefix, sessionId: fixture.session, cwd: fixture.cwd, message: { role: 'assistant', content: Array.from({ length: count }, (_, i) => ({ type: 'text', text: `${prefix}${i}` })) } };
  fs.appendFileSync(fixture.path, JSON.stringify(rec) + '\n');
}
try {
  spawn(bin, ['serve', '--daemon', '--local', '--port', String(port)], { env, stdio: ['ignore', log, log] });
  await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`), 'private token');
  const token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim();
  auth = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'private daemon');
  const roots = ['zero', 'tail'].map(label => { const root = `${base}/${label}`; fs.mkdirSync(root); return root; });
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'Record windows', roots);
  const mod = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href);
  const pw = mod.default || mod;
  browser = engine === 'webkit' ? await pw.webkit.launch({ env, headless: true }) : await pw.chromium.launch({ executablePath: chromePath(), env, headless: true, args: ['--no-sandbox', '--disable-gpu'] });
  page = await browser.newPage({ viewport: { width: 1440, height: 1000 } });
  page.on('pageerror', e => errors.push(e.stack || e.message));
  page.on('request', req => { if (/\/api\/terminals\/[^/]+\/chat(?:\?|$)/.test(req.url())) reads.push(req.url().replace(`http://127.0.0.1:${port}`, '')); });
  await page.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`);
  await page.waitForFunction(() => document.documentElement.dataset.ready === '1', null, { timeout: 40000 });
  await page.evaluate(id => __loom.switchWorkspace(id), ws.id);
  const terms = [];
  for (const root of roots) {
    const term = await page.evaluate(root => __loom.term.newAgent('RecordFixture', root), root);
    const label = path.basename(root);
    await until(() => fs.existsSync(`${env.HOME}/${label}-path`), `${label} native transcript`);
    const fixture = JSON.parse(fs.readFileSync(`${env.HOME}/${label}-path`, 'utf8'));
    const pane = page.locator(`.pane[data-term="${term.id}"]`);
    await until(() => pane.locator('.agent-chat-toggle').isVisible(), `${label} chat toggle`);
    await pane.locator('.agent-chat-toggle button').nth(1).evaluate(el => el.click());
    await until(async () => (await state(term.id)).count === (label === 'zero' ? 300 : 299), `${label} initial window`);
    const note = pane.locator('.pane-note').getByRole('button', { name: '知道了', exact: true });
    if (await note.isVisible()) await note.click();
    terms.push({ ...term, fixture });
  }
  const [zero, tail] = terms;
  await page.evaluate(id => __loom.term.focusTerminal(id), zero.id);
  let s = await state(zero.id); bounded(s);
  assert.equal(s.texts[0], 'zero-Block1'); assert.ok(s.earlier);
  const beforeReads = () => reads.filter(url => url.includes(`/terminals/${zero.id}/chat?before=`)).length;
  const readCount = beforeReads();
  await click(zero.id, '.chat-earlier'); s = await state(zero.id); bounded(s);
  assert.deepEqual(s.texts, ['zero-Block0']); assert.ok(!s.earlier && s.next); assert.equal(beforeReads(), readCount);
  await click(zero.id, '.chat-next'); assert.equal((await state(zero.id)).texts.at(-1), 'zero-Block300');
  pass('301 blocks at offset 0: Block0 is reachable through local pagination; DOM <=300');

  append(zero.fixture, 'giant-Block', 901);
  await page.evaluate(id => { const c = __loom.term.paneOf(id).chat; c.scroller.scrollTop = c.scroller.scrollHeight; }, zero.id);
  await until(async () => (await state(zero.id)).texts.at(-1) === 'giant-Block900', 'tail large record');
  const backwards = await walk(zero.id, 'before');
  assert.equal(new Set(backwards).size, 1202);
  for (let i = 0; i < 901; i++) assert.ok(backwards.includes(`giant-Block${i}`));
  for (let i = 0; i < 301; i++) assert.ok(backwards.includes(`zero-Block${i}`));
  pass('nonzero-offset 901-block record: all 1202 old/new blocks are reachable backwards');
  const forwards = await walk(zero.id, 'after');
  assert.equal(new Set(forwards).size, 1202);
  assert.deepEqual(forwards, Array.from({ length: 301 }, (_, i) => `zero-Block${i}`).concat(Array.from({ length: 901 }, (_, i) => `giant-Block${i}`)));
  s = await state(zero.id); assert.equal(s.count, 1); assert.equal(s.texts[0], 'giant-Block900');
  await sleep(1800); assert.deepEqual((await state(zero.id)).texts, s.texts);
  pass('forward server/local pagination preserves every block in order; empty polls preserve final 1-block page');

  await click(zero.id, '.chat-earlier'); s = await state(zero.id);
  append(zero.fixture, 'during-history-', 1);
  await sleep(1800);
  const history = await state(zero.id);
  assert.deepEqual(history.texts, s.texts); assert.equal(history.top, s.top); assert.equal(history.end, s.end);
  await click(zero.id, '.chat-jump');
  await until(async () => (await state(zero.id)).texts.at(-1) === 'during-history-0', 'jump latest');
  await page.evaluate(id => { __loom.term.paneOf(id).chat.scroller.scrollTop = 0; }, zero.id);
  await until(async () => !(await state(zero.id)).stuck, 'reader scrolled up');
  s = await state(zero.id); append(zero.fixture, 'while-scrolled-', 1);
  await sleep(1800);
  const scrolled = await state(zero.id);
  assert.deepEqual(scrolled.texts, s.texts); assert.equal(scrolled.top, s.top); assert.equal(scrolled.end, s.end);
  await click(zero.id, '.chat-jump'); assert.equal((await state(zero.id)).texts.at(-1), 'while-scrolled-0');
  pass('history and scrolled-up latest stay stable during new writes; jump fetches newest records');

  await page.evaluate(id => __loom.term.focusTerminal(id), tail.id);
  append(tail.fixture, 'tail-new-', 4);
  await until(async () => (await state(tail.id)).texts.at(-1) === 'tail-new-3', 'small-record rollover');
  s = await state(tail.id); bounded(s); assert.equal(s.count, 300); assert.ok(s.earlier);
  await click(tail.id, '.chat-earlier');
  assert.deepEqual((await state(tail.id)).texts, ['tail-Block0', 'tail-Block1', 'tail-Block2']);
  await click(tail.id, '.chat-next'); assert.equal((await state(tail.id)).texts.at(-1), 'tail-new-3');
  pass('299+4 tail rollover preserves the clipped record prefix without growing the DOM');

  await page.evaluate(id => __loom.term.focusTerminal(id), zero.id);
  await click(zero.id, '.chat-jump');
  const turns = [];
  for (let i = 0; i < 650; i++) for (const role of ['user', 'assistant']) turns.push(JSON.stringify({ type: role, uuid: `directory-${role}-${i}`, sessionId: zero.fixture.session, cwd: zero.fixture.cwd, message: { role, content: `directory-${role}-${i}` } }));
  fs.appendFileSync(zero.fixture.path, turns.join('\n') + '\n');
  await until(async () => (await state(zero.id)).texts.at(-1) === 'directory-assistant-649', 'follow appended directory turns');
  const pane = page.locator(`.pane[data-term="${zero.id}"]`), input = pane.locator('.chat-input'), query = pane.locator('.chat-find-query');
  const nav = () => page.evaluate(id => { const n = __loom.term.paneOf(id).chat.navigation; return { items: n.window.visible, selected: n.selected, loading: n.loading, hasPage: n.hasPage, older: n.window.older, later: n.window.later, start: n.window.start, hidden: n.panel.hidden }; }, zero.id);
  const search = async text => { await pane.getByRole('button', { name: '查找', exact: true }).click(); await query.fill(text); await until(async () => { const n = await nav(); return !n.loading && n.hasPage; }, `search ${text}`); };
  const navigationReads = [];
  page.on('request', req => { if (new URL(req.url()).pathname === `/api/terminals/${zero.id}/chat/navigation`) navigationReads.push(req.url()); });
  await input.fill('draft with selection'); await input.evaluate(el => el.setSelectionRange(3, 9));
  const beforeSearch = navigationReads.length;
  const note = pane.locator('.pane-note').getByRole('button', { name: '知道了', exact: true });
  if (await note.isVisible()) { await note.click(); await input.focus(); await input.evaluate(el => el.setSelectionRange(3, 9)); }
  await search('zero-Block0');
  assert.equal(navigationReads.length - beforeSearch, 1, 'one request scans empty server pages to the early hit');
  assert.equal((await nav()).items.length, 1);
  await pane.locator('.chat-find-result').click();
  await until(async () => (await state(zero.id)).texts.includes('zero-Block0'), 'exact offset-zero location');
  s = await state(zero.id); bounded(s); assert.equal(s.mode, 'history');
  assert.equal(await pane.locator('.chat-location .sv-text').textContent(), 'zero-Block0');
  assert.equal(await pane.locator('.chat-location mark').textContent(), 'zero-Block0');
  await pane.getByRole('button', { name: '关闭会话导航', exact: true }).click();
  assert.ok(await input.evaluate(el => document.activeElement === el && el.value === 'draft with selection' && el.selectionStart === 3 && el.selectionEnd === 9));
  await click(zero.id, '.chat-jump'); append(zero.fixture, 'post-location-', 1);
  await until(async () => (await state(zero.id)).texts.at(-1) === 'post-location-0', 'poll resumed after history location and latest return');
  pass('one search crosses empty server pages to offset 0; jump preserves draft/selection and returning latest follows a real append');

  await search('giant-Block400'); await pane.locator('.chat-find-result').click();
  await until(async () => (await state(zero.id)).texts.includes('giant-Block400'), 'middle block in giant record');
  s = await state(zero.id); bounded(s);
  assert.equal(await pane.locator('.chat-location .sv-text').textContent(), 'giant-Block400');
  pass('search jumps to the exact middle block of a nonzero-offset 901-block native record');

  await pane.getByRole('button', { name: '提问目录', exact: true }).click();
  await until(async () => { const n = await nav(); return n.hasPage && !n.loading; }, 'directory page');
  let n = await nav(); assert.ok(n.items.length > 0 && n.items.every(it => it.role === 'user')); assert.ok(n.older);
  const firstQuestion = n.items[0];
  await pane.locator('.chat-find-result').last().click();
  await until(async () => (await nav()).selected?.id === firstQuestion.id && !(await state(zero.id)).loading, 'directory selects oldest visible question');
  await pane.getByRole('button', { name: '上一条', exact: true }).click();
  await until(async () => { const x = await nav(); return x.selected && x.selected.id !== firstQuestion.id && !x.loading; }, 'directory previous crosses server cursor');
  assert.ok((await nav()).later);
  await pane.getByRole('button', { name: '下一条', exact: true }).click();
  await until(async () => (await nav()).selected?.id === firstQuestion.id, 'directory next crosses server cursor');
  pass('question directory filters real user messages and previous/next cross server pages');

  await pane.getByRole('button', { name: '关闭会话导航', exact: true }).click(); await click(zero.id, '.chat-jump');
  await page.setViewportSize({ width: 720, height: 440 });
  await input.fill(Array.from({ length: 18 }, () => 'short viewport draft').join('\n'));
  await input.evaluate(el => { el.focus(); el.setSelectionRange(4, 12); });
  await pane.getByRole('button', { name: '提问目录', exact: true }).click();
  await until(async () => { const x = await nav(); return x.hasPage && !x.loading; }, 'short-window directory');
  await sleep(150);
  const layout = await pane.locator('.agent-chat').evaluate(el => {
    const outer = el.getBoundingClientRect(), send = el.querySelector('.chat-send').getBoundingClientRect(), input = el.querySelector('.chat-input').getBoundingClientRect();
    const panel = el.querySelector('.chat-find-panel'), results = el.querySelector('.chat-find-results'), transcript = el.querySelector('.chat-scroll'), before = transcript.scrollTop;
    const target = results.scrollHeight > results.clientHeight ? results : panel; target.scrollTop = target.scrollHeight;
    const visible = results.getBoundingClientRect(), resultVisible = [...results.children].some(row => { const r = row.getBoundingClientRect(); return Math.min(r.bottom, visible.bottom) - Math.max(r.top, visible.top) >= 20; });
    return { inputHeight: input.height, reachable: input.top >= outer.top && send.bottom <= outer.bottom + 1, independent: transcript.scrollTop === before && target.scrollTop > 0, resultVisible };
  });
  assert.ok(layout.reachable && layout.inputHeight >= 50 && layout.independent && layout.resultVisible, JSON.stringify(layout));
  await page.screenshot({ path: path.join(evidence, `${engine}-navigation-720x440.png`) });
  await pane.getByRole('button', { name: '关闭会话导航', exact: true }).click();
  assert.ok(await input.evaluate(el => document.activeElement === el && el.selectionStart === 4 && el.selectionEnd === 12));
  pass('720x440 navigation and transcript scroll independently; composer/send remain reachable and close restores focus/caret');
  await page.setViewportSize({ width: 1440, height: 1000 });
  await pane.getByRole('button', { name: '提问目录', exact: true }).click();
  await until(async () => { const x = await nav(); return x.hasPage && !x.loading; }, 'directory for real stale location');
  const stale = (await nav()).items.at(-1);
  // A real truncated native file makes around return 409. Its recovery must
  // schedule a fresh latest read without a second user action.
  fs.writeFileSync(zero.fixture.path, ''); append(zero.fixture, 'fresh-', 2);
  const reset = await page.evaluate(async ({ id, stale }) => {
    const c = __loom.term.paneOf(id).chat; await c.locateMessage(stale);
    return { count: c.items.size, cached: c.windowPage.items.length, dom: c.list.children.length, mode: c.mode, session: c.identity, earlier: c.earlier.hidden, next: c.next.hidden, note: c.notice.textContent, navigation: c.navigation.rows.children.length, navigationHidden: c.navigation.panel.hidden };
  }, { id: zero.id, stale });
  assert.equal(reset.count, 0); assert.equal(reset.cached, 0); assert.equal(reset.dom, 0); assert.equal(reset.mode, 'latest');
  assert.equal(reset.session, null); assert.ok(reset.earlier && reset.next); assert.match(reset.note, /变化/);
  assert.equal(reset.navigation, 0); assert.ok(reset.navigationHidden);
  await until(async () => (await state(zero.id)).texts.join(',') === 'fresh-0,fresh-1', '409 recovery');
  s = await state(zero.id); bounded(s); assert.ok(!s.earlier && !s.next);
  pass('real around 409 clears chat/navigation caches and polling automatically recovers to fresh records');
  const many = Array.from({ length: 10000 }, (_, i) => JSON.stringify({ type: 'assistant', uuid: `scan-${i}`, message: { content: `short message ${i}` } })).join('\n') + '\n';
  fs.writeFileSync(zero.fixture.path, many);
  const controller = new AbortController(), cancelAt = Date.now();
  const cancelled = fetch(`http://127.0.0.1:${port}/api/terminals/${zero.id}/chat/navigation?q=no-match`, { headers: auth, signal: controller.signal });
  setTimeout(() => controller.abort(), 1);
  await assert.rejects(cancelled, error => error.name === 'AbortError');
  const started = Date.now(), noHit = await api('GET', `/api/terminals/${zero.id}/chat/navigation?q=no-match`), elapsed = Date.now() - started;
  assert.equal(noHit.items.length, 0); assert.equal(noHit.start, 0); assert.ok(elapsed < 5000, `10k short messages: ${elapsed}ms`);
  pass(`10000 short messages: no-hit scan ${elapsed}ms; cancelled request returned in ${started - cancelAt}ms`);
  assert.deepEqual(errors, []); pass('no browser page errors');
} catch (error) {
  fs.writeFileSync(path.join(evidence, 'record-window-failure.txt'), error.stack || String(error));
  throw error;
} finally {
  try { await dispose(); } finally {
    const resources = await finishResources();
    fs.writeFileSync(path.join(evidence, 'record-window-browser.json'), JSON.stringify({ checks, errors, reads, resources }, null, 2));
  }
}
