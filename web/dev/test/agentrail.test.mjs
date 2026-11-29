// node --test web/dev/test/ — Agent user-message rail helpers.
// Native user-turn de-duplication, compact window and trusted mark matching.
// The rail DOM, xterm markers and real buffer scrolling are covered by
// e2e-agent-rail.mjs against the real page renderer.
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  MAX_TICKS, normalizeUserTurns, compactWindow, previewText,
  matchText, matchKey, logicalLines, matchRows, locateTurns, makeTurnIndex, locateTurnRow, MATCH_PREFIX,
  autoLabel, autoRecords, stepTurn, readHintRow,
} from '../../js/agentrail-model.js';

const turn = (nativeId, text) => ({ nativeId, text, at: '' });

// A minimal xterm buffer: `rows` are strings; a row prefixed with '~' is a
// soft-wrap continuation of the row above (as xterm's isWrapped reports).
function fakeBuffer(rows, { type = 'normal' } = {}) {
  const lines = rows.map((row) => {
    const wrapped = row.startsWith('~');
    const text = wrapped ? row.slice(1) : row;
    return {
      isWrapped: wrapped,
      translateToString: (t = false) => (t ? text.replace(/\s+$/, '') : text),
    };
  });
  return { type, length: lines.length, getLine: (i) => lines[i] };
}

test('normalizeUserTurns deduplicates by stable native id, not by text', () => {
  const list = [
    turn('a', 'hello'),
    turn('a', 'hello'),          // same native message repeated by a snapshot
    turn('b', 'hello'),          // identical text, different native message
    turn('c', 'second'),
    { nativeId: '', text: 'no id' },
    { nativeId: 'd', text: 'no key' },
  ];
  const out = normalizeUserTurns(list);
  assert.deepEqual(out.map((t) => t.nativeId), ['a', 'b', 'c', 'd']);
});

test('normalizeUserTurns accepts an empty list and ignores malformed entries', () => {
  assert.deepEqual(normalizeUserTurns(null), []);
  assert.deepEqual(normalizeUserTurns([null, 7, {}, { nativeId: 1, key: 'x' }]), []);
});

test('compactWindow keeps a bounded window and shows the newest by default', () => {
  assert.deepEqual(compactWindow(0, 8), { start: 0, end: 0 });
  assert.deepEqual(compactWindow(5, 8), { start: 0, end: 5 });
  assert.deepEqual(compactWindow(30, 8), { start: 22, end: 30 });
  assert.deepEqual(compactWindow(30, 8, { start: 0 }), { start: 0, end: 8 });
  assert.deepEqual(compactWindow(30, 8, { start: 99 }), { start: 22, end: 30 });
  assert.deepEqual(compactWindow(30, 8, { focus: 15 }), { start: 11, end: 19 });
});

test('compactWindow never grows past the visible cap or the turn count', () => {
  const win = compactWindow(20, MAX_TICKS);
  assert.equal(win.end - win.start, MAX_TICKS);
  assert.deepEqual(compactWindow(3, MAX_TICKS), { start: 0, end: 3 });
  assert.deepEqual(compactWindow(1, 1), { start: 0, end: 1 });
});

test('previewText collapses native prompt whitespace and bounds long text', () => {
  assert.equal(previewText('  one\n\n two\tthree  '), 'one two three');
  assert.equal(previewText('abcdef', 5), 'abcd…');
  assert.equal(previewText(''), '');
});

test('matchText folds CJK width and drops whitespace/zero-width characters', () => {
  assert.equal(matchText('  你好， 世界  '), '你好,世界');
  assert.equal(matchText('ＡＢＣ１２３'), 'ABC123');
  assert.equal(matchText('ra​s‍om'), 'rasom');
  assert.equal(matchText('\u0000hello\u001b[31m'), 'hello[31m');
});

test('matchKey keeps about forty normalized code points', () => {
  assert.equal(matchKey('前'.repeat(60)).length, MATCH_PREFIX);
  assert.equal(matchKey('ab cd', 4), 'abcd');
  assert.equal(matchKey('   '), '');
});

