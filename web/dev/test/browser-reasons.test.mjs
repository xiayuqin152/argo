import test from 'node:test';
import assert from 'node:assert/strict';
import { REASON_TEXT, reasonText } from '../../js/browser-reasons.js';

test('denied explains how to allow the Agent instead of showing the code', () => {
  const text = reasonText('denied');
  assert.equal(text, 'Agent 还不能操作这个浏览器，点右上角「允许 Agent」开启');
  assert.ok(!text.includes('denied'));
});

test('every known internal code maps to user-facing Chinese', () => {
  for (const [code, text] of Object.entries(REASON_TEXT)) {
    assert.ok(text.length > 0);
    assert.ok(!text.includes(code), `${code} leaks its internal code`);
    assert.match(text, /[一-鿿]/);
  }
});

test('unknown codes never leak verbatim', () => {
  const text = reasonText('some_internal_code');
  assert.equal(text, '浏览器暂时不可用，请稍后重试');
  assert.ok(!text.includes('some_internal_code'));
});
