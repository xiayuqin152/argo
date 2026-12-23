import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const readJS = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');
const readCSS = (file) => fs.readFileSync(new URL(`../../css/${file}`, import.meta.url), 'utf8');

test('Spec #1: custom-shortcuts conflict dialog registers on dialog stack, dismisses on Mod+W without breaking armRepeat', () => {
  const scSrc = readJS('custom-shortcuts.js');
  assert.match(scSrc, /import \{ toast, dialogOpen, menuOpen, registerDialog \} from '\.\/ui\.js';/);
  assert.match(scSrc, /if \(\(conflictDialog \? !conflictDialog\.isTop\(\) : dialogOpen\(\)\) \|\| menuOpen\(\)\) \{ endRepeat\(\); return; \}/);
  assert.match(scSrc, /if \(capturingId \|\| repeatAbort \|\| conflictAbort\) cancelCapture\(\);/);
  assert.match(scSrc, /dialog = typeof registerDialog === 'function' \? registerDialog\(\{/);
  assert.match(scSrc, /onShortcut:\s*\(cmdId\)\s*=>\s*\{\s*if \(cmdId === 'closeTab'\) close\(\);\s*\}/);
});

test('Spec #2: SessionInfo modal closes before focusing underlying composer/terminal on quote and single-question reply while keeping multi-question open', () => {
  const aiSrc = readJS('agent-insight.js');
  assert.match(aiSrc, /if \(!a\.terminal \|\| !focusTerminal\(a\.terminal\)\) \{ toast\('主 Agent 的终端已经关闭', 'warn'\); return; \}\s*p\.close\?\.\(false\);\s*if \(draftInsert\(a\.terminal, resultQuote\(name, r\), a\.hostID \|\| p\.hostID\)\)/);

  const agSrc = readJS('agents.js');
  assert.match(agSrc, /close\(restoreFocus = true\)\s*\{\s*this\.dialog\?\.close\(null, \{ restoreFocus \}\);\s*\}/);
  assert.match(agSrc, /if \(await answerAsk\(a, o\.label, p\) && p\.selected === null && !\(a\.ask\?\.count > 1\)\) \{ p\.close\(false\); focusTerminal\(a\.terminal\); \}/);
  assert.match(agSrc, /if \(input\.isConnected && p\.selected === null && !\(a\.ask\?\.count > 1\)\)\s*\{\s*p\.close\(false\);\s*focusTerminal\(a\.terminal\);\s*\}/);
});

test('Spec #3: remaining workspace shortcuts (interruptAgent, agentComposer, cmdblocks, scrollTerminalBottom, browserZoom, quoteSelection) respect Settings/Overview occlusion', () => {
  const termSrc = readJS('terminals.js');
  assert.match(termSrc, /export function visibleFocusedPane\(\)/);
  assert.match(termSrc, /blockMenu = installCommandBlocks\(\{\s*register, isMac,\s*focused: visibleFocusedPane,/);
  assert.match(termSrc, /register\('scrollTerminalBottom',[\s\S]*?const p = visibleFocusedPane\(\);/);

  const intSrc = readJS('interrupt.js');
  assert.match(intSrc, /const occluded = isCenterOccluded\(\);/);
  assert.match(intSrc, /if \(occluded\) return null;/);

  const delSrc = readJS('delivery.js');
  assert.match(delSrc, /if \(fp\?\.kind === 'terminal' && fp\.agent && fp\.info\?\.alive !== false\) return fp;/);
  assert.match(delSrc, /if \(occluded\) return null;/);

  const bwSrc = readJS('browser.js');
  assert.match(bwSrc, /const focusedBrowser = \(\) => \{[\s\S]*?settings-active[\s\S]*?return null;/);

  const qSrc = readJS('quote.js');
  assert.match(qSrc, /const focusedTerminal = \(\) => \{[\s\S]*?settings-active[\s\S]*?\.floating-terminal/);
});

test('Spec #4: .code-peek and .image-hover lower z-index below modals and dismiss across tab/context/Settings/Overview/overlay/Escape/outside-pointerdown transitions', async () => {
  assert.match(readCSS('images.css'), /\.image-hover\{position:fixed;z-index:60;/);

  const uiSrc = readJS('ui.js');
  assert.match(uiSrc, /stack\.push\(dialog\);\s*if \(typeof bus !== 'undefined'\) bus\?\.emit\?\.\('overlay-open'\);/);
  assert.match(uiSrc, /closeMenu\('replace'\);\s*if \(typeof bus !== 'undefined'\) bus\?\.emit\?\.\('overlay-open'\);/);

  const termSrc = readJS('terminals.js');
  assert.match(termSrc, /deactivate\(\)\s*\{\s*leaveImage\(\); leavePath\(true\);\s*\}/);

  const pmSrc = readJS('path-menu.js');
  assert.match(pmSrc, /for \(const ev of \['workspace', 'host', 'hosts-removed', 'context', 'terminal-focus', 'settings-visibility', 'overview-visibility', 'floating-terminal', 'pane-zoom', 'overlay-open'\]\)/);

  const imgSrc = readJS('images.js');
  assert.match(imgSrc, /for \(const ev of \['workspace', 'host', 'hosts-removed', 'context', 'terminal-focus', 'settings-visibility', 'overview-visibility', 'floating-terminal', 'pane-zoom', 'overlay-open'\]\)/);

  // Behavioral check on path-menu hoverPath + Escape passive dismissal & overlay-open cancellation:
  const stripped = pmSrc.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const busMap = new Map();
  const docListeners = new Map();
  const bodyChildren = [];
  const doc = {
    activeElement: null,
    body: { append: (el) => { el.isConnected = true; bodyChildren.push(el); } },
    addEventListener: (t, fn) => { if (!docListeners.has(t)) docListeners.set(t, []); docListeners.get(t).push(fn); },
    removeEventListener: (t, fn) => { docListeners.set(t, (docListeners.get(t) || []).filter((x) => x !== fn)); },
  };
  let host = 'host-a';
  const ctx = vm.createContext({
    h: (sel, attrs = {}, ...kids) => {
      const el = {
        sel, attrs, kids, isConnected: false,
        addEventListener() {},
        contains: (x) => x === el,
        matches: () => false,
        remove() { this.isConnected = false; const i = bodyChildren.indexOf(el); if (i >= 0) bodyChildren.splice(i, 1); },
      };
      return el;
    },
    bus: {
      on: (ev, fn) => { if (!busMap.has(ev)) busMap.set(ev, []); busMap.get(ev).push(fn); },
      emit: (ev, p) => { for (const fn of busMap.get(ev) || []) fn(p); },
    },
    basename: (p) => p.split('/').pop(),
    dirname: () => '/',
    isMac: true,
    app: { wsId: 'ws-1', home: '/home/u' },
    contextMenu: () => ({}),
    toast() {},
    confirmDialog: async () => false,
    toastError() {},
    inNativeShell: () => false,
    shellHas: () => false,
    shellUpgradeToast: () => '',
    SHELL_CAP: {},
    fileURL: () => '/api/file',
    openLocalPath() {},
    readRange: async () => ({ text: 'line1\nline2\n', complete: true, binary: false }),
    lines: (r) => r.text.split('\n'),
    downloadToMac() {},
    relativePath: (p) => p,
    peekWindow: (ls) => ({ from: 1, lines: ls }),
    dirZipURL: () => '',
    dirConfirmText: () => '',
    skippedText: () => '',
    activeHostID: () => host,
    clientFor: () => ({}),
    openInAppItems: () => [],
    apiFor: () => ({}),
    copyText() {},
    errorView: String,
    setTimeout: (fn) => { fn(); return 1; },
    clearTimeout() {},
    innerWidth: 1200,
    innerHeight: 800,
    Math, Number, URL,
    window: { addEventListener() {} },
    document: doc,
  });
  const api = vm.runInContext(`${stripped}\n({ hoverPath, leavePath })`, ctx);
  api.hoverPath({ clientX: 100, clientY: 100 }, { path: '/repo/a.go', line: 1 }, 'code');
  await new Promise((r) => setImmediate(r));
  assert.equal(bodyChildren.length, 1, '.code-peek mounted');

  // Passive Escape when focus is outside .code-peek dismisses .code-peek WITHOUT preventDefault:
  let prevented = false;
  for (const fn of [...(docListeners.get('keydown') || [])]) {
    fn({ key: 'Escape', isComposing: false, keyCode: 27, preventDefault() { prevented = true; }, stopPropagation() {} });
  }
  assert.equal(prevented, false, 'passive Escape does not steal Escape from terminal/modals');
  assert.equal(bodyChildren.length, 0, '.code-peek removed on Escape');
  assert.equal((docListeners.get('keydown') || []).length, 0, 'keydown listener unbound when peek closed');
});
