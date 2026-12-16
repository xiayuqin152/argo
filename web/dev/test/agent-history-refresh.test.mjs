import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as history from '../../js/agent-history-model.js';
import { vaultKey } from '../../js/session-vault-model.js';

const settle = async () => { for (let i = 0; i < 8; i++) await Promise.resolve(); };
const result = (title, extra = {}) => ({ sessions: [{ id: 'session', source: 'native', engine: 'codex', ws: 'w1', project: 'p1', title, firstPrompt: 'old prompt', messages: 1 }], total: 1, scan: {}, ...extra });

// The shipped panel, its row model, lifecycle and event handlers run together.
// Only the DOM/clock/API boundary is replaced; no browser or extra feed opens.
function fixture() {
  let occluded = false;
  class Element {
    constructor(selector) { this.selector = selector; this.children = []; this.dataset = {}; this.isConnected = true; this.value = ''; this.classList = { toggle() {} }; }
    append(...children) { this.children.push(...children); }
    replaceChildren(...children) { this.children = children.flat(Infinity); }
    setAttribute(name, value) { this[name] = value; }
    closest() { return occluded ? this : null; }
    querySelectorAll() { return []; }
    focus() {}
    get textContent() { return this.children.map(n => n instanceof Element ? n.textContent : String(n ?? '')).join(''); }
    set textContent(text) { this.children = [text]; }
  }
  const h = (selector, attrs, ...children) => {
    if (!attrs || attrs instanceof Element || Array.isArray(attrs) || typeof attrs !== 'object') { children.unshift(attrs); attrs = {}; }
    const node = Object.assign(new Element(selector), attrs);
    node.replaceChildren(...children.filter(v => v != null && v !== false));
    return node;
  };
  let now = 0, timerId = 0, host = 'a', panel = 'history';
  const timers = new Map(), events = new Map(), listeners = new Map(), reads = [];
  const bus = {
    on(name, fn) { if (!events.has(name)) events.set(name, []); events.get(name).push(fn); },
    emit(name, value) { for (const fn of events.get(name) || []) fn(value); },
  };
  const caches = new Map([['a', new Map([['w1', [{ run: 'run', ws: 'w1', title: 'old' }]]])], ['b', new Map()]]);
  const app = { wsId: 'w1', ws: { projectId: 'p1' }, workspaces: [{ id: 'w1', projectId: 'p1' }, { id: 'w2', projectId: 'p2' }],
    agents: new Map([['run', { run: 'run', ws: 'w1', title: 'old' }]]), agentsByWs: { bound: id => caches.get(id) } };
  const document = { hidden: false, addEventListener: (name, fn) => listeners.set(name, fn) };
  const context = {
    ...history, vaultKey, h, bus, app, document, AbortController, activeHostID: () => host,
    morph: (parent, children) => parent.replaceChildren(...children),
    apiFor: hostID => ({ sessionVault(query, signal) {
      let resolve, reject;
      const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
      reads.push({ hostID, query, signal, resolve, reject });
      return promise;
    } }),
    hostDirectory: () => ({ list: () => [{ id: 'a', name: 'A' }, { id: 'b', name: 'B', kind: 'remote' }] }),
    cachedProfiles: () => [], refreshProfiles: async () => [], icon: () => '', cliLogo: () => '', timeTag: () => null,
    sessionDragAttrs: () => ({}), sessionFavoriteButton: () => null, toast() {},
    rightPanel: () => panel, setRightPanel: value => { panel = value; bus.emit('right-panel', value); },
    setTimeout(fn, delay = 0) { timers.set(++timerId, { fn, at: now + delay }); return timerId; }, clearTimeout: id => timers.delete(id),
  };
  // Reuse the production event coalescer with a deterministic clock.
  const util = fs.readFileSync(new URL('../../js/util.js', import.meta.url), 'utf8');
  const soon = util.match(/^export const soon = .*;$/m)[0].replace('export ', '');
  const source = fs.readFileSync(new URL('../../js/agent-history.js', import.meta.url), 'utf8').replace(/^import [^;]*;\n/gm, '').replace(/^export /gm, '');
  vm.runInNewContext(soon + '\n' + source + '\nthis.init = initAgentHistoryPanel;', context);
  // Register main's actual settings listener before history's, matching the
  // shipped page: open and close update the panel before history reads its visibility.
  const main = fs.readFileSync(new URL('../../js/main.js', import.meta.url), 'utf8');
  const settingsStart = main.indexOf("bus.on('settings-visibility',");
  const settingsListener = main.slice(settingsStart, main.indexOf('\n});', settingsStart) + '\n});'.length);
  vm.runInNewContext(settingsListener, {
    bus, mainEl: { classList: { toggle(name, on) { if (name === 'settings-active') occluded = on; } } },
    settingsEl: {}, applyLayout() {},
    requestAnimationFrame: fn => fn(), term: { refitAll() {} },
  });
  const root = new Element('root');
  context.init(root);
  bus.emit('right-panel', 'history');
  const findAll = (node, selector) => [node, ...node.children.filter(n => n instanceof Element).flatMap(n => findAll(n, () => true))]
    .filter(n => typeof selector === 'function' ? selector(n) : n.selector === selector);
  const find = (node, selector) => findAll(node, selector)[0];
  return {
    app, bus, caches, document, reads, root,
    advance(ms = 100) {
      const end = now + ms;
      for (;;) {
        const next = [...timers].filter(([, t]) => t.at <= end).sort((a, b) => a[1].at - b[1].at)[0];
        if (!next) break;
        timers.delete(next[0]); now = next[1].at; next[1].fn();
      }
      now = end;
    },
    async answer(title, extra) { reads.at(-1).resolve(result(title, extra)); await settle(); },
    hide(hidden) { document.hidden = hidden; listeners.get('visibilitychange')?.(); },
    chooseHost(id) { const select = find(root, 'select.ahp-host'); select.value = id; select.onchange(); },
    chooseScope(label) { find(root, node => node.selector === 'button.ahp-scope-btn' && node.textContent === label).onclick(); },
    chooseWorkspace(id) { app.wsId = id; app.ws = { projectId: app.workspaces.find(w => w.id === id).projectId }; bus.emit('workspace'); },
    search(query) { const input = find(root, 'input.text.ahp-search'); input.value = query; input.oninput(); },
    close() { context.setRightPanel('none'); },
    refresh() { find(root, node => node['aria-label'] === '刷新会话历史').onclick(); },
    more() { find(root, 'button.btn.sm.ahp-more').onclick(); },
    rows: () => findAll(root, 'div.ahp-row'),
    titles: () => findAll(root, 'span.ahp-row-title').map(node => node.textContent),
    select(id) { find(root, node => node.selector === 'div.ahp-row' && node.dataset.session === id).onclick({ target: { closest: () => null } }); },
    occlude(hidden) { occluded = hidden; },
    overlay(name, hidden) { occluded = hidden; bus.emit(name, hidden); },
    settings(open) { bus.emit('settings-visibility', open); },
    open: options => context.openAgentHistory(options),
    title: () => find(root, 'span.ahp-row-title')?.textContent,
    focusHost(id) { host = id; },
  };
}