test('logicalLines joins only isWrapped rows and reads the normal buffer', () => {
  const buf = fakeBuffer(['header', '> first half', '~second half', 'next']);
  assert.deepEqual(logicalLines(buf).map((l) => [l.row, l.text]), [
    [0, 'header'], [1, '> first halfsecond half'], [3, 'next'],
  ]);
  assert.deepEqual(logicalLines(fakeBuffer(['alt'], { type: 'alternate' })), []);
});

test('logicalLines never scans past maxLines and skips a partial continuation', () => {
  const rows = Array.from({ length: 20 }, (_, i) => `line-${i}`);
  rows[10] = '~continued';
  const out = logicalLines(fakeBuffer(rows), { maxLines: 10 });
  assert.equal(out[0].row, 11);
  assert.equal(out.length, 9);
  assert.ok(out.every((l) => l.row >= 11));
});

test('matchRows only accepts user-message lines, never assistant output', () => {
  const lines = logicalLines(fakeBuffer(['> 你好世界 hello', 'AI 你好世界 hello', 'plain']));
  assert.deepEqual(matchRows(lines, matchKey('你好世界 hello')), [0]);
  assert.deepEqual(matchRows(lines, matchKey('missing')), []);
});

test('a short prompt binds to its prompt line even when the reply repeats it', () => {
  const lines = logicalLines(fakeBuffer(['> 继续', '我继续处理', '处理完成']));
  assert.deepEqual(matchRows(lines, matchKey('继续')), [0]);
  const rows = locateTurns([turn('short', '继续')], lines);
  assert.equal(rows.get('short'), 0, 'the user-message line, not the assistant line below it');
});

test('Codex `›` and Claude `❯` prompt glyphs are accepted', () => {
  const lines = logicalLines(fakeBuffer(['› 继续', '我继续处理', '❯ 继续', 'done']));
  assert.deepEqual(matchRows(lines, matchKey('继续')), [0, 2]);
});

test('a short key must equal the line; only a 40-character key is a prefix', () => {
  const lines = logicalLines(fakeBuffer(['继续', '> xx继续', '> 继续处理', '❯继续']));
  assert.deepEqual(matchRows(lines, matchKey('继续')), [3], 'short key does not match a longer line');
  const forty = 'x'.repeat(MATCH_PREFIX);
  const prefix = logicalLines(fakeBuffer(['> ' + forty + 'tail', '> ' + 'x'.repeat(MATCH_PREFIX - 1) + 'tail']));
  assert.deepEqual(matchRows(prefix, matchKey(forty)), [0], 'exactly 40 characters use prefix matching');
  assert.deepEqual(matchRows(prefix, matchKey('x'.repeat(MATCH_PREFIX - 1))), [], '39 characters must match exactly');
});

test('one logical line contributes at most one hit', () => {
  const key = 'x'.repeat(MATCH_PREFIX);
  const lines = logicalLines(fakeBuffer(['> ' + key + key, 'reply']));
  assert.deepEqual(matchRows(lines, key), [0]);
});

test('prompt glyph must be at the line start with at most one leading space', () => {
  const lines = logicalLines(fakeBuffer(['> 继续', ' > 继续', '  > 继续', '\t> 继续', '  > 引用']));
  assert.deepEqual(matchRows(lines, matchKey('继续')), [0, 1]);
});

test('scenario A: short keys never steal another longer user message', () => {
  const turns = [turn('a', '继续'), turn('b', '继续做下一个'), turn('c', '继续')];
  const lines = logicalLines(fakeBuffer(['❯ 继续', 'reply', '❯ 继续做下一个', 'reply', '❯ 继续']));
  const rows = locateTurns(turns, lines);
  assert.deepEqual(rows.get('a'), 0);
  assert.deepEqual(rows.get('b'), 2);
  assert.deepEqual(rows.get('c'), 4);
});

