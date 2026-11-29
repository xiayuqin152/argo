// OR-021 round 2: the link marker's text/immediacy and its 2 s gate.
import test from 'node:test';
import assert from 'node:assert/strict';
import { linkNotice, LinkNoticeGate, LINK_NOTICE_DELAY_MS } from '../../js/link-notice.js';

test('linkNotice keeps the short text and the full original in the title', () => {
  const unknown = linkNotice({ socket: 'open', unknown: true });
  assert.equal(unknown.kind, 'unknown');
  assert.equal(unknown.short, '状态未知');
  assert.equal(unknown.immediate, false);
  assert.match(unknown.title, /与远程的连接中断/);

  const retry = linkNotice({ socket: 'retry', info: { delay: 3000 }, unknown: true });
  assert.equal(retry.kind, 'retry');
  assert.equal(retry.short, '3 秒后重连');
  assert.match(retry.title, /状态未知：与远程断开，3 秒后重连/);

  const plain = linkNotice({ socket: 'retry', info: { delay: 1000 }, unknown: false });
  assert.equal(plain.short, '1 秒后重连');
  assert.match(plain.title, /连接中断，终端仍在远程上运行/);

  const waiting = linkNotice({ socket: 'waiting-host', info: { message: '状态未知：等待远程连接恢复' } });
  assert.equal(waiting.kind, 'waiting-host');
  assert.equal(waiting.short, '等待远程恢复');
  assert.equal(waiting.title, '状态未知：等待远程连接恢复');

  const exhausted = linkNotice({ socket: 'open', exhausted: true, nativeMessage: '自动重连已停止（3/3）' });
  assert.equal(exhausted.kind, 'exhausted');
  assert.equal(exhausted.short, '已停止重连');
  assert.equal(exhausted.immediate, true);
  assert.equal(exhausted.title, '自动重连已停止（3/3）');
  assert.equal(linkNotice({ socket: 'exhausted' }).immediate, true);

  // Reconnect attempts are part of the same outage; a first connect is not.
  assert.equal(linkNotice({ socket: 'connecting', everOpened: true, unknown: true }).kind, 'retry');
  assert.equal(linkNotice({ socket: 'connecting', everOpened: false }), null);
  assert.equal(linkNotice({ socket: 'open' }), null);
});

test('transient notices wait 2 s, and a recovery inside that window never shows', () => {
  assert.equal(LINK_NOTICE_DELAY_MS, 2000);
  const gate = new LinkNoticeGate();
  const unknown = { kind: 'unknown', short: '状态未知', title: 'x', immediate: false };
  assert.deepEqual(gate.update(unknown, 1000), { show: false, notice: unknown, dueAt: 3000 });
  assert.equal(gate.update(unknown, 2999).show, false);
  assert.equal(gate.update(unknown, 3000).show, true);
  // Recovery clears the clock; a later outage starts over.
  assert.deepEqual(gate.update(null, 3100), { show: false, notice: null, dueAt: 0 });
  assert.equal(gate.update(unknown, 4000).show, false);
  assert.equal(gate.update(unknown, 5999).show, false);
  assert.equal(gate.update(unknown, 6000).show, true);
});

test('the 2 s clock survives a kind change, and exhausted is immediate', () => {
  const gate = new LinkNoticeGate();
  const retry = { kind: 'retry', short: '正在重连', title: 'x', immediate: false };
  const waiting = { kind: 'waiting-host', short: '等待远程恢复', title: 'y', immediate: false };
  const exhausted = { kind: 'exhausted', short: '已停止重连', title: 'z', immediate: true };
  assert.equal(gate.update(retry, 0).show, false);
  // retry → waiting-host at 1 s keeps the original start.
  assert.equal(gate.update(waiting, 1000).show, false);
  assert.equal(gate.update(waiting, 1999).show, false);
  assert.equal(gate.update(waiting, 2000).show, true);
  // Exhausted does not wait.
  assert.equal(gate.update(exhausted, 2001).show, true);
});

// BG1-17: after 「已停止重连」 the user clicks 「重新连接」 and the next notice
// is a transient one; it continues a visible outage and must not hide for 2 s.
test('a transient notice right after an immediate one stays visible', () => {
  const gate = new LinkNoticeGate();
  const stopped = { kind: 'exhausted', short: '已停止重连', title: 'z', immediate: true };
  const retry = { kind: 'retry', short: '正在重连', title: 'x', immediate: false };
  assert.equal(gate.update(stopped, 10000).show, true);
  assert.equal(gate.update(retry, 10050).show, true);
  assert.equal(gate.update(null, 11000).show, false);
  assert.equal(gate.update(retry, 11100).show, false, 'a new outage after recovery still waits');
});

// FT60-03: after a gap the replay is new output only; the marker says how much was skipped.
test('resync notice: skipped size in MB / KB, unknown size said plainly', async () => {
  const { resyncNotice, RESYNC_NOTICE_MS } = await import('../../js/link-notice.js');
  assert.equal(RESYNC_NOTICE_MS, 10000);
  assert.deepEqual(resyncNotice(3.25 * 1048576), { kind: 'resync', short: '已重新同步', immediate: true, title: '终端没跟上，跳过了 3.3 MB 输出，已重新同步' });
  assert.equal(resyncNotice(1048575).title, '终端没跟上，跳过了 1024 KB 输出，已重新同步');
  assert.equal(resyncNotice(1).title, '终端没跟上，跳过了 1 KB 输出，已重新同步');
  for (const n of [0, undefined, -5, NaN]) assert.equal(resyncNotice(n).title, '终端没跟上，跳过了一部分输出，已重新同步');
});
