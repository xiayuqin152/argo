#!/usr/bin/env node
// REAL suite: private daemon/PTY and absolute fake CLI, with real browser
// Selection, localStorage and native JSONL. No user daemon or CLI is touched.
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
const out = path.resolve(opt(argv, '--shots', opt(argv, '--out', '/tmp/argo-chat-message-quote')));
fs.mkdirSync(out, { recursive: true });
const base = fs.mkdtempSync('/tmp/argo-chat-quote-'), env = { ...process.env };
for (const key of Object.keys(env)) if (/^(LOOM_|ORCA_|ARGO_|VSCODE_|ELECTRON_|CODEX_HOME$|CLAUDE_CONFIG_DIR$|https?_proxy$|all_proxy$|HTTPS?_PROXY$|ALL_PROXY$)/.test(key)) delete env[key];
Object.assign(env, { HOME: `${base}/home`, XDG_CONFIG_HOME: `${base}/config`, XDG_STATE_HOME: `${base}/state`, XDG_CACHE_HOME: `${base}/cache`, XDG_DATA_HOME: `${base}/data`, XDG_RUNTIME_DIR: `${base}/runtime`, SHELL: '/bin/bash', LANG: 'C.UTF-8', GOMAXPROCS: '4', PATH: safePath(`${base}/bin`), LOOM_CLI_PATH: `${base}/bin` });
for (const dir of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_CACHE_HOME, env.XDG_DATA_HOME, env.XDG_RUNTIME_DIR, `${base}/bin`, `${base}/project`, `${env.XDG_CONFIG_HOME}/loom`]) fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
trackTestEnv(env);
const full = 'FULL-MESSAGE **bold** and `inline`\n\nsecond paragraph.';
const large = '中文'.repeat(2048), rejected = '拒绝'.repeat(4000);
const texts = [full, 'FRAGMENT alpha beta gamma delta', 'Code intro\n\n```js\nconst value = 1;\n  return value;\n```\n\nCODE END', large, rejected,
  ...Array.from({ length: 35 }, (_, i) => `History-${i} readable chat history`), 'TAIL MESSAGE'];
