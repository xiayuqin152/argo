#!/usr/bin/env node
// Private daemon + real PTYs + native fake CLI transcripts. No model or network.
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import assert from 'node:assert/strict';
import { randomUUID } from 'node:crypto';
import { pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { loomdBinary, trackTestEnv, shotsDir, chromePath, recordOwned, stopOwned, runMarker, opt } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { provideRipgrep, safePath } from './safe-path.mjs';
import { observePageExceptions } from './page-engine.mjs';

const argv = process.argv.slice(2), shots = shotsDir(argv, '/tmp/argo-verify-1110/feat-review-debate/browser');
const base = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-debate-'));
const env = Object.fromEntries(Object.entries(process.env).filter(([k]) => !/^(LOOM_|ARGO_|CLAUDE_CONFIG_DIR$|CODEX_HOME$|GIT_)/.test(k)));
Object.assign(env, { ...runMarker(),
  HOME: `${base}/home`, XDG_CONFIG_HOME: `${base}/config`, XDG_STATE_HOME: `${base}/state`, XDG_CACHE_HOME: `${base}/cache`, XDG_DATA_HOME: `${base}/data`, XDG_RUNTIME_DIR: `${base}/runtime`,
  LOOM_CLI_PATH: `${base}/bin`, SHELL: '/bin/bash', LANG: 'C.UTF-8', PATH: safePath(`${base}/bin`),
});
for (const k of ['http_proxy', 'https_proxy', 'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'all_proxy']) delete env[k];
for (const p of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_CACHE_HOME, env.XDG_DATA_HOME, env.XDG_RUNTIME_DIR, `${base}/bin`, `${env.XDG_CONFIG_HOME}/loom`, `${base}/author-ctl`, `${base}/reviewer-ctl`]) fs.mkdirSync(p, { recursive: true, mode: 0o700 });
provideRipgrep(env.HOME);
// Optional editor dependencies are outside this scenario; fail downloads locally.
Object.assign(env, { HTTP_PROXY: 'http://127.0.0.1:1', HTTPS_PROXY: 'http://127.0.0.1:1', NO_PROXY: '127.0.0.1,localhost,::1' });
trackTestEnv(env);
const bin = loomdBinary(argv, base), dev = path.dirname(new URL(import.meta.url).pathname);
fs.symlinkSync(bin, `${base}/bin/argo-cli`);
for (const [command, role] of [['claude', 'author'], ['fake-reviewer', 'reviewer']]) {
  // Keep the shell wrapper in the foreground chain for hand-started discovery.
  fs.writeFileSync(`${base}/bin/${command}`, `#!/bin/bash\nexport FAKE_COLLAPSE_PASTE=1 FAKE_NAME=${command} FAKE_CTL=${base}/${role}-ctl FAKE_SCENARIO=${base}/${role}.json FAKE_LEDGER=${base}/ledger.jsonl FAKE_LOOMD=${bin}\n${JSON.stringify(process.execPath)} ${JSON.stringify(path.join(dev, 'fake-agent.mjs'))} "$@"\n`, { mode: 0o755 });
}
const brief = '需求：限流；用户已确认：“只改 rate.js”。已知取舍：单进程计数。改动范围：rate.js。';
fs.writeFileSync(`${base}/author.json`, JSON.stringify([
  { when: '【对抗审阅 · 简报请求】', reply: brief },
  { when: '第 1 轮 · 来自审阅方', reply: '[F1][接受] 已改：rate.js:1 校验上限。\n[F2][反驳] 单进程已确认，依据 rate.js:1。', edit: ['rate.js', 'export const limit = 10;\n'] },
  { when: '第 2 轮 · 来自审阅方', reply: '[F3][接受] 已改：rate.js:1 的上限。\n[F2][反驳] 同上，待用户裁决。', edit: ['rate.js', 'export const limit = 9;\n'] },
]));
fs.writeFileSync(`${base}/reviewer.json`, JSON.stringify([
  { when: '审阅任务】', reply: '[F1][阻塞] rate.js:1 缺上限。\n[F2][阻塞] rate.js:1 存在竞争。\n[F4][建议] rate.js:1 补注释。', hold: 'first-review' },
  { when: '第 1 轮 · 来自作者', reply: '[F1][撤回] 上限已补。\n[F2][坚持] rate.js:1 的竞争待裁决。\n[F3][阻塞] rate.js:1 上限应为 9。' },
]));
fs.writeFileSync(`${env.XDG_CONFIG_HOME}/loom/config.json`, JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, profiles: [
  { name: 'Author', engine: 'claude', command: 'claude' }, { name: 'Reviewer', engine: 'claude', command: 'fake-reviewer' },
] }), { mode: 0o600 });
const port = await freePort(), log = fs.openSync(`${base}/daemon.log`, 'w');
const serve = spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', log, log] });
const checks = [], errors = [], diagnostics = [], evidence = [];
const ok = (value, label) => { assert.ok(value, label); checks.push(label); console.log('PASS', label); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(fn, label, timeout = 40000) { const end = Date.now() + timeout; let last; while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(80); } throw Error(`${label}: ${last}`); }
let auth, browser, page;
const api = async (method, p, body) => { const r = await fetch(`http://127.0.0.1:${port}${p}`, { method, headers: auth, ...(body !== undefined ? { body: JSON.stringify(body) } : {}) }); const text = await r.text(); if (!r.ok) throw Error(`${method} ${p}: ${r.status} ${text}`); return text ? JSON.parse(text) : null; };
const records = (ws) => api('GET', `/api/workspaces/${ws}/review-debates`).then((r) => r.items);
const send = (terminal, data, submit = false) => api('POST', `/api/terminals/${terminal}/input`, { data: submit ? `\x1b[200~${data}\x1b[201~` : data, submit });
const nativeTurns = (root, sid) => {
  const file = `${env.HOME}/.claude/projects/${root.replace(/[^\p{L}\p{N}]/gu, '-')}/${sid}.jsonl`;
  return fs.existsSync(file) ? fs.readFileSync(file, 'utf8').trim().split('\n').filter(Boolean).map((s) => JSON.parse(s)) : [];
};

