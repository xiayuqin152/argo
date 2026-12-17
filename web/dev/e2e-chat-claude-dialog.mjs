#!/usr/bin/env node
// Real loomd/ptyd + browser E2E for Claude's terminal Yes/No menu in ChatUI.
import fs from 'node:fs';
import path from 'node:path';
import { execFileSync } from 'node:child_process';
import { createFixture } from './multihost-fixture.mjs';
import { loomdBinary, shotsDir } from './e2e-args.mjs';

const argv = process.argv.slice(2);
const out = shotsDir(argv, '/tmp/argo-claude-dialog');
fs.mkdirSync(out, { recursive: true });
const fixture = createFixture({ binary: loomdBinary(argv), out, prefix: 'argo-claude-dialog-' });
const { ok, wait, envFor, startHost, project, launchBrowser, openPage, cleanup, token } = fixture;
const host = envFor('local');
const cwd = path.join(host.work, 'sample');
let page;
const errors = [];

try {
  fs.mkdirSync(cwd, { recursive: true });
  execFileSync('git', ['init', '-q'], { cwd, env: host.env, stdio: 'pipe' });
  fs.writeFileSync(path.join(cwd, 'README.md'), '# Sample\n');
  execFileSync('git', ['add', '.'], { cwd, env: host.env, stdio: 'pipe' });
  execFileSync('git', ['-c', 'user.name=Fixture', '-c', 'user.email=test@example.org', 'commit', '-qm', 'init'], { cwd, env: host.env, stdio: 'pipe' });

  const sid = '82111111-2222-4333-8444-777777777777';
  const encodedCwd = cwd.replace(/[^\p{L}\p{N}]/gu, '-');
  const projDir = path.join(host.env.HOME, '.claude', 'projects', encodedCwd);
  fs.mkdirSync(projDir, { recursive: true });
  const now = new Date().toISOString();
  fs.writeFileSync(path.join(projDir, `${sid}.jsonl`), [
    JSON.stringify({ type: 'user', uuid: 'u1', sessionId: sid, cwd, timestamp: now, message: { role: 'user', content: '验证通过后帮我把当前分支推上去。' } }),
    JSON.stringify({ type: 'assistant', uuid: 'a1', parentUuid: 'u1', sessionId: sid, cwd, timestamp: now, message: { role: 'assistant', content: [{ type: 'text', text: '本地单测与隐私检查均已通过，准备推送当前分支 `feat/ui-polish` 到远端仓库。' }] } }),
  ].join('\n') + '\n');

  const binDir = path.join(host.env.HOME, '.local', 'bin');
  fs.mkdirSync(binDir, { recursive: true });
  host.env.PATH = `${binDir}:${host.env.PATH}`;
  const cliPath = path.join(binDir, 'claude');
  fs.writeFileSync(cliPath, String.raw`#!/usr/bin/env python3
import os, sys, tty, time, pathlib
if '--version' in sys.argv or '--help' in sys.argv:
    print('2.1.289 (Claude Code)')
    sys.exit(0)
home = pathlib.Path(os.environ['HOME'])
tty.setraw(0)
dialog = (
    '\x1b[2J\x1b[H'
    ' Bash(git push -u origin feat/ui-polish)\r\n'
    '╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌╌\r\n'
    ' Do you want to proceed?\r\n'
    ' ❯ 1. Yes\r\n'
    '   2. Yes, and don\'t ask again for git push commands in this repo\r\n'
    '   3. No\r\n'
    '\r\n'
    ' Esc to cancel · Tab to amend'
)
sys.stdout.write(dialog)
sys.stdout.flush()
(home / 'claude-ready').write_text('1')
ch = os.read(0, 16)
(home / 'claude-choice').write_bytes(ch)
idle = (
    '\x1b[2J\x1b[H'
    '● 已完成分支推送。\r\n'
    '────────────────────────────────────────────────────────\r\n'
    '❯ \r\n'
    '────────────────────────────────────────────────────────\x1b[1A\x1b[3G'
)
sys.stdout.write(idle)
sys.stdout.flush()
time.sleep(30)
`, { mode: 0o755 });

  host.token = token('d');
  await startHost(host, { local: true });
  const { workspace, terminal } = await project(host, 'Atlas', cwd, { terminal: true });

  await fetch(`${host.base}/api/terminals/${terminal.id}/input`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${host.token}`, 'Content-Type': 'application/json' },
    body: JSON.stringify({ data: `${cliPath} --session-id ${sid}\n` }),
  });
  await wait(() => fs.existsSync(path.join(host.env.HOME, 'claude-ready')), 'claude dialog rendered on PTY');

  page = await openPage(await launchBrowser());
  page.on('Runtime.exceptionThrown', ({ exceptionDetails: d }) => errors.push(d.exception?.description || d.text));
  for (const domain of ['Runtime', 'Page']) await page.send(`${domain}.enable`);
  await page.send('Emulation.setDeviceMetricsOverride', { width: 1360, height: 860, deviceScaleFactor: 2, mobile: false });
  await page.send('Page.navigate', { url: `${host.base}/?t=${host.token}` });
  const ev = (s) => page.evaluate(s);
  const until = (s, label) => wait(() => ev(s), label);

  await until(`document.documentElement?.dataset?.ready === '1'`, 'page ready');
  await ev(`__loom.switchWorkspace(${JSON.stringify(workspace.id)})`);
  await ev(`(() => { if (__loom.app.settings.workspaceMode !== 'session') __loom.bus.emit('run', 'toggleWorkspaceMode'); })()`);
  await until(`!!document.querySelector('.chat-question[data-kind="screen-dialog"]')`, 'ChatUI shows Claude Yes/No screen dialog card');

  const cardState = await ev(`(() => {
    const card = document.querySelector('.chat-question[data-kind="screen-dialog"]');
    const opts = [...card.querySelectorAll('[data-ask-role="opt"]')].map(b => b.textContent.trim());
    return {
      prompt: card.querySelector('[data-ask-role="prompt"]')?.textContent?.trim(),
      detail: card.querySelector('.chat-ask-detail')?.textContent?.trim(),
      opts,
      hasEsc: !!card.querySelector('[data-ask-role="esc"]'),
    };
  })()`);
  ok(cardState.prompt === 'Do you want to proceed?', `prompt rendered: ${cardState.prompt}`);
  ok(cardState.detail?.includes('git push -u origin feat/ui-polish'), `command detail rendered: ${cardState.detail}`);
  ok(cardState.opts.length === 3 && cardState.opts[0] === 'Yes' && cardState.opts[2] === 'No' && cardState.hasEsc, `options rendered: ${JSON.stringify(cardState.opts)}`);

  const shot = await page.send('Page.captureScreenshot', { format: 'png' });
  fs.writeFileSync(path.join(out, '01-claude-yes-no-chatui.png'), Buffer.from(shot.data, 'base64'));

  await ev(`document.querySelector('.chat-question [data-ask-role="opt"]').click()`);
  await wait(() => fs.existsSync(path.join(host.env.HOME, 'claude-choice')), 'PTY received choice');
  const received = fs.readFileSync(path.join(host.env.HOME, 'claude-choice'), 'utf8');
  ok(received === '1', `clicking Yes sent exact digit '1', got ${JSON.stringify(received)}`);

  await until(`!document.querySelector('.chat-question')`, 'dialog card dismissed after terminal returned to idle prompt');
  ok(errors.length === 0, `zero runtime exceptions (${errors.join('; ')})`);
  console.log('PASS e2e-chat-claude-dialog');
} finally {
  await cleanup();
}