test('a native title change refreshes the open Vault panel, coalescing ordinary Agent signals', async () => {
  const f = fixture();
  await f.answer('old');
  f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'old', revision: 'state-only' });
  f.bus.emit('agents'); f.advance();
  assert.equal(f.reads.length, 1, 'unchanged titles must not scan history');
  for (const title of ['new', 'latest native title 👩‍💻']) f.bus.emit('agent-event', { run: 'run', ws: 'w1', title });
  f.app.agents.get('run').title = 'latest native title 👩‍💻';
  f.caches.get('a').get('w1')[0].title = 'latest native title 👩‍💻';
  f.bus.emit('agents-changed'); f.bus.emit('agents');
  f.advance();
  assert.equal(f.reads.length, 2);
  assert.equal(f.reads[1].query.refresh, '1', 'the 30-second Vault snapshot must be invalidated');
  assert.equal(f.reads[1].hostID, 'a');
  await f.answer('latest native title 👩‍💻', { scan: { scanning: true } });
  f.advance(700);
  assert.equal(f.reads.length, 3, 'only the existing in-flight scan completion read runs');
  assert.equal(f.reads[2].query.refresh, undefined);
  await f.answer('latest native title 👩‍💻');
  assert.equal(f.title(), 'latest native title 👩‍💻');
  f.bus.emit('agents'); f.bus.emit('agents-changed'); f.advance(60_000);
  assert.equal(f.reads.length, 3, 'ordinary state/clock events add neither scans nor polling');
});

test('hidden title invalidation waits for visibility; a different workspace does not refresh this panel', async () => {
  const f = fixture();
  await f.answer('old');
  f.hide(true);
  f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'argo' });
  f.advance();
  assert.equal(f.reads.length, 1);
  f.hide(false);
  assert.equal(f.reads.length, 2);
  assert.equal(f.reads[1].query.refresh, '1');
  await f.answer('argo');
  assert.equal(f.title(), 'argo');
  f.bus.emit('agent-event', { run: 'other', ws: 'w2', title: 'another workspace' });
  f.advance();
  assert.equal(f.reads.length, 2);
});

test('background host snapshots refresh only their own visible history and manual clears follow the resolved title', async () => {
  const f = fixture();
  await f.answer('old');
  f.caches.get('b').set('w1', [{ run: 'run', ws: 'w1', title: 'remote native' }]);
  f.bus.emit('agents-host', { hostID: 'b', wsID: 'w1' }); f.advance();
  assert.equal(f.reads.length, 1);
  f.chooseHost('b');
  assert.equal(f.reads[1].hostID, 'b');
  assert.equal(f.reads[1].query.refresh, '1');
  await f.answer('remote native');
  f.app.agents.get('run').title = 'argo';
  f.bus.emit('agents-changed'); f.advance();
  assert.equal(f.reads.length, 2, 'the focused host rename cannot refresh a pinned remote panel');
  f.chooseHost('a');
  await f.answer('argo');
  f.app.agents.get('run').title = 'restored full native title';
  f.bus.emit('agents-changed'); f.advance();
  assert.equal(f.reads.at(-1).query.refresh, '1');
  await f.answer('restored full native title');
  assert.equal(f.title(), 'restored full native title');
});

