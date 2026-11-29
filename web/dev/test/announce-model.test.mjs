// R-01/R-02 screen-reader announcements. node --test web/dev/test/announce-model.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import { createAnnouncer, CONN_TEXT } from '../../js/announce-model.js';

const agent = (key, state, name = key) => ({ key, name, state });

test('the first observation is a silent baseline', () => {
  const say = createAnnouncer();
  assert.deepEqual(say({ conn: 'down', agents: [agent('a', 'waiting'), agent('b', 'error')] }, 0), []);
  assert.deepEqual(say({ conn: 'down', agents: [agent('a', 'waiting'), agent('b', 'error')] }, 10), []);
});

test('connection changes are spoken; boot from unknown to ok is not', () => {
  const say = createAnnouncer();
  assert.deepEqual(say({ conn: '' }, 0), []);
  assert.deepEqual(say({ conn: 'ok' }, 10), [], 'unknown → ok at boot');
  assert.deepEqual(say({ conn: 'down' }, 20), [CONN_TEXT.down]);
  assert.deepEqual(say({ conn: 'down' }, 30), [], 'same phase (another retry attempt) says nothing');
  assert.deepEqual(say({ conn: 'stopped' }, 40), [CONN_TEXT.stopped]);
  assert.deepEqual(say({ conn: 'ok' }, 50), [CONN_TEXT.ok]);
});

test('正在连接 is never spoken: not at boot, not around a workspace switch (BG102-01)', () => {
  const say = createAnnouncer();
  assert.deepEqual(say({ conn: 'connecting' }, 0), []);
  assert.deepEqual(say({ conn: 'ok' }, 10), [], 'connecting → ok at boot');
  assert.deepEqual(say({ conn: 'connecting' }, 20), []);
  assert.deepEqual(say({ conn: 'ok' }, 30), [], 'ok → connecting → ok');
  assert.deepEqual(say({ conn: 'connecting' }, 40), []);
  assert.deepEqual(say({ conn: 'down' }, 50), [CONN_TEXT.down], 'a real disconnect after it still is');
});

test('an unknown spell keeps the last known phase', () => {
  const say = createAnnouncer();
  say({ conn: 'ok' }, 0);
  assert.deepEqual(say({ conn: '' }, 10), []);
  assert.deepEqual(say({ conn: 'ok' }, 20), [], 'ok → unknown → ok is not a change');
  assert.deepEqual(say({ conn: '' }, 30), []);
  assert.deepEqual(say({ conn: 'down' }, 40), [CONN_TEXT.down], 'ok → unknown → down is');
});

test('a flapping link repeats a sentence at most once per window', () => {
  const say = createAnnouncer({ repeatMs: 5000 });
  say({ conn: 'ok' }, 0);
  assert.deepEqual(say({ conn: 'down' }, 1000), [CONN_TEXT.down]);
  assert.deepEqual(say({ conn: 'ok' }, 1500), [CONN_TEXT.ok]);
  assert.deepEqual(say({ conn: 'down' }, 2000), [], 'down again inside 5 s');
  assert.deepEqual(say({ conn: 'ok' }, 2500), [], 'ok again inside 5 s');
  assert.deepEqual(say({ conn: 'down' }, 6000), [CONN_TEXT.down], 'after the window');
});

test('an Agent entering waiting or error is spoken by name', () => {
  const say = createAnnouncer();
  say({ conn: 'ok', agents: [agent('a', 'working', '修 bug'), agent('b', 'working', 'Codex')] }, 0);
  assert.deepEqual(say({ conn: 'ok', agents: [agent('a', 'waiting', '修 bug'), agent('b', 'error', 'Codex')] }, 10), ['修 bug 等你回答', 'Codex 出错']);
  assert.deepEqual(say({ conn: 'ok', agents: [agent('a', 'waiting', '修 bug'), agent('b', 'error', 'Codex')] }, 20), [], 'no change, no repeat');
  assert.deepEqual(say({ conn: 'ok', agents: [agent('a', 'done', '修 bug'), agent('b', 'working', 'Codex')] }, 30), [], 'done / working are not spoken');
});

test('the same Agent sentence is throttled; a different one is not', () => {
  const say = createAnnouncer({ repeatMs: 5000 });
  say({ agents: [agent('a', 'working')] }, 0);
  assert.deepEqual(say({ agents: [agent('a', 'waiting')] }, 100), ['a 等你回答']);
  say({ agents: [agent('a', 'working')] }, 200);
  assert.deepEqual(say({ agents: [agent('a', 'waiting')] }, 300), [], 'question again inside 5 s');
  assert.deepEqual(say({ agents: [agent('a', 'error')] }, 400), ['a 出错'], 'an error right after is new');
  say({ agents: [agent('a', 'working')] }, 5000);
  assert.deepEqual(say({ agents: [agent('a', 'waiting')] }, 5200), ['a 等你回答'], 'after the window');
});

test('an Agent first seen in waiting is recorded silently (workspace switch)', () => {
  const say = createAnnouncer();
  say({ agents: [agent('a', 'working')] }, 0);
  assert.deepEqual(say({ agents: [agent('a', 'working'), agent('n', 'waiting')] }, 10), []);
  assert.deepEqual(say({ agents: [] }, 20), [], 'leaving the workspace');
  assert.deepEqual(say({ agents: [agent('a', 'waiting')] }, 30), [], 'coming back: a is first seen again');
  assert.deepEqual(say({ agents: [agent('a', 'working')] }, 40), []);
  assert.deepEqual(say({ agents: [agent('a', 'error')] }, 50), ['a 出错']);
});

