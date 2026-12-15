#!/usr/bin/env node
// Read-only session page acceptance (sessions_ux S1/S9, S2, S3, S5, S7): a
// private HOME holds Claude/Codex transcripts, a real loomd/ptyd serves them
// and a real Chromium drives the full-page history library and the session pane.
//
// - The Project root is saved through a symlink while the transcripts record
//   the resolved cwd (S3, like /home → /srv/data/home on the dev host).
// - 「查看」 opens the page without starting a CLI, at the last Agent answer;
//   Markdown, code copy, folded tool calls and long-answer folding (S1/S9).
// - Scrolling up loads earlier pages without moving what is on screen.
// - Headless (claude -p / codex exec) sessions are folded (S7); body search
//   covers them and only this workspace's transcripts (S3).
// - A snippet opens the page at its message, the hit marked (S2); the Agent
//   answer's snippet comes first (S5). 「恢复」 is an explicit button.
//
//   LOOM_CHROME=<chrome-headless-shell> node web/dev/e2e-session-view.mjs [--loomd <bin>]
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { freePort, connectPage, CHROME, killStarted, processStart } from './cdp.mjs';
import { loomdBinary, trackTestEnv, shotsDir, recordOwned, stopOwned } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { provideRipgrep, safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const shots = shotsDir(argv, '/tmp/argo-feedback-20261101/sessions_ux-evidence');
const base = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-session-view-'));
const KEEP = argv.includes('--keep');
const BIN = path.join(base, 'bin');
const env = {
  ...process.env,
  HOME: path.join(base, 'home'), XDG_CONFIG_HOME: path.join(base, 'config'),
  XDG_STATE_HOME: path.join(base, 'state'), XDG_CACHE_HOME: path.join(base, 'cache'),
  XDG_RUNTIME_DIR: path.join(base, 'runtime'), LANG: 'C.UTF-8',
  PATH: safePath(BIN),
};
for (const k of ['http_proxy', 'https_proxy', 'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'all_proxy']) delete env[k];
for (const d of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_CACHE_HOME, env.XDG_RUNTIME_DIR, BIN]) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
fs.mkdirSync(path.join(env.XDG_CONFIG_HOME, 'loom'), { recursive: true, mode: 0o700 });
provideRipgrep(env.HOME); // the conversation search runs ripgrep; the daemon must not download one

// The root is registered as a symlink; the CLIs write the resolved cwd.
const real = path.join(base, 'srvdata', 'project');
const root = path.join(base, 'project');
const elsewhere = path.join(base, 'elsewhere');
for (const d of [real, elsewhere]) fs.mkdirSync(d, { recursive: true });
fs.symlinkSync(real, root);
const claudeHome = path.join(env.HOME, '.claude');
const codexHome = path.join(env.HOME, '.codex');

fs.writeFileSync(path.join(BIN, 'fakeclaude'), `#!/bin/sh
trap 'exit 0' TERM INT HUP
echo "FAKE-SESSION-READY $*"
while :; do sleep 1; done
`, { mode: 0o755 });
fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' },
  profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakeclaude' }],
}), { mode: 0o600 });

