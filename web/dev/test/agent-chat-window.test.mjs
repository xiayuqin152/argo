import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { CHAT_WINDOW } from '../../js/agent-chat-model.js';
import { draftKey, loadDrafts } from '../../js/delivery-model.js';
import { projectChat } from '../../js/agent-chat-tools-model.js';
import { ChatWindow } from '../../js/agent-chat-window.js';
// Most cases stub leaf rendering; the detached-window contract uses the real
// projection and renderer with lightweight nodes, without constructing a pane.
class RenderNode {
  constructor(selector = '') { this.selector = selector; this.children = []; this.dataset = {}; this.textContent = ''; }
  append(...nodes) { for (const node of nodes) { if (!(node instanceof RenderNode)) continue; node.parent = this; this.children.push(node); } }
  replaceChildren(...nodes) { for (const node of this.children) node.parent = null; this.children = []; this.append(...nodes); }
  matches(selector) { return selector.startsWith('.') ? this.selector.split('.').slice(1).includes(selector.slice(1)) : this.selector.split('.')[0] === selector; }
  querySelectorAll(selector) { return this.children.flatMap(node => [...(node.matches(selector) ? [node] : []), ...node.querySelectorAll(selector)]); }
  querySelector(selector) { return this.querySelectorAll(selector)[0] || null; }
  replaceWith(node) { const i = this.parent.children.indexOf(this); this.parent.children.splice(i, 1, node); node.parent = this.parent; this.parent = null; }
  remove() { this.parent.children.splice(this.parent.children.indexOf(this), 1); this.parent = null; }
}
const h = (selector, ...children) => { const node = new RenderNode(selector); node.append(...children); return node; };
const source = fs.readFileSync(new URL('../../js/agent-chat.js', import.meta.url), 'utf8')
  .replace(/^import .*;\n/gm, '').replace('export class AgentChat', 'class AgentChat').replace('export function', 'function');
const context = { window: { removeEventListener() {} }, document: { querySelector: () => true, removeEventListener() {} }, CHAT_WINDOW, ChatWindow, draftKey, loadDrafts, projectChat, h, icon: () => new RenderNode(), AbortController, clearTimeout, setTimeout };
vm.runInNewContext(`${source}\nglobalThis.AgentChat = AgentChat;`, context);
const identity = { session: 'one', engine: 'claude' };
const blocks = (n, offset = 0, prefix = 'Block') => Array.from({ length: n }, (_, i) => ({ id: `${prefix}${i}`, text: `${prefix}${i}`, offset, type: 'message', role: 'assistant' }));
const page = (items, start = 0, end = 100, newer = false, who = identity) => ({ items, start, end, newer, identity: who });
const chats = [];
test.afterEach(() => { for (const c of chats.splice(0)) { c.disposed = true; c.cancelRead(); } });
function chat(read, render = false) {
  const c = Object.create(context.AgentChat.prototype);
  Object.assign(c, { p: { id: 'fixture' }, items: new Map(), pending: [], seq: 0, stuck: true, start: 0, end: 0, mode: 'latest',
    scroller: { scrollTop: 17, getBoundingClientRect: () => ({ top: 0 }) }, list: { querySelectorAll: () => [] }, navigation: { reset() {} }, earlier: {}, next: {}, jump: {}, notice: { textContent: '' }, sendBtn: {}, modelBtn: { setAttribute() {} }, stopBtn: {}, input: {}, approvalItems: new Map(), approvals: { replaceChildren() {} },
    speedLabel: {}, firstTokenLabel: {}, speed: {}, firstToken: {},
    calls: [], bottoms: 0, renders: [], api: { async terminalChat(id, q = {}) { c.calls.push(q); return read(q, c.calls.length); } } });
  c.windowPage = new ChatWindow();
  for (const method of ['saveDraft', 'restoreDraft', 'renderPending', 'renderQuestion', 'renderApprovals', 'updateComposer']) c[method] = () => {};
  if (render) {
    c.list = new RenderNode('div.chat-list'); c.empty = {}; c.emptyTitle = {}; c.emptyText = {};
    c.itemNode = row => { const node = new RenderNode('article.chat-message'); node.textContent = row.text; return node; };
    const renderItems = context.AgentChat.prototype.renderItems;
    c.renderItems = function (...args) { this.renders.push([...this.items.keys()]); return renderItems.apply(this, args); };
  } else c.renderItems = () => c.renders.push([...c.items.keys()]);
  c.bottom = () => { c.bottoms++; c.stuck = true; c.scroller.scrollTop = 999; };
  chats.push(c);
  return c;
}
const ids = (c) => [...c.items.keys()];
const rendered = (c) => c.list.querySelectorAll('.chat-message').map(node => ({ id: node.dataset.id, text: node.textContent }));

test('301 blocks at byte zero: Block0 remains reachable with a bounded DOM', async () => {
  const c = chat(() => page(blocks(301)));
  await c.load('latest');
  assert.equal(c.items.size, 300);
  assert.equal(c.earlier.hidden, false);
  await c.load('before');
  assert.deepEqual(ids(c), ['Block0']);
  assert.equal(c.earlier.hidden, true);
  assert.equal(c.next.hidden, false);
  assert.equal(c.mode, 'history');
  assert.equal(c.calls.length, 1, 'same-record navigation stays local');
  await c.load('after');
  assert.deepEqual(ids(c), blocks(301).slice(1).map(x => x.id));
  assert.equal(c.mode, 'latest');
});

