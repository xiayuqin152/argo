import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { themesFor, TERM_THEME_KEYS } from '../../js/terminal-themes.js';
import { termThemeRow } from '../../js/term-theme-settings.js';

const readJS = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');
const readCSS = (file) => fs.readFileSync(new URL(`../../css/${file}`, import.meta.url), 'utf8');

test('Specs #1, #2, #8: rich-markdown menu, floating terminal z-index/bounds/search/rename/plan, and usage/effort popovers registerDialog', () => {
  const rmdCSS = readCSS('rich-markdown.css');
  assert.match(rmdCSS, /\.rmd-menu\s*\{[^}]*z-index:\s*850;/);
  const rmdSrc = readJS('rich-markdown.js');
  assert.match(rmdSrc, /\(document\.getElementById\('overlays'\) \|\| document\.body\)\.append\(this\.menu\)/);
  assert.match(rmdSrc, /if \(!this\.menuDialog && typeof registerDialog === 'function'\)/);

  const appCSS = readCSS('app.css');
  assert.match(appCSS, /\.floating-terminal\s*\{[^}]*z-index:\s*18;/);
  assert.match(appCSS, /\.floating-terminal-trigger\s*\{[^}]*z-index:\s*18;/);

  const ftSrc = readJS('floating-terminal.js');
  assert.match(ftSrc, /const compact = !!\(mainEl\.classList\?\.contains\?\.\('compact-panels'\)\);/);

  const termSrc = readJS('terminals.js');
  assert.match(termSrc, /search:\s*\(p\)\s*=>\s*p && \(p\.chat\?\.active \? \(p\.chat\.navigation\.open\('search'\), true\) : openTerminalSearch\(p\)\)/);
  assert.match(termSrc, /bus\.on\('workspace-deleted'/);
  assert.match(termSrc, /const agentPlan = \(p\) => \(p\?\.agent \? planOf\(\{ plan: p\.card\?\.\(\)\?\.plan \}\) : null\);/);
  assert.match(termSrc, /usageDialog = typeof registerDialog === 'function' \? registerDialog\(/);
  assert.match(termSrc, /\(usageDialog \? !usageDialog\.isTop\(\) : dialogOpen\(\)\)/);

  const planSrc = readJS('agentplan.js');
  assert.match(planSrc, /export function openPlan\(keys, resolve, \{ fallbackAnchor = null \} = \{\}\)/);
  assert.match(planSrc, /bus\.on\('agents-host'/);

  const chatSrc = readJS('agent-chat.js');
  assert.match(chatSrc, /this\.effortDialog\?\.remove\(\);\s*this\.effortDialog = typeof registerDialog === 'function' \? registerDialog\(/);
  assert.match(chatSrc, /this\.unsubEffortHost = typeof bus\?\.on === 'function' \? bus\.on\('host'/);
});

test('Specs #3, #4, #5: Settings/Overview shortcut occlusion guards, handed.js cross-host/disposed-pane guard, and away.js host scoping', async () => {
  const bwSrc = readJS('browser.js');
  assert.match(bwSrc, /document\.activeElement\?\.closest\?\.\('\.floating-terminal'\)/);
  assert.match(bwSrc, /const ov = typeof document !== 'undefined' && document\.getElementById\?\.\('overview'\);/);

  const tsSrc = readJS('termsrch.js');
  assert.match(tsSrc, /if \(!pane\.floating && centerOccluded\(\)\) return false;/);
  assert.match(tsSrc, /if \(centerOccluded\(\) && !fp\?\.floating\) o\.prev\?\.focus\?\.\(\);/);

  const mainSrc = readJS('main.js');
  assert.match(mainSrc, /C\('save', '保存文件', \(\) => term\.focusedPane\(\)\.activeDocument\.save\(\), 'Mod\+S', \{ category: '文件', enabled: \(\) => centerVisible\(\) && !!term\.focusedPane\(\)\?\.activeDocument\?\.edit/);
  assert.match(mainSrc, /openAgent:\s*\(a, opts\)\s*=>\s*a\.run\?\.startsWith\('external:'\)\s*\?\s*focusAttention\(a, attentionIO, opts\?\.intent\)\s*:\s*openAgentCard\(a, \(\) => false, opts\?\.intent\)/);

  const handedSrc = readJS('handed.js');
  assert.match(handedSrc, /export function confirmHanded\(run, \{ hostID, ws, valid = \(\) => true \} = \{\}\)/);
  assert.match(handedSrc, /bus\.on\('terminal-disposed'/);
  assert.match(handedSrc, /if \(ok && text && !pane\.released && pane\.agent\?\.run === run\) pane\.userInput\(text\);/);

  // Behavioral VM test for confirmHanded across off-host floating panes while preserving active-host switch cancellation.
  const slice = handedSrc.slice(handedSrc.indexOf('export function confirmHanded('), handedSrc.indexOf('\n// Keystrokes'))
    .replace('export function confirmHanded', 'function confirmHanded');
  let active = 'host-a';
  let resolveModal;
  const cleared = [];
  const emitted = [];
  const byWsB = new Map([['ws-remote', [{ run: 'run-b', title: 'Remote', handedTo: { name: 'Fork B' } }]]]);
  class HostScopedMap {
    constructor() { this.m = new Map(); }
    bound(id) { if (!this.m.has(id)) this.m.set(id, new Map()); return this.m.get(id); }
  }
  const fn = vm.runInNewContext(`const asking = new HostScopedMap(); ${slice}; confirmHanded`, {
    HostScopedMap,
    activeHostID: () => active,
    app: {
      wsId: 'ws-local',
      agents: new Map(),
      agentsByWs: { bound: (id) => (id === 'host-b' ? byWsB : new Map()) },
    },
    modal: () => new Promise((r) => { resolveModal = r; }),
    handedText: () => '已交接',
    h: () => ({}),
    cliLabel: () => 'Claude',
    apiFor: (id) => ({ clearHanded: async (r) => cleared.push([id, r]) }),
    toastError: () => {},
    bus: { emit: (ev, payload) => emitted.push([ev, payload]) },
  });
  const p = fn('run-b', { hostID: 'host-b', ws: 'ws-remote' });
  resolveModal(true);
  assert.equal(await p, true);
  assert.deepEqual(cleared, [['host-b', 'run-b']]);
  assert.equal(byWsB.get('ws-remote')[0].handedTo, null);
  assert.equal(emitted[0][0], 'agents-host');

  const awaySrc = readJS('away.js');
  assert.match(awaySrc, /bus\.on\('host', \(\) => \{ hide\(\); leftAt = 0; \}\);/);
  assert.match(awaySrc, /bus\.on\('hosts-removed'/);
  assert.match(awaySrc, /if \(!shown \|\| !hostFocused\(shown\.hostID\)\) \{ hide\(\); return; \}/);
});

test('Spec #6: termThemeRow yields idle Escape to close Settings while cancelling active search/preview and guarding WebKit IME', () => {
  class MiniNode {}
  class MiniText extends MiniNode { constructor(t) { super(); this.nodeType = 3; this.textContent = String(t); } }
  class MiniEl extends MiniNode {
    constructor(tag) {
      super();
      this.nodeType = 1;
      this.tagName = String(tag).toUpperCase();
      this.children = [];
      this.dataset = {};
      this.style = { setProperty() {} };
      this.attrs = {};
      this.listeners = {};
      this.tabIndex = -1;
      this.hidden = false;
      this.value = '';
      const cs = new Set();
      this.classList = { add: (...x) => x.forEach((c) => cs.add(c)), remove: (...x) => x.forEach((c) => cs.delete(c)), contains: (c) => cs.has(c) };
      this._cs = cs;
    }
    get className() { return [...this._cs].join(' '); }
    set className(v) { this._cs.clear(); String(v).split(/\s+/).filter(Boolean).forEach((c) => this._cs.add(c)); }
    get textContent() { return this.children.map((c) => c.textContent ?? '').join(''); }
    set textContent(v) { this.children = [new MiniText(v)]; }
    append(...kids) { for (const k of kids) { if (k == null || k === false) continue; if (Array.isArray(k)) this.append(...k); else this.children.push(k instanceof MiniNode ? k : new MiniText(k)); } }
    replaceChildren(...kids) { this.children = []; this.append(...kids); }
    setAttribute(k, v) { this.attrs[k] = v; if (k === 'tabindex') this.tabIndex = Number(v); }
    getAttribute(k) { return this.attrs[k] ?? null; }
    addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); }
    dispatch(type, init = {}) {
      let stopped = false;
      const ev = { type, target: this, currentTarget: this, isComposing: false, defaultPrevented: false, preventDefault() { this.defaultPrevented = true; }, stopPropagation() { stopped = true; }, get stopped() { return stopped; }, ...init };
      for (const fn of this.listeners[type] || []) fn(ev);
      return ev;
    }
    focus() { globalThis.document.activeElement = this; }
    find(pred) { if (pred(this)) return this; for (const c of this.children) if (c instanceof MiniEl) { const m = c.find(pred); if (m) return m; } return null; }
    findAll(pred, out = []) { if (pred(this)) out.push(this); for (const c of this.children) if (c instanceof MiniEl) c.findAll(pred, out); return out; }
  }
  const prevDoc = globalThis.document;
  const prevNode = globalThis.Node;
  globalThis.Node = MiniNode;
  globalThis.document = {
    activeElement: null,
    createElement: (tag) => new MiniEl(tag),
    createTextNode: (t) => new MiniText(t),
  };
  try {
    const opts = themesFor('dark');
    const settings = { [TERM_THEME_KEYS.dark]: opts[0].id, termFont: 14, termLineHeight: 1, termFontFamily: '' };
    const row = termThemeRow('dark', '暗色外观时用', '说明', settings, () => {});
    const search = row.find((n) => n.classList.contains('scheme-search'));
    const radios = row.findAll((n) => n.getAttribute('role') === 'radio');

    // 1. Idle Escape on empty search must NOT call preventDefault so Settings can close.
    const idleSearchEsc = search.dispatch('keydown', { key: 'Escape' });
    assert.equal(idleSearchEsc.defaultPrevented, false);

    // 2. Idle Escape on saved option with saved preview must NOT call preventDefault.
    const idleRadioEsc = radios[0].dispatch('keydown', { key: 'Escape' });
    assert.equal(idleRadioEsc.defaultPrevented, false);

    // 3. Previewing another option -> first Escape cancels preview (preventDefault === true), second Escape bubbles.
    radios[1].dispatch('mouseenter');
    const cancelPreviewEsc = radios[0].dispatch('keydown', { key: 'Escape' });
    assert.equal(cancelPreviewEsc.defaultPrevented, true);
    const afterCancelEsc = radios[0].dispatch('keydown', { key: 'Escape' });
    assert.equal(afterCancelEsc.defaultPrevented, false);

    // 4. WebKit IME marked Enter -> compositionend -> unmarked Enter stays in search box without jumping focus to radio list.
    search.focus();
    search.dispatch('compositionstart');
    const imeEsc = search.dispatch('keydown', { key: 'Escape' });
    assert.equal(imeEsc.stopped, true);
    assert.equal(imeEsc.defaultPrevented, false);
    const markedEnter = search.dispatch('keydown', { key: 'Enter', keyCode: 229 });
    assert.equal(markedEnter.defaultPrevented, false);
    assert.equal(globalThis.document.activeElement, search);
    search.value = 'solar';
    search.dispatch('compositionend');
    const postImeEnter = search.dispatch('keydown', { key: 'Enter' });
    assert.equal(postImeEnter.defaultPrevented, true);
    assert.equal(globalThis.document.activeElement, search);
  } finally {
    globalThis.document = prevDoc;
    globalThis.Node = prevNode;
  }
});

test('Spec #7: activity-timeline showSources cancels stale modal on closeTimeline and guards openTarget with beginNavigation intent', () => {
  const atSrc = readJS('activity-timeline.js');
  assert.match(atSrc, /if \(sourcesInFlight\) return;/);
  assert.match(atSrc, /if \(seq !== sourcesSeq \|\| ctl\.signal\.aborted \|\| \(startedOpen && !open\) \|\| activeHostID\(\) !== hostID\) return;/);
  assert.match(atSrc, /await switchWorkspaceFn\(target\.ws, target\.ctx, \{ intent \}\);/);
  assert.match(atSrc, /const ok = await openAgentFn\(\{ hostID, ws: target\.ws, run: target\.run, terminal: target\.terminal \}, \{ intent \}\);/);
});
