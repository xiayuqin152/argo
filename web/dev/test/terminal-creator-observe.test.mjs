import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { pathToFileURL } from 'node:url';

// Execute the production observation method with inert adapters. No DOM,
// network, browser, PTY, or timer is created by this fixture.
const root = path.resolve(process.cwd());
const source = fs.readFileSync(path.join(root, 'web/js/terminals.js'), 'utf8');
const { terminalCreatorLines } = await import(pathToFileURL(path.join(root, 'web/js/terminal-creator-model.js')));
const start = source.indexOf('  observeTerminal(t, after = null) {');
const end = source.indexOf('  // FT66-02:', start);
assert.ok(start >= 0 && end > start);
const method = source.slice(start, end);

function fixture() {
  const panes = new Map();
  let paints = 0;
  let tabTitle;
  let headerTitle;
  const context = vm.createContext({
    hostFocused: () => true, isFloating: () => false, panes,
    app: { wsId: 'fixture-ws', terms: new Map() },
    unmanagedSignature: (value) => JSON.stringify(value),
    remoteSignature: (value) => JSON.stringify(value),
    renderTabs: () => { paints++; tabTitle = terminalCreatorLines(pane.info).join('\n'); },
    tabOf: () => null, applyBroadcast: () => {}, reconcileBroadcast: () => {},
    bus: { emit: () => {} },
  });
  vm.runInContext(`this.Pane = class { ${method} };`, context);
  const pane = new context.Pane();
  Object.assign(pane, {
    id: 'fixture-terminal', key: 'terminal:fixture-terminal', hostID: 'fixture-host', ctx: 'fixture-context',
    info: { id: 'fixture-terminal', ws: 'fixture-ws', alive: true, title: 'shell',
      creator: { execution: 'fixture-execution', name: 'fixture worker', state: 'running', outcome: 'running' } },
    label() { return this.info.title; }, applySetupSummary() {},
    update() { headerTitle = terminalCreatorLines(this.info).join('\n'); },
  });
  panes.set(pane.key, pane);
  tabTitle = terminalCreatorLines(pane.info).join('\n');
  return { pane, get paints() { return paints; }, get tabTitle() { return tabTitle; }, get headerTitle() { return headerTitle; } };
}

for (const [scenario, creator, changed] of [
  ['state', { state: 'done' }, true],
  ['outcome', { outcome: 'partial' }, true],
  ['name', { name: 'renamed worker' }, true],
  ['execution', { execution: 'fixture-next-execution' }, true],
  ['metadata read failure', { state: 'unknown', error: 'fixture metadata unavailable' }, true],
  ['unchanged clone', {}, false],
]) {
  test(`creator ${scenario} observation repaints only display changes`, () => {
    const f = fixture();
    const next = { ...f.pane.info.creator, ...creator };
    const oldTitle = f.tabTitle;
    f.pane.observeTerminal({ ...f.pane.info, creator: next });
    assert.deepEqual(f.pane.info.creator, next, 'observation must reach the pane');
    assert.equal(f.headerTitle, terminalCreatorLines({ ...f.pane.info, creator: next }).join('\n'));
    assert.equal(f.paints > 0, changed, `CREATOR_ONLY_TAB_REFRESH: ${scenario}`);
    assert.equal(f.tabTitle, f.headerTitle);
    if (!changed) assert.equal(f.tabTitle, oldTitle);
  });
}

test('UX-38: observeTerminal clears omitted setup and scheduled fields, clears setupText, and stops watchSetup poller', () => {
  const f = fixture();
  let unwatched = 0;
  f.pane.info.setup = { state: 'running', summary: 'npm install' };
  f.pane.info.scheduled = { id: 'sched-1', nextAt: '2026-12-01T00:00:00Z' };
  f.pane.setupText = '正在初始化工作树…';
  f.pane.unwatchSetup = () => { unwatched++; };
  f.pane.applySetupSummary = function () {
    if (!this.info.setup) {
      this.unwatchSetup?.();
      this.setupText = '';
    }
  };
  const next = { id: 'fixture-terminal', ws: 'fixture-ws', alive: true, title: 'shell', cwdNow: '/ordinary/dir', creator: f.pane.info.creator };
  f.pane.observeTerminal(next);
  assert.equal(f.pane.info.setup, undefined, 'omitted setup must be cleared on pane.info');
  assert.equal(f.pane.info.scheduled, undefined, 'omitted scheduled must be cleared on pane.info');
  assert.equal(f.pane.setupText, '', 'setup banner text must clear when setup is omitted');
  assert.equal(unwatched, 1, 'active watchSetup poller must stop');
});