test('all-scope title bursts merge workspaces and a late old read cannot replace the new title', async () => {
  const f = fixture();
  const old = f.reads[0];
  f.chooseScope('全部');
  await f.answer('old');
  f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'first changed' });
  f.bus.emit('agent-event', { run: 'other', ws: 'w2', title: 'second changed' });
  f.advance();
  assert.equal(f.reads.length, 3, 'one merged refresh follows the scope change');
  assert.equal(f.reads[2].query.refresh, '1');
  assert.equal(f.reads[2].query.ws, undefined);
  await f.answer('full native title');
  old.resolve(result('stale title')); await settle();
  assert.equal(f.title(), 'full native title');
  assert.equal(old.signal.aborted, true);
});

test('failed or hidden title refreshes retain invalidation for the next visible read', async () => {
  const f = fixture();
  await f.answer('old');
  f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'new' }); f.advance();
  f.reads.at(-1).reject(new Error('fixture offline')); await settle();
  f.bus.emit('right-panel', 'history');
  assert.equal(f.reads.at(-1).query.refresh, '1', 'retry must still bypass the stale snapshot');
  f.hide(true);
  await f.answer('new', { scan: { scanning: true } });
  f.hide(false);
  assert.equal(f.reads.at(-1).query.refresh, '1', 'an ignored hidden response does not consume the title notification');
  await f.answer('new');
  assert.equal(f.title(), 'new');
  f.advance(60_000);
  assert.equal(f.reads.length, 4, 'errors do not create a retry/poll loop');
});

test('a delayed unchanged card cache cannot turn ordinary state events into repeated history scans', async () => {
  const f = fixture();
  await f.answer('old');
  f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'native ahead of cards' }); f.advance();
  await f.answer('native ahead of cards');
  for (let i = 0; i < 3; i++) {
    // The native feed can arrive before the debounced card listing refresh.
    f.bus.emit('agents');
    f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'native ahead of cards', revision: String(i) });
    f.advance();
  }
  assert.equal(f.reads.length, 2, 'unchanged cached cards and state-only revisions do not invalidate titles');
  f.caches.get('a').get('w1')[0].title = 'native ahead of cards';
  f.bus.emit('agents'); f.advance();
  assert.equal(f.reads.length, 2, 'the eventual card acknowledgement adds no second scan');
});

test('scope replacements inherit an unfinished title refresh before its delayed AbortError', async () => {
  for (const scope of ['项目', '全部']) {
    const f = fixture();
    await f.answer('old');
    f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'new native title' }); f.advance();
    const interrupted = f.reads.at(-1);
    f.chooseScope(scope);
    const replacement = f.reads.at(-1);
    assert.equal(interrupted.signal.aborted, true);
    await f.answer(replacement.query.refresh === '1' ? 'new native title' : 'old');
    interrupted.reject(Object.assign(new Error('delayed abort'), { name: 'AbortError' })); await settle();
    f.bus.emit('agents'); f.bus.emit('agents-changed'); f.advance(60_000);
    assert.equal(f.title(), 'new native title', 'the replacement must bypass the stale snapshot without waiting for another event');
    assert.equal(replacement.query.refresh, '1');
    assert.equal(f.reads.length, 3, 'a consumed notification adds no retry or force loop');
    f.chooseScope('工作区');
    assert.equal(f.reads.at(-1).query.refresh, undefined, 'the late AbortError cannot resurrect an already consumed invalidation');
    await f.answer('new native title');
  }
});

test('a debounced query replacement receives title invalidation before the aborted read settles', async () => {
  const f = fixture();
  await f.answer('old');
  f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'new native title' }); f.advance();
  const interrupted = f.reads.at(-1);
  f.search('native query'); f.advance(200);
  assert.equal(interrupted.signal.aborted, true);
  assert.equal(f.reads.at(-1).query.q, 'native query');
  assert.equal(f.reads.at(-1).query.refresh, '1', 'query changes must synchronously inherit the unfinished title refresh');
  await f.answer('new native title');
  interrupted.resolve(result('stale ignored response')); await settle();
  assert.equal(f.title(), 'new native title');
  f.search('next query'); f.advance(200);
  assert.equal(f.reads.at(-1).query.refresh, undefined, 'a late stale success cannot restore consumed invalidation either');
  await f.answer('new native title');
  f.bus.emit('agents'); f.bus.emit('agents-changed'); f.advance(60_000);
  assert.equal(f.reads.length, 4);
});

