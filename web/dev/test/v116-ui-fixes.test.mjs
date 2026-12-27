// Regression coverage for v1.0.116 frontend fixes:
// 1. agents.js + agents-refresh.vm.mjs: whenText import resolves in loopActions()
//    without ReferenceError and without shadowing util.js imports in VM linker.
// 2. seen-all-model.js + seen-all.js + agents.js: undo re-lookups refreshed live
//    cards, emits 'seen-undone', restores unread across caches, and invalidates ETags.
// 3. file-view.js + code-view.js + file-group.js: overlapping-context FilePanes share
//    one authoritative TextEditModel, synchronize sibling editors (CodeView.sync /
//    sourceInput / merge / discard), preserve dirty textDrafts and skip false close
//    prompts while a sibling pane survives, and prune textDrafts on 'hosts-removed'.
// 4. code-view.js: CodeView.navigate focuses editor and notes pane focus before
//    invoking navigateSource so Cmd/Ctrl+click in split/floating terminal layouts works.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { markAllSeen, keepUnread } from '../../js/seen-all-model.js';
import { whenText } from '../../js/time-text.js';
import { loopRecent, loopNudge } from '../../js/usage.js';
import { applySourceChanges, sourceFormat, sourceBody } from '../../js/code-source-model.js';
import { fixture, flush } from './support/file-browser-fixture.mjs';

const readText = (rel) => fs.readFileSync(new URL(rel, import.meta.url), 'utf8');

test('agents.js imports whenText and loopActions renders looping Agent failures without ReferenceError', () => {
  const src = readText('../../js/agents.js');
  assert.match(src, /import\s+\{\s*whenText\s*\}\s+from\s+'\.\/time-text\.js';/,
    'agents.js must import whenText from ./time-text.js');

  const start = src.indexOf('function loopActions(a)');
  const end = src.indexOf('// The error card\'s', start);
  assert.ok(start >= 0 && end > start, 'found loopActions in agents.js');

  const h = (tag, attrs, ...kids) => {
    const hasAttrs = attrs && typeof attrs === 'object' && !Array.isArray(attrs) && !attrs.tag;
    const realKids = (hasAttrs ? kids : [attrs, ...kids]).flat(Infinity).filter((x) => x != null && x !== false);
    return { tag, attrs: hasAttrs ? attrs : {}, kids: realKids };
  };
  const loopActions = vm.runInNewContext(`${src.slice(start, end)}; loopActions`, {
    loopRecent,
    loopNudge,
    whenText,
    Date,
    String,
    h,
    bus: { emit() {} },
    toast() {},
  });

  const todayNoon = new Date();
  todayNoon.setHours(12, 2, 3, 0);
  const todayStart = new Date(todayNoon.getTime() - 120000);
  const node = loopActions({
    terminal: 't1',
    stuck: {
      suspected: true,
      reason: 'loop',
      since: todayStart.toISOString(),
      action: 'go test ./...',
      failures: 3,
      recent: [{ at: todayNoon.toISOString(), error: 'exit status 1' }],
    },
  });
  const ul = node.kids.find((k) => k.tag === 'ul.dr-loop-recent');
  assert.ok(ul && ul.kids.length === 1);
  const stampSpan = ul.kids[0].kids[0];
  assert.equal(stampSpan.tag, 'span.dr-loop-at');
  assert.match(String(stampSpan.kids[0]), /^\d{2}:\d{2}:\d{2}$/);
});

test('markAllSeen undo updates post-refresh live card replacements and invokes onUndo with restored cards', async () => {
  const at = '2026-12-18T02:00:00Z';
  const now = Date.parse('2026-12-18T02:05:00Z');
  const initialCard = { run: 'r1', hostID: 'host-a', state: 'done', unread: true, stateStartedAt: at };
  let liveCard = { ...initialCard };
  const kept = new Map();
  let undoFn = null;
  let undoneHosts = null;

  await markAllSeen([initialCard], {
    live: (run) => (run === 'r1' ? liveCard : null),
    seen: async () => {},
    emit() {},
    say: (_msg, _kind, opts) => { undoFn = opts?.action?.run; },
    kept: { set: (run, turnAt) => kept.set(run, turnAt) },
    onUndo: (restored) => { undoneHosts = restored.map((c) => c.hostID); },
    now: () => now,
  });

  assert.equal(liveCard.unread, false);
  // Simulate 200ms SSE/overview refetch replacing liveCard with a brand-new object from server (unread: false):
  const refreshedCard = { run: 'r1', hostID: 'host-a', state: 'done', unread: false, stateStartedAt: at };
  liveCard = refreshedCard;

  assert.ok(typeof undoFn === 'function');
  undoFn();

  assert.equal(refreshedCard.unread, true, 'undo restores unread=true on newly refreshed live card object');
  assert.deepEqual(undoneHosts, ['host-a'], 'onUndo reports restored cards for ETag invalidation');
  assert.equal(keepUnread(kept, [{ ...refreshedCard, unread: false }])[0].unread, true);
});