test('measured speed belongs to the latest page and is cleared on reset or absent telemetry', async () => {
  let performance = { outputPerSecond: 128.2, ttftMs: 88 };
  const c = chat(() => ({...page(blocks(301)), performance}));
  await c.load('latest');
  assert.equal(c.speedLabel.textContent, '128 tok/s');
  assert.equal(c.firstTokenLabel.textContent, 'TTFT 88 ms');
  await c.load('before');
  assert.ok(c.speed.hidden && c.firstToken.hidden);
  await c.load('after');
  assert.equal(c.speed.hidden, false);
  assert.equal(c.firstToken.hidden, false);
  assert.equal(c.calls.length, 1);
  c.resetWindow();
  assert.ok(c.speed.hidden && c.firstToken.hidden);
  await c.load('latest');
  assert.equal(c.speed.hidden, false);
  performance = null;
  await c.load('latest');
  assert.ok(c.speed.hidden && c.firstToken.hidden);
});

test('nonzero-offset oversized record is exhausted before requesting older records', async () => {
  const c = chat(q => q.before === 50 ? page(blocks(1, 0, 'Older'), 0, 50, true) : page(blocks(601, 50), 50, 100));
  await c.load('latest');
  const seen = new Set(ids(c));
  await c.load('before'); ids(c).forEach(id => seen.add(id));
  await c.load('before'); ids(c).forEach(id => seen.add(id));
  assert.equal(seen.size, 601);
  assert.equal(c.calls.length, 1);
  await c.load('before');
  assert.equal(c.calls.at(-1).before, 50);
  assert.deepEqual(ids(c), ['Older0']);
});

test('forward server pages show their first blocks then walk locally through every block', async () => {
  const c = chat(q => 'after' in q ? page(blocks(901, 100), 100, 200) : page(blocks(1), 0, 100, true));
  await c.load('latest');
  await c.load('after');
  assert.deepEqual(ids(c), blocks(901, 100).slice(0, 300).map(x => x.id));
  const seen = new Set(ids(c));
  while (!c.next.hidden) { await c.load('after'); ids(c).forEach(id => seen.add(id)); }
  assert.equal(seen.size, 901);
  assert.equal(c.calls.length, 2);
  assert.equal(c.items.size, 1);
  assert.equal(c.mode, 'latest');
});

test('tail rollover retains the entire record containing its clipped first block', async () => {
  const c = chat(q => 'after' in q ? page(blocks(4, 100, 'New'), 100, 200) : page(blocks(299)));
  await c.load('latest'); await c.load('tail');
  assert.equal(c.items.size, 300);
  assert.equal(c.earlier.hidden, false);
  await c.load('before');
  assert.deepEqual(ids(c), ['Block0', 'Block1', 'Block2']);
  assert.equal(c.calls.length, 2);
  await c.load('after');
  assert.equal(ids(c).at(-1), 'New3');
});

test('history and a scrolled-up latest view are stable while new tail records arrive', async () => {
  const c = chat(q => 'after' in q ? page(blocks(301, 100, 'New'), 100, 200) : page(blocks(601)));
  await c.load('latest'); await c.load('before');
  const history = ids(c), calls = c.calls.length, bottoms = c.bottoms;
  c.active = c.visible = true; c.canPoll = () => true;
  await c.poll();
  clearTimeout(c.timer);
  assert.deepEqual(ids(c), history); assert.equal(c.calls.length, calls); assert.equal(c.bottoms, bottoms);
  await c.latest(); c.stuck = false; c.scroller.scrollTop = 43;
  const latest = ids(c), end = c.end, bottomCount = c.bottoms;
  await c.load('tail');
  assert.deepEqual(ids(c), latest); assert.equal(c.end, end);
  assert.equal(c.scroller.scrollTop, 43); assert.equal(c.bottoms, bottomCount); assert.equal(c.jump.hidden, false);
});

test('latest completion preserves the detached reading window and scan cursor', async () => {
  const oldRows = blocks(300), newRows = [...oldRows, ...blocks(1, 100, 'New')];
  let release, phase = 'initial';
  const c = chat(() => {
    if (phase === 'pending') return new Promise(resolve => { release = resolve; });
    if (phase === 'tail') return page(blocks(1, 100, 'New'), 100, 200);
    return phase === 'follow' ? page(newRows, 0, 200) : page(oldRows);
  }, true);
  await c.load('latest');
  const visible = ids(c), renderedBefore = rendered(c), readingNode = c.list.querySelectorAll('.chat-message')[0];
  assert.equal(renderedBefore.length, 300); assert.equal(renderedBefore[0].id, 'Block0');
  phase = 'pending'; const loading = c.latest();
  c.stuck = false; c.scroller.scrollTop = 0;
  const bottoms = c.bottoms, renders = c.renders.length;
  release(page(newRows, 0, 200)); await loading;
  assert.deepEqual(ids(c), visible); assert.deepEqual(rendered(c), renderedBefore);
  assert.equal(c.list.querySelectorAll('.chat-message')[0], readingNode);
  assert.equal(c.scroller.scrollTop, 0); assert.equal(c.stuck, false);
  assert.equal(c.bottoms, bottoms); assert.equal(c.renders.length, renders); assert.equal(c.jump.hidden, false);
  assert.equal(c.end, 100); assert.equal(c.windowPage.end, 100); assert.equal(c.tailEnd, 100);
  phase = 'tail'; await c.load('tail');
  assert.equal(c.calls.at(-1).after, 100); assert.deepEqual(ids(c), visible);
  assert.deepEqual(rendered(c), renderedBefore); assert.equal(c.end, 100); assert.equal(c.tailEnd, 200);
  phase = 'follow'; await c.latest();
  assert.equal(rendered(c).length, 300); assert.equal(rendered(c)[0].id, 'Block1');
  assert.equal(rendered(c).at(-1).id, 'New0'); assert.equal(c.end, 200);
  assert.equal(c.scroller.scrollTop, 999); assert.equal(c.stuck, true);
});