test('scenario B: a trimmed shorter message does not bind to a longer one', () => {
  const lines = logicalLines(fakeBuffer(['❯ 继续做下一个', 'reply', '❯ 继续']));
  assert.deepEqual(matchRows(lines, matchKey('继续')), [2]);
});

test('scenario C: the composer draft line under the cursor is not a candidate', () => {
  const turns = [turn('a', '继续'), turn('b', '继续做下一个任务')];
  const lines = logicalLines(fakeBuffer([
    '❯ 继续', 'reply A',
    '❯ 继续做下一个任务', 'reply B',
    '❯ 继续做下一个任务',
  ]));
  const withCursor = locateTurns(turns, lines, { cursorRow: 4 });
  assert.equal(withCursor.get('a'), 0);
  assert.equal(withCursor.get('b'), 2, 'the transcript row, not the identical draft row at the cursor');
  assert.deepEqual(matchRows(lines, matchKey('继续做下一个任务'), { cursorRow: 4 }), [2]);
});

test('F2: a pre-wrapped prompt joins its indented continuation rows', () => {
  const lines = logicalLines(fakeBuffer(['❯ 中文长消息第一', '  行接续内容', 'assistant reply']));
  assert.deepEqual(matchRows(lines, matchKey('中文长消息第一行接续内容')), [0]);
  assert.equal(locateTurns([turn('cjk', '中文长消息第一行接续内容')], lines).get('cjk'), 0);
});

test('F2: odd widths, a one-column right margin, English words and emoji all match', () => {
  const samples = [
    ['❯ 中文消息', '  继续写满这一行'],                                  // pure Chinese, odd width / right margin
    ['❯ Please refactor the long', '  message into smaller parts'],      // English word wrapping
    ['❯ 😀😀😀😀😀', '  你好😀😀😀'],                                   // wide emoji at the break
  ];
  for (const rows of samples) {
    const lines = logicalLines(fakeBuffer([...rows, 'assistant reply']));
    const text = rows.map((row) => row.replace(/^[❯›]\s?|^\s+/u, '')).join('');
    assert.deepEqual(matchRows(lines, matchKey(text)), [0], JSON.stringify(rows));
  }
});

test('F2: an old pre-wrap still matches after the pane width changed', () => {
  const lines = logicalLines(fakeBuffer(['❯ 中文长消息第一', '  行接续内容', 'assistant reply']));
  const key = matchKey('中文长消息第一行接续内容');
  // The model no longer takes the pane width: old hard wraps keep matching
  // whether the caller's current pane is narrower or wider.
  assert.deepEqual(matchRows(lines, key, { cols: 40 }), [0]);
  assert.deepEqual(matchRows(lines, key, { cols: 120 }), [0]);
});

test('F2: the wrap chain stops once the boundary is no longer a key prefix', () => {
  const lines = logicalLines(fakeBuffer([
    '❯ 第一行很',      // proper prefix of the wrapped first hard line
    '  长的消息',       // completes the first hard line: exact hit
    '  第二行内容',     // the message's second hard line, also indented
    'ASSIST-MULTI',
  ]));
  const text = '第一行很长的消息\n第二行内容';
  assert.deepEqual(matchRows(lines, matchKey(text)), [0]);
  assert.equal(locateTurns([turn('multi', text)], lines).get('multi'), 0,
    'the second hard line must not be appended to the first one');
});

test('R6: a composer draft is excluded with status lines below it', () => {
  const turns = [turn('a', '继续'), turn('b', '好的')];
  const lines = logicalLines(fakeBuffer([
    '❯ 继续', 'reply A',
    '❯ 好的', 'reply B',
    '❯ 继续',                 // composer draft; cursor sits here
    '? for shortcuts',        // Claude footer
    'permission mode',        // another status row
  ]));
  const rows = locateTurns(turns, lines, { cursorRow: 4 });
  assert.equal(rows.get('a'), 0, 'the transcript row, not the draft three rows above the bottom');
  assert.equal(rows.get('b'), 2);
  assert.deepEqual(matchRows(lines, matchKey('继续'), { cursorRow: 4 }), [0]);
});

