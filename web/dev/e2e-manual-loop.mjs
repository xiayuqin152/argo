#!/usr/bin/env node
// gaps.md 3 end-to-end check: a Codex nobody launched through Argo (typed by
// hand in a terminal) that runs the same failing command six times shows
// 「疑似原地打转」 where a managed Agent would: on its overview card (the time
// line, data-stuck) and as the word at the end of its sidebar row, read by loomd
// from the tool results the rollout recorded. A second hand-started Codex whose
// rollout holds only five failures shows neither.
// Real loomd + ptyd with a private HOME/XDG and fake CLIs (no model call), in
// Playwright Chromium (WebKit with --engine webkit).
//
//   node web/dev/e2e-manual-loop.mjs [--engine chromium|webkit] [--loomd <path>] [--shots <dir>] [--keep]
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { loomdBinary, trackTestEnv, recordOwned, stopOwned } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const ENGINE = opt('--engine', 'chromium');
if (ENGINE !== 'webkit' && ENGINE !== 'chromium') throw Error(`--engine 需要 webkit|chromium，收到 ${ENGINE}`);
const SHOTS = path.resolve(opt('--shots', fs.mkdtempSync(path.join(os.tmpdir(), 'loom-manual-loop-shots-'))));
fs.mkdirSync(SHOTS, { recursive: true });
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const base = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-manual-loop-'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
const repo = path.join(HOME, 'repo');
for (const d of [HOME, BIN, repo, path.join(base, 'state'), path.join(base, 'config', 'loom'), path.join(base, 'cache'), path.join(base, 'data'), path.join(base, 'run'), path.join(HOME, '.codex', 'sessions', '2026', '11', '01')]) {
  fs.mkdirSync(d, { recursive: true, mode: 0o700 });
}

// The records of a hand-started Codex turn that ran `go test ./x` `failures`
// times in code-mode exec scripts, in the field order of a real rollout. @T@ is
// each record's instant: the fake CLI stamps it as it appends, because a turn
// recorded before the process launched is settled as interrupted.
const template = (failures) => {
  const lines = [
    '{"timestamp":"@T@","type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}',
    '{"timestamp":"@T@","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"修好这个测试"}]}}',
  ];
  for (let i = 0; i < failures; i++) {
    const id = `call-${i}`;
    const script = 'const r = await tools.exec_command({cmd:"go test ./x"}); text(r.output)';
    lines.push(
      `{"timestamp":"@T@","type":"response_item","payload":{"type":"custom_tool_call","call_id":${JSON.stringify(id)},"name":"exec","input":${JSON.stringify(script)}}}`,
      `{"timestamp":"@T@","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"exec-${id}","command":["/bin/bash","-lc","go test ./x"],"cwd":"file://${repo}","status":"failed","aggregated_output":"FAIL","exit_code":1,"duration":{"secs":1,"nanos":0}}}}`,
      `{"timestamp":"@T@","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":${JSON.stringify(id)},"output":[{"type":"input_text","text":"Script completed\\nWall time 1.0 seconds\\nOutput:\\n"}]}}`,
    );
  }
  return lines.join('\n') + '\n';
};
const SESSIONS = { loop: ['01a191b3-fd10-7ea1-8ee9-e6ed61761001', 6], short: ['01a191b3-fd10-7ea1-8ee9-e6ed61761002', 5] };
for (const [name, [sid, failures]] of Object.entries(SESSIONS)) {
  fs.writeFileSync(path.join(HOME, `${name}.tpl`), template(failures));
  fs.writeFileSync(path.join(HOME, '.codex', 'sessions', '2026', '11', '01', `rollout-${sid}.jsonl`), `{"type":"session_meta","payload":{"id":"${sid}","cwd":"${repo}"}}\n`);
}
// The fake codex binds to its rollout through an open descriptor, then
// appends the template's records one by one.
fs.writeFileSync(path.join(BIN, 'codex'), `#!/bin/sh
f="$HOME/.codex/sessions/2026/11/01/rollout-$1.jsonl"
exec 3>>"$f"
while IFS= read -r line; do
  printf '%s\\n' "$line" | sed "s/@T@/$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)/" >> "$f"
done < "$HOME/$2.tpl"
while :; do sleep 1; done
`, { mode: 0o755 });

