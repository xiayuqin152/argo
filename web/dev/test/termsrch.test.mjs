// node --test web/dev/test/ - terminal search model (docs/api.md 「终端」).
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  SearchBarState, groupResults, groupByWorkspace, countSummary, resultsText, splitHighlights, makeMatcher,
  findBufferMatches, pickBufferMatch, scrollToRow, convoGroups, convoNotice,
} from '../../js/termsrch-model.js';

test('search bar state machine', () => {
  const s = new SearchBarState();
  assert.equal(s.open, false);
  assert.equal(s.status(), '');
  s.show();
  assert.equal(s.open, true);
  assert.equal(s.status(), '');
  assert.equal(s.setQuery('panic'), true);
  assert.equal(s.status(), '无匹配');
  s.setResults(0, 3);
  assert.equal(s.status(), '1/3');
  s.setResults(1, 3);
  assert.equal(s.status(), '2/3');
  assert.equal(s.hasMatch, true);
  // A new query clears the old result set; it does not show a stale count.
  assert.equal(s.setQuery('panic!'), true);
  assert.equal(s.count, 0);
  assert.equal(s.index, -1);
  assert.equal(s.status(), '无匹配');
  s.setResults(2, 5);
  // A new option starts a new search and keeps the query.
  assert.equal(s.setOption('caseSensitive', true), true);
  assert.equal(s.caseSensitive, true);
  assert.equal(s.query, 'panic!');
  assert.equal(s.status(), '无匹配');
  assert.equal(s.setOption('regex', true), true);
  assert.equal(s.setOption('regex', true), false);
  assert.equal(s.status(), '无匹配');
  s.setError('正则表达式无效');
  assert.equal(s.status(), '正则表达式无效');
  assert.equal(s.count, 0);
  s.close();
  assert.equal(s.open, false);
  assert.equal(s.status(), '无匹配');
});

test('result grouping keeps terminal identity, exited state and preview-only matches', () => {
  const payload = {
    truncated: true,
    terminals: [
      { id: 't1', title: 'alpha', alive: true, matches: [
        { line: 0, text: 'alpha panic', ranges: [[6, 11]], match: 'panic', occurrence: 0 },
        { line: 4, text: 'again panic', ranges: [[6, 11]], match: 'panic', occurrence: 1 },
      ] },
      { id: 't2', title: 'old', cwd: '/tmp/x', alive: false, exitCode: 1, matches: [
        { line: 2, text: 'TUI panic', ranges: [[4, 9]], match: 'panic', alt: true, occurrence: 0 },
      ] },
      { id: 't3', title: 'none', alive: true, matches: [] },
    ],
  };
  const groups = groupResults(payload);
  assert.equal(groups.length, 2);
  assert.equal(groups[0].id, 't1');
  assert.equal(groups[0].matchCount, 2);
  assert.equal(groups[0].alive, true);
  assert.equal(groups[0].matches[0].lineLabel, '第 1 行');
  assert.equal(groups[0].previewOnly, false);
  assert.equal(groups[1].alive, false);
  assert.equal(groups[1].exitCode, 1);
  assert.equal(groups[1].title, 'old');
  assert.equal(groups[1].previewOnly, true);
  assert.equal(groups[1].matches[0].previewOnly, true);
  assert.deepEqual(groupResults({}), []);
});

// FT10-01: an all-workspace answer keeps the daemon's order (current first)
// and groups each workspace's terminals under it.
test('all-workspace results group terminals under their workspace in answer order', () => {
  const groups = groupResults({ terminals: [
    { id: 't1', ws: 'w2', title: 'a', matches: [{ line: 0, text: 'x' }] },
    { id: 't2', ws: 'w2', title: 'b', matches: [{ line: 0, text: 'x' }] },
    { id: 't3', ws: 'w1', title: 'c', matches: [{ line: 0, text: 'x' }] },
    { id: 't4', ws: 'gone', title: 'd', matches: [{ line: 0, text: 'x' }] },
  ] });
  const ws = groupByWorkspace(groups, [{ id: 'w1', name: '甲' }, { id: 'w2', name: '乙' }]);
  assert.deepEqual(ws.map((w) => [w.id, w.name, w.groups.map((g) => g.id)]), [
    ['w2', '乙', ['t1', 't2']], ['w1', '甲', ['t3']], ['gone', 'gone', ['t4']],
  ]);
});

