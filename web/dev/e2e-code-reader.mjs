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
const errors = [], seen = [], textRequests = [];
const ev = source => page.evaluate(source);
const until = (source, label) => wait(() => ev(source), label);
const group = '__loom.term.focusedPane()';
const pane = group + '?.activeDocument';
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
  await until(`${file(name, line)} && ${code}.view.hasFocus`, 'open ' + name + ':' + line);
}
try {
  fs.mkdirSync(cwd, { recursive: true });
  git('init', '-q');
  const caller = 'package sample\n\nfunc Serve() string {\n\treturn ReadLabel("界")\n}\n';
  const definition = 'package sample\n\n// ReadLabel returns a short label.\nfunc ReadLabel(key string) string {\n\treturn "标签 · " + key\n}\n';
  put('main.go', caller);
  fs.mkdirSync(path.join(cwd, 'examples'));
  for (let i = 0; i < 16; i++) put('examples/view' + i + '.go', 'package examples\n\nconst Item = ' + i + '\n');
  put('label.go', definition);
  put('中文 + 空格.ts', '\ufeffexport const name = "项目";\r\nconst icon = "✨";\r\n');
  put('offset.ts', '// 🦄 ' + 'ab'.repeat(90) + 'MarkerLabel → 完成\n');
  const largeText = 'package sample\n' + '// comment '.repeat(100) + '\n' + '// 字符串\n'.repeat(89000);
  put('large.go', largeText);
  put('page.html', '<!doctype html><h1>Argo</h1>');
  git('add', '.');
  git('-c', 'user.name=Fixture', '-c', 'user.email=test@example.org', 'commit', '-qm', 'Initial');
  host.token = token('a');
  await startHost(host, { local: true });
  const { project: activeProject, workspace, terminal } = await project(host, 'Sample', cwd, { terminal: true });
  page = await openPage(await launchBrowser());
  page.on('Runtime.exceptionThrown', ({ exceptionDetails: d }) => errors.push(d.exception?.description || d.text));
  page.on('Network.requestWillBeSent', ({ request }) => {
    const url = new URL(request.url);
    seen.push(url.pathname);
    if (url.pathname.endsWith('/api/files/text')) textRequests.push({
      file: path.basename(url.searchParams.get('path')), probe: Object.keys(request.headers || {}).some(k => k.toLowerCase() === 'if-none-match'),
    });
  });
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
  await ev(`(() => {
    const send = window.fetch;
    const log = window.quickReads = { send, status: [] };
    window.fetch = async (url, init) => {
      const response = await send(url, init);
      const parsed = new URL(url, location.href);
      if (parsed.pathname.endsWith('/api/files/search') && parsed.searchParams.get('mode') === 'quick') {
        log.status.push(response.status);
      }
      return response;
    };
  })()`);
  await ev(`window.loom.command('quickOpen')`);
  await until(`document.querySelector('.qo-search input') === document.activeElement`, 'quick open in shell');
  await query('main.go:4:10');
  const selectedFile = `document.querySelector('.qo-row[aria-selected=true]')`;
  await until(`${selectedFile}?.title.endsWith('/main.go') && quickReads.status.length === 1`, 'one listing after typing');
  await ev(`quickReads.first = ${selectedFile}; document.querySelector('.qo-reload').click(); 0`);
  await until(`quickReads.status.length === 2 && !document.querySelector('.qo-reload').disabled`, 'refresh completed');
  ok(await ev(`quickReads.status.join() === '200,304' && quickReads.first === ${selectedFile}
    && document.activeElement?.value === 'main.go:4:10'`), 'unchanged repository refresh keeps selection and skips download');
  put('new-中文.go', 'package sample\n');
  await ev(`document.querySelector('.qo-reload').click(); 0`);
  await until(`quickReads.status.length === 3 && !document.querySelector('.qo-reload').disabled`, 'second refresh');
  await query('new-中文.go');
  await until(`${selectedFile}?.title.endsWith('/new-中文.go')`, 'new files appear after an explicit refresh');
  ok(await ev(`quickReads.status.join() === '200,304,200'`), 'typing queries stays local after the listing changed');
  await ev(`window.fetch = quickReads.send; delete window.quickReads; 0`);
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
  const row = name => `[...document.querySelectorAll('.files-row')].find(el => el.dataset.path.endsWith('/' + ${JSON.stringify(name)}))`;
  const groupCount = `document.querySelectorAll('.file-group').length === 1 && document.querySelectorAll('.reader-entry:not([hidden])').length === 1`;
  const originalTabs = await ev(`[...document.querySelectorAll('.tabs .tab')].map(tab => tab.dataset.tab).join('|')`);
  const noExtraTabs = `[...document.querySelectorAll('.tabs .tab')].map(tab => tab.dataset.tab).join('|') === ${JSON.stringify(originalTabs)}`;
  await ev(`${row('examples')}.click()`);
  await until(`!!${row('view15.go')}`, 'browse the example folder');
  const reads = () => textRequests.length;
  const beforePreview = reads();
  await ev(`(() => {
    for (let i = 0; i < 16; i++) document.querySelector('.files-row[data-path$="/view' + i + '.go"]').click();
  })()`);
  await until(file('view15.go', 1), 'the last rapid preview wins');
  ok(reads() - beforePreview === 1, 'one frame of previews makes one text request');
  ok(await ev(`${groupCount} && ${noExtraTabs} && ${group}.files.size === 1 && document.querySelectorAll('.file-view-pane').length === 1`), 'sixteen files leave one preview and the original session strip');
  await ev(`${code}.back.click()`);
  await until(file('view14.go', 1), 'back through ordinary file previews');
  await ev(`${code}.forward.click()`);
  await until(file('view15.go', 1), 'return to the following file');
  await ev(`${row('examples')}.click(); ${row('main.go')}.click()`);
  await until(file('main.go', 1), 'return to caller');
  await ev(`${code}.jump(4, 10); ${code}.focus()`);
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
  await until(`${file('label.go', 4)} && ${code}.view.hasFocus`, 'definition in second file');
  ok(await ev(`${code}.location().column === 6`), 'definition lands on its identifier');
  ok(await ev(`${group}.files.size === 1 && ${noExtraTabs}`), 'a definition jump also reuses the preview');
  await key('ArrowLeft', 'ArrowLeft', 37, 1);
  await until(`${file('main.go', 4)} && ${code}.view.hasFocus`, 'back restores source and keyboard focus');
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
  await ev(`(() => { const q = document.activeElement; q.value = 'markerlabel'; q.dispatchEvent(new Event('input', {bubbles:true})); })()`);
  const hit = `document.querySelector('.files-hit[data-path$="/offset.ts"]')`;
  await until(`${hit}?.querySelector('mark')?.innerText === 'MarkerLabel'`, 'case-preserving highlight for the exact content hit');
  ok(await ev(`${hit}.querySelector('.hint').textContent === '1:187' && ${hit}.querySelector('mark').getBoundingClientRect().right <= ${hit}.getBoundingClientRect().right`),
    'the matched text remains in view on a long line with emoji');
  await shot('05-search');
  await ev(`${hit}.click()`);
  await until(`${file('offset.ts', 1)} && ${code}.location().column === 187`, 'search opens at the matching UTF-16 column');
  await ev(`${code}.focus()`);
  await letter('f');
  await until(`document.activeElement.matches('.cm-search input')`, 'in-file find');
  await esc();
  await open('中文 + 空格.ts', 2);
  await ev(`${code}.view.dispatch({ changes: { from: 0, insert: '// 文字\\n' } })`);
  await letter('s');
  await until(`!${pane}.edit.dirty && !${pane}.edit.saving`, 'save via shortcut');
  ok(fs.readFileSync(path.join(cwd,'中文 + 空格.ts'),'utf8') === '\ufeff// 文字\r\nexport const name = "项目";\r\nconst icon = "✨";\r\n', 'BOM and CRLF survive an edit');
  await open('label.go', 3);
  ok(await ev(`${group}.files.size === 2 && document.querySelectorAll('.file-documents .file-doc').length === 2`), 'an edited document stays open after saving');
  await letter('E', 10);
  await until(`!!${row('label.go')} && document.activeElement === ${row('label.go')}`, 'explorer shortcut returns from search results to the active file');
  await ev(`${row('label.go')}.dispatchEvent(new MouseEvent('click', { bubbles: true, detail: 2 }))`);
  await open('main.go', 4);
  ok(await ev(`${group}.files.size === 3 && ${noExtraTabs} && document.querySelectorAll('.file-doc.preview').length === 1`), 'double-click holds the file inside the reader only');
  await shot('05-documents');
  await ev(`document.querySelector('.reader-open').click()`);
  await until(`${group}?.id === ${term}`, 'one click returns to the originating terminal');
  await ev(`document.querySelector('.reader-open').click()`);
  await until(file('main.go', 4), 'the same document is restored');
  await ev(`document.querySelector('.file-doc-close[aria-label="关闭 label.go"]').click()`);
  await until(`${group}.files.size === 2`, 'close a background document');
  await ev(`document.querySelector('.file-doc-name').click()`);
  await until(file('中文 + 空格.ts', 3), 'select the previously edited file');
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
    const bar = ${pane}.el.querySelector('.file-bar'), current = bar.querySelector('.file-doc-name[aria-pressed=true]');
    return bar.scrollWidth <= bar.clientWidth + 1 && current.scrollWidth <= current.clientWidth + 1;
  })()`), 'the filename is legible in a narrow pane');
  await shot('06-compact');
  const prefs = 'JSON.stringify([__loom.app.ui.sidebarHidden, __loom.app.settings.rightPanel, __loom.app.settings.sidebarWidth, __loom.app.settings.filesPanelWidth])';
  const wide = await ev(prefs);
  await size(720, 684);
  await until(`!document.querySelector('#files').hidden && document.querySelector('#center').clientWidth >= 278 &&
    document.querySelector('#main').scrollWidth <= innerWidth`, 'at 720px both panels leave room for the reader');
  await until(`(() => {
    const strip = ${group}.strip.getBoundingClientRect();
    const item = ${group}.strip.querySelector('[aria-pressed=true]').parentElement.getBoundingClientRect();
    return item.left >= strip.left - 1 && item.right <= strip.right + 1;
  })()`, 'selected document and its close action stay in view after a resize');
  await shot('06-both');
  await size(480, 684);
  await until(`document.querySelector('#main').classList.contains('compact-panels') &&
    document.querySelector('#center').clientWidth === innerWidth && document.querySelector('#files').hidden`, 'narrow window prioritizes the active file');
  await shot('07-small');
  await ev(`document.querySelector('.show-sidebar').click()`);
  await until(`document.querySelector('#sidebar').clientWidth >= 240 && !document.querySelector('.panel-shade').hidden`, 'temporary workspace switcher');
  await shot('08-projects');
  await ev(`document.querySelector('.panel-shade').click()`);
  await ev(`${code}.focus()`);
  await letter('E', 10);
  await until(`document.querySelector('#files').offsetWidth > 0 && document.querySelector('#files').getBoundingClientRect().right <= innerWidth + 1`, 'file tree opens without narrowing the document');
  await shot('09-tree');
  await ev(`${row('label.go')}.click()`);
  await until(`${file('label.go', 1)} && document.querySelector('#files').hidden`, 'choosing a file dismisses the temporary panel');
  await size(940, 690);
  await until(`document.querySelector('#sidebar').offsetWidth && !document.querySelector('#files').hidden`, 'both columns restored after widening');
  ok(await ev(prefs) === wide, 'temporary panel changes do not overwrite saved preferences');
  await open('main.go', 3);
  await ev(`${code}.view.dispatch({ changes: { from: 0, insert: '// second\\n' } })`);
  const close = () => ev(`document.querySelector('.reader-close').click()`);
  const chooseClose = label => ev(`[...document.querySelectorAll('.dialog footer button')].find(b => b.textContent === '${label}').click()`);
  await close();
  await until(`document.querySelectorAll('.file-close-list li').length === 2`, 'one prompt for all drafts');
  await chooseClose('继续编辑');
  ok(await ev(`document.querySelectorAll('.file-doc.dirty').length === 2`), 'cancel leaves all documents dirty');
  await close();
  await chooseClose('全部保存');
  await until(`${pane}.file.path.endsWith('.ts') && !${pane}.conflictBar.hidden && !${group}.closing`, 'failed save selects the conflicted file');
  ok(await ev(`document.querySelectorAll('.file-doc.dirty').length === 2`) &&
    fs.readFileSync(path.join(cwd,'中文 + 空格.ts'),'utf8') === '// external\n', 'save all stops on conflict and retains both drafts');
  await close();
  await chooseClose('放弃修改');
  await until(`!document.querySelector('.file-group') && ${group}?.id === ${term}`, 'close the whole reader and restore the session');
  ok(await ev(noExtraTabs) && fs.readFileSync(path.join(cwd, 'main.go'), 'utf8') === caller, 'group close preserves all original tabs and unmodified disk files');
  const insert = text => ev(`${code}.view.dispatch({changes: {from: 0, insert: ${JSON.stringify(text)}}})`);
  await ev(`${row('main.go')}.click()`);
  await until(file('main.go', 1), 'new reader for bulk save');
  await insert('// first\n');
  await open('label.go');
  await insert('// other\n');
  await open('中文 + 空格.ts');
  await ev(`${code}.focus()`);
  await letter('w');
  await until(`${group}?.files?.size === 2 && ${code}?.view.hasFocus`, 'close shortcut closes only the preview and focuses its neighbour');
  await close();
  await chooseClose('全部保存');
  await until(`!document.querySelector('.file-group') && ${group}?.id === ${term}`, 'close after both saves');
  ok(fs.readFileSync(path.join(cwd, 'main.go'),'utf8') === '// first\n' + caller &&
    fs.readFileSync(path.join(cwd,'label.go'),'utf8') === '// other\n' + definition, 'both files saved exactly once');
  await ev(`window.largeStart = performance.now(); ${row('large.go')}.click()`);
  await until(`${pane}?.readonlyText && ${pane}.partial && ${code}?.view && ${pane}.text?.startsWith('package sample')`, 'large text is readable, with a bounded prefix');
  ok(await ev(`!${pane}.edit && ${code}.view.state.readOnly && ${pane}.saveButton.hidden && ${pane}.readonlyEl.textContent === '只读 · 前 1 MiB' && !${pane}.statusEl.textContent`),
    'bounded reads cannot save a truncated file');
  const large = await ev(`(async () => {
    const pane = ${pane};
    const body = pane.code.view.scrollDOM;
    const frame = () => new Promise(resolve => requestAnimationFrame(resolve));
    await frame(); await frame();
    const result = { ready: Math.round(performance.now() - largeStart), nodes: pane.body.getElementsByTagName('*').length };
    const dt = [];
    for (let i = 0; i <= 30; i++) {
      const before = performance.now();
      body.scrollTop = (body.scrollHeight - body.clientHeight) * i / 30;
      await frame();
      dt.push(performance.now() - before);
    }
    await frame();
    result.bottom = Math.round(body.scrollHeight - body.scrollTop - body.clientHeight);
    result.p95 = Math.round(dt.sort((a,b) => a-b)[29]);
    result.lines = pane.code.view.state.doc.lines;
    return result;
  })()`);
  console.log('read-only scroll', JSON.stringify(large));
  ok(large.lines > 60000 && large.nodes < 2000 && Math.abs(large.bottom) < 100, 'the full prefix is scrollable without mounting every line');
  await ev(`${code}.jump(55000, 4); ${code}.focus()`);
  await until(`${code}.location().line === 55000 && ${code}.view.hasFocus`, 'jump through a long read-only file');
  await letter('f');
  await until(`!!${code}.view.dom.querySelector('.cm-search input[name=search]')`, 'find in read-only file');
  ok(await ev(`!${code}.view.dom.querySelector('input[name=replace]')`), 'truncated documents never offer replacement');
  await esc();
  await shot('06-read-only');
  await letter('s');
  ok(await ev(`!${pane}.edit && !${code}.source && !${pane}.statusEl.textContent && !${group}.dirty`)
    && fs.readFileSync(path.join(cwd, 'large.go'), 'utf8') === largeText, 'a read-only prefix cannot be saved or attached as a complete source document');
  fs.unlinkSync(path.join(cwd, 'large.go'));
  ok(!await ev(`${pane}.load()`) && await ev(`${code}.view.dom.isConnected && ${code}.location().line === 55000
    && ${pane}.statusEl.textContent.includes('读取失败')`), 'an unavailable revision keeps the visible read-only view and reports the failure');
  put('large.go', 'package sample\nconst Shrunk = true\n');
  await ev(`${pane}.load()`);
  await until(`!!${pane}.edit && !${pane}.partial && ${code}?.view.state.doc.toString().includes('Shrunk')`, 'reread a replaced file at the same path');
  ok(await ev(`!${code}.view.state.readOnly && !${pane}.readonlyText`), 'changing to a small revision restores editing');
  await ev(`${row('page.html')}.click()`);
  const frame = `${pane}?.body.querySelector('iframe.file-html')`;
  await until(`${frame}?.srcdoc.includes('<h1>Argo</h1>')`, 'HTML opens as a document');
  await ev(`${pane}.sourceButton.click()`);
  await until(`${code}?.view.state.doc.toString().includes('<h1>Argo</h1>')`, 'HTML source editor');
  await ev(`${pane}.sourceButton.click()`);
  await until(`${frame}?.srcdoc.includes('<h1>Argo</h1>')`, 'HTML returns to preview');
  put('page.html', '<!doctype html><h1>Argo</h1><p>Updated</p>');
  await ev(`${pane}.checkChanged()`);
  await until(`${frame}?.srcdoc.includes('<p>Updated</p>')`, 'HTML preview refreshes after an external edit');
  await ev(`${pane}.sourceButton.click()`);
  await until(`${code}?.view.state.doc.toString().includes('Updated')`, 'HTML editor has refreshed text');
  await insert('<!-- draft -->\n');
  await ev(`${pane}.sourceButton.click()`);
  await until(`${frame}?.srcdoc.includes('draft') && ${pane}.edit.dirty`, 'HTML preview uses unsaved text');
  await ev(`${pane}.sourceButton.click()`);
  await until(`${code}?.view.state.doc.toString().startsWith('<!-- draft -->')`, 'switching back keeps the draft');
  await close();
  await chooseClose('放弃修改');
  await until(`!document.querySelector('.file-group') && ${group}?.id === ${term}`, 'return from HTML');
  ok(fs.readFileSync(path.join(cwd, 'page.html'), 'utf8') === '<!doctype html><h1>Argo</h1><p>Updated</p>', 'no write when previewing an HTML draft');
  const follow = name => ev(`__loom.bus.emit('code-open', {ctx: __loom.app.ui.ctx, path: ${JSON.stringify(cwd + '/')} + ${JSON.stringify(name)}, preview:true})`);
  const reader = `__loom.term.allPanes().find(p => p.kind === 'file')`;
  const beforeFollow = reads();
  await follow('label.go');
  await follow('main.go');
  await until(`${reader}?.current.endsWith('/main.go') && ${group}?.id === ${term}`, 'background follow keeps the terminal active');
  ok(await ev(`!${reader}.activeDocument && ${reader}.files.size === 1`) && reads() === beforeFollow,
    'inactive follow stores the last location without fetching documents');
  const toggleReader = () => ev(`document.querySelector('.reader-open').click()`);
  await toggleReader();
  await until(file('main.go', 1), 'reveal latest followed location');
  await toggleReader();
  await until(`${group}?.id === ${term}`, 'back in the shell');
  await follow('label.go');
  ok(await ev(`${reader}.current.endsWith('/main.go')`), 'returning to a shell protects the document just read');
  const keep = async name => {
    await ev(`${row(name)}.dispatchEvent(new MouseEvent('click', { bubbles: true, detail: 2 }))`);
    await until(file(name, 1), 'keep ' + name);
  };
  await keep('main.go');
  await keep('label.go');
  await open('offset.ts');
  await toggleReader();
  await until(`${group}?.id === ${term}`, 'back to terminal with a manual preview');
  await follow('examples/view2.go');
  ok(await ev(`${reader}.current.endsWith('/offset.ts') && ${reader}.files.size === 3`), 'a follow event cannot replace a manual preview');
  await toggleReader();
  await until(file('offset.ts', 1), 'manual preview restored');
  const beforeReload = reads();
  await ev(`window.__readerBefore = true`);
  await page.send('Page.navigate', { url: host.base + '/?t=' + host.token });
  await until(`!window.__readerBefore && document.documentElement.dataset.ready === '1' && ${file('offset.ts', 1)}`, 'active preview restored on page reload');
  // The previous page can finish a conditional disk check as it unloads.
  const restored = () => textRequests.slice(beforeReload).filter(r => !r.probe).map(r => r.file);
  ok(await ev(`${group}.files.size === 3 && [...${group}.files.values()].filter(f => f.doc).length === 1`) &&
    restored().join() === 'offset.ts' && textRequests.slice(beforeReload).every(r => r.file === 'offset.ts'),
    'restore loads the active file only');
  await ev(`document.querySelector('.file-doc-name').click()`);
  await until(file('main.go', 1), 'open the first parked file');
  ok(restored().join() === 'offset.ts,main.go', 'selecting a parked file makes one additional read');
  // Two checkouts of one task have the same final directory and filenames.
  const another = path.join(host.work, 'services', 'server');
  fs.mkdirSync(another, { recursive: true });
  const siblingGit = (...args) => git('-C', another, ...args);
  siblingGit('init', '-q', '-b', 'master');
  fs.writeFileSync(path.join(another, 'main.go'), 'package server\nfunc Serve() {}\n');
  siblingGit('add', '.');
  siblingGit('-c', 'user.name=Fixture', '-c', 'user.email=test@example.org', 'commit', '-qm', 'Initial');
  await fixture.call(host, 'POST', `/api/projects/${activeProject.id}/roots`, { path: another });
  const task = await fixture.call(host, 'POST', `/api/workspaces/${workspace.id}/tasks`,
    { name: 'review-pair', repos: [cwd, another] });
  const [a, b] = [cwd, another].map(repo => task.repos.find(item => item.repo === repo).path);
  const ctx = 'task:review-pair';
  const scope = `document.querySelector('.files-root')`;
  const state = `__loom.app.ui.contexts['${ctx}']`;
  const switchTo = path => ev(`__loom.switchContext(${JSON.stringify(path)})`);
  await until(`__loom.app.ws.tasks?.some(t => t.name === 'review-pair' && t.roots.length === 2)`, 'two worktrees attached');
  await switchTo(ctx);
  await ev(`(async () => {
    const { ctxUi } = await import('/js/state.js');
    ctxUi('${ctx}').lastRoot = ${JSON.stringify(a)};
    (await import('/js/file-explorer.js')).setRightPanel('files');
  })()`);
  await until(`${scope}?.options.length === 2 && ${scope}.value === ${JSON.stringify(a)}`, 'file tree follows the active task');
  ok(await ev(`[...${scope}.options].map(o => o.text).sort().join() === 'sample,server'`), 'named repositories replace identical worktree names');
  await ev(`(() => { const s = ${scope}; s.value = ${JSON.stringify(b)}; s.dispatchEvent(new Event('change')); })()`);
  await until(`${row('main.go')}?.dataset.path === ${JSON.stringify(b + '/main.go')}`, 'tree only lists the chosen checkout');
  await switchTo('root:' + cwd);
  await until(`${scope}.value === ${JSON.stringify(cwd)}`, 'return to a single root');
  await switchTo(ctx);
  await until(`${scope}.value === ${JSON.stringify(b)} && ${state}.lastRoot === ${JSON.stringify(a)}`, 'returning restores the file scope and retains the terminal root');
  await ev(`window.loom.command('quickOpen')`);
  await until(`document.querySelector('.qo-search input') === document.activeElement`, 'multi-repository picker');
  await query('main.go');
  const mains = `[...document.querySelectorAll('.qo-row')].filter(el => el.title.endsWith('/main.go'))`;
  await until(`${mains}.length === 2`, 'identical files are both available');
  ok(await ev(`${mains}.map(el => el.getAttribute('aria-label')).sort().join() === 'sample/main.go,server/main.go'`), 'quick open distinguishes the repository before opening a file');
  await ev(`${mains}.find(el => el.title === ${JSON.stringify(a + '/main.go')}).click()`);
  await until(`${code}?.path.textContent === 'sample/main.go' && ${scope}.value === ${JSON.stringify(a)}`, 'tree and breadcrumb follow quick open to the other root');
  await letter('t');
  await until(`document.activeElement.matches('.source-picker input')`, 'multi-root symbols');
  await query('Serve');
  await until(`document.querySelectorAll('.source-picker .qo-row').length >= 2`, 'symbols in both worktrees');
  ok(await ev(`['sample/main.go', 'server/main.go'].every(name => document.querySelector('.source-picker').innerText.includes(name))`),
    'workspace symbol matches keep the same distinct paths');
  await shot('07-repositories');
  await esc();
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