test('session replacement restores follow-bottom after a detached latest view', async () => {
  let fresh = false;
  const c = chat(() => fresh ? page(blocks(2, 0, 'Fresh'), 0, 20, false, { session: 'two', engine: 'claude' }) : page(blocks(4)));
  await c.load('latest'); c.stuck = false; c.scroller.scrollTop = 43;
  fresh = true; await c.load('latest');
  assert.equal(c.scroller.scrollTop, 999); assert.equal(c.stuck, true);
  assert.equal(c.identity.session, 'two'); assert.equal(c.items.has('Fresh1'), true);
});

test('history replacement keeps its top anchor', async () => {
  const c = chat(() => page(blocks(601)));
  await c.load('latest'); c.stuck = false; c.scroller.scrollTop = 43;
  await c.load('before');
  assert.equal(c.scroller.scrollTop, 0); assert.equal(c.stuck, false); assert.equal(c.mode, 'history');
});

test('detached polling scans new pages once without advancing the displayed cursor', async () => {
  let latestLoaded = false;
  const c = chat(q => q.after === 100 ? page(blocks(901, 100, 'New'), 100, 200, true)
    : q.after === 200 ? page([], 200, 250, true)
    : q.after === 250 ? page(blocks(2, 250, 'Last'), 250, 300)
    : q.after === 300 ? page([], 300, 300)
    : latestLoaded ? page([...blocks(901, 100, 'New'), ...blocks(2, 250, 'Last')], 100, 300, false)
    : page(blocks(4)));
  c.active = c.visible = true;
  await c.load('latest'); latestLoaded = true; c.stuck = false;
  const visible = ids(c), top = c.scroller.scrollTop;
  for (let i = 0; i < 4; i++) await c.poll();
  assert.deepEqual(c.calls.slice(1).map(q => q.after), [100, 200, 250, 300]);
  assert.deepEqual(ids(c), visible);
  assert.equal(c.end, 100); assert.equal(c.windowPage.end, 100);
  assert.equal(c.scroller.scrollTop, top); assert.equal(c.jump.hidden, false);
  // Resuming at bottom when >1 page behind (newer:true) skips stale intermediate crawl and jumps straight to latest.
  c.stuck = true;
  await c.poll();
  assert.equal(c.calls.at(-1).after, 100);
  assert.equal(c.end, 100, 'stale intermediate page with newer:true is not rendered');
  assert.equal(c.pendingJumpLatest, true);
  assert.equal(c.pollDelay, 0);
  await c.poll();
  assert.deepEqual({ ...c.calls.at(-1) }, {});
  assert.equal(c.end, 300);
  assert.equal(ids(c).at(-1), 'Last1');
  assert.equal(c.windowPage.items.filter(it => it.id.startsWith('New')).length, 901);
});

test('an in-flight scanned page never skips undisplayed records when following resumes', async t => {
  for (const detachAgain of [false, true]) await t.test(detachAgain ? 'scrolls back up before the response' : 'remains at the bottom', async () => {
    let release, waiting = false, loaded = false;
    const c = chat(q => {
      if (q.after === 200 && !waiting) { waiting = true; return new Promise(resolve => { release = resolve; }); }
      if (q.after === 100) return page(blocks(2, 100, 'First'), 100, 200, true);
      return loaded ? page([...blocks(2, 100, 'First'), ...blocks(2, 200, 'Second')], 100, 300, false) : page(blocks(4));
    });
    c.active = c.visible = true;
    await c.load('latest'); loaded = true; c.stuck = false; await c.poll();
    const pending = c.poll(); c.stuck = true;
    if (detachAgain) c.stuck = false;
    release(page(blocks(2, 200, 'Second'), 200, 300)); await pending;
    assert.equal(c.end, 100); assert.deepEqual(ids(c), blocks(4).map(it => it.id));
    c.stuck = true; await c.poll();
    assert.equal(c.calls.at(-1).after, 100);
    assert.equal(c.pendingJumpLatest, true);
    assert.equal(c.pollDelay, 0);
    await c.poll();
    assert.deepEqual({ ...c.calls.at(-1) }, {});
    assert.equal(c.end, 300);
    assert.ok(c.items.has('First0') && c.items.has('First1'), 'undisplayed First records are included, never skipped');
    assert.equal(ids(c).at(-1), 'Second1');
  });
});

test('jumping to latest cancels a scanned response without restoring its old cursor', async () => {
  let release, replaced = false;
  const c = chat(q => {
    if (q.after === 200) return new Promise(resolve => { release = resolve; });
    if (q.after === 100) return page(blocks(3, 100, 'Pending'), 100, 200);
    return replaced ? page(blocks(2, 0, 'Current'), 0, 50) : page(blocks(4));
  });
  c.active = c.visible = true;
  await c.load('latest'); c.stuck = false; await c.poll();
  const scanned = c.poll(); replaced = true; await c.latest();
  release(page(blocks(2, 200, 'Stale'), 200, 300)); await scanned;
  assert.deepEqual(ids(c), ['Current0', 'Current1']); assert.equal(c.end, 50);
  c.stuck = false; await c.poll();
  assert.equal(c.calls.at(-1).after, 50);
  assert.deepEqual(ids(c), ['Current0', 'Current1']);
});

test('409 on the scanned cursor clears pending history and polls the current native session', async () => {
  let phase = 'old';
  const c = chat(q => {
    if (phase === 'truncated') throw Object.assign(Error('truncated'), { status: 409 });
    if (phase === 'fresh') return page(blocks(2, 0, 'Fresh'), 0, 50, false, { session: 'two' });
    return 'after' in q ? page(blocks(3, 100, 'New'), 100, 200) : page(blocks(4));
  });
  c.active = c.visible = true;
  await c.load('latest'); c.stuck = false; await c.poll();
  phase = 'truncated'; await c.poll();
  assert.equal(c.calls.at(-1).after, 200);
  assert.equal(c.identity, null); assert.equal(c.windowPage.end, 0); assert.equal(c.items.size, 0);
  phase = 'fresh'; await c.poll();
  assert.deepEqual({ ...c.calls.at(-1) }, {});
  assert.deepEqual(ids(c), ['Fresh0', 'Fresh1']); assert.equal(c.end, 50);
});