test('highlight ranges are rune based (Chinese and emoji)', () => {
  assert.deepEqual(splitHighlights('中文panic结束', [[2, 7]]), [
    { text: '中文', hit: false }, { text: 'panic', hit: true }, { text: '结束', hit: false },
  ]);
  assert.deepEqual(splitHighlights('a😀b', [[1, 2]]), [
    { text: 'a', hit: false }, { text: '😀', hit: true }, { text: 'b', hit: false },
  ]);
  // Overlapping or out-of-range spans never duplicate or crash.
  assert.deepEqual(splitHighlights('abcdef', [[2, 4], [3, 9], [-1, 1]]), [
    { text: 'a', hit: true }, { text: 'b', hit: false }, { text: 'cd', hit: true }, { text: 'ef', hit: true },
  ]);
  assert.deepEqual(splitHighlights('', []), []);
});

test('literal and regex matchers, case and invalid regex', () => {
  const lit = makeMatcher('panic');
  assert.deepEqual(lit('a panic and panic'), [[2, 7], [12, 17]]);
  assert.deepEqual(makeMatcher('PANIC', { caseSensitive: true })('panic Panic'), []);
  assert.deepEqual(makeMatcher('panic')('PANIC panic'), [[0, 5], [6, 11]]);
  const re = makeMatcher('p\\w+', { regex: true });
  assert.deepEqual(re('panic p2'), [[0, 5], [6, 8]]);
  assert.equal(makeMatcher('([', { regex: true }), null);
  assert.deepEqual(makeMatcher('')('anything'), []);
});

function fakeTerm(lines, { cols = 80, rows = 24, wrapped = [] } = {}) {
  const buf = {
    length: lines.length, baseY: Math.max(0, lines.length - rows), viewportY: 0,
    getLine(y) {
      if (y < 0 || y >= lines.length) return null;
      // A line is a string (one cell per UTF-16 unit) or an array of cells,
      // each a string or [chars, width] (width 0 is a wide char's tail).
      const text = lines[y];
      return {
        isWrapped: wrapped.includes(y),
        translateToString(trimRight = false, start = 0, end = cols) {
          let out = '';
          for (let x = start; x < end; x++) {
            const cell = this.getCell(x);
            if (cell.getWidth()) out += cell.getChars() || ' ';
          }
          return trimRight ? out.trimEnd() : out;
        },
        getCell(x) {
          if (x >= text.length) return { getWidth: () => 1, getChars: () => '', getCode: () => 0 };
          const [chars, width] = Array.isArray(text[x]) ? text[x] : [text[x], 1];
          return { getWidth: () => width, getChars: () => chars, getCode: () => chars.codePointAt(0) || 0 };
        },
      };
    },
  };
  return { cols, rows, buffer: { active: buf }, scrollLines(n) { this.scrolled = n; } };
}

test('xterm buffer lookup returns cell positions and supports wrapped lines', () => {
  const term = fakeTerm(['one panic', 'middle', 'panic again'], { cols: 20, rows: 2 });
  const list = findBufferMatches(term, makeMatcher('panic'));
  assert.equal(list.length, 2);
  assert.deepEqual({ row: list[0].row, x: list[0].x, size: list[0].size }, { row: 0, x: 4, size: 5 });
  assert.deepEqual({ row: list[1].row, x: list[1].x, size: list[1].size }, { row: 2, x: 0, size: 5 });

  const wrapped = fakeTerm(['abc', 'panicdef'], { cols: 10, wrapped: [1] });
  const joined = findBufferMatches(wrapped, makeMatcher('panic'));
  assert.equal(joined.length, 1);
  assert.equal(joined[0].row, 1);
  assert.equal(joined[0].x, 0);
  assert.equal(joined[0].size, 5);
});