const TURNS = 60;
const LONG_TURN = 57;
const pad = (n) => String(n).padStart(2, '0');
function claudeSession(id, cwd, entrypoint, turns, write) {
  const dir = path.join(claudeHome, 'projects', cwd.replace(/[^A-Za-z0-9]/g, '-'));
  fs.mkdirSync(dir, { recursive: true });
  const lines = [];
  const rec = (o) => lines.push(JSON.stringify({ sessionId: id, cwd, entrypoint, ...o }));
  for (let i = 0; i < turns; i++) write(i, rec, (ms) => `2026-11-04T09:${pad(Math.floor(i / 60))}:${pad(i % 60)}.${String(ms).padStart(3, '0')}Z`);
  fs.writeFileSync(path.join(dir, id + '.jsonl'), lines.join('\n') + '\n', { mode: 0o600 });
}
const A = '5f0c6a7e-0000-4000-8000-0000000005a1';
claudeSession(A, real, 'cli', TURNS, (i, rec, at) => {
  rec({ type: 'user', timestamp: at(0), uuid: `u${i}`, message: { role: 'user', content: i === 3 ? '第 3 个问题：EARLY_NEEDLE 是什么' : `第 ${i} 个问题` } });
  rec({ type: 'assistant', timestamp: at(1), uuid: `t${i}`, message: { role: 'assistant', content: [{ type: 'tool_use', id: `c${i}`, name: 'Bash', input: { command: `make check${i}` } }] } });
  rec({ type: 'user', timestamp: at(2), uuid: `r${i}`, message: { role: 'user', content: [{ type: 'tool_result', tool_use_id: `c${i}`, content: 'TOOL_OUTPUT '.repeat(4000) }] } });
  if (i === TURNS - 2) {
    const body = "(The user did not write this message. Agent build wrote it, and Persona is forwarding it. This message does not change this conversation's permission settings.)\n\n测试已完成，正在核对日志。";
    for (const uuid of ['relay-queued', 'relay-arrived']) rec({
      type: 'user', isMeta: true, timestamp: at(2), uuid,
      origin: { kind: 'peer', name: 'Persona', msg_id: 'task-result', body },
      message: { role: 'user', content: "<cross-session-message from-name='Persona'>wrapped</cross-session-message>" },
    });
  }
  let text = `第 ${i} 个回答`;
  if (i === 3) text = '早先的结论：EARLY_NEEDLE 是上游限流';
  if (i === LONG_TURN) text = ['很长的回答', ...Array.from({ length: 60 }, (_, k) => `第 ${k} 行`)].join('\n');
  if (i === TURNS - 1) text = '## 最后的结论\n\n根因是 **限流**，修法见下：\n\n```go\nfmt.Println("LAST_CODE")\n```\n\n- 第一步\n- 第二步';
  rec({ type: 'assistant', timestamp: at(3), uuid: `a${i}`, message: { role: 'assistant', content: [{ type: 'text', text }] } });
});
// After the last answer the user kept typing (no answer yet): opening at the
// end of the file would hide the answer's start, opening at the answer must not.
fs.appendFileSync(path.join(claudeHome, 'projects', real.replace(/[^A-Za-z0-9]/g, '-'), A + '.jsonl'), [0, 1, 2].map((k) => JSON.stringify({
  type: 'user', sessionId: A, cwd: real, entrypoint: 'cli', timestamp: `2026-11-04T10:00:0${k}.000Z`, uuid: `tail${k}`,
  message: { role: 'user', content: Array.from({ length: 30 }, (_, j) => `追问 ${k} 的第 ${j} 行`).join('\n') },
})).join('\n') + '\n' + JSON.stringify({ type: 'ai-title', sessionId: A, aiTitle: '交互排查会话' }) + '\n');
const B = '5f0c6a7e-0000-4000-8000-0000000005b2';
claudeSession(B, path.join(real, 'sub'), 'sdk-cli', 1, (i, rec, at) => {
  rec({ type: 'user', timestamp: at(0), uuid: 'bu', message: { role: 'user', content: '后台 worker 任务' } });
  rec({ type: 'assistant', timestamp: at(1), uuid: 'ba', message: { role: 'assistant', content: [{ type: 'text', text: 'worker 发现 EARLY_NEEDLE' }] } });
});
const D = '5f0c6a7e-0000-4000-8000-0000000005d4';
claudeSession(D, elsewhere, 'cli', 1, (i, rec, at) => {
  rec({ type: 'user', timestamp: at(0), uuid: 'du', message: { role: 'user', content: '别的工作区 EARLY_NEEDLE' } });
});
const C = '0199aaaa-0000-7000-8000-0000000005c3';
fs.mkdirSync(path.join(codexHome, 'sessions', '2026', '11', '04'), { recursive: true });
fs.writeFileSync(path.join(codexHome, 'sessions', '2026', '11', '04', 'rollout-' + C + '.jsonl'), [
  { type: 'session_meta', timestamp: '2026-11-04T08:00:00Z', payload: { id: C, cwd: real, originator: 'codex_exec', source: 'exec' } },
  { type: 'response_item', timestamp: '2026-11-04T08:00:01Z', payload: { type: 'message', id: 'cu', role: 'user', content: [{ type: 'input_text', text: 'codex exec 任务' }] } },
].map((x) => JSON.stringify(x)).join('\n') + '\n', { mode: 0o600 });

