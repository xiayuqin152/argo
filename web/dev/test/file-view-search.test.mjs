import test from 'node:test';
import assert from 'node:assert/strict';
import { fixture, flush } from './support/file-browser-fixture.mjs';
import { MarkdownEditModel, applySourceInput } from '../../js/markdown-edit-model.js';

test('plain search state is retired when Markdown enters editable source and saves across mode switches', async t => {
  const f = await fixture({ realPanes: true });
  const pane = f.view.openFileView({ ws: 'ws-a', path: '/fixture/repo-a/edit.md', ctx: 'root:/fixture/repo-a' });
  t.after(() => pane.dispose({ closed: true }));
  pane.text = 'needle needle'; pane.source = true; pane.render();
  pane.find.value = 'needle'; pane.render();
  const root = pane.body.querySelector('.file-code');
  assert.equal(pane.body.querySelectorAll('mark').length, 2);
  pane.edit = new MarkdownEditModel({ text: pane.text, revision: 'r1' });
  pane.applySourceInput = applySourceInput;
  pane.rich = false; pane.render();
  assert.equal(pane.plainView, null);
  assert.equal(pane.body.querySelector('.file-code'), null);
  assert.equal(pane.sourceInput.value, 'needle needle');
  pane.setDraft('edited 中文 needle');
  pane.source = false; pane.render();
  assert.ok(pane.body.querySelector('.file-markdown'));
  pane.source = true; pane.render();
  assert.equal(pane.sourceInput.value, 'edited 中文 needle');
  const saving = pane.save();
  f.reads.find(request => request.kind === 'save').resolve({ text: 'edited 中文 needle', revision: 'r2' });
  assert.equal(await saving, true);
  assert.equal(pane.edit.dirty, false);
  assert.equal(pane.edit.base.revision, 'r2');
  pane.edit = null; pane.find.value = 'needle'; pane.render();
  assert.notEqual(pane.body.querySelector('.file-code'), root);
  assert.equal(codeText(pane), 'edited 中文 needle');
  assert.equal(pane.body.querySelectorAll('mark').length, 1);
});

async function openReadonlyMarkdown(sample, path = '/fixture/repo-a/report.md') {
  const f = await fixture({ realPanes: true });
  const pane = f.view.openFileView({ ws: 'ws-a', path, ctx: 'root:/fixture/repo-a' });
  if (path.endsWith('.md')) {
    const markdown = f.reads.find(r => r.kind === 'markdown');
    assert.ok(markdown, 'the real FilePane tries the Markdown editor snapshot first');
    markdown.reject(Object.assign(new Error('Markdown 编辑上限为 1 MiB'), { status: 400 }));
    await flush();
  }
  const bytes = new TextEncoder().encode(sample);
  const download = f.reads.find(r => r.kind === 'download');
  assert.ok(download, 'the real FilePane starts its bounded read');
  download.resolve({
    ok: true,
    status: 206,
    arrayBuffer: async () => bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength),
    headers: { get: name => name.toLowerCase() === 'content-range' ? `bytes 0-${bytes.length - 1}/${bytes.length}` : null },
  });
  await flush();
  return pane;
}

const codeText = pane => Array.from(pane.body.querySelectorAll('code'), code => code.textContent).join('\n');
const structure = node => ({
  type: node.nodeType,
  tag: node.tagName,
  text: node.nodeType === 3 ? node.data : undefined,
  children: Array.from(node.childNodes, structure),
});

test('file report search marks and counts every repeated match in long Chinese and code lines', async () => {
  const sample = [
    `${'很长的中文报告'.repeat(20)}：命中甲；代码 const needle = "命中乙"；尾部命中丙`,
    '```js',
    'const first = "命中丁"; const second = "命中戊";',
    '```',
  ].join('\n');
  const pane = await openReadonlyMarkdown(sample);
  const originalStructure = structure(pane.body);
  pane.find.value = '命中';
  pane.render();
  assert.deepEqual(
    { marks: pane.body.querySelectorAll('mark').length, status: pane.statusEl.textContent },
    { marks: 5, status: '5 处匹配' },
  );
  assert.deepEqual(
    Array.from(pane.body.querySelectorAll('code'), code => code.querySelectorAll('mark').length),
    [3, 0, 2, 0],
  );
  assert.equal(codeText(pane), sample);
  pane.find.value = '';
  pane.render();
  assert.equal(pane.body.querySelectorAll('mark').length, 0);
  assert.equal(pane.statusEl.textContent, '');
  assert.equal(codeText(pane), sample);
  assert.deepEqual(structure(pane.body), originalStructure);
  pane.find.value = '代码';
  pane.render();
  assert.deepEqual(
    { marks: Array.from(pane.body.querySelectorAll('mark'), mark => mark.textContent), status: pane.statusEl.textContent },
    { marks: ['代码'], status: '1 处匹配' },
  );
  assert.equal(codeText(pane), sample);
  pane.find.value = '1';
  pane.render();
  assert.deepEqual(
    { marks: pane.body.querySelectorAll('mark').length, status: pane.statusEl.textContent },
    { marks: 0, status: '0 处匹配' },
  );
  pane.dispose({ closed: true });
});

