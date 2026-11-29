#!/usr/bin/env node
// End-to-end check of v1.45 「计划没做完自动续跑」 against a real loomd + ptyd
// and a fake Claude CLI that only redraws its prompt (no real model):
//   - a stopped run whose plan still has pending steps gets the resume
//     sentence (when it stopped, steps left; FT100-04), the card
//     counts 1/3 and then 2/3; the next turn without plan progress stops with
//     「计划未推进，已停止自动续跑」 and writes no third prompt
//   - the per-run switch in the Agent drawer shows the global value
// Screenshots at 1280 and 900 px width go to --shots.
//
//   node web/dev/e2e-auto-continue.mjs [--loomd <prebuilt>] [--shots <dir>] [--keep]
//
// The second stop happens immediately after the first send, inside the real
// 60-second run cooldown (shared with the v1.22 error resume). It must not be
// claimed; the daemon defers re-evaluation and sends about a minute later. No
// test-only environment switch changes production behavior.
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { createProjectFixture } from './project-fixture.mjs';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/loom-auto-continue');
const KEEP = argv.includes('--keep');
fs.mkdirSync(SHOTS, { recursive: true });

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-auto-continue-'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of [HOME, BIN, 'state', 'config/loom', 'cache', 'data', 'run']) fs.mkdirSync(path.isAbsolute(d) ? d : path.join(base, d), { recursive: true, mode: 0o700 });
const env = {};
for (const [k, v] of Object.entries(process.env)) {
  if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM)/.test(k)) continue;
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) continue;
  env[k] = v;
}
Object.assign(env, {
  HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'),
  XDG_CACHE_HOME: path.join(base, 'cache'), XDG_DATA_HOME: path.join(base, 'data'),
  XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, PATH: safePath(BIN), SHELL: '/bin/false',
});

let loomd = loomdBinary(argv, BIN);
loomd = fs.realpathSync(loomd);
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });

// The fake Claude: an empty prompt the safety check accepts, and one log line
// per line the PTY writes. It never runs a real model.
fs.writeFileSync(path.join(BIN, 'fakecc'), `#!/bin/sh
if [ "$1" = "--version" ]; then echo "2.1.289 (Claude Code)"; exit 0; fi
printf '❯ '
while IFS= read -r line; do
  printf '%s\\n' "$line" >> "$HOME/auto-continue.log"
  printf '\\n❯ '
done
`, { mode: 0o755 });
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, profiles: [{ name: 'Fake', engine: 'claude', command: 'fakecc' }] }), { mode: 0o600 });

const proj = path.join(HOME, 'proj');
fs.mkdirSync(proj, { recursive: true });
spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: proj, env });

const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;
let chrome = null;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
const logLines = () => {
  try { return fs.readFileSync(path.join(HOME, 'auto-continue.log'), 'utf8').trim().split('\n').filter(Boolean); }
  catch { return []; }
};
let seq = 0;
const uuid = () => `u-${++seq}`;

