// v1.10 web misc: ptyd stream client (termflow), agent state model
// (agentstate), xterm LRU budget (termpool), task rules, contrast of the new
// text colors. node --test web/dev/test/
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { TermFlow, ACK_EVERY, FRAME_MAX } from '../../js/termflow.js';
import { uiStatus, stateLabel, attention, isUnread, topAgent, nextExpiry, markFresh, freshSince, UNREAD_FOR, FRESH_FOR } from '../../js/agentstate.js';
import { TermPool } from '../../js/termpool.js';
import { taskNameError, taskRepos } from '../../js/taskrules.js';
import { buildTree, rootKey } from '../../js/contexts.js';

// ---------- termflow ----------
function fakeIo() {
  const io = { writes: [], resets: 0, acks: [], cbs: [] };
  io.write = (b, cb) => { io.writes.push(Buffer.from(b).toString('latin1')); if (cb) io.cbs.push(cb); };
  io.reset = () => { io.resets++; };
  io.ack = (n) => io.acks.push(n);
  io.drain = () => { for (const cb of io.cbs.splice(0)) cb(); };
  return io;
}
const bytes = (s) => new Uint8Array(Buffer.from(s, 'latin1'));
const big = (n, ch = 'x') => bytes(ch.repeat(n));

test('first attach: snapshot, prefix + replay frames go in ONE write; offsets skip the prefix', () => {
  const io = fakeIo();
  const f = new TermFlow(io);
  f.open();
  assert.equal(f.since(), null, 'nothing on screen: no since');
  f.snapshot({ type: 'snapshot', offset: 1000, end: 1000 + FRAME_MAX + 4, prefix: 8, resume: false });
  f.data(bytes('\x1b[?2004h'));             // prefix frame (short, must not end the replay)
  f.data(big(FRAME_MAX));                   // full frame
  assert.equal(io.writes.length, 0, 'still collecting');
  f.data(bytes('tail'));                    // reaches the explicit replay end
  assert.equal(io.writes.length, 1);
  assert.equal(io.writes[0].length, 8 + FRAME_MAX + 4);
  assert.ok(io.writes[0].startsWith('\x1b[?2004h'));
  assert.equal(f.offset, 1000 + FRAME_MAX + 4, 'prefix is not part of the stream offsets');
  assert.equal(f.since(), 1000 + FRAME_MAX + 4);
  assert.equal(io.resets, 0, 'a fresh terminal is not reset');
  assert.equal(f.stats.replays, 1);
});
test('replay bytes are acknowledged on receipt, live bytes after xterm processed them, in ~32 KiB steps', () => {
  const io = fakeIo();
  const f = new TermFlow(io);
  f.open();
  f.snapshot({ offset: 0, end: 2 * FRAME_MAX + 10, prefix: 0 });
  f.data(big(FRAME_MAX)); f.data(big(FRAME_MAX));
  assert.deepEqual(io.acks, [FRAME_MAX, FRAME_MAX], 'replay acked while still collecting (server stops at 100 KiB otherwise)');
  f.data(big(10)); // ends the replay
  io.acks.length = 0;
  for (let i = 0; i < 40; i++) f.data(big(1000));
  assert.deepEqual(io.acks, [], 'live output: no ack before xterm processed it');
  io.drain();
  assert.equal(io.acks.reduce((a, b) => a + b, 0) >= ACK_EVERY, true);
  assert.equal(ACK_EVERY, 32 << 10, 'audit #4: 32 KiB steps, well under the 240 KiB low-water mark');
  assert.ok(io.acks.every((n) => n >= ACK_EVERY));
});
test('replay ending on a whole frame finishes without an idle timer', () => {
  const io = fakeIo();
  const f = new TermFlow(io);
  f.open();
  f.snapshot({ offset: 0, end: FRAME_MAX });
  f.data(big(FRAME_MAX));
  assert.equal(io.writes.length, 1);
  f.data(bytes('live'));
  assert.equal(io.writes.length, 2, 'then live output is written as it comes');
});
test('reconnect with since: resume keeps the screen (no reset, no replay)', () => {
  const io = fakeIo();
  const f = new TermFlow(io);
  f.open();
  f.snapshot({ offset: 0, end: 5 });
  f.data(bytes('hello'));
  const at = f.since();
  assert.equal(at, 5);
  f.closed();
  f.open();
  f.snapshot({ offset: at, end: at + 6, resume: true });
  f.data(bytes(' world'));
  assert.equal(io.resets, 0);
  assert.deepEqual(io.writes, ['hello', ' world']);
  assert.equal(f.stats.resumes, 1);
});
test('a resume at the current offset is not a replay: no replay count', () => {
  const io = fakeIo();
  const f = new TermFlow(io);
  f.open();
  f.snapshot({ offset: 0, end: 5 });
  f.data(bytes('hello'));
  const replays = f.stats.replays;
  f.closed();
  f.open();
  f.snapshot({ offset: 5, end: 5, resume: true });
  assert.equal(f.offset, 5, 'the server had no unprocessed output at attach');
  assert.equal(f.stats.replays, replays, 'an empty replay window is not a replay');
});
test('reconnect the server cannot resume: reset, then the replay in one write', () => {
  const io = fakeIo();
  const f = new TermFlow(io);
  f.open();
  f.snapshot({ offset: 0, end: 3 });
  f.data(bytes('old'));
  f.open();
  f.snapshot({ offset: 2000000, end: 2000010, resume: false });
  f.data(bytes('new screen'));
  assert.equal(io.resets, 1);
  assert.deepEqual(io.writes, ['old', 'new screen']);
});
test('gap: the snapshot that follows resets and replays silently; old write callbacks no longer ack', () => {
  const io = fakeIo();
  const f = new TermFlow(io);
  f.open();
  f.snapshot({ offset: 0, end: 1 });
  f.data(bytes('a'));               // replay end
  f.data(big(6000));                // live, callback pending
  f.gap();
  f.snapshot({ offset: 5000000, end: 5000018, prefix: 0, resume: false });
  io.acks.length = 0;
  io.drain();                       // the pre-gap write finishes now
  assert.deepEqual(io.acks, [], 'the ack window restarted at zero');
  f.data(bytes('tail of the buffer'));
  assert.equal(io.resets, 1);
  assert.equal(io.writes.at(-1), 'tail of the buffer');
  assert.equal(f.stats.gaps, 1);
});