test('an interrupted title refresh stays with its host until returning before AbortError', async () => {
  const f = fixture();
  await f.answer('old');
  f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'new native title' }); f.advance();
  const interrupted = f.reads.at(-1);
  f.chooseHost('b');
  assert.equal(interrupted.signal.aborted, true);
  assert.equal(f.reads.at(-1).query.refresh, undefined, 'host a invalidation must not force host b');
  await f.answer('remote title');
  f.chooseHost('a');
  assert.equal(f.reads.at(-1).query.refresh, '1', 'host a retains invalidation while the old AbortError is pending');
  await f.answer('new native title');
  interrupted.reject(Object.assign(new Error('delayed abort'), { name: 'AbortError' })); await settle();
  f.chooseHost('b');
  assert.equal(f.reads.at(-1).query.refresh, undefined);
  await f.answer('remote title');
  f.chooseHost('a');
  assert.equal(f.reads.at(-1).query.refresh, undefined, 'host a invalidation is consumed exactly once');
  await f.answer('new native title');
  f.advance(60_000);
  assert.equal(f.reads.length, 6);
});

test('workspace replacement leaves unrelated title invalidation pending for its own scope', async () => {
  const f = fixture();
  await f.answer('old');
  f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'new native title' }); f.advance();
  const interrupted = f.reads.at(-1);
  f.chooseWorkspace('w2'); f.advance();
  assert.equal(interrupted.signal.aborted, true);
  assert.equal(f.reads.at(-1).query.ws, 'w2');
  assert.equal(f.reads.at(-1).query.refresh, undefined, 'workspace w2 must not consume w1 invalidation');
  await f.answer('workspace two');
  f.chooseWorkspace('w1'); f.advance();
  assert.equal(f.reads.at(-1).query.refresh, '1', 'returning to w1 must inherit its unfinished refresh synchronously');
  await f.answer('new native title');
  interrupted.resolve(result('stale ignored response')); await settle();
  f.chooseWorkspace('w2'); f.advance();
  assert.equal(f.reads.at(-1).query.refresh, undefined);
  await f.answer('workspace two');
  f.chooseWorkspace('w1'); f.advance();
  assert.equal(f.reads.at(-1).query.refresh, undefined, 'a late response cannot reintroduce w1 invalidation');
  await f.answer('new native title');
  f.advance(60_000);
  assert.equal(f.reads.length, 6);
});

test('a failed title refresh survives retry, close and reopen before the retry AbortError', async () => {
  const f = fixture();
  await f.answer('old');
  f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'new native title' }); f.advance();
  f.reads.at(-1).reject(new Error('fixture offline')); await settle();
  f.chooseScope('项目');
  const retry = f.reads.at(-1);
  assert.equal(retry.query.refresh, '1', 'a failed request keeps the pending title refresh');
  f.close();
  assert.equal(retry.signal.aborted, true);
  f.advance(60_000);
  assert.equal(f.reads.length, 3, 'a closed panel does not retry or poll');
  f.open({ query: 'new query' });
  assert.equal(f.reads.at(-1).query.q, 'new query');
  assert.equal(f.reads.at(-1).query.refresh, '1', 'reopening synchronously inherits the aborted retry notification');
  await f.answer('new native title');
  retry.reject(Object.assign(new Error('delayed abort'), { name: 'AbortError' })); await settle();
  f.chooseScope('全部');
  assert.equal(f.reads.at(-1).query.refresh, undefined);
  await f.answer('new native title');
  assert.equal(f.title(), 'new native title');
  f.bus.emit('agents'); f.bus.emit('agents-changed'); f.advance(60_000);
  assert.equal(f.reads.length, 5, 'success consumes the notification without background retries');
});

const sessions = (count, title = 'old') => Array.from({ length: count }, (_, i) => ({
  ...result(title).sessions[0], id: `s${String(i).padStart(3, '0')}`,
}));

async function answerPage(f, all, scan) {
  const read = f.reads.at(-1), offset = read.query.offset;
  read.resolve({ sessions: all.slice(offset, offset + history.HISTORY_PAGE), total: all.length,
    nextOffset: offset + history.HISTORY_PAGE < all.length ? offset + history.HISTORY_PAGE : 0, scan });
  await settle();
  return read;
}

async function loadedPages(f, all, scan) {
  for (let offset = 0; offset < all.length; offset += history.HISTORY_PAGE) {
    if (offset) f.more();
    assert.equal(f.reads.at(-1).query.offset, offset);
    await answerPage(f, all, scan);
  }
  assert.equal(f.rows().length, all.length);
}

async function answerRange(f, all, scan, offsets = [0, 100]) {
  for (const offset of offsets) {
    assert.equal(f.reads.at(-1).query.offset, offset);
    await answerPage(f, all, scan);
  }
}