test('file search is case-insensitive, non-overlapping and keeps document order across searches', async () => {
  const sample = [
    'const first = "Needle"; const second = "needle"; const third = "NEEDLE";',
    'const overlap = "aaaaa";',
  ].join('\n');
  const pane = await openReadonlyMarkdown(sample);
  const originalStructure = structure(pane.body);
  pane.find.value = 'needle';
  pane.render();
  assert.deepEqual(
    Array.from(pane.body.querySelectorAll('mark'), mark => mark.textContent),
    ['Needle', 'needle', 'NEEDLE'],
  );
  assert.equal(pane.statusEl.textContent, '3 处匹配');
  assert.equal(pane.body.querySelector('mark').scrolledIntoView, true);
  assert.equal(pane.body.querySelector('mark').scrollBlock, 'center');
  pane.find.value = 'aa';
  pane.render();
  assert.deepEqual(
    { marks: Array.from(pane.body.querySelectorAll('mark'), mark => mark.textContent), status: pane.statusEl.textContent },
    { marks: ['aa', 'aa'], status: '2 处匹配' },
  );
  assert.equal(codeText(pane), sample);
  pane.find.value = '';
  pane.render();
  assert.equal(pane.body.querySelectorAll('mark').length, 0);
  assert.equal(codeText(pane), sample);
  assert.deepEqual(structure(pane.body), originalStructure);
  pane.dispose({ closed: true });
});

for (const count of [1999, 2000, 2001, 65536, 1 << 20]) test(`plain file search counts ${count} matches with at most 2000 marks and complete text`, async () => {
  const sample = 'a'.repeat(count);
  const pane = await openReadonlyMarkdown(sample, '/fixture/repo-a/report.txt');
  const root = pane.body.querySelector('.file-code');
  const code = pane.body.querySelector('code');
  pane.find.value = 'A';
  pane.render();
  assert.equal(pane.body.querySelectorAll('mark').length, Math.min(count, 2000));
  assert.equal(pane.statusEl.textContent, count > 2000 ? `共${count}处，仅高亮前2000处` : `${count} 处匹配`);
  assert.equal(codeText(pane), sample);
  assert.equal(pane.body.querySelector('mark').scrolledIntoView, true);
  pane.find.value = 'aa';
  pane.render();
  const pairs = Math.floor(count / 2);
  assert.equal(pane.body.querySelectorAll('mark').length, Math.min(pairs, 2000));
  assert.equal(pane.statusEl.textContent, pairs > 2000 ? `共${pairs}处，仅高亮前2000处` : `${pairs} 处匹配`);
  assert.equal(codeText(pane), sample);
  pane.find.value = '';
  pane.render();
  assert.equal(pane.body.querySelectorAll('mark').length, 0);
  assert.equal(pane.statusEl.textContent, '');
  assert.equal(codeText(pane), sample);
  assert.equal(pane.body.querySelector('.file-code'), root);
  assert.equal(pane.body.querySelector('code'), code);
  pane.dispose({ closed: true });
});

test('10000-line zero-hit searches preserve every base row and text node without body replacement', async () => {
  const sample = Array(10000).fill('plain text').join('\n');
  const pane = await openReadonlyMarkdown(sample, '/fixture/repo-a/report.txt');
  const root = pane.body.querySelector('.file-code');
  const rows = pane.body.querySelectorAll('.file-line');
  const codes = pane.body.querySelectorAll('code');
  const texts = codes.map(code => code.childNodes[0]);
  let replacements = 0;
  const replace = pane.body.replaceChildren.bind(pane.body);
  pane.body.replaceChildren = (...nodes) => { replacements++; replace(...nodes); };
  for (const query of ['absent', 'different', '10000', '']) {
    pane.find.value = query;
    pane.render();
    assert.equal(pane.statusEl.textContent, query ? '0 处匹配' : '');
    assert.equal(pane.body.querySelector('.file-code'), root);
    const currentRows = pane.body.querySelectorAll('.file-line');
    const currentCodes = pane.body.querySelectorAll('code');
    for (let index = 0; index < rows.length; index++) {
      assert.equal(currentRows[index], rows[index]);
      assert.equal(currentCodes[index], codes[index]);
      assert.equal(currentCodes[index].childNodes[0], texts[index]);
    }
  }
  assert.equal(replacements, 0);
  assert.equal(codeText(pane), sample);
  pane.dispose({ closed: true });
});