// UN-L:terminal_search: the daemon matches its replay as one text, so a
// match may cross a hard line break and its ordinal counts such matches.
test('xterm buffer lookup matches across hard line breaks like the daemon', () => {
  const term = fakeTerm(['build FAIL   ', 'TestStyleMerge', '', 'FAIL again'], { cols: 20 });
  const list = findBufferMatches(term, makeMatcher('FAIL\\nTest|FAIL', { regex: true }));
  assert.deepEqual(list.map((m) => [m.row, m.x, m.size, m.lineText]), [
    [0, 6, 20 + 4 - 6, 'build FAIL'],  // trailing blanks are not text; ends after "Test" on row 1
    [3, 0, 4, 'FAIL again'],
  ]);
  // A match that starts on the break keeps the daemon's context line.
  const [atBreak] = findBufferMatches(term, makeMatcher('\\nTest', { regex: true }));
  assert.deepEqual([atBreak.row, atBreak.x, atBreak.size, atBreak.lineText], [1, 0, 4, 'build FAIL']);
});

test('xterm buffer lookup maps UTF-16 indices to cells for astral and wide characters', () => {
  const term = fakeTerm([[['😀', 2], ['', 0], '中', 'p', 'a', 'n', 'i', 'c']], { cols: 10 });
  const [m] = findBufferMatches(term, makeMatcher('panic'));
  assert.deepEqual([m.row, m.x, m.size], [0, 3, 5]);
});

test('picking a buffer occurrence prefers the reported context, then the ordinal', () => {
  const list = [
    { row: 1, x: 0, size: 5, lineText: 'panic first' },
    { row: 5, x: 0, size: 5, lineText: 'panic second' },
  ];
  assert.equal(pickBufferMatch(list, { occurrence: 1, text: 'panic first' }).row, 1);
  assert.equal(pickBufferMatch(list, { occurrence: 1, text: 'gone' }).row, 5);
  assert.equal(pickBufferMatch(list, { occurrence: 9, text: 'gone' }).row, 1);
  assert.equal(pickBufferMatch([], {}), null);
  // Repeated identical lines: the one nearest the reported ordinal.
  const same = [1, 3, 5].map((row) => ({ row, x: 0, size: 4, lineText: 'FAIL x' }));
  assert.equal(pickBufferMatch(same, { occurrence: 2, text: 'FAIL x' }).row, 5);
});

test('scroll only when the row is outside the viewport', () => {
  const term = fakeTerm(['a', 'b', 'c'], { rows: 2 });
  assert.equal(scrollToRow(term, 1), true);
  assert.equal(term.scrolled, undefined);
  scrollToRow(term, 3);
  assert.equal(term.scrolled, 2);
});

// FT60-05: xterm's search addon stops counting at its highlight limit and
// reports index -1 for a match past it.
test('search count at the addon limit says 「+」, and an index past it is unknown', async () => {
  const { HIGHLIGHT_LIMIT } = await import('../../js/termsrch-model.js');
  assert.equal(HIGHLIGHT_LIMIT, 1000);
  const s = new SearchBarState().show();
  s.setQuery('style_id');
  s.setResults(0, HIGHLIGHT_LIMIT);
  assert.equal(s.status(), '1/1000+');
  s.setResults(-1, HIGHLIGHT_LIMIT);
  assert.equal(s.status(), '?/1000+', 'not clamped to 1');
  assert.equal(s.index, -1);
  s.setResults(-1, 3);
  assert.equal(s.status(), '?/3');
  s.setResults(998, 999);
  assert.equal(s.status(), '999/999', 'under the limit: exact');
});

// FT168-01: the daemon lists every terminal with a hit; a group that shows
// fewer than it has says so and can be expanded. An older ptyd sends no
// totals and no terminalsMatched: the old wording stays.
test('group counts and the header follow the daemon totals, old answers keep the old wording', () => {
  const m = (line) => ({ line, text: 'x' });
  const fresh = { terminalsMatched: 2, terminals: [
    { id: 'a', total: 60, truncated: true, matches: [m(0), m(1), m(2)] },
    { id: 'b', total: 1, matches: [m(4)] },
  ] };
  const [a, b] = groupResults(fresh);
  assert.deepEqual([a.countLabel, a.more, b.countLabel, b.more], ['共 60 处 · 显示 3', true, '1', false]);
  assert.equal(countSummary(fresh, groupResults(fresh)), '2 个终端命中');
  const old = { truncated: true, terminals: [{ id: 'a', truncated: true, matches: [m(0), m(1)] }] };
  const [o] = groupResults(old);
  assert.deepEqual([o.countLabel, o.more], ['2+', false]);
  assert.equal(countSummary(old, groupResults(old)), '2 条');
  assert.equal(countSummary({ terminals: [] }, []), '无匹配');
});