test('view visibility and history navigation preserve the native polling cursor contract', async () => {
  const c = chat(q => 'after' in q ? page(blocks(3, 100, 'New'), 100, 200) : page(blocks(601)));
  c.active = c.visible = true;
  await c.load('latest'); c.stuck = false; await c.poll();
  const calls = c.calls.length;
  c.active = false; await c.poll(); assert.equal(c.calls.length, calls);
  c.active = true; c.visible = false; await c.poll(); assert.equal(c.calls.length, calls);
  c.visible = true; await c.poll(); assert.equal(c.calls.at(-1).after, 200);
  assert.equal(c.end, 100);
  await c.load('before'); assert.equal(c.mode, 'history');
  await c.load('after'); assert.equal(c.mode, 'latest');
  c.stuck = true; await c.poll(); assert.equal(c.calls.at(-1).after, 100);
  await c.latest(); assert.deepEqual({ ...c.calls.at(-1) }, {});
});

test('sending while detached resumes from displayed records without skipping pending replies', async () => {
  Object.assign(context, { activeHostID: () => 'fixture-host', cleanText: value => value, newAttemptID: () => 'attempt', LINK_WAIT_MS: 0, chatReceiptStatus: () => 'sent' });
  const deliveries = [];
  context.setChatDelivery(async request => { deliveries.push(request.text); return { ok: true }; });
  const c = chat(q => 'after' in q ? page(blocks(3, 100, 'New'), 100, 200) : page(blocks(4)));
  c.active = c.visible = true; c.p.hostID = 'fixture-host';
  c.attachments = []; c.focus = c.resizeInput = c.renderAttachments = () => {};
  await c.load('latest'); c.stuck = false; await c.poll();
  c.input.value = 'follow this reply'; c.sendBtn.disabled = false;
  let resumed; const poll = c.poll.bind(c); c.poll = () => resumed = poll();
  await c.send(); await resumed;
  assert.deepEqual(deliveries, ['follow this reply']);
  assert.equal(c.calls.at(-1).after, 100);
  assert.equal(c.end, 200); assert.equal(ids(c).at(-1), 'New2');
  assert.equal(c.input.value, '');
});

test('409 clears old local pages and resets history polling to the new session', async () => {
  let phase = 'old';
  const c = chat(() => {
    if (phase === 'conflict') throw Object.assign(Error('changed'), { status: 409 });
    return phase === 'old' ? page(blocks(901)) : page(blocks(2, 0, 'Fresh'), 0, 50, false, { session: 'two' });
  });
  await c.load('latest'); await c.load('before');
  phase = 'conflict'; await c.load('latest');
  assert.equal(c.identity, null); assert.equal(c.items.size, 0);
  assert.deepEqual(c.renders.at(-1), []);
  assert.equal(c.earlier.hidden, true); assert.equal(c.next.hidden, true);
  assert.equal(c.mode, 'latest');
  phase = 'new'; await c.load('before');
  assert.deepEqual(ids(c), ['Fresh0', 'Fresh1']);
  assert.equal(c.calls.at(-1).session, undefined);
  assert.equal(c.earlier.hidden, true);
});

test('identity replacement invalidates cached blocks even on a tail response', async () => {
  let fresh = false;
  const c = chat(() => fresh ? page(blocks(1, 0, 'Fresh'), 0, 20, false, { session: 'two' }) : page(blocks(601)));
  await c.load('latest'); fresh = true; c.stuck = false; await c.load('tail');
  assert.deepEqual(ids(c), ['Fresh0']);
  assert.equal(c.earlier.hidden, true); assert.equal(c.end, 20);
});

test('stale asynchronous responses cannot repopulate a cancelled read', async () => {
  let finish;
  const c = chat(() => new Promise(resolve => { finish = resolve; }));
  const loading = c.load('latest'); c.cancelRead();
  finish(page(blocks(901))); await loading;
  assert.equal(c.items.size, 0); assert.equal(c.identity, undefined);
});

test('empty polls preserve the final partial local page and scroll position', async () => {
  let empty = false;
  const c = chat(q => empty ? page([], 200, 220) : 'after' in q ? page(blocks(901, 100), 100, 200) : page(blocks(1, 0, 'Older'), 0, 100, true));
  await c.load('latest');
  await c.load('after'); await c.load('after'); await c.load('after'); await c.load('after');
  assert.equal(c.items.size, 1);
  const visible = ids(c), top = c.scroller.scrollTop;
  empty = true; await c.load('tail');
  assert.deepEqual(ids(c), visible); assert.equal(c.scroller.scrollTop, top);
  assert.equal(c.end, 220);
});

test('polling evicts complete old records and retains only a visible boundary record', () => {
  const w = new ChatWindow();
  w.read(page(blocks(901)), 'latest');
  w.read(page(blocks(301, 100, 'Next'), 100, 200), 'tail');
  assert.equal(w.start, 100);
  assert.equal(w.items.length, 301, 'the preceding oversized record has been evicted');
  for (let i = 2; i < 1002; i++) w.read(page(blocks(2, i * 100, `Tail${i}-`), i * 100, (i + 1) * 100), 'tail');
  assert.equal(w.visible.length, 300);
  assert.ok(w.items.length <= 301, 'cached whole-record prefix does not accumulate pages');
  assert.ok(w.start > 0);
});