// ---------- agent state ----------
const T0 = Date.parse('2026-10-31T10:00:00Z');
const at = (ms) => new Date(T0 + ms).toISOString();
const card = (state, o = {}) => ({ run: o.run || 'r', state, interrupted: false, stateStartedAt: at(0), unread: false, ...o });

test('status shapes: working / waiting / error / done / interrupted / idle', () => {
  assert.equal(uiStatus(card('working')), 'working');
  assert.equal(uiStatus(card('waiting')), 'waiting');
  assert.equal(uiStatus(card('error')), 'error');
  assert.equal(uiStatus(card('done')), 'done');
  assert.equal(uiStatus(card('done', { interrupted: true })), 'interrupted');
  assert.equal(uiStatus(card('done', { stateStartedAt: '0001-01-01T00:00:00Z' })), 'idle', 'never did anything');
  assert.equal(stateLabel(card('error', { stateText: '上游出错' })), '上游出错');
  assert.equal(stateLabel(card('waiting')), '等你回答');
});
test('attention: waiting > error > done unseen < 30 min > working > idle', () => {
  const now = T0 + 1000;
  const list = [card('working', { run: 'w' }), card('done', { run: 'd', unread: true }), card('error', { run: 'e' }), card('waiting', { run: 'q', unread: true }), card('done', { run: 's' })];
  assert.deepEqual(list.map((a) => attention(a, now)), [1, 2, 4, 5, 0]);
  assert.equal(topAgent(list, now).run, 'q');
  assert.equal(attention(card('waiting', { unread: false }), now), 0, 'a viewed question stays waiting without a reminder');
  assert.equal(attention(card('done', { unread: true }), T0 + UNREAD_FOR + 1), 0, 'after 30 minutes an unseen done one drops below working');
  assert.equal(isUnread(card('done', { unread: true }), T0 + UNREAD_FOR + 1), false);
  assert.equal(isUnread(card('working', { unread: true }), now), false, 'working is never unread');
  assert.equal(nextExpiry(list, now), T0 + UNREAD_FOR);
});
test('sidebar order follows attention; a fresh context sits on top for 60 s', () => {
  const C = '/h/ws';
  const ws = { id: 'w', name: 'w', roots: ['a', 'b', 'c', 'd'].map((n) => ({ path: `${C}/repos/${n}/main`, name: n, repo: n, kind: 'main' })), tasks: [] };
  const agents = new Map([
    [rootKey(`${C}/repos/b/main`), [card('working', { run: 'b' })]],
    [rootKey(`${C}/repos/c/main`), [card('error', { run: 'c' })]],
    [rootKey(`${C}/repos/d/main`), [card('done', { run: 'd', unread: true })]],
  ]);
  const now = T0 + 5000;
  const focus = new Set(ws.roots.map((r) => r.path));
  assert.deepEqual(buildTree(ws, { agents, now, focus }).main.map((x) => x.name), ['c', 'd', 'b', 'a']);
  markFresh(rootKey(`${C}/repos/a/main`), now);
  assert.deepEqual(buildTree(ws, { agents, now: now + 1000, focus }).main.map((x) => x.name), ['a', 'c', 'd', 'b']);
  assert.equal(freshSince(rootKey(`${C}/repos/a/main`), now + FRESH_FOR + 1), 0);
  assert.deepEqual(buildTree(ws, { agents, now: now + FRESH_FOR + 1, focus }).main.map((x) => x.name), ['c', 'd', 'b', 'a']);
});

