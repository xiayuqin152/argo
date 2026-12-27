import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm, { SourceTextModule, SyntheticModule } from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';

const readJS = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');
const readCSS = (file) => fs.readFileSync(new URL(`../../css/${file}`, import.meta.url), 'utf8');
const noop = () => {};

function makeH(document) {
  return function h(spec, ...args) {
    const [head, ...classes] = spec.split('.');
    const [tag, id] = head.split('#');
    const el = document.createElement(tag || 'div');
    if (id) el.id = id;
    if (classes.length) el.className = classes.join(' ');
    for (const arg of args) {
      if (arg === null || arg === undefined || arg === false) continue;
      if (typeof arg === 'string') el.append(arg);
      else if (Array.isArray(arg)) { for (const c of arg) if (c) el.append(c); }
      else if (arg?.nodeType) el.append(arg);
      else if (typeof arg === 'object') {
        for (const [k, v] of Object.entries(arg)) {
          if (v === undefined || v === null) continue;
          if (k === 'hidden') el.hidden = !!v;
          else if (k === 'disabled') el.disabled = !!v;
          else if (k === 'dataset') Object.assign(el.dataset, v);
          else if (k.startsWith('on') && typeof v === 'function') el.addEventListener(k.slice(2), v);
          else el.setAttribute(k, String(v));
        }
      }
    }
    return el;
  };
}

test('Spec #1: delivery.js routes screenshotToAgent to AgentChat.addFiles in Chat mode and prefers live floating focusedPane', () => {
  const src = readJS('delivery.js');
  assert.match(src, /if\s*\(p\.chat\?\.active\s*&&\s*typeof\s+p\.chat\.addFiles\s*===\s*'function'\)/);
  assert.match(src, /await\s+p\.chat\.addFiles\(\[file\]\)/);
  assert.match(src, /if\s*\(fp\?\.kind\s*===\s*'terminal'\s*&&\s*fp\.agent\s*&&\s*fp\.info\?\.alive\s*!==\s*false\)\s*return\s+fp;/);
  assert.match(src, /maskField\(ta,\s*undefined,\s*hostID\),\s*maskField\(lastText,\s*undefined,\s*hostID\)/);
});

test('Spec #2: TermMask and maskField pin redactSpans to owning hostID via apiFor instead of activeHostID', async () => {
  const dom = createDOM();
  const callsByHost = [];
  let activeHost = 'host-a';
  const context = vm.createContext({
    window: { loomNative: { presentation: true }, addEventListener: noop },
    MutationObserver: class { observe() {} disconnect() {} },
    setTimeout, clearTimeout, Math, Map, Set, WeakMap, Promise, Array, Object, String, Number, Boolean,
  });
  const synth = (id, obj) => new SyntheticModule(Object.keys(obj), function () {
    for (const [k, v] of Object.entries(obj)) this.setExport(k, v);
  }, { context, identifier: id });

  const stubMap = {
    './api.js': {
      api: { redactSpans: async (lines) => { callsByHost.push({ host: activeHost, lines }); return { spans: lines.map(() => []) }; } },
      apiFor: (h) => ({
        redactSpans: async (lines) => {
          if (h === 'host-offline') throw new Error('offline');
          callsByHost.push({ host: h, lines });
          return { spans: lines.map((l) => (l.includes('SECRET') ? [[0, l.length]] : [])) };
        },
      }),
    },
    './redact.js': { redactText: (s) => s },
    './termmask-model.js': {
      logicalLines: () => [{ y: 0, lastY: 0, text: 'SECRET_A', at: Array.from({ length: 8 }, (_, x) => ({ y: 0, x, w: 1 })) }],
      coverRanges: (_l, spans) => spans.map(([s, e]) => ({ y: 0, x: s, width: e - s })),
      presenting: () => true,
      MASK_BATCH: 200,
    },
    '../vendor/xterm/deferred-reflow.mjs': { lineSpan: () => 1, reflowRevision: () => 0 },
  };
  const mod = new SourceTextModule(readJS('termmask.js'), { context, identifier: 'termmask.js' });
  await mod.link((spec) => synth(spec, stubMap[spec]));
  await mod.evaluate();

  const b = { length: 1, baseY: 0, viewportY: 0, cursorY: 0, getNullCell: () => ({}), getLine: () => ({ _line: {}, isWrapped: false, getCell: (x) => ({ getChars: () => 'SECRET_A'[x] || '', getWidth: () => 1 }) }) };
  const term = {
    rows: 1, cols: 20, buffer: { active: b }, decos: [],
    registerMarker: () => ({ line: 0, isDisposed: false, dispose() {} }),
    registerDecoration: () => ({ onRender: noop, onDispose: noop, dispose: noop }),
  };

  // Switch active host to offline host-offline while scanning online host-a's floating pane + composer:
  activeHost = 'host-offline';
  const mask = new mod.namespace.TermMask({ hostID: 'host-a', term });
  await mask.scan();
  assert.equal(mask.fails, 0, 'online host-a floating pane must not fail closed when active host is offline');
  assert.deepEqual(callsByHost.map((c) => ({ host: c.host, lines: [...c.lines].map((l) => l.trimEnd()) })), [{ host: 'host-a', lines: ['SECRET_A'] }]);

  const input = dom.document.createElement('textarea');
  input.value = 'clean text';
  const stop = mod.namespace.maskField(input, undefined, 'host-a');
  await new Promise((r) => setImmediate(r));
  assert.equal(input.classList.contains('mask-secret'), false, 'host-a composer must not fail closed on offline activeHost');
  assert.equal(callsByHost[1].host, 'host-a');
  stop();
  mask.dispose();
});

