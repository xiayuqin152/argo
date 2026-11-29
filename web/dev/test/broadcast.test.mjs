import test from 'node:test';
import assert from 'node:assert/strict';
import {
  classifyInput, isMouseReport, isFocusReport, isDeviceReport, broadcastable,
  selectBroadcastTargets, broadcastGroup, shouldAutoStop, needsEnterConfirm, guardEnter,
  pasteForTarget, pasteRunsLines, missingBroadcastIds, broadcastTally, busyState, busyEnterNote,
} from '../../js/broadcast.js';

const pane = (key, over = {}) => ({ key, kind: 'terminal', alive: true, agent: null, agentCli: false, ...over });

test('input source: keyboard and paste broadcast, the rest never does', () => {
  assert.equal(classifyInput('ls\r'), 'keyboard');
  assert.equal(classifyInput('中文'), 'keyboard');
  assert.equal(classifyInput('\x1b[200~pasted\x1b[201~', { source: 'paste' }), 'paste');
  for (const kind of ['keyboard', 'paste']) assert.equal(broadcastable(kind), true);
  for (const kind of ['mouse', 'focus', 'reply']) assert.equal(broadcastable(kind), false);
});

test('input source: xterm-generated replies are excluded at the source (user=false)', () => {
  assert.equal(classifyInput('\x1b[?1;2c', { user: false }), 'reply', 'DA reply without a source hint');
  assert.equal(classifyInput('\x1b[I', { user: false }), 'reply', 'focus report without a source hint');
  assert.equal(classifyInput('anything', { user: false, source: 'keyboard' }), 'reply');
});

test('filter: every mouse encoding is excluded', () => {
  // X10/normal: ESC [ M + 3 bytes (button+32, x+32, y+32).
  assert.ok(isMouseReport('\x1b[M !!'));
  assert.ok(isMouseReport('\x1b[M' + String.fromCharCode(32, 64, 127)));
  // SGR 1006 and SGR-pixels 1016: ESC [ < b ; x ; y M/m.
  assert.ok(isMouseReport('\x1b[<0;10;20M'));
  assert.ok(isMouseReport('\x1b[<64;10;20m'));
  assert.ok(isMouseReport('\x1b[<35;1205;10M'));
  // urxvt 1015: ESC [ b ; x ; y M.
  assert.ok(isMouseReport('\x1b[32;10;20M'));
  for (const d of ['\x1b[M !!', '\x1b[<0;10;20M', '\x1b[<64;10;20m', '\x1b[32;10;20M']) {
    assert.equal(classifyInput(d), 'mouse');
    assert.equal(classifyInput(d, { source: 'mouse' }), 'mouse');
  }
  // A pointer source drops even a report shape the filter does not know.
  assert.equal(classifyInput('odd report', { source: 'mouse' }), 'mouse');
  // Not mouse reports: shorter/longer data, a bare prefix, ordinary keys.
  for (const d of ['\x1b[M', '\x1b[M !', '\x1b[<0;10;20', '\x1b[;10;20M', 'ls', '']) {
    assert.equal(isMouseReport(d), false);
    assert.equal(classifyInput(d), 'keyboard');
  }
});

test('filter: focus reports are excluded', () => {
  assert.ok(isFocusReport('\x1b[I'));
  assert.ok(isFocusReport('\x1b[O'));
  assert.equal(isFocusReport('\x1b[i'), false);
  assert.equal(classifyInput('\x1b[I'), 'focus');
  assert.equal(classifyInput('\x1b[O'), 'focus');
});

test('filter: every DA/DSR/colour/window reply class is excluded', () => {
  const replies = [
    '\x1b[c', // DA1 request shape (terminal reply)
    '\x1b[?1;2c', // DA1 reply
    '\x1b[?62;4;6;22c', // DA1 reply with many features
    '\x1b[>0;276;0c', // DA2 reply
    '\x1b[=64;1c', // DA3 reply
    '\x1b[12;40R', // CPR/DSR reply
    '\x1b[?6R', // private DSR reply
    '\x1b[?2004;1$y', // DECRQM reply
    '\x1b[?2004;2$y',
    '\x1b[4;600;800t', // window pixel size report
    '\x1b[6;18;10t', // cell size report
    '\x1b[8;30;100t', // text area size report
    '\x1b]10;rgb:ffff/ffff/ffff\x07', // OSC 10 colour reply
    '\x1b]11;rgb:0000/0000/0000\x07', // OSC 11 colour reply
    '\x1b]12;rgb:ffff/ffff/ffff\x1b\\', // OSC 12 colour reply, ST
    '\x1b]4;1;rgb:ffff/0000/0000\x07', // OSC 4 palette reply
    '\x1bP>|XTerm(370)\x1b\\', // DCS XTVERSION reply
  ];
  for (const d of replies) {
    assert.ok(isDeviceReport(d), JSON.stringify(d) + ' must be a device reply');
    assert.equal(classifyInput(d), 'reply', JSON.stringify(d) + ' must not broadcast');
  }
  // Ordinary typing and shell keys are not device replies.
  for (const d of ['c', '\x1b', '\x1b[', '\x1b[1;2C', 'echo hi']) {
    assert.equal(isDeviceReport(d), false, JSON.stringify(d));
  }
});

