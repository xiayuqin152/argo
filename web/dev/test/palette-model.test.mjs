// node --test web/dev/test/ — the command palette's pure rules
// (palette-model.js): the command prefix under a Chinese IME (FT53-01), the
// default selection of a bare ⌘K (FT58-01), where commands that cannot
// run right now go (FT78-01) and the groups of a bare 「>」 (WOW-05).
import test from 'node:test';
import assert from 'node:assert/strict';
import { commandPrefix, initialSelection, orderCommandRows, pushRecent, previousContext, RECENT_KEPT } from '../../js/palette-model.js';

test('「>」「》」「＞」 all open command mode; a full-width sign is replaced in place', () => {
  for (const [v, query, fixed] of [
    ['>split', 'split', null],
    ['》拆分', '拆分', '>拆分'],
    ['＞ 新建', '新建', '> 新建'],
    ['》', '', '>'],
  ]) assert.deepEqual(commandPrefix(v), { command: true, query, fixed }, v);
  for (const v of ['', 'svc-api', '《', 'a>b', ' >x']) assert.deepEqual(commandPrefix(v), { command: false, query: v.trim(), fixed: null }, v);
});

test('a bare ⌘K whose first row is the current context selects the next one', () => {
  const rows = [{ cur: true }, { cur: false }, { cur: false }];
  assert.equal(initialSelection(rows, ''), 1);
  assert.equal(initialSelection(rows, 'svc'), 0, 'a query keeps the best match');
  assert.equal(initialSelection([{ cur: false }, { cur: true }], ''), 0);
  assert.equal(initialSelection([{ cur: true }], ''), 0, 'nothing else to go to');
  assert.equal(initialSelection([], ''), 0);
});

test('with a query, commands that cannot run go after the others, each part by score', () => {
  const r = (id, score, why = '') => ({ id, score, why });
  const out = orderCommandRows([r('a', 9, 'x'), r('b', 1), r('c', 5)], 'q', { recent: ['b'] });
  assert.deepEqual(out.map((x) => x.id), ['c', 'b', 'a'], 'recent use does not reorder a search');
  assert.ok(out.every((x) => !x.group), 'no headings');
});

// WOW-05: a bare 「>」 is 最近用过 → 常用 → the rest by category → 现在不可用.
test('a bare 「>」 groups recent, common, then categories in registry order', () => {
  const r = (id, category, why = '') => ({ id, category, why, score: 0 });
  const rows = [r('cancelResume', 'Agent'), r('wtInit', '工作树'), r('newTerminal', '终端'), r('split', '终端'), r('closeTab', '终端', '没有窗格'),
    r('settingsPanel', '视图'), r('newProject', '项目'), r('newAgent', 'Agent'), r('digest', '视图'), r('help')];
  const view = (opts) => orderCommandRows(rows, '', opts).map((x) => `${x.group}:${x.id}`);
  for (const [name, opts, want] of [
    ['no history', {}, ['常用:newAgent', '常用:newTerminal', '常用:settingsPanel', 'Agent:cancelResume', '工作树:wtInit', '终端:split',
      '视图:digest', '项目:newProject', '其他:help', '现在不可用:closeTab']],
    ['recent first, a common one only once, unknown and unrunnable ids skipped', { recent: ['digest', 'gone', 'closeTab', 'newTerminal'] },
      ['最近用过:digest', '最近用过:newTerminal', '常用:newAgent', '常用:settingsPanel', 'Agent:cancelResume', '工作树:wtInit', '终端:split',
        '项目:newProject', '其他:help', '现在不可用:closeTab']],
    ['no project: 新建项目 leads the common group', { noProject: true },
      ['常用:newProject', '常用:newAgent', '常用:newTerminal', '常用:settingsPanel', 'Agent:cancelResume', '工作树:wtInit', '终端:split',
        '视图:digest', '其他:help', '现在不可用:closeTab']],
  ]) assert.deepEqual(view(opts), want, name);
  const many = ['split', 'wtInit', 'digest', 'help', 'cancelResume', 'newProject'];
  assert.deepEqual(orderCommandRows(rows, '', { recent: many }).filter((x) => x.group === '最近用过').map((x) => x.id), many.slice(0, 5), 'at most 5 recent');
  assert.equal(rows[0].group, undefined, 'the input rows are not changed');
});

test('a run command moves to the front of the recent list, which stays bounded', () => {
  assert.deepEqual(pushRecent(['a', 'b', 'c'], 'b'), ['b', 'a', 'c']);
  assert.deepEqual(pushRecent(null, 'a'), ['a'], 'nothing stored yet');
  assert.deepEqual(pushRecent({ bad: 1 }, 'a'), ['a'], 'a stored value of another shape');
  assert.deepEqual(pushRecent(['x', 3, null], 'a'), ['a', 'x'], 'non-id entries dropped');
  const full = Array.from({ length: RECENT_KEPT }, (_, i) => 'c' + i);
  assert.deepEqual(pushRecent(full, 'new'), ['new', ...full.slice(0, RECENT_KEPT - 1)]);
});

// FT58-02: 回到上一个上下文 is the most recent entry that is not where the user
// is and still exists, in any workspace; pressed twice it flips back.
test('the previous context is the newest other entry that still exists', () => {
  const exists = (ws, ctx) => ctx !== 'root:/gone';
  const mru = ['w1|root:/a', 'w2|root:/gone', 'w2|task:x', 'w1|root:/b'];
  assert.deepEqual(previousContext(mru, { wsId: 'w1', ctx: 'root:/a', exists }), { wsId: 'w2', ctx: 'task:x' });
  assert.deepEqual(previousContext(mru, { wsId: 'w2', ctx: 'task:x', exists }), { wsId: 'w1', ctx: 'root:/a' }, 'the same context in another workspace is another place');
  assert.equal(previousContext(['w1|root:/a'], { wsId: 'w1', ctx: 'root:/a', exists }), null);
  assert.equal(previousContext([], { wsId: 'w1', ctx: 'root:/a', exists }), null);
  assert.deepEqual(previousContext(['bad', 'w1|root:/b'], { wsId: 'w1', ctx: 'root:/a', exists }), { wsId: 'w1', ctx: 'root:/b' }, 'a malformed entry is skipped');
});
