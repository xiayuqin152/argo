#!/usr/bin/env node
// Native file changes against a real worktree, without an IDE connection.
import fs from 'node:fs';
import path from 'node:path';
import { execFileSync } from 'node:child_process';
import { createFixture } from './multihost-fixture.mjs';
import { loomdBinary, shotsDir } from './e2e-args.mjs';

const argv = process.argv.slice(2);
const out = shotsDir(argv, '/tmp/argo-file-changes');
fs.mkdirSync(out, { recursive: true });
const fixture = createFixture({ binary: loomdBinary(argv), out, prefix: 'argo-file-changes-' });
const { ok, wait, envFor, startHost, project, launchBrowser, openPage, cleanup, token } = fixture;
const host = envFor('local');
const cwd = path.join(host.work, 'sample');
const git = (...args) => execFileSync('git', args, { cwd, env: host.env, stdio: 'pipe' });
const put = (file, text) => fs.writeFileSync(path.join(cwd, file), text);
let page;
const ev = source => page.evaluate(source);
const until = (source, label) => wait(() => ev(source), label);
async function shot(name) {
  const { data } = await page.send('Page.captureScreenshot', { format:'png' });
  fs.writeFileSync(path.join(out, name + '.png'), Buffer.from(data, 'base64'));
}
try {
  fs.mkdirSync(cwd, { recursive: true });
  git('init', '-q');
  put('source.go', 'package sample\n\nconst answer = 40\n');
  put('before.txt', 'identical\n');
  git('add', '.');
  git('-c', 'user.name=Fixture', '-c', 'user.email=test@example.org', 'commit', '-qm', 'Initial');
  git('mv', 'before.txt', 'after.txt');
  put('source.go', 'package sample\n\nconst answer = 42\n');
  put('中文 + 空格.txt', 'new\nsecond\n');
  put('binary.dat', Buffer.from([0, 1, 2]));
  put('long.txt', 'row\n'.repeat(698)); // file mode, hunk coordinates, then rows in two batches
  for (let i = 0; i < 5; i++) put('another-' + i + '.txt', 'entry\n');

  host.token = token('a');
  await startHost(host, { local: true });
  const { workspace, terminal } = await project(host, 'Test', cwd, { terminal: true });
  const index = fs.readFileSync(path.join(cwd, '.git/index'));
  const seen = [], errors = [];
  page = await openPage(await launchBrowser());
  page.on('Runtime.exceptionThrown', ({ exceptionDetails: d }) => errors.push(d.exception?.description || d.text));
  page.on('Network.requestWillBeSent', ({ request }) => {
    const u = new URL(request.url);
    if (u.pathname.includes('/api/review/') || u.pathname.includes('/api/vscode/')) seen.push(u);
  });
  for (const group of ['Runtime', 'Network', 'Page']) await page.send(group + '.enable');
  const size = (width, height) => page.send('Emulation.setDeviceMetricsOverride', { width, height, deviceScaleFactor: 1, mobile: false });
  await size(1270, 820);
  await page.send('Page.navigate', { url: host.base + '/?t=' + host.token });
  await until(`document.documentElement.dataset.ready === '1'`, 'page ready');
  await ev(`__loom.switchWorkspace(${JSON.stringify(workspace.id)})`);
  const term = JSON.stringify(terminal.id);
  await until(`__loom.term.paneOf(${term})?.term?.textarea && __loom.app.ws?.roots?.some(r => r.git)`, 'repository and terminal');
  await ev(`__loom.term.focusTerminal(${term})`);
  await until(`document.activeElement === __loom.term.paneOf(${term}).term.textarea`, 'shell focused');
  for (const type of ['keyDown','keyUp']) {
    await page.send('Input.dispatchKeyEvent', { type, key:'R', code:'KeyR', modifiers:10, windowsVirtualKeyCode:82 });
  }
  const row = '.change-file';
  await until(`document.querySelectorAll('.change-file').length === 10 && !document.querySelector('.change-detail').innerText.includes('正在读取')`, 'read Git files');
  ok(await ev(`!document.querySelector('.change-modes button') && document.querySelector('.change-summary').textContent.includes('10 个文件')`),
    'A plain shell opens worktree changes without an agent picker');
  const files = seen.find(u => u.pathname.endsWith('/review/files'));
  ok(files?.searchParams.get('kind') === 'worktree' && files.searchParams.get('repo') === cwd && !files.searchParams.has('run'),
    'Shortcut compares the focused shell’s repository');
  await until(`document.querySelector('.change-file[title="after.txt"]')?.dataset.status==='R'`, 'tracked rename');
  const choose = (name) => ev(`document.querySelector(${JSON.stringify(row + '[title="' + name + '"]')}).click()`);
  await choose('after.txt');
  await until(`document.querySelector('.change-path').innerText.includes('before.txt → after.txt')`, 'rename detail');
  await choose('中文 + 空格.txt');
  await until(`document.querySelector('.change-code')?.innerText.includes('second')`, 'untracked UTF-8 file');
  await choose('binary.dat');
  ok(await ev(`document.querySelector('.change-detail').innerText.includes('二进制')`), 'binary change with no text request');
  await choose('long.txt');
  await until(`document.querySelectorAll('.change-line').length === 350 && !document.querySelector('.change-more').hidden`, 'bounded initial rendering');
  await ev(`document.querySelector('.change-more').click()`);
  ok(await ev(`document.querySelectorAll('.change-line').length === 700 && document.querySelector('.change-more').hidden`),
    'exact final batch has no empty load-more action');
  await choose('source.go');
  await until(`document.querySelector('.change-annotate[data-annotate="3"][data-side="new"]')`, 'commentable line');
  await until(`document.querySelector('.change-viewed')?.disabled === false`, 'viewed state loaded');
  const click = selector => ev(`document.querySelector(${JSON.stringify(selector)}).click()`);
  const viewed = `document.querySelector('.change-viewed')?.getAttribute('aria-pressed')`;
  await click('.change-viewed');
  await until(`${viewed} === 'true' && document.querySelector('.change-file[title="source.go"]').classList.contains('viewed')`, 'mark source as viewed');
  const write = async text => {
    await until(`!!document.querySelector('.change-write textarea')`, 'batch dialog');
    await ev(`(() => {
      const field = document.querySelector('.change-write textarea');
      field.value = ${JSON.stringify(text)};
      field.closest('.dialog').querySelector('footer .primary').click();
    })()`);
    await until(`!document.querySelector('.change-write') && document.querySelector('.change-threads').innerText.includes(${JSON.stringify(text)})`, 'save ' + text);
  };
  const action = label => ev(`[...document.querySelectorAll('.change-note-actions button')].find(b => b.textContent === ${JSON.stringify(label)}).click()`);
  await click('.change-annotate[data-annotate="3"][data-side="new"]');
  put('source.go', 'package sample\n// inserted\n\nconst answer = 42\n');
  await ev(`(() => {
    const field = document.querySelector('.change-write textarea');
    field.value = '为什么是 42？';
    field.closest('.dialog').querySelector('footer .primary').click();
  })()`);
  await until(`document.querySelector('.change-write .change-feedback')?.innerText.includes('选中的代码已变化')`, 'file changed while the note was being written');
  ok(await ev(`document.querySelector('.change-write textarea').value === '为什么是 42？' && !document.querySelector('.change-thread')`),
    'a stale patch never posts a note on the wrong line and preserves the draft');
  put('source.go', 'package sample\n\nconst answer = 42\n');
  await write('为什么是 42？');
  ok(await ev(`document.querySelector('.change-thread pre').innerText.includes('answer = 42')`), 'new-line note stores the exact source text');
  await action('回复');
  await write('与上游约定一致。');
  await shot('03-notes');
  await action('解决');
  await until(`!!document.querySelector('.change-thread[data-resolved="true"]')`, 'resolve a thread');
  await action('重新打开');
  await until(`!!document.querySelector('.change-thread[data-resolved="false"]')`, 'reopen a thread');
  await click('.change-annotate[data-annotate="3"][data-side="old"]');
  await write('旧版本是 40');
  ok(await ev(`[...document.querySelectorAll('.change-thread pre')].some(el => el.textContent.includes('answer = 40'))`), 'removed line binds to the base commit');
  await choose('binary.dat');
  await choose('source.go');
  await until(`document.querySelectorAll('.change-thread').length === 2`, 'reload existing threads');
  ok(await ev(`document.querySelector('.change-threads').hidden && ${viewed} === 'true'`), 'notes remain collapsed and viewed state is retained when navigating');
  await click('.change-viewed');
  await until(`${viewed} === 'false'`, 'mark unread');
  await size(415, 735);
  await ev(`(() => {
    const input = document.querySelector('.change-search');
    input.value = 'go'; input.dispatchEvent(new Event('input', {bubbles:true}));
  })()`);
  await until(`document.querySelector('.change-code')?.innerText.includes('answer = 42')`, 'filtered file patch');
  ok(await ev(`document.querySelectorAll('.change-file:not([hidden])').length===1
    && !document.querySelector('.change-code').innerText.includes('diff --git')
    && document.querySelector('.change-dialog').getBoundingClientRect().right <= innerWidth + 1
    && Math.abs(document.querySelector('.change-repo').getBoundingClientRect().y - document.querySelector('.change-refresh').getBoundingClientRect().y) < 6
    && document.querySelector('.change-code button[data-line="3"]').getBoundingClientRect().width > 0`), 'narrow comparison keeps the filter and source navigation');
  await shot('narrow');
  await size(1270, 820);
  await shot('worktree');
  await ev(`document.querySelector('.change-code button[data-line="3"]').click()`);
  await until(`!document.querySelector('.change-dialog') && __loom.term.focusedPane()?.activeDocument?.code?.location().line === 3
    && document.querySelector('.cm-activeLine')?.textContent.includes('42')`,
    'selected source line opens in the file pane');
  const patchCount = seen.filter(u => u.pathname.endsWith('/patch')).length;
  await ev(`__loom.bus.emit('agent-review', {repo: ${JSON.stringify(cwd)}, path: ${JSON.stringify(path.join(cwd, 'unchanged.go'))}})`);
  await until(`document.querySelector('.change-detail')?.textContent.includes('unchanged.go 在当前比较中没有改动')`, 'requested file is unchanged');
  ok(await ev(`!document.querySelector('.change-file[aria-current]') && !!document.querySelector('.change-file')`)
     && seen.filter(u => u.pathname.endsWith('/patch')).length === patchCount, 'an unrelated file never opens or fetches on a missing path');
  await choose('source.go');
  await until(`document.querySelector('.change-code')?.innerText.includes('answer = 42')`, 'choosing a real change remains possible');
  await click('.change-notes-toggle');
  await until(`document.querySelectorAll('.change-thread').length === 2`, 'both notes survive reopening');
  await action('删除');
  await until(`!![...document.querySelectorAll('.dialog footer button')].find(b => b.textContent === '删除')`, 'delete confirmation');
  await ev(`[...document.querySelectorAll('.dialog footer button')].find(b => b.textContent === '删除').click()`);
  await until(`document.querySelectorAll('.change-thread').length === 1`, 'delete just one note');
  const note = await ev(`document.querySelector('.change-thread').dataset.note`);
  await click('.change-dialog .dlg-close');
  await until(`!document.querySelector('.change-dialog')`, 'close native comparison before invoking the CLI');
  const before = seen.filter(u => u.pathname.endsWith('/review/files')).length;
  const reply = execFileSync(loomdBinary(argv), ['review', 'open', '--repo', '.', '--base', 'HEAD', '--mode', 'direct', '--title', '核对工作区'],
    { env: host.env, cwd, encoding: 'utf8', timeout: 16000 });
  await until(`document.querySelector('.change-dialog header')?.innerText.includes('核对工作区') &&
    document.querySelectorAll('.change-file').length > 0`, 'direct CLI review rendered');
  const opened = seen.filter(u => u.pathname.endsWith('/review/files')).slice(before);
  ok(reply.includes(cwd) && opened.length === 1 && opened[0].searchParams.get('kind') === 'branch' &&
    opened[0].searchParams.get('mode') === 'direct' && opened[0].searchParams.get('base') === 'HEAD',
    'relative CLI review reaches the workspace once and preserves its comparison mode');
  await click('.change-dialog .dlg-close');
  await until(`!document.querySelector('.change-dialog')`, 'close the CLI comparison');
  const nested = path.join(cwd, 'nested');
  git('init', '-q', nested);
  git('-C', nested, '-c', 'user.name=Fixture', '-c', 'user.email=test@example.org', 'commit', '--allow-empty', '-qm', 'Initial');
  put('nested/first.txt', 'new\n');
  put('nested/source.go', 'package nested\n');
  await ev(`__loom.bus.emit('agent-review', ${JSON.stringify({repo: nested, review: {note}})})`);
  await until(`document.querySelector('.change-file[aria-current]')`, 'review a nested repository');
  ok(await ev(`document.querySelector('.change-file[aria-current]').title === 'first.txt'`),
    'a note from another repository cannot select a namesake in the current comparison');
  ok(!seen.some(u => u.pathname.includes('/api/vscode/')), 'no requests to a full IDE');
  ok(index.equals(fs.readFileSync(path.join(cwd,'.git/index'))), 'original index is byte-identical');
  ok(!errors.length, errors.join('\n') || 'no page errors');
} catch (error) {
  if (page) {
    await shot('failure').catch(() => {});
    console.error(await ev(`JSON.stringify([document.querySelector('.change-detail')?.innerText.slice(0,375),document.querySelector('.change-write')?.innerText,document.querySelector('.toasts')?.innerText])`).catch(() => 'no page'));
  }
  throw error;
} finally {
  await cleanup();
}