test('overlapping-context FilePanes share one TextEditModel, sync sibling editors, protect surviving drafts on close, and prune on hosts-removed', async (t) => {
  const modals = [];
  const confirms = [];
  const f = await fixture({
    realPanes: true,
    modal: async (spec) => { modals.push(spec); return 'discard'; },
    confirmDialog: async () => { const d = { resolve: null }; const p = new Promise((r) => { d.resolve = r; }); confirms.push(d); return p; },
  });
  t.after(async () => {
    for (const p of f.panes) p.dispose?.({ closed: true });
    for (const r of f.reads) r.reject?.(new DOMException('cleanup', 'AbortError'));
    await flush();
  });

  const mdReads = () => f.reads.filter((r) => r.kind === 'markdown');

  // 1. Open same Markdown file while clean in two contexts (root:/fixture/repo-a and task:t1):
  const p1 = f.view.openFileView({ hostID: 'host-a', ws: 'ws-a', ctx: 'root:/fixture/repo-a', path: '/fixture/repo-a/shared.md', pin: true });
  mdReads().at(-1).resolve({ text: 'line1\nline2\n', revision: 'rev-1' });
  await flush();
  assert.equal(p1.sourceInput.value, 'line1\nline2\n');
  assert.equal(p1.edit.dirty, false);

  f.app.ui.ctx = 'task:t1';
  const p2 = f.view.openFileView({ hostID: 'host-a', ws: 'ws-a', ctx: 'task:t1', path: '/fixture/repo-a/shared.md', pin: true });
  // Because p1 already holds an authoritative TextEditModel, p2 binds to p1.edit immediately!
  await flush();
  assert.equal(p2.edit, p1.edit, 'clean sibling panes bind to the single authoritative TextEditModel');

  // 2. Edit in p2 -> p1.sourceInput updates synchronously so subsequent edits in p1 never splice stale text!
  p2.sourceInput.input('# Title\nline1\nline2\n');
  assert.equal(p1.edit.draft, '# Title\nline1\nline2\n');
  assert.equal(p1.sourceInput.value, '# Title\nline1\nline2\n', 'sibling textarea synced immediately');
  assert.equal(f.view.fileDrafts('host-a').length, 1);
  assert.equal(f.beforeUnload(), true);

  // 3. Closing p2 while p1 is still alive must NOT prompt to discard and must NOT delete textDrafts!
  // Add a second tab in p2's group so group.close(path) runs confirmClose + remove(path).
  const p2Other = f.view.openFileView({ hostID: 'host-a', ws: 'ws-a', ctx: 'task:t1', path: '/fixture/repo-a/other.md', pin: true });
  mdReads().at(-1).resolve({ text: 'other', revision: 'rev-o1' });
  await flush();
  assert.equal(p2Other.group, p2.group);

  await p2.group.close('/fixture/repo-a/shared.md');
  assert.equal(modals.length, 0, 'closing one view while sibling pane survives does not falsely warn');
  assert.equal(p2.disposed, true);
  assert.equal(f.view.fileDrafts('host-a').length, 1, 'dirty draft stays registered while p1 is alive');
  assert.equal(f.beforeUnload(), true, 'beforeunload remains armed for surviving dirty p1');

  // 4. Verify CodeView.sync logic preserves CRLF/BOM baseline and prevents stale-offset splice corruption:
  const codeSrc = readText('../../js/code-view.js');
  assert.match(codeSrc, /if\s*\(!readonly\s*&&\s*!this\.syncing\s*&&\s*update\.docChanged\)/);
  assert.match(codeSrc, /if\s*\(!this\.view\.hasFocus\)\s*this\.focus\(\);\s*notePaneFocus\(this\.pane\.key\);\s*navigateSource\(action,\s*this\.pane,\s*at\);/);

  // Simulate CodeView.sync + subsequent incremental change with CRLF text:
  let docText = 'hello1\n';
  const fakeCodeView = {
    baseline: 'hello1\r\n',
    format: sourceFormat('hello1\r\n'),
    version: 1,
    syncing: false,
    listenerUpdates: 0,
    view: {
      state: { doc: { get length() { return docText.length; }, toString: () => docText } },
      dispatch({ changes }) {
        const normalizedInsert = String(changes.insert).replace(/\r\n?/g, '\n');
        docText = docText.slice(0, changes.from) + normalizedInsert + docText.slice(changes.to);
        if (!fakeCodeView.syncing) fakeCodeView.listenerUpdates++;
      },
    },
  };
  const syncStart = codeSrc.indexOf('  sync(text) {');
  const syncEnd = codeSrc.indexOf('\n  find(replace', syncStart);
  assert.ok(syncStart >= 0 && syncEnd > syncStart);
  const { sync } = vm.runInNewContext(`(class { ${codeSrc.slice(syncStart, syncEnd)} }).prototype`, { sourceFormat, sourceBody });
  sync.call(fakeCodeView, '// header\r\nhello1\r\n');
  assert.equal(docText, '// header\nhello1\n');
  assert.equal(fakeCodeView.listenerUpdates, 0, 'sync suppresses recursive updateListener');
  assert.equal(fakeCodeView.baseline, '// header\r\nhello1\r\n');
  // Now apply an incremental insertion of "2" at end of line 2 (offset 16 in LF doc):
  const afterEdit = applySourceChanges(
    fakeCodeView.baseline,
    { iterChanges: (cb) => cb(16, 16, 16, 17, { length: 1, sliceString: () => '2' }) },
    fakeCodeView.format,
  );
  assert.equal(afterEdit, '// header\r\nhello12\r\n', 'subsequent edit applies at exact synchronized CRLF offset');

  // 5. Removing host-a ('hosts-removed') prunes orphaned dirty drafts and unblocks beforeunload:
  // Create a dirty draft on host-b too to ensure host-b is untouched when host-a is removed.
  f.navigate({ host: 'host-b', ws: 'ws-a' });
  const pb = f.view.openFileView({ hostID: 'host-b', ws: 'ws-a', ctx: 'root:/fixture/repo-a', path: '/fixture/repo-a/b.md', pin: true });
  mdReads().at(-1).resolve({ text: 'b0', revision: 'rb1' });
  await flush();
  pb.setDraft('b1-dirty');
  assert.equal(f.view.fileDrafts('host-a').length, 1);
  assert.equal(f.view.fileDrafts('host-b').length, 1);

  f.bus.emit('hosts-removed', ['host-a']);
  assert.deepEqual(Array.from(f.view.fileDrafts('host-a')), [], 'removed host drafts are pruned');
  assert.equal(f.view.fileDrafts('host-b').length, 1, 'remaining host drafts stay intact');

  f.bus.emit('hosts-removed', ['host-b']);
  assert.deepEqual(Array.from(f.view.fileDrafts('host-b')), []);
  assert.equal(f.beforeUnload(), false, 'beforeunload no longer trapped once removed hosts are pruned');
});