test('three loaded pages force only the first title-refresh request and replace one consistent range', async () => {
  const f = fixture(), all = sessions(250);
  await loadedPages(f, all, { scanning: false, generation: 1 });
  f.select('s249');
  const mounted = f.rows(), started = f.reads.length;
  f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'new native title' }); f.advance();
  const updated = [...sessions(10, 'added').map(row => ({ ...row, id: `new-${row.id}` })), ...sessions(250, 'new native title')];
  for (const [offset, generation, scanning] of [[0, 2, true], [100, 2, true], [200, 3, false]]) {
    assert.equal(f.reads.at(-1).query.offset, offset);
    await answerPage(f, updated, { generation, scanning });
    assert.deepEqual(f.rows(), mounted, 'partial or mixed pages leave the mounted range intact');
  }
  assert.equal(f.reads.at(-1).query.offset, 0, 'scan completion restarts from the first page');
  await answerRange(f, updated, { scanning: false, generation: 3 }, [0, 100, 200]);
  assert.equal(f.rows().length, 260);
  assert.equal(new Set(f.rows().map(node => node.dataset.session)).size, 260);
  assert.equal(f.rows().find(node => node.class === 'selected').dataset.session, 's249');
  assert.deepEqual(f.reads.slice(started).map(read => read.query.offset), [0, 100, 200, 0, 100, 200]);
  assert.deepEqual(f.reads.slice(started).map(read => read.query.refresh), ['1', undefined, undefined, undefined, undefined, undefined]);
  const finished = f.reads.length;
  f.advance(60_000);
  assert.equal(f.reads.length, finished, 'a stable completed replacement stops reading');
});

test('two-page generation churn gives each load two passes and yields 700ms without another force', async () => {
  const f = fixture(), all = sessions(150);
  await loadedPages(f, all, { scanning: true, generation: 1 });
  f.select('s149');
  const started = f.reads.length;
  f.refresh();
  for (let round = 0; round < 4; round++) {
    const firstRead = f.reads.length;
    for (let page = 0; page < 4; page++) {
      assert.equal(f.reads.at(-1).query.offset, page % 2 ? 100 : 0);
      await answerPage(f, all, { scanning: round < 3, generation: 2 + round * 4 + page });
    }
    assert.equal(f.reads.length, firstRead + 3, 'each load ends after two changing passes');
    assert.equal(f.rows().length, 150);
    assert.equal(f.rows().find(node => node.class === 'selected').dataset.session, 's149');
    const yielded = f.reads.length;
    f.advance(699);
    assert.equal(f.reads.length, yielded, 'the next load waits for the refresh timer');
    f.advance(1);
    assert.equal(f.reads.length, yielded + 1);
  }
  await answerRange(f, sessions(150, 'stable'), { scanning: false, generation: 18 });
  assert.ok(f.titles().every(title => title === 'stable'));
  assert.equal(f.reads[started].query.refresh, '1');
  assert.ok(f.reads.slice(started + 1).every(read => read.query.refresh === undefined));
  const finished = f.reads.length;
  f.advance(60_000);
  assert.equal(f.reads.length, finished);
});

test('title changes during a two-page scan merge into one follow-up scan after completion', async () => {
  const f = fixture(), all = sessions(150);
  await loadedPages(f, all, { scanning: true, generation: 1 });
  for (const title of ['native one', 'native two']) f.bus.emit('agent-event', { run: 'run', ws: 'w1', title });
  f.advance();
  assert.equal(f.reads.length, 2, 'a title event cannot force the scan already running');
  f.advance(600);
  assert.equal(f.reads.at(-1).query.refresh, undefined);
  await answerPage(f, all, { scanning: true, generation: 2 });
  f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'native latest' }); f.advance();
  assert.equal(f.reads.length, 4, 'the second page keeps ownership while title events coalesce');
  await answerPage(f, all, { scanning: false, generation: 3 });
  await answerRange(f, all, { scanning: false, generation: 3 });
  assert.equal(f.reads.length, 6);
  f.advance();
  assert.equal(f.reads.length, 7);
  assert.equal(f.reads.at(-1).query.refresh, '1', 'completion releases the merged real invalidation');
  const updated = sessions(150, 'native latest');
  await answerRange(f, updated, { scanning: true, generation: 4 });
  assert.ok(f.titles().every(title => title === 'native latest'));
  f.advance(700);
  await answerRange(f, updated, { scanning: false, generation: 4 });
  assert.equal(f.reads.filter(read => read.query.refresh === '1').length, 1);
  const finished = f.reads.length;
  f.advance(60_000);
  assert.equal(f.reads.length, finished);
});

