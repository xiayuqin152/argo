#!/usr/bin/env node
// Real history full-text search acceptance (docs/api.md v1.38): a private
// HOME holds Claude and Codex transcript fixtures, a real loomd/ptyd serves
// them, and a real Chromium drives the history panel and full-page library.
// Covers the command palette entry, Chinese and English body matches, rune-correct highlighting,
// exclusion of tool results/thinking, a decoy miss, and resuming the found
// session into a fake Agent terminal; FT89-02: a resume command pasted into a
// fresh Agent's composer. Saves screenshots at 1280 and 900 px.
//
//   LOOM_CHROME=<chrome-headless-shell> node web/dev/e2e-session-search.mjs
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { freePort, connectPage, CHROME, killStarted, processStart } from './cdp.mjs';
import { hookRelayShell, loomdBinary, recordOwned, sendAgentHookSync, stopOwned, trackTestEnv, shotsDir } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { provideRipgrep, safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const shots = shotsDir(argv, '/tmp/argo-feedback-20261101/session_search-evidence');
// A fresh directory per run: a PID-named one is reused when PIDs repeat (a
// sandbox starts every run at the same PID) and the new daemon reads the last
// run's state.
const base = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-session-search-'));
const KEEP = process.argv.includes('--keep');
const BIN = path.join(base, 'bin');
const env = {
  ...process.env,
  HOME: path.join(base, 'home'), XDG_CONFIG_HOME: path.join(base, 'config'),
  XDG_STATE_HOME: path.join(base, 'state'), XDG_CACHE_HOME: path.join(base, 'cache'),
  XDG_RUNTIME_DIR: path.join(base, 'runtime'), LANG: 'C.UTF-8',
  PATH: safePath(BIN),
};
for (const k of ['http_proxy', 'https_proxy', 'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'all_proxy']) delete env[k];
for (const k of ['HOME', 'XDG_CONFIG_HOME', 'XDG_STATE_HOME', 'XDG_CACHE_HOME', 'XDG_RUNTIME_DIR', BIN]) fs.mkdirSync(k.startsWith('/') ? k : env[k], { recursive: true, mode: 0o700 });
provideRipgrep(env.HOME); // the conversation search runs ripgrep; the daemon must not download one
fs.mkdirSync(path.join(env.XDG_CONFIG_HOME, 'loom'), { recursive: true, mode: 0o700 });

const claudeHome = path.join(env.HOME, '.claude');
const codexHome = path.join(env.HOME, '.codex');
const root = path.join(base, 'project');
for (const d of [root, path.join(claudeHome, 'projects', '-argo-session-search-project'),
  path.join(codexHome, 'sessions', '2026', '11', '02')]) fs.mkdirSync(d, { recursive: true });

// A fake Agent CLI: the resume flow must start an Agent terminal without a
// real model. It ignores the native arguments and stays alive like a CLI.
const bin = loomdBinary(argv, base);
fs.writeFileSync(path.join(BIN, 'fakeclaude'), `#!/bin/sh
trap 'exit 0' TERM INT HUP
${hookRelayShell(bin)}
echo "FAKE-SESSION-READY $*"
while :; do sleep 0.1; done
`, { mode: 0o755 });
fs.writeFileSync(path.join(BIN, 'fakecodex'), `#!/bin/sh
trap 'exit 0' TERM INT HUP
echo "FAKE-SESSION-READY $*"
while :; do sleep 0.1; done
`, { mode: 0o755 });
// A second Codex CLI too: a Codex session no Loom run owns has no default
// CLI either, so FT89-02's line asks which one.
fs.writeFileSync(path.join(BIN, 'fakecodex2'), fs.readFileSync(path.join(BIN, 'fakecodex')), { mode: 0o755 });
// A second claude CLI (a wrapper's stand-in): with two, a session no Loom run
// owns has no default CLI, whatever else the PATH holds (cli_gaps 缺口 1).
fs.writeFileSync(path.join(BIN, 'fakeclaude2'), `#!/bin/sh
trap 'exit 0' TERM INT HUP
echo "FAKE2-SESSION-READY $*"
while :; do sleep 0.1; done
`, { mode: 0o755 });
fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' },
  profiles: [{ name: 'FakeClaude', engine: 'claude', command: 'fakeclaude' }, { name: 'FakeClaude2', engine: 'claude', command: 'fakeclaude2' },
    { name: 'FakeCodex', engine: 'codex', command: 'fakecodex' }, { name: 'FakeCodex2', engine: 'codex', command: 'fakecodex2' }],
}), { mode: 0o600 });

const sid = '5f0c6a7e-0000-4000-8000-000000000301';
const claudeFile = path.join(claudeHome, 'projects', '-argo-session-search-project', sid + '.jsonl');
fs.writeFileSync(claudeFile, [
  { type: 'user', sessionId: sid, cwd: root, timestamp: '2026-11-02T09:00:00Z', uuid: 'u1',
    message: { role: 'user', content: '请查一下 429 的限流根因 SESSION_BODY_NEEDLE' } },
  { type: 'assistant', sessionId: sid, cwd: root, timestamp: '2026-11-02T09:00:05Z', uuid: 'a1',
    message: { role: 'assistant', content: [
      { type: 'thinking', thinking: 'THINK_SECRET_42 限流根因的思考过程' },
      { type: 'text', text: '已经定位：限流根因是上游 429，SESSION_BODY_NEEDLE 已确认' },
    ] } },
  { type: 'user', sessionId: sid, cwd: root, timestamp: '2026-11-02T09:00:06Z', uuid: 'u2',
    message: { role: 'user', content: [{ type: 'tool_result', tool_use_id: 't1', content: 'TOOL_SECRET_42 限流根因' }] } },
  { type: 'ai-title', sessionId: sid, aiTitle: '429 根因排查' },
].map((x) => JSON.stringify(x)).join('\n') + '\n', { mode: 0o600 });