try {
  await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`), 'private token');
  const token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim();
  auth = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'private daemon');
  const pw = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href);
  const engine = opt(argv, '--engine', 'chromium');
  browser = await pw[engine].launch({ env, headless: true, ...(engine === 'chromium' ? { executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu'] } : {}) });
  const context = await browser.newContext({ viewport: { width: 1600, height: 1050 } });
  page = await context.newPage();
  // WPE also reports caught fetch failures during reload through pageerror.
  // Keep those diagnostics and assert the shared native uncaught-event stream.
  page.on('pageerror', (e) => diagnostics.push(e.stack || e.message));
  page.on('crash', () => errors.push('browser page crashed'));
  await observePageExceptions(page, ({ exceptionDetails: d }) => errors.push(d.exception?.description || d.text));
  await page.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`);
  await page.waitForFunction(() => document.documentElement.dataset.ready === '1');

  await page.evaluate(async () => (await import('/js/settings.js')).openSettings('automation'));
  const settings = page.locator('.debate-settings:visible');
  await settings.getByLabel('最多轮数（全局默认）').waitFor();
  ok(await settings.getByLabel('最多轮数（全局默认）').inputValue() === '3' && await settings.getByLabel('连续无新阻塞轮数（全局默认）').inputValue() === '1' && !await settings.getByLabel('建议类也来回辩（全局默认）').isChecked(), 'economical global defaults 3 / 1 / false');
  await settings.getByLabel('最多轮数（全局默认）').fill('2');
  await settings.getByLabel('连续无新阻塞轮数（全局默认）').fill('3');
  await settings.getByRole('button', { name: '保存对抗审阅默认设置' }).click();
  await until(async () => (await api('GET', '/api/review-debates/settings')).maxRounds === 2, 'saved defaults');
  await page.evaluate(async () => (await import('/js/settings.js')).closeSettings());

  for (const mode of (argv.includes('--mode') ? [argv[argv.indexOf('--mode') + 1]] : ['managed', 'unmanaged'])) {
    fs.rmSync(`${base}/reviewer-ctl/first-review`, { force: true });
    const root = `${base}/${mode}`;
    fs.mkdirSync(root);
    for (const args of [['init', '-b', 'main'], ['-c', 'user.name=fixture', '-c', 'user.email=fixture@invalid', 'commit', '--allow-empty', '-m', 'base']]) execFileSync('git', args, { cwd: root, env, stdio: 'pipe' });
    fs.writeFileSync(`${root}/rate.js`, 'export const limit = Infinity;\n');
    const ws = await createProjectFixture((p, b, m) => api(m, p, b), `Debate ${mode}`, [root]);
    await page.reload();
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
    await page.evaluate((id) => __loom.switchWorkspace(id), ws.id);
    let author, sid;
    if (mode === 'managed') {
      author = await page.evaluate(async (root) => {
        const t = await __loom.term.newAgent('Author', root);
        return { id: t.id, run: t.agent.run };
      }, root);
    } else {
      author = await api('POST', '/api/terminals', { ws: ws.id, cwd: root, cols: 100, rows: 30 });
      sid = randomUUID();
      await send(author.id, `${base}/bin/claude --session-id ${sid}`, true);
      await page.evaluate(async ({ id }) => { const info = await __loom.hostApi(__loom.activeHostID()).terminal(id); __loom.term.adoptTerminal(info, { focus: true }); }, author);
    }
    await until(() => page.evaluate((id) => { const b = __loom.term.paneOf(id)?.term?.buffer?.active; if (!b) return false; for (let i = 0; i < b.length; i++) if (b.getLine(i)?.translateToString(true).includes('FAKE-SESSION-READY')) return true; return false; }, author.id), `${mode} real terminal`);
    await send(author.id, '实现需求', true);
    await until(async () => {
      const t = await api('GET', `/api/terminals/${author.id}`);
      return mode === 'managed' ? (await api('GET', `/api/agents/${author.run}/answer`)).text : t.unmanaged?.state === 'done';
    }, `${mode} first native turn`);
    await page.evaluate((id) => __loom.term.focusTerminal(id), author.id);
    const pane = page.locator(`.pane-term[data-term="${author.id}"]`);
    await pane.getByRole('button', { name: '会话操作', exact: true }).click();
    await page.getByRole('menuitem', { name: '对抗审阅…', exact: true }).click();
    const form = page.getByRole('dialog', { name: '发起对抗审阅', exact: true });
    await form.getByLabel('审阅方 CLI 配置').selectOption('Reviewer');
    ok(await form.getByLabel('最多轮数', { exact: true }).inputValue() === '2' && await form.getByLabel('连续无新阻塞轮数', { exact: true }).inputValue() === '3', `${mode}: new debate uses saved defaults`);
    await form.getByRole('button', { name: '准备决策简报' }).click();
    const confirm = page.getByRole('dialog', { name: '确认决策简报', exact: true });
    await until(async () => (await confirm.getByLabel('决策简报', { exact: true }).inputValue()).includes('只改 rate.js'), `${mode} generated brief displayed`);
    let d = (await records(ws.id))[0];
    ok(d.status === 'brief-ready' && !d.reviewer.run && (await api('GET', `/api/agents?ws=${ws.id}`)).length === (mode === 'managed' ? 1 : 0), `${mode}: no reviewer before human confirmation`);
    const edited = brief + '\n用户编辑：保留已确认取舍，不争论命名。';
    await confirm.getByLabel('决策简报', { exact: true }).fill(edited);
    await confirm.getByRole('button', { name: '确认简报并启动审阅方' }).click();
    await confirm.waitFor({ state: 'detached' });
    d = await until(async () => { const x = (await records(ws.id))[0]; return x.reviewer.run && x; }, `${mode} reviewer launched`);
    const bar = page.locator(`.debate-bar[data-debate="${d.id}"]:visible`);
    await bar.waitFor();
    const reviewer = await api('GET', `/api/agents/${d.reviewer.run}`);
    ok(d.reviewer.readonly && (reviewer.autonomy || reviewer.manifest?.autonomy) === 'readonly', `${mode}: reviewer permission is readonly`);
    await until(() => page.evaluate(({ a, b }) => {
      const tab = __loom.term.tabOfPane(`terminal:${a}`);
      return tab?.tree?.d === 'h' && tab.tree.a.id === a && tab.tree.b.id === b && document.querySelectorAll('.term-tabview:not([hidden]) .xterm').length === 2;
    }, { a: author.id, b: d.reviewer.terminal }), `${mode} two real side-by-side xterms`);
    ok(true, `${mode}: author left, reviewer right in one tab`);
    await bar.getByRole('button', { name: '暂停', exact: true }).click();
    await until(async () => (await records(ws.id))[0].status === 'paused', 'pause recorded');
    fs.writeFileSync(`${base}/reviewer-ctl/first-review`, 'release');
    await sleep(1800);
    ok(((await records(ws.id))[0].disputes?.length || 0) === 0, `${mode}: pause holds completed reviewer turn`);

    let composer;
    if (mode === 'managed') {
      await page.evaluate(async (id) => (await import('/js/delivery.js')).toggleComposer(id, true), author.id);
      composer = pane.locator('.dq-input');
      await composer.fill('我自己的页面草稿');
    } else await send(author.id, '我的终端草稿');
    await bar.getByRole('button', { name: '继续', exact: true }).click();
    await until(async () => (await records(ws.id))[0].disputes?.length === 3, 'reviewer issues collected');
    await until(async () => (await records(ws.id))[0].held?.includes(mode === 'managed' ? '草稿' : '输入框'), `${mode} draft hold reason`);
    d = (await records(ws.id))[0];
    ok(d.round === 1 && d.summary.accepted.length === 0 && (mode === 'managed' ? (await composer.inputValue()) === '我自己的页面草稿' && d.held?.includes('草稿') : d.held?.includes('输入框')), `${mode}: user draft holds relay without typing`);
    await page.screenshot({ path: `${shots}/${mode}-draft-held.png` });
    if (composer) await composer.fill(''); else await send(author.id, '\x15');
    d = await until(async () => { const x = (await records(ws.id))[0]; return x.status === 'stopped' && x; }, `${mode} two rounds stop`, 60000);
    ok(d.round === 2 && d.stop.reason === 'maxRounds' && d.summary.disputed.some((x) => x.id === 'F2') && d.summary.accepted.some((x) => x.id === 'F3') && d.summary.withdrawn.some((x) => x.id === 'F1'), `${mode}: two-round relay and grouped summary`);
    ok(fs.readFileSync(`${root}/rate.js`, 'utf8') === 'export const limit = 9;\n', `${mode}: author edits the actual worktree during debate`);
    const q = (await api('GET', '/api/attention')).waiting.filter((q) => q.run === `debate:${d.id}`);
    ok(q.length === 1 && (await api('GET', '/api/attention')).waiting.find((x) => x.run === q[0].run)?.questionID === q[0].questionID, `${mode}: one stable native notification entry`);
    const reviewerManifest = JSON.parse(fs.readFileSync(`${env.XDG_STATE_HOME}/loom/sessions/${d.reviewer.run}/manifest.json`, 'utf8'));
    const reviewTurns = nativeTurns(root, reviewerManifest.root_session_id).filter((t) => t.type === 'user' && typeof t.message?.content === 'string');
    ok(reviewTurns.length === 2 && reviewTurns[0].message.content.includes(edited) && !reviewTurns[1].message.content.includes(edited), `${mode}: edited brief only sent once, later relay has new answer`);
    await page.reload();
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
    if (await page.evaluate((id) => __loom.app.wsId !== id, ws.id)) await page.evaluate((id) => __loom.switchWorkspace(id), ws.id);
    await page.evaluate((id) => __loom.term.focusTerminal(id), author.id);
    const restoredBar = page.locator(`.debate-bar[data-debate="${d.id}"]:visible`);
    await restoredBar.getByRole('button', { name: '我来裁决' }).click();
    await restoredBar.locator('.debate-issue[data-issue="F2"]').getByRole('button', { name: '驳回', exact: true }).click();
    await until(async () => (await records(ws.id))[0].summary.adjudicated.some((x) => x.id === 'F2' && x.status === 'dismissed'), 'verdict persisted');
    await until(async () => !(await api('GET', '/api/attention')).waiting.some((q) => q.run === `debate:${d.id}`), 'ruling clears notification');
    await until(async () => {
      const a = await api('GET', `/api/agents/${d.reviewer.run}/answer`);
      return a.prompt?.text.includes('用户裁决');
    }, 'ruling reaches reviewer');
    ok(true, `${mode}: reload restores status and human verdict reaches participants`);
    await page.screenshot({ path: `${shots}/${mode}-summary-verdict.png` });
    evidence.push((await records(ws.id))[0]);

    // Exercise the CLI from inside its author process, so the control socket
    // resolves the real write-own-ws identity (not an HTTP test impersonation).
    const cliScript = `${base}/cli-${mode}.sh`, cliOut = `${base}/cli-${mode}.jsonl`;
    fs.writeFileSync(`${base}/brief.txt`, brief);
    fs.writeFileSync(cliScript, `#!/bin/bash\nset -e\n${base}/bin/argo-cli review debate start --reviewer Reviewer --brief-file - --max-rounds 1 --quiet-rounds 2 --token-budget 5000 --argue-suggestions --json < ${base}/brief.txt > ${cliOut}.start\ndebate_id=$(${JSON.stringify(process.execPath)} -e 'console.log(JSON.parse(require("fs").readFileSync(process.argv[1],"utf8")).item.id)' ${cliOut}.start)\n${base}/bin/argo-cli review debate status "$debate_id" --json > ${cliOut}.status\n${base}/bin/argo-cli review debate stop "$debate_id" --json > ${cliOut}.stop\n`, { mode: 0o700 });
    const authorScenario = JSON.parse(fs.readFileSync(`${base}/author.json`, 'utf8')).filter((x) => x.when !== '运行作者CLI');
    authorScenario.push({ when: '运行作者CLI', run: ['/bin/bash', cliScript], reply: 'CLI 验收完成' });
    fs.writeFileSync(`${base}/author.json`, JSON.stringify(authorScenario));
    await until(async () => {
      const cards = await api('GET', `/api/agents?ws=${ws.id}`);
      return mode === 'managed' ? cards.find((x) => x.run === author.run)?.state === 'done' : (await api('GET', `/api/terminals/${author.id}`)).unmanaged?.state === 'done';
    }, 'author idle after ruling');
    await send(author.id, '运行作者CLI', true);
    await until(() => fs.existsSync(cliOut + '.stop') && fs.readFileSync(cliOut + '.stop', 'utf8').includes('stopped'), `${mode} CLI start/status/stop`, 80000);
    const cliRows = ['start', 'status', 'stop'].map((s) => JSON.parse(fs.readFileSync(cliOut + '.' + s, 'utf8')));
    ok(cliRows[0].item.config.maxRounds === 1 && cliRows[0].item.config.quietRounds === 2 && cliRows[0].item.config.argueSuggestions && cliRows[0].item.config.tokenBudget === 5000 && cliRows[2].item.status === 'stopped' && !cliRows[2].item.reviewer.run, `${mode}: author CLI flags, own identity and brief gate`);
    fs.writeFileSync(`${shots}/${mode}-cli.json`, JSON.stringify(cliRows, null, 2));
  }
  ok(errors.length === 0, 'no browser runtime errors');
} catch (e) {
  errors.push(e.stack); console.error(e.stack); process.exitCode = 1;
  if (auth) { fs.writeFileSync(`${shots}/failure-terminals.json`, JSON.stringify(await api('GET', '/api/terminals'), null, 2)); const file=`${env.XDG_STATE_HOME}/loom/review-debates.json`; if(fs.existsSync(file)) fs.copyFileSync(file, `${shots}/failure-records.json`); }
  if (page) { fs.writeFileSync(`${shots}/failure-screens.json`, JSON.stringify(await page.evaluate(() => [...__loom.app.terms.keys()].map((id) => { const b = __loom.term.paneOf(id)?.term?.buffer?.active; const rows=[]; if(b) for(let i=0;i<b.length;i++) rows.push(b.getLine(i)?.translateToString(true)); return {id,x:b?.cursorX,y:b?.cursorY,base:b?.baseY,rows}; })), null, 2)); await page.screenshot({ path: `${shots}/failure.png` }); fs.writeFileSync(`${shots}/failure-dom.txt`, await page.locator('body').innerText()); }
} finally {
  fs.writeFileSync(`${shots}/e2e-result.json`, JSON.stringify({ checks, errors, diagnostics, evidence }, null, 2));
  if (browser) await browser.close();
  const owned = recordOwned(env);
  try { execFileSync(bin, ['stop'], { env, timeout: 10000, stdio: 'pipe' }); } catch { /* private processes reaped below */ }
  const residualPIDs = await stopOwned(owned, env);
  fs.writeFileSync(`${shots}/cleanup.json`, JSON.stringify({ privateState: env.XDG_STATE_HOME, residualPIDs }, null, 2));
  if (residualPIDs.length) process.exitCode = 1;
  if (fs.existsSync(`${base}/ledger.jsonl`)) fs.copyFileSync(`${base}/ledger.jsonl`, `${shots}/tokens.jsonl`);
  if (process.exitCode) { fs.copyFileSync(`${base}/daemon.log`, `${shots}/daemon-failure.log`); for (const f of fs.readdirSync(base).filter((s) => s.startsWith('cli-') || s.endsWith('.json'))) if (fs.statSync(`${base}/${f}`).isFile()) fs.copyFileSync(`${base}/${f}`, `${shots}/${f}`); }
  if (!argv.includes('--keep')) fs.rmSync(base, { recursive: true, force: true });
}
