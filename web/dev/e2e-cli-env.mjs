#!/usr/bin/env node
// 「CLI 设置里的环境变量」 on two real daemons (feat/doctor-cli-env): the local
// serve (the page's own host) and a remote one registered with it, each with
// its own HOME, its own login shell and its own Claude settings.json whose PATH
// ends in a literal $PATH; the local host also gets a Codex config.toml whose
// shell_environment_policy.set has the same PATH (feat/polish-theme-doctor).
//
// What it proves on a real page and real files:
//   - `argo doctor` (CLI) and GET /api/doctor each show a cli-env warning with
//     file and key names, what the PATH loses, and no env value (the settings
//     hold a token); the daemon logs hold none either;
//   - each host checks its own HOME: the remote's doctor names the remote's file
//     and keys, the local's names the local's, and the router's prefixed route
//     reaches the remote's own scan;
//   - 设置 › Agent shows the group; 「修复预览」 shows only the PATH line and
//     writes nothing; cancel writes nothing; a file changed after the preview
//     answers 409 and re-previews without writing; 「确认修改」 writes only the
//     PATH literal (every other byte of the file kept), keeps the mode and a .bak;
//   - an Agent calling the fix gets a pending approval; a rejection writes
//     nothing, a confirmation writes and is audited;
//   - focused on the remote host the page reads and fixes the remote's file and
//     leaves the local one alone;
//   - Codex: the same scan, preview, confirmation and .bak for config.toml's
//     shell_environment_policy.set.PATH, changing only that one string.
//
// Usage: node web/dev/e2e-cli-env.mjs [--loomd <path>] [--shots <dir>]
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import assert from 'node:assert/strict';
import { pathToFileURL } from 'node:url';
import { loomdBinary, shotsDir, chromePath, runMarker } from './e2e-args.mjs';
import { createFixture } from './multihost-fixture.mjs';

const args = process.argv.slice(2);
const binary = loomdBinary(args);
const out = shotsDir(args, '/tmp/argo-verify-1110/feat-doctor-cli-env/shots');
const fx = createFixture({ binary, out, prefix: 'cli-env-e2e-' });
const { ok, wait, envFor, startHost, call, project, cleanup, token, openRegister, command } = fx;
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const q = (s) => `'${String(s).replaceAll("'", "'\\''")}'`;

const SECRET = { local: 'sk-ant-LOCAL-secret-0123', remote: 'sk-ant-REMOTE-secret-4567', codex: 'sk-codex-LOCAL-secret-8901' };

// A host's HOME: a Go toolchain only its login shell's PATH has, and a Claude
// settings.json with a literal $PATH (pretty-printed, tab-free, with a token).
function prepare(host, name) {
  const home = host.env.HOME;
  const goBin = `${home}/sdk/${name}/bin`;
  fs.mkdirSync(goBin, { recursive: true });
  fs.writeFileSync(`${goBin}/go`, '#!/bin/sh\n', { mode: 0o755 });
  fs.writeFileSync(`${home}/.bash_profile`, `export PATH="$HOME/sdk/${name}/bin:$PATH"\n`);
  fs.mkdirSync(`${home}/.claude`, { recursive: true });
  const extra = name === 'local' ? { TMPDIR: '$HOME/tmp' } : { CACHE_DIR: '~/cache' };
  const lead = name === 'local' ? `${home}/.local/bin` : '/usr/local/remote-bin';
  const env = { ANTHROPIC_AUTH_TOKEN: SECRET[name], PATH: `${lead}:$PATH`, ...extra };
  const text = JSON.stringify({ model: 'opus', env, permissions: { allow: ['Bash(ls:*)'] } }, null, 2) + '\n';
  const file = `${home}/.claude/settings.json`;
  fs.writeFileSync(file, text, { mode: 0o600 });
  return { home, goBin, file, text, lead };
}

const local = envFor('local');
const remote = envFor('remote');
Object.assign(local.env, runMarker());
Object.assign(remote.env, runMarker());
local.token = token('a');
remote.token = token('b');
const L = prepare(local, 'local');
const R = prepare(remote, 'remote');