test('RTT and host numbers are not inputs; unnamed Agents get a fallback name', () => {
  const say = createAnnouncer();
  say({ conn: 'ok', rtt: 38, agents: [{ key: 'x', state: 'working' }] }, 0);
  assert.deepEqual(say({ conn: 'ok', rtt: 41, cpu: 0.9, agents: [{ key: 'x', state: 'waiting' }] }, 10), ['Agent 等你回答']);
});

// FT61-01: a finished turn (working → done) is spoken with the card's reply (its answer gist).
const done = (key, text, name = key) => ({ key, name, state: 'done', text });

test('working → done says the name and the first 60 characters of the reply', () => {
  const say = createAnnouncer();
  say({ agents: [agent('a', 'working', '修 bug')] }, 0);
  assert.deepEqual(say({ agents: [done('a', '已修好登录超时，补了两条测试', '修 bug')] }, 10), ['修 bug 完成：已修好登录超时，补了两条测试']);
  say({ agents: [agent('a', 'working', '修 bug')] }, 20);
  assert.deepEqual(say({ agents: [done('a', '', '修 bug')] }, 30), ['修 bug 完成'], 'no result text: just 完成');
});

test('only working → done; first sight, idle → done and done → done stay silent', () => {
  const say = createAnnouncer();
  assert.deepEqual(say({ agents: [done('a', 'x')] }, 0), [], 'baseline');
  assert.deepEqual(say({ agents: [done('a', 'x'), done('n', 'y')] }, 10), [], 'an Agent first seen done');
  assert.deepEqual(say({ agents: [done('a', 'x2'), done('n', 'y')] }, 20), [], 'done → done with new text');
  say({ agents: [agent('a', 'idle'), done('n', 'y')] }, 30);
  assert.deepEqual(say({ agents: [done('a', 'z'), done('n', 'y')] }, 40), [], 'idle → done');
  say({ agents: [agent('a', 'working'), done('n', 'y')] }, 50);
  assert.deepEqual(say({ agents: [agent('a', 'interrupted'), done('n', 'y')] }, 60), [], 'working → interrupted');
});

test('a finished turn is throttled like the other Agent sentences', () => {
  const say = createAnnouncer({ repeatMs: 5000 });
  say({ agents: [agent('a', 'working')] }, 0);
  assert.deepEqual(say({ agents: [done('a', '好了')] }, 100), ['a 完成：好了']);
  say({ agents: [agent('a', 'working')] }, 200);
  assert.deepEqual(say({ agents: [done('a', '好了')] }, 300), [], 'same sentence inside 5 s');
  say({ agents: [agent('a', 'working')] }, 400);
  assert.deepEqual(say({ agents: [done('a', '又改了一处')] }, 500), ['a 完成：又改了一处'], 'a different result is new');
});

test('the result is cut at 60 characters without splitting a character', () => {
  const say = createAnnouncer();
  const cases = [
    ['中'.repeat(60), '中'.repeat(60)],                                  // exactly 60: whole, no ellipsis
    ['中'.repeat(59) + '文字', '中'.repeat(59) + '文…'],                   // CJK across the cut
    ['a'.repeat(59) + '😀b', 'a'.repeat(59) + '😀…'],                      // surrogate pair at the cut
    ['a'.repeat(59) + '👩‍💻 done', 'a'.repeat(59) + '👩‍💻…'],              // ZWJ sequence is one character
    ['  多余\n空白  ', '多余 空白'],                                       // whitespace collapsed
  ];
  cases.forEach(([text, want], i) => {
    say({ agents: [agent('k' + i, 'working')] }, i * 10);
    assert.deepEqual(say({ agents: [done('k' + i, text, 'A')] }, i * 10 + 1), ['A 完成：' + want], JSON.stringify(text));
  });
});

// FT61-02: the question is spoken from this region (the session pane's block is no longer role=alert).
const asking = (key, ask, name = key) => ({ key, name, state: 'waiting', ask });

test('entering waiting says the question; a new question while waiting is spoken once', () => {
  const say = createAnnouncer();
  say({ agents: [agent('a', 'working', 'A')] }, 0);
  assert.deepEqual(say({ agents: [asking('a', '要把改动也应用到其他仓库吗？', 'A')] }, 10), ['A 等你回答：要把改动也应用到其他仓库吗？']);
  assert.deepEqual(say({ agents: [asking('a', '要把改动也应用到其他仓库吗？', 'A')] }, 20), [], 'same question: silent');
  assert.deepEqual(say({ agents: [asking('a', '还要跑一遍测试吗？', 'A')] }, 30), ['A 等你回答：还要跑一遍测试吗？'], 'next question');
  assert.deepEqual(say({ agents: [asking('a', '', 'A')] }, 40), [], 'question text gone, still waiting: silent');
});

test('a question first seen (baseline, new Agent) stays silent', () => {
  const say = createAnnouncer();
  assert.deepEqual(say({ agents: [asking('a', '问题一')] }, 0), []);
  assert.deepEqual(say({ agents: [asking('a', '问题一'), asking('n', '问题二')] }, 10), []);
  assert.deepEqual(say({ agents: [asking('a', '问题一'), asking('n', '问题三')] }, 20), ['n 等你回答：问题三'], 'a later new question of a known Agent');
});

// FT62-02: a permission request is spoken as an approval, like the page and the Mac.
test('a permission request is spoken as 等你批准', () => {
  const say = createAnnouncer();
  say({ agents: [agent('a', 'working', 'A')] }, 0);
  assert.deepEqual(say({ agents: [{ ...asking('a', '运行 go test', 'A'), approve: true }] }, 10), ['A 等你批准：运行 go test']);
});