// ---------- termpool ----------
test('xterm budget: only the least recently used beyond max are released', () => {
  const released = [];
  const pool = new TermPool({ max: 3, release: (p, id) => released.push(id) });
  for (const id of ['a', 'b', 'c']) pool.add(id, { id });
  pool.touch('a');
  pool.add('d', { id: 'd' });
  assert.deepEqual(released, ['b']);
  assert.deepEqual(pool.live(), ['d', 'a', 'c']);
  pool.setMax(1);
  assert.deepEqual(released, ['b', 'a', 'c']);
  assert.equal(new TermPool({ release() {} }).max, 128, 'default 128 instances');
});

// ---------- tasks ----------
test('task names follow git check-ref-format --branch; repos a task can take', () => {
  for (const ok of ['feat-billing', 'feat/billing-v2', 'x.y']) assert.equal(taskNameError(ok), '', ok);
  for (const bad of ['', '-x', 'a b', 'a..b', 'a~1', 'a^', 'a:b', 'a?', 'a*', 'a[', 'a\\b', 'x/', 'x.lock', 'x.', '@', 'a@{b', 'a//b']) assert.ok(taskNameError(bad), JSON.stringify(bad));
  const ws = { roots: [{ path: '/c', kind: 'folder' }, { path: '/c/repos/a/main', kind: 'main', git: { branch: 'main' } }, { path: '/c/repos/a/worktrees/t', kind: 'worktree' }, { path: '/c/repos/x', kind: 'repo', git: { branch: 'main' } }] };
  assert.deepEqual(taskRepos(ws).map((r) => r.path), ['/c/repos/a/main', '/c/repos/x']);
  assert.deepEqual(taskRepos({ roots: [{ path: '/m/a', git: { branch: 'main' } }, { path: '/m/b', git: null }] }).map((r) => r.path), ['/m/a']);
});

// ---------- contrast (WCAG AA) of the new text ----------
const css = fs.readFileSync(path.join(path.dirname(fileURLToPath(import.meta.url)), '..', '..', 'css', 'app.css'), 'utf8');
const root = css.slice(css.indexOf(':root {'), css.indexOf('}', css.indexOf(':root {')));
const tok = (name) => root.match(new RegExp(`--${name}:\\s*(#[0-9a-f]{6})`, 'i'))[1];
const rgb = (hex) => [1, 3, 5].map((i) => parseInt(hex.slice(i, i + 2), 16));
const mix = (a, pct, b) => { const x = rgb(a), y = rgb(b); return '#' + x.map((c, i) => Math.round(c * pct + y[i] * (1 - pct)).toString(16).padStart(2, '0')).join(''); };
const lum = (hex) => { const [r, g, b] = rgb(hex).map((c) => c / 255).map((c) => (c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4)); return 0.2126 * r + 0.7152 * g + 0.0722 * b; };
const ratio = (a, b) => { const [x, y] = [lum(a), lum(b)].sort((p, q) => q - p); return (x + 0.05) / (y + 0.05); };
test('warning/error text, 未托管 tag and 状态未知 text ≥ 4.5:1', () => {
  for (const s of ['popover', 'pane', 'card']) {
    assert.ok(ratio(tok('destructive'), tok(s)) >= 4.5, 'err-text on ' + s);
    assert.ok(ratio(tok('agent-question-text'), tok(s)) >= 4.5, 'warn/unknown text on ' + s);
    assert.ok(ratio(tok('muted-foreground'), tok(s)) >= 4.5, 'pane tag on ' + s);
  }
});

