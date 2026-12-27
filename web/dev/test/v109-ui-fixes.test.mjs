import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { HostScopedMap } from '../../js/host-client.js';
import * as M from '../../js/delivery-model.js';

const readJS = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');

test('quickcommands.js imports toastError so restore failure does not throw ReferenceError', () => {
  const src = readJS('quickcommands.js');
  assert.match(src, /import \{[^}]*\btoastError\b[^}]*\} from '\.\/ui\.js';/);
});

test('browser.js openArgo isolates cross-host loopback URLs instead of opening active host browser', () => {
  const src = readJS('browser.js');
  const start = src.indexOf('const linkPlan =');
  const end = src.indexOf('\nbus.on(\'open-url\'', start);
  assert.ok(start > 0 && end > start);

  const PAGE = 'host-local';
  const VIA = 'host-via';
  const DIRECT = 'host-direct';
  const views = {
    [PAGE]: { id: PAGE, kind: 'local' },
    [VIA]: { id: VIA, kind: 'remote', browserViaDevMachine: true },
    [DIRECT]: { id: DIRECT, kind: 'remote', browserViaDevMachine: false },
  };
  let active = PAGE;
  const calls = [];

  const { isLoopbackUrl, loopbackOpenPlan } = vm.runInNewContext(
    readJS('host-egress-model.js').replace(/^export /gm, '') + '\n({ isLoopbackUrl, loopbackOpenPlan });',
    { URL },
  );

  const ctx = vm.createContext({
    activeHostID: () => active,
    pageHostID: () => PAGE,
    inNativeShell: () => true,
    hostView: (id) => views[id] || null,
    isLoopbackUrl,
    loopbackOpenPlan,
    refuseLoopback: (u, h) => calls.push(['refuse', u, h]),
    offerSystemBrowserUrl: (u, h) => calls.push(['offer-system', u, h]),
    openSystem: (u, h) => calls.push(['open-system', u, h]),
    openInLoom: (u) => calls.push(['open-in-loom', u]),
  });

  const openArgo = vm.runInContext(`${src.slice(start, end)}\nopenArgo;`, ctx);

  // Remote VIA loopback clicked while activeHostID is PAGE -> offers remote tunnel, NEVER openInLoom on local Mac!
  active = PAGE;
  calls.length = 0;
  openArgo('http://127.0.0.1:8080/', { hostID: VIA });
  assert.deepEqual(calls, [['offer-system', 'http://127.0.0.1:8080/', VIA]]);

  // Local Mac loopback clicked from floated local pane while activeHostID is VIA -> opens local system browser!
  active = VIA;
  calls.length = 0;
  openArgo('http://localhost:5173/', { hostID: PAGE });
  assert.deepEqual(calls, [['open-system', 'http://localhost:5173/', PAGE]]);
});

test('delivery.js @-completion dismissed mid-request stays closed and does not reopen as a zombie popup', async () => {
  const src = readJS('delivery.js');
  const start = src.indexOf('  function hideList()');
  const end = src.indexOf('  const resumeTyped =', start);
  assert.ok(start > 0 && end > start);

  let resolveComplete;
  const completeGate = new Promise((r) => { resolveComplete = r; });

  const lb = {
    id: 'dq-lb-t1',
    hidden: true,
    attrs: {},
    children: [],
    setAttribute(k, v) { this.attrs[k] = v; },
    replaceChildren(...kids) { this.children = kids; },
  };
  const ta = {
    value: '@foo',
    selectionStart: 4,
    attrs: {},
    setAttribute(k, v) { this.attrs[k] = v; },
    removeAttribute(k) { delete this.attrs[k]; },
    setSelectionRange(s) { this.selectionStart = s; },
  };
  const compEl = { isConnected: true };
  const composers = new HostScopedMap(() => 'h1');
  composers.bound('h1').set('t1', { el: compEl });

  const ctx = vm.createContext({
    M,
    seq: 0,
    items: [],
    optionEls: [],
    sel: -1,
    at: null,
    cut: '',
    sessionList: [],
    workersOpen: false,
    lb,
    ta,
    el: compEl,
    id: 't1',
    hostID: 'h1',
    ws: 'w1',
    run: 'run-1',
    engine: 'claude',
    p: { agent: { engine: 'claude' }, info: { cwd: '/repo' } },
    activeHostID: () => 'h1',
    app: { wsId: 'w1' },
    agentActive: () => true,
    composers,
    closeComposer: () => {},
    debounce: (fn) => { const f = (...a) => fn(...a); f.cancel = () => {}; return f; },
    hostApi: {
      complete: () => completeGate,
      completeSessions: async () => [],
    },
    slashTable: async () => [],
    h: (tag, attrs, ...kids) => ({ tag, attrs, kids, id: attrs?.id || '' }),
    icon: () => ({}),
    cliLogo: () => ({}),
    whenText: () => '',
    addQuote: () => true,
    afterEdit: () => {},
    keepDraft: () => {},
    notice: { textContent: '', dataset: {} },
    errorLine: (e) => String(e),
    showError: () => {},
  });

  const { hideList, lookup, isHidden } = vm.runInContext(
    `${src.slice(start, end)}\n({ hideList, lookup, isHidden: () => lb.hidden });`,
    ctx,
  );

  const pendingLookup = lookup();
  await new Promise((r) => setImmediate(r));
  // User presses Escape / blurs while complete() is in flight!
  hideList();
  resolveComplete({ files: [{ path: 'foo.js', dir: false }] });
  await pendingLookup;
  assert.equal(isHidden(), true, 'dismissed completion list must stay hidden when stale request resolves');
});

test('delivery.js closeComposer and openQueue respect pane hostID for floated panes across hosts', async () => {
  const src = readJS('delivery.js');
  const closeStart = src.indexOf('function closeComposer(');
  const closeEnd = src.indexOf('\n// TerminalPane.dispose', closeStart);
  assert.ok(closeStart > 0 && closeEnd > closeStart);

  let activeHost = 'host-b';
  const composers = new HostScopedMap(() => activeHost);
  let removed = false;
  let focused = false;
  composers.bound('host-a').set('t1', {
    keepDraft: { cancel() {} },
    unmask() {},
    ta: { value: 'draft', selectionStart: 5 },
    draftOwner: { hostID: 'host-a' },
    el: { remove() { removed = true; } },
  });

  const closeCtx = vm.createContext({
    composers,
    activeHostID: () => activeHost,
    saveDraft() {},
    renderCodeContexts() {},
    paneOf: (id, h) => (id === 't1' && h === 'host-a' ? { floating: true, refit() {}, focus() { focused = true; } } : null),
  });
  const closeComposer = vm.runInContext(`${src.slice(closeStart, closeEnd)}\ncloseComposer;`, closeCtx);
  closeComposer('t1', { hostID: 'host-a' });
  assert.equal(composers.bound('host-a').has('t1'), false, 'closes composer in host-a bound map even while host-b is active');
  assert.equal(removed, true);
  assert.equal(focused, true, 'floated pane refocuses cleanly');
});
