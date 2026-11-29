// Real FilePane confirmation/read/draft interactions, with controlled transport.
import test from 'node:test';
import assert from 'node:assert/strict';
import { fixture, flush, deferred } from './support/file-browser-fixture.mjs';

const snapshots = f => f.reads.filter(r => r.kind === 'markdown');
const snapshot = (text, revision) => ({ text, revision });
const file = f => ({ hostID: f.hostID(), ws: f.app.wsId, ctx: f.app.ui.ctx, path: '/fixture/repo-a/discard.md' });

async function openDraft(t) {
  const confirmations = [];
  const f = await fixture({ realPanes: true, confirmDialog: () => {
    const decision = deferred(); confirmations.push(decision); return decision.promise;
  } });
  t.after(async () => {
    for (const pane of f.panes) pane.dispose({ closed: true });
    for (const read of f.reads) read.reject(new DOMException('fixture cleanup', 'AbortError'));
    await flush();
  });
  const pane = f.view.openFileView(file(f));
  snapshots(f)[0].resolve(snapshot('base', 'r1')); await flush();
  assert.equal(pane.edit.draft, 'base');
  pane.setDraft('draft');
  return { f, pane, confirmations };
}

async function confirmDiscard(ctx) {
  const action = ctx.pane.discardDraft();
  ctx.confirmations.at(-1).resolve(true); await flush();
  return { action, read: snapshots(ctx.f).at(-1) };
}

test('discard cancellation preserves the draft without reading disk', async t => {
  const { f, pane, confirmations } = await openDraft(t);
  const action = pane.discardDraft(); confirmations[0].resolve(false); await action;
  assert.equal(snapshots(f).length, 1);
  assert.equal(pane.edit.draft, 'draft');
});

test('confirmed discard reads the current disk version and renders a clean draft', async t => {
  const ctx = await openDraft(t), { action, read } = await confirmDiscard(ctx);
  assert.equal(snapshots(ctx.f).length, 2);
  read.resolve(snapshot('latest disk', 'r2')); await action;
  assert.equal(ctx.pane.edit.draft, 'latest disk');
  assert.equal(ctx.pane.edit.dirty, false);
  assert.equal(ctx.pane.sourceInput.value, 'latest disk');
});

for (const axis of ['host', 'workspace']) test(`discard confirmation after ${axis} navigation starts no stale read`, async t => {
  const { f, pane, confirmations } = await openDraft(t);
  const action = pane.discardDraft();
  f.navigate(axis === 'host' ? { host: 'host-b' } : { ws: 'ws-b' });
  const before = f.reads.length;
  confirmations[0].resolve(true); await flush();
  assert.equal(f.reads.length, before);
  await action;
  assert.equal(pane.edit.draft, 'draft');
});

for (const outcome of ['success', 'failure']) test(`disposed discard ${outcome} aborts its read and preserves reopened draft and DOM`, async t => {
  const ctx = await openDraft(t), { f, pane } = ctx;
  const { action, read } = await confirmDiscard(ctx);
  f.navigate({ host: 'host-b' }); f.navigate({ host: 'host-a' });
  const reopened = f.view.openFileView(file(f)), status = pane.statusEl.textContent;
  assert.equal(reopened.edit, pane.edit);
  assert.equal(read.signal?.aborted, true);
  if (outcome === 'success') read.resolve(snapshot('old disk', 'r2'));
  else read.reject(new Error('late discard failure'));
  await action;
  assert.equal(reopened.edit.draft, 'draft');
  assert.equal(pane.statusEl.textContent, status);
});

test('typing during a confirmed discard read preserves the newer input', async t => {
  const ctx = await openDraft(t), { action, read } = await confirmDiscard(ctx);
  ctx.pane.sourceInput.input('typed while reading');
  read.resolve(snapshot('disk', 'r2')); await action;
  assert.equal(ctx.pane.edit.draft, 'typed while reading');
  assert.equal(ctx.pane.sourceInput.value, 'typed while reading');
  assert.equal(ctx.pane.edit.dirty, true);
  assert.equal(ctx.pane.edit.remote, null);
});

test('a completed save retires an older discard read even when draft text is unchanged', async t => {
  const ctx = await openDraft(t), { action, read } = await confirmDiscard(ctx);
  const saving = ctx.pane.save();
  ctx.f.reads.find(r => r.kind === 'save').resolve(snapshot('draft', 'r3'));
  assert.equal(await saving, true);
  read.resolve(snapshot('old disk', 'r2')); await action;
  assert.equal(ctx.pane.edit.draft, 'draft');
  assert.equal(ctx.pane.edit.base.revision, 'r3');
  assert.equal(ctx.pane.edit.dirty, false);
});

test('confirmed discard retires an older background snapshot', async t => {
  const ctx = await openDraft(t);
  ctx.pane.checkChanged();
  const background = snapshots(ctx.f).at(-1);
  const { action, read } = await confirmDiscard(ctx);
  read.resolve(snapshot('latest disk', 'r2')); await action;
  background.resolve(snapshot('base', 'r1')); await flush();
  assert.equal(ctx.pane.edit.draft, 'latest disk');
  assert.equal(ctx.pane.edit.base.revision, 'r2');
  assert.equal(ctx.pane.edit.dirty, false);
});

test('replacement load cancels discard and drops its late error without replacing current status', async t => {
  const ctx = await openDraft(t), { action, read } = await confirmDiscard(ctx);
  const loading = ctx.pane.load();
  snapshots(ctx.f).at(-1).resolve(snapshot('base', 'r1')); assert.equal(await loading, true);
  const status = ctx.pane.statusEl.textContent;
  assert.equal(read.signal?.aborted, true);
  read.reject(new Error('superseded discard')); await action;
  assert.equal(ctx.pane.statusEl.textContent, status);
  assert.equal(ctx.pane.edit.draft, 'draft');
});

test('a current discard read failure reports the error and keeps the draft retryable', async t => {
  const ctx = await openDraft(t), { action, read } = await confirmDiscard(ctx);
  read.reject(new Error('disk unavailable')); await action;
  assert.equal(ctx.pane.edit.draft, 'draft');
  assert.match(ctx.pane.statusEl.textContent, /重新读取失败：disk unavailable；草稿已保留/);
  const retry = await confirmDiscard(ctx);
  retry.read.resolve(snapshot('recovered disk', 'r4')); await retry.action;
  assert.equal(ctx.pane.edit.draft, 'recovered disk');
  assert.equal(ctx.pane.edit.dirty, false);
});
