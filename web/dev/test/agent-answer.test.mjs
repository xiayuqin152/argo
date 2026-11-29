// 本轮回答 (FT2-01) pure rules.
import test from 'node:test';
import assert from 'node:assert/strict';
import { answerable, pathSegments, processSummary, answerTables, conclusionsMarkdown, conclusionClock, conclusionPreview, turnCache, locateHit } from '../../js/agent-answer-model.js';
import { tableTSV } from '../../js/table-model.js';

test('only Claude and Codex runs have a transcript to read the answer from', () => {
  for (const [card, want] of [[{ run: 'r', engine: 'claude' }, true], [{ run: 'r', engine: 'codex' }, true], [{ run: 'r', engine: 'other' }, false], [{ engine: 'claude' }, false], [null, false]]) {
    assert.equal(answerable(card), want, JSON.stringify(card));
  }
});

test('answer text keeps every character; candidates are the terminal link tokens, resolved against the Agent cwd', () => {
  // Candidates only: the layer links the ones that exist (pathRoute).
  const text = '根因见 `rate.go:42:7`，报告在 /tmp/x/报告.html。版本 1.5';
  const segs = pathSegments(text, '/repo', '/home/u');
  assert.equal(segs.map((s) => s.text).join(''), text);
  assert.deepEqual(segs.filter((s) => s.abs).map((s) => [s.abs, s.line, s.col]), [['/repo/rate.go', 42, 7], ['/tmp/x/报告.html', 0, 0]]);
  assert.equal(pathSegments('改了 src/a.go', '', '/home/u').find((s) => s.text === 'src/a.go').abs, null, 'no cwd: nothing to resolve against');
});

test('the turn before the answer folds into one line', () => {
  assert.equal(processSummary([{ type: 'message' }, { type: 'steps', steps: [{}, {}] }, { type: 'steps', steps: [{}] }]), '过程 · 1 条消息 · 3 个工具调用');
  assert.equal(processSummary([{ type: 'steps', steps: [{}] }]), '过程 · 1 个工具调用');
});

// FT41-01: tables in the answer.
test('answer tables keep their Markdown source; a table in a code fence is code', () => {
  const md = ['结论如下', '', '| 组 | CTR | 收入 |', '|---|---:|---|', '| **A** | 1,234.5 | `+3.2%` |', '| B\\|C | -0.5 | — |', '', '```', '| 不是 | 表 |', '|---|---|', '```'].join('\n');
  const tables = answerTables(md);
  assert.equal(tables.length, 1);
  assert.equal(tables[0].source, md.split('\n').slice(2, 6).join('\n'));
  assert.equal(tableTSV(tables[0]), '组\tCTR\t收入\nA\t1,234.5\t+3.2%\nB|C\t-0.5\t—', 'formatting dropped, the escaped pipe kept');
});

// FT93-01: 「复制全部」 of the conclusions.
test('copy all is one list item per conclusion; a multi-line answer stays inside its item', () => {
  const md = conclusionsMarkdown([
    { turn: 3, question: '253 会不会\n关不掉', text: '不会。' },
    { turn: 5, question: '', text: '会，两种情况：\r\n\n- 1 出 N\n- 出俩 179 *?[\n\n```\nrg 179\n```' },
  ]);
  assert.equal(md, [
    '- 问：253 会不会 关不掉', '  答：不会。',
    '- 问：第 5 轮', '  答：会，两种情况：', '', '  - 1 出 N', '  - 出俩 179 *?[', '', '  ```', '  rg 179', '  ```',
  ].join('\n'));
});

test('a conclusion shows its clock today and its date on other days', () => {
  const now = new Date(2026, 10, 6, 15, 0);
  assert.equal(conclusionClock(new Date(2026, 10, 6, 9, 5).toISOString(), now), '09:05');
  assert.equal(conclusionClock(new Date(2026, 10, 5, 23, 59).toISOString(), now), '昨天 23:59');
  assert.equal(conclusionClock(new Date(2026, 10, 4, 8, 0).toISOString(), now), '11 月 4 日 08:00');
  assert.equal(conclusionClock('', now), '');
});