test('highlight budget spans lines, restores matches before zero-hit search and refreshes changed text', async () => {
  const sample = `${'x'.repeat(1999)}\nxxyy\nyy`;
  const pane = await openReadonlyMarkdown(sample, '/fixture/repo-a/report.txt');
  const codes = pane.body.querySelectorAll('code');
  pane.find.value = 'x'; pane.render();
  assert.deepEqual(codes.map(code => code.querySelectorAll('mark').length), [1999, 1, 0]);
  assert.equal(pane.statusEl.textContent, '共2001处，仅高亮前2000处');
  assert.equal(codeText(pane), sample);
  pane.find.value = 'y'; pane.render();
  assert.deepEqual(codes.map(code => code.querySelectorAll('mark').length), [0, 2, 2]);
  assert.equal(pane.statusEl.textContent, '4 处匹配');
  assert.equal(codeText(pane), sample);
  pane.find.value = 'absent'; pane.render();
  assert.equal(pane.body.querySelectorAll('mark').length, 0);
  assert.equal(codeText(pane), sample);
  pane.text = 'New text'; pane.find.value = 'new'; pane.render();
  assert.notEqual(pane.body.querySelector('code'), codes[0]);
  assert.equal(codeText(pane), 'New text');
  assert.equal(pane.statusEl.textContent, '1 处匹配');
  pane.dispose({ closed: true });
});

test('readonly Markdown preview and source switches discard stale plain search state', async () => {
  const sample = '# Heading\n\nNeedle and needle';
  const pane = await openReadonlyMarkdown(sample);
  const originalRoot = pane.body.querySelector('.file-code');
  pane.find.value = 'needle'; pane.render();
  pane.source = false; pane.render();
  assert.ok(pane.body.querySelector('.file-markdown'));
  assert.equal(pane.plainView, null);
  pane.source = true; pane.render();
  assert.notEqual(pane.body.querySelector('.file-code'), originalRoot);
  assert.equal(pane.body.querySelectorAll('mark').length, 2);
  assert.equal(codeText(pane), '# Heading\n​\nNeedle and needle');
  pane.find.value = ''; pane.render();
  assert.equal(pane.body.querySelectorAll('mark').length, 0);
  assert.equal(codeText(pane), '# Heading\n​\nNeedle and needle');
  pane.dispose({ closed: true });
});

test('flash and jump update status and selection in O(1) without rebuilding plain-text DOM', async () => {
  const f = await fixture({ realPanes: true });
  const sample = Array.from({ length: 250 }, (_, i) => `line-${i + 1} ${i === 120 ? 'needle' : 'plain'}`).join('\n');
  const pane = f.view.openFileView({ ws: 'ws-a', path: '/fixture/repo-a/large.txt', ctx: 'root:/fixture/repo-a' });
  const bytes = new TextEncoder().encode(sample);
  f.reads.find(r => r.kind === 'download').resolve({
    ok: true,
    status: 206,
    arrayBuffer: async () => bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength),
    headers: { get: name => name.toLowerCase() === 'content-range' ? `bytes 0-${bytes.length - 1}/${bytes.length}` : null },
  });
  await flush();

  const root = pane.body.querySelector('.file-code');
  const chunks = pane.body.querySelectorAll('.file-chunk');
  assert.equal(chunks.length, 3);
  assert.equal(chunks[0].style.containIntrinsicBlockSize, undefined);
  assert.equal(chunks[1].style.containIntrinsicBlockSize, undefined);
  assert.equal(chunks[2].style.containIntrinsicBlockSize, 'auto 1000px');

  pane.find.value = 'needle';
  pane.render();
  assert.equal(pane.statusEl.textContent, '1 处匹配');

  let renders = 0;
  const origRender = pane.render.bind(pane);
  pane.render = () => { renders++; return origRender(); };
  let queries = 0;
  const origQuery = pane.body.querySelector.bind(pane.body);
  pane.body.querySelector = (sel) => { queries++; return origQuery(sel); };

  pane.flash('文件已更新，已重新加载');
  assert.equal(renders, 0);
  assert.equal(pane.statusEl.textContent, '文件已更新，已重新加载 · 1 处匹配');
  f.tick(4000);
  assert.equal(renders, 0);
  assert.equal(pane.statusEl.textContent, '1 处匹配');

  pane.jump(5);
  assert.equal(renders, 0);
  assert.equal(queries, 0);
  assert.equal(pane.plainView.root, root);
  assert.equal(pane.plainView.rowEls[4].className, 'file-line selected');
  assert.equal(pane.plainView.rowEls[4].scrolledIntoView, true);

  pane.jump(240);
  assert.equal(renders, 0);
  assert.equal(queries, 0);
  assert.equal(pane.plainView.rowEls[4].className, 'file-line');
  assert.equal(pane.plainView.rowEls[239].className, 'file-line selected');
  assert.equal(pane.plainView.rowEls[239].scrolledIntoView, true);

  pane.dispose({ closed: true });
  assert.equal(pane.plainView, null);
  assert.equal(pane.markdownView, null);
  assert.equal(pane.loadedLines, null);
});