for (const [change, late] of [
  ['hidden', 'response'], ['settings-visibility', 'abort'], ['settings-external', 'response'],
  ['close', 'abort'], ['scope', 'response'], ['query', 'abort'], ['host', 'abort'], ['workspace', 'response'],
]) test(`a second-page title refresh survives ${change} and ignores its late ${late}`, async () => {
  const f = fixture(), all = sessions(150), updated = sessions(150, 'native latest');
  await loadedPages(f, all, { scanning: false, generation: 1 });
  f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'native latest' }); f.advance();
  assert.equal(f.reads.at(-1).query.refresh, '1');
  await answerPage(f, updated, { scanning: false, generation: 2 });
  const interrupted = f.reads.at(-1);
  assert.equal(interrupted.query.offset, 100);
  assert.equal(interrupted.query.refresh, undefined);
  if (change === 'hidden') { f.hide(true); f.hide(false); }
  if (change === 'settings-visibility' || change === 'settings-external') {
    f.overlay(change, true); f.overlay(change, false);
  }
  if (change === 'close') {
    f.close();
    const paused = f.reads.length; f.advance(60_000); assert.equal(f.reads.length, paused);
    f.open();
  }
  if (change === 'scope') f.chooseScope('项目');
  if (change === 'query') { f.search('native'); f.advance(200); }
  if (change === 'host') {
    f.chooseHost('b');
    assert.equal(f.reads.at(-1).query.refresh, undefined, 'host a cannot invalidate host b');
    await f.answer('host b');
    f.chooseHost('a');
  }
  if (change === 'workspace') {
    f.chooseWorkspace('w2'); f.advance();
    assert.equal(f.reads.at(-1).query.refresh, undefined, 'w1 cannot invalidate w2');
    await f.answer('workspace two');
    f.chooseWorkspace('w1'); f.advance();
  }
  assert.equal(interrupted.signal.aborted, true);
  assert.equal(f.reads.at(-1).hostID, 'a');
  assert.equal(f.reads.at(-1).query.refresh, '1', 'the replacement inherits invalidation synchronously');
  const sameQuery = ['hidden', 'settings-visibility', 'settings-external', 'close'].includes(change);
  await answerRange(f, updated, { scanning: false, generation: 3 }, sameQuery ? [0, 100] : [0]);
  assert.equal(f.rows().length, sameQuery ? 150 : 100);
  assert.ok(f.titles().every(title => title === 'native latest'));
  if (late === 'abort') interrupted.reject(Object.assign(new Error('late abort'), { name: 'AbortError' }));
  else interrupted.resolve({ sessions: all.slice(100), total: 150, scan: { scanning: true, generation: 99 } });
  await settle();
  f.chooseScope('全部');
  assert.equal(f.reads.at(-1).query.refresh, undefined, 'late completion cannot restore consumed title invalidation');
  await f.answer('native latest');
  const finished = f.reads.length;
  f.advance(60_000);
  assert.equal(f.reads.length, finished, 'the cancelled page cannot revive a timer or rescan');
});

test('an ignored second-page response returns title invalidation even without an abort event', async () => {
  const f = fixture(), all = sessions(150);
  await loadedPages(f, all, { scanning: false, generation: 1 });
  f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'native latest' }); f.advance();
  await answerPage(f, all, { scanning: false, generation: 2 });
  const ignored = f.reads.at(-1);
  f.occlude(true);
  await answerPage(f, all, { scanning: false, generation: 2 });
  assert.equal(ignored.signal.aborted, false, 'the hidden response exits through the per-page visibility guard');
  f.overlay('settings-visibility', false); f.advance();
  assert.equal(f.reads.at(-1).query.refresh, '1', 'the early return restores ownership for the next visible load');
  await answerRange(f, sessions(150, 'native latest'), { scanning: false, generation: 3 });
  assert.equal(f.rows().length, 150);
  assert.ok(f.titles().every(title => title === 'native latest'));
});

for (const change of ['hidden', 'close', 'scope', 'host', 'workspace']) test(`a real mid-scan title invalidation survives ${change} of the next second-page read`, async () => {
  const f = fixture(), all = sessions(150);
  await loadedPages(f, all, { scanning: true, generation: 1 });
  f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'queued during scan' }); f.advance(700);
  await answerPage(f, all, { scanning: true, generation: 1 });
  const interrupted = f.reads.at(-1);
  assert.equal(interrupted.query.offset, 100);
  assert.equal(interrupted.query.refresh, undefined);
  if (change === 'hidden') { f.hide(true); f.hide(false); }
  if (change === 'close') { f.close(); f.open(); }
  if (change === 'scope') f.chooseScope('项目');
  if (change === 'host') {
    f.chooseHost('b');
    assert.equal(f.reads.at(-1).query.refresh, undefined);
    await f.answer('host b'); f.chooseHost('a');
  }
  if (change === 'workspace') {
    f.chooseWorkspace('w2'); f.advance();
    assert.equal(f.reads.at(-1).query.refresh, undefined);
    await f.answer('workspace two', { scan: { scanning: true, generation: 1 } });
    f.chooseWorkspace('w1'); f.advance();
  }
  assert.equal(interrupted.signal.aborted, true);
  assert.equal(f.reads.at(-1).hostID, 'a');
  assert.equal(f.reads.at(-1).query.refresh, undefined, 'scan completion is read before the deferred real invalidation is consumed');
  await answerRange(f, all, { scanning: false, generation: 2 }, ['hidden', 'close'].includes(change) ? [0, 100] : [0]);
  f.advance();
  assert.equal(f.reads.at(-1).query.refresh, '1', 'the queued host/workspace title change triggers a follow-up scan');
  await answerRange(f, sessions(150, 'queued during scan'), { scanning: false, generation: 3 }, ['hidden', 'close'].includes(change) ? [0, 100] : [0]);
  interrupted.reject(Object.assign(new Error('late abort'), { name: 'AbortError' })); await settle();
  const finished = f.reads.length;
  f.advance(60_000);
  assert.equal(f.reads.length, finished);
  assert.ok(f.titles().every(title => title === 'queued during scan'));
  assert.equal(f.reads.filter(read => read.query.refresh === '1').length, 1);
});