test('target selection: current pane, agents, unmanaged agents, dead and rich panes are excluded', () => {
  const panes = [
    pane('terminal:a'),
    pane('terminal:b'),
    pane('terminal:c', { agent: { run: 'r1' } }),
    pane('terminal:d', { agentCli: true }),
    pane('terminal:e', { alive: false }),
    { key: 'browser:x', kind: 'browser' },
  ];
  assert.deepEqual(selectBroadcastTargets(panes, 'terminal:a').map((p) => p.key), ['terminal:b']);
  assert.deepEqual(broadcastGroup(panes).map((p) => p.key), ['terminal:a', 'terminal:b']);
  // Typing into an agent pane broadcasts nowhere: it is not part of the group.
  assert.deepEqual(selectBroadcastTargets(panes, 'terminal:c').map((p) => p.key), ['terminal:a', 'terminal:b']);
});

test('target selection: broadcast turns off when a single pane (or no target) remains', () => {
  const one = [pane('terminal:a')];
  assert.equal(shouldAutoStop(broadcastGroup(one).length, selectBroadcastTargets(one, 'terminal:a').length), true);
  const shellAndAgent = [pane('terminal:a'), pane('terminal:b', { agent: { run: 'r1' } })];
  assert.equal(shouldAutoStop(broadcastGroup(shellAndAgent).length, selectBroadcastTargets(shellAndAgent, 'terminal:a').length), true);
  const two = [pane('terminal:a'), pane('terminal:b')];
  assert.equal(shouldAutoStop(broadcastGroup(two).length, selectBroadcastTargets(two, 'terminal:a').length), false);
});

test('Enter confirmation is asked only above eight receiving terminals and only once', () => {
  assert.equal(needsEnterConfirm(8), false);
  assert.equal(needsEnterConfirm(9), true);
  assert.equal(needsEnterConfirm(9, true), false);
  assert.equal(needsEnterConfirm(2, true), false);
});

// BG238-02 / BG270-02: the Enter goes to the panes asked about that still
// receive when the answer comes.
test('a confirmed Enter goes to the asked-about receivers still in at the answer', async () => {
  const ps = ['a', ...'bcdefghij'].map((k) => pane(k)).concat(pane('k', { excluded: true }));
  const now = () => selectBroadcastTargets(ps, 'a');
  const run = async (yes, change = () => {}) => {
    const meta = { enterConfirmed: false, enterPending: false };
    let answer;
    const sent = [], stopped = [];
    const deps = { ask: () => new Promise((r) => { answer = r; }), live: () => true, now, send: (to) => sent.push(to.map((p) => p.key)), cancel: () => stopped.push(1) };
    const targets = now();
    assert.equal(guardEnter(meta, targets, deps), true, 'held for the answer');
    assert.equal(guardEnter(meta, targets, deps), true, 'a second Enter while asking is held, not asked again');
    change();
    answer(yes);
    await new Promise((r) => setImmediate(r));
    return { meta, sent, stopped };
  };
  const ok = await run(true, () => { ps[3].excluded = true; ps[10].excluded = false; });
  assert.deepEqual(ok.sent, [['b', 'c', 'e', 'f', 'g', 'h', 'i', 'j']], 'd was excluded while asking; k joined without the typed line');
  assert.equal(ok.meta.enterConfirmed, true);
  assert.equal(guardEnter(ok.meta, now(), {}), false, 'asked once per broadcast');
  const no = await run(false);
  assert.deepEqual([no.sent, no.stopped], [[], [1]], 'cancel stops the broadcast');
  assert.deepEqual((await run(true, () => { ps[0].excluded = true; })).sent, [[]], 'the source itself left meanwhile: its Enter stays local');
  assert.equal(guardEnter({ enterConfirmed: false }, ps.slice(1, 9), {}), false, 'eight or fewer: not asked');
  // FT59-01: a paste is asked about by the receivers it runs lines in.
  assert.equal(guardEnter({ enterConfirmed: false, enterPending: false }, ps.slice(1, 10), { ask: () => new Promise(() => {}) }, 2), false, 'nine receivers, two run lines: not asked');
});

