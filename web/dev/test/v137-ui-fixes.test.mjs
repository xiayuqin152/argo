import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const readJS = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');

test('Spec #1: switchWorkspace/switchContext and center pane focus dismiss Settings and Overview while preserving passive/auto/floating paths', () => {
  const mainSrc = readJS('main.js');
  assert.match(mainSrc, /const allowAgentFocus = \(\) => !dialogOpen\(\) && !menuOpen\(\) && !settings\.settingsOpen\(\) && !overview\.overviewOpen\(\) && !activeInput\(Date\.now\(\), inputAt\);/);
  assert.match(mainSrc, /if \(!auto && !passive && !provisional\) closeSettingsForNavigation\(\);/);
  assert.match(mainSrc, /function closeSettingsForNavigation\(\)\s*\{\s*if \(settings\.settingsOpen\(\)\) settings\.closeSettings\(\{ focus: false \}\);\s*if \(overview\.overviewOpen\(\)\) overview\.closeOverview\(\{ restore: false \}\);\s*\}/);
  assert.match(mainSrc, /bus\.on\('reveal-center', closeSettingsForNavigation\);/);

  const termSrc = readJS('terminals.js');
  assert.match(termSrc, /bus\.emit\('reveal-center'\);\s*tab\.focus = key;/);
  assert.match(termSrc, /if \(focus && ctx === cur\(\)\) \{[\s\S]*?bus\.emit\('reveal-center'\);/);
});

test('Spec #2: closePaneOnce and closeFloatingPane recheck focus/liveness immediately after await queueNoteOf before confirmDialog', () => {
  const termSrc = readJS('terminals.js');
  assert.match(termSrc, /const note = await queueNoteOf\(\[p\.agent\?\.run\], p\.hostID \|\| \(typeof activeHostID === 'function' \? activeHostID\(\) : undefined\)\);\s*if \(!stillFocused\(focus\) \|\| panes\.get\(key\) !== p\) return;/);
  assert.match(termSrc, /const note = await queueNoteOf\(\[p\.agent\?\.run\], hostID\);\s*if \(p\.released \|\| \(typeof isFloating === 'function' && !isFloating\(p\)\)\) return false;/);
});

test('Spec #3: cross-host floating Agent restart and swapTerminal work without breaking non-floating foreign-host isolation', async () => {
  const termSrc = readJS('terminals.js');
  assert.match(termSrc, /export function swapTerminal\(oldId, info, hostID = activeHostID\(\)\)/);
  assert.match(termSrc, /if \(p\.ws !== app\.wsId \|\| !sameActiveHost \|\| !eqHost\(p\.hostID \|\| activeHost, activeHost\)\)/);

  const rstSrc = readJS('restart.js');
  assert.match(rstSrc, /if \(a\?\.hostID && !eqHost\(a\.hostID, focus\.hostID\) && !floatingPane\) return null;/);
  assert.match(rstSrc, /swapTerminal\(res\.old \|\| curPane\.id, res\.terminal, targetHost\)/);

  // Behavioral VM check: restartAgent allows mounted cross-host floating pane while rejecting non-floating foreign card.
  const stripped = rstSrc.replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const calls = [];
  const swapped = [];
  const floatPane = { id: 't-float-a', hostID: 'host-a', ws: 'ws-a', kind: 'terminal', floating: true, released: false, agent: { run: 'run-a' }, showBanner() {} };
  const ctx = vm.createContext({
    String, Set, Promise,
    bus: { emit: (...a) => calls.push(['bus', ...a]) },
    h: () => ({}),
    apiFor: (id) => ({
      restartAgent: async (run, body) => {
        calls.push(['restart', id, run, body]);
        return { old: 't-float-a', terminal: { id: 't-float-a2', ws: 'ws-a' } };
      },
    }),
    app: { wsId: 'ws-b' },
    focusRef: () => ({ hostID: 'host-b', wsID: 'ws-b' }),
    stillFocused: (f) => f.hostID === 'host-b' && f.wsID === 'ws-b',
    register() {},
    modal: async () => null,
    toast() {},
    allPanes: () => [],
    paneOf: (id, hID) => (id === 't-float-a' && hID === 'host-a' ? floatPane : null),
    swapTerminal: (oldId, info, hID) => swapped.push([oldId, info.id, hID]),
    adoptTerminal: () => { throw new Error('must not adopt cross-host floating terminal into active host'); },
    defaultSize: () => ({ cols: 80, rows: 24 }),
    codexContextDialog: async () => null,
    interruptAgent: async () => ({ stopped: true }),
    openAgentPicker() {},
    currentCard: () => null,
    cardOf: () => null,
    titleOf: (a) => a.title || a.run,
    interruptBlock: () => '',
    restartBlock: () => '',
    busyNow: () => false,
    batchText: () => ({ text: '', kind: '' }),
  });
  const { restartAgent } = vm.runInContext(`${stripped}\n({ restartAgent })`, ctx);

  // 1. Foreign card with NO floating pane is rejected with zero API calls:
  const rForeign = await restartAgent({ run: 'run-other', hostID: 'host-a', terminal: 't-other', state: 'idle' });
  assert.equal(rForeign, null);
  assert.deepEqual(calls, []);

  // 2. Mounted cross-host floating pane restarts on host-a and swaps with hostID = 'host-a':
  const rFloat = await restartAgent({ run: 'run-a', hostID: 'host-a', ws: 'ws-a', terminal: 't-float-a', state: 'idle' });
  assert.equal(rFloat?.terminal?.id, 't-float-a2');
  assert.equal(calls.length, 1, 'no spurious active-host agents-changed emitted');
  assert.equal(calls[0][1], 'host-a');
  assert.deepEqual(swapped, [['t-float-a', 't-float-a2', 'host-a']]);
});

test('Specs #4, #5: compact-recall & trust-notice dedupe/parked-pane guards, and session-vault keyboard anchor + menuSeq/locationSeq guards', () => {
  const crSrc = readJS('compact-recall.js');
  assert.match(crSrc, /const inFlightRecall = new WeakMap\(\);/);
  assert.match(crSrc, /if \(!run \|\| inFlightRecall\.has\(pane\)\) return;/);
  assert.match(crSrc, /finally \{\s*inFlightRecall\.delete\(pane\);\s*\}/);

  const tnSrc = readJS('trust-notice.js');
  assert.match(tnSrc, /const inFlightTrust = new WeakMap\(\);/);
  assert.match(tnSrc, /if \(!run \|\| inFlightTrust\.has\(pane\)\) return;/);
  assert.match(tnSrc, /finally \{\s*inFlightTrust\.delete\(pane\);\s*\}/);

  const svSrc = readJS('session-vault.js');
  assert.match(svSrc, /let restoreLoaded = false, menuSeq = 0, locationSeq = 0, menuRequest = null;/);
  assert.match(svSrc, /if \(!visible\(\) \|\| seq !== locationSeq\) return;/);
  assert.match(svSrc, /if \(!visible\(\) \|\| seq !== menuSeq \|\| \(anchor && anchor\.isConnected === false\)\) return;/);
  assert.match(svSrc, /contextMenu\(x, y, actions\(d\), anchor \? \{ anchor, label: '会话操作' \} : \{ label: '会话操作' \}\);/);
});