test('exact seek reaches a middle block at byte zero and ignores repeated text', async () => {
  const items = blocks(901).map(it => ({ ...it, text: 'repeated' }));
  const c = chat(() => page(items));
  await c.load('latest');
  await c.locateMessage(items[400], 'repeated');
  assert.deepEqual({ ...c.calls.at(-1) }, { around: 0, session: identity.session });
  assert.equal(c.mode, 'history'); assert.equal(c.items.size, 300);
  assert.ok(c.items.has('Block400')); assert.equal(ids(c)[0], 'Block300');
  assert.equal(c.windowPage.seek('Block400', 1), false);
  assert.equal(c.windowPage.seek('missing', 0), false);
});

test('history location, latest return and around 409 all rearm polling', async () => {
  let conflict = false;
  const c = chat(q => {
    if ('around' in q && conflict) throw Object.assign(Error('changed'), { status: 409 });
    return page(blocks(601));
  });
  c.active = c.visible = true;
  await c.load('latest'); await c.locateMessage(blocks(601)[30]);
  assert.ok(c.timer); assert.equal(c.mode, 'history');
  const historyTimer = c.timer;
  await c.latest();
  assert.notEqual(c.timer, historyTimer); assert.ok(!c.timer._destroyed);
  conflict = true; await c.locateMessage(blocks(601)[30]);
  assert.equal(c.identity, null); assert.equal(c.mode, 'latest');
  assert.ok(!c.timer._destroyed, '409 schedules a fresh latest read');
});

test('UX-07 (F-04): same-ID resume on cursored tail re-fetches {} without blanking and handles re-fetch errors cleanly', async () => {
  const pid1 = { engine: 'claude', session: 'same-id', pid: 101, start: '1', started: '2026-01-01T00:00:01Z' };
  const pid2 = { engine: 'claude', session: 'same-id', pid: 202, start: '2', started: '2026-01-01T00:00:02Z' };
  let phase = 'pid1';
  const c = chat(q => {
    if (phase === 'pid1') return page(blocks(3, 0, 'Msg'), 0, 100, false, pid1);
    if (phase === 'pid2') {
      // Cursored tail after offset 100 returns empty items; un-cursored {} returns full latest history!
      if ('after' in q) return page([], 100, 100, false, pid2);
      return page(blocks(3, 0, 'Msg'), 0, 100, false, pid2);
    }
    if (phase === 'pid3-err') {
      if ('after' in q) return page([], 100, 100, false, { ...pid2, pid: 303 });
      throw Error('network glitch on refetch');
    }
    return page(blocks(2, 0, 'Recovered'), 0, 50, false, { ...pid2, pid: 303 });
  });
  await c.load('latest');
  assert.deepEqual(ids(c), ['Msg0', 'Msg1', 'Msg2']);
  phase = 'pid2';
  await c.load('tail');
  assert.deepEqual(ids(c), ['Msg0', 'Msg1', 'Msg2'], 'same-ID resume must not blank chat');
  assert.equal(c.identity.pid, 202);
  assert.deepEqual({ ...c.calls.at(-1) }, {}, 're-fetched without cursor');

  // If the un-cursored re-fetch fails, session is invalidated cleanly so next poll requests {} (not after: 0).
  phase = 'pid3-err';
  await c.load('tail');
  assert.equal(c.identity, null);
  assert.equal(c.end, 0);
  phase = 'recover';
  await c.load(c.identity ? 'tail' : 'latest');
  assert.deepEqual({ ...c.calls.at(-1) }, {});
  assert.deepEqual(ids(c), ['Recovered0', 'Recovered1']);
});

test('BUG-10: ChatWindow deduplicates Claude queued_command + user prompts across tail polls and cleans up on eviction', () => {
  const w = new ChatWindow();
  const queued = { id: 'cmd-uuid-1', offset: 100, type: 'message', role: 'user', text: 'do the task' };
  const reply1 = { id: 'asst-1', offset: 200, type: 'message', role: 'assistant', text: 'working' };
  assert.equal(w.read({ items: [queued, reply1], start: 100, end: 300, newer: false }, 'latest'), true);

  // Later tail poll delivers the user turn with a :0 block suffix at a higher offset: ignored.
  const dupSuffix = { id: 'cmd-uuid-1:0', offset: 500, type: 'message', role: 'user', text: 'do the task' };
  assert.equal(w.read({ items: [dupSuffix], start: 300, end: 600, newer: false }, 'tail'), false);
  assert.deepEqual(w.items, [queued, reply1]);
  assert.equal(w.items[0].offset, 100);
  assert.equal(w.end, 600);

  // Later tail poll delivers the exact same user ID at a higher offset: also ignored, preserving original offset.
  const dupExact = { id: 'cmd-uuid-1', offset: 700, type: 'message', role: 'user', text: 'do the task' };
  assert.equal(w.read({ items: [dupExact], start: 600, end: 800, newer: false }, 'tail'), false);
  assert.equal(w.items.length, 2);
  assert.equal(w.items[0], queued);
  assert.equal(w.items[0].offset, 100);

  // Multi-block single user record (same offset) keeps all blocks, and record:* IDs never collide.
  const mb0 = { id: 'cmd-uuid-2:0', offset: 800, type: 'message', role: 'user', text: 'part A' };
  const mb1 = { id: 'cmd-uuid-2:1', offset: 800, type: 'message', role: 'user', text: 'part B' };
  const rec1 = { id: 'record:900:0', offset: 900, type: 'message', role: 'user', text: 'codex 1' };
  const rec2 = { id: 'record:1000:0', offset: 1000, type: 'message', role: 'user', text: 'codex 2' };
  assert.equal(w.read({ items: [mb0, mb1, rec1, rec2], start: 800, end: 1100, newer: false }, 'tail'), true);
  assert.deepEqual(w.items.map(it => it.id), ['cmd-uuid-1', 'asst-1', 'cmd-uuid-2:0', 'cmd-uuid-2:1', 'record:900:0', 'record:1000:0']);

  // Evicting records containing cmd-uuid-1 and cmd-uuid-2 cleans up tracked base IDs.
  assert.equal(w.read(page(blocks(301, 2000, 'Fill'), 2000, 2100), 'tail'), true);
  assert.equal(w.start, 2000);
  assert.equal(w.userPromptBases.has('cmd-uuid-1'), false);
  assert.equal(w.userPromptBases.has('cmd-uuid-2'), false);
});

