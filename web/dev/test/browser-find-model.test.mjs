// node --test web/dev/test/ - browser find bar state (⌘F on a browser pane).
import test from 'node:test';
import assert from 'node:assert/strict';
import { BrowserFindState } from '../../js/browserfind-model.js';

test('a new query clears the previous result', () => {
  const s = new BrowserFindState();
  s.show();
  assert.equal(s.status(), '');
  s.setQuery('客户');
  assert.equal(s.status(), '', 'waiting for the shell');
  s.apply({ query: '客户', found: true });
  assert.equal(s.status(), '有匹配');
  assert.equal(s.setQuery('客户列表'), true);
  assert.equal(s.status(), '', 'the old verdict is never shown next to the new query');
  assert.equal(s.setQuery('客户列表'), false, 'the same query is not a new search');
});

test('the verdict is only 有匹配 / 没有匹配 — never a number', () => {
  const s = new BrowserFindState();
  s.show();
  s.setQuery('x');
  s.apply({ query: 'x', found: false });
  assert.equal(s.status(), '没有匹配');
  s.apply({ query: 'x', found: true });
  assert.equal(s.status(), '有匹配');
  s.apply({ query: 'x', found: true, count: 12 });
  assert.equal(s.status(), '有匹配', 'a count field is ignored: WKWebView.find does not provide one');
});

test('a covered page view says so instead of staying blank', () => {
  const s = new BrowserFindState();
  s.show();
  s.setQuery('x');
  assert.equal(s.status(), '', 'waiting for the shell');
  s.apply({ query: 'x', found: false, unavailable: true });
  assert.equal(s.status(), '网页被浮层遮住');
  s.apply({ query: 'x', found: true, unavailable: false });
  assert.equal(s.status(), '有匹配');
});

test('a late answer for another query or a closed bar is ignored', () => {
  const s = new BrowserFindState();
  s.show();
  s.setQuery('a');
  s.apply({ query: 'a', found: true });
  s.setQuery('ab');
  assert.equal(s.apply({ query: 'a', found: true }), false);
  assert.equal(s.status(), '');
  s.apply({ query: 'ab', found: true });
  s.close();
  assert.equal(s.apply({ query: 'ab', found: true }), false);
  assert.equal(s.open, false);
});

test('an empty query says nothing, even after a result for a previous query', () => {
  const s = new BrowserFindState();
  s.show('old');
  s.apply({ query: 'old', found: true });
  s.setQuery('   ');
  assert.equal(s.status(), '');
  s.clearResult();
  assert.equal(s.status(), '');
});