test('R-N2: excluding a multi-line composer draft covers its prompt row too', () => {
  const turns = [turn('m', 'Please refactor the long prompt')];
  const lines = logicalLines(fakeBuffer([
    '❯ Please refactor the long prompt', 'reply',
    'filler', 'filler',
    '› Please refactor the long prompt',
    '   and keep the tests',   // cursor here
    '? for shortcuts',         // footer below the cursor block
  ]));
  const rows = locateTurns(turns, lines, { cursorRow: 5 });
  assert.equal(rows.get('m'), 0, 'the transcript row, not the first row of the multi-line draft');
});

test('F-R1: a self-contained line outranks another message\'s wrap chain', () => {
  const turns = [turn('B', 'abcdef'), turn('A', 'abc\ndef')];
  const lines = logicalLines(fakeBuffer([
    '❯ abcdef',        // B's own single line
    '● ok',
    '❯ abc',           // A's first line
    '  def',           // A's continuation completes B's key
    '● ok',
  ]));
  const rows = locateTurns(turns, lines);
  assert.equal(rows.get('B'), 0, 'B uses its own line, not A\'s abc + def chain');
  assert.equal(rows.get('A'), 2);
});

test('F-R2: a cursor on the footer does not exclude a real message above', () => {
  const lines = logicalLines(fakeBuffer([
    '❯ 继续', '● ok', '',
    '❯ 好的', '● ok', '',
    '? for shortcuts',
  ]));
  const turns = [turn('a', '继续'), turn('b', '好的')];
  const footer = locateTurns(turns, lines, { cursorRow: 6 });
  assert.equal(footer.get('a'), 0);
  assert.equal(footer.get('b'), 3);
  const blank = locateTurns(turns, lines, { cursorRow: 5 });
  assert.equal(blank.get('a'), 0, 'a cursor on an empty row excludes nothing');
  assert.equal(blank.get('b'), 3);
});

test('F-R2: the upward walk stops at the draft prompt and leaves earlier messages', () => {
  const lines = logicalLines(fakeBuffer([
    '❯ 继续',                     // older real message
    '● ok',
    '› 继续做下一个任务',          // draft prompt
    '   and keep the tests',      // cursor row
    '? for shortcuts',
  ]));
  const rows = locateTurns([turn('a', '继续')], lines, { cursorRow: 3 });
  assert.equal(rows.get('a'), 0, 'the exclusion block stops at the draft prompt');
});

test('matchKey uses only the first non-empty line of a multi-line prompt', () => {
  assert.equal(matchKey('\n  \n修复这个\n<贴的一大段日志>\n更多日志'), matchKey('修复这个'));
  assert.equal(matchKey('修复这个\n日志', 4), '修复这个');
});

test('locateTurns finds a multi-line prompt by its first rendered line', () => {
  const lines = logicalLines(fakeBuffer(['> 修复这个', 'LOGDATA 第二行日志', 'ASSIST-MULTI', 'next']));
  const rows = locateTurns([turn('multi', '修复这个\nLOGDATA 第二行日志\n<贴的一大段日志>')], lines);
  assert.equal(rows.get('multi'), 0);
});

test('locateTurns binds identical prompts from the bottom while native ids stay distinct', () => {
  const turns = [turn('dup-1', 'duplicate prompt'), turn('other', 'another'), turn('dup-2', 'duplicate prompt')];
  const lines = logicalLines(fakeBuffer([
    '> duplicate prompt', 'reply one',
    '> another',
    '> duplicate prompt', 'reply two',
  ]));
  const rows = locateTurns(turns, lines);
  assert.equal(rows.get('dup-1'), 0);
  assert.equal(rows.get('dup-2'), 3);
  assert.equal(rows.get('other'), 2);
});

test('locateTurns leaves a trimmed older turn unlocated instead of guessing', () => {
  const turns = [turn('old', 'same words'), turn('new', 'same words')];
  const lines = logicalLines(fakeBuffer(['> same words', 'reply']));
  const rows = locateTurns(turns, lines);
  assert.equal(rows.has('old'), false);
  assert.equal(rows.get('new'), 0);
});