test('BUG-10: non-user in-place update with higher offset preserves monotonic slot offset so w.start never jumps forward', () => {
  const w = new ChatWindow();
  // Record 0 (offset 0): 5 blocks; Record 1 (offset 100): 300 blocks (first is tool-0).
  const rec0 = blocks(5, 0, 'Pre');
  const rec1 = [
    { id: 'tool-0', offset: 100, type: 'tool', text: 'v1' },
    ...blocks(299, 100, 'Mid'),
  ];
  assert.equal(w.read({ items: [...rec0, ...rec1], start: 0, end: 200, newer: false }, 'latest'), true);
  // Tail poll updates tool-0 in place with a much higher offset (900) and appends 2 blocks at offset 300.
  const revisedTool = { id: 'tool-0', offset: 900, type: 'tool', text: 'v2' };
  const tailNew = blocks(2, 300, 'After');
  assert.equal(w.read({ items: [revisedTool, ...tailNew], start: 200, end: 1000, newer: false }, 'tail'), true);
  // Pre0..Pre4 (offset 0) evicted; window boundary starts at record offset 100 (NOT 900!).
  assert.equal(w.start, 100, 'backward pagination cursor must stay at 100 and never jump forward to 900');
  assert.equal(w.items[0], revisedTool, 'in-place update still refreshes the item content');
  assert.equal(w.slotOffsets[0], 100, 'slot offset stays monotonic at 100');
});

test('chat-history-send-race-and-pagination-drop: send() and latest() keep history mode until settled without tail cursor corruption', async () => {
  Object.assign(context, { activeHostID: () => 'fixture-host', cleanText: value => value, newAttemptID: () => 'att-h', LINK_WAIT_MS: 0, chatReceiptStatus: () => 'sent' });
  let resolveDeliver, deliverResult = null;
  context.setChatDelivery(() => new Promise(resolve => { resolveDeliver = resolve; }));

  let latestErr = false;
  const c = chat(q => {
    if (q.identity) return { identity, end: 200 };
    if ('before' in q) return page(blocks(3, 0, 'Hist'), 0, 50, true);
    if ('after' in q) return page(blocks(2, 100, 'Tail'), 100, 200, false);
    if (latestErr) throw Error('latest failed');
    return page(blocks(601, 50, 'Lat'), 50, 200, false);
  });
  c.active = c.visible = true; c.p.hostID = 'fixture-host'; c.p.ws = 'ws';
  c.attachments = []; c.focus = c.resizeInput = c.renderAttachments = () => {};

  // Enter history mode (windowPage.later === true).
  await c.load('latest');
  await c.load('before');
  assert.equal(c.mode, 'history');
  assert.equal(c.windowPage.later, true);
  assert.equal(c.stuck, false);

  // 1. Failing latest() must NOT flip mode to 'latest' (preventing poll from tailing history cursor).
  latestErr = true;
  await c.latest();
  assert.equal(c.mode, 'history', 'failed latest() keeps mode=history');
  const callsBeforePoll = c.calls.length;
  await c.poll();
  assert.equal(c.calls.length, callsBeforePoll, 'poll() does not tail while still in history mode');
  latestErr = false;

  // 2. Sending from history keeps mode=history and stuck=false while awaiting delivery; failure stays in history.
  c.stuck = false;
  c.input.value = 'fail from history'; c.sendBtn.disabled = false;
  const failedSend = c.send();
  await new Promise(setImmediate);
  assert.equal(c.mode, 'history', 'mode stays history during send awaits');
  assert.equal(c.stuck, false, 'stuck stays false during history send awaits');
  const callsMidSend = c.calls.length;
  await c.poll();
  assert.equal(c.calls.length, callsMidSend, 'background poll during history send does not issue tail read');
  resolveDeliver({ ok: false, notSent: true, error: 'refused' });
  await failedSend;
  assert.equal(c.mode, 'history', 'failed history send does not jump to latest');
  assert.equal(c.stuck, false);

  // 3. Successful send from history loads latest and transitions to latest mode.
  c.input.value = 'ok from history'; c.sendBtn.disabled = false;
  const okSend = c.send();
  await new Promise(setImmediate);
  assert.equal(c.mode, 'history');
  resolveDeliver({ ok: true, delivered: true });
  await okSend;
  await new Promise(setImmediate);
  assert.equal(c.mode, 'latest', 'successful history send returns to latest');
  assert.equal(c.windowPage.later, false);
  assert.equal(c.stuck, true);
});

