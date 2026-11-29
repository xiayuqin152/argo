#!/usr/bin/env node
// Scheduled-task environment precheck against a real private loomd and real
// Chromium/WebKit. A fake Codex reports Not logged in while using a custom
// provider; a fake extcli stays logged out. No model, login flow or real user
// daemon runs.
//
//   node web/dev/e2e-scheduled-precheck.mjs [--engine chromium|webkit|both] [--loomd PATH] [--shots DIR]
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { freePort } from './cdp.mjs';
import { launchEngine } from './page-engine.mjs';
import { loomdBinary, opt, recordOwned, stopOwned, trackTestEnv, taskFixtureConfig } from './e2e-args.mjs';
import { AUTONOMY_FIELD } from '../js/autonomy.js';
import { safePath } from './safe-path.mjs';

const argv = process.argv.slice(2);
const engineArg = opt(argv, '--engine', 'chromium');
const ENGINES = engineArg === 'both' ? ['chromium', 'webkit'] : [engineArg];
if (!ENGINES.every((e) => e === 'chromium' || e === 'webkit')) throw new Error('--engine 需要 chromium|webkit|both');
const SHOTS = path.resolve(opt(argv, '--shots', '/tmp/argo-verify-1110/feat-automation-precheck'));
fs.mkdirSync(SHOTS, { recursive: true });
const KEEP = argv.includes('--keep');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const evSafe = async (page, js) => { try { return await page.evaluate(js); } catch (e) { return e.message; } };
const built = loomdBinary(argv);

