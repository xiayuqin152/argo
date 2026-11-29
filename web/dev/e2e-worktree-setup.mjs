#!/usr/bin/env node
// Worktree initialisation and port segments against a real private loomd and
// Chromium (docs/api.md v1.43). Covers: settings dialog, a multi-repository
// task whose worktrees copy files and run the initialisation command, the
// ARGO_PORT variable inside a new terminal, the port preview worktree badge,
// and an Agent asked for before the initialisation finished (FT72-01/02):
// placeholder tab with clock/command/log, cancel, duplicate ＋, reload, the
// Agent taking the placeholder's slot and focus, and a failure shown in place
// with skip; FT128-03: the setup hint after 新建任务 / 添加仓库 for an
// unconfigured repository.
//
//   node web/dev/e2e-worktree-setup.mjs [--loomd <prebuilt>] [--shots <prefix>] [--keep]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { launchChrome, connectPage, freePort } from './cdp.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { loomdBinary, recordOwned, stopOwned, trackTestEnv } from './e2e-args.mjs';
import { safePath } from './safe-path.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const REPO = path.resolve(DIR, '..', '..');
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const SHOTS = opt('--shots', '/tmp/argo-feedback-20261101/worktree_setup-evidence/worktree-setup');
const KEEP = argv.includes('--keep');
fs.mkdirSync(path.dirname(SHOTS), { recursive: true });

const base = fs.realpathSync(fs.mkdtempSync('/tmp/loom-wt-setup-e2e-'));
const HOME = path.join(base, 'home');
const BIN = path.join(base, 'bin');
for (const d of [HOME, BIN, 'state', 'config/loom', 'cache', 'data', 'run'].map((d) => (path.isAbsolute(d) ? d : path.join(base, d)))) fs.mkdirSync(d, { recursive: true, mode: 0o700 });
const env = {};
for (const [k, v] of Object.entries(process.env)) {
  if (/^(LOOM_|ORCA_|VSCODE_|ELECTRON_|AGENTDESK_|TMUX|TERM_PROGRAM)/.test(k)) continue;
  if (/^(http_proxy|https_proxy|HTTP_PROXY|HTTPS_PROXY|all_proxy|ALL_PROXY|CLAUDE_CONFIG_DIR|CODEX_HOME)$/.test(k)) continue;
  env[k] = v;
}
Object.assign(env, {
  HOME, XDG_STATE_HOME: path.join(base, 'state'), XDG_CONFIG_HOME: path.join(base, 'config'),
  XDG_CACHE_HOME: path.join(base, 'cache'), XDG_DATA_HOME: path.join(base, 'data'),
  XDG_RUNTIME_DIR: path.join(base, 'run'), LOOM_CLI_PATH: BIN, SHELL: '/bin/sh',
  PATH: safePath(BIN),
});
let loomd = loomdBinary(argv, BIN);
loomd = fs.realpathSync(loomd);
trackTestEnv(env);
const run = (...args) => spawnSync(loomd, args, { env, encoding: 'utf8', timeout: 30000 });
const port = await freePort();
const BASE = `http://127.0.0.1:${port}`;

// Two main checkouts inside one Project; both get a worktree for the task.
const repos = {};
for (const name of ['a', 'b']) {
  const dir = path.join(base, 'repos', name, 'main');
  fs.mkdirSync(dir, { recursive: true });
  spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: dir, env });
  fs.writeFileSync(path.join(dir, 'README.md'), `# ${name}\n`);
  spawnSync('git', ['-c', 'user.email=t@e', '-c', 'user.name=t', 'add', '-A'], { cwd: dir, env });
  spawnSync('git', ['-c', 'user.email=t@e', '-c', 'user.name=t', 'commit', '-qm', 'init'], { cwd: dir, env });
  fs.writeFileSync(path.join(dir, '.env'), `REPO=${name.toUpperCase()}\n`);
  if (name === 'a') {
    for (const dep of ['clone-deps', 'shared-deps']) {
      fs.mkdirSync(path.join(dir, dep, 'pkg'), { recursive: true });
      fs.writeFileSync(path.join(dir, dep, 'pkg', 'index.js'), `${dep}\n`);
    }
  }
  repos[name] = dir;
}
// FT128-03: unconfigured repositories whose primary checkout has what a new
// worktree lacks. c: local files + node_modules; d: .venv only; e: a file
// named like a glob, for the 添加仓库 entry.
const hintFiles = { c: ['.env', '.env.docker', 'node_modules/x/index.js'], d: ['.venv/pyvenv.cfg'], e: ['.env[1]'] };
const hintLocks = { c: 'package-lock.json', d: 'uv.lock', e: 'README.md' };
for (const name of ['c', 'd', 'e']) {
  const dir = path.join(base, 'repos', name, 'main');
  fs.mkdirSync(dir, { recursive: true });
  spawnSync('git', ['init', '-q', '-b', 'main'], { cwd: dir, env });
  fs.writeFileSync(path.join(dir, hintLocks[name]), '{}\n');
  spawnSync('git', ['-c', 'user.email=t@e', '-c', 'user.name=t', 'add', '-A'], { cwd: dir, env });
  spawnSync('git', ['-c', 'user.email=t@e', '-c', 'user.name=t', 'commit', '-qm', 'init'], { cwd: dir, env });
  for (const f of hintFiles[name]) { fs.mkdirSync(path.dirname(path.join(dir, f)), { recursive: true }); fs.writeFileSync(path.join(dir, f), 'x\n'); }
  repos[name] = dir;
}
fs.writeFileSync(path.join(base, 'config', 'loom', 'config.json'), JSON.stringify({
  gateway: { listen: '127.0.0.1:0' },
  profiles: [{ name: 'Fake Agent', engine: 'other', command: '/bin/true', alias: true },
    { name: 'Fake Sleep', engine: 'other', command: 'sleep', args: ['60'] }],
}), { mode: 0o600 });