test('chat-history-send-race-and-pagination-drop: before/after pagination preempts in-flight tail and keeps polling armed; scanned-cursor catch-up uses 0ms without error spin', async () => {
  let releaseTail, tailSignal = null;
  let tailError = false;
  const c = chat(q => {
    if ('after' in q) {
      if (tailError) throw Error('tail read failed');
      if (q.after === 200) return new Promise(resolve => { releaseTail = resolve; });
      if (q.after === 100) return page(blocks(2, 100, 'Detached'), 100, 200, true);
    }
    return page(blocks(601, 0, 'Block'), 0, 100, false);
  });
  c.active = c.visible = true;
  const scheduled = [];
  const origSchedule = c.schedulePoll.bind(c);
  c.schedulePoll = (...args) => { scheduled.push(args.length ? args[0] : null); return origSchedule(...args); };

  // 1. In-flight tail is preempted by local 'before' pagination click and re-arms polling.
  await c.load('latest');
  c.stuck = false;
  await c.poll(); // scans after:100 -> tailEnd = 200
  scheduled.length = 0;
  const inflightTail = c.poll(); // starts after:200 (held)
  assert.equal(c.loading, true);
  assert.equal(c.loadingDir, 'tail');
  tailSignal = c.controller.signal;

  await c.load('before'); // local windowPage.move('before')
  assert.equal(tailSignal.aborted, true, 'before pagination preempts in-flight tail');
  assert.equal(c.mode, 'history');
  assert.equal(ids(c)[0], 'Block1');
  assert.equal(scheduled.length, 1, 'local windowPage.move re-arms polling');
  assert.equal(scheduled[0], null);
  releaseTail(page(blocks(1, 200, 'Stale'), 200, 300));
  await inflightTail;
  assert.equal(ids(c)[0], 'Block1', 'aborted tail reply cannot overwrite history page');

  // Return locally via 'after' and verify discarded scanned-cursor reply schedules 0ms (not overwritten by poll()).
  await c.load('after');
  assert.equal(c.mode, 'latest');
  c.stuck = false;
  await c.poll(); // after:100 -> tailEnd = 200
  scheduled.length = 0;
  const scannedPoll = c.poll(); // starts after:200 (held)
  c.stuck = true; // user scrolls back to bottom while scanned tail is in flight
  releaseTail(page(blocks(2, 200, 'Second'), 200, 300));
  await scannedPoll;
  assert.deepEqual(scheduled, [0], 'discarded scanned-cursor reply schedules single immediate 0ms catch-up poll');

  // Error on tail schedules normal poll cadence (null), never 0ms spin loop.
  scheduled.length = 0;
  tailError = true;
  await c.poll();
  assert.deepEqual(scheduled, [null], 'tail error keeps normal poll interval without 0ms spin');
});

test('continuous reading crosses ten mixed pages both ways without losing, duplicating or retaining remote records', () => {
  const size = CHAT_WINDOW;
  const rows = Array.from({ length: size * 10 }, (_, n) => {
    const offset = 12 * n;
    const id = `msg-${n}`;
    if (n % 41 === 0) return { id, offset, type: 'message', role: 'user', text: '第' + n + '条 🔍' };
    if (n % 41 === 1 || n < 600) return { id, offset, type: 'message', role: 'assistant', text: '继续 ' + n };
    return { id, offset, type: n % 2 ? 'result' : 'tool', name: 'read_file', call: 't' + Math.floor(n / 2), text: '{}' };
  });
  const w = new ChatWindow();
  const get = (lo, hi) => page(rows.slice(lo, hi), 12 * lo, 12 * hi, hi < rows.length);
  w.read(get(rows.length - size, rows.length), 'latest', true);
  for (const dir of ['before', 'after']) {
    const before = dir === 'before';
    let turns = 0;
    const seen = new Set();
    for (;;) {
      const current = w.visible;
      const lo = current[0].offset / 12;
      const hi = current.at(-1).offset / 12 + 1;
      assert.deepEqual(current, rows.slice(lo, hi), 'visible window is a contiguous interval');
      assert.equal(w.items.length, w.byId.size);
      assert.deepEqual(w.slotOffsets, w.items.map(it => it.offset));
      assert.equal(w.start, w.items[0].offset);
      assert.equal(w.end, w.items.at(-1).offset + 12);
      assert.ok(current.length <= size * 3);
      assert.ok(w.items.length <= size * 4, 'bounded even after advancing a partial page locally');
      for (const row of current) seen.add(row.id);
      if (!(before ? w.older : w.later)) break;
      assert.ok(++turns < 50, 'navigation must make progress');
      if (!w.move(dir, true)) {
        const edge = (before ? w.start : w.end) / 12;
        w.read(before ? get(Math.max(0, edge - size), edge)
          : get(edge, Math.min(rows.length, edge + size)), dir, true);
      }
      assert.ok(before ? w.visible[0].offset < current[0].offset : w.visible.at(-1).offset > current.at(-1).offset);
      assert.ok(w.visible.includes(before ? current[0] : current.at(-1)), 'retain the reading anchor');
    }
    assert.equal(seen.size, rows.length);
  }
  const end = w.end;
  w.read(page([{ type:'message', role:'assistant', text:'新回复', id:'fresh', offset:end }], end, end+19), 'tail', true);
  assert.equal(w.visible.at(-1).id, 'fresh');
  assert.equal(w.end, end+19);
  assert.equal(w.later, false);
});

test('continuous reading preserves record boundaries and resolves an earlier call when its result was on the next page', () => {
  const w = new ChatWindow();
  const result = { id: 'r', type: 'result', call: 'check', offset: 400, text: 'ok' };
  const tool = { id: 'c', type: 'tool', name:'exec_command', call:'check', text: '{"cmd":"pwd"}', offset: 380 };
  w.read(page([result, ...blocks(8, 410)], 400, 500), 'latest', true);
  assert.equal(projectChat(w.visible).orphans, 1);
  const big = blocks(1301, 0, 'wide');
  w.read(page([...big, tool], 0, 400, true), 'before', true);
  assert.equal(projectChat(w.visible).orphans, 0);
  assert.equal(projectChat(w.visible).tools.get(tool).result, result);
  const all = new Set(w.visible);
  while (w.move('before', true)) for (const it of w.visible) all.add(it);
  assert.equal(all.size, big.length + 10);
  assert.equal(w.visible[0], big[0]);
  assert.equal(w.older, false);
  while (w.move('after', true)) assert.ok(w.visible.length <= CHAT_WINDOW * 3);
  assert.equal(w.visible.at(-1).id, 'Block7');
  assert.equal(w.end, 500);
  assert.equal(w.later, false);
});