fs.writeFileSync(`${env.HOME}/seed.json`, JSON.stringify(texts));
const fake = `${base}/bin/fake-chat-quote`, python = '/usr/bin/python3'; assert.ok(fs.existsSync(python));
fs.writeFileSync(fake, `#!${python}\n` + String.raw`import os,sys,json,tty,select,uuid,codecs
if '--version' in sys.argv or '--help' in sys.argv or not os.isatty(0):
 print('Private Chat quote fixture');sys.exit(0)
sid=sys.argv[sys.argv.index('--session-id')+1];cwd=os.getcwd();home=os.environ['HOME']
d=home+'/.claude/projects/'+''.join(c if c.isascii() and c.isalnum() else '-' for c in cwd)
os.makedirs(d,exist_ok=True);file=d+'/'+sid+'.jsonl'
def record(role,text):
 with open(file,'a') as f:
  json.dump({'type':role,'uuid':str(uuid.uuid4()),'sessionId':sid,'cwd':cwd,'message':{'role':role,'stop_reason':'end_turn','content':text if role=='user' else [{'type':'text','text':text}]}},f,ensure_ascii=False);f.write('\n')
record('user','YOUR ORIGINAL **request**')
with open(file,'a') as f:
 json.dump({'type':'assistant','uuid':'initial','sessionId':sid,'cwd':cwd,'message':{'role':'assistant','stop_reason':'end_turn','content':[{'type':'text','text':t} for t in json.load(open(home+'/seed.json'))]}},f,ensure_ascii=False);f.write('\n')
with open(home+'/native.json','w') as f:json.dump({'path':file,'session':sid,'cwd':cwd},f)
log=open(home+'/input.jsonl','a',buffering=1);tty.setraw(0);buf='';stream='';pasting=False;decoder=codecs.getincrementaldecoder('utf8')()
def draw():
 shown=buf if len(buf)<60 and '\n' not in buf else '[Pasted text +'+str(buf.count('\n')+1)+' lines]'
 os.write(1,('\x1b[?2004h\x1b[2J\x1b[HPrivate Chat quote fixture\r\n\r\n❯ '+shown).encode())
draw()
while True:
 if not select.select([0],[],[],.05)[0]:continue
 data=os.read(0,65536)
 if not data:break
 stream+=decoder.decode(data)
 while stream:
  if stream.startswith('\x1b') and any(mark.startswith(stream) for mark in ['\x1b[200~','\x1b[201~']):break
  if stream.startswith('\x1b[200~'):pasting=True;stream=stream[6:];continue
  if stream.startswith('\x1b[201~'):pasting=False;stream=stream[6:];continue
  char=stream[0];stream=stream[1:]
  if pasting:buf+=char
  elif char in ('\r','\n'):
   text=buf;buf=''
   if text:log.write(json.dumps(text,ensure_ascii=False)+'\n');record('user',text);record('assistant','Private quote received')
  elif char=='\x7f':buf=buf[:-1]
  elif char!='\x1b':buf+=char
 draw()
`, { mode: 0o700 });
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ ext: false, gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'Chat quote fixture', engine: 'claude', command: fake }] }));
const bin = loomdBinary(argv, base), port = await freePort(), log = fs.openSync(`${out}/daemon.log`, 'a');
let browser, page, auth, agent, native, ws, failure, run;
const checks = [], errors = [], metrics = {};
const sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
async function until(fn, label, ms = 30000) { const end = Date.now() + ms; let last; while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(50); } throw Error(`${label}: ${JSON.stringify(last)}`); }
async function api(method, url, body) { const r = await fetch(`http://127.0.0.1:${port}${url}`, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) }); const text = await r.text(); assert.ok(r.ok, `${url}: ${r.status} ${text}`); return text ? JSON.parse(text) : null; }
function check(value, label, detail) { checks.push({ label, passed: !!value, detail }); console.log(value ? 'PASS' : 'FAIL', label, detail === undefined ? '' : JSON.stringify(detail)); }
const dispose = registerDisposer(async () => { await disposeAll([
  () => browser?.close(),
  async () => { const owned = recordOwned(env); try { execFileSync(bin, ['stop'], { env, stdio: 'ignore', timeout: 10000 }); } catch { /* stop exact private resources below */ } assert.deepEqual(await stopOwned(owned, env), []); },
  () => fs.closeSync(log),
]); });
const pane = () => page.locator(`.pane[data-term="${agent.id}"]`);
const input = () => pane().locator('.chat-input');
const message = text => pane().locator('.chat-message').filter({ has: page.locator('.sv-text', { hasText: text }) }).first();
const quote = text => message(text).locator('.chat-quote');
async function state() { return page.evaluate(() => { const c = __quoteChat; return { text: c.input.value, caret: c.input.selectionStart, refs: c.attachments, warning: c.draftWarning.hidden ? '' : c.draftWarning.textContent,
  saved: JSON.parse(localStorage.getItem(c.draftStoreKey) || '{}')[c.draftID], session: c.identity?.session, pending: c.pending.map(p => ({ failed: p.failed, status: p.status })), y: c.scroller.scrollTop }; }); }
