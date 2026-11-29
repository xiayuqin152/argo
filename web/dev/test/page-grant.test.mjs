// node --test web/dev/test/ — page-grant-model.js: a web page the user quotes
// or picks into an Agent's composer is granted to exactly that Agent run
// (docs/browser.md 「Session 与顶层浏览器 tab」).
import test from 'node:test';
import assert from 'node:assert/strict';
import { pageGrantFor, grantPage } from '../../js/page-grant-model.js';
import { webQuote } from '../../js/quote-model.js';
import { CodeContexts } from '../../js/code-context-model.js';

const scope = (terminal, run) => ({ ws: 'w1', context: 'root:/r', terminal, run });

test('pageGrantFor: the receiving Agent run is the only grantee', () => {
  const pane = { ws: 'w1', agent: { run: 'run-a' } };
  assert.deepEqual(pageGrantFor(pane, 't3'), { ws: 'w1', tab: 't3', run: 'run-a' });
  assert.deepEqual(pageGrantFor(pane, 't3', 'w2'), { ws: 'w2', tab: 't3', run: 'run-a' });
  assert.equal(pageGrantFor({ ws: 'w1' }, 't3'), null, 'a shell without a run is not granted');
  assert.equal(pageGrantFor(pane, ''), null);
  assert.equal(pageGrantFor(pane, undefined), null);
  assert.equal(pageGrantFor(pane, 't3', ''), null);
});

test('webQuote carries the page for a chip moved to another Agent', () => {
  const page = webQuote({ kind: 'page', title: '文档', url: 'https://docs.example/a', tab: 't4', ws: 'w1' }).quote;
  assert.equal(page.tab, 't4');
  assert.equal(page.ws, 'w1');
  assert.equal(page.text, '引用此页：「文档」https://docs.example/a（Argo 浏览器标签 t4，可以用 `argo browser --tab t4` 操作它）');
  const sel = webQuote({ kind: 'selection', text: '一段报错', tab: 't4', ws: 'w1' }).quote;
  assert.equal(sel.tab, 't4');
  assert.equal(sel.ws, 'w1');
  // The quote lands in run-a, then its chip's 「改发给」 moves it to run-b:
  // the Agent that finally receives it is the one to grant.
  const store = new CodeContexts();
  const added = store.addQuote(scope('t1', 'run-a'), page);
  assert.ok(added);
  const moved = store.move(added, scope('t2', 'run-b'));
  assert.ok(moved);
  assert.deepEqual(pageGrantFor({ ws: 'w1', agent: { run: 'run-b' } }, moved.quote.tab, moved.quote.ws),
    { ws: 'w1', tab: 't4', run: 'run-b' });
});

test('grantPage sends one request for the receiving Agent only', () => {
  const calls = [];
  const apiGrant = (...args) => { calls.push(args); return Promise.resolve({ ok: true }); };
  const a = { ws: 'w1', agent: { run: 'run-a' } };
  grantPage(apiGrant, a, 't3');
  assert.deepEqual(calls, [['w1', 't3', 'run-a']]);
  assert.equal(grantPage(apiGrant, { ws: 'w1' }, 't3'), null);
  assert.equal(grantPage(apiGrant, { ws: 'w1', agent: { run: 'run-a' } }, 't3', ''), null);
  assert.equal(calls.length, 1, 'no request without a page or a run');
});