// FT50-01: a session with a 「继续」 Argo typed (recorded in its run's state
// directory one second before the CLI stamped it) and one the user typed.
const autoSid = '5f0c6a7e-0000-4000-8000-000000000350';
fs.writeFileSync(path.join(claudeHome, 'projects', '-argo-session-search-project', autoSid + '.jsonl'), [
  { type: 'user', sessionId: autoSid, cwd: root, timestamp: '2026-11-02T02:00:00Z', uuid: 'v1', message: { role: 'user', content: '夜里跑完迁移' } },
  { type: 'user', sessionId: autoSid, cwd: root, timestamp: '2026-11-02T02:07:01Z', uuid: 'v2', message: { role: 'user', content: '继续' } },
  { type: 'user', sessionId: autoSid, cwd: root, timestamp: '2026-11-02T08:30:00Z', uuid: 'v3', message: { role: 'user', content: '继续' } },
  { type: 'ai-title', sessionId: autoSid, aiTitle: '夜间迁移' },
].map((x) => JSON.stringify(x)).join('\n') + '\n', { mode: 0o600 });
const autoRun = path.join(env.XDG_STATE_HOME, 'loom', 'sessions', 'auto-run');
fs.mkdirSync(autoRun, { recursive: true, mode: 0o700 });
fs.writeFileSync(path.join(autoRun, 'manifest.json'), JSON.stringify({ version: 1, id: 'auto-run', root_session_id: autoSid, cwd: root, profile: { name: 'FakeClaude', engine: 'claude', command: 'fakeclaude' } }), { mode: 0o600 });
fs.writeFileSync(path.join(autoRun, 'auto_inputs.jsonl'), JSON.stringify({ at: '2026-11-02T02:07:00Z', text: '继续', reason: 'error_resume', error: 'API Error: 503 Service Unavailable' }) + '\n', { mode: 0o600 });

const cid = '0199aaaa-0000-7000-8000-000000000302';
fs.writeFileSync(path.join(codexHome, 'sessions', '2026', '11', '02', 'rollout-' + cid + '.jsonl'), [
  { type: 'session_meta', timestamp: '2026-11-02T09:10:00Z', payload: { id: cid, cwd: root } },
  { type: 'response_item', timestamp: '2026-11-02T09:10:01Z',
    payload: { type: 'message', id: 'cu1', role: 'user', content: [{ type: 'input_text', text: 'codex ENGLISH_NEEDLE 构建失败的根因' }] } },
  { type: 'response_item', timestamp: '2026-11-02T09:10:02Z',
    payload: { type: 'message', id: 'ca1', role: 'assistant', content: [{ type: 'output_text', text: 'ENGLISH_NEEDLE 是缓存没有刷新' }] } },
].map((x) => JSON.stringify(x)).join('\n') + '\n', { mode: 0o600 });
fs.writeFileSync(path.join(codexHome, 'session_index.jsonl'), JSON.stringify({ id: cid, thread_name: '构建失败排查' }) + '\n', { mode: 0o600 });

// WF-20: a second workspace with its own session (today), for the
// 「全部工作区」 toggle; the first two fixtures are dated 2026-11-02.
const root2 = path.join(base, 'other');
const sid2 = '5f0c6a7e-0000-4000-8000-000000000303';
fs.mkdirSync(root2, { recursive: true });
fs.mkdirSync(path.join(claudeHome, 'projects', '-argo-session-search-other'), { recursive: true });
const nowIso = new Date().toISOString();
fs.writeFileSync(path.join(claudeHome, 'projects', '-argo-session-search-other', sid2 + '.jsonl'), [
  { type: 'user', sessionId: sid2, cwd: root2, timestamp: nowIso, uuid: 'o1', message: { role: 'user', content: '另一个工作区里的需求' } },
  { type: 'ai-title', sessionId: sid2, aiTitle: '另一个工作区的会话' },
].map((x) => JSON.stringify(x)).join('\n') + '\n', { mode: 0o600 });
// FT89-02: a Codex session of the other workspace, resumed from a paste.
const cid2 = '0199bbbb-0000-7000-8000-000000000304';
const rollout2 = path.join(codexHome, 'sessions', '2026', '11', '02', 'rollout-' + cid2 + '.jsonl');
fs.writeFileSync(rollout2, [
  { type: 'session_meta', timestamp: '2026-11-02T09:30:00Z', payload: { id: cid2, cwd: root2 } },
  { type: 'response_item', timestamp: '2026-11-02T09:30:01Z',
    payload: { type: 'message', id: 'cu2', role: 'user', content: [{ type: 'input_text', text: '把发布脚本改成幂等' }] } },
].map((x) => JSON.stringify(x)).join('\n') + '\n', { mode: 0o600 });
fs.appendFileSync(path.join(codexHome, 'session_index.jsonl'), JSON.stringify({ id: cid2, thread_name: '发布脚本幂等' }) + '\n');
// FT90-01: a claude -p session (entrypoint sdk-cli) without a native title.
const pid = '5f0c6a7e-0000-4000-8000-000000000304';
const programFile = path.join(claudeHome, 'projects', '-argo-session-search-project', pid + '.jsonl');
fs.writeFileSync(programFile, JSON.stringify({ type: 'user', entrypoint: 'sdk-cli', sessionId: pid, cwd: root, timestamp: '2026-11-02T09:30:00Z', uuid: 'p1',
  message: { role: 'user', content: '你在为 Argo 开发一个功能分支 HEADLESS_NEEDLE' } }) + '\n', { mode: 0o600 });