test('unchanged layout events leave the initial history read running without aborts', async () => {
  const f = fixture(), first = f.reads[0];
  for (let i = 0; i < 5; i++) f.bus.emit('settings-visibility', false);
  assert.equal(f.reads.length, 1, 'resize and sash moves cannot restart the first read');
  assert.equal(f.reads.filter(read => read.signal.aborted).length, 0);
  assert.equal(f.reads[0], first);
  await f.answer('first read completed');
  assert.equal(f.title(), 'first read completed');
});

test('real settings visibility restores title invalidation accumulated while settings are open', async () => {
  const f = fixture();
  await f.answer('old');
  f.settings(true);
  f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'new native title' }); f.advance();
  assert.equal(f.reads.length, 1, 'opening settings and receiving a title event adds no hidden read');
  f.settings(false); f.advance(60_000);
  assert.equal(f.reads.length, 2, 'closing real settings resumes the deferred title refresh once');
  assert.equal(f.reads.at(-1).query.refresh, '1');
  assert.equal(f.reads.at(-1).signal.aborted, false, 'nested layout and settings-close events cannot restart the resumed read');
  await f.answer('new native title');
  assert.equal(f.title(), 'new native title');
  f.advance(60_000);
  assert.equal(f.reads.length, 2);
});

test('real settings visibility resumes an initial read that fails while settings are open', async () => {
  const f = fixture(), first = f.reads[0];
  f.settings(true);
  first.reject(new Error('offline while settings are open')); await settle();
  assert.equal(f.reads.length, 1);
  f.settings(false); f.advance(60_000);
  assert.equal(f.reads.length, 2, 'closing real settings recovers the interrupted first read');
  assert.equal(first.signal.aborted, true, 'the settings-open listener cancels the hidden request');
  assert.equal(f.reads.at(-1).query.refresh, undefined);
  assert.equal(f.reads.at(-1).signal.aborted, false);
  await f.answer('recovered first read');
  assert.equal(f.title(), 'recovered first read');
  f.advance(60_000);
  assert.equal(f.reads.length, 2);
});

test('an unannounced hidden title callback records visibility for the next actual show', async () => {
  const f = fixture();
  await f.answer('old');
  f.occlude(true);
  f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'new native title' }); f.advance();
  assert.equal(f.reads.length, 1);
  f.overlay('settings-visibility', false); f.advance();
  assert.equal(f.reads.length, 2, 'the delayed callback must preserve the observed hidden transition');
  assert.equal(f.reads.at(-1).query.refresh, '1');
  await f.answer('new native title');
  assert.equal(f.title(), 'new native title');
});

test('an unannounced hidden initial failure records pending recovery for the next actual show', async () => {
  const f = fixture(), first = f.reads[0];
  f.occlude(true);
  first.reject(new Error('offline while occluded')); await settle();
  assert.equal(f.reads.length, 1);
  f.overlay('settings-visibility', false); f.advance();
  assert.equal(f.reads.length, 2, 'an invisible error cannot strand the first read behind a stale visibility cache');
  assert.equal(f.reads.at(-1).query.refresh, undefined);
  await f.answer('recovered first read');
  assert.equal(f.title(), 'recovered first read');
});

test('an unannounced hidden second-page failure restores the full range and title ownership', async () => {
  const f = fixture(), all = sessions(150);
  await loadedPages(f, all, { scanning: false, generation: 1 });
  f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'new native title' }); f.advance();
  await answerPage(f, all, { scanning: false, generation: 2 });
  const page = f.reads.at(-1);
  assert.equal(page.query.offset, 100);
  f.occlude(true);
  page.reject(new Error('offline while occluded')); await settle();
  const reads = f.reads.length;
  f.overlay('settings-visibility', false);
  assert.equal(f.reads.length, reads + 1);
  assert.equal(f.reads.at(-1).query.refresh, '1', 'the replacement takes the original host/workspace title invalidation');
  assert.equal(f.rows().length, 150, 'the mounted range survives a hidden failure');
  await answerPage(f, sessions(150, 'new native title'), { scanning: false, generation: 3 });
  assert.equal(f.reads.at(-1).query.offset, 100);
  assert.equal(f.reads.at(-1).query.refresh, undefined, 'only the first replacement request forces');
  await answerPage(f, sessions(150, 'new native title'), { scanning: false, generation: 3 });
  assert.equal(f.rows().length, 150);
  assert.ok(f.titles().every(title => title === 'new native title'));
});