async function startRuntime() {
  const base = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-sched-precheck-'));
  const home = path.join(base, 'home');
  const work = path.join(home, 'work');
  const fakeBin = path.join(base, 'fake-bin');
  const env = {
    ...process.env,
    HOME: home,
    XDG_STATE_HOME: path.join(base, 'state'),
    XDG_CONFIG_HOME: path.join(base, 'config'),
    XDG_CACHE_HOME: path.join(base, 'cache'),
    XDG_DATA_HOME: path.join(base, 'data'),
    XDG_RUNTIME_DIR: path.join(base, 'runtime'),
    LOOM_CLI_PATH: fakeBin,
    PATH: safePath(fakeBin),
    SHELL: '/bin/bash',
  };
  for (const key of ['http_proxy', 'https_proxy', 'HTTP_PROXY', 'HTTPS_PROXY', 'all_proxy', 'ALL_PROXY']) delete env[key];
  for (const dir of [home, work, fakeBin, env.XDG_STATE_HOME, env.XDG_CONFIG_HOME, env.XDG_CACHE_HOME, env.XDG_DATA_HOME, env.XDG_RUNTIME_DIR, path.join(env.XDG_CONFIG_HOME, 'loom')]) {
    fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  }
  const probeLog = path.join(base, 'cli-calls');
  fs.writeFileSync(path.join(fakeBin, 'codex'), `#!/bin/sh
printf '%s\\n' "$*" >> ${JSON.stringify(probeLog)}
if [ "$1" = "--version" ]; then echo 'codex-cli 0.130.0'; exit 0; fi
if [ "$1 $2" = "login status" ]; then echo 'Not logged in'; exit 1; fi
case " $* " in
  *" exec "*)
    cat >/dev/null
    printf '{"type":"thread.started","thread_id":"precheck-codex"}\\n'
    sleep 10
    printf '{"type":"turn.completed"}\\n'
    ;;
  *) exec sleep 300 ;;
esac
`, { mode: 0o755 });
  fs.writeFileSync(path.join(fakeBin, 'extcli'), `#!/bin/sh
printf '%s\\n' "--json $*" >> ${JSON.stringify(probeLog)}
printf '%s\\n' '{"status":"error","data":null,"error":{"message":"authentication is required","code":"AUTH_REQUIRED","hint":"Run extcli auth login"}}'
`, { mode: 0o755 });
  fs.writeFileSync(path.join(fakeBin, 'guardcc'), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
  fs.writeFileSync(path.join(fakeBin, 'claude'), '#!/bin/sh\nexit 0\n', { mode: 0o755 });
  fs.writeFileSync(path.join(env.XDG_CONFIG_HOME, 'loom', 'config.json'), JSON.stringify(taskFixtureConfig({
    gateway: { listen: '127.0.0.1:0' },
    profiles: [{ name: 'PrecheckCodex', command: 'codex', engine: 'codex' }, { name: 'GuardWrapper', command: 'guardcc', engine: 'claude' },
      { name: 'Claude Code', command: 'claude', engine: 'claude' }, { name: 'Removed CLI', command: 'fake-missing', engine: 'claude' }],
  })), { mode: 0o600 });
  const bin = path.join(base, 'loomd');
  fs.copyFileSync(built, bin);
  trackTestEnv(env);
  const port = await freePort();
  const origin = `http://127.0.0.1:${port}`;
  const proc = spawn(bin, ['serve', '--port', String(port)], { env, stdio: ['ignore', 'pipe', 'pipe'] });
  let output = '';
  proc.stdout.on('data', (d) => { output += d; });
  proc.stderr.on('data', (d) => { output += d; });
  let token = '';
  for (let i = 0; i < 200 && !token; i++) {
    if (proc.exitCode !== null) throw new Error('私有 loomd 退出：' + output);
    try { token = execFileSync(bin, ['token'], { env, encoding: 'utf8', timeout: 1000 }).trim(); } catch { await sleep(50); }
  }
  const headers = { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json', Origin: origin };
  const request = async (method, leaf, body) => {
    const response = await fetch(origin + leaf, { method, headers, body: body === undefined ? undefined : JSON.stringify(body) });
    const text = await response.text();
    let data = null;
    try { data = text ? JSON.parse(text) : null; } catch { data = text; }
    return { status: response.status, data };
  };
  const api = async (method, leaf, body) => {
    const r = await request(method, leaf, body);
    if (r.status < 200 || r.status >= 300) throw new Error(`${method} ${leaf}: HTTP ${r.status} ${JSON.stringify(r.data)}`);
    return r.data;
  };
  let ready = false;
  for (let i = 0; i < 200 && !ready; i++) {
    try { ready = (await request('GET', '/api/health')).status === 200; } catch { /* starting */ }
    if (!ready) await sleep(50);
  }
  if (!ready) throw new Error('私有 loomd 未就绪：' + output);
  const owned = recordOwned(env);
  return {
    base, home, work, fakeBin, probeLog, origin, token, api, request,
    async close() {
      proc.kill('SIGTERM');
      await Promise.race([new Promise((r) => proc.once('exit', r)), sleep(3000)]);
      await stopOwned(owned, env);
      if (!KEEP) fs.rmSync(base, { recursive: true, force: true, maxRetries: 3 });
    },
  };
}

let failed = null;
const pageErrors = [];
for (const engine of ENGINES) {
  const checks = [];
  const shots = [];
  const ok = (condition, message) => {
    if (!condition) throw new Error('断言失败：' + message);
    checks.push(message);
    console.log(`  ✓ [${engine}] ${message}`);
  };
  let runtime = null, browser = null, page = null;
  try {
    runtime = await startRuntime();
    const { api, request, origin, token, work, probeLog } = runtime;
    const rolesFile = path.join(runtime.base, 'config', 'loom', 'roles.json');
    const defaultRoles = await api('GET', '/api/roles');
    ok(!defaultRoles.custom && defaultRoles.roles.find((r) => r.name === 'coder')?.cli === 'Claude Code', '默认 coder 使用内置 Claude Code');
    ok(defaultRoles.roles.find((r) => r.name === 'researcher')?.profile === 'Claude Code' && defaultRoles.roles.find((r) => r.name === 'reviewer')?.cli === 'Codex', '调研与写代码使用 Claude Code，审查使用 Codex');
    ok(!fs.existsSync(rolesFile), '读取默认表不创建 roles.json');
    const { project, workspace } = await api('POST', '/api/projects', { name: '预检项目', path: runtime.home });
    await api('PUT', `/api/workspaces/${workspace.id}`, { name: '默认工作区' });
    browser = await launchEngine(engine);
    page = await browser.connect();
    page.on('Runtime.exceptionThrown', (p) => pageErrors.push(`[${engine}] ` + JSON.stringify(p.exceptionDetails)));
    await page.send('Runtime.enable');
    await page.send('Page.enable');
    await page.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 900, deviceScaleFactor: 1, mobile: false });
    const ev = (js) => page.evaluate(js);
    const until = async (js, message, timeout = 20000) => {
      const start = Date.now();
      let last = null;
      while (Date.now() - start < timeout) {
        try { last = typeof js === 'function' ? await js() : await ev(js); if (last) return last; } catch (e) { last = e.message; }
        await sleep(100);
      }
      throw new Error(`等待超时：${message}；最后结果 ${JSON.stringify(last)}`);
    };
    const shot = async (name) => {
      const result = await page.send('Page.captureScreenshot', { format: 'png' });
      const file = path.join(SHOTS, `${engine}-${name}.png`);
      fs.writeFileSync(file, Buffer.from(result.data, 'base64'));
      shots.push(file);
      console.log('  📷', file);
    };
    const click = async (js, message) => {
      await until(`(() => { const e = ${js}; return !!e && !e.disabled; })()`, '等待可用点击目标：' + message);
      const done = await ev(`(() => { const e = ${js}; if (!e) return false; e.click(); return true; })()`);
      if (!done) throw new Error('找不到点击目标：' + message);
      await sleep(120);
    };
    const openSettings = async () => {
      await ev(`window.loom.command('scheduledTasks')`);
      await until(`document.querySelector('.settings-tab[data-cat="schedule"]')?.getAttribute('aria-selected') === 'true'`, '定时任务设置页');
      await until(`document.querySelector('.sched-item') || [...document.querySelectorAll('.sched-list .sched-empty')].some((e) => !e.textContent.includes('正在读取'))`, '任务与目标目录读取完成');
    };
    const reloadSettings = async () => {
      const previousDocument = await ev('performance.timeOrigin');
      await page.send('Page.navigate', { url: `${origin}/?t=${token}` });
      await until(`performance.timeOrigin !== ${previousDocument} && document.documentElement?.dataset.ready === '1'`, '新文档页面就绪', 30000);
      await openSettings();
    };
    const setField = async (label, value) => ev(`(() => {
      const e = document.querySelector('.sched-form [aria-label=${JSON.stringify(label)}]');
      if (!e) return false; e.value = ${JSON.stringify(value)};
      e.dispatchEvent(new Event('input', { bubbles: true })); e.dispatchEvent(new Event('change', { bubbles: true })); return true;
    })()`);
    const items = async () => (await api('GET', '/api/scheduled/tasks')).items || [];
    const runs = async (id) => (await api('GET', `/api/scheduled/tasks/${id}/runs`)).runs || [];
    const row = (name) => `[...document.querySelectorAll('.sched-item')].find((r) => r.textContent.includes(${JSON.stringify(name)}))`;

    // Hold the real target response to exercise the loading boundary.
    await reloadSettings();
    await click(`document.querySelector('.settings-tab[data-cat="agent"]')`, '查看默认公共 CLI');
    await until(`document.querySelector('.role-table [data-row="0"][data-field="cli"]')?.value === 'Claude Code'`, '默认 coder 选中内置 CLI');
    ok(await ev(`document.querySelector('.role-table [data-row="3"][data-field="cli"]').value === 'Claude Code' && document.querySelector('.role-table [data-row="3"][data-field="cli"]').getAttribute('aria-invalid') === 'false'`), '默认 researcher 使用可用的原生只读 CLI');
    ok(!fs.existsSync(rolesFile), '打开设置仍不写默认角色表');
    await shot('00-default-public-roles');
    await reloadSettings();
    await ev(`import('/js/settings.js').then(m => m.closeSettings({ focus: false }))`);
    await ev(`(() => {
      const originalFetch = window.fetch;
      window.__heldScheduleProjects = [];
      window.fetch = async (...args) => {
        const response = await Reflect.apply(originalFetch, window, args);
        if (new URL(typeof args[0] === 'string' ? args[0] : args[0].url, location.href).pathname === '/api/projects') {
          await new Promise(resolve => window.__heldScheduleProjects.push(resolve));
        }
        return response;
      };
      window.__releaseScheduleProjects = () => {
        window.fetch = originalFetch;
        for (const resolve of window.__heldScheduleProjects) resolve();
      };
    })()`);
    await ev(`window.loom.command('scheduledTasks')`);
    await until(`window.__heldScheduleProjects.length > 0`, '真实项目响应已挂起');
    const loading = await ev(`(() => {const b=document.querySelector('.sched-head-actions button.primary');b.click();return {disabled:b.disabled,editorHidden:document.querySelector('.sched-editor').hidden,projects:[...document.querySelectorAll('.sched-form [aria-label="项目"] option')].map(o=>o.value),list:document.querySelector('.sched-list').textContent};})()`);
    console.log('SCHEDULE_TARGET_LOADING', JSON.stringify(loading));
    await ev(`window.__releaseScheduleProjects()`);
    await until(`!document.querySelector('.sched-list').textContent.includes('正在读取')`, '真实目标响应已绘制');
    console.log('SCHEDULE_TARGET_LOADED', JSON.stringify(await ev(`({project:document.querySelector('.sched-form [aria-label="项目"]')?.value,editorHidden:document.querySelector('.sched-editor').hidden})`)));
    ok(loading.disabled && loading.editorHidden, '目标目录读取完成前不能打开空项目草稿');
    await until(`!document.querySelector('.sched-head-actions button.primary').disabled`, '目标读取完成后允许新建');
    await click(`document.querySelector('.sched-head-actions button.primary')`, '目标读取完成后新建');
    ok(await ev(`document.querySelector('.sched-form [aria-label="项目"]').value === ${JSON.stringify(project.id)} && document.querySelector('.sched-form [aria-label="工作区"]').value === ${JSON.stringify(workspace.id)}`), '新草稿使用真实项目和工作区');

    await reloadSettings();
    await click(`document.querySelector('.sched-head-actions button.primary')`, '新建定时任务');
    await until(`document.querySelector('.sched-form h3')?.textContent === '新建定时任务'`, '新建表单');
    await click(`[...document.querySelectorAll('.sched-form [aria-label="派发方式"] button')].find((b) => b.textContent === 'CLI')`, '显式选择 CLI 派发');
    ok(await setField('CLI', 'PrecheckCodex'), '选择使用自定义 provider 的私有 Codex profile');
    ok(await setField('名称', '凭据与目录预检'), '填写任务名称');
    ok(await setField('目录', work), '选择存在的私有工作目录');
    ok(await setField('提示词', '只读检查项目状态并汇总。'), '填写提示词');
    await click(`[...document.querySelectorAll('.sched-form-actions button')].find((b) => b.textContent === '检查环境')`, '检查环境');
    await until(`document.querySelector('.sched-precheck-result')?.dataset.ok === 'true'`, 'Codex 未登录提示不阻断草稿预检');
    ok(await ev(`['host','directory','cli'].every((id) => document.querySelector('.sched-precheck-checks [data-check="' + id + '"]')?.dataset.status === 'passed')`), '主机、目录和 CLI 全部通过');
    ok(await ev(`document.querySelector('.sched-precheck-checks [data-check="credentials"]')?.dataset.status === 'warning'`), 'Codex 未登录显示 warning，而不是 failed');
    ok(await ev(`document.querySelector('.sched-precheck-result').textContent.includes('API key 或自定义 provider') && document.querySelector('.sched-precheck-result').textContent.includes('codex login')`), '提示说明 API key/自定义 provider 可忽略，并给出可选登录命令');
    ok((await items()).length === 0, '只检查环境不创建任务');
    await shot('01-codex-credential-warning');

    await click(`document.querySelector('.sched-form-actions button.primary')`, 'Codex 未登录提示下保存');
    await until(`document.querySelector('.sched-editor').hidden === true`, '提示级凭据状态允许保存');
    let saved = (await items())[0];
    ok(saved?.name === '凭据与目录预检' && saved.enabled === false, 'Codex 未登录提示下仍创建默认停用任务');

    await click(`${row(saved.name)}.querySelector('button[title="编辑"]')`, '编辑 Codex 任务');
    const editedName = '凭据与目录预检 · 已编辑';
    ok(await setField('名称', editedName), '修改任务名称');
    await click(`document.querySelector('.sched-form-actions button.primary')`, 'Codex 未登录提示下保存编辑');
    await until(`document.querySelector('.sched-editor').hidden === true`, '提示级凭据状态允许编辑保存');
    saved = (await items())[0];
    ok(saved?.name === editedName, 'Codex 未登录提示下编辑成功');
    await shot('02-codex-warning-saved');

    const ext = await request('POST', '/api/scheduled/tasks', {
      name: 'ext 未登录仍阻断', cron: '0 9 * * *', projectId: project.id, workspaceId: workspace.id, dir: work,
      mode: 'shell', command: 'extcli auth status',
    });
    ok(ext.status === 422 && ext.data?.precheck?.ok === false, 'extcli 未登录仍返回结构化 422');
    ok(ext.data?.precheck?.checks?.some((c) => c.id === 'credentials' && c.status === 'failed'), 'extcli 的权威 auth status 保持 failed');
    ok((await items()).length === 1, 'extcli 未登录不会创建任务');

    fs.rmSync(work, { recursive: true, force: true });
    await reloadSettings();
    await until(`!!${row(saved.name)}`, '已保存任务行');
    ok(await until(`${row(saved.name)}?.querySelector('.sched-precheck-line.warn')?.textContent.includes('目录或 CLI 已变化')`, '列表提示预检后目录环境已变化'), '列表提示预检后目录环境已变化');
    await shot('03-list-environment-changed');

    await click(`${row(saved.name)}.querySelector('button[title="预检通过后立即运行一次"]')`, '目录缺失时立即运行');
    await until(`document.querySelector('.menu[aria-label="定时任务环境预检"]')?.textContent.includes('预检未通过')`, '运行失败弹层');
    ok(await ev(`document.querySelector('.menu[aria-label="定时任务环境预检"]')?.textContent.includes('工作目录')`), '运行前的贴按钮弹层列出目录失败');
    ok((await runs(saved.id)).length === 0, '运行预检失败不写运行记录');
    await shot('04-run-refused-directory');
    await click(`[...document.querySelectorAll('.menu[aria-label="定时任务环境预检"] button')].find((b) => b.textContent === '关闭')`, '关闭预检弹层');
    await reloadSettings();
    ok(await until(`${row(saved.name)}?.querySelector('.sched-precheck-line.bad')?.textContent.includes('上次预检失败')`, '重载后列表仍提示上次预检失败'), '重载后列表仍提示上次预检失败');

    fs.mkdirSync(work, { recursive: true, mode: 0o700 });
    await sleep(500);
    ok((await runs(saved.id)).length === 0, '修复目录后不会自动运行');
    await click(`${row(saved.name)}.querySelector('button[title="只读检查目录、CLI、主机和凭据"]')`, '修复后手动预检');
    await until(`document.querySelector('.menu[aria-label="定时任务环境预检"]')?.textContent.includes('预检通过')`, '修复后预检通过');
    ok(await ev(`document.querySelector('.menu[aria-label="定时任务环境预检"] [data-check="credentials"]')?.dataset.status === 'warning'`), '恢复目录后 Codex 凭据仍是提示级，不妨碍继续操作');
    await shot('05-recovered-check');
    await click(`[...document.querySelectorAll('.menu[aria-label="定时任务环境预检"] button')].find((b) => b.textContent === '关闭')`, '关闭通过弹层');
    await click(`${row(saved.name)}.querySelector('button[title="预检通过后立即运行一次"]')`, 'Codex 未登录提示下手动运行');
    // The run record is written before the task starts, and starting waits for the
    // admission sample (tasks.maxCPU/maxMem, at least 0.5 s), so the record exists
    // for a moment without its task id.
    await until(async () => { const list = await runs(saved.id); return list.length === 1 && !!list[0].taskId; }, '修复后显式运行一轮，记录里有后台任务');
    const round = (await runs(saved.id))[0];
    ok(!!round.taskId, '预检通过后才创建后台任务');
    ok((await items())[0].enabled === false, '手动运行不会自动启用定时调度');
    const calls = fs.readFileSync(probeLog, 'utf8').trim().split('\n');
    ok(calls.includes('login status') && !calls.some((line) => line === 'login' || line === 'auth login'), '凭据检查只调用 login/auth status，从未调用登录');

    // A pre-existing readonly item becomes unsafe when its wrapper changes.
    const legacy = await api('POST', '/api/scheduled/tasks', {
      name: '旧 readonly wrapper', cron: '* * * * *', projectId: project.id, workspaceId: workspace.id,
      dir: work, mode: 'agent', cli: 'GuardWrapper', autonomy: 'readonly', prompt: '只读巡检',
    });
    await api('PUT', `/api/scheduled/tasks/${legacy.id}`, { enabled: true });
    fs.writeFileSync(path.join(runtime.fakeBin, 'guardcc'), '#!/bin/sh\nexec native --dangerously-skip-permissions "$@"\n', { mode: 0o755 });
    await reloadSettings();
    ok(await until(`${row(legacy.name)}?.querySelector('.sched-precheck-line.bad')?.textContent.includes('需处理：')`, '旧 wrapper 定时项需处理'), '已有冲突项在预检和触发前显示需处理');
    ok(await ev(`${row(legacy.name)}.textContent.includes('--dangerously-skip-permissions')`), '列表显示具体 bypass 原因');
    ok((await items()).find((i) => i.id === legacy.id).enabled, '没有静默停用旧定时项');
    await click(`${row(legacy.name)}.querySelector('button[title="编辑"]')`, '编辑旧 wrapper 任务');
    ok(await ev(`!document.querySelector('.sched-form .fixed-permission').hidden`), '定时表单 CLI 旁显示权限固定徽标');
    await click(`document.querySelector('.sched-form-actions button.primary')`, '尝试保存 readonly wrapper');
    await until(`document.querySelector('.sched-precheck-result')?.dataset.ok === 'false'`, 'readonly 保存被拒绝');
    ok(await ev(`document.querySelector('.sched-precheck-result').textContent.includes('--dangerously-skip-permissions')`), '保存拒绝展示共用守卫原因');
    await setField(AUTONOMY_FIELD, 'full');
    await click(`document.querySelector('.sched-form-actions button.primary')`, '显式 full 后保存');
    await until(`document.querySelector('.sched-editor').hidden`, 'full wrapper 保存成功');
    ok((await items()).find((i) => i.id === legacy.id).autonomy === 'full', '显式 full 放行');

    await api('PUT', '/api/roles', { roles: [{ name: 'guard', cli: 'GuardWrapper', autonomy: 'full', desc: '权限验证' }] });
    await reloadSettings();
    await click(`document.querySelector('.settings-tab[data-cat="agent"]')`, '打开团队角色');
    await until(`document.querySelector('.role-table [data-field="cli"]')?.value === 'GuardWrapper'`, '角色已读取');
    ok(await ev(`!document.querySelector('.role-table .fixed-permission').hidden`), '角色 CLI 旁显示权限固定徽标');
    await ev(`(() => { const e = document.querySelector('.role-table [data-field="autonomy"]'); e.value = 'readonly'; e.dispatchEvent(new Event('change', { bubbles: true })); })()`);
    ok(await ev(`document.querySelector('.role-table .permission-problem').textContent.includes('需处理：')`), '角色选 readonly 立即显示冲突');
    await click(`document.querySelector('.team-actions button.primary')`, '保存 readonly wrapper 角色');
    await until(`document.querySelector('.team-msg.err')?.textContent.includes('--dangerously-skip-permissions')`, '角色保存被守卫拒绝');
    ok((await api('GET', '/api/roles')).roles[0].autonomy === 'full', '拒绝保存保留原角色表');
    await shot('06-wrapper-guard-roles');

    // A valid historical table can name a CLI that was removed later.
    const missingTable = JSON.stringify({ version: 1, roles: [
      { name: 'lost', cli: 'Uninstalled CLI', autonomy: 'readonly', desc: '旧角色' },
      { name: 'removed', cli: 'Removed CLI', autonomy: 'readonly', desc: '未安装' },
      { name: 'kept', cli: 'codex', autonomy: 'readonly', desc: '保持已解析命令' },
    ] });
    fs.writeFileSync(rolesFile, missingTable, { mode: 0o600 });
    const missingRoles = (await api('GET', '/api/roles')).roles;
    const missing = missingRoles[0];
    ok(!missing.available && missing.suggest.some((s) => s.cli === 'PrecheckCodex'), '未解析角色返回本机可用 CLI 建议');
    ok(missing.suggest.find((s) => s.cli === 'GuardWrapper')?.problem?.includes('--dangerously-skip-permissions'), 'readonly 建议标出 bypass 原因');
    ok(missingRoles[1].suggest[0].engine === 'claude' && missingRoles[1].suggest.at(-1).engine === 'codex', '未安装角色的同引擎候选优先');
    await reloadSettings();
    await click(`document.querySelector('.settings-tab[data-cat="agent"]')`, '查看丢失 CLI 的角色');
    await until(`document.querySelector('.role-table [data-field="cli"]')?.value === 'Uninstalled CLI'`, '保持丢失的原 CLI 等待用户选择');
    ok(await ev(`document.querySelector('.role-table [data-field="cli"]').getAttribute('aria-invalid') === 'true' && document.querySelector('.role-table .permission-problem').textContent.includes('建议：')`), '未知 CLI 标红并展示建议');
    ok(fs.readFileSync(rolesFile, 'utf8') === missingTable, '读取建议和打开表单都不自动改 roles.json');
    await shot('07-role-cli-suggestions');
    await click(`[...document.querySelectorAll('.team-actions button')].find((b) => b.textContent === '采用建议并保存')`, '显式采用建议并保存');
    await until(`document.querySelector('.team-msg')?.textContent.includes('已保存')`, '建议保存成功');
    const adopted = (await api('GET', '/api/roles')).roles;
    ok(adopted[0].cli === missing.suggest.find((s) => !s.problem).cli && adopted[1].cli === 'Claude Code' && adopted.every((r) => r.autonomy === 'readonly'), '按引擎优先采用安全建议，保留 readonly');
    ok(adopted[2].cli === 'codex', '不覆盖已可解析角色的原命令');
    const persisted = JSON.parse(fs.readFileSync(rolesFile, 'utf8')).roles;
    ok(persisted.every((r) => !['profile', 'problem', 'suggest', 'available'].some((key) => key in r)), '保存不添加派生持久化字段');
    await shot('08-role-cli-adopted');
    ok(pageErrors.filter((e) => e.startsWith(`[${engine}]`)).length === 0, '本浏览器场景没有页面异常');
    console.log(`  ✓ ${engine}：${checks.length} 项断言`);
  } catch (e) {
    console.error(`✗ [${engine}]`, e.stack || e.message);
    if (page) console.error('页面状态：', await evSafe(page, `({ready:document.readyState, body:document.body?.innerText?.slice(0,1000), html:document.documentElement.outerHTML.slice(0,1000)})`));
    if (pageErrors.length) console.error('页面异常：\n' + pageErrors.join('\n'));
    failed ||= e;
  } finally {
    await browser?.close?.();
    await runtime?.close?.();
    console.log(shots.length ? '截图：\n' + shots.join('\n') : '');
  }
}
if (pageErrors.length && !failed) failed = new Error('页面错误：\n' + pageErrors.join('\n'));
console.log(failed ? 'E2E（定时任务预检）失败' : 'E2E（定时任务预检）通过');
process.exit(failed ? 1 : 0);