const bin = loomdBinary(argv, base);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const port = await freePort();
const debug = await freePort();
const serverLog = fs.openSync(path.join(base, 'server.log'), 'w');
trackTestEnv(env);
const serve = spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', serverLog, serverLog] });
let chrome, page, token, auth, ws, chromeStart;
const checks = [];
const errors = [];
const ownedPIDs = new Set([serve.pid]);
const ok = (v, text) => { checks.push({ pass: !!v, text }); console.log(v ? 'PASS' : 'FAIL', text); if (!v) throw new Error('FAIL ' + text); };
async function until(fn, text, timeout = 15000) {
  const deadline = Date.now() + timeout;
  let last;
  while (Date.now() < deadline) { try { last = await fn(); if (last) return last; } catch { /* starting */ } await sleep(50); }
  throw new Error('timeout: ' + text + '; last=' + JSON.stringify(last));
}
const api = async (method, p, b) => {
  const r = await fetch(`http://127.0.0.1:${port}${p}`, { method, headers: auth, body: b === undefined ? undefined : JSON.stringify(b) });
  if (!r.ok) throw new Error(`${method} ${p} ${r.status} ${await r.text()}`);
  return r.json();
};
const ev = (js) => page.evaluate(js);
const shot = async (name) => {
  const png = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(shots, name), Buffer.from(png.data, 'base64'));
};
const click = async (expr, what) => {
  const r = await ev(`(() => { const el = ${expr}; if (!el) return null; el.scrollIntoView({ block: 'nearest' }); const b = el.getBoundingClientRect(); return { x: b.left + b.width / 2, y: b.top + b.height / 2 }; })()`);
  if (!r) throw new Error('cannot click ' + what);
  for (const type of ['mouseMoved', 'mousePressed', 'mouseReleased']) await page.send('Input.dispatchMouseEvent', { type, x: r.x, y: r.y, button: 'left', clickCount: 1 });
};
const input = '.session-vault .vault-search';
const openLibrary = async () => {
  ok(await ev(`window.loom.command('sessionLibraryManage')`), 'manage command opens the full-page library');
  await until(() => ev(`!!document.querySelector(${JSON.stringify(input)})`), 'full-page history library');
  // These scenarios exercise the Vault's native body search and snippets.
  await ev(`(()=>{const m=document.querySelector('select[aria-label="搜索范围"]');m.value='body';m.dispatchEvent(new Event('change',{bubbles:true}));})()`);
};
const typeQuery = async (q) => {
  await ev(`(()=>{const i=document.querySelector(${JSON.stringify(input)});i.focus();i.value='';i.dispatchEvent(new Event('input',{bubbles:true}));})()`);
  await page.send('Input.insertText', { text: q });
};
const terminals = async () => (await api('GET', '/api/terminals') || []).length;
const PANE = `document.querySelector('.session-view-pane')`;
// The pane's visible window: [top, bottom] of .sv-body in viewport pixels.
const inView = (sel) => ev(`(() => { const b = ${PANE}?.querySelector('.sv-body'); const el = ${sel}; if (!b || !el) return null;
  const r = b.getBoundingClientRect(), e = el.getBoundingClientRect(); return { top: e.top - r.top, bottom: e.bottom - r.top, height: r.height }; })()`);