// The local host also has an Agent CLI that asks for the settings fix.
const done = `${local.base}/agent-done`;
const agentOut = `${local.base}/agent`;
fs.writeFileSync(`${local.base}/bin/fakeclaude`, `#!/bin/sh
if [ "$1" = "--version" ] || [ "$1" = "-v" ]; then echo 'fake 1.0.0'; exit 0; fi
if [ -z "\${LOOM_RUN_ID:-}" ]; then exit 0; fi
set -eu
NODE=${q(process.execPath)}
FILE=${q(L.file)}
${q(binary)} cli api POST /api/doctor/cli-env/preview --data "$($NODE -e 'process.stdout.write(JSON.stringify({file: process.argv[1]}))' "$FILE")" > ${q(agentOut + '-preview.json')}
revision=$($NODE -e 'process.stdout.write(JSON.parse(require("fs").readFileSync(process.argv[1],"utf8")).revision)' ${q(agentOut + '-preview.json')})
body=$($NODE -e 'process.stdout.write(JSON.stringify({file: process.argv[1], revision: process.argv[2]}))' "$FILE" "$revision")
${q(binary)} cli api POST /api/doctor/cli-env/fix --data "$body" > ${q(agentOut + '-pending1.json')}
${q(binary)} cli api POST /api/doctor/cli-env/fix --data "$body" > ${q(agentOut + '-pending2.json')}
printf done > ${q(done)}
trap 'exit 0' TERM INT HUP
while :; do sleep 1; done
`, { mode: 0o700 });
const cfgPath = `${local.config}/config.json`;
const cfg = JSON.parse(fs.readFileSync(cfgPath, 'utf8'));
cfg.profiles = [{ name: 'Settings Fixer', engine: 'claude', command: 'fakeclaude' }];
fs.writeFileSync(cfgPath, JSON.stringify(cfg), { mode: 0o600 });

const read = (f) => fs.readFileSync(f, 'utf8');
const mode = (f) => fs.statSync(f).mode & 0o777;
const doctor = (env, argv) => {
  const r = spawnSync(binary, argv, { env, encoding: 'utf8', timeout: 90000 });
  return { out: r.stdout, text: r.stdout + r.stderr, status: r.status };
};

