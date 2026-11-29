// Real xterm -> reader -> Worker -> selection/decoration intersections.
// Run directly with Node inside C1; no child --test, browser or live terminal.
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { createHash } from 'node:crypto';
import vm from 'node:vm';
import { Terminal } from '../vendor/xterm/xterm.mjs';
import { Unicode11Addon } from '../vendor/xterm/addon-unicode11.mjs';
import { reflowRevision } from '../vendor/xterm/deferred-reflow.mjs';
import { extractText } from '../js/termexport-model.js';
import { snapshotBuffer, mapBufferMatches, makeMatcher, scrollToRow } from '../js/termsrch-model.js';
import { SearchAddon } from '../js/termsrch-addon.js';
import { SearchWorkerClient, SearchCancelled } from '../js/termsrch-client.js';
import { observeSearchSource, sourceStamp, sameSource } from '../js/termsrch-reader.js';
import { asset } from '../js/util.js';
import { activeHostID, pageOrigin, setActiveHost, setHostDirectory } from '../js/host-client.js';
import { NodeSearchWorker } from './termsrch-worker-node.mjs';
import { stubSelection } from './termsrch-selection-stub.mjs';

const workers = [], terminals = [], clients = [], completed = [];
let assertions = 0;
const eq = (a, b, message) => { assertions++; assert.deepEqual(a, b, message); };
const ok = (a, message) => { assertions++; assert.ok(a, message); };
const write = (term, value) => new Promise(resolve => term.write(value, resolve));
const theme = { matchBackground: '#ff0', activeMatchBackground: '#f00' };
const options = { decorations: theme, caseSensitive: true };
const imports = Object.fromEntries(['/js/terminal-diagnostics.js', '/js/termsrch-worker.js', '/js/termsrch-model.js', '/vendor/xterm/addon-search.mjs'].map(path => {
  const hash = createHash('sha256').update(readFileSync(new URL('..' + path, import.meta.url))).digest('hex').slice(0, 24);
  return [path, path + '?v=' + hash];
}));
globalThis.document = { querySelector: () => ({ textContent: JSON.stringify({ imports }) }) };
asset('/js/termsrch-model.js');
delete globalThis.document;

function worker() { const instance = new NodeSearchWorker(); workers.push(instance); return instance; }
function fixture(cols = 20, rows = 6, scrollback = 5000) {
  const term = new Terminal({ cols, rows, scrollback, allowProposedApi: true });
  terminals.push(term);
  term.loadAddon(new Unicode11Addon()); term.unicode.activeVersion = '11';
  stubSelection(term);
  const addon = new SearchAddon({ deadline: 1000, workerFactory: worker });
  term.loadAddon(addon);
  return { term, addon };
}
const shape = decorations => decorations.map(d => [d.marker.line, d.options.x, d.options.width]);
const backgrounds = addon => shape(addon._decorationManager._highlightDecorations.map(item => item.decoration));
function text(term, expected) {
  eq(extractText(term.buffer.active, term.cols), expected);
  eq(snapshotBuffer(term).text.trimEnd(), expected);
}
async function selected(f, query, expected, segments) {
  ok(await f.addon.findNext(query, options));
  eq(f.term.getSelection(), expected);
  if (segments) {
    eq(backgrounds(f.addon), segments);
    eq(shape(f.addon._resultTracker.selectedDecoration.decorations), segments);
  }
}