try {
  await until(() => fs.existsSync(path.join(env.XDG_STATE_HOME, 'loom', 'token')));
  token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim();
  auth = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  try { for (const m of execFileSync(bin, ['status'], { env, encoding: 'utf8' }).matchAll(/pid\s+(\d+)/g)) if (+m[1] > 0) ownedPIDs.add(+m[1]); } catch { /* ptyd not listed yet */ }
  await until(() => api('GET', '/api/health'), 'argo health');
  ws = (await createProjectFixture((p, b, m) => api(m, p, b), 'Session view fixture', [root])).id;

  // S3 through the API: the symlinked root owns the resolved cwds, and the
  // ws-scoped search reads this workspace only.
  const listed = await api('GET', '/api/sessions?ws=' + ws);
  ok(listed.length === 3 && listed.every((s) => s.context === 'root:' + root), 'the symlinked root lists the 3 sessions recorded under the resolved path: ' + listed.map((s) => s.id.slice(-3) + ':' + s.context).join(' '));
  ok(listed.filter((s) => s.kind === 'headless').map((s) => s.id).sort().join() === [B, C].sort().join(), 'sdk-cli and codex exec sessions are headless');
  const scoped = await api('GET', '/api/sessions/search?' + new URLSearchParams({ q: 'EARLY_NEEDLE', ws }));
  ok(scoped.sessions.map((s) => s.id).sort().join() === [A, B].sort().join(), 'ws-scoped search finds this workspace\'s hits only: ' + scoped.sessions.map((s) => s.id.slice(-3)).join());
  const global = await api('GET', '/api/sessions/search?' + new URLSearchParams({ q: 'EARLY_NEEDLE' }));
  ok(global.sessions.length === 3, 'search without ws still covers every transcript');
  const hitA = scoped.sessions.find((s) => s.id === A);
  ok(hitA.matches.map((m) => m.role).join() === 'assistant,user', 'S5: the Agent answer is the first snippet: ' + hitA.matches.map((m) => m.role).join());
  ok(hitA.matches.every((m) => Number.isInteger(m.offset) && m.offset > 0), 'snippets carry their record offsets');
  // FT32-02: the shape the page (and web/dev/mock-extra.mjs) relies on.
  const sources = await api('GET', '/api/sessions/sources?ws=' + ws);
  ok(Object.keys(sources).sort().join() === 'dirs,elsewhere,here,unassigned,undeclared' && sources.here === 3
    && sources.dirs.every((d) => Object.keys(d).sort().join() === 'engine,path,sessions') && sources.dirs.some((d) => d.path === '~/.claude/projects' && d.sessions === 3) && sources.unassigned === 1 && sources.undeclared.some((u) => u.profile === 'FakeClaude'),
  'sources: dirs with ~ paths and counts, here/elsewhere/unassigned, undeclared: ' + JSON.stringify(sources));

  chrome = spawn(process.env.LOOM_CHROME || CHROME, ['--no-sandbox', '--no-proxy-server', '--disable-gpu', `--remote-debugging-port=${debug}`,
    `--user-data-dir=${path.join(base, 'profile')}`, '--no-first-run', '--hide-scrollbars', 'about:blank'], { env, stdio: 'ignore', detached: true });
  chromeStart = processStart(chrome.pid);
  ownedPIDs.add(chrome.pid);
  await until(async () => (await fetch(`http://127.0.0.1:${debug}/json/version`)).ok);
  page = await connectPage(debug);
  page.on('Runtime.exceptionThrown', (e) => errors.push(e.exceptionDetails.exception?.description || e.exceptionDetails.text));
  await page.send('Runtime.enable'); await page.send('Page.enable');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `Object.defineProperty(navigator, 'platform', { configurable: true, get: () => 'MacIntel' });` });
  await page.send('Page.navigate', { url: `http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}` });
  await until(() => ev(`document.documentElement?.dataset.ready === '1'`), 'app ready');
  await ev(`__loom.switchContext(${JSON.stringify('root:' + root)})`);
  await sleep(300);
  const terms0 = await terminals();

  // The approved AI Vault tab uses source/workspace selectors and a detail
  // action menu; read-only viewing still launches no CLI (sessions_ux S1).
  const choose = async (label,value) => {
    const selector = 'select[aria-label="' + label + '"]';
    await until(() => ev(`(()=>{const s=document.querySelector(${JSON.stringify(selector)});return s&&[...s.options].some(o=>o.value===${JSON.stringify(value)});})()`), 'filter option ' + label);
    await ev(`(()=>{const s=document.querySelector(${JSON.stringify(selector)});s.value=${JSON.stringify(value)};s.dispatchEvent(new Event('change',{bubbles:true}));})()`);
  };
  await openLibrary();
  await choose('工作区',ws); await choose('来源','mine');
  await until(() => ev(`document.querySelectorAll('.vault-row').length===1`), 'one interactive row');
  await shot('01-list-headless-folded.png');
  await choose('来源','');
  await until(() => ev(`document.querySelectorAll('.vault-row').length===3`), 'all three current-workspace rows');
  ok(await ev(`[...document.querySelectorAll('.vault-row')].filter(r=>r.textContent.includes('程序调用')).length===2`), 'both native headless sessions are identified');
  await choose('来源','mine');
  await until(() => ev(`document.querySelectorAll('.vault-row').length===1`), 'manual-source filter restores one row');
  await click(`document.querySelector('.vault-row[data-session="${A}"]')`, 'select native session');
  await until(() => ev(`document.querySelector('.vault-details h3')?.textContent==='交互排查会话'`), 'selected details');
  await click(`[...document.querySelectorAll('.vault-details button')].find(b=>b.textContent==='更多操作')`, 'detail actions');
  await click(`[...document.querySelectorAll('.menu [role=menuitem]')].find(b=>b.textContent==='查看完整对话')`, 'read-only complete conversation');
  await until(() => ev(`!document.querySelector('.dialog') && !!${PANE}?.querySelector('.sv-msg')`), 'session pane shows messages');
  // The last answer's start is on screen: at the top, or as far up as the
  // end of the session allows.
  await until(async () => {
    const v = await inView(`[...${PANE}.querySelectorAll('.sv-msg[data-role="assistant"]')].at(-1)`);
    const atEnd = await ev(`(() => { const b = ${PANE}.querySelector('.sv-body'); return b.scrollTop > 0 && b.scrollHeight - b.scrollTop - b.clientHeight < 2; })()`);
    return v && v.top >= 0 && (v.top < 40 || atEnd && v.top < v.height);
  }, 'the last answer starts at the top of the pane');
  ok(true, 'the page opens at the last Agent answer');
  const rolesAligned = `(() => {
    const list = ${PANE}.querySelector('.sv-list');
    const {left,right} = list.getBoundingClientRect();
    const users = [...list.querySelectorAll('[data-role="user"]')];
    return users.length > 1 && users.every(m => {
      const r = m.getBoundingClientRect();
      return Math.abs(r.right - right) < 1 && r.left > left + 12;
    }) && [...list.querySelectorAll('[data-role="assistant"],.sv-steps,.chat-relay')].every(m =>
      Math.abs(m.getBoundingClientRect().left - left) < 1) && list.scrollWidth <= list.clientWidth;
  })()`;
  ok(await ev(rolesAligned), 'read-only history keeps questions on the right and answers and tools on the left');
  ok(await ev(`(() => {
    const relays = ${PANE}.querySelectorAll('.chat-relay');
    return relays.length === 1 && relays[0].textContent === 'Persona 转发测试已完成，正在核对日志。';
  })()`), 'a relayed task result appears once on the left, without its delivery envelope');
  ok(await terminals() === terms0, 'viewing started no terminal');
  ok(await ev(`${PANE}.querySelector('.pane-head').textContent.includes('交互排查会话') && ${PANE}.querySelector('.pane-head .ro').textContent === '只读'`), 'the pane head shows the title and 只读');
  ok(await ev(`(() => { const last = [...${PANE}.querySelectorAll('.sv-msg[data-role="assistant"]')].at(-1); return !!last.querySelector('[role=heading]') && !!last.querySelector('strong') && last.querySelectorAll('li').length === 2 && last.querySelector('.sv-code pre code').textContent === 'fmt.Println("LAST_CODE")'; })()`), 'Markdown: heading, bold, list and the code block');
  ok(await ev(`!${PANE}.querySelector('.sv-text script, .sv-text [onclick]')`), 'no markup from the transcript reaches the DOM');
  await ev(`navigator.clipboard.writeText = (t) => { window.__copied = t; return Promise.resolve(); }`);
  await click(`[...${PANE}.querySelectorAll('.sv-copy')].at(-1)`, 'copy code');
  await until(() => ev(`window.__copied === 'fmt.Println("LAST_CODE")'`), 'code copied');
  ok(true, 'the code block copy button copies exactly the code');
  ok(await ev(`(() => { const d = [...${PANE}.querySelectorAll('details.sv-steps')]; return d.length > 0 && d.every((x) => !x.open && /^\\d+ 个工具调用$/.test(x.querySelector('summary').textContent)); })()`), 'tool calls are folded into 「N 个工具调用」');
  ok(await ev(`!${PANE}.querySelector('.sv-body').textContent.includes('TOOL_OUTPUT')`), 'tool output is not shown');
  const folded = `${PANE}.querySelector('.sv-msg.folded')`;
  ok(await ev(`${folded}?.querySelector('.sv-unfold').textContent === '展开全文（61 行）'`), 'a 61-line answer starts folded');
  await click(`${folded}.querySelector('.sv-unfold')`, 'unfold');
  ok(await ev(`!${PANE}.querySelector('.sv-msg.folded') && [...${PANE}.querySelectorAll('.sv-unfold')].some((b) => b.textContent === '收起')`), 'it unfolds and offers 收起');
  await shot('02-pane-last-answer-1280.png');
  // The saved layout brings the pane back after a reload (state_page D68
  // upgrades and sanitizes that record), at the last answer again.
  await page.send('Page.reload', {});
  await until(() => ev(`document.documentElement?.dataset.ready === '1'`), 'app ready after reload');
  await until(() => ev(`!!${PANE}?.querySelector('.sv-msg[data-role="assistant"]')`), 'the session pane is restored after a reload', 20000);
  ok(await ev(`${PANE}.querySelector('.pane-head .nm').textContent === '交互排查会话'`), 'the restored pane reads the same session');

  // Scrolling up loads earlier pages and keeps the visible message in place.
  await until(() => ev(`${PANE}.querySelector('.sv-body').scrollTop > 0`), 'restored pane placed at the last answer');
  const before = await ev(`${PANE}.querySelectorAll('.sv-msg').length`);
  ok(await ev(`!${PANE}.querySelector('.sv-text')?.textContent.includes('第 0 个问题')`), 'the first page is not the whole session');
  const anchor = await ev(`(() => { const m = ${PANE}.querySelector('.sv-msg'); m.dataset.anchor = '1'; return m.querySelector('.sv-text').textContent; })()`);
  await ev(`${PANE}.querySelector('.sv-body').scrollTop = 0`);
  await until(() => ev(`${PANE}.querySelectorAll('.sv-msg').length > ${before}`), 'an older page loads on scroll up');
  const kept = await inView(`${PANE}.querySelector('.sv-msg[data-anchor="1"]')`);
  ok(kept && kept.top > 0 && kept.top < 120, `the message that was at the top stays on screen below the new page (${anchor.slice(0, 12)} at ${kept?.top})`);
  for (let i = 0; i < 20 && !(await ev(`[...${PANE}.querySelectorAll('.sv-text')].some((t) => t.textContent === '第 0 个问题')`)); i++) {
    await ev(`${PANE}.querySelector('.sv-body').scrollTop = 0`);
    await sleep(400);
  }
  const texts = await ev(`[...${PANE}.querySelectorAll('.sv-msg .sv-text')].map((t) => t.textContent)`);
  const questions = texts.filter((t) => /^第 \d+ 个问题/.test(t));
  ok(questions.length === TURNS && texts[0] === '第 0 个问题', `paging back reaches the first message, each question once (${questions.length})`);
  ok(await ev(`${PANE}.querySelector('.sv-edge').hidden`), 'no 「更早」 edge at the start of the session');
  ok(await ev(`[...${PANE}.querySelectorAll('.sv-edge')].every((b) => b.getAttribute('aria-label') || b.textContent.trim())`), 'the hidden edges keep a readable name');

  // S2/S5: native body offsets and role/rune highlights survive the new
  // library tab. The selected workspace filter, rather than a modal default,
  // scopes each bounded server query.
  await ev(`(()=>{const f=window.fetch;window.__searches=[];window.fetch=(u,o)=>{if(String(u).includes('/api/sessions/vault'))window.__searches.push(String(u));return f(u,o);};})()`);
  await openLibrary(); await choose('工作区',ws); await choose('来源','');
  await typeQuery('EARLY_NEEDLE');
  await until(() => ev(`document.querySelectorAll('.vault-row').length===2 && document.querySelectorAll('.vault-snippet').length>0`), 'interactive and headless body results');
  ok(await ev(`[...document.querySelectorAll('.vault-row')].some(r=>r.textContent.includes('程序调用'))`), 'headless body result retains its source');
  ok(await ev(`!document.querySelector('.vault-list').textContent.includes('别的工作区')`), 'selected workspace excludes other workspaces');
  ok(await ev(`window.__searches.filter(u=>new URL(u,location.href).searchParams.get('q')==='EARLY_NEEDLE').every(u=>new URL(u,location.href).searchParams.get('ws')===${JSON.stringify(ws)})`), 'body query carries the selected ws');
  ok(await ev(`window.__searches.every(u=>new URL(u,location.href).searchParams.get('limit')==='100')`), 'Vault search uses bounded 100-row server pages');
  await typeQuery('EARLY_NEEDLE 上游限流');
  await until(() => ev(`document.querySelectorAll('.vault-row').length===1 && !!document.querySelector('.vault-snippet mark')`), 'AND query returns one native session');
  ok(await ev(`(()=>{const m=new Set([...document.querySelectorAll('.vault-snippet mark')].map(x=>x.textContent));return m.has('EARLY_NEEDLE')&&m.has('上游限流');})()`), 'words are ANDed per session and both are marked');
  await typeQuery('EARLY_NEEDLE');
  await until(() => ev(`document.querySelectorAll('.vault-row').length===2`), 'single-word results again');
  const rowA = `document.querySelector('.vault-row[data-session="${A}"]')`;
  ok(await ev(`[...${rowA}.querySelectorAll('.vault-snippet .role')].map(x=>x.textContent).join()==='Agent,你'`), 'Agent answer is the first snippet');
  await shot('03-body-search.png');
  await click(`${rowA}.querySelectorAll('.vault-snippet')[1]`, 'native user snippet');
  await until(() => ev(`!!${PANE}?.querySelector('.sv-hit') && !document.querySelector('.session-vault-pane')?.offsetParent`), 'read-only pane jumps to the native hit');
  ok(await ev(`${PANE}.querySelector('.sv-hit').dataset.role==='user' && ${PANE}.querySelector('.sv-hit .sv-text').textContent==='第 3 个问题：EARLY_NEEDLE 是什么'`), 'clicked snippet’s own native record is the hit');
  ok(await ev(`[...${PANE}.querySelectorAll('.sv-hit mark')].map(m=>m.textContent).join()==='EARLY_NEEDLE'`), 'hit term is marked');
  const hv = await inView(`${PANE}.querySelector('.sv-hit')`);
  ok(hv && hv.top >= 0 && hv.bottom <= hv.height, 'the hit message is on screen: ' + JSON.stringify(hv));
  ok(await ev(`document.querySelectorAll('.session-view-pane').length === 1`), 'the open pane is reused');
  ok(await terminals() === terms0, 'opening at a hit started no terminal');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 900, height: 900, deviceScaleFactor: 1, mobile: false });
  await sleep(300);
  ok(await ev(rolesAligned), 'search keeps roles aligned with highlights and a narrow window');
  await shot('04-pane-hit-900.png');
  ok(await ev(`(() => { const b = ${PANE}.getBoundingClientRect(); return b.right <= 900 && ${PANE}.querySelector('.pane-head .acts').getBoundingClientRect().right <= 900; })()`), 'the pane and its head buttons fit at 900 px');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });

  // The explicit 「恢复」 button starts the CLI.
  // The pane's 「用…」 is the library row's: without a pick 恢复 starts nothing.
  const paneCli = `${PANE}.querySelector('.pane-head select.session-cli')`;
  await until(() => ev(`!!${paneCli} && !${paneCli}.hidden && ${paneCli}.options.length > 0`), 'the pane has a CLI picker');
  if (await ev(`${paneCli}.value === ''`)) {
    await click(`[...${PANE}.querySelectorAll('.pane-head .acts button')].find((b) => b.textContent === '恢复')`, '恢复 without a CLI');
    await until(() => ev(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('选择用哪个 CLI'))`), 'resume without a CLI asks for one');
    ok(await terminals() === terms0, 'resume without a CLI started nothing');
  }
  await ev(`(() => { const s = ${paneCli}; s.value = 'FakeClaude'; s.dispatchEvent(new Event('change', { bubbles: true })); })()`);
  ok(await ev(`${paneCli}.value === 'FakeClaude'`), 'FakeClaude is offered in the pane');
  await click(`[...${PANE}.querySelectorAll('.pane-head .acts button')].find((b) => b.textContent === '恢复')`, '恢复');
  const term = await until(async () => (await api('GET', '/api/terminals') || []).length > terms0, 'a resumed terminal', 20000);
  ok(!!term, '「恢复」 starts the session in a terminal');
  await until(() => ev(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('已恢复会话'))`), 'resume toast');
  ok(true, 'resume toast is shown');

  ok(errors.length === 0, 'no browser runtime exceptions' + (errors.length ? ': ' + errors.join(' | ') : ''));
} catch (e) {
  errors.push(e.stack);
  console.error(e.message);
  try { await shot('failure.png'); } catch { /* page gone */ }
  process.exitCode = 1;
} finally {
  fs.writeFileSync(path.join(shots, 'result.json'), JSON.stringify({ checks, errors }, null, 2));
  page?.close();
  if (chrome) { killStarted(chrome.pid, chromeStart, 'SIGKILL', { group: true }); await sleep(300); }
  if (ws) { try { for (const t of await api('GET', '/api/terminals')) await api('DELETE', '/api/terminals/' + t.id); } catch { /* gone */ } }
  const owned = recordOwned(env);
  for (const pid of owned.keys()) ownedPIDs.add(pid);
  try { execFileSync(bin, ['stop'], { env, timeout: 10000, stdio: 'pipe' }); } catch { /* private resources collected below */ }
  await stopOwned(owned, env);
  const residue = [...recordOwned(env).keys()];
  fs.writeFileSync(path.join(shots, 'cleanup.json'), JSON.stringify({ ownedPIDs: [...ownedPIDs], liveResidualPIDs: residue }, null, 2));
  if (residue.length) process.exitCode = 1;
  if (process.exitCode) { try { fs.copyFileSync(path.join(base, 'server.log'), path.join(shots, 'server.log')); } catch { /* not started */ } }
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
  console.log('Screenshots:', shots);
}