let browser;
try {
  await startHost(local, { local: true });
  await startHost(remote, { local: false });
  const LOCAL_ID = '11111111-1111-4111-8111-111111111111';
  const REMOTE_ID = '22222222-2222-4222-8222-222222222222';
  const reg = await openRegister(local);
  await command(reg, { op: 'register', hostID: LOCAL_ID, name: '本机', kind: 'local', endpoint: `127.0.0.1:${local.port}`, bearer: local.token });
  await command(reg, { op: 'register', hostID: REMOTE_ID, name: '远端开发机', kind: 'remote', endpoint: `127.0.0.1:${remote.port}`, bearer: remote.token, capabilities: ['projects', 'terminals.flow'] });

  // ---- 1. doctor: CLI and API, per host, no values ----
  const cliDoc = doctor(local.env, ['doctor', '--json']);
  const cliReport = JSON.parse(cliDoc.out);
  const cliCheck = cliReport.checks.find((c) => c.id === 'cli-env');
  ok(cliCheck?.status === 'warn', 'argo doctor --json has a cli-env warning');
  ok(cliCheck.detail.includes('.claude/settings.json') && cliCheck.detail.includes('PATH、TMPDIR') && cliCheck.detail.includes('不展开'), 'the CLI doctor names the file and the keys: ' + cliCheck.detail);
  ok(/\bgo\b/.test(cliCheck.detail) && cliCheck.detail.includes('找不到'), 'and the tools the replaced PATH loses (go from this host\'s login shell)');
  ok(cliCheck.remedy.includes('修复预览'), 'with the way to fix it');
  const cliText = doctor(local.env, ['doctor']).text;
  ok(/\[warn\] CLI 设置里的环境变量：/.test(cliText), 'the text report has the row: ' + cliText.split('\n').find((l) => l.includes('CLI 设置里的环境变量')));
  ok(!cliDoc.text.includes(SECRET.local) && !cliText.includes(SECRET.local), 'neither CLI report holds the token');

  const apiLocal = await call(local, 'GET', '/api/doctor');
  const apiRemote = await call(remote, 'GET', '/api/doctor');
  const cLocal = apiLocal.checks.find((c) => c.id === 'cli-env');
  const cRemote = apiRemote.checks.find((c) => c.id === 'cli-env');
  ok(cLocal.status === 'warn' && cLocal.detail.includes('PATH、TMPDIR') && !cLocal.detail.includes('CACHE_DIR'), 'the local host\'s /api/doctor reports its own keys: ' + cLocal.detail);
  ok(cRemote.status === 'warn' && cRemote.detail.includes('CACHE_DIR') && !cRemote.detail.includes('TMPDIR'), 'the remote host\'s /api/doctor reports its own keys: ' + cRemote.detail);
  ok(!JSON.stringify(apiLocal).includes(SECRET.local) && !JSON.stringify(apiRemote).includes(SECRET.remote) && !JSON.stringify(apiRemote).includes(SECRET.local), 'no /api/doctor body holds a token');
  const viaRouter = await call(local, 'GET', `/api/hosts/${REMOTE_ID}/doctor/cli-env`);
  ok(viaRouter.files.length === 1 && viaRouter.files[0].path === R.file && viaRouter.files[0].keys.join() === 'CACHE_DIR,PATH', 'through the router the remote\'s scan reads the remote\'s own HOME: ' + viaRouter.files[0].path);
  const ownLocal = await call(local, 'GET', '/api/doctor/cli-env');
  ok(ownLocal.files[0].path === L.file && ownLocal.files[0].fixable === true && ownLocal.files[0].pathLoss.tools.includes('go') && ownLocal.files[0].pathLoss.missing.includes(L.goBin), 'the local scan names the local file, fixable, go missing from ' + L.goBin);
  for (const name of ['local-serve', 'remote-serve', 'local-ptyd', 'remote-ptyd']) {
    const log = fs.existsSync(`${out}/${name}.log`) ? read(`${out}/${name}.log`) : '';
    ok(!log.includes('sk-ant-'), `${name}.log holds no token`);
  }

  // ---- 2. the settings page on the local host ----
  const pwPath = process.env.LOOM_PLAYWRIGHT || '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs';
  const imported = await import(pathToFileURL(pwPath).href);
  const pw = imported.default || imported;
  browser = await pw.chromium.launch({ headless: true, executablePath: chromePath(), args: ['--no-sandbox', '--disable-gpu'], timeout: 60000 });
  const context = await browser.newContext({ viewport: { width: 1280, height: 900 } });
  const page = await context.newPage();
  const pageErrors = [];
  page.on('pageerror', (e) => pageErrors.push(e.message));
  const requests = [];
  page.on('request', (r) => { const u = new URL(r.url()); if (u.pathname.includes('doctor/cli-env')) requests.push(`${r.method()} ${u.pathname}`); });
  await page.goto(`${local.base}/?t=${local.token}`);
  await page.waitForFunction(() => document.documentElement.dataset.ready === '1');
  await project(local, 'cli-env', `${local.work}/repo`);
  const openAgentSettings = async () => {
    await page.evaluate(() => import('/js/settings.js').then((m) => m.openSettings('agent')));
    await page.locator('#settings .settings-tab[data-cat="agent"]').click();
  };
  await openAgentSettings();
  const group = page.locator('#settings .cli-env:not([hidden])');
  await group.waitFor();
  let text = await group.innerText();
  ok(text.includes(L.file) && text.includes('PATH、TMPDIR') && text.includes('用户设置') && /go/.test(text) && text.includes(L.goBin), '设置 › Agent shows the local file, keys and what PATH loses');
  ok(!text.includes(SECRET.local), 'the group shows no env value');
  await page.screenshot({ path: `${out}/settings-group.png` });

  await group.getByRole('button', { name: '修复预览' }).click();
  const dialog = page.getByRole('dialog');
  await dialog.waitFor();
  const del = await dialog.locator('.cli-env-line.del').allInnerTexts();
  const add = await dialog.locator('.cli-env-line.add').allInnerTexts();
  const expectedPath = `${L.lead}:${L.goBin}:`; // login PATH starts with this host's Go dir
  ok(del.length === 1 && del[0].includes('"PATH"') && del[0].includes('$PATH') && add.length === 1 && add[0].includes(expectedPath) && !add[0].includes('$PATH'), `the preview is one PATH line: - ${del[0]} / + ${add[0].slice(0, 120)}…`);
  const dialogText = await dialog.innerText();
  ok(!dialogText.includes(SECRET.local) && !dialogText.includes('TMPDIR') && !dialogText.includes('opus'), 'the diff shows nothing but PATH');
  ok(read(L.file) === L.text, 'the preview wrote nothing');
  await page.screenshot({ path: `${out}/preview-dialog.png` });
  await dialog.getByRole('button', { name: '取消' }).click();
  await dialog.waitFor({ state: 'detached' });
  ok(read(L.file) === L.text && !fs.existsSync(`${L.file}.bak`), 'cancel writes nothing and leaves no backup');

  // The file changes after the preview: 409, the preview is regenerated, nothing is written.
  await group.getByRole('button', { name: '修复预览' }).click();
  await dialog.waitFor();
  const changed = L.text.replace('"model": "opus"', '"model": "sonnet"');
  fs.writeFileSync(L.file, changed, { mode: 0o600 });
  await dialog.getByRole('button', { name: '确认修改' }).click();
  await dialog.locator('.error-text', { hasText: '预览后变了' }).waitFor();
  ok(read(L.file) === changed && !fs.existsSync(`${L.file}.bak`), 'a file changed after the preview is not written: 409 shown, regenerated');
  await dialog.getByRole('button', { name: '确认修改' }).click();
  await dialog.waitFor({ state: 'detached' });
  await wait(() => read(L.file) !== changed, 'the confirmed fix is written');
  const fixed = read(L.file);
  const literalOld = `"${L.lead}:$PATH"`;
  const at = changed.indexOf(literalOld);
  ok(fixed.startsWith(changed.slice(0, at)) && fixed.endsWith(changed.slice(at + literalOld.length)) && fixed.slice(at).startsWith(`"${L.lead}:${L.goBin}:`), 'only the PATH literal changed: every other byte of the file is the same');
  ok(read(`${L.file}.bak`) === changed && mode(L.file) === 0o600 && mode(`${L.file}.bak`) === 0o600, 'the old file is the .bak and both keep mode 0600');
  JSON.parse(fixed);
  await wait(async () => (await page.locator('#settings .cli-env-file').count()) === 0 || !(await group.innerText()).includes('PATH、TMPDIR'), 'the PATH finding is gone from the page');
  const after = (await call(local, 'GET', '/api/doctor')).checks.find((c) => c.id === 'cli-env');
  ok(after.status === 'warn' && after.detail.includes('TMPDIR') && !after.detail.includes('PATH、') && !after.detail.includes('找不到'), 'doctor keeps reporting TMPDIR (named, never auto-fixed) and no PATH loss: ' + after.detail);
  await page.screenshot({ path: `${out}/after-fix.png` });
  await page.evaluate(() => import('/js/settings.js').then((m) => m.closeSettings({ focus: false })));

  // ---- 3. an Agent asks for the fix: write-global waits for the user ----
  fs.writeFileSync(L.file, L.text, { mode: 0o600 });
  fs.rmSync(`${L.file}.bak`);
  const ws = await call(local, 'GET', '/api/workspaces').then((l) => l.find((w) => w.name === 'cli-env' || w.projectName === 'cli-env') || l[0]);
  await call(local, 'POST', '/api/agents', { ws: ws.id, cwd: `${local.work}/repo`, profile: 'Settings Fixer', context: `root:${local.work}/repo`, cols: 100, rows: 30 });
  await wait(() => fs.existsSync(done), 'the Agent finished its calls', 60000);
  const p1 = JSON.parse(read(`${agentOut}-pending1.json`));
  const p2 = JSON.parse(read(`${agentOut}-pending2.json`));
  ok(p1.pending === true && p2.pending === true && p1.id && p2.id && p1.id !== p2.id, 'the Agent got two pending approvals, not a write');
  ok(read(L.file) === L.text, 'nothing was written before the user decided');
  const card1 = page.locator(`.agent-approval[data-approval="${p1.id}"]`);
  const card2 = page.locator(`.agent-approval[data-approval="${p2.id}"]`);
  await card1.waitFor();
  await card2.waitFor();
  const cardText = await card1.innerText();
  ok(cardText.includes('env.PATH') && cardText.includes(L.file) && cardText.includes('settings.json.bak'), 'the card says which file and key: ' + cardText.replace(/\n/g, ' ').slice(0, 160));
  await page.screenshot({ path: `${out}/approval-cards.png` });
  await card1.getByRole('button', { name: '拒绝', exact: true }).click();
  await card1.waitFor({ state: 'detached' });
  ok(read(L.file) === L.text, 'a rejection writes nothing');
  await card2.getByRole('button', { name: '确认执行', exact: true }).click();
  await wait(() => read(L.file) !== L.text, 'the confirmed approval was executed');
  const audit = await wait(async () => { const a = await call(local, 'GET', `/api/agent-approvals/${p2.id}`); return a.status === 'executed' && a.httpStatus === 200 ? a : false; }, 'approval audit');
  ok(audit.capability === 'write-global' && read(`${L.file}.bak`) === L.text, 'the approved fix is audited as write-global and left the .bak');
  ok(read(L.file).includes(`"${L.lead}:${L.goBin}:`) && !read(L.file).includes('$PATH'), 'and rewrote PATH');
  const stale = await call(local, 'GET', `/api/agent-approvals/${p1.id}`);
  ok(stale.status !== 'executed', 'the rejected one never ran');

  // ---- 4. focused on the remote host: its own file, the local one untouched ----
  const localAfterAgent = read(L.file);
  requests.length = 0;
  const remoteBefore = read(R.file);
  ok(await page.evaluate((id) => __loom.focusHost(id), REMOTE_ID) === true, 'the page focuses the remote host');
  await openAgentSettings();
  const rgroup = page.locator('#settings .cli-env:not([hidden])');
  await rgroup.waitFor();
  await wait(async () => (await rgroup.innerText()).includes(R.file), 'the group shows the remote\'s file');
  text = await rgroup.innerText();
  ok(text.includes(R.file) && text.includes('CACHE_DIR、PATH') && !text.includes(L.file) && !text.includes(SECRET.remote), 'the remote host\'s group names the remote\'s file and keys only');
  ok(requests.length > 0 && requests.every((r) => r.includes(`/api/hosts/${REMOTE_ID}/doctor/cli-env`)), 'every request of the group carries the remote prefix: ' + [...new Set(requests)].join(', '));
  await rgroup.getByRole('button', { name: '修复预览' }).click();
  await dialog.waitFor();
  const radd = await dialog.locator('.cli-env-line.add').allInnerTexts();
  ok(radd.length === 1 && radd[0].includes(`/usr/local/remote-bin:${R.goBin}:`), 'the remote preview uses the remote\'s login shell PATH: ' + radd[0].slice(0, 120));
  await page.screenshot({ path: `${out}/remote-preview.png` });
  await dialog.getByRole('button', { name: '确认修改' }).click();
  await dialog.waitFor({ state: 'detached' });
  await wait(() => read(R.file) !== remoteBefore, 'the remote file was fixed');
  ok(read(`${R.file}.bak`) === remoteBefore && read(R.file).includes(`${R.goBin}:`) && !read(R.file).includes('"/usr/local/remote-bin:$PATH"'), 'the remote\'s file was fixed and backed up');
  ok(read(L.file) === localAfterAgent, 'the local file was not touched by the remote\'s fix');
  ok(['GET', 'POST'].every((m) => requests.some((r) => r.startsWith(m))) && requests.some((r) => r.endsWith('/doctor/cli-env/fix')) && requests.every((r) => r.includes(`/api/hosts/${REMOTE_ID}/doctor/cli-env`)),
    'the scan, the preview and the fix all went through the remote prefix: ' + [...new Set(requests)].join(', '));
  // ---- 5. Codex: config.toml's shell_environment_policy.set.PATH, same preview / confirm / .bak ----
  ok(await page.evaluate(() => __loom.focusHost('self')) === true, 'the page is back on the local host');
  const CX = `${L.home}/.codex/config.toml`;
  fs.mkdirSync(`${L.home}/.codex`, { recursive: true });
  const cxText = `model = "gpt-5"\nexperimental_bearer_token = "${SECRET.codex}"\n\n# keep this comment\n[shell_environment_policy]\ninherit = "all"\nset = { PATH = "${L.lead}:$PATH", PLAIN = "kept" }\n\n[projects."/work"]\ntrust_level = "trusted"\n`;
  fs.writeFileSync(CX, cxText, { mode: 0o600 });
  const cxScan = (await call(local, 'GET', '/api/doctor/cli-env')).files.find((f) => f.path === CX);
  ok(cxScan?.tool === 'codex' && cxScan.scope === 'user' && cxScan.fixable === true && cxScan.keys.join() === 'PATH' && cxScan.pathLoss.tools.includes('go'), 'the scan reads the Codex config: ' + JSON.stringify(cxScan));
  const cxDoc = JSON.parse(doctor(local.env, ['doctor', '--json']).out).checks.find((c) => c.id === 'cli-env');
  ok(cxDoc.detail.includes('Codex 不展开 shell_environment_policy.set') && cxDoc.detail.includes('.codex/config.toml') && cxDoc.detail.includes('在 Codex 的命令里找不到'), 'argo doctor names the Codex file, the table and what Codex loses: ' + cxDoc.detail);
  ok(!JSON.stringify(cxDoc).includes(SECRET.codex), 'the doctor row holds no Codex token');
  await openAgentSettings();
  await group.waitFor();
  await wait(async () => (await group.innerText()).includes(CX), 'the group shows the Codex file');
  text = await group.innerText();
  ok(text.includes('Codex 不会展开') && text.includes('在 Codex 的命令里找不到') && !text.includes(SECRET.codex), 'the group says what Codex does, with no value');
  await page.screenshot({ path: `${out}/codex-settings-group.png` });
  await group.getByRole('button', { name: '修复预览' }).click();
  await dialog.waitFor();
  const cdel = await dialog.locator('.cli-env-line.del').allInnerTexts();
  const cadd = await dialog.locator('.cli-env-line.add').allInnerTexts();
  ok(cdel.length === 1 && cdel[0].includes('PATH =') && cdel[0].includes('$PATH') && cadd.length === 1 && cadd[0].includes(`${L.lead}:${L.goBin}:`) && !cadd[0].includes('$PATH'), `the Codex preview is one PATH line: - ${cdel[0]} / + ${cadd[0].slice(0, 120)}…`);
  const cdialog = await dialog.innerText();
  ok(!cdialog.includes(SECRET.codex) && !cdialog.includes('PLAIN') && !cdialog.includes('gpt-5'), 'the Codex diff shows nothing but PATH');
  ok(cdialog.includes('shell_environment_policy.set.PATH') && cdialog.includes('config.toml.bak'), 'and says which key and which backup');
  ok(read(CX) === cxText, 'the Codex preview wrote nothing');
  await page.screenshot({ path: `${out}/codex-preview-dialog.png` });
  await dialog.getByRole('button', { name: '确认修改' }).click();
  await dialog.waitFor({ state: 'detached' });
  await wait(() => read(CX) !== cxText, 'the Codex fix is written');
  const cxFixed = read(CX);
  const cxOld = `"${L.lead}:$PATH"`;
  const cxAt = cxText.indexOf(cxOld);
  ok(cxFixed.startsWith(cxText.slice(0, cxAt)) && cxFixed.endsWith(cxText.slice(cxAt + cxOld.length)) && cxFixed.slice(cxAt).startsWith(`"${L.lead}:${L.goBin}:`), 'only the Codex PATH literal changed: the comment, the other keys and the token line are byte for byte the same');
  ok(read(`${CX}.bak`) === cxText && mode(CX) === 0o600 && mode(`${CX}.bak`) === 0o600, 'the old config.toml is the .bak and both keep mode 0600');
  fs.copyFileSync(CX, `${out}/codex-config-after.toml`);
  fs.copyFileSync(`${CX}.bak`, `${out}/codex-config-before.toml`);
  await wait(async () => !(await group.innerText().catch(() => '')).includes(CX), 'the Codex finding is gone from the page');
  const cxAfter = (await call(local, 'GET', '/api/doctor')).checks.find((c) => c.id === 'cli-env');
  ok(!cxAfter.detail.includes('config.toml'), 'doctor no longer lists config.toml: ' + cxAfter.detail);
  await page.screenshot({ path: `${out}/codex-after-fix.png` });
  await page.evaluate(() => import('/js/settings.js').then((m) => m.closeSettings({ focus: false })));
  ok(pageErrors.length === 0, 'no page errors: ' + pageErrors.join('; '));
  console.log(`\n${fx.checks.length} checks passed`);
} catch (e) {
  console.error('FAIL:', e?.stack || e);
  process.exitCode = 1;
} finally {
  await browser?.close().catch(() => {});
  await cleanup();
}
