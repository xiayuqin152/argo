// UX-24: Background renderTabs() during a pending terminal focus frame does not
// steal keyboard focus back onto the tab strip, while normal tab-strip focus and
// double-click inline rename keep working.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';
import { leadBadge } from '../../js/lead-badge-model.js';
import { terminalCreatorLines } from '../../js/terminal-creator-model.js';
import { stateLabel } from '../../js/agentstate.js';

const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const noop = () => {};

function makeH(document) {
  return function h(spec, ...args) {
    const [tag, ...classes] = spec.split('.');
    const el = document.createElement(tag);
    if (classes.length) el.className = classes.join(' ');
    for (const arg of args) {
      if (arg === null || arg === undefined || arg === false) continue;
      if (typeof arg === 'string') el.append(arg);
      else if (arg?.nodeType) el.append(arg);
      else if (typeof arg === 'object') {
        for (const [k, v] of Object.entries(arg)) {
          if (v === undefined || v === null) continue;
          if (k === 'hidden') el.hidden = !!v;
          else if (k === 'style') Object.assign(el.style, v);
          else if (k === 'dataset') Object.assign(el.dataset, v);
          else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
          else el.setAttribute(k, String(v));
        }
      }
    }
    return el;
  };
}

function renderTabsFixture() {
  const dom = createDOM();
  const h = makeH(dom.document);
  const tabsEl = h('div.tabs');
  dom.document.body.append(tabsEl);
  let focusPending = false;
  const pane = {
    key: 'terminal:t1', id: 't1', kind: 'terminal', hostID: 'host-a', ws: 'ws-1',
    agent: null, info: { cwd: '/repo', title: 'zsh', alive: true },
    card: () => null,
    logo: () => h('span.logo'), label: () => 'zsh', status: () => null,
    remote: () => null, unread: () => false,
  };
  const tab = { id: 'tab-1', focus: pane.key, tree: { k: 'terminal', id: 't1' } };
  const app = { wsId: 'ws-1', ui: { ctx: 'root:/repo' }, agents: new Map() };
  const sandbox = {
    app, tabsEl, document: dom.document, CSS: { escape: (s) => s },
    activeHostID: () => 'host-a', leadBadge, paintTileJoin: noop, syncSessionTitle: noop, deferRender: () => false, count: noop,
    T: () => ({ active: tab.id, tabs: [tab] }),
    cur: () => 'root:/repo',
    renaming: null,
    panes: new Map([[pane.key, pane]]),
    workspaceTags: () => new Map(), overlapSummary: noop,
    pendingNewTab: null, pendingNewTabs: new Map(), broadcasts: new Set(),
    canRename: () => true, digitForTab: noop, h, icon: () => h('svg'),
    statusEl: (st) => h('span.st.' + st), planChip: noop, continueChip: noop,
    stamp: (node) => node,
    patchChildren: (parent, children) => { parent.replaceChildren(...children); },
    morph: noop,
    scrollIntoStrip: noop, fadeTabs: noop, syncRenameLatest: noop, tabsSignature: '',
    leafKeys: (n) => (n?.k ? [`${n.k}:${n.id}`] : []),
    stateLabel, statusText: () => '', terminalCreatorLines, linkUnknown: () => false,
    terminalFocusPending: () => focusPending,
    tabLink: () => null, tabUnread: () => false,
    activate: noop, focusActive: noop, beginRename: noop, closeTab: noop,
    openTabMenu: noop, tabDrag: noop, tabRenameInput: () => { const i = h('input.tab-rename', { dataset: { renameId: 't1' } }); i.select = noop; return i; },
    basename: (p) => p, termKey: (id) => 'terminal:' + id,
  };
  const stateStart = source.indexOf('function tabState(');
  const end = source.indexOf('\n// FT67-03:', stateStart);
  assert.ok(stateStart >= 0 && end > stateStart);
  const renderTabs = vm.runInNewContext(source.slice(stateStart, end) + '\nrenderTabs', sandbox);
  return {
    dom, tabsEl, sandbox, pane, renderTabs,
    setFocusPending(v) { focusPending = v; },
    setRenaming(r) { sandbox.renaming = r; },
    forceRedraw() {
      // Simulate a background render that replaces the tab DOM node (e.g. status/title update).
      for (const child of tabsEl.children) child._tabKey = 'stale';
    },
  };
}

test('UX-24: background renderTabs() leaves focus loose when terminalFocusPending() is true', () => {
  const f = renderTabsFixture();
  f.renderTabs();
  const tabEl = f.tabsEl.querySelector('.tab[data-tab="tab-1"]');
  assert.ok(tabEl);
  tabEl.focus();
  assert.equal(f.dom.document.activeElement, tabEl);

  // User clicked tab -> focusActive() scheduled a pending terminal focus frame.
  f.setFocusPending(true);
  f.forceRedraw();
  f.renderTabs();

  const replacement = f.tabsEl.querySelector('.tab[data-tab="tab-1"]');
  assert.notEqual(f.dom.document.activeElement, replacement, 'must not steal focus back onto the tab strip while terminal focus is pending');
});

test('UX-24: normal keyboard tab-strip navigation still restores focus on renderTabs() when terminalFocusPending() is false', () => {
  const f = renderTabsFixture();
  f.renderTabs();
  const tabEl = f.tabsEl.querySelector('.tab[data-tab="tab-1"]');
  tabEl.focus();
  assert.equal(f.dom.document.activeElement, tabEl);

  f.setFocusPending(false);
  f.forceRedraw();
  f.renderTabs();

  const replacement = f.tabsEl.querySelector('.tab[data-tab="tab-1"]');
  assert.equal(f.dom.document.activeElement, replacement, 'tab-strip focus restoration still works when no terminal focus is pending');
});

test('UX-24: double-click inline rename still focuses .tab-rename even while terminalFocusPending() is true', () => {
  const f = renderTabsFixture();
  f.renderTabs();
  const tabEl = f.tabsEl.querySelector('.tab[data-tab="tab-1"]');
  tabEl.focus();

  f.setFocusPending(true);
  f.setRenaming({ id: 't1', key: f.pane.key, pane: f.pane, tabId: 'tab-1', focusPending: true, value: 'zsh', original: 'zsh', select: true });
  f.forceRedraw();
  f.renderTabs();

  const renameInput = f.tabsEl.querySelector('.tab-rename');
  assert.ok(renameInput, 'rename input rendered');
  assert.equal(f.dom.document.activeElement, renameInput, 'rename input still wins focus over click #1 pending focusActive');
});