test('continuous reading deduplicates replayed prompts while preserving their separate blocks and distinct same-text turns', () => {
  const w = new ChatWindow();
  const msg = (id, offset) => ({ type:'message', role:'user', id, offset, text:'重复正文' });
  w.read(page([msg('p:1', 20), msg('p:2', 20), msg('q:1', 40)], 20, 60), 'latest', true);
  w.read(page([msg('p:1', 0), msg('p:2', 0)], 0, 20, true), 'before', true);
  assert.deepEqual(w.visible.map(it => [it.id, it.offset]), [['p:1',0], ['p:2',0], ['q:1',40]]);
  w.read(page([msg('q:2', 65), msg('r:1', 70)], 60, 90), 'tail', true);
  assert.deepEqual(w.visible.map(it => it.id), ['p:1', 'p:2', 'q:1', 'r:1']);
  assert.equal(w.userPromptBases.get('p').count, 2);
});

test('conversation backfill keeps the newest reply and does not detach the live cursor even when the third page overflows', () => {
  const w = new ChatWindow();
  const rows = Array.from({ length: 1200 }, (_, i) => ({
    id: 'b-' + i, offset: 8 * i,
    type: i % 30 ? i % 2 ? 'thinking' : 'tool' : 'message',
    role: i % 150 === 0 ? 'user' : 'assistant',
  }));
  const batch = end => page(rows.slice(end - 300, end), 8 * (end - 300), end * 8, end < 1200);
  w.read(batch(1200), 'latest', true);
  assert.ok(w.canFill);
  w.read(batch(900), 'fill', true);
  assert.ok(w.canFill);
  w.read(batch(600), 'fill', true);
  assert.equal(w.canFill, false);
  assert.equal(w.later, false);
  assert.equal(w.visible.at(-1), rows.at(-1));
  assert.ok(w.visible.includes(rows[450]));
  assert.equal(w.end, 9600);
  assert.equal(w.start, w.visible[0].offset);
  assert.equal(w.byId.size, w.visible.length);
  assert.equal(w.items.length, w.visible.length);
  const more = rows.filter(it => it.offset < w.start);
  w.read(page(more, 0, w.start, true), 'before', true);
  assert.equal(w.visible[0], rows[0]);
  assert.equal(w.older, false);
});

test('do not backfill full text pages or huge raw records', () => {
  const w = new ChatWindow();
  w.read(page(blocks(300, 42), 42, 60), 'latest', true);
  assert.equal(w.canFill, false);
  w.read(page([{ id: 'image', type:'message', offset: 60 }], 60, 5 * 1024 * 1024), 'latest', true);
  assert.equal(w.canFill, false);
});

test('prepending earlier turns and steps retains surviving chat-turn DOM nodes and avoids middle-zone edge ping-pong', async () => {
  const tailItems = [
    { id: 't2-step2', offset: 60, type: 'message', role: 'assistant', phase: 'commentary', text: 'checking' },
    { id: 't2-final', offset: 70, type: 'message', role: 'assistant', text: 'final answer' },
  ];
  const earlierItems = [
    { id: 'u1', offset: 0, type: 'message', role: 'user', text: 'first question' },
    { id: 't1-final', offset: 10, type: 'message', role: 'assistant', text: 'first answer' },
    { id: 'u2', offset: 30, type: 'message', role: 'user', text: 'second question' },
    { id: 't2-step1', offset: 40, type: 'message', role: 'assistant', phase: 'commentary', text: 'starting' },
  ];
  const c = chat(q => q.before === 60 ? page(earlierItems, 0, 60, true) : page(tailItems, 60, 100), true);
  Object.defineProperty(c, 'sessionMode', { value: true });
  Object.defineProperty(c, 'continuousHistory', { value: true });
  await c.load('latest');
  const initialTurns = c.list.children.filter(el => el.matches('.chat-turn'));
  assert.equal(initialTurns.length, 1);
  const keptTurn = initialTurns[0];
  const keptFinalMsg = keptTurn.querySelectorAll('.chat-message').at(-1);
  assert.equal(keptFinalMsg.textContent, 'final answer');

  // Prepending earlier prompts + the first half of turn 2 moves turn 2 from groups[0] to groups[3],
  // yet must keep the exact same .chat-turn container and existing final answer DOM node.
  await c.load('before');
  const afterTurns = c.list.children.filter(el => el.matches('.chat-turn'));
  assert.equal(afterTurns.length, 2);
  assert.equal(afterTurns[1], keptTurn, 'existing assistant turn container must not tear down and rebuild');
  assert.equal(afterTurns[1].querySelectorAll('.chat-message').at(-1), keptFinalMsg, 'existing message node must stay mounted');

  // Identical overlapping records merged into ChatWindow preserve object identity.
  const w = new ChatWindow();
  const orig = { id: 'same-1', offset: 10, type: 'message', role: 'assistant', text: 'hello' };
  w.read(page([orig], 10, 20), 'latest', true);
  w.read(page([{ id: 'same-1', offset: 10, type: 'message', role: 'assistant', text: 'hello' }], 10, 20), 'tail', true);
  assert.equal(w.items[0], orig, 'identical re-read item preserves object identity');

  // Bidirectional edge deadband: with both earlier and next available and maxScroll=240,
  // scrolling in the middle (scrollTop=120) triggers neither edge.
  let edgeReads = 0;
  c.earlier.hidden = false;
  c.next.hidden = false;
  c.canPoll = () => true;
  c.scroller = { scrollTop: 120, scrollHeight: 840, clientHeight: 600, getBoundingClientRect: () => ({ top: 0 }) };
  c.readEdge = () => { edgeReads++; };
  c.approachEdge(true);
  c.approachEdge(false);
  assert.equal(edgeReads, 0, 'middle deadband must not trigger before/after window slides');
});

