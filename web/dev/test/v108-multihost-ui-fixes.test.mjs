import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { HostScopedMap } from '../../js/host-client.js';

const readJS = (name) => fs.readFileSync(new URL(`../../js/${name}`, import.meta.url), 'utf8');

test('reopenHere guards host+workspace focus and never adopts Host A terminal into Host B', async () => {
  const src = readJS('terminals.js');
  const start = src.indexOf('async function reopenHere(p) {');
  const end = src.indexOf('\nfunction paneOutput(pane) {', start);
  assert.ok(start > 0 && end > start);

  let activeHost = 'host-a';
  let activeWs = 'ws-1';
  const adopted = [];
  let resolveCreate;
  const createGate = new Promise((r) => { resolveCreate = r; });

  const pane = {
    hostID: 'host-a',
    ws: 'ws-1',
    ctx: 'root:/repo',
    key: 'terminal:t1',
    info: { alive: false, cwd: '/repo', exitCode: 0 },
    term: { cols: 80, rows: 24 },
  };
  const panes = new Map([['terminal:t1', pane]]);

  const ctx = vm.createContext({
    activeHostID: () => activeHost,
    stillFocused: (f) => f.hostID === activeHost && f.wsID === activeWs,
    tabOf: () => ({}),
    reopeningHere: new Set(),
    apiFor: (h) => ({
      createTerminal: async () => {
        assert.equal(h, 'host-a');
        await createGate;
        return { id: 't2', ws: 'ws-1', cwd: '/repo' };
      },
    }),
    app: { get wsId() { return activeWs; }, ws: {} },
    contextOf: () => 'root:/repo',
    defaultRoot: () => '/repo',
    prevOutputTail: () => '',
    paneOutput: () => ({ text: '' }),
    PREV_LINES: 20,
    toastError: () => {},
    panes,
    adoptTerminal: (info) => adopted.push([activeHost, info.id]),
    swapPaneTerminal: () => { throw new Error('must not swap after host switch'); },
    termKey: (id) => `terminal:${id}`,
  });

  const reopenHere = vm.runInContext(`${src.slice(start, end)}\nreopenHere;`, ctx);
  const running = reopenHere(pane);
  await new Promise((r) => setImmediate(r));

  // Switch host from host-a to host-b (same ws-1!) while createTerminal is in flight
  activeHost = 'host-b';
  resolveCreate();
  assert.equal(await running, false);
  assert.deepEqual(adopted, [], 'must not adopt host-a terminal into host-b');
});

test('checkCodexRules scopes cache and redraw callback per host', async () => {
  const src = readJS('terminals.js');
  const start = src.indexOf('const codexRulesOf = new HostScopedMap();');
  const end = src.indexOf('\n// ---------- linkage targets ----------', start);
  assert.ok(start > 0 && end > start);

  let activeHost = 'host-a';
  let redraws = 0;
  let resolveA;
  const gateA = new Promise((r) => { resolveA = r; });

  const ctx = vm.createContext({
    HostScopedMap,
    activeHostID: () => activeHost,
    hostFocused: (h) => h === activeHost,
    apiFor: (h) => ({
      codexRules: async () => {
        if (h === 'host-a') {
          await gateA;
          return { files: ['CLAUDE.md'] };
        }
        return { files: [] };
      },
    }),
  });

  const { codexRulesOf, checkCodexRules } = vm.runInContext(
    `${src.slice(start, end)}\n({ codexRulesOf, checkCodexRules });`,
    ctx,
  );

  checkCodexRules('ws-1', '/work/app', () => { redraws++; }, 'host-a');
  activeHost = 'host-b';
  resolveA();
  await new Promise((r) => setImmediate(r));

  assert.deepEqual(codexRulesOf.bound('host-a').get('/work/app'), ['CLAUDE.md']);
  assert.equal(codexRulesOf.bound('host-b').get('/work/app'), undefined);
  assert.equal(redraws, 0, 'unfocused host response must not redraw host-b menu');
});

test('race.js and browser.js pin multi-host APIs, per-host role cache, and pane-owned popovers', () => {
  const raceSrc = readJS('race.js');
  assert.match(raceSrc, /storageSlot\('loom\.race\.recent', hostID\)/);
  assert.match(raceSrc, /shareDialog\(view, m, raceApi\)/);
  assert.match(raceSrc, /openRaceCompare\(late\.id, focus\.hostID\)/);
  assert.match(raceSrc, /workspace: focus\.wsID/);
  assert.match(raceSrc, /const cachedRolesByHost = new Map\(\)/);

  const browserSrc = readJS('browser.js');
  assert.doesNotMatch(browserSrc, /\bapi\.listDemos\b|\bapi\.deleteDemo\b|\bapi\.redact\b/);
  assert.match(browserSrc, /closeHistoryPopover\.pane === this\.key/);
  assert.match(browserSrc, /closeProblemsPopover\.pane === this\.key/);
  assert.match(browserSrc, /if \(this\.barTimer\) clearTimeout\(this\.barTimer\)/);
});
