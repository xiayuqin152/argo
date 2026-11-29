// node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import { webSearchHint, searchNote } from '../../js/websearch-model.js';

test('选 CLI 时只在最近搜索连续没执行时提示，用户可关闭（FT101-01）', () => {
  const off = { name: 'dscc', webSearch: { recent: 5, empty: 3, unavailable: true } };
  for (const [p, on, short, want] of [
    [off, true, false, '联网搜索不可用（最近 3 次都没执行）'],
    [off, true, true, '联网搜索不可用'],
    [off, false, false, ''],
    [{ name: 'dscc', webSearch: { recent: 5, empty: 2, unavailable: false } }, true, false, ''],
    [{ name: 'claude' }, true, false, ''],
  ]) assert.equal(webSearchHint(p, on, { short }), want, JSON.stringify([p.webSearch, on, short]));
});

test('会话信息记一条没执行的搜索次数', () => {
  assert.equal(searchNote({ known: 5, empty: 2 }), '这一趟有 2 次搜索没执行（共 5 次 WebSearch），返回的是模型自己写的文字');
  assert.equal(searchNote({ known: 5, empty: 0 }), '');
  assert.equal(searchNote(undefined), '');
});