const source = readFileSync(new URL('../js/termsrch.js', import.meta.url), 'utf8');
const start = source.indexOf('async function jumpToMatch(');
const end = source.indexOf('// FT10-02: a conversation match', start);
ok(start >= 0 && end > start);
class OwnedClient extends SearchWorkerClient {
  constructor() { super({ workerFactory: worker }); clients.push(this); }
}
async function jump(f, onReveal) {
  let focused = false;
  const pane = { key: 'fixture', term: f.term, opened: true, syncing: false, focus() { focused = true; } };
  const context = vm.createContext({
    SearchWorkerClient: OwnedClient, SearchCancelled, observeSearchSource, sourceStamp, sameSource,
    snapshotBuffer, mapBufferMatches, scrollToRow, asset,
    env: { paneOf: () => pane, revealPane: () => { onReveal(); return true; } },
    stillFocused: () => true, requestAnimationFrame: fn => setImmediate(fn), waitFor: async predicate => !!predicate(),
  });
  vm.runInContext(source.slice(start, end) + '\nthis.jump = jumpToMatch;', context);
  const ctl = new AbortController();
  const result = await context.jump({ id: 'fixture', ws: 'fixture-ws' }, { text: 'abcdefghijklmnopqrstuvwxy', occurrence: 0 },
    { query: 'tuvw', caseSensitive: true }, { focus: { hostID: 'fixture-host', wsID: 'fixture-ws' },
      intent: () => true, valid: () => true, signal: ctl.signal });
  return { result, focused };
}

