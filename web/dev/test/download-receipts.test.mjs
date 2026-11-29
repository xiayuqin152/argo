// Native replies are synthetic; only the production download entry handles them.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { webcrypto } from 'node:crypto';
import { skippedText } from '../../js/path-menu-model.js';
import { exportFilename } from '../../js/session-export-model.js';

test('normal download receipts keep request identity and filename across cancellation and workspace switches', async () => {
  const sent = [], toasts = [];
  const app = { wsId: 'workspace-A' };
  const context = {
    app, crypto: webcrypto, skippedText,
    window: { addEventListener() {} }, document: { addEventListener() {} },
    toast: (text, kind) => toasts.push({ text, kind }),
    post: message => { sent.push(message); return true; },
  };
  const source = fs.readFileSync(new URL('../../js/xfer.js', import.meta.url), 'utf8')
    .replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  vm.runInNewContext(source + '\nthis.downloadToMac = downloadToMac;', context);
  const first = { hostID: 'source-A', ws: 'workspace-A', path: '/reports/中文 报告 📊.md' };
  const second = { hostID: 'source-B', ws: 'workspace-B', path: '/reports/另一个报告 🧪.md' };
  const downloadingA = context.downloadToMac(first);
  app.wsId = 'workspace-B';
  const downloadingB = context.downloadToMac(second);
  app.wsId = 'workspace-C';
  assert.notEqual(sent[0].id, sent[1].id);
  assert.equal(sent[0].hostID, first.hostID);
  assert.equal(sent[1].hostID, second.hostID);
  assert.equal(sent[0].file.ws, first.ws);
  assert.equal(sent[1].file.ws, second.ws);
  assert.equal(sent[0].file.path, first.path);
  assert.equal(sent[1].file.path, second.path);
  const cancel = { id: sent[1].id, phase: 'cancelled' };
  context.window.loomFileTransfer.receive(cancel);
  assert.equal(await downloadingB, cancel);
  assert.equal(toasts.at(-1).text, '已取消下载 另一个报告 🧪.md');
  const done = { id: sent[0].id, phase: 'done', name: '中文 报告 📊 2.md', revealed: true };
  context.window.loomFileTransfer.receive(done);
  assert.equal(await downloadingA, done);
  assert.equal(toasts.at(-1).text, '已下载到「下载」：中文 报告 📊 2.md（已在 Finder 中选中）');
  const count = toasts.length;
  context.window.loomFileTransfer.receive(cancel);
  context.window.loomFileTransfer.receive(done);
  assert.equal(toasts.length, count, 'late duplicate replies do not create another receipt');
});

test('session export filenames retain legal Chinese and emoji code points', () => {
  const now = new Date(2026, 10, 17);
  assert.equal(exportFilename('中文报告 📊 🧪', now), '中文报告 📊 🧪 会话 2026-11-17.md');
  assert.equal(exportFilename('📊'.repeat(65), now), '📊'.repeat(60) + ' 会话 2026-11-17.md');
});
