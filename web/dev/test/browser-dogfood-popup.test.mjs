import test from 'node:test';
import assert from 'node:assert/strict';
import { popupCloseSignal, closedPopupClick } from '../../../dev/browser-dogfood/popup-close.mjs';

const disconnected = new Error('CDP 连接已关闭');

test('popup click waits for the authoritative close arriving after page disconnect', async () => {
  const signal = popupCloseSignal();
  const pending = closedPopupClick('click', disconnected, signal);
  await Promise.resolve(); // The error handler started before Target.targetDestroyed.
  signal.close();
  assert.equal(await pending, true);
  assert.equal(await closedPopupClick('click', disconnected, signal), true);
});

test('a disconnected popup without Target.targetDestroyed remains a failure', async () => {
  const signal = popupCloseSignal();
  assert.equal(await closedPopupClick('click', disconnected, signal, 5), false);
  assert.equal(signal.closed, false);
});

test('popup closure does not mask other operations, errors or unknown targets', async () => {
  const signal = popupCloseSignal(); signal.close();
  assert.equal(await closedPopupClick('find', disconnected, signal), false);
  assert.equal(await closedPopupClick('click', new Error('covered'), signal), false);
  assert.equal(await closedPopupClick('click', disconnected), false);
});