test('a broadcast paste counts as an Enter only where it runs lines (FT59-01)', () => {
  const plain = { bracketedMode: false }, bracketedTarget = { bracketedMode: true };
  assert.equal(pasteRunsLines(pasteForTarget('a\nb', plain)), true);
  assert.equal(pasteRunsLines(pasteForTarget('ls\r', plain)), true);
  assert.equal(pasteRunsLines(pasteForTarget('a\nb', bracketedTarget)), false);
  assert.equal(pasteRunsLines(pasteForTarget('echo hi', plain)), false);
});

test('paste re-wraps per target from the cleaned text, never doubling markers', () => {
  const plain = { bracketedMode: false };
  const bracketedTarget = { bracketedMode: true };
  assert.equal(pasteForTarget('echo hi', plain), 'echo hi');
  assert.equal(pasteForTarget('echo hi', bracketedTarget), '\x1b[200~echo hi\x1b[201~');
  // The source pane's own markers are removed before the target decides.
  assert.equal(pasteForTarget('\x1b[200~a\nb\x1b[201~', plain), 'a\nb');
  assert.equal(pasteForTarget('\x1b[200~a\nb\x1b[201~', bracketedTarget), '\x1b[200~a\nb\x1b[201~');
  // A paste that smuggled its own end marker cannot end the target's paste early.
  assert.equal(pasteForTarget('safe\x1b[201~ rm -rf ~', bracketedTarget), '\x1b[200~safe rm -rf ~\x1b[201~');
});

test('a broadcast switch survives tab rebuilds by id and is pruned only in its own workspace', () => {
  const stored = [{ id: 'tab-1', ws: 'ws-a' }, { id: 'tab-2', ws: 'ws-a' }, { id: 'tab-3', ws: 'ws-b' }];
  // ws-a still has tab-1 (rebuilt object, same stable id): keep it.
  assert.deepEqual(missingBroadcastIds(stored, 'ws-a', ['tab-1']), ['tab-2']);
  // ws-b is not open; its switch is not judged while looking at ws-a.
  assert.deepEqual(missingBroadcastIds(stored, 'ws-a', ['tab-1', 'tab-2']), []);
  // A tab that really disappeared in ws-b closes only after ws-b is loaded.
  assert.deepEqual(missingBroadcastIds(stored, 'ws-b', []), ['tab-3']);
  assert.deepEqual(missingBroadcastIds([], 'ws-a', []), []);
});

// FT160-01: one pane can sit a broadcast out without leaving the tab.
test('an excluded pane neither receives nor sends; the tally counts members of the shells', () => {
  const ps = [pane('a'), pane('b'), pane('c', { excluded: true }), pane('d'), pane('x', { agent: { run: 'r' } })];
  assert.deepEqual(broadcastGroup(ps).map((p) => p.key), ['a', 'b', 'd']);
  assert.deepEqual(selectBroadcastTargets(ps, 'a').map((p) => p.key), ['b', 'd']);
  assert.deepEqual(selectBroadcastTargets(ps, 'c'), [], 'typing in the excluded pane stays there');
  assert.deepEqual(broadcastTally(ps), { count: 3, total: 4 });
  const two = [pane('a'), pane('b', { excluded: true })];
  assert.equal(shouldAutoStop(broadcastGroup(two).length, selectBroadcastTargets(two, 'a').length), true, 'one member left: stop');
});

// FT160-02: who is still running the previous command, from the page's own blocks.
test('busy state from command blocks; a shell without blocks cannot tell', () => {
  const recs = (...states) => new Map(states.map((state, i) => [i + 1, { b: { state } }]));
  assert.equal(busyState(recs('done', 'running')), 'busy');
  assert.equal(busyState(recs('running', 'prompt')), 'idle');
  assert.equal(busyState(recs('done')), 'idle');
  assert.equal(busyState(new Map()), 'unknown');
  assert.equal(busyState(undefined), 'unknown');
});

test('the Enter note names busy targets by their place in the tab, and the ones it cannot judge', () => {
  assert.equal(busyEnterNote([{ n: 1, busy: 'idle' }, { n: 2, busy: 'idle' }]), '');
  assert.equal(busyEnterNote([{ n: 1, busy: 'idle' }, { n: 3, busy: 'busy' }]), '这次回车有 1 个终端还在跑上一条命令（第 3 格）');
  assert.equal(busyEnterNote([{ n: 2, busy: 'busy' }, { n: 4, busy: 'busy' }, { n: 5, busy: 'unknown' }]), '这次回车有 2 个终端还在跑上一条命令（第 2、4 格）；第 5 格无法判断');
  assert.equal(busyEnterNote([{ n: 5, busy: 'unknown' }]), '', 'nothing known to be busy: no note');
});