test('replay boundary is a byte cursor: short frames, sizes and live tail stay ordered', () => {
  const io = fakeIo(), order = [];
  io.resize = (cols, rows) => order.push(['resize', cols, rows]);
  io.ready = () => order.push(['ready']);
  const write = io.write;
  io.write = (b, cb) => { order.push(['write', Buffer.from(b).toString()]); write(b, cb); };
  const f = new TermFlow(io);
  f.open();
  f.snapshot({ offset: 0, end: 6, cols: 160, rows: 40, sizes: [{ offset: 3, cols: 79, rows: 49 }] });
  f.data(bytes('a')); // title/block events may produce short frames
  assert.deepEqual(order, [['resize', 160, 40]], 'no idle heuristic releases the replay');
  f.data(bytes('bcdefLIVE'));
  assert.deepEqual(order, [['resize', 160, 40], ['write', 'abc'], ['resize', 79, 49], ['write', 'def'], ['write', 'LIVE']]);
  assert.equal(f.since(), 10);
  assert.equal(f.stats.replayBytes, 6);
  io.drain();
  assert.deepEqual(order.at(-1), ['ready'], 'fit starts after the replay parser callback');
  order.length = 0;
  f.snapshot({ offset: 0, end: 3, cols: 160, rows: 40, sizes: [{ offset: 3, cols: 50, rows: 5 }, { offset: 3, cols: 100, rows: 30 }] });
  f.data(bytes('abc'));
  assert.deepEqual(order.filter(x => x[0] === 'resize'), [['resize', 160, 40], ['resize', 50, 5], ['resize', 100, 30]], 'all size changes at replay end are ordered even without intervening bytes');
  io.drain();
  assert.deepEqual(order.at(-1), ['ready']);

});

test('empty replay and stale completion callbacks do not strand or resize a reconnected view', () => {
  const io = fakeIo(); let ready = 0;
  io.ready = () => ready++;
  const f = new TermFlow(io);
  f.open();
  assert.equal(f.snapshot({ offset: 20 }), false, 'an old daemon without a replay boundary is explicit unsupported');
  assert.equal(io.writes.length, 0);
  f.snapshot({ offset: 20, end: 20 });
  assert.equal(f.since(), 20);
  f.closed(); io.drain();
  assert.equal(ready, 0, 'a detached stream cannot refit the new connection');
  f.open(); f.snapshot({ offset: 20, end: 20, resume: true });
  io.drain();
  assert.equal(ready, 1);
  assert.equal(f.stats.resets, 0);
});

test('TermFlow streamEpoch tracks ptyd stream incarnation and resets on epoch mismatch', () => {
  const io = fakeIo();
  const f = new TermFlow(io);
  f.open();
  f.snapshot({ offset: 0, end: 5, cols: 80, rows: 24, streamEpoch: 'ep-1' });
  f.data(bytes('hello'));
  io.drain();
  assert.equal(f.since(), 5);
  assert.equal(f.sinceEpoch(), 'ep-1');

  // Same streamEpoch resumes without reset.
  f.open();
  f.snapshot({ offset: 5, end: 5, cols: 80, rows: 24, resume: true, streamEpoch: 'ep-1' });
  io.drain();
  assert.equal(f.stats.resumes, 1);
  assert.equal(f.stats.resets, 0);

  // New ptyd incarnation (ep-2) resets screen cleanly even if resume:true were sent.
  f.open();
  f.snapshot({ offset: 5, end: 8, cols: 80, rows: 24, resume: true, streamEpoch: 'ep-2' });
  f.data(bytes('abc'));
  io.drain();
  assert.equal(f.stats.resets, 1);
  assert.equal(f.sinceEpoch(), 'ep-2');
});