const old = new Date('2026-11-02T09:20:00Z');
fs.utimesSync(rollout2, old, old);
fs.utimesSync(claudeFile, old, old);
fs.utimesSync(programFile, old, old);
fs.utimesSync(path.join(claudeHome, 'projects', '-argo-session-search-project', autoSid + '.jsonl'), old, old);
fs.utimesSync(path.join(codexHome, 'sessions', '2026', '11', '02', 'rollout-' + cid + '.jsonl'), old, old);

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
  return path.join(shots, name);
};
const inputSelector = '.session-vault .vault-search';
const typeQuery = async (q) => {
  await ev(`(()=>{const i=document.querySelector(${JSON.stringify(inputSelector)});i.focus();i.value='';i.dispatchEvent(new Event('input',{bubbles:true}));})()`);
  await page.send('Input.insertText', { text: q });
};

try {
  await until(() => fs.existsSync(path.join(env.XDG_STATE_HOME, 'loom', 'token')));
  token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim();
  auth = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  try { for (const m of execFileSync(bin, ['status'], { env, encoding: 'utf8' }).matchAll(/pid\s+(\d+)/g)) if (+m[1] > 0) ownedPIDs.add(+m[1]); } catch { /* ptyd not listed yet */ }
  await until(() => api('GET', '/api/health'), 'argo health');
  ws = await createProjectFixture((p, b, m) => api(m, p, b), 'Session search fixture', [root]);
  const ws2 = await createProjectFixture((p, b, m) => api(m, p, b), 'Other fixture', [root2]);
  const ctx = 'root:' + root;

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
  await ev(`__loom.switchContext(${JSON.stringify(ctx)})`);
  await sleep(300);

  // The command palette has the focus-opening entry.
  await ev(`import('/js/palette.js').then((m) => m.openPalette('commands'))`);
  await until(() => ev(`!!document.querySelector('.palette input')`), 'command palette opens');
  await ev(`(()=>{const i=document.querySelector('.palette input');i.value='>搜索历史会话正文';i.dispatchEvent(new Event('input',{bubbles:true}))})()`);
  await until(() => ev(`[...document.querySelectorAll('.palette li')].some((li)=>li.textContent.includes('搜索历史会话正文'))`), 'palette lists the body search command');
  ok(true, 'palette lists the body search command');
  await ev(`import('/js/palette.js').then((m) => m.closePalette())`);
  ok(await ev(`window.loom.command('sessionBodySearch')`), 'command opens the history panel');
  await until(() => ev(`!!document.querySelector('.ahp-search')`), 'history panel opens');
  await until(() => ev(`document.activeElement === document.querySelector('.ahp-search')`), 'panel search box is focused');
  ok(await ev(`document.querySelector('.ahp-body-btn')?.getAttribute('aria-pressed') === 'true'`), 'body search is selected in the panel');
  await ev(`document.querySelector('.ahp-manage').click()`);
  await until(() => ev(`!!document.querySelector(${JSON.stringify(inputSelector)})`), 'panel opens the full-page library');
  await ev(`(()=>{const m=document.querySelector('select[aria-label="搜索范围"]');m.value='body';m.dispatchEvent(new Event('change',{bubbles:true}));})()`);
  ok(true, 'full-page body search remains reachable from the panel');

  // AI Vault's approved main-area tab replaces the modal/chip layout
  // (session_vault_cx-2-prompt.md); native body-search and resume contracts stay.
  const rowsSel = '.session-vault .vault-row';
  const titles = () => ev(`[...document.querySelectorAll(${JSON.stringify(rowsSel)})].map(r=>r.querySelector('.vault-row-title')?.textContent)`);
  const choose = async (label, value) => {
    const selector = 'select[aria-label="' + label + '"]';
    await until(() => ev(`(()=>{const s=document.querySelector(${JSON.stringify(selector)});return s&&[...s.options].some(o=>o.value===${JSON.stringify(value)});})()`), 'filter option ' + label);
    await ev(`(()=>{const s=document.querySelector(${JSON.stringify(selector)});s.value=${JSON.stringify(value)};s.dispatchEvent(new Event('change',{bubbles:true}));})()`);
  };
  const details = `document.querySelector('.vault-details')`;
  const selectRow = async (id) => {
    await ev(`document.querySelector('.vault-row[data-session="${id}"]').click()`);
    await until(() => ev(`${details}.querySelector('.session-cli') && ${details}.textContent.includes(${JSON.stringify(id)})`), 'details ' + id);
  };
  const detailButton = (text) => `[...${details}.querySelectorAll('button')].find(b=>b.textContent===${JSON.stringify(text)})`;
  const pickCLI = async (cli) => {
    await ev(`(()=>{const s=${details}.querySelector('.session-cli');s.value=${JSON.stringify(cli)};s.dispatchEvent(new Event('change',{bubbles:true}));})()`);
    await until(() => ev(`${details}.querySelector('.session-cli')?.value === ${JSON.stringify(cli)}`), 'chosen CLI');
  };
  await choose('工作区', ws.id);
  await typeQuery('限流根因');
  await until(async () => JSON.stringify(await titles()) === JSON.stringify(['429 根因排查']), 'Chinese body match');
  const row = `document.querySelector('.vault-row')`;
  ok(await ev(`${row}.textContent.includes('/project')`), 'row shows the directory');
  const roleTexts = await ev(`[...${row}.querySelectorAll('.vault-snippet .role')].map(x=>x.textContent)`);
  ok(roleTexts.join(',') === 'Agent,你', 'snippets label Agent/你, answer first: ' + roleTexts.join(','));
  const marks = await ev(`[...${row}.querySelectorAll('mark')].map(x=>x.textContent)`);
  ok(marks.length === 2 && marks.every(x=>x==='限流根因'), 'Chinese rune ranges highlight both permitted matches');
  const bodyText = await ev(`${row}.innerText`);
  ok(!bodyText.includes('TOOL_SECRET_42') && !bodyText.includes('THINK_SECRET_42'), 'tool results and thinking never become snippets');
  await shot('01-body-1280.png');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 900, height: 900, deviceScaleFactor: 1, mobile: false });
  await until(() => ev(`(()=>{const b=document.querySelector('.session-vault-pane').getBoundingClientRect();return b.left>=0&&b.right<=900})()`), 'history tab fits 900px');
  await shot('02-body-900.png');
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
  await typeQuery('ENGLISH_NEEDLE');
  await until(async () => JSON.stringify(await titles()) === JSON.stringify(['构建失败排查']), 'English Codex body match');
  ok(await ev(`[...document.querySelectorAll('.vault-snippet mark')].every(m=>m.textContent==='ENGLISH_NEEDLE') && document.querySelectorAll('.vault-snippet mark').length>0`), 'English body ranges remain highlighted');
  for (const needle of ['TOOL_SECRET_42','THINK_SECRET_42']) {
    await typeQuery(needle);
    await until(() => ev(`document.querySelectorAll('.vault-row').length===0 && document.querySelector('.vault-status').textContent.includes('正文中没有匹配')`), needle + ' excluded');
  }
  await typeQuery('继续');
  await until(() => ev(`[...document.querySelectorAll('.vault-row')].some(r=>r.textContent.includes('夜间迁移'))`), 'auto-continue body match');
  ok(await ev(`document.querySelector('.vault-snippet .argo-tag')?.textContent==='Argo 自动续跑 · 因 503' && [...document.querySelectorAll('.vault-snippet')].some(s=>s.querySelector('.role')?.textContent==='你'&&s.textContent==='你继续')`), 'Argo-generated continuation is labeled; the user’s own continuation stays 你');
  await shot('04-auto-continue-snippet.png');
  for (const mode of ['light', 'dark']) {
    await ev(`import('/js/appearance.js').then(({ applyAppearance }) => { __loom.app.settings.uiAppearance = ${JSON.stringify(mode)}; applyAppearance(); })`);
    await sleep(120);
    await shot(`05-history-${mode}.png`);
  }

  const before = new Set((await api('GET','/api/terminals')||[]).map(t=>t.id));
  await typeQuery('限流根因');
  await until(() => ev(`!!document.querySelector('.vault-row[data-session="${sid}"]')`), 'match before resume');
  await selectRow(sid);
  ok(await ev(`${details}.querySelector('.session-cli').value === ''`), 'unowned transcript does not preselect a CLI');
  await ev(`${detailButton('在原 worktree 恢复')}.click()`);
  await until(() => ev(`[...document.querySelectorAll('.toasts .toast')].some(t=>t.textContent.includes('选择用哪个 CLI'))`), 'resume asks for CLI');
  ok((await api('GET','/api/terminals')).every(t=>before.has(t.id)), 'resume without a CLI starts nothing');
  await pickCLI('FakeClaude');
  await ev(`${detailButton('在原 worktree 恢复')}.click()`);
  const term = await until(async () => (await api('GET','/api/terminals')).find(t=>!before.has(t.id)), 'resumed Agent terminal',20000);
  await until(() => ev(`__loom.term.currentTerminalId()===${JSON.stringify(term.id)} && !document.querySelector('.session-vault-pane')?.offsetParent`), 'resume reveals terminal while retaining history tab');
  ok(term.agent?.profile==='FakeClaude', 'resume uses selected CLI');
  await shot('03-resumed-agent-1280.png');

  await ev(`window.loom.command('sessionLibraryManage')`);
  await choose('搜索范围','metadata'); await choose('来源','mine'); await typeQuery('');
  await until(async () => (await titles()).length===3, 'current-workspace manual sessions');
  await choose('来源','');
  await until(async () => (await titles()).length===4, 'all sources includes headless');
  ok(await ev(`[...document.querySelectorAll('.vault-row')].some(r=>r.textContent.includes('程序调用'))`), 'headless source remains identifiable');
  await choose('来源','mine'); await choose('Agent 类型','codex');
  await until(async () => JSON.stringify(await titles())===JSON.stringify(['构建失败排查']), 'Codex filter');
  await choose('Agent 类型',''); await choose('来源',''); await choose('搜索范围','body');
  await typeQuery('HEADLESS_NEEDLE');
  await until(() => ev(`document.querySelectorAll('.vault-row').length===1 && document.querySelector('.vault-row').textContent.includes('程序调用')`), 'body search finds program invocation');
  await choose('搜索范围','metadata'); await typeQuery(''); await choose('工作区','');
  await until(async () => (await titles()).includes('另一个工作区的会话'), 'global vault includes another workspace');
  const otherRow = `document.querySelector('.vault-row[data-session="${sid2}"]')`;
  ok(await ev(`${otherRow}.querySelector('.sub').textContent.includes('Other fixture')`), 'global row names its owning workspace');
  const before2 = new Set((await api('GET','/api/terminals')).map(t=>t.id));
  await selectRow(sid2); await pickCLI('FakeClaude2');
  await ev(`${detailButton('在原 worktree 恢复')}.click()`);
  await until(() => ev(`__loom.app.wsId===${JSON.stringify(ws2.id)}`), 'resume switches to the recorded workspace');
  const term2 = await until(async () => (await api('GET','/api/terminals')).find(t=>!before2.has(t.id)), 'other-workspace resumed terminal',20000);
  ok(term2.ws===ws2.id && term2.agent?.profile==='FakeClaude2', 'cross-workspace resume preserves owner and selected CLI');
  await until(() => ev(`__loom.term.paneOf(${JSON.stringify(term2.id)})?.opened`), 'resumed pane is open',20000);

  // FT89-02: resume commands pasted into a fresh Agent's composer (other
  // workspace; sid2 now runs in term2, cid2 is free).
  const fresh = await api('POST', '/api/agents', { ws: ws2.id, cwd: root2, profile: 'FakeClaude' });
  ok(await ev(`!!__loom.term.adoptTerminal(${JSON.stringify(fresh)}, { focus: true })`), 'fresh Agent pane');
  await until(() => ev(`import('/js/delivery.js').then((m) => m.toggleComposer(${JSON.stringify(fresh.id)}, true))`), 'composer opens');
  const taOf = (id) => `__loom.term.paneOf(${JSON.stringify(id)}).el.querySelector('.dq-input')`;
  const barOf = (id) => `__loom.term.paneOf(${JSON.stringify(id)}).el.querySelector('.dq-resume')`;
  const ta = taOf(fresh.id), bar = barOf(fresh.id);
  const paste = async (text, id = fresh.id) => {
    await ev(`(()=>{const t=${taOf(id)};t.focus();t.value='';t.dispatchEvent(new Event('input',{bubbles:true}));})()`);
    await until(() => ev(`document.activeElement === ${taOf(id)}`), 'composer focused');
    await page.send('Input.insertText', { text });
  };
  const enter = async () => {
    await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13, text: '\r' });
    await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Enter', code: 'Enter', windowsVirtualKeyCode: 13 });
  };
  const barState = (id = fresh.id) => ev(`(()=>{const b=${barOf(id)};return b&&!b.hidden?{kind:b.dataset.kind,text:b.textContent,buttons:[...b.querySelectorAll('button')].map((x)=>x.textContent)}:null})()`);
  // A single word is no guess.
  await paste('resume');
  await sleep(400);
  ok(await barState() === null, '「resume」 alone shows nothing');
  // Unknown id: the line says so, and Enter still sends.
  await paste('claude --resume 5f0c6a7e-0000-4000-8000-0000000009ff 接着做');
  await until(async () => (await barState())?.kind === 'missing', 'unknown session line');
  ok((await barState()).text === '这台主机上没有这个会话', 'unknown session: 这台主机上没有这个会话');
  await enter();
  await until(() => ev(`${ta}.value === ''`), 'unknown session is sent as typed');
  ok(true, 'unknown session does not block sending');
  // A terminal copy (colour codes) is cleaned by the composer's own paste
  // handler (FT59-05), which writes the text without an input event: the
  // line still comes.
  await ev(`(()=>{const t=${ta};t.value='';t.dispatchEvent(new Event('input',{bubbles:true}));})()`);
  await until(async () => (await barState()) === null, 'line cleared before the paste');
  await ev(`(()=>{const t=${ta};t.focus();const dt=new DataTransfer();dt.setData('text/plain','\\x1b[1mclaude --resume 5f0c6a7e-0000-4000-8000-0000000009fe\\x1b[0m 接着做');t.dispatchEvent(new ClipboardEvent('paste',{clipboardData:dt,bubbles:true,cancelable:true}));})()`);
  await until(async () => (await barState())?.kind === 'missing', 'line after a cleaned paste', 5000);
  ok(await ev(`!${ta}.value.includes('\\x1b') && ${ta}.value.includes('claude --resume')`), 'a cleaned terminal paste gets its resume line too');
  await ev(`(()=>{const t=${ta};t.value='';t.dispatchEvent(new Event('input',{bubbles:true}));})()`);
  // Held by another terminal: resumeSession's reason, Enter does not send.
  await paste(`Resume this session with:\nclaude --resume ${sid2} 接着做`);
  await until(async () => (await barState())?.kind === 'refused', 'held session line');
  const held = await barState();
  ok(held.text.includes('另一个工作区的会话') && held.text.includes('Claude') && held.text.includes('这个会话正被另一个后台任务或 Agent 使用') &&
    JSON.stringify(held.buttons) === JSON.stringify(['切到那个终端', '照原样发送']), 'held session: title, reason, jump + send as-is: ' + JSON.stringify(held));
  await enter();
  await sleep(300);
  ok(await ev(`${ta}.value.includes(${JSON.stringify(sid2)})`), 'Enter does not send while the choice is open');
  await ev(`${bar}.querySelector('.dq-resume-send').click()`);
  await until(() => ev(`${ta}.value === ''`), '照原样发送 sends');
  ok(true, '照原样发送 sends the text as typed');
  // Free Codex session, taken by another writer between the line and the click.
  await paste(`To continue this session, run:\n  codex resume ${cid2}\n读这个接着做`);
  await until(async () => (await barState())?.kind === 'found', 'free session line');
  const found = await barState();
  ok(found.text.includes('发布脚本幂等') && found.text.includes('Codex') && JSON.stringify(found.buttons) === JSON.stringify(['在这里接着那个会话', '交给这个 Agent 接手', '照原样发送']),
    'free Codex session in a Claude Agent: resume here, hand over, send as is: ' + JSON.stringify(found));
  await shot('06-resume-paste-1280.png');
  // The session's CLI cannot be told (two Codex CLIs): the line asks first.
  const pickCodex = async (id) => {
    const st = await ev(`(()=>{const b=${barOf(id)};const s=b.querySelector('.dq-resume-cli');return JSON.stringify({sel:!!s,dis:b.querySelector('.dq-resume-here').disabled,opts:s?[...s.options].map((o)=>o.textContent):null})})()`);
    ok(/"sel":true,"dis":true,"opts":\["选择用哪个 CLI…","用 FakeCodex"/.test(st), 'undecided CLI: picker first, 在这里接着 disabled: ' + st);
    await ev(`(()=>{const s=${barOf(id)}.querySelector('.dq-resume-cli');s.value='FakeCodex';s.dispatchEvent(new Event('change',{bubbles:true}))})()`);
    ok(await ev(`!${barOf(id)}.querySelector('.dq-resume-here').disabled`), 'picking a CLI enables 在这里接着');
  };
  // Once a Loom run has resumed it, the session's CLI is that run's: no question.
  const knownCli = async (id) => ok(await ev(`(()=>{const b=${barOf(id)};return !b.querySelector('.dq-resume-cli')&&!b.querySelector('.dq-resume-here').disabled})()`), 'the CLI of the run that resumed it is used without asking');
  await pickCodex(fresh.id);
  const racer = await api('POST', '/api/sessions/' + cid2 + '/resume', { ws: ws2.id, engine: 'codex', profile: 'FakeCodex' });
  await ev(`${bar}.querySelector('.dq-resume-here').click()`);
  await until(async () => (await barState())?.kind === 'refused', 'click refused after the race');
  ok((await barState()).buttons.includes('切到那个终端') && await ev(`!!__loom.term.paneOf(${JSON.stringify(fresh.id)})`) &&
    (await api('GET', '/api/terminals')).some((t) => t.id === fresh.id && t.alive), 'refused resume keeps the empty Agent and says why');
  // One more character, as a user keeps typing: the same session, asked again.
  const edit = async () => { await ev(`${ta}.focus()`); await page.send('Input.insertText', { text: ' ' }); };
  await edit();
  await sleep(400);
  await until(async () => (await barState())?.kind === 'refused', 'asked again: still refused');
  ok((await barState()).text.includes('正被另一个后台任务或 Agent 使用'), 'the next edit asks again and shows the live reason');
  await api('DELETE', '/api/terminals/' + racer.id);
  // Each edit asks again until the closed racer's CLI is gone.
  await until(async () => {
    await edit();
    await sleep(400);
    return (await barState())?.kind === 'found';
  }, 'free again', 20000);
  const before3 = new Set((await api('GET', '/api/terminals')).map((t) => t.id));
  await knownCli(fresh.id);
  await ev(`${bar}.querySelector('.dq-resume-here').click()`);
  const term3 = await until(async () => (await api('GET', '/api/terminals')).find((t) => !before3.has(t.id)) || null, 'the resumed Codex terminal', 20000);
  ok(term3.agent?.engine === 'codex' && term3.agent?.profile === 'FakeCodex' && term3.command.join(' ').includes('resume ' + cid2), 'resumed with the picked Codex CLI: ' + term3.command.join(' '));
  await until(async () => !(await api('GET', '/api/terminals')).some((t) => t.id === fresh.id) && await ev(`!__loom.term.paneOf(${JSON.stringify(fresh.id)})`), 'the empty Agent is closed');
  ok(await ev(`!document.querySelector('.dialog')`), '在这里接着那个会话 closes the still-empty Agent without asking');
  await until(() => ev(`__loom.term.paneOf(${JSON.stringify(term3.id)})?.el.querySelector('.dq-input')?.value.trim() === '读这个接着做'`), 'own words kept as a draft');
  ok(true, 'the user\'s own words stay a draft in the resumed Agent');
  // BG130-01: the line is up, then a prompt typed into the terminal starts a
  // turn; the click resumes but asks before closing the busy Agent.
  await api('DELETE', '/api/terminals/' + term3.id);
  const busy = await api('POST', '/api/agents', { ws: ws2.id, cwd: root2, profile: 'FakeClaude' });
  ok(await ev(`!!__loom.term.adoptTerminal(${JSON.stringify(busy)}, { focus: true })`), 'second fresh Agent pane');
  await until(() => ev(`import('/js/delivery.js').then((m) => m.toggleComposer(${JSON.stringify(busy.id)}, true))`), 'its composer opens');
  await until(async () => {
    await paste(`codex resume ${cid2}`, busy.id);
    await sleep(400);
    return (await barState(busy.id))?.kind === 'found';
  }, 'free for the second Agent', 20000);
  const bm = JSON.parse(fs.readFileSync(path.join(env.XDG_STATE_HOME, 'loom', 'sessions', busy.agent.run, 'manifest.json'), 'utf8'));
  const bHook = sendAgentHookSync(env.XDG_STATE_HOME, bm.id, { hook_event_name: 'UserPromptSubmit', session_id: bm.root_session_id }, 15000);
  if (bHook.status !== 0) throw new Error('hook UserPromptSubmit failed: ' + bHook.stderr);
  await until(async () => (await api('GET', '/api/agents/' + bm.id)).state === 'working', 'the second Agent is working');
  const before4 = new Set((await api('GET', '/api/terminals')).map((t) => t.id));
  await knownCli(busy.id);
  await ev(`${barOf(busy.id)}.querySelector('.dq-resume-here').click()`);
  await until(() => ev(`[...document.querySelectorAll('.dialog')].some((d)=>d.textContent.includes('关闭原来的 Agent？'))`), 'asks before closing the busy Agent');
  const term4 = (await api('GET', '/api/terminals')).find((t) => !before4.has(t.id));
  ok(term4?.agent?.engine === 'codex', 'the session was resumed before the question');
  await ev(`[...document.querySelectorAll('.dialog button')].find((b)=>b.textContent==='取消').click()`);
  await until(() => ev(`!document.querySelector('.dialog')`), 'question closed');
  ok(await ev(`!!__loom.term.paneOf(${JSON.stringify(busy.id)})`) && (await api('GET', '/api/terminals')).some((t) => t.id === busy.id && t.alive),
    '取消 keeps the busy Agent next to the resumed one');
  // 交给这个 Agent 接手: the Codex session (held by that resumed CLI, which a
  // handoff only reads) goes to a third, Claude Agent as the FT34 handoff
  // text with the user's own words as the instruction.
  const taker = await api('POST', '/api/agents', { ws: ws2.id, cwd: root2, profile: 'FakeClaude' });
  ok(await ev(`!!__loom.term.adoptTerminal(${JSON.stringify(taker)}, { focus: true })`), 'third fresh Agent pane');
  await until(() => ev(`import('/js/delivery.js').then((m) => m.toggleComposer(${JSON.stringify(taker.id)}, true))`), 'its composer opens');
  await paste(`codex resume ${cid2} 接着把幂等改完`, taker.id);
  await until(async () => (await barState(taker.id))?.kind === 'refused', 'held Codex session line');
  ok(JSON.stringify((await barState(taker.id)).buttons) === JSON.stringify(['切到那个终端', '交给这个 Agent 接手', '照原样发送']), 'a held session can still be handed over');
  await ev(`${barOf(taker.id)}.querySelector('.dq-resume-handoff').click()`);
  await until(() => ev(`${taOf(taker.id)}.value === ''`), 'handoff sent');
  const sent = await ev(`__loom.term.paneOf(${JSON.stringify(taker.id)}).el.querySelector('.dq-last-text').title`);
  ok(sent.startsWith('以下是另一个 Agent 的工作上下文') && sent.includes('把发布脚本改成幂等') && sent.endsWith('用户的新指令：接着把幂等改完'),
    'the handoff text and the user\'s words went to this Agent: ' + JSON.stringify(sent.slice(0, 40) + '…' + sent.slice(-30)));
  ok(await ev(`!!__loom.term.paneOf(${JSON.stringify(taker.id)})`), 'the Agent that took over stays');

  // AI Vault uses bounded server pages (100 rows), with the same stale-query
  // contract as history: a completed older search cannot replace the new one.
  await ev(`(async()=>{const {apiFor}=await import('/js/api.js');const a=apiFor(__loom.activeHostID());window.__vaultOriginal=a.sessionVault;window.__vaultReads=[];a.sessionVault=async(p)=>{window.__vaultReads.push(p);const all=Array.from({length:200},(_,i)=>({id:'virtual-'+String(i).padStart(3,'0'),engine:'claude',title:'会话 '+String(i).padStart(3,'0'),cwd:${JSON.stringify(root2)},ws:${JSON.stringify(ws2.id)},context:${JSON.stringify('root:'+root2)},updated:new Date(2000000000000-i*1000).toISOString()}));const filtered=all.filter(s=>!p.q||s.title.includes(p.q));const offset=+p.offset||0;return {sessions:filtered.slice(offset,offset+100),total:filtered.length,nextOffset:offset+100<filtered.length?offset+100:0,scan:{scanning:false},projects:[],workspaces:[]};};})()`);
  await ev(`window.loom.command('sessionLibraryManage')`);
  await until(() => ev(`document.querySelectorAll('.vault-row').length===100`), 'revealed first page');
  const clearReads = await ev(`window.__vaultReads.length`);
  await typeQuery('');
  // The reveal's ensureOpen read and the input's 200 ms debounce both fetch
  // page zero. Wait for the latter explicitly so it cannot overwrite the
  // explicit next-page navigation below.
  await until(() => ev(`window.__vaultReads.length > ${clearReads} && document.querySelectorAll('.vault-row').length===100`), 'bounded first page');
  ok(await ev(`document.querySelector('.vault-list').textContent.includes('会话 099') && !document.querySelector('.vault-list').textContent.includes('会话 100')`), 'first page mounts only its 100 sessions');
  await ev(`document.querySelector('.vault-more').click()`);
  await until(() => ev(`document.querySelector('.vault-list').textContent.includes('会话 199') && document.querySelectorAll('.vault-row').length===100`), 'last page is reachable');
  ok(await ev(`!document.querySelector('.vault-list').textContent.includes('会话 000')`), 'pagination replaces the mounted page');
  await typeQuery('会话 199');
  await until(() => ev(`document.querySelectorAll('.vault-row').length===1 && document.querySelector('.vault-row').textContent.includes('会话 199')`), 'search reaches a session beyond the first page');
  ok(await ev(`window.__vaultReads.every(p=>+p.limit===100)`), 'queries preserve the approved bounded page size');
  await ev(`(async()=>{const {apiFor}=await import('/js/api.js');const a=apiFor(__loom.activeHostID());a.sessionVault=p=>new Promise(resolve=>{(window.__vaultPending||=[]).push({q:p.q,resolve});});})()`);
  await typeQuery('older query');
  await until(() => ev(`window.__vaultPending?.some(p=>p.q==='older query')`), 'older request held');
  await typeQuery('newer query');
  await until(() => ev(`window.__vaultPending?.some(p=>p.q==='newer query')`), 'newer request held');
  const answer = (q,title) => ev(`(()=>{const p=window.__vaultPending.find(p=>p.q===${JSON.stringify(q)});p.resolve({sessions:[{id:${JSON.stringify(q)},engine:'claude',title:${JSON.stringify(title)},updated:new Date().toISOString()}],total:1,scan:{scanning:false},projects:[],workspaces:[]});})()`);
  await answer('newer query','NEWER_QUERY_RESULT');
  await until(() => ev(`document.querySelector('.vault-list').textContent.includes('NEWER_QUERY_RESULT')`), 'new query result');
  await answer('older query','STALE_QUERY_RESULT');
  await sleep(300);
  ok(await ev(`document.querySelector('.vault-list').textContent.includes('NEWER_QUERY_RESULT') && !document.querySelector('.vault-list').textContent.includes('STALE_QUERY_RESULT')`), 'late older query never replaces the current result');
  await ev(`(async()=>{const {apiFor}=await import('/js/api.js');apiFor(__loom.activeHostID()).sessionVault=window.__vaultOriginal;})()`);

  ok(errors.length === 0, 'no browser runtime exceptions' + (errors.length ? ': ' + errors.join(' | ') : ''));
} catch (e) {
  errors.push(e.stack);
  console.error(e.message);
  try {
    await shot('failure.png');
    fs.writeFileSync(path.join(shots, 'failure.json'), JSON.stringify({
      checks, errors, status: await ev(`({dialog:!!document.querySelector('.dialog'),toasts:[...document.querySelectorAll('.toasts .toast')].map((x)=>x.textContent),reads:(window.__vaultReads||[]).map(p=>({q:p.q,offset:p.offset,limit:p.limit,ws:p.ws})),vaults:[...document.querySelectorAll('.session-vault-pane')].map(p=>({key:p.dataset.pane,visible:!!p.offsetParent,rows:p.querySelectorAll('.vault-row').length,first:p.querySelector('.vault-row-title')?.textContent,last:[...p.querySelectorAll('.vault-row-title')].at(-1)?.textContent,moreHidden:p.querySelector('.vault-more')?.hidden,moreDisabled:p.querySelector('.vault-more')?.disabled,query:p.querySelector('.vault-search')?.value,body:p.querySelector('select[aria-label="搜索范围"]')?.value}))})`),
    }, null, 2));
  } catch { /* page may be gone */ }
  process.exitCode = 1;
} finally {
  fs.writeFileSync(path.join(shots, 'result.json'), JSON.stringify({ checks, errors }, null, 2));
  page?.close();
  if (chrome) { killStarted(chrome.pid, chromeStart, 'SIGKILL', { group: true }); await sleep(300); }
  if (ws) { try { for (const t of await api('GET', '/api/terminals')) await api('DELETE', '/api/terminals/' + t.id); } catch { /* gone */ } }
  const owned = recordOwned(env);
  try { execFileSync(bin, ['stop'], { env, timeout: 10000, stdio: 'pipe' }); } catch { /* already stopped or blocked inside agent session */ }
  try {
    const s = execFileSync(bin, ['status'], { env, encoding: 'utf8' });
    const m = s.match(/ptyd:\s*[^\n]*pid\s+(\d+)/);
    if (m) { ownedPIDs.add(+m[1]); process.kill(+m[1], 'SIGTERM'); }
  } catch { /* no ptyd */ }
  await stopOwned(owned, env);
  await sleep(500);
  const residue = [...ownedPIDs].filter((pid) => { try { return fs.readFileSync('/proc/' + pid + '/stat', 'utf8').split(') ')[1][0] !== 'Z'; } catch { return false; } });
  fs.writeFileSync(path.join(shots, 'cleanup.json'), JSON.stringify({ ownedPIDs: [...ownedPIDs], liveResidualPIDs: residue }, null, 2));
  if (residue.length) process.exitCode = 1;
  if (process.exitCode) { try { fs.copyFileSync(path.join(base, 'server.log'), path.join(shots, 'server.log')); } catch { /* not started */ } }
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
  console.log('Screenshots:', shots);
}
