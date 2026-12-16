#!/usr/bin/env node
// Exercise the real file, search and navigation service with a native file tab.
import fs from 'node:fs';
import path from 'node:path';
import { execFileSync } from 'node:child_process';
import { createFixture } from './multihost-fixture.mjs';
import { loomdBinary, shotsDir } from './e2e-args.mjs';

const argv = process.argv.slice(2);
const out = shotsDir(argv, '/tmp/argo-reader');
fs.mkdirSync(out, { recursive: true });
const fixture = createFixture({ binary: loomdBinary(argv), out, prefix: 'argo-reader-' });
const { ok, wait, envFor, startHost, project, launchBrowser, openPage, cleanup, token } = fixture;
const host = envFor('local');
const cwd = path.join(host.work, 'sample');
const git = (...args) => execFileSync('git', args, { cwd, env: host.env, stdio: 'pipe' });
const put = (file, text) => fs.writeFileSync(path.join(cwd, file), text);
let page;
const errors = [], seen = [];
const ev = source => page.evaluate(source);
const until = (source, label) => wait(() => ev(source), label);
const pane = '__loom.term.focusedPane()';
const code = pane + '?.code';
const file = (name, line) => `${code}?.pane.file.path.endsWith(${JSON.stringify('/'+name)}) && ${code}.location().line === ${line}`;
async function shot(name) {
  const { data } = await page.send('Page.captureScreenshot', { format:'png' });
  fs.writeFileSync(path.join(out, name + '.png'), Buffer.from(data, 'base64'));
}
async function key(name, code, vk, modifiers = 0) {
  for (const type of ['rawKeyDown', 'keyUp']) await page.send('Input.dispatchKeyEvent',
    { type, key: name, code, windowsVirtualKeyCode: vk, nativeVirtualKeyCode: vk, modifiers });
}
const letter = (name, modifiers = 2) => key(name, 'Key' + name.toUpperCase(), name.toUpperCase().charCodeAt(0), modifiers);
const esc = () => key('Escape','Escape',27);
const enter = () => key('Enter','Enter',13);
const query = text => ev(`(() => {
  const input = document.querySelector('.qo-search input'); input.value = ${JSON.stringify(text)};
  input.dispatchEvent(new Event('input',{bubbles:true}));
})()`);
async function choose(name) {
  await until(`document.querySelector('.qo-row[aria-selected=true] .qo-name')?.textContent.includes(${JSON.stringify(name)})`, 'first hit ' + name);
  await enter();
}
async function open(name, line = 1) {
  await letter('p');
  await until(`document.querySelector('.qo-search input') === document.activeElement`, 'quick open');
  await query(name + ':' + line);
  await choose(name);
  await until(file(name, line), 'open ' + name + ':' + line);
}
try {
  fs.mkdirSync(cwd, { recursive: true });
  git('init', '-q');
  const caller = 'package sample\n\nfunc Serve() string {\n\treturn ReadLabel("界")\n}\n';
  const definition = 'package sample\n\n// ReadLabel returns a short label.\nfunc ReadLabel(key string) string {\n\treturn "标签 · " + key\n}\n';
  put('main.go', caller);
  put('label.go', definition);
  put('中文 + 空格.ts', '\ufeffexport const name = "项目";\r\nconst icon = "✨";\r\n');
  put('large.go', 'package sample\n' + '// comment '.repeat(100) + '\n' + '// 字符串\n'.repeat(89000));
  put('page.html', '<!doctype html><h1>Argo</h1>');
  git('add', '.');
  git('-c', 'user.name=Fixture', '-c', 'user.email=test@example.org', 'commit', '-qm', 'Initial');
  host.token = token('a');
  await startHost(host, { local: true });
  const { workspace, terminal } = await project(host, 'Sample', cwd, { terminal: true });
  page = await openPage(await launchBrowser());
  page.on('Runtime.exceptionThrown', ({ exceptionDetails: d }) => errors.push(d.exception?.description || d.text));
  page.on('Network.requestWillBeSent', ({ request }) => seen.push(new URL(request.url).pathname));
  for (const group of ['Runtime', 'Network', 'Page']) await page.send(group + '.enable');
  const size = (width, height) => page.send('Emulation.setDeviceMetricsOverride', { width, height, deviceScaleFactor: 1, mobile: false });
  await size(1390, 864);
  await page.send('Page.navigate', { url: host.base + '/?t=' + host.token });
  await until(`document.documentElement.dataset.ready === '1'`, 'page ready');
  await ev(`__loom.switchWorkspace(${JSON.stringify(workspace.id)})`);
  const term = JSON.stringify(terminal.id);
  await until(`__loom.term.paneOf(${term})?.term?.textarea && __loom.app.ws?.roots?.some(r => r.git)`, 'checkout ready');
  ok(!seen.some(path => path.includes('/code-editor/')), 'no code bundle while working in the terminal');
  ok(await ev(`!document.querySelector('#code, .editor-toggle, .code-frame')`), 'no IDE column or empty toggle');
  await ev(`__loom.term.focusTerminal(${term})`);
  // Plain Ctrl+P belongs to shell history on Linux. Open the picker with the app command there.
  await ev(`window.loom.command('quickOpen')`);
  await until(`document.querySelector('.qo-search input') === document.activeElement`, 'quick open in shell');
  await query('main.go:4:10');
  await choose('main.go');
  await until(file('main.go', 4), 'Go source opened at line 4');
  await until(`${code}.view.hasFocus && !!document.querySelector('.cm-content .tok-keyword')`,'source focused and highlighted');
  ok(await ev(`${code}.location().column === 10`), 'quick open honors a UTF-16 column');
  ok(await ev(`${code}.path.textContent === 'sample/main.go' && ${code}.path.title.endsWith('/sample/main.go')`), 'breadcrumb hides machine-specific parents');
  await ev(`${code}.path.querySelector('.code-current').click()`);
  await until(`document.querySelector('.files-row[aria-selected=true]')?.dataset.path.endsWith('/main.go')`, 'breadcrumb reveals its file in the tree');
  await ev(`${code}.focus()`);
  await shot('01-code');
  await letter('O', 10);
  await until(`document.querySelector('.source-picker')?.textContent.includes('Serve')`, 'file outline, not overview');
  await shot('02-outline');
  await esc();
  await until(`${code}.view.hasFocus`, 'focus restored after outline');
  await letter('t');
  await until(`!!document.querySelector('.source-picker input')`, 'workspace symbols, not new terminal');
  await query('ReadLabel');
  await until(`document.querySelector('.source-picker')?.textContent.includes('ReadLabel')`, 'indexed workspace symbol');
  await shot('03-symbols');
  await esc();
  await key('F12', 'F12', 123);
  await until(file('label.go', 4), 'definition in second file');
  ok(await ev(`${code}.location().column === 6`), 'definition lands on its identifier');
  await key('ArrowLeft', 'ArrowLeft', 37, 1);
  await until(file('main.go', 4), 'back');
  await key('ArrowRight', 'ArrowRight', 39, 1);
  await until(file('label.go', 4), 'forward');
  await until(`${code}.view.hasFocus && ${pane}.el.checkVisibility()`, 'forward restores focus');
  await key('F12', 'F12', 123, 8);
  await until(`document.querySelectorAll('.source-picker li').length === 3`, 'references include declaration, comment and call site');
  ok(await ev(`[...document.querySelectorAll('.source-picker li')].every(row => row.querySelector('mark')?.textContent === 'ReadLabel' && /[0-9]+:[0-9]+/.test(row.querySelector('.source-line').textContent))`), 'reference results show each token and its line and column');
  await shot('04-references');
  await esc();
  await letter('F', 10);
  await until(`document.activeElement.matches('.files-search') && document.querySelectorAll('.files-mode button')[1].getAttribute('aria-pressed') === 'true'`, 'workspace content search');
  await ev(`${code}.focus()`);
  await letter('f');
  await until(`document.activeElement.matches('.cm-search input')`, 'in-file find');
  await esc();
  await open('中文 + 空格.ts', 2);
  await ev(`${code}.view.dispatch({ changes: { from: 0, insert: '// 文字\\n' } })`);
  await letter('s');
  await until(`!${pane}.edit.dirty && !${pane}.edit.saving`, 'save via shortcut');
  ok(fs.readFileSync(path.join(cwd,'中文 + 空格.ts'),'utf8') === '\ufeff// 文字\r\nexport const name = "项目";\r\nconst icon = "✨";\r\n', 'BOM and CRLF survive an edit');
  await ev(`${code}.view.dispatch({ changes: { from: 0, insert: '// local\\n' } })`);
  put('中文 + 空格.ts','// external\n');
  await letter('s');
  await until(`${pane}.edit.dirty && !${pane}.conflictBar.hidden`, 'disk conflict');
  ok(fs.readFileSync(path.join(cwd,'中文 + 空格.ts'),'utf8') === '// external\n', 'disk content preserved');
  ok(await ev(`${pane}.edit.draft.includes('local')`), 'unsaved changes preserved');
  ok(await ev(`!${pane}.statusEl.textContent && ${pane}.saveButton.hidden`), 'one conflict bar, without a duplicate popup');
  await shot('05-conflict');
  await size(940, 690);
  await open('main.go', 3);
  ok(await ev(`(() => {
    const bar = ${pane}.el.querySelector('.file-bar'), current = bar.querySelector('.code-current');
    return bar.scrollWidth <= bar.clientWidth + 1 && current.scrollWidth <= current.clientWidth + 1;
  })()`), 'the filename is legible in a narrow pane');
  await shot('06-compact');
  ok(!seen.some(path => path.includes('/vscode/')), 'no embedded IDE requests');
  ok(!errors.length, errors.join('\n') || 'no uncaught errors');
} catch (error) {
  if (page) {
    console.log('source navigation requests', seen.filter(p => p.includes('/index/') || p.includes('/search')));
    await shot('failure').catch(() => {});
    console.error(await ev(`JSON.stringify([document.activeElement?.className, ${code}?.location(), document.querySelector('.dialog')?.innerText?.slice(0,300), document.querySelector('.toasts')?.innerText, document.querySelector('.file-empty')?.innerText])`).catch(() => 'page not available'));
    console.error('errors', errors.slice(-4), 'recent calls', seen.filter(p => p.startsWith('/api/')).slice(-12));
  }
  throw error;
} finally {
  await cleanup();
}