async function clear() { await page.evaluate(() => { const c = __quoteChat; c.input.value = ''; c.attachments = []; c.renderAttachments(); c.saveDraft(); c.resizeInput(); getSelection().removeAllRanges(); }); }
async function remove() { await pane().getByRole('button', { name: /^移除引用 / }).last().click(); }
async function ready() {
  await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
  await page.evaluate(id => __loom.switchWorkspace(id), ws.id);
  if (!await pane().locator('.agent-chat').isVisible()) await pane().locator('.agent-chat-toggle button').nth(1).click();
  await until(() => page.evaluate(id => { const c = __loom.term.paneOf(id)?.chat; return !!c?.identity && !c.loading && c.list.querySelectorAll('.chat-message').length > 0; }, agent.id), 'native Chat ready');
  await page.evaluate(id => { const c = window.__quoteChat = __loom.term.paneOf(id).chat; clearTimeout(c.timer); c.schedulePoll = () => {}; }, agent.id);
}
async function selectText(needle, fragment, selector = 'p') {
  await page.waitForFunction(() => !__quoteChat.pinningLayout);
  await message(needle).scrollIntoViewIfNeeded();
  await page.waitForFunction(() => !__quoteChat.stuck || __quoteChat.scroller.scrollHeight - __quoteChat.scroller.scrollTop - __quoteChat.scroller.clientHeight < 50);
  await message(needle).evaluate((node, { fragment, selector }) => {
    __quoteChat.input.blur(); const el = node.querySelector(selector), r = document.createRange();
    if (fragment === null) r.selectNodeContents(el);
    else { const w = document.createTreeWalker(el, NodeFilter.SHOW_TEXT); let t; while ((t = w.nextNode()) && !t.data.includes(fragment)); if (!t) throw Error('selection text absent'); const at = t.data.indexOf(fragment); r.setStart(t, at); r.setEnd(t, at + fragment.length); }
    const s = getSelection(); s.removeAllRanges(); s.addRange(r);
  }, { fragment, selector });
}
async function switchSession(session) {
  const file = path.join(path.dirname(native.path), `${session}.jsonl`);
  if (session !== native.session) fs.writeFileSync(file, JSON.stringify({ type: 'assistant', uuid: 'alternate', sessionId: session, cwd: native.cwd, message: { role: 'assistant', content: [{ type: 'text', text: 'Alternate session message' }] } }) + '\n');
  fs.writeFileSync(`${env.XDG_STATE_HOME}/loom/sessions/${run}/binding.json`, JSON.stringify({ session_id: session, transcript_path: file }));
  await page.evaluate(async () => { const c = __quoteChat; await c.latest(); });
  await until(async () => (await state()).session === session, `native session ${session}`);
}
const received = () => fs.existsSync(`${env.HOME}/input.jsonl`) ? fs.readFileSync(`${env.HOME}/input.jsonl`, 'utf8').trim().split('\n').filter(Boolean).map(s => JSON.parse(s)) : [];
try {
  spawn(bin, ['serve', '--daemon', '--local', '--port', String(port)], { env, stdio: ['ignore', log, log] });
  await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`), 'private token');
  const token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim(); auth = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'private daemon');
  ws = await createProjectFixture((p, b, m) => api(m, p, b), 'Chat quote fixture', [`${base}/project`]);
  agent = await api('POST', '/api/agents', { ws: ws.id, cwd: `${base}/project`, context: `root:${base}/project`, cols: 110, rows: 32, profile: 'Chat quote fixture' });
  await until(() => fs.existsSync(`${env.HOME}/native.json`), 'private native record'); native = JSON.parse(fs.readFileSync(`${env.HOME}/native.json`, 'utf8'));
  const mod = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href), pw = mod.default || mod;
  browser = await pw[engine].launch({ env, headless: true, ...(engine === 'chromium' ? { executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu', '--disable-software-rasterizer'] } : {}) });
  page = await browser.newPage({ viewport: { width: 1280, height: 900 }, hasTouch: true }); page.on('pageerror', error => errors.push(error.stack || error.message));
  await page.goto(`http://127.0.0.1:${port}/?t=${token}`); await ready();
  run = await page.evaluate(() => __quoteChat.identity.run);
  check(await quote('FRAGMENT').isVisible(), 'message quote action is discoverable without hover');
  await input().fill('keep my draft'); await input().evaluate(el => el.setSelectionRange(3, 3));
  await selectText('FRAGMENT', 'beta gamma');
  await page.waitForSelector('.chat-selection-bar:visible');
  check(await quote('FRAGMENT').evaluate(button => {
    const r = button.getBoundingClientRect();
    return button.contains(document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2));
  }), 'the inline comment bar leaves the quote action reachable');
  const anchor = await message('FRAGMENT').evaluate(node => {
    window.__anchorNode = node;
    return node.getBoundingClientRect().top - __quoteChat.scroller.getBoundingClientRect().top;
  });
  await quote('FRAGMENT').click(); let s = await state();
  check(s.refs.length === 1 && s.refs[0].text.includes('\nbeta gamma\n') && s.refs[0].label.includes('选中片段') && s.text === 'keep my draft', 'mouse fragment quote preserves existing draft');
  await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))));
  const after = await message('FRAGMENT').evaluate(node => ({
    y: node.getBoundingClientRect().top - __quoteChat.scroller.getBoundingClientRect().top,
    same: node === __anchorNode,
  }));
  check(after.same && Math.abs(after.y - anchor) <= 2, 'quoting retains the history message and viewport anchor', { anchor, after });
  await page.screenshot({ path: `${out}/chat-message-quote.png` });
  await remove(); check((await state()).refs.length === 0 && (await state()).text === 'keep my draft', 'quote removal preserves the draft');
  await page.evaluate(() => getSelection().removeAllRanges()); await quote('FULL-MESSAGE').click(); s = await state();
  check(s.refs[0].text.includes(full) && s.refs[0].label.includes('全文') && !s.refs[0].text.includes('最后回答'), 'no selection quotes original Markdown with an accurate historic source'); await remove();
  await page.evaluate(() => getSelection().removeAllRanges()); await quote('YOUR ORIGINAL').click();
  check((await state()).refs[0].text.includes('你的聊天消息（全文）'), 'user message quotes identify the user'); await remove();
  await selectText('Code intro', null, 'pre code'); await quote('Code intro').click();
  check((await state()).refs[0].text.includes('\nconst value = 1;\n  return value;\n'), 'multiline code selection keeps line breaks and relative indentation'); await remove();
  for (const boundary of ['toolbar', 'cross-message', 'other-pane']) {
    await message('Code intro').evaluate((node, boundary) => {
      const r = document.createRange();
      if (boundary === 'toolbar') { const head = node.querySelector('.sv-code-head'), code = node.querySelector('pre code'); r.setStart(head, 0); r.setEnd(code.firstChild, code.firstChild.length); }
      if (boundary === 'cross-message') { r.selectNodeContents(__quoteChat.list); }
      if (boundary === 'other-pane') { const outside = document.createElement('p'); outside.id = 'outside-quote'; outside.textContent = 'other pane selection'; document.body.append(outside); r.selectNodeContents(outside); }
      getSelection().removeAllRanges(); getSelection().addRange(r);
    }, boundary);
    await quote('Code intro').click(); s = await state();
    check(s.refs[0].label.includes('全文') && s.refs[0].text.includes('```js\nconst value = 1;'), `${boundary} selection falls back to the original message`); await remove();
  }
  await selectText('FRAGMENT', 'alpha beta');
  await quote('FRAGMENT').dispatchEvent('pointerdown', { button: 0, isPrimary: true, pointerType: 'touch', bubbles: true, cancelable: true });
  await page.evaluate(() => getSelection().removeAllRanges()); await quote('FRAGMENT').dispatchEvent('click', { detail: 1 });
  check((await state()).refs[0].text.includes('\nalpha beta\n'), 'touch pointer snapshots survive selection collapse before click'); await remove();
  await selectText('FRAGMENT', 'gamma delta');
  await quote('FRAGMENT').tap();
  check((await state()).refs[0].text.includes('\ngamma delta\n'), 'touch activation quotes the selected fragment'); await remove();
  await selectText('FRAGMENT', 'beta');
  await quote('FRAGMENT').dispatchEvent('pointerdown', { button: 0, isPrimary: true, pointerType: 'mouse', bubbles: true, cancelable: true });
  await page.evaluate(() => getSelection().removeAllRanges()); await quote('FRAGMENT').focus(); await page.keyboard.press('Enter');
  check((await state()).refs[0].label.includes('全文'), 'keyboard activation does not reuse an earlier pointer selection'); await remove();
  check(received().length === 0, 'quote actions never send to the CLI');
  await clear(); await input().fill('saved 中文 draft'); await page.evaluate(() => getSelection().removeAllRanges()); await quote(large).click();
  let saved = (await state()).saved; metrics.quoteBodyBytes = Buffer.byteLength(large); metrics.savedBytes = Buffer.byteLength(JSON.stringify(saved));
  check(saved?.refs.length === 1 && saved.refs[0].text.includes(large) && metrics.quoteBodyBytes === 12288 && metrics.savedBytes <= 20 << 10, 'real localStorage persists a 12 KiB Chinese quote with its refs and bounded preview', metrics);
  await page.reload(); await ready(); s = await state();
  check(s.text === saved.text && JSON.stringify(s.refs) === JSON.stringify(saved.refs), 'reload restores the actual localStorage text and complete refs');
  await page.evaluate(() => { window.__staleQuoteButton = __quoteChat.list.querySelector('.chat-quote'); });
  await switchSession('alternate-quote-session'); s = await state();
  await page.evaluate(() => __staleQuoteButton.click());
  check(s.text === '' && s.refs.length === 0 && (await state()).refs.length === 0, 'native session switch starts a clean draft and detached old actions cannot add quotes');
  await switchSession(native.session); s = await state();
  check(s.text === saved.text && JSON.stringify(s.refs) === JSON.stringify(saved.refs), 'returning to the native session restores its saved quote refs');
  await quote(rejected).scrollIntoViewIfNeeded(); saved = (await state()).saved;
  await quote(rejected).click(); s = await state();
  check(s.refs.length === 1 && s.text === saved.text && JSON.stringify(s.saved) === JSON.stringify(saved) && (await pane().locator('.chat-notice').textContent()).includes('20 KiB'), 'oversized quote is rejected without altering input, refs or persisted draft', { beforeAt: saved?.at, afterAt: s.saved?.at, beforeCaret: saved?.caret, afterCaret: s.saved?.caret, sameText: s.saved?.text === saved?.text, sameRefs: JSON.stringify(s.saved?.refs) === JSON.stringify(saved?.refs) });
  const oversized = '中'.repeat(4000);
  // Snapshot immediately before the edit: focus/select may legitimately save
  // a new caret first. The overflow input event itself must preserve it whole.
  saved = await input().evaluate((el, value) => {
    const c = __quoteChat, saved = JSON.parse(localStorage.getItem(c.draftStoreKey) || '{}')[c.draftID];
    el.value = value; el.setSelectionRange(value.length, value.length); el.dispatchEvent(new Event('input', { bubbles: true }));
    return saved;
  }, oversized);
  await page.waitForFunction(() => !__quoteChat.draftSaveTimer);
  s = await state();
  check(s.text === oversized && s.refs.length === 1 && !!s.warning && JSON.stringify(s.saved) === JSON.stringify(saved), 'oversized editing keeps current content and the last complete localStorage draft', { beforeAt: saved.at, afterAt: s.saved?.at, beforeCaret: saved.caret, afterCaret: s.saved?.caret });
  await page.evaluate(async () => { __quoteChat.notice.textContent = ''; await __quoteChat.poll(); });
  await pane().locator('.chat-file-input').setInputFiles({ name: 'quote-fixture.txt', mimeType: 'text/plain', buffer: Buffer.from('private quote fixture') });
  await until(() => page.evaluate(() => !__quoteChat.uploading && __quoteChat.attachments.length === 2), 'private attachment upload');
  check(!!(await state()).warning && (await pane().locator('.chat-notice').textContent()).includes('附件已就绪'), 'poll/read notices and a real upload success preserve the independent save warning');
  await pane().getByRole('button', { name: /^移除附件 / }).click();
  const queuePath = url => url.pathname === `/api/agents/${run}/queue`;
  let refused = 0;
  const refuse = async route => { if (route.request().method() !== 'POST') return route.continue(); refused++; await route.fulfill({ status: 403, json: { error: 'private quote refusal', notSent: true } }); };
  await page.route(queuePath, refuse); await pane().locator('.chat-send').click();
  await until(async () => (await state()).pending.some(p => p.failed), 'failed quote receipt'); s = await state();
  check(refused === 1 && s.text === oversized && s.refs.length === 1 && !!s.warning && JSON.stringify(s.saved) === JSON.stringify(saved), 'failed oversized send restores current quote content, warning and last complete stored entry');
  await page.unroute(queuePath, refuse);
  await input().fill('send this quote');
  await page.waitForFunction(() => !__quoteChat.draftSaveTimer);
  s = await state();
  check(!s.warning && s.saved.text === 'send this quote' && s.saved.refs.length === 1, 'shortening resumes complete draft saving and clears the warning');
  const expected = ['send this quote', s.refs[0].text].join('\n'), attempts = s.pending.length;
  await input().dispatchEvent('compositionstart'); await input().dispatchEvent('keydown', { key: 'Enter', code: 'Enter', isComposing: true, keyCode: 229 }); await input().dispatchEvent('compositionend');
  check((await state()).pending.length === attempts && received().length === 0 && (await state()).text === 'send this quote', 'IME Enter keeps the quote draft unsent');
  await pane().locator('.chat-send').click(); await until(() => received().includes(expected), 'explicit quote delivery to private CLI'); s = await state();
  check(received().filter(text => text === expected).length === 1 && s.text === '' && s.refs.length === 0 && !s.saved && !s.warning, 'explicit successful send delivers the exact quote once and clears persistent draft and warning');
  await clear(); await input().fill('clear this draft'); await page.evaluate(() => getSelection().removeAllRanges()); await quote('FRAGMENT').click(); await input().fill(oversized.repeat(2));
  await page.waitForFunction(() => !__quoteChat.draftSaveTimer);
  check(!!(await state()).warning, 'clear fixture starts with an oversized quote draft'); await clear(); s = await state();
  check(!s.saved && !s.warning && !s.refs.length && !s.text, 'clearing removes the old persisted quote and save warning');
  await input().fill('old asynchronous draft'); await quote('FRAGMENT').click();
  let held, queued = 0;
  const hold = async route => { if (route.request().method() !== 'POST') return route.continue(); queued++; held = route; };
  await page.route(queuePath, hold); await pane().locator('.chat-send').click(); await until(() => queued === 1, 'held private quote send');
  await switchSession('late-quote-session'); await held.fulfill({ status: 409, json: { error: 'native session changed', notSent: true } });
  await until(async () => (await state()).pending.at(-1)?.failed, 'late send failure'); s = await state();
  check(s.session === 'late-quote-session' && s.text === '' && s.refs.length === 0 && !s.saved, 'a late send failure cannot restore stale quote refs into a new native session');
  await page.unroute(queuePath, hold);
  check(errors.length === 0, 'no browser page errors', errors);
} catch (error) { failure = error.stack || String(error); console.error(failure); }
finally {
  try { await dispose(); } catch (error) { failure ||= error.stack || String(error); }
  const resources = await finishResources();
  const passed = !failure && checks.every(it => it.passed) && !errors.length && !resources.errors.length;
  fs.writeFileSync(`${out}/result.json`, JSON.stringify({ engine, binary: bin, method: 'private real daemon, native JSONL and fake CLI; browser Selection/localStorage plus bounded route failures', checks, errors, metrics, resources, failure, passed }, null, 2));
  if (!passed) process.exitCode = 1;
}
