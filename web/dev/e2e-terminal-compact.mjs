// 「现在压缩」 for a Claude Code / Codex started by hand in a terminal: a private
// daemon, fake CLIs that write native transcripts, a real Chromium page.
// Never touches real Agent homes.
import fs from 'node:fs';
import assert from 'node:assert/strict';
import { spawn, execFileSync } from 'node:child_process';
import { pathToFileURL } from 'node:url';
import { chromePath, loomdBinary, opt, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { freePort } from './cdp.mjs';
import { disposeAll, ownedTempDir, registerDisposer, registerProcess } from './test-resources.mjs';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2), shots = opt(argv, '--shots', '/tmp/argo-terminal-compact');
const browserEngine = opt(argv, '--engine', 'chromium');
if (!['chromium', 'webkit'].includes(browserEngine)) throw new Error(`--engine 需要 chromium|webkit，收到 ${browserEngine}`);
fs.mkdirSync(shots, { recursive: true });
const base = ownedTempDir('argo-terminal-compact-e2e-'), env = { ...process.env };
for (const k of Object.keys(env)) if (/^(LOOM_|ORCA_|CODEX_HOME$|CLAUDE_CONFIG_DIR$|ARGO_CLI_COMMAND$|http_proxy$|https_proxy$|all_proxy$|HTTP_PROXY$|HTTPS_PROXY$|ALL_PROXY$)/.test(k)) delete env[k];
Object.assign(env, { HOME: `${base}/home`, XDG_CONFIG_HOME: `${base}/config`, XDG_STATE_HOME: `${base}/state`, XDG_CACHE_HOME: `${base}/cache`, XDG_DATA_HOME: `${base}/data`, XDG_RUNTIME_DIR: `${base}/runtime`, SHELL: '/bin/bash', LANG: 'C.UTF-8', PATH: safePath(`${base}/bin`), LOOM_CLI_PATH: `${base}/bin` });
for (const d of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_CACHE_HOME, env.XDG_DATA_HOME, env.XDG_RUNTIME_DIR, `${base}/bin`, `${base}/transcripts`, `${env.XDG_CONFIG_HOME}/loom`]) fs.mkdirSync(d, { recursive: true });
trackTestEnv(env);
const bin = loomdBinary(argv, base), root = `${base}/project`;
fs.mkdirSync(root);
const q = (s) => `'${String(s).replaceAll("'", "'\\''")}'`;
const SESSIONS = { claude: '11111111-2222-4333-8444-555555555555', codex: 'aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee' };
// The fake CLI reports its state the way a real one does (OSC 7501), appends
// native accounting to its transcript, and logs every line it is given.
// Commands: big (230000 tokens), done, work, draft, ask; /compact drops the
// context to 20000 like a finished compaction would.
for (const engine of ['claude', 'codex']) {
  const transcript = `${base}/transcripts/${engine}-${SESSIONS[engine]}.jsonl`;
  const meta = engine === 'claude' ? { type: 'ai-title', sessionId: SESSIONS[engine], cwd: root, aiTitle: 'Compact fixture' } : { type: 'session_meta', payload: { id: SESSIONS[engine], cwd: root } };
  fs.writeFileSync(transcript, JSON.stringify(meta) + '\n');
  const account = engine === 'claude'
    ? `printf '{"type":"assistant","timestamp":"%s","message":{"role":"assistant","model":"fixture-model","content":[{"type":"text","text":"完成"}],"usage":{"input_tokens":0,"cache_read_input_tokens":%s,"output_tokens":0}}}\\n{"type":"system","subtype":"turn_duration","timestamp":"%s"}\\n' "$at" "$1" "$at" >&3`
    : `printf '{"type":"event_msg","timestamp":"%s","payload":{"type":"token_count","info":{"last_token_usage":{"total_tokens":%s},"model_context_window":258400}}}\\n' "$at" "$1" >&3`;
  fs.writeFileSync(`${base}/bin/${engine}`, `#!/bin/bash
if [[ "$1" != --fixture-native ]]; then echo 'Native compact fixture 1.0'; exit 0; fi
stty -echo
exec 3>>${q(transcript)}
mark=${engine === 'claude' ? '❯' : '›'}
start=$(printf '\\033[200~'); end=$(printf '\\033[201~')
st() { printf '\\033]7501;state=%s:app=claude-code%s\\033\\\\' "$1" "$2"; }
draw() { printf '\\033[2J\\033[H%s\\r\\n%s ' "$1" "$mark"; }
account() { at=$(date -u +%Y-%m-%dT%H:%M:%S.%NZ); ${account}; }
draw 'Ready'; account 20000; st done
while IFS= read -r line; do
 line=\${line#"$start"}; line=\${line%"$end"}
 printf '%s\\n' "$line" >> ${q(`${base}/${engine}-input.log`)}
 case "$line" in
 big) account 230000; draw '处理完成。'; st done ;;
 done) draw '处理完成。'; st done ;;
 work) st working; draw '• Working (3s • esc to interrupt)' ;;
 draft) draw '处理完成。'; printf '用户草稿' ;;
 /compact) account 20000; draw '已压缩'; st done ;;
 esac
done
`, { mode: 0o755 });
}
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ ext: false, gateway: { listen: '127.0.0.1:0' } }));
const port = await freePort(), daemonLog = fs.openSync(`${base}/daemon.log`, 'a');
let auth, browser, daemon, daemonClosed, daemonIdentity, residual = null;
const cleanup = registerDisposer(async () => disposeAll([
  () => browser?.close(),
  async () => {
    residual = await stopOwned(new Map([...recordOwned(env), ...(daemonIdentity ? [[daemonIdentity.pid, daemonIdentity]] : [])]), env);
    await daemonClosed;
  },
]));
const checks = [], errors = [], sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(fn, label, timeout = 30000) { let last; const end = Date.now() + timeout; while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(50); } throw new Error(`${label}: ${JSON.stringify(last)}`); }
const api = async (method, p, body) => { const r = await fetch(`http://127.0.0.1:${port}${p}`, { method, headers: auth, body: body === undefined ? undefined : JSON.stringify(body) }); if (!r.ok) throw new Error(`${method} ${p}: ${r.status} ${await r.text()}`); return r.json(); };
const ok = (v, text) => { assert.ok(v, text); checks.push(text); console.log('PASS', text); };
const typed = (engine) => { try { return fs.readFileSync(`${base}/${engine}-input.log`, 'utf8').split('\n').filter((l) => l === '/compact').length; } catch { return 0; } };
const unmanaged = async (t) => (await api('GET', `/api/terminals/${t.id}`)).unmanaged;
try {
  daemon = spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', daemonLog, daemonLog] });
  daemonClosed = new Promise((resolve, reject) => { daemon.once('close', resolve); daemon.once('error', reject); });
  daemonIdentity = registerProcess(daemon, env);
  fs.closeSync(daemonLog);
  await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`), 'private token');
  const token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim();
  auth = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'private daemon');
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'Compact project', [root]);
  const terms = {};
  for (const engine of ['claude', 'codex']) {
    const t = await api('POST', '/api/terminals', { ws: ws.id, cwd: root, context: `root:${root}`, cols: 120, rows: 30 });
    await api('POST', `/api/terminals/${t.id}/input`, { data: `${q(`${base}/bin/${engine}`)} --fixture-native\n` });
    await until(async () => { const u = await unmanaged(t); return u?.state === 'done' && u.session && u.usage?.context === 20000; }, `${engine} bound native session, calm context`);
    terms[engine] = t;
  }
  const imported = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href);
  const pw = imported.default?.webkit ? imported.default : imported;
  browser = browserEngine === 'webkit'
    ? await pw.webkit.launch({ headless: true, timeout: 60000 })
    : await pw.chromium.launch({ headless: true, executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu'] });
  const page = await browser.newPage({ viewport: { width: 1920, height: 1000 } });
  page.on('pageerror', (e) => errors.push(e.message));
  await page.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`);
  await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
  await page.evaluate((id) => __loom.switchWorkspace(id), ws.id);
  const pane = (t) => page.locator(`.pane[data-term="${t.id}"]`);
  const compact = page.locator('.usage-pop .up-act button', { hasText: '现在压缩' });
  const toastText = () => page.locator('.toasts .toast').allTextContents();
  const openUsage = async (t) => {
    await page.evaluate((id) => __loom.term.focusTerminal(id), t.id);
    if (!await page.locator('.usage-pop').count()) await pane(t).locator('.pane-usage').click();
    await page.locator('.usage-pop').waitFor();
  };
  const closeUsage = async () => { if (await page.locator('.usage-pop').count()) await page.keyboard.press('Escape'); await until(async () => !(await page.locator('.usage-pop').count()), 'popover closed'); };

  for (const engine of ['claude', 'codex']) {
    const t = terms[engine];
    await page.evaluate((id) => __loom.term.focusTerminal(id), t.id);
    await pane(t).locator('.pane-usage').waitFor({ state: 'visible' });
    await openUsage(t);
    ok(await compact.count() === 0, `${engine}: 上下文 20000 token 不高时浮层没有「现在压缩」`);
    await closeUsage();

    // Context over the line, the turn ended: the card offers it.
    await api('POST', `/api/terminals/${t.id}/input`, { data: 'big\n' });
    await until(async () => (await unmanaged(t))?.usage?.context === 230000 && (await unmanaged(t)).state === 'done', `${engine} high context, finished turn`);
    await openUsage(t);
    await compact.waitFor();
    ok((await page.locator('.usage-pop .up-act .hint').innerText()).includes('自动压缩照常保留'), `${engine}: 浮层说明自动压缩照常保留、只是挪到回合之间`);
    for (const appearance of ['light', 'dark']) {
      await page.evaluate(async (mode) => {
        const { applyAppearance } = await import('/js/appearance.js');
        __loom.app.settings.uiAppearance = mode;
        applyAppearance();
      }, appearance);
      await until(() => page.evaluate((mode) => document.documentElement.getAttribute('data-theme') === mode, appearance), `${browserEngine} ${appearance} appearance`);
      await page.screenshot({ path: `${shots}/${browserEngine}-${engine}-${appearance}-offer.png` });
    }

    // The offer went stale without a popover refill: context is calm now, but
    // the native turn is still done. The refusal must not claim it is busy.
    await page.evaluate((id) => {
      const p = __loom.term.allPanes().find((pane) => pane.id === id);
      if (!p) throw new Error('terminal pane missing');
      const u = p.info.unmanaged;
      p.info = { ...p.info, unmanaged: { ...u, state: 'done', usage: { ...u.usage, context: 20000, level: 0, percent: 8 } } };
    }, t.id);
    const staleBefore = typed(engine);
    await compact.click();
    const stale = await page.locator('.toasts .toast', { hasText: '当前已不再满足压缩条件' }).innerText();
    ok(!stale.includes('不在空闲状态') && typed(engine) === staleBefore, `${engine}: 上下文下降且仍空闲时提示中性原因且不写入`);
    await closeUsage();
    await api('POST', `/api/terminals/${t.id}/input`, { data: 'big\n' });
    await until(async () => (await unmanaged(t))?.usage?.context === 230000 && (await unmanaged(t)).state === 'done', `${engine} high again after stale offer`);
    await openUsage(t);
    await compact.waitFor();

    // A draft in the CLI's input box: refused, with the reason, nothing typed.
    await api('POST', `/api/terminals/${t.id}/input`, { data: 'draft\n' });
    await sleep(500);
    const before = typed(engine);
    await compact.click();
    const refused = await page.locator('.toasts .toast', { hasText: '输入框里有内容' }).innerText();
    ok(!refused.includes('/api/'), `${engine}: 提示只说原因，不带接口路径`);
    await sleep(300);
    ok(typed(engine) === before, `${engine}: 输入框有草稿时点击不写入，并提示原因`);
    await page.screenshot({ path: `${shots}/${browserEngine}-${engine}-draft.png` });
    await closeUsage();

    // Back to an empty prompt, still high: one click types /compact once.
    await api('POST', `/api/terminals/${t.id}/input`, { data: 'done\n' });
    await until(async () => (await unmanaged(t))?.state === 'done', `${engine} done again`);
    await sleep(300);
    await openUsage(t);
    await compact.click();
    await until(() => typed(engine) === before + 1, `${engine}: /compact typed`);
    ok(true, `${engine}: 点一下，原生 CLI 收到一次 /compact`);
    await until(async () => (await unmanaged(t))?.usage?.context === 20000, `${engine} context dropped`);
    await closeUsage();
    await openUsage(t);
    await until(async () => await compact.count() === 0, `${engine}: 压缩后上下文降下来，按钮消失`);
    ok(true, `${engine}: 压缩后上下文降下来，按钮消失（再点不会重复压缩）`);
    await closeUsage();

    // The next turn is running: the card stops offering it.
    await api('POST', `/api/terminals/${t.id}/input`, { data: 'big\n' });
    await until(async () => (await unmanaged(t))?.usage?.context === 230000, `${engine} high again`);
    await api('POST', `/api/terminals/${t.id}/input`, { data: 'work\n' });
    await until(async () => (await unmanaged(t))?.state === 'working', `${engine} working`);
    await openUsage(t);
    await until(async () => await compact.count() === 0, `${engine}: 新一轮运行中浮层刷新后没有按钮`);
    ok(true, `${engine}: 新一轮运行中不提供「现在压缩」`);
    const res = await fetch(`http://127.0.0.1:${port}/api/terminals/${t.id}/compact`, { method: 'POST', headers: auth, body: '{}' });
    const body = await res.json();
    ok(res.status === 409 && body.error.includes('正在运行') && typed(engine) === before + 1, `${engine}: 直接调接口也被拒绝并说明原因，没有写入`);
    await closeUsage();
    await api('POST', `/api/terminals/${t.id}/input`, { data: 'done\n' });
  }
  ok(errors.length === 0, `${browserEngine} has no runtime errors`);
} catch (e) {
  errors.push(e.stack); console.error(e.stack); process.exitCode = 1;
  if (browser) await browser.contexts()[0]?.pages()[0]?.screenshot({ path: `${shots}/${browserEngine}-failure.png` });
} finally {
  try { await cleanup(); } catch (error) { errors.push(error.stack || String(error)); console.error(error); process.exitCode = 1; }
  fs.writeFileSync(`${shots}/result.json`, JSON.stringify({ browserEngine, checks, errors }, null, 2));
  fs.writeFileSync(`${shots}/cleanup.json`, JSON.stringify({ browserEngine, privateHome: env.HOME, residualPIDs: residual }, null, 2));
  if (process.exitCode) fs.copyFileSync(`${base}/daemon.log`, `${shots}/daemon-failure.log`);
  if (!argv.includes('--keep') && !process.exitCode) fs.rmSync(base, { recursive: true, force: true });
}
