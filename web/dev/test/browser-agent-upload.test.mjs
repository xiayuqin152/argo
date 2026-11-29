// upload @eN in real headless Chromium: a hidden <input type=file> (or its
// label) is opened from the agent world; other targets need a real click.
import test from 'node:test';
import assert from 'node:assert/strict';
import { openPage, serve } from '../browser-agent-page.mjs';

const fixture = `<!doctype html><meta charset="utf-8"><title>上传</title>
<label for="one" id="lab">选择头像</label><input id="one" type="file" style="display:none">
<input id="many" type="file" multiple aria-label="附件">
<input id="off" type="file" disabled aria-label="禁用上传">
<button id="btn" onclick="document.getElementById('one').click()">上传按钮</button>`;

let page, server;
const opened = [];
const ref = (snap, re) => { const m = re.exec(snap); assert.ok(m, `${re} not in\n${snap}`); return m[1]; };

test.before(async () => {
  server = await serve({ '/': fixture });
  page = await openPage();
  await page.send('Page.setInterceptFileChooserDialog', { enabled: true });
  page.on('Page.fileChooserOpened', (e) => opened.push(e.mode));
  await page.goto(server.origin + '/');
});
test.after(async () => { await page?.close(); await server?.close(); });

const waitOpened = async (n) => { for (let i = 0; i < 50 && opened.length < n; i++) await new Promise((r) => setTimeout(r, 20)); return opened.slice(); };

test('a hidden file input opens its chooser from the agent world, through its label too', async () => {
  const label = (await page.find({ text: '选择头像', exact: true })).matches[0].ref;
  assert.deepEqual(await page.agent('chooseFile', label, 1), { method: 'input', multiple: false });
  assert.deepEqual(await waitOpened(1), ['selectSingle']);
  const snap = await page.snapshot().then((s) => s.text);
  const many = ref(snap, /button "附件" \[ref=(e\d+)\]/);
  assert.deepEqual(await page.agent('chooseFile', many, 3), { method: 'input', multiple: true });
  assert.deepEqual(await waitOpened(2), ['selectSingle', 'selectMultiple']);
});

test('single-file inputs refuse several files; disabled inputs fail; other targets need a click', async () => {
  const label = (await page.find({ text: '选择头像', exact: true })).matches[0].ref;
  await assert.rejects(page.agent('chooseFile', label, 2), /只接受一个文件/);
  const snap = await page.snapshot().then((s) => s.text);
  await assert.rejects(page.agent('chooseFile', ref(snap, /button "禁用上传" \[disabled\] \[ref=(e\d+)\]/), 1), /禁用的文件输入框/);
  assert.deepEqual(await page.agent('chooseFile', ref(snap, /button "上传按钮" \[ref=(e\d+)\]/), 1), { method: 'click' });
});