test('Specs #3 & #8: ports.js, agentplan.js, and workspace-notes.js registerDialog, guard Escape/IME, and yield z-index below .backdrop', () => {
  const portsSrc = readJS('ports.js');
  const planSrc = readJS('agentplan.js');
  const wnSrc = readJS('workspace-notes.js');
  const appCss = readCSS('app.css');
  const planCss = readCSS('agentplan.css');

  assert.match(portsSrc, /popDialog\s*=\s*registerDialog\(/);
  assert.match(portsSrc, /bus\.on\('host',\s*\(\)\s*=>\s*closePop\(false\)\)/);
  assert.match(portsSrc, /popIme\?\.ownsKeyDown\(e\)\s*\|\|\s*isImeOwned\(e\)/);
  assert.match(appCss, /\.ports-pop:has\(~\s*\.backdrop\)[^{]*\{\s*z-index:\s*850;\s*\}/);

  assert.match(planSrc, /planDialog\s*=\s*registerDialog\(/);
  assert.match(planSrc, /bus\.on\('host',\s*\(\)\s*=>\s*close\(false\)\)/);
  assert.match(planSrc, /isImeOwned\(e\)\s*\|\|\s*menuOpen\(\)/);
  assert.match(planCss, /\.plan-pop\s*\{\s*position:\s*fixed;\s*z-index:\s*1000;/);
  assert.match(planCss, /\.plan-pop:has\(~\s*\.backdrop\)[^{]*\{\s*z-index:\s*850;\s*\}/);

  assert.match(wnSrc, /wsDialog\s*=.*registerDialog\(/);
  assert.match(appCss, /\.ws-details-pop:has\(~\s*\.backdrop\)[^{]*\{\s*z-index:\s*850;\s*\}/);
});

test('Specs #4, #5, #6: quickcommands.js, cmdblocks.js, drop.js, workspace-notes.js, and consult.js enforce host/loopback isolation', () => {
  const qcSrc = readJS('quickcommands.js');
  const cbSrc = readJS('cmdblocks.js');
  const dropSrc = readJS('drop.js');
  const wnSrc = readJS('workspace-notes.js');
  const consultSrc = readJS('consult.js');

  assert.match(qcSrc, /const hostID = pane\.hostID \|\| activeHostID\(\)/);
  assert.match(qcSrc, /term\.paneOf\(pane\.id,\s*hostID\)\s*===\s*pane/);
  assert.match(qcSrc, /writesPaused\(opts\.hostID\)/);
  assert.match(cbSrc, /请先切回这个终端所在的主机和工作区，再存为常用命令/);

  assert.match(dropSrc, /hostID\s*=\s*paneEl\.dataset\.host\s*\|\|\s*undefined/);
  assert.match(dropSrc, /paneOf\(termId,\s*hostID\)/);
  assert.match(dropSrc, /!sameHostID\(t\.pane\.hostID,\s*activeHostID\(\)\)/);

  assert.doesNotMatch(wnSrc, /openExternal\(/);
  assert.match(wnSrc, /openSystem\(href,\s*hostID\)/);
  assert.match(wnSrc, /openSystem\(l\.url,\s*st\?\.hostID\)/);
  assert.doesNotMatch(consultSrc, /openExternal\(/);
  assert.match(consultSrc, /openSystem\(href,\s*at\.hostID\)/);
});

test('Specs #7, #9, #10: model-tiers.js, debate.js, and cli-env.js suppress stale post-await modals and deduplicate in-flight actions', async () => {
  const dom = createDOM();
  const h = makeH(dom.document);
  let activeHost = 'host-a';
  let modalsOpened = 0;
  let resolvePreview = null;

  // Exercise real cli-env.js across host switch + Settings hidden state:
  const ctx = vm.createContext({ document: dom.document, Map, Set, Promise, Array, Object, String });
  const synth = (id, obj) => new SyntheticModule(Object.keys(obj), function () {
    for (const [k, v] of Object.entries(obj)) this.setExport(k, v);
  }, { context: ctx, identifier: id });
  const cliStubs = {
    './util.js': { h },
    './api.js': {
      apiFor: (host) => ({
        cliEnv: async () => ({ files: host === 'host-a' ? [{ path: '~/.claude/settings.json', scope: 'user', tool: 'claude', fixable: true, keys: ['PATH'] }] : [] }),
        cliEnvPreview: () => new Promise((r) => { resolvePreview = r; }),
        cliEnvFix: async () => ({}),
      }),
    },
    './host-client.js': { activeHostID: () => activeHost },
    './ui.js': { modal: async () => { modalsOpened++; }, toast: noop, toastError: noop },
    './error-detail.js': { errorView: () => 'err', showError: noop },
    './cli-env-model.js': await import('../../js/cli-env-model.js'),
  };
  const cliMod = new SourceTextModule(readJS('cli-env.js'), { context: ctx, identifier: 'cli-env.js' });
  await cliMod.link((spec) => synth(spec, cliStubs[spec]));
  await cliMod.evaluate();

  const settingsWrap = h('div');
  const boxA = cliMod.namespace.cliEnvSettings();
  settingsWrap.append(boxA);
  dom.document.body.append(settingsWrap);
  await new Promise((r) => setImmediate(r));
  assert.equal(cliMod.namespace.cliEnvFound(), true);

  // Click preview twice while in flight, then switch to host-b before resolving:
  const btn = boxA.querySelector('.cli-env-preview');
  btn.click();
  btn.click();
  activeHost = 'host-b';
  assert.equal(cliMod.namespace.cliEnvFound(), false, 'cliEnvFound is scoped per host');
  resolvePreview({ file: '~/.claude/settings.json', diff: '-a\n+b', revision: 'r1' });
  await new Promise((r) => setImmediate(r));
  assert.equal(modalsOpened, 0, 'stale cli-env preview modal suppressed after host switch');

  const mtSrc = readJS('model-tiers.js');
  assert.match(mtSrc, /deliver\(\{\s*run:\s*a\.run,\s*hostID:\s*host,\s*valid:\s*stillHere/);
  assert.match(mtSrc, /const d = await api\.defaultModelTiers\(\);\s*if \(!visibleBox\(\)\) return;/);

  const debateSrc = readJS('debate.js');
  assert.match(debateSrc, /openingDebates\.has\(inflightKey\)/);
  assert.match(debateSrc, /if \(!stillValid\(\)\) return;/);
});
