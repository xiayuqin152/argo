#!/usr/bin/env node
// Explicit reads exercise cursor semantics. A final native write sequence
// exercises automatic catch-up, including writes while a read is in flight.
import fs from 'node:fs';
import path from 'node:path';
import assert from 'node:assert/strict';
import { spawn, execFileSync } from 'node:child_process';
import { pathToFileURL } from 'node:url';
import { chromePath, disposeAll, finishResources, loomdBinary, opt, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { registerDisposer } from './test-resources.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';
import { freePort } from './cdp.mjs';

const argv = process.argv.slice(2), engine = opt(argv, '--engine', 'chromium');
const out = path.resolve(opt(argv, '--out', '/tmp/argo-chat-scroll-follow'));
fs.mkdirSync(out, { recursive: true });
const base = fs.mkdtempSync('/tmp/argo-chat-follow-'), env = { ...process.env };
for (const key of Object.keys(env)) if (/^(LOOM_|ORCA_|ARGO_|VSCODE_|ELECTRON_|CODEX_HOME$|CLAUDE_CONFIG_DIR$|https?_proxy$|all_proxy$|HTTPS?_PROXY$|ALL_PROXY$)/.test(key)) delete env[key];
Object.assign(env, { HOME: `${base}/home`, XDG_CONFIG_HOME: `${base}/config`, XDG_STATE_HOME: `${base}/state`, XDG_CACHE_HOME: `${base}/cache`, XDG_DATA_HOME: `${base}/data`, XDG_RUNTIME_DIR: `${base}/runtime`, SHELL: '/bin/bash', LANG: 'C.UTF-8', GOMAXPROCS: '4', PATH: safePath(`${base}/bin`), LOOM_CLI_PATH: `${base}/bin` });
for (const dir of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_CACHE_HOME, env.XDG_DATA_HOME, env.XDG_RUNTIME_DIR, `${base}/bin`, `${base}/project`, `${env.XDG_CONFIG_HOME}/loom`]) fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
trackTestEnv(env);
const python = '/usr/bin/python3'; assert.ok(fs.existsSync(python));
const fake = `${base}/bin/fake-chat`;
fs.writeFileSync(fake, `#!${python}\n` + String.raw`import os,sys,json,tty,time
if '--version' in sys.argv or '--help' in sys.argv or not os.isatty(0):
 print('Private Chat follow fixture');sys.exit(0)
sid=sys.argv[sys.argv.index('--session-id')+1];cwd=os.getcwd();home=os.environ['HOME']
d=home+'/.claude/projects/'+''.join(c if c.isascii() and c.isalnum() else '-' for c in cwd)
os.makedirs(d,exist_ok=True);file=d+'/'+sid+'.jsonl'
with open(file,'w') as f:
 json.dump({'type':'assistant','uuid':'initial','sessionId':sid,'cwd':cwd,'message':{'role':'assistant','content':[{'type':'text','text':'Initial-'+str(i)+' readable native history'} for i in range(300)]}},f);f.write('\n')
with open(home+'/native.json','w') as f:json.dump({'path':file,'session':sid,'cwd':cwd},f)
tty.setraw(0);os.write(1,b'Private Chat follow fixture\r\n')
while True:time.sleep(1)
`, { mode: 0o700 });
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ ext: false, gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'Chat follow fixture', engine: 'claude', command: fake }] }));
const bin = loomdBinary(argv, base), port = await freePort(), log = fs.openSync(`${out}/daemon.log`, 'a');
let browser, page, auth, agent, native, failure;
const checks = [], errors = [], metrics = {};
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
async function until(fn, label, ms = 30000) { const end = Date.now() + ms; let last; while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(50); } throw Error(`${label}: ${JSON.stringify(last)}`); }
async function api(method, url, body) { const r = await fetch(`http://127.0.0.1:${port}${url}`, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) }); const text = await r.text(); assert.ok(r.ok, `${url}: ${r.status} ${text}`); return text ? JSON.parse(text) : null; }
function check(value, label, detail) { checks.push({ label, passed: !!value, detail }); console.log(value ? 'PASS' : 'FAIL', label, detail === undefined ? '' : JSON.stringify(detail)); }
const dispose = registerDisposer(async () => { await disposeAll([
  () => browser?.close(),
  async () => { const owned = recordOwned(env); try { execFileSync(bin, ['stop'], { env, stdio: 'ignore', timeout: 10000 }); } catch { /* exact private ownership cleanup follows */ } assert.deepEqual(await stopOwned(owned, env), []); },
  () => fs.closeSync(log),
]); });
function record(id, texts) { return { type: 'assistant', uuid: id, sessionId: native.session, cwd: native.cwd, message: { role: 'assistant', content: texts.map(text => ({ type: 'text', text })) } }; }
function append(id, texts) { fs.appendFileSync(native.path, JSON.stringify(record(id, texts)) + '\n'); }
async function state() { return page.evaluate(id => { const c = __loom.term.paneOf(id).chat; return { ids: [...c.items.keys()], texts: [...c.items.values()].map(it => it.text), end: c.end, mode: c.mode, stuck: c.stuck, loading: c.loading, session: c.identity?.session, count: c.list.querySelectorAll('.chat-message').length, gap: c.scroller.scrollHeight - c.scroller.clientHeight - c.scroller.scrollTop }; }, agent.id); }
async function frames() { await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))); }
async function poll(count = 1) { await page.evaluate(async ({ id, count }) => { const c = __loom.term.paneOf(id).chat; for (let i = 0; i < count; i++) await c.poll(); }, { id: agent.id, count }); }
async function anchor(at) {
  // An initial reveal deliberately pins two layout frames to the latest
  // record. Move the reader only after it has finished placing the page.
  await page.waitForFunction(id => !__loom.term.paneOf(id).chat.pinningLayout, agent.id);
  await page.evaluate(({ id, at }) => {
    const c = __loom.term.paneOf(id).chat, rows = [...c.list.querySelectorAll('.chat-message')], node = at === 'last' ? rows.at(-1) : rows[at];
    if (at !== 'last') c.scroller.scrollTop += node.getBoundingClientRect().top - c.scroller.getBoundingClientRect().top - 24;
    c.input.blur();
    const text = node.querySelector('.sv-text'), walker = document.createTreeWalker(text, NodeFilter.SHOW_TEXT), first = walker.nextNode();
    const range = document.createRange(); range.setStart(first, 0); range.setEnd(first, Math.min(24, first.length));
    const selection = getSelection(); selection.removeAllRanges(); selection.addRange(range);
    window.__chatAnchor = { node, id: node.dataset.id, text: text.textContent, selection: selection.toString() };
  }, { id: agent.id, at });
  await frames();
  return anchorState();
}
async function anchorState() { return page.evaluate(id => { const c = __loom.term.paneOf(id).chat, a = __chatAnchor; return { id: a.id, text: a.node.querySelector('.sv-text').textContent, connected: a.node.isConnected, selected: getSelection().toString(), y: a.node.getBoundingClientRect().top - c.scroller.getBoundingClientRect().top, draft: c.input.value, caret: [c.input.selectionStart, c.input.selectionEnd] }; }, agent.id); }
try {
  spawn(bin, ['serve', '--daemon', '--local', '--port', String(port)], { env, stdio: ['ignore', log, log] });
  await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`), 'private token');
  const token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim(); auth = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'private daemon');
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'Chat follow fixture', [`${base}/project`]);
  agent = await api('POST', '/api/agents', { ws: ws.id, cwd: `${base}/project`, context: `root:${base}/project`, cols: 110, rows: 32, profile: 'Chat follow fixture' });
  await until(() => fs.existsSync(`${env.HOME}/native.json`), 'private native record'); native = JSON.parse(fs.readFileSync(`${env.HOME}/native.json`, 'utf8'));
  const mod = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href), pw = mod.default || mod;
  browser = await pw[engine].launch({ env, headless: true, ...(engine === 'chromium' ? { executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu', '--disable-software-rasterizer'] } : {}) });
  page = await browser.newPage({ viewport: { width: 1280, height: 900 } }); page.on('pageerror', error => errors.push(error.stack || error.message));
  await page.goto(`http://127.0.0.1:${port}/?t=${token}`); await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
  await page.evaluate(id => __loom.switchWorkspace(id), ws.id);
  const pane = page.locator(`.pane[data-term="${agent.id}"]`), input = pane.locator('.chat-input');
  await pane.locator('.agent-chat-toggle button').nth(1).click();
  await until(async () => (await state()).count === 300 && !(await state()).loading, '300 native blocks');
  await page.evaluate(id => {
    const c = __loom.term.paneOf(id).chat; clearTimeout(c.timer); c.schedulePoll = () => {};
    window.__chatProbe = { phase: '', reads: [], renders: [] };
    const read = c.api.terminalChat;
    c.api.terminalChat = async (...args) => { const q = args[1] || {}, phase = __chatProbe.phase; try { const result = await read(...args); __chatProbe.reads.push({ phase, after: q.after, session: q.session, end: result.end, items: result.items?.length, bytes: new TextEncoder().encode(JSON.stringify(result)).length }); return result; } catch (error) { __chatProbe.reads.push({ phase, after: q.after, error: error.status }); throw error; } };
    const render = c.renderItems;
    c.renderItems = function (...args) {
      const old = new Set(this.list.querySelectorAll('.chat-message')), stringify = JSON.stringify, sample = { phase: __chatProbe.phase, serializedBytes: 0, serializations: 0 };
      JSON.stringify = (...args) => { const text = stringify(...args); if (text) { sample.serializedBytes += text.length; sample.serializations++; } return text; };
      try { return render.apply(this, args); } finally { JSON.stringify = stringify; const nodes = [...this.list.querySelectorAll('.chat-message')]; sample.nodes = nodes.length; sample.retained = nodes.filter(node => old.has(node)).length; __chatProbe.renders.push(sample); }
    };
  }, agent.id);
  check((await state()).count === 300, 'initial native record renders a bounded 300-block window');
  await input.fill('draft with selected caret'); await input.evaluate(el => el.setSelectionRange(2, 7));
  const detached = await anchor(120), displayed = (await state()).end;
  await page.evaluate(() => { __chatProbe.phase = 'detached'; });
  append('large', Array.from({ length: 901 }, (_, i) => `Large-${i} ${'readable native history with a long record '.repeat(20)}`));
  fs.appendFileSync(native.path, JSON.stringify({ type: 'progress', sessionId: native.session, uuid: 'unprojected-record' }) + '\n');
  await poll(4); await frames();
  metrics.detachedReads = await page.evaluate(() => __chatProbe.reads.filter(it => it.phase === 'detached'));
  const stable = await anchorState(), detachedState = await state();
  check(metrics.detachedReads.length === 4 && metrics.detachedReads.filter(it => it.items > 0).length === 1, 'four detached polls download the large pending page once', metrics.detachedReads);
  check(stable.connected && stable.id === detached.id && stable.text === detached.text && Math.abs(stable.y - detached.y) <= 2 && detachedState.end === displayed, 'detached native append retains the visible message ID, node and viewport anchor', { before: detached, after: stable, end: detachedState.end });
  check(stable.selected === detached.selected && stable.draft === detached.draft, 'detached polls retain selected native message text and draft');
  // WebKit resets a textarea selection when document text is selected. Check
  // its focused caret independently from the document Range above.
  await input.evaluate(el => { el.focus({ preventScroll: true }); el.setSelectionRange(2, 7); });
  await page.evaluate(() => { __chatProbe.phase = 'caret'; }); await poll();
  check(await input.evaluate(el => el.value === 'draft with selected caret' && el.selectionStart === 2 && el.selectionEnd === 7), 'pending tail polls retain the focused draft and exact textarea selection');
  await page.evaluate(async id => { __chatProbe.phase = 'latest'; await __loom.term.paneOf(id).chat.latest(); }, agent.id); await frames();
  let s = await state(); check(s.count === 300 && s.texts.at(-1).startsWith('Large-900 ') && s.stuck && s.gap <= 2, 'explicit latest fills pending records and follows the native tail');
  const selected = await anchor('last');
  await page.evaluate(() => { __chatProbe.phase = 'rollover'; }); append('rollover', ['Rollover final message']);
  await poll(); await frames();
  const rollover = await anchorState(); metrics.rollover = await page.evaluate(() => __chatProbe.renders.filter(it => it.phase === 'rollover'));
  check(rollover.connected && rollover.id === selected.id && rollover.text === selected.text && rollover.selected === selected.selected, 'tail rollover retains the surviving message node and selected native text', { before: selected, after: rollover, renders: metrics.rollover });
  check(rollover.draft === selected.draft && String(rollover.caret) === String(selected.caret), 'tail rollover retains draft and caret');
  await page.setViewportSize({ width: 900, height: 650 }); await input.fill(Array.from({ length: 14 }, () => 'composer resize draft').join('\n')); await frames();
  await poll(); await frames(); s = await state();
  check(s.stuck && s.gap <= 2 && s.texts.at(-1) === 'Rollover final message', 'empty tail polls retain follow-bottom after viewport and composer resize', { stuck: s.stuck, gap: s.gap, last: s.texts.at(-1) });
  await anchor(150);
  for (let i = 0; i < 100; i++) append(`multi-${i}`, [`Multi-${i}`]);
  await page.evaluate(() => { __chatProbe.phase = 'multi-scan'; }); await poll(4);
  const multiStart = (await state()).end;
  await page.evaluate(id => __loom.term.paneOf(id).chat.setActive(false), agent.id);
  await page.evaluate(id => __loom.term.paneOf(id).chat.setActive(true), agent.id);
  await until(async () => !(await state()).loading, 'reactivated pending scan');
  check((await state()).end === multiStart, 'leaving and re-entering Chat preserves the displayed cursor while pending pages are scanned');
  await page.evaluate(id => { const c = __loom.term.paneOf(id).chat; c.scroller.scrollTop = c.scroller.scrollHeight; }, agent.id); await frames();
  await page.evaluate(() => { __chatProbe.phase = 'multi-follow'; }); await poll(3); await frames(); s = await state();
  check(s.texts.filter(text => text.startsWith('Multi-')).length === 100 && s.texts.at(-1) === 'Multi-99' && s.end === fs.statSync(native.path).size && s.stuck, 'natural return to bottom fills all three pending native pages without skipping records', { count: s.count, multi: s.texts.filter(text => text.startsWith('Multi-')).length, end: s.end, gap: s.gap, stuck: s.stuck });
  await anchor(150); append('pending-before-truncate', ['pending before truncate']); await poll();
  fs.writeFileSync(native.path, JSON.stringify(record('fresh', ['Fresh-0', 'Fresh-1'])) + '\n');
  await page.evaluate(() => { __chatProbe.phase = 'truncated'; }); await poll(); s = await state();
  check(s.session === undefined && s.end === 0 && s.count === 0 && s.mode === 'latest', 'real native-file truncation returns 409 and clears the pending window', s);
  await poll(); await frames(); s = await state();
  check(s.texts.join(',') === 'Fresh-0,Fresh-1' && s.stuck, 'polling recovers from 409 to the current native records', s);
  metrics.reads = await page.evaluate(() => __chatProbe.reads);
  // The CLI writes the next record after the previous response has left
  // the server, while that response is still in transit to AgentChat.
  await page.evaluate(id => {
    const c = __loom.term.paneOf(id).chat;
    delete c.schedulePoll;
    const original = c.api.terminalChat, changed = c.transcriptChanged.bind(c);
    const watch = window.__chatWatch = { calls: 0, changes: 0, inFlight: 0, max: 0 };
    c.transcriptChanged = () => { watch.changes++; changed(); };
    c.api.terminalChat = async (...args) => {
      watch.calls++;
      watch.max = Math.max(watch.max, ++watch.inFlight);
      try {
        const result = await original(...args);
        if (watch.calls === 1) await new Promise(resolve => { watch.release = resolve; });
        return result;
      } finally { watch.inFlight--; }
    };
    c.schedulePoll(60000);
  }, agent.id);
  const subscribed = () => page.evaluate(() => __loom.events().feeds.some(feed => feed.src === 'chat' && feed.state === 'open'));
  await until(subscribed, 'native conversation subscription');
  append('auto-1', ['Auto-1']);
  await until(() => page.evaluate(() => __chatWatch.changes && !!__chatWatch.release), 'first write wakes chat');
  const seen = await page.evaluate(() => __chatWatch.changes);
  append('auto-2', ['Auto-2']);
  await until(() => page.evaluate(n => __chatWatch.changes > n, seen), 'second write arrives during read');
  await page.evaluate(() => { __chatWatch.release(); });
  await until(async () => (await state()).texts.at(-1) === 'Auto-2', 'second write caught up without explicit polling');
  const live = await page.evaluate(() => ({ ...__chatWatch, release: undefined }));
  check(live.max === 1 && (await state()).texts.slice(-2).join() === 'Auto-1,Auto-2', 'one read at a time and no lost writes', live);
  await page.evaluate(id => __loom.term.paneOf(id).chat.setActive(false), agent.id);
  await until(async () => !await subscribed(), 'leaving chat unsubscribes');
  for (let i = 3; i <= 10; i++) append('auto-' + i, ['Auto-' + i]);
  await sleep(250);
  check(await page.evaluate(n => __chatWatch.calls === n, live.calls), 'terminal mode suspends chat reads');
  await page.evaluate(id => __loom.term.paneOf(id).chat.setActive(true), agent.id);
  await until(async () => await subscribed() && (await state()).texts.at(-1) === 'Auto-10', 'return catches up');
  check((await state()).texts.slice(-10).join() === Array.from({length: 10}, (_,i) => 'Auto-' + (i+1)).join(), 'reopening catches up in order without duplicates');
  check(errors.length === 0, 'no browser page errors', errors);
} catch (error) { failure = error.stack || String(error); console.error(failure); }
finally {
  try { await dispose(); } catch (error) { failure ||= error.stack || String(error); }
  const resources = await finishResources();
  const passed = !failure && checks.every(it => it.passed) && !errors.length && !resources.errors.length;
  fs.writeFileSync(`${out}/result.json`, JSON.stringify({ engine, binary: bin, method: 'explicit reads and native file notifications against a private daemon with JSONL fixtures', checks, errors, metrics, resources, failure, passed }, null, 2));
  if (!passed) process.exitCode = 1;
}