test('locateTurns tolerates a TUI prefix and a truncating render', () => {
  const long = 'mixed 中文 and English '.repeat(6).trim();
  const lines = logicalLines(fakeBuffer(['› ' + long.slice(0, 60) + '…']));
  const rows = locateTurns([turn('t', long)], lines);
  assert.equal(rows.get('t'), 0);
});

test('locateTurns binds the newest turns when only some same-text matches remain', () => {
  const turns = [turn('d1', 'same prompt'), turn('d2', 'same prompt'), turn('d3', 'same prompt')];
  const lines = logicalLines(fakeBuffer(['> same prompt', 'reply one', 'filler', '> same prompt', 'reply two']));
  const rows = locateTurns(turns, lines);
  assert.equal(rows.has('d1'), false);
  assert.equal(rows.get('d2'), 0);
  assert.equal(rows.get('d3'), 3);
});

// ---- W4: a hover locates one turn, not the whole rail ---------------------

// A buffer of about `totalLines` rows holding `count` user messages: the
// message count changes while the scrollback size stays roughly constant, so
// the test measures the cost of the rail size, not of the buffer size.
const scaled = (count, totalLines = 5000) => {
  const rows = [];
  const turns = [];
  const stride = Math.max(1, Math.floor(totalLines / count));
  for (let i = 0; i < count; i++) {
    const text = `用户消息 ${i}：请继续处理这个任务`;
    rows.push('> ' + text);
    turns.push(turn('t' + i, text));
    for (let j = 1; j < stride; j++) rows.push(`assistant output ${i}.${j}`);
  }
  return { turns, lines: logicalLines(fakeBuffer(rows)) };
};

test('locateTurnRow agrees with locateTurns for every turn, including duplicates', () => {
  const { turns, lines } = scaled(60);
  // Same text on three rail entries, as a repeated prompt.
  turns.push(turn('dup-a', '重复的提示'), turn('filler', '另一个提示'), turn('dup-b', '重复的提示'));
  lines.push(...logicalLines(fakeBuffer(['> 重复的提示', 'reply', '> 另一个提示', '> 重复的提示'])));
  const index = makeTurnIndex(turns);
  const all = locateTurns(turns, lines);
  turns.forEach((t, i) => {
    assert.equal(
      locateTurnRow(turns, lines, i, { turnIndex: index }),
      all.get(t.nativeId) ?? null,
      `turn ${i} (${t.nativeId})`,
    );
  });
});

test('a hover scan stays flat as the message count grows; a full scan does not', (t) => {
  const time = (fn, runs = 5) => {
    let best = Infinity;
    for (let i = 0; i < runs; i++) {
      const t0 = process.hrtime.bigint();
      fn();
      best = Math.min(best, Number(process.hrtime.bigint() - t0) / 1e6);
    }
    return best;
  };
  const few = scaled(12);
  const many = scaled(556);
  const fewIndex = makeTurnIndex(few.turns);
  const manyIndex = makeTurnIndex(many.turns);
  const last = (x) => x.turns.length - 1;

  const hoverFew = time(() => locateTurnRow(few.turns, few.lines, last(few), { turnIndex: fewIndex }));
  const hoverMany = time(() => locateTurnRow(many.turns, many.lines, last(many), { turnIndex: manyIndex }));
  // Warm the full scan once; it is the cost the hover path used to pay.
  locateTurns(many.turns, many.lines);
  const fullMany = time(() => locateTurns(many.turns, many.lines), 3);

  t.diagnostic(`hover 12=${hoverFew.toFixed(3)}ms 556=${hoverMany.toFixed(3)}ms full 556=${fullMany.toFixed(3)}ms`);
  assert.ok(hoverMany < fullMany / 3, `hover ${hoverMany}ms should be far below full ${fullMany}ms`);
  assert.ok(hoverMany <= Math.max(hoverFew * 3, hoverFew + 5),
    `hover cost must not follow the message count: 12=${hoverFew}ms 556=${hoverMany}ms`);
});