test('agent-chat-delegation.js: active delegation groups stay pinned in bottom .chat-delegate-dock without .delegate-jump and return inline when done', async () => {
  const delSrc = readText('../../js/agent-chat-delegation.js');
  const chatSrc = readText('../../js/agent-chat.js');
  assert.doesNotMatch(delSrc, /delegate-jump/, 'floating .delegate-jump jump-up pill must be removed');
  assert.match(delSrc, /chat-delegate-dock/, 'ChatDelegations mounts bottom .chat-delegate-dock');
  assert.match(chatSrc, /\.\.\.\(this\.delegations\?\.dock\s*\?\s*\[this\.delegations\.dock\]\s*:\s*\[\]\)/,
    'AgentChat places delegations.dock at the top of dockStatus above runStatus/composer');

  // Exercise real ChatDelegations DOM movement between .chat-delegate-dock (active > 0) and inline .delegate-slot (active === 0):
  const { createDOM } = await import('./support/overlay-dom.mjs');
  const dom = createDOM();
  const h = (sel, ...parts) => {
    const props = parts[0] && typeof parts[0] === 'object' && !parts[0].nodeType ? parts.shift() : {};
    const el = dom.document.createElement(sel.split(/[.#]/)[0] || 'div');
    for (const m of sel.matchAll(/([.#])([\w-]+)/g)) {
      if (m[1] === '#') el.id = m[2]; else el.classList.add(m[2]);
    }
    for (const [k, v] of Object.entries(props)) {
      if (k.startsWith('on') && typeof v === 'function') { el[k] = v; el.addEventListener(k.slice(2), v); }
      else if (k === 'dataset') Object.assign(el.dataset, v);
      else if (v != null && v !== false) el.setAttribute(k, v === true ? '' : v);
    }
    for (const p of parts.flat(Infinity)) if (p != null && p !== false) el.append(p);
    return el;
  };
  const delModel = await import('../../js/agent-chat-delegation-model.js');
  const toolsModel = await import('../../js/agent-chat-tools-model.js');
  let tasks = [];
  const ctx = vm.createContext({
    document: dom.document, AbortController, Date, Array, Set, Map, String, Number, Math,
  });
  const syn = (vals) => new vm.SyntheticModule(Object.keys(vals), function () {
    for (const [k, v] of Object.entries(vals)) this.setExport(k, v);
  }, { context: ctx });
  const deps = {
    './util.js': { h, bus: { on: () => () => {}, emit() {} }, icon: () => h('svg') },
    './api.js': { apiFor: () => ({}) },
    './state.js': { app: { hostId: 'self', wsId: 'w1' } },
    './host-client.js': { activeHostID: () => 'self' },
    './bgtasks.js': { bgTasks: () => tasks, openBgTask() {} },
    './agent-chat-tools-model.js': toolsModel,
    './agent-chat-delegation-model.js': delModel,
    './session-markdown.js': { renderMarkdown: (t) => [h('p', t)] },
  };
  const mod = new vm.SourceTextModule(delSrc, { context: ctx });
  await mod.link((n) => syn(deps[n]));
  await mod.evaluate();

  const list = h('div.chat-list');
  const turnBody = h('div.chat-turn-body');
  const turn = h('article.chat-turn', { dataset: { id: 't1' } }, turnBody);
  turn._turnBody = turnBody;
  list.append(turn);
  const chat = {
    list,
    mode: 'latest',
    p: { exited: false, hostID: 'self', ws: 'w1', agent: { run: 'run-1' } },
    renderedProjection: { groups: [{ kind: 'user', at: '2026-12-18T00:00:00Z' }, { kind: 'assistant', id: 't1' }] },
    canPoll: () => true,
    currentCard: () => card,
    syncRunTick() {},
    syncNodes(parent, items, make, update) {
      parent.replaceChildren(...items.map((it) => { const el = make(it); el.chatItem = it; update?.(el, it); return el; }));
    },
  };
  let card = { run: 'run-1', members: [{ id: 'm1', name: 'investigate:1', status: 'active', started: '2026-12-18T00:01:00Z' }] };
  const delegations = new mod.namespace.ChatDelegations(chat);
  dom.document.body.append(list, delegations.dock);

  const slot = delegations.makeSlot();
  turnBody.append(slot);
  delegations.updateGroup(slot.group, [{ id: 'c1', delegate: { id: 'm1', title: 'investigate:1', tone: 'active', started: '2026-12-18T00:01:00Z' } }]);

  // While m1 is running (active > 0), group moves into bottom dock and slot is empty:
  delegations.sync(card);
  assert.equal(delegations.dock.hidden, false, 'bottom dock is visible while tasks are active');
  assert.equal(slot.group.parentNode, delegations.dock, 'active delegation group is pinned in bottom dock');
  assert.equal(slot.children.length, 0, 'historical turn slot is empty while group is docked');

  // Once m1 finishes (active === 0), group returns inline to its turn slot and bottom dock hides:
  card = { run: 'run-1', members: [{ id: 'm1', name: 'investigate:1', status: 'complete', started: '2026-12-18T00:01:00Z', ended: '2026-12-18T00:02:00Z' }] };
  delegations.sync(card);
  assert.equal(delegations.dock.hidden, true, 'bottom dock hides once all delegations finish');
  assert.equal(slot.group.parentNode, slot, 'completed delegation group returns inline to its turn');
});

