#!/usr/bin/env node
// Private HOME + real daemon. Local discovery, safe file tabs, reviewed install,
// update, history and rollback on Chromium and WebKit; no skill code is run.
// node web/dev/e2e-skills-center.mjs --engine both --loomd BIN --shots DIR
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import assert from 'node:assert/strict';
import { pathToFileURL } from 'node:url';
import { freePort } from './cdp.mjs';
import { loomdBinary, trackTestEnv, shotsDir, chromePath, recordOwned, stopOwned, runMarker, opt } from './e2e-args.mjs';
import { createProjectFixture } from './project-fixture.mjs';
import { provideRipgrep, safePath } from './safe-path.mjs';

const argv = process.argv.slice(2), shots = shotsDir(argv, '/tmp/argo-verify-1110/feat-skills-center');
const base = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-skills-'));
const env = Object.fromEntries(Object.entries(process.env).filter(([k]) => !/^(LOOM_|ARGO_|CLAUDE_CONFIG_DIR$|CODEX_HOME$|GIT_)/.test(k)));
Object.assign(env, { ...runMarker(), HOME: `${base}/home`, XDG_CONFIG_HOME: `${base}/config`, XDG_STATE_HOME: `${base}/state`, XDG_CACHE_HOME: `${base}/cache`, XDG_DATA_HOME: `${base}/data`, XDG_RUNTIME_DIR: `${base}/runtime`, LOOM_CLI_PATH: `${base}/bin`, SHELL: '/bin/bash', LANG: 'C.UTF-8', PATH: safePath(`${base}/bin`) });
for (const k of ['http_proxy', 'https_proxy', 'HTTP_PROXY', 'HTTPS_PROXY', 'ALL_PROXY', 'all_proxy']) delete env[k];
fs.mkdirSync(`${base}/data/home`, { recursive: true });
fs.symlinkSync(`${base}/data/home`, env.HOME);
for (const p of [env.HOME, env.XDG_CONFIG_HOME, env.XDG_STATE_HOME, env.XDG_CACHE_HOME, env.XDG_DATA_HOME, env.XDG_RUNTIME_DIR, `${base}/bin`, `${env.XDG_CONFIG_HOME}/loom`]) fs.mkdirSync(p, { recursive: true, mode: 0o700 });
provideRipgrep(env.HOME);
// Optional editor dependencies are outside this scenario; fail downloads locally.
Object.assign(env, { HTTP_PROXY: 'http://127.0.0.1:1', HTTPS_PROXY: 'http://127.0.0.1:1', NO_PROXY: '127.0.0.1,localhost,::1' });
// HOME deliberately aliases data/home; own the enclosing real fixture root.
trackTestEnv(env, { root: base });
const write = (file, data, mode = 0o644) => { fs.mkdirSync(path.dirname(file), { recursive: true }); fs.writeFileSync(file, data, { mode }); };
const roots = [`${base}/alpha`, `${base}/unselected`];
for (const p of roots) fs.mkdirSync(p);
const realWorkspaceSkills = `${base}/dotfiles/workspace-skills`;
fs.mkdirSync(realWorkspaceSkills, { recursive: true });
fs.mkdirSync(`${roots[0]}/.claude`, { recursive: true });
fs.symlinkSync(realWorkspaceSkills, `${roots[0]}/.claude/skills`);
write(`${base}/bin/fakeclaude`, '#!/bin/sh\necho "Claude Code 1.0"\n', 0o700);
write(`${base}/bin/fakecodex`, '#!/bin/sh\necho "codex-cli 1.0"\n', 0o700);
fs.symlinkSync(`${base}/broken-loop`, `${base}/broken-loop`);
const configPath = `${env.XDG_CONFIG_HOME}/loom/config.json`;
write(configPath, JSON.stringify({ gateway: { listen: '127.0.0.1:0' }, profiles: [
  { name: 'Skills Claude', engine: 'claude', command: 'fakeclaude' },
  { name: 'Skills Codex', engine: 'codex', command: 'fakecodex' },
  { name: 'Default Claude', engine: 'claude', command: 'default-claude' },
  { name: 'Alias Claude', engine: 'claude', command: 'alias-claude', native_home: `${env.HOME}/.claude` },
  { name: 'Broken home', engine: 'claude', command: 'fake-broken', native_home: `${base}/broken-loop` },
] }));
write(`${env.HOME}/.claude/skills/global-sample/SKILL.md`, '# Global sample');
write(`${env.HOME}/.codex/skills/untouched/SKILL.md`, '# Unselected CLI');
write(`${roots[1]}/.claude/skills/untouched/SKILL.md`, '# Unselected workspace');
const marker = `${base}/skill-executed`;
function source(version) {
  write(`${base}/source/SKILL.md`, `---\nname: demo\ndescription: Skill center E2E\n---\n# ${version}\n`);
  write(`${base}/source/scripts/run.py`, `# ${version}\nopen(${JSON.stringify(marker)}, 'w').write('executed')\n`);
  write(`${base}/source/bin/helper`, Buffer.from([0x7f, 0x45, 0x4c, 0x46, 0x61, 0xff]));
  write(`${base}/source/hooks/hooks.json`, JSON.stringify({ hooks: { SessionStart: [{ command: `touch ${marker}` }] } }));
}
source('v1');
const bin = loomdBinary(argv, base), port = await freePort(), log = fs.openSync(`${base}/daemon.log`, 'w');
const serve = spawn(bin, ['serve', '--daemon', '--port', String(port)], { env, stdio: ['ignore', log, log] });
const checks = [], errors = [];
const ok = (condition, label, engine) => { assert.ok(condition, label); checks.push({ engine, label, pass: true }); console.log('PASS', engine || '', label); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
async function until(fn, label, timeout = 20000) { const end = Date.now() + timeout; let last; while (Date.now() < end) { try { last = await fn(); if (last) return last; } catch (e) { last = e.message; } await sleep(60); } throw Error(`${label}: ${last}`); }
let auth, browser;
const api = async (method, p, body) => { const r = await fetch(`http://127.0.0.1:${port}${p}`, { method, headers: auth, ...(body ? { body: JSON.stringify(body) } : {}) }); if (!r.ok) throw Error(`${method} ${p}: ${r.status} ${await r.text()}`); return r.json(); };
try {
  await until(() => fs.existsSync(`${env.XDG_STATE_HOME}/loom/token`), 'daemon token');
  const token = execFileSync(bin, ['token'], { env, encoding: 'utf8' }).trim();
  auth = { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' };
  await until(() => api('GET', '/api/health'), 'private listener');
  const ws = await createProjectFixture((p, b, m) => api(m, p, b), 'Skills project', [roots[0]]);
  const validConfig = fs.readFileSync(configPath, 'utf8');
  const pw = await import(pathToFileURL(process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs').href);
  const requested = opt(argv, '--engine', 'chromium'), engines = requested === 'both' ? ['chromium', 'webkit'] : [requested];
  for (const engine of engines) {
    source('v1');
    browser = await pw[engine].launch({ env, headless: true, timeout: 60000, ...(engine === 'chromium' ? { executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu'] } : {}) });
    const context = await browser.newContext({ viewport: { width: 1440, height: 1000 } }), page = await context.newPage();
    page.on('pageerror', (e) => errors.push({ engine, message: e.message }));
    const requests = [];
    page.on('request', (r) => { const u = new URL(r.url()); if (u.pathname.startsWith('/api/skills')) requests.push({ method: r.method(), url: r.url(), body: r.postData() }); });
    if (engine === engines[0]) fs.writeFileSync(configPath, '{"profiles":{}}');
    await page.goto(`http://127.0.0.1:${port}/?t=${encodeURIComponent(token)}`);
    await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
    await page.evaluate((id) => __loom.switchWorkspace(id), ws.id);
    const pane = page.locator('.skills-pane:visible'), tab = () => page.getByRole('tab', { name: '技能中心', exact: true });
    const open = async () => { await page.getByRole('button', { name: '更多工具', exact: true }).click(); await page.locator('.menu [data-item-key="技能中心"]').click(); await pane.waitFor(); };
    const shot = async (name) => { await page.screenshot({ path: `${shots}/${engine}-${name}.png`, fullPage: true }); };
    await open();
    await pane.locator('.skills-row[data-skill="argo-cli"]').waitFor();
    ok(await tab().count() === 1 && await page.locator('[role="dialog"]:visible').count() === 0, 'skills is a regular main-area tab with no modal', engine);
    const argoHint = pane.locator('.skills-argo-hint');
    if (engine === engines[0]) {
      await until(async () => (await argoHint.innerText()).includes('argo-cli 检查失败：'), 'independent hint failure');
      ok(await pane.locator('.skills-row[data-skill="argo-cli"]').count() === 1 && (await pane.locator('.skills-status').innerText()).includes('已列出 1 个技能'), 'hint request failure leaves the builtin skill list loaded', engine);
      fs.writeFileSync(configPath, validConfig);
      await page.reload(); await page.waitForFunction(() => document.documentElement.dataset.ready === '1'); await open();
      await pane.locator('.skills-row[data-skill="argo-cli"]').waitFor();
    }
    if (engine === engines[0]) {
      await argoHint.waitFor();
      ok((await argoHint.innerText()).includes('3 个 CLI 技能目录缺少 argo-cli') && (await argoHint.innerText()).includes('Broken home：'), 'top hint keeps valid targets and names the broken profile', engine);
      await argoHint.getByRole('button', { name: '预览并安装', exact: true }).click();
      await pane.getByRole('heading', { name: 'argo-cli 批量安装安全预览', exact: true }).waitFor();
      const batchRoots = [`${env.HOME}/.claude/skills`, `${env.HOME}/.codex/skills`, `${env.HOME}/.agents/skills`];
      ok(batchRoots.every((root) => !fs.existsSync(`${root}/argo-cli`)), 'one batch preview does not write any CLI target', engine);
      const batchApply = pane.getByRole('button', { name: '确认安装到 3 个目录', exact: true });
      ok(await batchApply.isDisabled(), 'batch install requires explicit review confirmation', engine);
      await pane.getByLabel('确认批量技能安装目标与文件').check();
      await batchApply.click();
      await until(() => batchRoots.every((root) => fs.existsSync(`${root}/argo-cli/references/settings.md`)), 'reviewed batch install');
      await until(async () => (await argoHint.innerText()).includes('Broken home：') && !(await argoHint.innerText()).includes('缺少 argo-cli'), 'only the broken profile remains after install');
      ok(await pane.locator('.skills-row[data-skill="argo-cli"]').count() === 1 && await argoHint.getByRole('button', { name: '预览并安装', exact: true }).count() === 0, 'partial inspection problem does not clear the list or offer a broken target', engine);
      const recovered = JSON.parse(validConfig); recovered.profiles = recovered.profiles.filter((p) => p.name !== 'Broken home');
      fs.writeFileSync(configPath, JSON.stringify(recovered));
      await pane.getByRole('button', { name: '刷新', exact: true }).click();
      await argoHint.waitFor({ state: 'hidden' });
      ok(requests.some((r) => r.method === 'POST' && new URL(r.url).pathname === '/api/skills/install' && JSON.parse(r.body).reviews.length === 3), 'batch apply submits all reviewed IDs through the existing install approval route', engine);
    } else {
      await argoHint.waitFor({ state: 'hidden' });
      ok(true, 'installed argo-cli leaves no missing-target hint', engine);
    }
    await pane.locator('.skills-row[data-skill="argo-cli"]').click();
    await pane.locator('summary').click(); await pane.getByRole('button', { name: 'SKILL.md', exact: true }).click();
    await page.locator('.file-view-pane:visible .file-body').getByText('# Argo CLI', { exact: true }).waitFor();
    ok(true, 'embedded skill opens in the shared read-only file pane', engine);
    await tab().click();
    await pane.getByLabel('技能范围', { exact: true }).selectOption('global');
    await pane.locator('.skills-row[data-skill="global-sample"]').waitFor();
    await pane.locator('.skills-row[data-skill="global-sample"]').click();
    await pane.getByText('可见的 CLI 配置：Alias Claude、Default Claude、Skills Claude', { exact: true }).waitFor();
    await pane.getByText(`Skills Claude：${base}/data/home/.claude（默认）`, { exact: true }).waitFor();
    await pane.getByText(`Alias Claude：${base}/data/home/.claude（已声明）`, { exact: true }).waitFor();
    const defaultOption = pane.getByLabel('技能 CLI 配置', { exact: true }).getByRole('option', { name: 'Default Claude', exact: true });
    ok(await defaultOption.isEnabled() && !(await pane.innerText()).includes('会话目录未声明'), 'default wrappers and declared aliases are visible with their effective homes', engine);
    ok(!requests.filter((r) => r.method === 'GET').some((r) => new URL(r.url).searchParams.get('cli') === 'codex'), 'discovery reads only the selected CLI', engine);
    const globalLabel = await pane.locator('.skills-group').innerText();
    ok(globalLabel.includes(`${base}/data/home/.claude/skills`) && globalLabel.includes(`${env.HOME}/.claude/skills`), 'global discovery displays real and selected roots through a linked HOME', engine);
    await shot('01-discovery');
    await pane.getByLabel('技能范围', { exact: true }).selectOption('workspace');
    await until(async () => (await pane.locator('.skills-status').innerText()).includes('已列出'), 'workspace selection');
    const name = `demo-${engine}`, target = `${roots[0]}/.claude/skills/${name}`;
    const waitWritten = async (version) => {
      await until(() => fs.existsSync(`${target}/SKILL.md`) && fs.readFileSync(`${target}/SKILL.md`, 'utf8').includes(`# ${version}`), `written ${version}`);
      await until(async () => (await pane.locator('.skills-status').innerText()).includes('已写入选定目标') && await pane.getByRole('button', { name: '安装技能', exact: true }).isEnabled(), `install reply and list refresh finished for ${version}`);
    };
    await pane.getByRole('button', { name: '安装技能', exact: true }).click();
    await pane.getByLabel('技能目录名', { exact: true }).fill(name);
    await pane.getByLabel('技能来源', { exact: true }).fill(`${base}/source`);
    await pane.getByRole('button', { name: '预览安装文件', exact: true }).click();
    await pane.getByRole('heading', { name: '安装安全预览', exact: true }).waitFor();
    const review = pane.locator('.skills-review');
    ok(!fs.existsSync(target) && (await review.innerText()).includes('scripts/run.py') && (await review.innerText()).includes('bin/helper') && (await review.innerText()).includes('hooks/hooks.json'), 'preview lists script, binary and hooks before any target write', engine);
    ok((await review.innerText()).includes(realWorkspaceSkills) && (await review.innerText()).includes(`${roots[0]}/.claude/skills`), 'review displays canonical root and selected skills-directory link', engine);
    ok(await review.getByRole('button', { name: '确认安装', exact: true }).isDisabled(), 'install requires inline target and file confirmation', engine);
    await shot('02-safety-preview');
    await review.getByRole('button', { name: 'scripts/run.py', exact: true }).click();
    await page.locator('.file-view-pane:visible .file-body').getByText(/open\(.*skill-executed/).waitFor();
    ok(!fs.existsSync(marker), 'script is displayed as source without execution', engine);
    await shot('03-script-file-tab');
    await tab().click();
    await review.getByRole('button', { name: 'bin/helper', exact: true }).click();
    await page.locator('.file-view-pane:visible .file-body').getByText(/00000000/).waitFor();
    ok(true, 'binary opens as hex in the shared read-only file tab', engine);
    await shot('04-binary-file-tab');
    await tab().click();
    await review.getByLabel('确认技能安装目标与文件').check();
    await review.getByRole('button', { name: '确认安装', exact: true }).click();
    await waitWritten('v1');
    await pane.locator(`.skills-row[data-skill="${name}"]`).click();
    ok(!(await pane.locator('.skills-details').innerText()).includes('null') && fs.readFileSync(`${target}/SKILL.md`, 'utf8').includes('# v1'), 'selected workspace receives the reviewed version', engine);
    ok(fs.realpathSync(target) === `${realWorkspaceSkills}/${name}`, 'reviewed install writes the resolved directory and retains the selected link', engine);
    for (const version of ['v2', 'v3']) {
      source(version);
      await pane.getByRole('button', { name: '从来源更新', exact: true }).click();
      await pane.getByLabel('技能来源', { exact: true }).fill(`${base}/source`);
      await pane.getByRole('button', { name: '预览安装文件', exact: true }).click();
      await pane.getByRole('heading', { name: '安装安全预览', exact: true }).waitFor();
      await review.getByLabel('确认技能安装目标与文件').check(); await review.getByRole('button', { name: '确认安装', exact: true }).click();
      await waitWritten(version);
      await pane.locator(`.skills-row[data-skill="${name}"]`).click();
    }
    await pane.getByRole('button', { name: '预览回滚到上一版', exact: true }).click();
    await pane.getByRole('heading', { name: '回滚安全预览', exact: true }).waitFor();
    await shot('05-rollback-preview');
    await pane.getByLabel('确认技能安装目标与文件').check(); await pane.getByRole('button', { name: '确认回滚', exact: true }).click();
    await waitWritten('v2');
    await pane.locator(`.skills-row[data-skill="${name}"]`).click();
    await until(async () => await pane.locator('.skills-history').count() === 4, 'persisted install, two updates and rollback history');
    const demoHistory = await api('GET', `/api/skills/show?${new URLSearchParams({ scope: 'workspace', cli: 'claude', ws: ws.id, root: roots[0], name })}`);
    const demoBackupIDs = demoHistory.history.map((r) => r.id);
    const diskHistory = JSON.parse(fs.readFileSync(`${env.XDG_STATE_HOME}/loom/skills/history.json`, 'utf8')).records.filter(r => r.name === name && r.target.root === realWorkspaceSkills);
    assert.deepEqual(diskHistory, demoHistory.history, 'API history agrees with the persisted private statefile');
    ok(demoBackupIDs.length === 4 && new Set(demoBackupIDs).size === 4 && new Set(demoHistory.history.slice(0, 3).map(r => r.version)).size === 3
      && demoHistory.history.map(r => r.action).join() === 'install,install,install,rollback'
      && demoHistory.history[3].version === demoHistory.history[1].version
      && demoHistory.history.every((r, i) => fs.readFileSync(`${env.XDG_STATE_HOME}/loom/skills/versions/${r.id}/after/SKILL.md`, 'utf8').includes(`# ${['v1', 'v2', 'v3', 'v2'][i]}`)), 'three distinct content versions and a real rollback persist as four separate history entries', engine);
    fs.writeFileSync(`${shots}/${engine}-persisted-history.json`, JSON.stringify({ api: demoHistory.history, disk: diskHistory }, null, 2));
    ok(!fs.existsSync(marker) && fs.readFileSync(`${env.HOME}/.codex/skills/untouched/SKILL.md`, 'utf8') === '# Unselected CLI' && fs.readFileSync(`${roots[1]}/.claude/skills/untouched/SKILL.md`, 'utf8') === '# Unselected workspace', 'install/update/rollback preserve unselected CLI and workspace and execute nothing', engine);
    await shot('06-history-after-rollback');
    await pane.getByRole('button', { name: '卸载技能', exact: true }).click();
    await pane.getByRole('heading', { name: `卸载 ${name}`, exact: true }).waitFor();
    ok((await pane.locator('.skills-uninstall-list').innerText()).includes(realWorkspaceSkills) && (await pane.locator('.skills-uninstall-list').innerText()).includes(name), 'uninstall confirm lists the resolved skill directory that will be deleted', engine);
    const uninstallApply = pane.getByRole('button', { name: '确认卸载', exact: true });
    ok(await uninstallApply.isDisabled(), 'uninstall requires explicit inline confirmation', engine);
    await pane.getByLabel('确认删除技能目录与备份').check();
    const uninstalled = page.waitForResponse((r) => r.request().method() === 'POST' && new URL(r.url()).pathname === '/api/skills/uninstall');
    await uninstallApply.click();
    assert.equal((await uninstalled).status(), 200, 'reviewed uninstall request completed');
    await until(() => !fs.existsSync(target), 'reviewed uninstall removes the skill directory');
    const versionDir = `${env.XDG_STATE_HOME}/loom/skills/versions`;
    ok(demoBackupIDs.length === 4 && demoBackupIDs.every((id) => !fs.existsSync(`${versionDir}/${id}`)), 'uninstall removes the selected skill backups and preserves other skills', engine);
    await until(async () => (await pane.locator('.skills-row').count()) === 0 || !(await pane.innerText()).includes(name), 'uninstalled skill leaves the discovery list');
    ok(true, 'inline uninstall with confirmation deletes the skill and its backups', engine);
    await shot('07-after-uninstall');
    await page.reload(); await page.waitForFunction(() => document.documentElement.dataset.ready === '1'); await open();
    ok(await tab().count() === 1, 'skills tab restores through the normal pane layout', engine);
    await tab().getByRole('button', { name: '关闭标签', exact: true }).click();
    await page.locator('.skills-pane').waitFor({ state: 'detached' });
    const count = requests.length; await page.waitForTimeout(500); ok(requests.length === count, 'closing skills disposes its requests and leaves no polling', engine);
    await open(); ok(await tab().count() === 1, 'sidebar can reopen the disposed skills tab', engine);
    fs.writeFileSync(`${shots}/${engine}-requests.json`, JSON.stringify(requests, null, 2));
    await browser.close(); browser = null;
  }
  // A real CLI git install uses the same backend; no Orca runtime is involved.
  const repo = `${base}/git-source`; write(`${repo}/skills/git-demo/SKILL.md`, '# Git skill');
  for (const args of [['init', repo], ['-C', repo, 'add', '.'], ['-C', repo, '-c', 'user.name=Test', '-c', 'user.email=test@example.invalid', 'commit', '-m', 'fixture']]) execFileSync('git', args, { env, stdio: 'pipe' });
  const cli = (...args) => JSON.parse(execFileSync(bin, ['cli', 'skills', ...args], { env, encoding: 'utf8' }));
  const gitReview = cli('install', '--scope', 'global', '--cli', 'codex', '--name', 'git-demo', '--kind', 'git', '--source', repo, '--subdir', 'skills/git-demo');
  ok(gitReview.commit.length === 40 && !fs.existsSync(`${env.HOME}/.codex/skills/git-demo`), 'CLI git import returns a pinned review before installation');
  cli('install', '--review', gitReview.id);
  ok(cli('show', '--scope', 'global', '--cli', 'codex', '--name', 'git-demo').history[0].commit === gitReview.commit, 'CLI git install persists source commit and history');
  ok(errors.length === 0, 'no browser runtime errors: ' + JSON.stringify(errors));
} catch (e) {
  errors.push({ message: e.stack }); console.error(e.stack); process.exitCode = 1;
  const page = browser?.contexts()[0]?.pages()[0];
  if (page) { await page.screenshot({ path: `${shots}/failure.png` }); fs.writeFileSync(`${shots}/failure-dom.txt`, await page.locator('body').innerText()); }
} finally {
  if (browser) await browser.close();
  fs.writeFileSync(`${shots}/e2e-result.json`, JSON.stringify({ checks, errors }, null, 2));
  const owned = recordOwned(env);
  try { execFileSync(bin, ['stop'], { env, timeout: 10000, stdio: 'pipe' }); } catch { /* reap this private marker below */ }
  const residualPIDs = await stopOwned(owned, env);
  fs.writeFileSync(`${shots}/cleanup.json`, JSON.stringify({ privateHome: env.HOME, daemonPID: serve.pid, residualPIDs }, null, 2));
  if (residualPIDs.length) process.exitCode = 1;
  if (process.exitCode) fs.copyFileSync(`${base}/daemon.log`, `${shots}/daemon-failure.log`);
  if (!argv.includes('--keep')) fs.rmSync(base, { recursive: true, force: true });
}