// FT50-01: a turn Argo typed keeps its record fields; a user turn has none.
test('normalizeUserTurns keeps the by:argo record and nothing for user turns', () => {
  const out = normalizeUserTurns([
    { nativeId: 'u1', text: '继续', by: 'argo', reason: 'error_resume', error: 'API Error: 503' },
    { nativeId: 'u2', text: '继续', reason: 'error_resume' },
  ]);
  assert.deepEqual(out[0], { nativeId: 'u1', text: '继续', at: '', by: 'argo', reason: 'error_resume', error: 'API Error: 503' });
  assert.deepEqual(out[1], turn('u2', '继续'));
});

test('autoLabel names why Argo continued', () => {
  for (const [item, want] of [
    [{ reason: 'error_resume', error: 'API Error: 503 Service Unavailable' }, 'Argo 自动续跑 · 因 503'],
    [{ reason: 'error_resume', error: 'stream error at :443 then 529 overloaded' }, 'Argo 自动续跑 · 因 529'],
    [{ reason: 'error_resume', error: 'Overloaded' }, 'Argo 自动续跑 · 因 过载'],
    [{ reason: 'error_resume', error: 'rate limit reached' }, 'Argo 自动续跑 · 因 限流'],
    [{ reason: 'error_resume', error: '' }, 'Argo 自动续跑 · 因上游出错'],
    [{ reason: 'plan_continue' }, 'Argo 自动续跑 · 计划未完成'],
  ]) assert.equal(autoLabel(item), want, JSON.stringify(item));
});

test('autoRecords lists the newest first with day and clock', () => {
  const now = new Date(2026, 10, 6, 9, 0);
  const at = (d, h, m) => new Date(2026, 10, d, h, m).toISOString();
  const out = autoRecords([
    { at: at(4, 2, 15), reason: 'plan_continue' },
    { at: 'bad' },
    { at: at(5, 23, 59), reason: 'error_resume', error: '503' },
    { at: at(6, 2, 7), reason: 'error_resume', error: '429' },
  ], now);
  assert.deepEqual(out.map((r) => [r.when, r.label]), [
    ['02:07', 'Argo 自动续跑 · 因 429'],
    ['昨天 23:59', 'Argo 自动续跑 · 因 503'],
    ['11 月 4 日 02:15', 'Argo 自动续跑 · 计划未完成'],
  ]);
});

test('stepTurn: nearest located turn each way, bottom after the last, honest edges (FT2-04)', () => {
  const rows = [10, null, 30, 50];
  for (const [ref, dir, want] of [
    [60, -1, { index: 3 }], [50, -1, { index: 2 }],
    [30, -1, { index: 0 }],              // the unlocated turn 1 is skipped, not guessed
    [10, -1, { first: true }], [5, -1, { first: true }],
    [10, 1, { index: 2 }], [50, 1, { bottom: true }],
  ]) assert.deepEqual(stepTurn(rows, ref, dir), want, `ref ${ref} dir ${dir}`);
  assert.deepEqual(stepTurn([null, 30], 30, -1), { gone: true }, 'earlier turns trimmed away');
  assert.deepEqual(stepTurn([null, null], 99, -1), { gone: true }, 'nothing located');
  assert.deepEqual(stepTurn([null, null], 0, 1), { bottom: true });
});

test('readHintRow: only the newest turn, only above a viewport still at the bottom (FT2-05)', () => {
  const at = { viewportY: 60, baseY: 60 };
  assert.equal(readHintRow([10, 40], at), 40);
  assert.equal(readHintRow([10, 40], { viewportY: 50, baseY: 60 }), null, 'the user already scrolled');
  assert.equal(readHintRow([10, 60], at), null, 'the round start is on screen');
  assert.equal(readHintRow([10, null], at), null, 'the newest turn is not in the buffer');
  assert.equal(readHintRow([], at), null);
});