let chrome = null;
let failed = null;
const spawnedPids = [];
const terminals = [];
const ok = (cond, msg) => { if (!cond) throw new Error('断言失败：' + msg); console.log('  ✓', msg); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

try {
  const r = run('serve', '--daemon', '--port', String(port));
  if (r.status !== 0) throw new Error('serve --daemon: ' + r.stdout + r.stderr);
  const token = run('token').stdout.trim();
  const AUTH = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' };
  const api = async (method, p, body) => {
    const res = await fetch(BASE + p, { method, headers: AUTH, body: body === undefined ? undefined : JSON.stringify(body) });
    const t = await res.text();
    if (!res.ok) { const e = new Error(`${method} ${p}: ${res.status} ${t}`); e.status = res.status; e.body = t; throw e; }
    return t ? JSON.parse(t) : null;
  };
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'wt-setup', [repos.a, repos.b, repos.c, repos.d, repos.e]);
  const wsId = ws.id;

  console.log('后端：配置两个仓库');
  await api('PUT', '/api/worktree-setup', { repo: repos.a, copy: ['.env'], init: 'test -f .env && echo "ok-$ARGO_PORT" > init.txt', timeoutSeconds: 60 });
  await api('PUT', '/api/worktree-setup', { repo: repos.b, copy: ['.env'], init: 'test -f .env && echo "ok-$ARGO_PORT" > init.txt', timeoutSeconds: 60 });

  chrome = await launchChrome();
  const page = await connectPage(chrome.port);
  const ev = (js) => page.evaluate(js);
  const errors = [];
  page.on('Runtime.exceptionThrown', (p) => { if (!String(p.exceptionDetails.url || '').includes('/vscode')) errors.push(p.exceptionDetails.exception?.description || p.exceptionDetails.text); });
  await page.send('Runtime.enable');
  await page.send('Page.enable');
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: `
    if (window === window.top) {
      window.__setupStatusCalls = 0;
      const _fetch = window.fetch;
      window.__cancelCalls = [];
      window.fetch = (...a) => {
        const url = String(a[0]);
        if (url.includes('/api/worktree-setup/status')) window.__setupStatusCalls++;
        // Hold the reply of the page's own Agent request (the request itself
        // reaches Argo) until the test releases it: the launch list can then
        // be read before the page knows its own launch.
        if (window.__holdAgentReply && url.endsWith('/api/agents') && a[1]?.method === 'POST') {
          const hold = window.__holdAgentReply;
          window.__holdAgentReply = null;
          return _fetch(...a).then((res) => hold.then(() => res));
        }
        if (url.includes('/api/launches?')) window.__launchReads = (window.__launchReads || 0) + 1;
        // BG98-01: argo answers 409 launch_launching when the record was
        // claimed for launching (shape asserted against the real server in
        // TestPendingLaunchActionsAfterStateChanged). Only the armed id fails.
        // No regex here: this source is a template literal, which would eat
        // its backslashes.
        const tail = url.split('/api/launches/')[1] || '';
        if (tail.endsWith('/cancel')) {
          const id = decodeURIComponent(tail.slice(0, -'/cancel'.length));
          window.__cancelCalls.push({ id, method: a[1]?.method || 'GET' });
          if (window.__failCancel === id) {
            return Promise.resolve(new Response(JSON.stringify({ error: 'Agent 正在启动', code: 'launch_launching' }), { status: 409, headers: { 'Content-Type': 'application/json' } }));
          }
        }
        return _fetch(...a);
      };
    }
  ` });
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 800, deviceScaleFactor: 1, mobile: false });
  async function until(js, msg, timeout = 20000) {
    const t0 = Date.now();
    let last;
    while (Date.now() - t0 < timeout) {
      try { last = await ev(js); if (last) return last; } catch (e) { last = e.message; }
      await sleep(100);
    }
    throw new Error(`等待超时：${msg}（最后结果：${JSON.stringify(last)}）`);
  }
  async function shot(name, width, height = 800) {
    if (width) await page.send('Emulation.setDeviceMetricsOverride', { width, height, deviceScaleFactor: 1, mobile: false });
    const s = await page.send('Page.captureScreenshot', { format: 'png' });
    const file = `${SHOTS}-${name}.png`;
    fs.writeFileSync(file, Buffer.from(s.data, 'base64'));
    console.log('  📷', file);
  }
  async function click(expr) {
    const r = await ev(`(() => { const e = ${expr}; if (!e) throw new Error('missing click target'); e.scrollIntoView({block:'nearest'}); const b = e.getBoundingClientRect(); return {x:b.left + b.width/2, y:b.top + b.height/2}; })()`);
    await page.send('Input.dispatchMouseEvent', { type: 'mouseMoved', x: r.x, y: r.y });
    await page.send('Input.dispatchMouseEvent', { type: 'mousePressed', x: r.x, y: r.y, button: 'left', clickCount: 1 });
    await page.send('Input.dispatchMouseEvent', { type: 'mouseReleased', x: r.x, y: r.y, button: 'left', clickCount: 1 });
    await sleep(120);
  }

  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1'`, '页面就绪', 30000);
  await ev(`__loom.switchWorkspace(${JSON.stringify(wsId)})`);
  await until(`__loom.app.wsId === ${JSON.stringify(wsId)}`, '切到工作区');

  console.log('界面：从命令/目录入口打开设置弹层并保存');
  await ev(`void import('/js/worktreesetup.js').then((m) => m.openWorktreeSetup(${JSON.stringify(repos.a)}))`);
  await until(`!!document.querySelector('.wt-setup textarea')`, '设置弹层出现');
  await ev(`(() => {
    const areas = document.querySelectorAll('.wt-setup textarea');
    areas[0].value = '.env\\nclone-deps\\nshared-deps'; areas[0].dispatchEvent(new Event('input', { bubbles: true }));
    areas[1].value = 'test -f .env && echo "ok-$ARGO_PORT" > init.txt'; areas[1].dispatchEvent(new Event('input', { bubbles: true }));
    const nums = document.querySelectorAll('.wt-setup input[type="number"]');
    nums[0].value = '1'; nums[0].dispatchEvent(new Event('input', { bubbles: true }));
    const check = document.querySelector('.wt-setup input[aria-label="Argo 复核命令"]');
    check.value = 'make test'; check.dispatchEvent(new Event('input', { bubbles: true }));
  })()`);
  await until(`document.querySelectorAll('.wt-copy-mode-row').length === 3`, '每条复制路径都有独立方式选择');
  await ev(`(() => {
    const clone = document.querySelector('select[aria-label="复制方式：clone-deps"]');
    clone.value = 'clone'; clone.dispatchEvent(new Event('change', { bubbles: true }));
    const shared = document.querySelector('select[aria-label="复制方式：shared-deps"]');
    shared.value = 'shared'; shared.dispatchEvent(new Event('change', { bubbles: true }));
  })()`);
  ok(await ev(`!document.querySelector('.wt-shared-confirm').hidden && document.querySelector('.wt-shared-confirm').textContent.includes('多个工作树共享写入主检出的同一目录') && document.querySelector('.wt-shared-confirm input').checked === false`), '共享路径显示写入后果且默认未确认');
  await click(`[...document.querySelectorAll('footer .btn')].find((b) => b.textContent === '保存')`);
  await until(`document.querySelector('.wt-setup .error-text').textContent.includes('请先逐路径确认')`, '未确认共享时阻止保存');
  ok(await ev(`!!document.querySelector('.wt-setup')`), '未确认共享时设置弹层保持打开');
  await click(`document.querySelector('.wt-shared-confirm input')`);
  await shot('setup-dialog-1280', 1280, 800);
  await click(`[...document.querySelectorAll('.wt-setup')].length && [...document.querySelectorAll('footer .btn')].find((b) => b.textContent === '保存')`);
  await until(`!document.querySelector('.wt-setup')`, '保存后弹层关闭');
  const cfgA = await api('GET', `/api/worktree-setup?repo=${encodeURIComponent(repos.a)}`);
  ok(cfgA.config.init.includes('ok-$ARGO_PORT') && cfgA.config.copy.includes('.env') && cfgA.config.check === 'make test', '界面保存的配置（含 Argo 复核命令）已落到 Argo 状态');
  ok(cfgA.config.copyModes['clone-deps'] === 'clone' && cfgA.config.copyModes['shared-deps'] === 'shared' && cfgA.config.sharedConfirmed.join() === 'shared-deps' && !cfgA.config.copyModes['.env'], '普通/克隆/共享按路径保存，共享确认精确绑定路径');
  ok(await ev(`import('/js/commands.js').then((m) => m.all().some((c) => c.id === 'worktreeSetup' && c.title === '工作树初始化…'))`), '命令面板有「工作树初始化…」');

  console.log('FT128-03：没配过的仓库，新建任务后提示一次初始化设置');
  const hintToast = (word) => `[...document.querySelectorAll('.toasts .toast.has-action')].find((t) => t.textContent.includes(${JSON.stringify(word)}))`;
  const toastBtn = (word, label) => `[...(${hintToast(word)})?.querySelectorAll('.toast-action') || []].find((b) => b.textContent === ${JSON.stringify(label)})`;
  const hintOf = async (wt) => api('GET', `/api/worktree-setup/hint?path=${encodeURIComponent(wt)}`);
  const createInDialog = async (open, label) => {
    await ev(`void import('/js/tasks.js').then((m) => ${open})`);
    await until(`!!document.querySelector('.repo-pick')`, `${label}弹层出现`);
    return label;
  };
  await createInDialog(`m.newTaskDialog(__loom.app.ws, { repos: ${JSON.stringify([repos.c, repos.d])} })`, '新建任务');
  await ev(`(() => { const n = document.getElementById('nt-name'); n.value = 'hint1'; n.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  await click(`[...document.querySelectorAll('footer .btn')].find((b) => b.textContent === '创建')`);
  const cText = await until(`${hintToast('.env.docker')}?.querySelector('.toast-text').textContent`, '仓库 c 的提示', 20000);
  ok(cText.startsWith('c：') && cText.includes('主检出里有 .env、.env.docker 没进 git，要在新工作树里自动复制吗？') && cText.includes('node_modules 不会复制，可以设初始化命令 npm ci'), `c 的提示列出文件和依赖命令（${cText}）`);
  const dText = await until(`${hintToast('.venv')}?.querySelector('.toast-text').textContent`, '仓库 d 的提示');
  ok(dText === 'd：.venv 不会复制，可以设初始化命令 uv sync。', `d 只有依赖目录时只建议命令（${dText}）`);
  await shot('setup-hint-1280', 1280, 800);
  const wtOf = (repo) => spawnSync('git', ['-C', repos[repo], 'worktree', 'list', '--porcelain'], { env, encoding: 'utf8' }).stdout
    .split('\n').filter((l) => l.startsWith('worktree ')).map((l) => l.slice(9)).find((p) => p !== repos[repo]);
  ok(wtOf('c') && !fs.existsSync(path.join(wtOf('c'), '.env')), '提示不复制任何文件、不执行命令');

  // d first: a toast left on screen covers the bottom of a tall dialog.
  await click(toastBtn('.venv', '不再提示'));
  await until(`!(${hintToast('.venv')})`, 'd 的提示关闭');
  let dHint;
  for (let i = 0; i < 50 && dHint?.reason !== 'dismissed'; i++) { dHint = await hintOf(wtOf('d')); if (dHint.reason !== 'dismissed') await sleep(100); }
  ok(dHint.reason === 'dismissed' && !dHint.show, '「不再提示」按仓库记在 Argo');

  await click(toastBtn('.env.docker', '设置'));
  await until(`!!document.querySelector('.wt-setup .wt-prefill')`, '设置框带预填说明打开');
  const pre = await ev(`[...document.querySelectorAll('.wt-setup textarea')].slice(0, 2).map((x) => x.value)`);
  ok(pre[0] === '.env\n.env.docker' && pre[1] === 'npm ci', `设置框预填复制文件与初始化命令（${JSON.stringify(pre)}）`);
  await ev(`(() => { const a = document.querySelectorAll('.wt-setup textarea')[1]; a.value = 'true'; a.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  await click(`[...document.querySelectorAll('footer .btn')].find((b) => b.textContent === '保存')`);
  await until(`!document.querySelector('.wt-setup')`, '保存后设置框关闭');
  ok((await api('GET', `/api/worktree-setup?repo=${encodeURIComponent(repos.c)}`)).config.copy.join() === '.env,.env.docker', '预填的复制规则保存到 c 的设置');

  console.log('FT128-03：添加仓库入口；提示后设置已被改，打开时以已存设置为准');
  await createInDialog(`m.addRepoDialog(__loom.app.ws, 'hint1')`, '添加仓库');
  await click(`[...document.querySelectorAll('.repo-pick .repo-row')].find((r) => r.title === ${JSON.stringify(repos.e)})`);
  await click(`[...document.querySelectorAll('footer .btn')].find((b) => b.textContent === '添加')`);
  const eText = await until(`${hintToast('.env[1]')}?.querySelector('.toast-text').textContent`, '仓库 e 的提示', 20000);
  ok(eText.includes('.env[1] 没进 git'), `添加仓库后同样提示（${eText}）`);
  await api('PUT', '/api/worktree-setup', { repo: repos.e, copy: ['saved-elsewhere.txt'] });
  await click(toastBtn('.env[1]', '设置'));
  await until(`!!document.querySelector('.wt-setup textarea')`, 'e 的设置框打开');
  ok(await ev(`document.querySelector('.wt-setup textarea').value === 'saved-elsewhere.txt' && !document.querySelector('.wt-setup .wt-prefill')`), '设置框显示已存设置，不套用提示的建议');
  await click(`[...document.querySelectorAll('footer .btn')].find((b) => b.textContent === '取消')`);
  await until(`!document.querySelector('.wt-setup')`, 'e 的设置框关闭');

  console.log('FT128-03：同一仓库再建任务不再提示');
  await createInDialog(`m.newTaskDialog(__loom.app.ws, { repos: ${JSON.stringify([repos.c, repos.d])} })`, '新建任务');
  await ev(`(() => { const n = document.getElementById('nt-name'); n.value = 'hint2'; n.dispatchEvent(new Event('input', { bubbles: true })); })()`);
  await click(`[...document.querySelectorAll('footer .btn')].find((b) => b.textContent === '创建')`);
  await until(`[...document.querySelectorAll('.toasts .toast')].some((t) => t.textContent.includes('已建任务「hint2」'))`, '第二个任务建好', 20000);
  await sleep(1500);
  ok(await ev(`!document.querySelector('.toasts .toast.has-action')`), '已设置（c）和「不再提示」（d）的仓库不再提示');

  console.log('后端：建多仓库任务，两个仓库都初始化');
  let task;
  for (let i = 0; i < 100; i++) {
    task = await api('POST', `/api/workspaces/${wsId}/tasks`, { name: 't1', repos: [repos.a, repos.b] });
    break;
  }
  ok(task.repos.length === 2, '两个仓库各建了一个 worktree');
  const wtA = task.repos.find((x) => x.repo === repos.a)?.path || task.repos[0].path;
  const wtB = task.repos.find((x) => x.repo === repos.b)?.path || task.repos[1].path;
  const statusOf = async (p) => api('GET', `/api/worktree-setup/status?path=${encodeURIComponent(p)}`);
  let sA, sB;
  for (let i = 0; i < 200; i++) {
    sA = await statusOf(wtA); sB = await statusOf(wtB);
    if (sA.state === 'succeeded' && sB.state === 'succeeded') break;
    if (sA.state === 'failed' || sB.state === 'failed') break;
    await sleep(100);
  }
  ok(sA.state === 'succeeded' && sB.state === 'succeeded', `初始化成功（${sA.state}/${sB.state}）`);
  ok(fs.readFileSync(path.join(wtA, '.env'), 'utf8').includes('REPO=A'), '未跟踪的 .env 被复制');
  ok(fs.lstatSync(path.join(wtA, 'clone-deps')).isDirectory() && !fs.lstatSync(path.join(wtA, 'clone-deps')).isSymbolicLink() && fs.readFileSync(path.join(wtA, 'clone-deps', 'pkg', 'index.js'), 'utf8') === 'clone-deps\n', '克隆模式产出独立目录（文件系统不支持时走已验证的普通复制退回）');
  ok(fs.lstatSync(path.join(wtA, 'shared-deps')).isSymbolicLink() && fs.realpathSync(path.join(wtA, 'shared-deps')) === fs.realpathSync(path.join(repos.a, 'shared-deps')), '共享模式软链到主检出的同一目录');
  fs.writeFileSync(path.join(wtA, 'shared-deps', 'pkg', 'from-worktree.txt'), 'shared write\n');
  ok(fs.readFileSync(path.join(repos.a, 'shared-deps', 'pkg', 'from-worktree.txt'), 'utf8') === 'shared write\n', '共享目录的写入按警告到达主检出');
  const initA = fs.readFileSync(path.join(wtA, 'init.txt'), 'utf8').trim();
  ok(initA === `ok-${sA.port}`, `初始化命令拿到 ARGO_PORT=${sA.port}（${initA}）`);
  ok(fs.readFileSync(path.join(wtB, 'init.txt'), 'utf8').trim() === `ok-${sB.port}`, '第二个仓库使用自己的端口段');
  ok(sA.portRange && sA.portRange !== sB.portRange, `端口段互不重叠：${sA.portRange} / ${sB.portRange}`);

  console.log('设置弹层：用当前 worktree 试运行');
  await ev(`void import('/js/worktreesetup.js').then((m) => m.openWorktreeSetup(${JSON.stringify(repos.a)}, { worktree: ${JSON.stringify(wtA)} }))`);
  await until(`!!document.querySelector('.wt-setup textarea')`, '试运行弹层出现');
  const shown = await ev(`[...document.querySelectorAll('.wt-setup textarea')].map((x) => x.value)`);
  ok(shown[0] === '.env\nclone-deps\nshared-deps' && shown[1].includes('ok-$ARGO_PORT'), `再次打开时显示已存的复制文件与初始化命令（${JSON.stringify(shown)}）`);
  await click(`[...document.querySelectorAll('.wt-trial .btn')].find((b) => b.textContent.includes('试运行'))`);
  await until(`(() => { const e = document.querySelector('.wt-log'); return e && !e.hidden && e.textContent.includes('初始化完成'); })()`, '试运行完成并显示日志', 20000);
  ok(true, '「用当前 worktree 试运行」可执行并显示结果');
  await click(`[...document.querySelectorAll('footer .btn')].find((b) => b.textContent === '取消')`);
  await until(`!document.querySelector('.wt-setup')`, '试运行弹层关闭');

  console.log('终端：ARGO_PORT 在 worktree 里可见，端口预览标注所属工作树');
  const script = `import os,socket,time\ns=socket.socket()\ns.bind(('127.0.0.1', int(os.environ['ARGO_PORT'])))\ns.listen(1)\ntime.sleep(60)\n`;
  const termA = await api('POST', '/api/terminals', {
    ws: wsId, cwd: wtA, command: ['python3', '-c', script], cols: 80, rows: 24, title: '端口测试', context: 'root:' + repos.a,
  });
  terminals.push(termA.id);
  if (termA.pid) spawnedPids.push(termA.pid);
  let portHit;
  for (let i = 0; i < 200; i++) {
    const ports = await api('GET', `/api/workspaces/${wsId}/ports`);
    portHit = ports.ports.find((p) => p.port === sA.port);
    if (portHit) break;
    await sleep(100);
  }
  ok(portHit, `终端在 ARGO_PORT=${sA.port} 上监听`);
  ok(portHit.worktreeName === path.basename(wtA) && portHit.portRange === sA.portRange, `端口标注所属工作树 ${portHit.worktreeName}`);
  await until(`(() => { const e = document.querySelector('.sb-item.ports'); return e && !e.hidden; })()`, '状态栏端口计数出现', 15000);
  await click(`document.querySelector('.sb-item.ports')`);
  await until(`!!document.querySelector('.ports-pop .ports-wt')`, '端口弹层显示工作树徽标');
  ok((await ev(`document.querySelector('.ports-pop .ports-wt').textContent`)).includes(path.basename(wtA)), '弹层徽标是工作树名');
  await shot('ports-worktree-1280', 1280, 800);
  await page.send('Input.dispatchKeyEvent', { type: 'keyDown', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await page.send('Input.dispatchKeyEvent', { type: 'keyUp', key: 'Escape', code: 'Escape', windowsVirtualKeyCode: 27 });
  await sleep(150);

  console.log('性能：10 个窗格挂载不再逐个请求初始化状态');
  await ev('window.__setupStatusCalls = 0');
  await ev(`(async () => { const m = await import('/js/terminals.js'); for (let i = 0; i < 10; i++) await m.newTerminal(${JSON.stringify(wtA)}); })()`);
  await until(`__loom.app.terms.size >= 10`, '10 个新窗格挂载完成', 20000);
  await sleep(800);
  const statusCalls = await ev(`window.__setupStatusCalls`);
  ok(statusCalls === 0, `10 个窗格挂载时状态接口请求数为 0（改造前每窗格 1 次，共 10 次）`);

  console.log('等初始化：占位标签、取消、重复 ＋、刷新、原地换成 Agent');
  await api('PUT', '/api/worktree-setup', { repo: repos.a, copy: ['.env'], init: 'echo step-1; while [ ! -f go ]; do sleep 0.05; done; echo init-done', timeoutSeconds: 120 });
  const task3 = await api('POST', `/api/workspaces/${wsId}/tasks`, { name: 't3', repos: [repos.a] });
  const waitWt = task3.repos[0].path;
  await until(`fetch('/api/worktree-setup/status?path=' + encodeURIComponent(${JSON.stringify(waitWt)})).then((r) => r.json()).then((s) => s.state === 'running' && (s.logTail || '').includes('step-1'))`, '初始化在跑', 15000);
  const termsBefore = (await api('GET', '/api/terminals')).length;
  const askAgent = () => ev(`void import('/js/terminals.js').then((m) => m.newAgent('Fake Sleep', ${JSON.stringify(waitWt)}))`);
  const tabLabels = () => ev(`[...document.querySelectorAll('#tabs .tab .label, .tabs .tab .label')].map((e) => e.textContent)`);
  await askAgent();
  const firstId = await until(`document.querySelector('.launch-pane')?.dataset.launch || ''`, '立即出现占位标签', 3000);
  ok((await tabLabels()).includes('等初始化 · Fake Sleep'), '标签名「等初始化 · Fake Sleep」');
  await click(`[...document.querySelectorAll('.launch-pane .btn')].find((b) => b.textContent === '取消启动')`);
  await until(`!document.querySelector('.launch-pane')`, '「取消启动」后占位标签消失');
  ok((await api('GET', `/api/launches?ws=${wsId}`)).length === 0, '取消后 Argo 没有待启动记录');
  await askAgent();
  const launchId = await until(`(() => { const id = document.querySelector('.launch-pane')?.dataset.launch; return id && id !== ${JSON.stringify(firstId)} ? id : ''; })()`, '再次请求出现新的占位标签', 3000);
  const paneSel = `.launch-pane[data-launch=${JSON.stringify(launchId)}]`;
  await until(`(() => { const p = document.querySelector('${paneSel}'); return p && p.textContent.includes('echo step-1') && p.querySelector('.wt-log')?.textContent.includes('step-1'); })()`, '显示当前命令与日志尾部', 8000);
  // A 1 s interval under machine load can land late; wait for the next value
  // instead of sampling twice at a fixed gap.
  const clock1 = await ev(`document.querySelector('${paneSel} .launch-clock').textContent`);
  const clock2 = await until(`(() => { const t = document.querySelector('${paneSel} .launch-clock').textContent; return t && t !== ${JSON.stringify(clock1)} ? t : ''; })()`, '已用时在走', 5000);
  ok(clock1 && clock2, `已用时每秒走（${clock1} → ${clock2}）`);
  ok(await ev(`[...document.querySelectorAll('${paneSel} .btn')].map((b) => b.textContent).join('|') === '跳过初始化直接启动|取消启动'`), '等待中的按钮：跳过初始化直接启动、取消启动');
  const recs = await api('GET', `/api/launches?ws=${wsId}`);
  ok(recs.length === 1 && recs[0].id === launchId && recs[0].profile === 'Fake Sleep' && recs[0].state === 'waiting', 'Argo 有这条待启动记录');
  ok(fs.existsSync(path.join(env.XDG_STATE_HOME, 'loom', 'sessions', launchId, 'launch-pending.json')), '记录落在 run 目录 sessions/<id>/launch-pending.json');
  await shot('launch-waiting-1280', 1280, 800);
  await shot('launch-waiting-900', 900, 800);
  await askAgent();
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('已有一个 Agent 在等这个工作树初始化'))`, '重复 ＋ 提示', 5000);
  ok(await ev(`document.querySelectorAll('.launch-pane').length === 1`), '重复 ＋ 没有再加占位标签');
  const slot = await ev(`[...document.querySelectorAll('.tab')].findIndex((t) => t.dataset.tab === 'tab-launch-${launchId}')`);
  await page.send('Page.reload');
  await until(`document.documentElement.dataset.ready === '1' && !!document.querySelector('${paneSel}') && document.querySelector('${paneSel} .wt-log')?.textContent.includes('step-1')`, '刷新后占位标签仍在并读回日志', 30000);
  await until(`!!document.querySelector('.tab[data-tab="tab-launch-${launchId}"]')`, '刷新后标签条渲染出占位标签');
  const slotAfter = await ev(`[...document.querySelectorAll('.tab')].findIndex((t) => t.dataset.tab === 'tab-launch-${launchId}')`);
  ok(slotAfter === slot, `刷新后标签位置不变（${slot} → ${slotAfter}）`);
  ok((await api('GET', '/api/terminals')).length === termsBefore, '等待期间没有创建终端');
  await click(`[...document.querySelectorAll('.tab')].find((t) => t.dataset.tab === 'tab-launch-${launchId}')`);
  await click(`document.querySelector('${paneSel} .launch-body')`);
  ok(await ev(`document.querySelector('${paneSel}').contains(document.activeElement)`), '焦点在占位窗格里');
  fs.writeFileSync(path.join(waitWt, 'go'), '');
  const started = await until(`(() => { const tab = document.querySelector('.tab[data-tab="tab-launch-${launchId}"]'); const pane = document.querySelector('.pane[data-term]:focus-within'); return !document.querySelector('${paneSel}') && tab && pane ? pane.dataset.term : ''; })()`, '初始化成功后原地换成 Agent 终端并保持焦点', 15000);
  ok(await ev(`[...document.querySelectorAll('.tab')].findIndex((t) => t.dataset.tab === 'tab-launch-${launchId}')`) === slot, 'Agent 终端占用同一个标签位置');
  const termsAfter = await api('GET', '/api/terminals');
  ok(termsAfter.length === termsBefore + 1 && termsAfter.some((t) => t.id === started && t.launch === launchId), '只启动了一个 Agent，终端标明来自这条待启动记录');
  ok((await api('GET', `/api/launches?ws=${wsId}`)).every((v) => v.state === 'started'), '启动后没有残留的待启动记录');
  await shot('launch-started-1280', 1280, 800);

  console.log('页面不在时启动：回来后 Agent 在占位标签的位置');
  const task4 = await api('POST', `/api/workspaces/${wsId}/tasks`, { name: 't4', repos: [repos.a] });
  const awayWt = task4.repos[0].path;
  await until(`fetch('/api/worktree-setup/status?path=' + encodeURIComponent(${JSON.stringify(awayWt)})).then((r) => r.json()).then((s) => s.state === 'running')`, '第二个工作树初始化在跑', 15000);
  await ev(`void import('/js/terminals.js').then((m) => m.newAgent('Fake Sleep', ${JSON.stringify(awayWt)}))`);
  const awayId = await until(`(() => { const p = [...document.querySelectorAll('.launch-pane')].find((x) => x.dataset.launch !== ${JSON.stringify(launchId)}); return p ? p.dataset.launch : ''; })()`, '第二个占位标签', 5000);
  await until(`!!document.querySelector('.tab[data-tab="tab-launch-${awayId}"]')`, '第二个占位标签进了标签条');
  const awaySlot = await ev(`[...document.querySelectorAll('.tab')].findIndex((t) => t.dataset.tab === 'tab-launch-${awayId}')`);
  await page.send('Page.navigate', { url: 'about:blank' });
  fs.writeFileSync(path.join(awayWt, 'go'), '');
  let awayRec;
  for (let i = 0; i < 150 && awayRec?.state !== 'started'; i++) { awayRec = (await api('GET', `/api/launches?ws=${wsId}`)).find((v) => v.id === awayId); if (awayRec?.state !== 'started') await sleep(100); }
  ok(awayRec?.state === 'started', '页面不在时 Argo 自己启动了 Agent');
  await page.send('Page.navigate', { url: `${BASE}/?t=${token}` });
  await until(`document.documentElement.dataset.ready === '1' && !!document.querySelector('.tab[data-tab="tab-launch-${awayId}"]') && !document.querySelector('.launch-pane[data-launch="${awayId}"]') && !!document.querySelector('.pane[data-term="${awayRec.terminal.id}"]')`, '回来后占位标签已换成 Agent 终端', 30000);
  ok(await ev(`[...document.querySelectorAll('.tab')].findIndex((t) => t.dataset.tab === 'tab-launch-${awayId}')`) === awaySlot, '回来后 Agent 终端在占位标签原来的位置');
  ok(await ev(`!document.querySelector('.tab[data-tab="tab-${awayRec.terminal.id}"]')`), '没有为这个 Agent 另开一个标签');

  console.log('失败场景：Agent 不启动，横幅与重试/跳过');
  await api('PUT', '/api/worktree-setup', { repo: repos.a, copy: ['.env'], init: 'echo broken; exit 3', timeoutSeconds: 60 });
  const task2 = await api('POST', `/api/workspaces/${wsId}/tasks`, { name: 't2', repos: [repos.a] });
  const failWt = task2.repos[0].path;
  let failedStatus;
  for (let i = 0; i < 200; i++) {
    failedStatus = await statusOf(failWt);
    if (failedStatus.state === 'failed') break;
    await sleep(100);
  }
  ok(failedStatus.state === 'failed' && failedStatus.exitCode === 3, `初始化记录失败与退出码 3（${failedStatus.exitCode}）`);
  let before = (await api('GET', '/api/terminals')).length;
  await ev(`void import('/js/terminals.js').then((m) => m.newAgent('Fake Agent', ${JSON.stringify(failWt)}))`);
  const failPane = await until(`(() => { const p = document.querySelector('.launch-pane'); return p && p.textContent.includes('工作树初始化失败') ? p.dataset.launch : ''; })()`, '失败显示在占位标签里', 15000);
  const failText = await ev(`document.querySelector('.launch-pane').textContent`);
  ok(failText.includes('exit 3') && failText.includes('退出码 3') && failText.includes('broken') && failText.includes('重试初始化'), '占位窗格就地显示失败命令、退出码、日志与「重试初始化」');
  ok(await ev(`!document.querySelector('.dialog')`), '失败不再弹模态框');
  ok((await api('GET', '/api/terminals')).length === before, '失败时没有创建 Agent 终端');
  await shot('launch-failed-1280', 1280, 800);
  await shot('launch-failed-900', 900, 800);
  await click(`[...document.querySelectorAll('.launch-pane .btn')].find((b) => b.textContent === '跳过并启动')`);
  await until(`!document.querySelector('.launch-pane[data-launch=${JSON.stringify(failPane)}]')`, '跳过后占位标签被 Agent 终端替换');
  let after = (await api('GET', '/api/terminals')).length;
  ok(after === before + 1, '只有明确「跳过并启动」后才创建一个 Agent 终端');
  // The fake Agent (/bin/true) exits immediately; a real shell in the same
  // worktree keeps the pane alive so the initialisation banner is observable.
  // Read that shell's own banner: the exiting Agent's pane also showed the
  // setup banner for a moment, so "any visible setup banner" could be that
  // one in the wait and gone by the next read.
  const known = new Set((await api('GET', '/api/terminals')).map((t) => t.id));
  await ev(`void import('/js/terminals.js').then((m) => m.newTerminal(${JSON.stringify(failWt)}))`);
  let shell;
  for (let i = 0; i < 150 && !shell; i++) {
    shell = (await api('GET', '/api/terminals')).find((t) => !known.has(t.id) && !t.agent && t.alive);
    if (!shell) await sleep(100);
  }
  ok(!!shell, '同一 worktree 里新开了 Shell');
  const banner = await until(`(() => { const b = document.querySelector('.pane[data-term=${JSON.stringify(shell?.id)}] .pane-banner.setup'); return b && !b.hidden ? b.textContent : ''; })()`, '失败状态的窗格横幅', 15000);
  ok(banner.includes('工作树初始化失败'), `窗格横幅显示失败状态（${banner}）`);
  await shot('setup-banner-failed-900', 900, 800);

  console.log('列表先于自己的请求回复读到记录：只有一个占位标签，焦点给它');
  await api('PUT', '/api/worktree-setup', { repo: repos.a, copy: ['.env'], init: 'while [ ! -f go ]; do sleep 0.05; done', timeoutSeconds: 120 });
  const task8 = await api('POST', `/api/workspaces/${wsId}/tasks`, { name: 't8', repos: [repos.a] });
  const raceWt = task8.repos[0].path;
  try {
    await ev(`window.__release = null; window.__holdAgentReply = new Promise((r) => { window.__release = r; }); window.__launchReads = 0`);
    await ev(`void import('/js/terminals.js').then((m) => m.newAgent('Fake Agent', ${JSON.stringify(raceWt)}))`);
    let raceRec;
    for (let i = 0; i < 100 && !raceRec; i++) { raceRec = (await api('GET', `/api/launches?ws=${wsId}`)).find((v) => v.cwd === raceWt); if (!raceRec) await sleep(50); }
    ok(!!raceRec, 'Argo 已有这条记录，页面还没收到自己的回复');
    await until(`window.__launchReads > 0`, '页面因 launch 事件读了一次列表', 5000);
    await sleep(300); // let that read land
    await ev(`window.__release()`);
    await until(`!!document.querySelector('.launch-pane[data-launch="${raceRec.id}"]')`, '占位标签出现', 5000);
    await sleep(300);
    ok(await ev(`document.querySelectorAll('.tab[data-tab="tab-launch-${raceRec.id}"]').length === 1 && [...document.querySelectorAll('.launch-pane')].filter((p) => p.dataset.launch === ${JSON.stringify(raceRec.id)}).length === 1`), '只有一个占位标签（没有被列表和回复各加一次）');
    ok(await ev(`document.querySelector('.tab[data-tab="tab-launch-${raceRec.id}"]')?.getAttribute('aria-selected') === 'true'`), '是自己点的 ＋：占位标签是当前标签');
    await api('POST', `/api/launches/${raceRec.id}/cancel`);
    await until(`!document.querySelector('.launch-pane[data-launch="${raceRec.id}"]')`, '取消后占位窗格消失');
  } finally {
    await ev(`window.__release?.(); window.__holdAgentReply = null`);
    fs.writeFileSync(path.join(raceWt, 'go'), '');
  }

  console.log('多仓库任务都初始化失败（FT72-03）：一条汇总，不弹框');
  await api('PUT', '/api/worktree-setup', { repo: repos.a, copy: ['.env'], init: 'echo broken-a; exit 4', timeoutSeconds: 60 });
  await api('PUT', '/api/worktree-setup', { repo: repos.b, copy: ['.env'], init: 'sleep 1; echo broken-b; exit 5', timeoutSeconds: 60 });
  const task6 = await api('POST', `/api/workspaces/${wsId}/tasks`, { name: 't6', repos: [repos.a, repos.b] });
  before = (await api('GET', '/api/terminals')).length;
  await ev(`void import('/js/tasks.js').then((m) => m.launchTaskAgents('t6', ${JSON.stringify(task6.repos)}, { profiles: ${JSON.stringify(Object.fromEntries(task6.repos.map((x) => [x.root, 'Fake Agent'])))}, text: '' }))`);
  await until(`[...document.querySelectorAll('.launch-pane')].filter((p) => p.textContent.includes('工作树初始化失败')).length === 2`, '两个仓库的占位窗格都就地显示失败', 20000);
  await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('任务 t6：2 个仓库初始化失败'))`, '汇总提示', 5000);
  ok(await ev(`[...document.querySelectorAll('.toast')].filter((t) => t.textContent.includes('任务 t6')).length === 1`), '只有一条任务汇总提示（第一个仓库失败时那条被替换）');
  ok(await ev(`!document.querySelector('.dialog')`), '没有弹出任何对话框');
  ok((await api('GET', '/api/terminals')).length === before, '没有启动 Agent');
  const t6launches = (await api('GET', `/api/launches?ws=${wsId}`)).filter((v) => task6.repos.some((x) => x.path === v.cwd));
  const aPath = task6.repos.find((x) => x.repo === repos.a)?.path || task6.repos[0].path;
  const aLaunch = t6launches.find((v) => v.cwd === aPath)?.id;
  ok(await ev(`(() => { const tab = document.querySelector('.launch-pane')?.closest('.term-tabview'); return tab && tab.querySelectorAll('.launch-pane').length === 2; })()`), '第二个仓库的占位窗格和第一个在同一个标签里并排（WF-01）');
  await shot('launch-batch-failed-1280', 1280, 800);
  await click(`[...document.querySelectorAll('.toast .toast-action')].find((b) => b.textContent === '查看')`);
  await until(`document.activeElement?.closest('.launch-pane')?.dataset.launch === ${JSON.stringify(aLaunch)}`, '「查看」跳到第一个失败的仓库（a）的占位窗格', 5000);
  ok(t6launches.length === 2 && !!aLaunch, '两条待启动记录都在');
  for (const v of t6launches) await api('POST', `/api/launches/${v.id}/cancel`);
  await until(`!document.querySelector('.launch-pane')`, '取消后占位窗格消失');

  console.log('关占位标签时取消失败（BG98-01）：不关，提示原因');
  await api('PUT', '/api/worktree-setup', { repo: repos.a, copy: ['.env'], init: 'while [ ! -f go ]; do sleep 0.05; done', timeoutSeconds: 120 });
  const task7 = await api('POST', `/api/workspaces/${wsId}/tasks`, { name: 't7', repos: [repos.a] });
  const gateWt = task7.repos[0].path;
  try {
    await ev(`void import('/js/terminals.js').then((m) => m.newAgent('Fake Agent', ${JSON.stringify(gateWt)}))`);
    const closeId = await until(`document.querySelector('.launch-pane')?.dataset.launch || ''`, '占位标签出现', 5000);
    await until(`!!document.querySelector('.tab[data-tab="tab-launch-${closeId}"] .close')`, '占位标签进了标签条');
    await ev(`window.__failCancel = ${JSON.stringify(closeId)}; window.__cancelCalls = []`);
    await click(`document.querySelector('.tab[data-tab="tab-launch-${closeId}"] .close')`);
    await until(`window.__cancelCalls.length === 1`, '关标签发出了取消请求', 5000);
    ok(await ev(`JSON.stringify(window.__cancelCalls) === JSON.stringify([{ id: ${JSON.stringify(closeId)}, method: 'POST' }])`), '取消请求针对这条记录、用 POST');
    await until(`[...document.querySelectorAll('.toast')].some((t) => t.textContent.includes('Agent 正在启动'))`, '取消失败有提示', 5000);
    ok(await ev(`!!document.querySelector('.tab[data-tab="tab-launch-${closeId}"]') && document.querySelector('.launch-pane[data-launch="${closeId}"]').textContent.includes('Agent 正在启动')`), '取消失败时标签不关，窗格里写明原因');
    ok((await api('GET', `/api/launches?ws=${wsId}`)).some((v) => v.id === closeId), 'Argo 的记录还在');
    await ev(`window.__failCancel = ''`);
    await click(`document.querySelector('.tab[data-tab="tab-launch-${closeId}"] .close')`);
    await until(`!document.querySelector('.tab[data-tab="tab-launch-${closeId}"]')`, '取消成功后标签关闭', 5000);
    ok(!(await api('GET', `/api/launches?ws=${wsId}`)).some((v) => v.id === closeId), '取消成功后记录删除');
  } finally {
    fs.writeFileSync(path.join(gateWt, 'go'), '');
  }

  console.log('状态文件读不了（BG88-01）：不放行，占位标签提示');
  const stateFile = path.join(env.XDG_STATE_HOME, 'loom', 'worktree-setup.json');
  const goodState = fs.readFileSync(stateFile);
  fs.writeFileSync(stateFile, goodState.subarray(0, goodState.length >> 1));
  before = (await api('GET', '/api/terminals')).length;
  try {
    // t3's initialisation succeeded; with the file unreadable nothing is known.
    await ev(`void import('/js/terminals.js').then((m) => m.newAgent('Fake Agent', ${JSON.stringify(waitWt)}))`);
    const unknownText = await until(`(() => { const p = document.querySelector('.launch-pane'); return p && p.textContent.includes('读不了工作树初始化状态') ? p.textContent : ''; })()`, '占位标签提示初始化状态未知', 15000);
    ok(unknownText.includes('工作树初始化状态未知') && unknownText.includes('重新检查'), '提示读不了状态的原因，提供「重新检查」');
    ok(await ev(`![...document.querySelectorAll('.launch-body > *, .launch-body')].some((e) => [...e.childNodes].some((n) => n.nodeType === 3 && n.textContent.trim() === 'null'))`), '占位窗格里没有多出的「null」文字');
    ok((await api('GET', '/api/terminals')).length === before, '状态未知时没有启动 Agent');
    await shot('launch-unknown-900', 900, 800);
  } finally {
    fs.writeFileSync(stateFile, goodState);
  }
  await click(`[...document.querySelectorAll('.launch-pane .btn')].find((b) => b.textContent === '重新检查')`);
  await until(`!document.querySelector('.launch-pane')`, '状态恢复后「重新检查」启动 Agent，占位标签被替换', 15000);
  ok((await api('GET', '/api/terminals')).length === before + 1, '恢复后只启动了一个 Agent');

  console.log('重试入口：修复配置后重试成功');
  await api('PUT', '/api/worktree-setup', { repo: repos.a, copy: ['.env'], init: 'echo retried > retried.txt', timeoutSeconds: 60 });
  await api('POST', '/api/worktree-setup/run', { path: failWt });
  let retried;
  for (let i = 0; i < 200; i++) {
    retried = await statusOf(failWt);
    if (retried.state === 'succeeded' || retried.state === 'failed') break;
    await sleep(100);
  }
  ok(retried.state === 'succeeded' && fs.existsSync(path.join(failWt, 'retried.txt')), '重试初始化成功');

  ok(errors.length === 0, `页面没有异常${errors.length ? '：' + errors.join(' | ') : ''}`);
} catch (e) {
  failed = e;
  console.error('✗', e.message);
} finally {
  for (const pid of spawnedPids) { try { process.kill(pid, 'SIGKILL'); } catch { /* already gone */ } }
  const token = run('token').stdout.trim();
  try {
    const list = await (await fetch(`${BASE}/api/terminals`, { headers: { Authorization: 'Bearer ' + token } })).json();
    for (const t of Array.isArray(list) ? list : []) {
      if (t?.pid) { try { process.kill(t.pid, 'SIGKILL'); } catch { /* gone */ } }
    }
  } catch { /* daemon already gone */ }
  for (const id of terminals) { try { await fetch(`${BASE}/api/terminals/${id}`, { method: 'DELETE', headers: { Authorization: 'Bearer ' + token } }); } catch { /* gone */ } }
  if (chrome) await chrome.close?.();
  const owned = recordOwned(env);
  run('stop');
  await stopOwned(owned, env);
  if (!KEEP) fs.rmSync(base, { recursive: true, force: true });
}
if (failed) process.exit(1);
console.log('E2E（真实 Argo）通过');