test('a conclusion row previews its answer as plain words', () => {
  assert.equal(conclusionPreview('# 结论\n\nClaude 根因是 **限流**，见 `rate.go:42`\n- 1 出 N\n> 引用'), '结论 Claude 根因是 限流，见 rate.go:42 1 出 N 引用');
});

// BG125-01: the layer keeps earlier turns it fetched, never the latest one
// (still growing, and the only one that learns about new turns); a failed
// fetch is not kept either.
test('the turn cache refetches the latest turn and failures, keeps earlier turns', async () => {
  const calls = [];
  let turns = 2, fail = false;
  const get = turnCache(async (n) => {
    assert.ok(Number.isInteger(n) && n >= 1, `turn ${n}`);
    calls.push(n);
    if (fail) throw new Error('网络');
    return { view: { turn: n, turns, text: `第 ${n} 轮 · ${calls.length}` } };
  }, (v) => v.view.turn >= v.view.turns);
  assert.equal((await get(1)).view.text, '第 1 轮 · 1');
  assert.equal((await get(1)).view.text, '第 1 轮 · 1', 'an earlier turn is fetched once');
  await get(2);
  turns = 3; // a new prompt arrived
  const again = await get(2);
  assert.equal(again.view.turns, 3, 'the latest turn is read again and sees the new turn');
  fail = true;
  await assert.rejects(get(3));
  fail = false;
  assert.equal((await get(3)).view.turn, 3, 'a failed fetch is retried');
  assert.deepEqual(calls, [1, 2, 2, 3, 3]);
});

// FT10-02: the part of a turn a session-search snippet came from. Snippets
// are the message's first hit, control characters as spaces, "…" at cuts.
test('a search hit is located in the prompt, a process message or the answer of its turn', () => {
  const view = {
    prompt: { text: '查一下 429\n顺便看日志' },
    process: [{ type: 'message', role: 'assistant', text: '我先看看日志' }, { type: 'steps', steps: [] }, { type: 'message', role: 'user', text: '日志在 /var/log' }],
    text: '# 结论\n根因是限流，日志里有 429，日志在 /var/log 下',
  };
  const hit = (role, snippet, term) => {
    const chars = Array.from(snippet), at = snippet.indexOf(term);
    const start = Array.from(snippet.slice(0, at)).length;
    return { role, snippet, ranges: [[start, start + Array.from(term).length]] };
  };
  for (const [name, match, opts, want] of [
    ['user hit in the prompt (newline as space)', hit('user', '查一下 429 顺便看日志', '日志'), {}, { where: 'prompt', index: -1, term: '日志' }],
    ['user hit typed during the turn', hit('user', '日志在 /var/log', '日志'), {}, { where: 'process', index: 2, term: '日志' }],
    ['assistant hit between tool calls', hit('assistant', '…先看看日志', '日志'), {}, { where: 'process', index: 0, term: '日志' }],
    ['assistant hit in the answer, cut at both ends', hit('assistant', '…是限流，日志里…', '日志'), {}, { where: 'answer', index: -1, term: '日志' }],
    ['an Agent hit is never matched to a user message', hit('assistant', '…日志在 /var/log…', '日志'), {}, { where: 'answer', index: -1, term: '日志' }],
    ['clipped copy: found by the hit text', hit('assistant', '…不在层里的上下文 限流…', '限流'), {}, { where: 'answer', index: -1, term: '限流' }],
    ['not in this turn', hit('assistant', '别的话', '别的'), {}, null],
  ]) assert.deepEqual(locateHit(view, match, opts), want, name);
  const upper = { prompt: null, process: [], text: 'Root cause' };
  const m = { role: 'assistant', snippet: '…ROOT CAUSE…', ranges: [[1, 5]] };
  assert.deepEqual(locateHit(upper, m), { where: 'answer', index: -1, term: 'ROOT' }, 'folded unless case-sensitive');
  assert.equal(locateHit(upper, m, { caseSensitive: true }), null);
  assert.equal(locateHit(view, { role: 'user', snippet: 'x', ranges: [] }), null, 'no range: nothing to find');
});