test('unchanged layout events preserve the 700ms scan schedule and in-flight read', async () => {
  const f = fixture();
  await f.answer('old', { scan: { scanning: true, generation: 1 } });
  for (let i = 0; i < 3; i++) {
    f.advance(50);
    f.bus.emit('settings-visibility', false);
    f.bus.emit('settings-external');
  }
  assert.equal(f.reads.length, 1, '150ms of visible layouts cannot advance the scan timer');
  f.advance(549);
  f.bus.emit('settings-visibility', false);
  assert.equal(f.reads.length, 1, 'the original 700ms deadline remains scheduled');
  f.advance(1);
  assert.equal(f.reads.length, 2);
  const poll = f.reads.at(-1);
  assert.equal(poll.query.refresh, undefined);
  for (let i = 0; i < 5; i++) f.bus.emit('settings-visibility', false);
  assert.equal(f.reads.length, 2, 'layout cannot abort a scan-completion read either');
  assert.equal(poll.signal.aborted, false);
  await f.answer('complete', { scan: { scanning: false, generation: 2 } });
  f.advance(60_000);
  assert.equal(f.reads.length, 2);
});

for (const event of ['settings-visibility', 'settings-external']) test(`layout ${event} resumes only a real hidden-to-visible unfinished read`, async () => {
  const f = fixture(), first = f.reads[0];
  f.overlay(event, true);
  assert.equal(first.signal.aborted, true, 'a real hide cancels the outstanding first read');
  for (let i = 0; i < 5; i++) f.overlay(event, true);
  assert.equal(f.reads.length, 1, 'repeated hidden layouts do not read');
  f.overlay(event, false);
  assert.equal(f.reads.length, 2, 'showing an unfinished panel resumes exactly once');
  const replacement = f.reads.at(-1);
  for (let i = 0; i < 5; i++) f.overlay(event, false);
  assert.equal(f.reads.length, 2);
  assert.equal(replacement.signal.aborted, false);
  await f.answer('resumed');
  first.resolve(result('late first response')); await settle();
  assert.equal(f.title(), 'resumed');
  f.overlay(event, true); f.overlay(event, false);
  assert.equal(f.reads.length, 2, 'a current completed snapshot needs no visibility read');
});

test('unchanged layouts preserve a bounded replacement timer after generation churn ends', async () => {
  const f = fixture(), all = sessions(150);
  await loadedPages(f, all, { scanning: true, generation: 1 });
  f.advance(700);
  for (let page = 0; page < 4; page++) {
    await answerPage(f, all, { scanning: false, generation: page + 2 });
  }
  const started = f.reads.length;
  f.advance(300);
  for (let i = 0; i < 5; i++) f.bus.emit('settings-visibility', false);
  assert.equal(f.reads.length, started, 'replacementPending does not turn resize into a retry');
  f.advance(399);
  assert.equal(f.reads.length, started);
  f.advance(1);
  assert.equal(f.reads.length, started + 1);
  await answerRange(f, sessions(150, 'stable'), { scanning: false, generation: 6 });
  assert.ok(f.titles().every(title => title === 'stable'));
});

for (const change of ['scope', 'query']) test(`unchanged layouts preserve title invalidation ownership across ${change} replacement`, async () => {
  const f = fixture();
  await f.answer('old');
  f.bus.emit('agent-event', { run: 'run', ws: 'w1', title: 'new native title' }); f.advance();
  const interrupted = f.reads.at(-1);
  for (let i = 0; i < 5; i++) f.bus.emit('settings-visibility', false);
  assert.equal(f.reads.length, 2, 'layout leaves the title refresh in flight');
  assert.equal(interrupted.signal.aborted, false);
  if (change === 'scope') f.chooseScope('项目');
  else { f.search('native'); f.advance(200); }
  assert.equal(interrupted.signal.aborted, true, 'the actual source change supersedes the old request');
  assert.equal(f.reads.length, 3);
  const replacement = f.reads.at(-1);
  assert.equal(replacement.query.refresh, '1', 'source replacement synchronously receives the title invalidation');
  for (let i = 0; i < 5; i++) f.bus.emit('settings-visibility', false);
  assert.equal(f.reads.length, 3);
  assert.equal(replacement.signal.aborted, false);
  await f.answer('new native title');
  interrupted.reject(Object.assign(new Error('late abort'), { name: 'AbortError' })); await settle();
  f.chooseScope('全部');
  assert.equal(f.reads.at(-1).query.refresh, undefined);
  await f.answer('new native title');
  f.advance(60_000);
  assert.equal(f.reads.length, 4);
});