try {
  const f = fixture();
  await write(f.term, 'abcdefghijklmnopqrstuvwxy');
  f.term.resize(10, 6);
  text(f.term, 'abcdefghijklmnopqrstuvwxy');
  const snapshot = snapshotBuffer(f.term);
  const [hidden] = mapBufferMatches(snapshot, makeMatcher('klmn')(snapshot.text));
  eq(hidden.pendingLayout, true);
  f.term.clearSelection();
  assertions++;
  await assert.rejects(f.addon.findNext('klmn', options), /待重排/);
  eq(f.term.hasSelection(), false);
  eq(f.addon.reader, null);
  ok(workers.at(-1).terminated);
  completed.push('hidden-retained-match-explicit-error-and-worker-release');

  f.term.resize(40, 6);
  text(f.term, 'abcdefghijklmnopqrstuvwxy');
  await selected(f, 'tuvw', 'tuvw', [[0, 19, 1], [1, 0, 3]]);
  const original = f.addon._decorationManager._highlightDecorations.map(item => item.decoration);
  ok(await f.addon.findPrevious('tuvw', options));
  eq(f.term.getSelection(), 'tuvw');
  f.addon.refreshDecorations({ ...theme, matchBackground: '#0ff' });
  eq(backgrounds(f.addon), [[0, 19, 1], [1, 0, 3]]);
  ok(original.every(d => d.isDisposed));
  await selected(f, 'u', 'u', [[1, 0, 1]]);
  ok(await f.addon.findPrevious('u', options));
  eq(f.term.getSelection(), 'u');
  completed.push('grown-prefix-no-capacity-padding-forward-reverse-theme');

  for (const [output, query, expected] of [['abcd中z', 'd中', 'abcd中z'], ['abcd 中z', 'd 中', 'abcd 中z']]) {
    const wide = fixture(5);
    await write(wide.term, output); wide.term.resize(3, 6); wide.term.resize(10, 6);
    text(wide.term, expected);
    await selected(wide, query, query, [[0, 3, 2], [1, 0, 2]]);
    completed.push(output.includes(' ') ? 'typed-space-across-retained-wrap' : 'wide-wrap-pad-across-retained-wrap');
  }

  const utf8 = fixture(9);
  const body = '总态思怀😀e\u0301中';
  for (const byte of Buffer.from(body)) await write(utf8.term, Uint8Array.of(byte));
  text(utf8.term, body);
  await selected(utf8, '怀😀e\u0301', '怀😀e\u0301');
  completed.push('actual-utf8-decoder-wide-surrogate-and-combining');

  const history = fixture();
  await write(history.term, 'A'.repeat(180) + 'TARGET'); history.term.resize(10, 6);
  await selected(history, 'TARGET', 'TARGET');
  const before = sourceStamp(history.term), revision = reflowRevision(history.term.buffer.active);
  await write(history.term, '!');
  ok(reflowRevision(history.term.buffer.active) > revision);
  eq(sameSource(history.term, before), false);
  text(history.term, 'A'.repeat(180) + 'TARGET!');
  await selected(history, 'TARGET', 'TARGET');
  eq(history.term.getSelectionPosition().start, { x: 0, y: 18 });
  eq(workers.at(-1).requests.at(-1).fullRows, 19);
  eq(workers.at(-1).requests.at(-1).patchRows, 0);
  history.term.options.scrollback = 3; // Private fixture; never persisted.
  await selected(history, 'TARGET', 'TARGET');
  eq(history.term.buffer.normal.length, 9);
  eq(history.term.getSelectionPosition().start, { x: 0, y: 8 });
  history.term.clear(); await selected(history, 'TARGET', 'TARGET');
  eq(history.term.getSelectionPosition().start, { x: 0, y: 0 });
  completed.push('parser-reflow-history-full-reset-scrollback-trim-and-clear');

  for (const action of ['resize', 'utf8-output', 'dispose']) {
    const busy = fixture(); await write(busy.term, 'a'.repeat(32) + '!');
    const pending = busy.addon.findNext('^(a+)+$', { ...options, regex: true }).then(
      () => { throw new Error('stale regex unexpectedly selected'); }, error => error);
    const owned = workers.at(-1); await owned.waitForRequest();
    if (action === 'resize') busy.term.resize(12, 6);
    if (action === 'utf8-output') await write(busy.term, Uint8Array.of(0xe6));
    if (action === 'dispose') busy.term.dispose();
    ok(await pending instanceof SearchCancelled, action);
    ok(owned.terminated); await owned.exited;
    if (action !== 'dispose') await selected(busy, 'aa', 'aa');
    completed.push('real-worker-cancel-on-' + action);
  }

  const reveal = fixture(); await write(reveal.term, 'abcdefghijklmnopqrstuvwxy'); reveal.term.resize(10, 6);
  const shown = await jump(reveal, () => reveal.term.resize(40, 6));
  eq(shown.result.ok, true); eq(shown.focused, true); eq(reveal.term.getSelection(), 'tuvw');
  completed.push('actual-workspace-jump-rechecks-retained-text-after-reveal');
  const pendingView = fixture(); await write(pendingView.term, 'abcdefghijklmnopqrstuvwxy'); pendingView.term.resize(10, 6);
  const preview = await jump(pendingView, () => {});
  eq(preview.result.ok, false); ok(preview.result.reason.includes('待重排')); eq(preview.focused, false);
  eq(pendingView.term.hasSelection(), false);
  completed.push('workspace-hidden-retained-match-remains-preview');

  const teamSource = readFileSync(new URL('../js/team.js', import.meta.url), 'utf8');
  const teamStart = teamSource.indexOf('class TranscriptPane {');
  const teamEnd = teamSource.indexOf("registerPaneType('transcript'", teamStart);
  ok(teamStart >= 0 && teamEnd > teamStart);
  const priorWorker = globalThis.Worker;
  const requests = [];
  let loader;
  const element = () => ({ isConnected: true, addEventListener() {} });
  setHostDirectory([{ id: 'team-a', kind: 'local', state: 'online' }, { id: 'team-b', kind: 'local', state: 'online' }]);
  setActiveHost('team-a');
  globalThis.Worker = class extends NodeSearchWorker {
    constructor(url, settings) {
      eq(url, imports['/js/termsrch-worker.js']);
      eq(settings, { type: 'module', name: 'terminal-search' });
      super(); workers.push(this);
    }
  };
  try {
    const team = vm.createContext({
      Terminal: class extends Terminal { constructor(settings) {
        super({ ...settings, allowProposedApi: true, cols: 20, rows: 6 });
        terminals.push(this); stubSelection(this);
      } },
      SearchAddon, HIGHLIGHT_LIMIT: 1000, FONT: 'fixture', AbortController, activeHostID,
      app: { settings: { termScrollback: 10000 } },
      apiFor: host => ({ taskTranscript: async (...args) => {
        requests.push({ host, id: args[0], signal: args[3].signal });
        return { generation: 'fixture-generation', next: 33, text: 'a'.repeat(32) + '!', status: 'running', ended: false };
      } }),
      bindXtermTheme: () => () => {}, OverlayScrollbarFitAddon: class { activate() {} dispose() {} },
      h: element, icon: element, createPaneCloseButton: element,
      createVisiblePoller: handlers => { loader = handlers; return { start() {}, stop() {}, pause() {}, resume() {},
        refresh: async () => handlers.onData(await handlers.load()) }; },
      bindPageVisibility: () => () => {}, IntersectionObserver: class { observe() {} disconnect() {} },
      closeTerminalSearch() {}, document: { hidden: false }, visiblePane: () => true,
      T: { termText: value => value, stateLabel: value => value },
    });
    vm.runInContext(teamSource.slice(teamStart, teamEnd) + '\nthis.Pane = TranscriptPane;', team);
    const pane = new team.Pane({ id: 'fixture-task' }, 'fixture-context');
    eq(pane.term.options.scrollback, 10000);
    setActiveHost('team-b');
    await pane.poll(); await write(pane.term, '');
    eq(requests.map(({ host, id }) => [host, id]), [['team-a', 'fixture-task']]);
    ok(loader);
    const addon = pane.searchAddon;
    const pending = addon.findNext('^(a+)+$', { ...options, regex: true }).then(
      () => { throw new Error('disposed transcript selected stale regex'); }, error => error);
    const owned = workers.at(-1); await owned.waitForRequest();
    pane.dispose();
    ok(await pending instanceof SearchCancelled);
    eq(pane.searchAddon, null); eq(addon.client.disposed, true);
    eq(requests[0].signal.aborted, true);
    ok(owned.terminated); await owned.exited;
  } finally {
    if (priorWorker === undefined) delete globalThis.Worker; else globalThis.Worker = priorWorker;
  }
  completed.push('real-transcript-bound-host-default-worker-factory-and-dispose');

  const main = readFileSync(new URL('../js/main.js', import.meta.url), 'utf8');
  const diagnostics = main.match(/^\s*diagnosticsVersion: (.+),$/m);
  ok(diagnostics);
  const previousLocation = globalThis.location;
  globalThis.location = { origin: 'https://fixture.invalid' };
  try {
    const version = vm.runInNewContext('(' + diagnostics[1] + ')', { URL, asset, pageOrigin });
    eq(version(), new URL(imports['/js/terminal-diagnostics.js'], 'https://fixture.invalid').searchParams.get('v'));
  } finally {
    if (previousLocation === undefined) delete globalThis.location; else globalThis.location = previousLocation;
  }
  completed.push('diagnostics-content-version-uses-bound-page-origin');

  const costs = [];
  for (const n of [5000, 10000, 20000]) {
    const large = fixture(80, 24, n);
    await write(large.term, Array.from({ length: n + 30 }, (_, i) => 'ROW' + i + '\r\n').join(''));
    await selected(large, 'ROW', 'ROW');
    await write(large.term, 'append\r\n');
    await selected(large, 'ROW', 'ROW');
    const request = workers.at(-1).requests.at(-1);
    eq(request.fullRows, 0);
    ok(request.patchRows <= 25);
    eq(large.term.buffer.normal.length, n + 24);
    costs.push({ n, fullRows: request.fullRows, patchRows: request.patchRows });
    large.term.dispose();
  }
  completed.push('same-n-steady-append-remains-incremental');
  eq(completed.length, 14, 'all integration cases actually executed');
  console.log(JSON.stringify({ cases: completed, assertions, sameN: costs }));
} finally {
  clients.forEach(client => client.dispose());
  terminals.forEach(term => term.dispose());
  workers.forEach(instance => instance.terminate());
  await Promise.all(workers.map(instance => instance.exited));
  eq(workers.every(instance => instance.terminated && Number.isInteger(instance.exitCode)), true);
  console.log(JSON.stringify({ workers: workers.length, joined: workers.length, exitCodes: workers.map(instance => instance.exitCode),
    browser: false, webkit: false }));
}