const env = { ...process.env };
for (const k of Object.keys(env)) if (/^(LOOM_|ORCA_|VSCODE_|CLAUDE_CONFIG_DIR|CODEX_HOME)/.test(k) || /proxy/i.test(k)) delete env[k];
Object.assign(env, {
  HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'),
  XDG_CACHE_HOME: path.join(base, 'cache'), XDG_DATA_HOME: path.join(base, 'data'),
  XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN), SHELL: '/bin/bash',
});
fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' } }), { mode: 0o600 });
trackTestEnv(env);

const bin = loomdBinary(argv, BIN);
const port = await freePort();
const serverLog = fs.openSync(path.join(base, 'server.log'), 'w');
spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', serverLog, serverLog] });
const owned = new Map();
let token = '', auth = null, ws = null;

async function until(fn, what, timeout = 30000) {
  const deadline = Date.now() + timeout;
  let last;
  while (Date.now() < deadline) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    await sleep(100);
  }
  throw new Error(`等待超时：${what}（最后：${JSON.stringify(last)}）`);
}
const api = async (method, p, body) => {
  const r = await fetch(`http://127.0.0.1:${port}${p}`, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) });
  const text = await r.text();
  if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${text}`);
  return text ? JSON.parse(text) : null;
};

async function loadPlaywright() {
  for (const c of [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean)) {
    if (!fs.existsSync(c)) continue;
    const mod = await import(pathToFileURL(c).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  throw new Error('找不到 playwright-core（设置 LOOM_PLAYWRIGHT）');
}
async function launchEngine(pw) {
  if (ENGINE === 'webkit') {
    try { return await pw.webkit.launch({ headless: true, timeout: 60000 }); }
    catch (e) { throw new Error('WebKit 环境不可用：' + e.message.split('\n')[0]); }
  }
  const chrome = process.env.LOOM_CHROME || path.join(os.homedir(), '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell');
  return pw.chromium.launch({ executablePath: chrome, headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] });
}

let failed = null;
const results = [], errors = [];
let step = 0;
function ok(cond, msg) {
  if (!cond) throw new Error('断言失败：' + msg);
  results.push(msg);
  console.log('  ✓', msg);
}

async function run(pw) {
  const browser = await launchEngine(pw);
  const context = await browser.newContext({ viewport: { width: 1280, height: 900 }, deviceScaleFactor: 1 });
  const page = await context.newPage();
  page.on('pageerror', (e) => errors.push(`${ENGINE}: ${e.stack || e.message}`));
  const probe = (url) => /\/api\/stat\?|\/api\/ext\//.test(url || '');
  page.on('response', (r) => { if (r.status() >= 400 && !probe(r.url())) errors.push(`${ENGINE} ${r.status()} ${r.url()}`); });
  page.on('console', (m) => { if (m.type() === 'error' && !/WebSocket/.test(m.text()) && !probe(m.location()?.url)) errors.push(`${ENGINE} console: ${m.text()}`); });
  const ev = (js) => page.evaluate(js);
  const shot = async (name) => { const file = path.join(SHOTS, `${ENGINE}-${String(++step).padStart(2, '0')}-${name}.png`); await page.screenshot({ path: file }); console.log('  📷', file); };
  try {
    await page.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`, { waitUntil: 'load' });
    await until(() => ev(`document.documentElement?.dataset.ready === '1'`), '页面就绪', 40000);
    if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)}, null, { focus: true })`);
    await until(() => ev(`__loom.app.wsId === ${JSON.stringify(ws.id)}`), '测试工作区');

    // Two terminals, each typing the fake codex by hand.
    const terms = {};
    for (const [name, [sid]] of Object.entries(SESSIONS)) {
      const t = await ev(`(async () => { const i = await __loom.term.newTerminal(${JSON.stringify(repo)}); return { id: i.id }; })()`);
      terms[name] = t.id;
      await sleep(800); // the shell's prompt
      await ev(`__loom.term.writeTo(${JSON.stringify(t.id)}, ${JSON.stringify(`${path.join(BIN, 'codex')} ${sid} ${name}\r`)})`);
      await until(() => ev(`__loom.app.terms.get(${JSON.stringify(t.id)})?.unmanaged?.session?.id === ${JSON.stringify(sid)}`), `${name}：手动 codex 绑定了原生会话`, 30000);
    }
    ok(true, '两个手动启动的 codex 都被认成未托管 Agent 并绑定了 rollout');

    // loomd read the loop from the rollout's tool results.
    const stuck = await until(() => ev(`__loom.app.terms.get(${JSON.stringify(terms.loop)})?.unmanaged?.stuck || null`), '六次失败的 codex 带 unmanaged.stuck', 30000);
    ok(stuck.reason === 'loop' && stuck.failures === 6 && stuck.action === '跑测试 ./x', `unmanaged.stuck = ${JSON.stringify({ reason: stuck.reason, action: stuck.action, failures: stuck.failures })}`);
    // The five-failure one is read too (its state is the native one) and has no loop.
    await until(() => ev(`__loom.app.terms.get(${JSON.stringify(terms.short)})?.unmanaged?.state === 'working' && __loom.app.terms.get(${JSON.stringify(terms.short)})?.unmanaged?.attention === 1`), '五次失败的 codex 读完了，仍在工作', 30000);
    ok(await ev(`!__loom.app.terms.get(${JSON.stringify(terms.short)}).unmanaged.stuck`), '只失败五次的 codex 没有 stuck');

    // The sidebar row says it in its short word.
    await until(() => ev(`(() => { const rows = [...document.querySelectorAll('.agent-row.unmanaged')]; return rows.filter((r) => r.textContent.includes('疑似卡住')).length; })()`), '侧栏行末尾出现「疑似卡住」', 20000);
    ok((await ev(`[...document.querySelectorAll('.agent-row.unmanaged')].filter((r) => r.textContent.includes('疑似卡住')).length`)) === 1, '侧栏只有那个循环失败的 codex 行带「疑似卡住」');
    await shot('sidebar');

    // The overview card's time line is the managed card's wording.
    await ev(`import('/js/overview.js').then((m) => m.openOverview())`);
    const card = (id) => `document.querySelector('.ov-card[data-run="unmanaged:${id}"]')`;
    await until(() => ev(`${card(terms.loop)}?.textContent.includes('疑似原地打转 · 跑测试 ./x 失败 6 次') && ${card(terms.loop)}?.hasAttribute('data-stuck')`), '总览卡片写「疑似原地打转 · 跑测试 ./x 失败 6 次」', 20000);
    ok(await ev(`!${card(terms.short)}?.hasAttribute('data-stuck') && !${card(terms.short)}?.textContent.includes('疑似原地打转')`), '五次失败的卡片没有打转提示');
    await shot('overview');
    await ev(`import('/js/overview.js').then((m) => m.closeOverview())`);

    // The menu bar's snapshot names when the loop began.
    const attention = await api('GET', '/api/attention');
    const mine = attention.agents.filter((a) => a.run === `unmanaged:${terms.loop}`);
    ok(mine.length === 1 && mine[0].stuckSince && !attention.agents.find((a) => a.run === `unmanaged:${terms.short}`)?.stuckSince, '/api/attention 只给循环失败的那条 stuckSince');
  } finally {
    await context.close().catch(() => {});
    await browser.close().catch(() => {});
  }
}

try {
  await until(() => fs.existsSync(path.join(env.XDG_STATE_HOME, 'loom', 'token')), 'argo token', 30000);
  token = execFileSync(bin, ['token'], { env, encoding: 'utf8', timeout: 30000 }).trim();
  auth = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  await until(async () => { try { await api('GET', '/api/health'); return true; } catch { return false; } }, 'argo health', 30000);
  for (const [pid, start] of recordOwned(env)) owned.set(pid, start);
  try { for (const m of execFileSync(bin, ['status'], { env, encoding: 'utf8' }).matchAll(/pid\s+(\d+)/g)) if (+m[1] > 1) owned.set(+m[1], ''); } catch { /* ptyd not listed yet */ }
  ws = await createProjectFixture((p, b, m) => api(m, p, b), 'Manual loop', [repo], { focus: [repo] });
  await run(await loadPlaywright());
  ok(errors.length === 0, '没有页面异常' + (errors.length ? '：' + errors.join(' | ') : ''));
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  const leftover = await stopOwned(owned, env);
  try { execFileSync(bin, ['stop'], { env, encoding: 'utf8', timeout: 30000 }); } catch { /* already gone */ }
  try { fs.closeSync(serverLog); } catch { /* ignore */ }
  if (failed) console.error(fs.readFileSync(path.join(base, 'server.log'), 'utf8').slice(-3000));
  console.log(leftover.length ? '残留进程：' + leftover.join(',') : '残留进程：无');
  if (leftover.length) failed = failed || new Error('残留进程');
  if (!argv.includes('--keep') && !leftover.length) fs.rmSync(base, { recursive: true, force: true });
  console.log(failed || errors.length ? 'E2E（未托管 Codex 原地打转）失败' : `E2E（未托管 Codex 原地打转）通过（${ENGINE}，${results.length} 项）`);
  process.exit(failed || errors.length ? 1 : 0);
}