test('readonly Markdown preview caches rendered DOM across searches and unwraps highlights in place', async () => {
  const f = await fixture({ realPanes: true });
  const pane = f.view.openFileView({ ws: 'ws-a', path: '/fixture/repo-a/doc.md', ctx: 'root:/fixture/repo-a' });
  f.reads.find(r => r.kind === 'markdown').reject(Object.assign(new Error('too large'), { status: 400 }));
  await flush();
  const sample = '# Title\n\nAlpha needle beta needle\n';
  const bytes = new TextEncoder().encode(sample);
  f.reads.find(r => r.kind === 'download').resolve({
    ok: true,
    status: 206,
    arrayBuffer: async () => bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength),
    headers: { get: name => name.toLowerCase() === 'content-range' ? `bytes 0-${bytes.length - 1}/${bytes.length}` : null },
  });
  await flush();

  let mdBuilds = 0;
  pane.renderMarkdown = () => {
    mdBuilds++;
    const h1 = f.document.createElement('h1');
    h1.textContent = 'Title';
    const p = f.document.createElement('p');
    p.textContent = 'Alpha needle beta NEEDLE';
    const pre = f.document.createElement('pre');
    const code = f.document.createElement('code');
    code.textContent = 'const needle = 1;';
    pre.append(code);
    return [h1, p, pre];
  };

  pane.source = false;
  pane.render();
  assert.equal(mdBuilds, 1);
  const article = pane.body.querySelector('.file-markdown');
  const origPText = pane.body.querySelector('p').childNodes[0];
  const origCodeText = pane.body.querySelector('code').childNodes[0];
  const origStruct = structure(pane.body);

  pane.find.value = 'needle';
  pane.render();
  assert.equal(mdBuilds, 1);
  assert.equal(pane.body.querySelector('.file-markdown'), article);
  assert.deepEqual(
    pane.body.querySelectorAll('mark').map(m => m.textContent),
    ['needle', 'NEEDLE', 'needle'],
  );
  assert.equal(pane.statusEl.textContent, '3 处匹配');

  pane.find.value = 'alpha';
  pane.render();
  assert.equal(mdBuilds, 1);
  assert.deepEqual(pane.body.querySelectorAll('mark').map(m => m.textContent), ['Alpha']);
  assert.equal(pane.body.querySelector('code').childNodes[0], origCodeText);
  assert.equal(pane.statusEl.textContent, '1 处匹配');

  pane.find.value = '';
  pane.render();
  assert.equal(mdBuilds, 1);
  assert.equal(pane.body.querySelectorAll('mark').length, 0);
  assert.equal(pane.body.querySelector('p').childNodes[0], origPText);
  assert.equal(pane.body.querySelector('code').childNodes[0], origCodeText);
  assert.deepEqual(structure(pane.body), origStruct);

  pane.source = true;
  pane.render();
  assert.equal(pane.markdownView, null);
  pane.dispose({ closed: true });
});

test('empty 0-byte file (HTTP 416) renders line 1 identically to text.split("\\n")', async () => {
  const f = await fixture({ realPanes: true });
  const pane = f.view.openFileView({ ws: 'ws-a', path: '/fixture/repo-a/empty.txt', ctx: 'root:/fixture/repo-a' });
  const download = f.reads.find(r => r.kind === 'download');
  assert.ok(download, 'the real FilePane starts its bounded read');
  download.resolve({
    ok: false,
    status: 416,
    arrayBuffer: async () => new ArrayBuffer(0),
    headers: { get: () => null },
  });
  await flush();

  assert.equal(pane.text, '');
  assert.equal(pane.loadedLines, null);
  const rows = pane.body.querySelectorAll('.file-line');
  assert.equal(rows.length, 1);
  assert.equal(rows[0].dataset.line, '1');
  assert.equal(rows[0].querySelector('code').textContent, '​');
  assert.deepEqual(Array.from(pane.plainView.lines), ['']);

  pane.find.value = 'absent';
  pane.render();
  assert.equal(pane.statusEl.textContent, '0 处匹配');
  assert.equal(pane.body.querySelectorAll('.file-line').length, 1);

  pane.dispose({ closed: true });
});