// FT171-01: results as text for the clipboard or an Agent: the query, then
// per terminal 「标题 · cwd」 and 「第 N 行：文本」, with what was left out.
test('results text groups lines under their terminal and says what is not listed', () => {
  const groups = groupResults({ terminalsMatched: 2, terminals: [
    { id: 'a', ws: 'w1', title: 'worker-1', cwd: '/r/one', total: 5, truncated: true, matches: [
      { line: 9, text: '--- FAIL: TestA (0.01s)' }, { line: 20, text: '--- FAIL: TestB' }] },
    { id: 'b', ws: 'w2', title: 'worker-2', cwd: '/r/two', alive: false, total: 1, matches: [{ line: 0, text: '--- FAIL: TestC' }] },
  ] });
  assert.equal(resultsText({ query: '--- FAIL', regex: false, groups }), [
    '终端搜索「--- FAIL」：2 个终端命中，列出 3 处',
    '',
    'worker-1 · /r/one',
    '第 10 行：--- FAIL: TestA (0.01s)',
    '第 21 行：--- FAIL: TestB',
    '……另有 3 处未列出',
    '',
    'worker-2 · /r/two（已退出）',
    '第 1 行：--- FAIL: TestC',
  ].join('\n'));
  // All workspaces: the workspace is part of the source; options are named.
  const text = resultsText({ query: 'FAIL\\s', regex: true, caseSensitive: true, groups, scope: 'all', workspaces: [{ id: 'w1', name: '甲' }, { id: 'w2', name: '乙' }] });
  assert.match(text, /^终端搜索「FAIL\\s」（正则 · 区分大小写）/);
  assert.match(text, /\nworker-1 · \/r\/one · 工作区 甲\n/);
  assert.match(text, /\nworker-2 · \/r\/two · 工作区 乙（已退出）\n/);
});

// FT10-02 「Agent 对话（更早）」: only sessions a live Agent runs, named as the
// page names the Agent; a failed search names what is missing.
test('conversation groups come from live sessions with matches', () => {
  const m = { role: 'assistant', snippet: '结论', ranges: [[0, 2]], prompt: 'u1' };
  const res = { sessions: [
    { engine: 'claude', id: 's1', title: '会话一', run: 'r1', terminal: 't1', runWs: 'w1', matches: [m] },
    { engine: 'claude', id: 's2', title: '会话二', run: 'r2', terminal: 't2', runWs: 'w2', matches: [m] },
    { engine: 'codex', id: 's3', title: '没在运行', matches: [m] },
    { engine: 'codex', id: 's4', title: '没有匹配', run: 'r4', matches: [] },
  ] };
  const groups = convoGroups(res, (run) => (run === 'r1' ? '修复限流' : ''));
  assert.deepEqual(groups.map((g) => [g.run, g.terminal, g.ws, g.title, g.matches.length]), [['r1', 't1', 'w1', '修复限流', 1], ['r2', 't2', 'w2', '会话二', 1]]);
  assert.deepEqual(convoGroups(null), []);
  assert.equal(convoNotice(null), null);
  assert.match(convoNotice({ body: { dependency: 'rg', installation: { managed: false } } }).text, /~\/\.local\/bin\/rg/);
  assert.deepEqual([convoNotice({ body: { dependency: 'rg' } }), convoNotice({ status: 429 })].map((n) => [/ripgrep|过多/.test(n.text), n.error]), [[true, false], [true, false]]);
  assert.deepEqual(convoNotice({ message: 'boom' }), { text: 'Agent 对话搜索失败：boom', error: true });
});
