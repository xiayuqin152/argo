// Attribution for page errors: VS Code iframe messages are ignored by their
// execution context / frame URL, never by message text. An unattributable
// message is kept (the main page must not silently lose errors).
import test from 'node:test';
import assert from 'node:assert/strict';
import { trackPageErrors } from '../page-errors.mjs';

function fakePage(frameTree) {
  const listeners = new Map();
  return {
    on(method, fn) { if (!listeners.has(method)) listeners.set(method, []); listeners.get(method).push(fn); },
    async send(method) {
      if (method === 'Page.getFrameTree') return { frameTree };
      return {};
    },
    emit(method, params) { for (const fn of listeners.get(method) || []) fn(params); },
  };
}

const TREE = {
  frame: { id: 'main', url: 'http://127.0.0.1:1234/?t=x' },
  childFrames: [{ frame: { id: 'vs', url: 'http://127.0.0.1:1234/vscode/stable-hash/static/out/vs/code/browser/workbench/workbench.html' } }],
};

const consoleError = (id, text) => ({ type: 'error', executionContextId: id, args: [{ value: text }] });

test('VS Code iframe errors are ignored by context and frame URL', async () => {
  const page = fakePage(TREE);
  const tracked = trackPageErrors(page);
  await tracked.enable();
  page.emit('Runtime.executionContextCreated', { context: { id: 1, auxData: { frameId: 'main' } } });
  page.emit('Runtime.executionContextCreated', { context: { id: 2, auxData: { frameId: 'vs' } } });

  page.emit('Runtime.consoleAPICalled', consoleError(2, 'Canceled: Canceled'));
  page.emit('Runtime.consoleAPICalled', consoleError(2, "[lifecycle] Cannot join"));
  page.emit('Runtime.exceptionThrown', { executionContextId: 2, exceptionDetails: { text: 'Cannot set properties of undefined' } });
  page.emit('Runtime.exceptionThrown', { executionContextId: undefined, exceptionDetails: { url: 'http://127.0.0.1:1234/vscode/x.js', text: 'boom' } });
  assert.deepEqual(tracked.errors, []);

  page.emit('Runtime.consoleAPICalled', consoleError(1, 'main page failed'));
  page.emit('Runtime.exceptionThrown', { executionContextId: 1, exceptionDetails: { text: 'main exception' } });
  assert.deepEqual(tracked.errors, ['console.error: main page failed', 'exception: main exception']);
});

test('an unattributable message is kept instead of being dropped', async () => {
  const page = fakePage(TREE);
  const tracked = trackPageErrors(page);
  await tracked.enable();
  page.emit('Runtime.consoleAPICalled', consoleError(99, 'unknown context'));
  assert.deepEqual(tracked.errors, ['console.error: unknown context']);
});

test('a navigation from the VS Code frame is recognised by its new URL', async () => {
  const page = fakePage({ frame: { id: 'main', url: 'http://127.0.0.1:1234/' } });
  const tracked = trackPageErrors(page);
  await tracked.enable();
  page.emit('Page.frameNavigated', { frame: { id: 'vs2', url: 'http://127.0.0.1:1234/vscode/stable-hash/index.html' } });
  page.emit('Runtime.executionContextCreated', { context: { id: 7, auxData: { frameId: 'vs2' } } });
  page.emit('Runtime.consoleAPICalled', consoleError(7, 'Canceled: Canceled'));
  assert.deepEqual(tracked.errors, []);
});