try {
  const r = run('serve', '--daemon', '--port', String(port));
  if (r.status !== 0) throw new Error('serve --daemon: ' + r.stdout + r.stderr);
  const token = run('token').stdout.trim();
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const t = await res.text();
    if (!res.ok) throw new Error(`${method} ${p}: ${res.status} ${t}`);
    return t ? JSON.parse(t) : null;
  };
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'auto-continue', [proj]);

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) { const e = p.exceptionDetails.exception?.description || p.exceptionDetails.text; errors.push(e); console.error('  ! 页面异常：' + e); } });
  page.on('Runtime.consoleAPICalled', (p) => { if (p.type === 'error') { const e = 'console.error: ' + p.args.map((a) => a.value ?? a.description).join(' '); errors.push(e); console.error('  ! ' + e); } });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  const size = (w) => page.send('Emulation.setDeviceMetricsOverride', { width: w, height: 800, deviceScaleFactor: 1, mobile: false });
  await size(1280);
  async function until(js, msg, timeout = 20000) {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(100);
    }
    const state = await ev(`JSON.stringify({ready: document.documentElement.dataset.ready, body: document.body?.innerText?.slice(0, 300)})`).catch((e) => e.message);
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}；页面：${state}；异常：${errors.join(' | ') || '无'}）`);
  }
  let step = 0;
  const shot = async (name) => {
    const r = await page.send('Page.captureScreenshot', { format: 'png' });
    const file = path.join(SHOTS, `${String(++step).padStart(2, '0')}-${name}.png`);
    fs.writeFileSync(file, Buffer.from(r.data, 'base64'));
    console.log('  📷', file);
    return file;
  };
  const launch = async () => {
    const term = await api('POST', '/api/agents', { ws: ws.id, cwd: proj, profile: 'Fake' });
    const runID = term.agent.run;
    const manifest = JSON.parse(fs.readFileSync(path.join(base, 'state', 'loom', 'sessions', runID, 'manifest.json'), 'utf8'));
    const hookEnv = { ...env, LOOM_RUN_ID: runID, LOOM_LAUNCH_ID: manifest.launch_id };
    const hook = (body) => {
      const h = spawnSync(loomd, ['hook'], { env: hookEnv, input: JSON.stringify(body), encoding: 'utf8' });
      if (h.status !== 0) throw new Error('hook: ' + h.stdout + h.stderr);
    };
    return { run: runID, sid: manifest.root_session_id, hook };
  };
  const transcriptPath = (sid, cwd = proj) => path.join(HOME, '.claude', 'projects', cwd.replace(/[^A-Za-z0-9]/g, '-'), sid + '.jsonl');
  const appendTranscript = (sid, lines) => {
    const p = transcriptPath(sid);
    fs.mkdirSync(path.dirname(p), { recursive: true });
    fs.appendFileSync(p, lines.map((l) => JSON.stringify(l)).join('\n') + '\n');
  };
  const card = () => api('GET', `/api/agents?ws=${ws.id}`).then((l) => l[0]);
  const waitState = async (want, extra = () => true) => {
    const t0 = Date.now();
    for (;;) {
      const c = await card();
      if (c && c.state === want && extra(c)) return c;
      if (Date.now() - t0 > 20000) throw new Error(`等待状态 ${want} 超时，当前 ${JSON.stringify(c)}`);
      await sleep(150);
    }
  };
  const waitPlan = async (n) => {
    const t0 = Date.now();
    for (;;) {
      const c = await card();
      if (c?.plan?.total === n) return c;
      if (Date.now() - t0 > 20000) throw new Error(`等待计划 ${n} 项超时，当前 ${JSON.stringify(c?.plan)}`);
      await sleep(150);
    }
  };
  const waitLog = async (n, timeout = 15000) => {
    const t0 = Date.now();
    while (Date.now() - t0 < timeout) {
      if (logLines().length >= n) return logLines();
      await sleep(100);
    }
    throw new Error(`等待第 ${n} 条「继续」超时：${JSON.stringify(logLines())}`);
  };

  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  if (await ev(`__loom.app.wsId !== ${JSON.stringify(ws.id)}`)) await ev(`__loom.switchWorkspace(${JSON.stringify(ws.id)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(ws.id)}`, '切到测试工作区');

  await api('PUT', '/api/agents/continue/settings', { plan: true, planLimit: 3 });
  const a = await launch();
  a.hook({ hook_event_name: 'SessionStart', session_id: a.sid, source: 'startup' });
  appendTranscript(a.sid, [
    { type: 'user', timestamp: new Date().toISOString(), uuid: uuid(), message: { role: 'user', content: '开始' } },
    { type: 'assistant', timestamp: new Date().toISOString(), uuid: uuid(),
      message: { role: 'assistant', stop_reason: 'tool_use', content: [{ type: 'tool_use', id: 'todo-1', name: 'TodoWrite', input: { todos: [
        { content: '步骤一', status: 'pending', activeForm: '正在步骤一' },
        { content: '步骤二', status: 'pending', activeForm: '正在步骤二' },
      ] } }] } },
  ]);
  // The transcript must exist before the hook that marks the turn active:
  // a newer native record would supersede the hook's timestamp.
  await waitPlan(2);
  a.hook({ hook_event_name: 'UserPromptSubmit', session_id: a.sid });
  await waitState('working', (c) => c.plan?.total === 2);

  a.hook({ hook_event_name: 'Stop', session_id: a.sid });
  const first = (await waitLog(1))[0];
  // FT100-04: not a bare 「继续」 but when it stopped and what is left.
  // Through Deliver (FT154-01): one bracketed paste, the Enter after it.
  ok(/^\x1b\[200~上一轮在 \d{2}:\d{2} 停下时计划还有 \d+ 步没做完（不是我让你停的），请接着做计划里剩下的步骤\x1b\[201~$/.test(first), `续跑句说明停下时间和剩余步骤，作为一次粘贴写入：${JSON.stringify(first)}`);
  await waitState('done');
  let c = await card();
  ok(c.continue.plan.sent === 1 && c.continue.plan.limit === 3, '计划未完成时自动发送「继续」，计数 1/3');
  await until(`[...document.querySelectorAll('.t-row.agent-row .continue-chip')].some((n) => n.textContent.includes('1/3'))`, '侧栏显示 续跑 1/3');

  // The agent works 20 seconds and stops again, still inside the shared 60s
  // cooldown. The stop must not be claimed; a deferred retry delivers the
  // second 「继续」 when the cooldown ends.
  await sleep(2000);
  a.hook({ hook_event_name: 'UserPromptSubmit', session_id: a.sid });
  await waitState('working');
  a.hook({ hook_event_name: 'Stop', session_id: a.sid });
  await waitState('done');
  await sleep(1000);
  ok(logLines().length === 1, '冷却期内再次停下没有立即发送');
  c = await card();
  ok(c.continue.plan.sent === 1, '冷却期内停下没有被认领');
  console.log('  等待冷却结束后的自动重试…');
  await waitLog(2, 75000);
  await waitState('done');
  c = await card();
  ok(c.continue.plan.sent === 2, '没有进展的第二次续跑在冷却结束后计数 2/3');

  a.hook({ hook_event_name: 'UserPromptSubmit', session_id: a.sid });
  await waitState('working');
  a.hook({ hook_event_name: 'Stop', session_id: a.sid });
  await waitState('done', (x) => x.continue?.plan?.status === 'stopped');
  c = await card();
  ok(c.continue.plan.reason.includes('计划未推进'), '连续两次没有进展后停止：' + c.continue.plan.reason);
  await sleep(500);
  ok(logLines().length === 2, '停止后不再写第三次「继续」');

  await ev(`__loom.agents.openDrawer(${JSON.stringify(a.run)})`);
  await until(`document.querySelector('.agent-session-pane .dr-continue')`, '打开 Agent 面板');
  const flags = await ev(`[...document.querySelectorAll('.agent-session-pane .dr-continue .switch')].map((s) => s.getAttribute('aria-checked'))`);
  const direct = await api('GET', `/api/agents/${a.run}/continue`);
  console.log('  switches', flags, 'api', JSON.stringify(direct.plan));
  ok(flags.length === 1 && flags[0] === 'true', '单 Agent 开关反映全局已开启');
  // FT50-01: each automatic 续跑 was recorded by loomd before it was typed,
  // with the sentence it typed (FT100-04).
  const records = (await api('GET', `/api/agents/${a.run}`)).autoInputs || [];
  ok(records.length === 2 && records.every((r) => r.reason === 'plan_continue' && r.text.startsWith('上一轮在 ') && r.text.includes('计划还有')), '两次自动续跑都留了 plan_continue 记录，记的是写入的续跑句');
  // The records row comes with the run's detail, which the drawer loads after it opens.
  ok(await until(`document.querySelector('.agent-session-pane .dc-auto')?.textContent === 'Argo 替你续跑过 2 次'`, '面板显示「Argo 替你续跑过 2 次」'), '面板显示「Argo 替你续跑过 2 次」');
  await shot('1280-plan-stopped-drawer');
  await size(900);
  await sleep(300);
  await shot('900-plan-stopped-drawer');
  await size(1280);
  await ev(`__loom.agents.closeDrawer()`);

  ok(errors.length === 0, '页面没有 JS 异常' + (errors.length ? '：' + errors.join(' | ') : ''));
  console.log('全部通过');
  if (KEEP) console.log('保留目录：' + base);
} finally {
  const owned = recordOwned(env);
  try { run('stop'); } catch { /* ignore */ }
  await stopOwned(owned, env);
  if (chrome) await chrome.close();
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true, maxRetries: 10, retryDelay: 200 });
}
