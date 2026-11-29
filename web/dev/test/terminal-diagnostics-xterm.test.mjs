import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { savedScrollback, terminalDiagnostics } from '../../js/terminal-diagnostics.js';
import { HostScopedSet, resourceKey } from '../../js/host-client.js';
import { TermPool } from '../../js/termpool.js';
import { pageEvents } from './events-harness.mjs';

const write = (term, text) => new Promise(resolve => term.write(text, resolve));
const no = () => { throw new Error('unexpected activation, storage write or refit'); };
const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const start = source.indexOf("bus.on('settings', (s) => {");
const end = source.indexOf('\n});', start);
assert.ok(start >= 0 && end > start, 'production terminal settings handler');
const settingsSource = source.slice(start, end + 4);
const position = term => {
  const normal = term.buffer.normal;
  return [term.cols, term.rows, normal.baseY, normal.length, normal.cursorX, normal.cursorY, normal.viewportY];
};

test('diagnostics follows real xterm reflow and settings for visible and parked panes', { timeout: 15000 }, async t => {
  for (const n of [5000, 10000, 20000]) await t.test(`N=${n}`, async t => {
    const term = new Terminal({ cols: 20, rows: 4, scrollback: n, allowProposedApi: true });
    const parked = new Terminal({ cols: 20, rows: 4, scrollback: n, allowProposedApi: true });
    t.after(() => { term.dispose(); parked.dispose(); });
    const pane = { hostID: 'self', ws: 'w1', id: 't1', term, opened: true, released: false, refit: no };
    const pool = new TermPool({ release: no });
    pool.add(resourceKey('self', 'terminal', 't1'), pane);
    pool.add(resourceKey('self', 'terminal', 'parked'), { ...pane, id: 'parked', term: parked });
    const app = { wsId: 'w1', settings: { termScrollback: n } };
    let saved = n, storageReads = 0, settingsHandler;
    vm.runInNewContext(settingsSource, {
      bus: { on(name, fn) { assert.equal(name, 'settings'); settingsHandler = fn; } },
      pool, viewPanes: () => [pane], Set,
      fontFamilyFor: value => value, optionIsMeta: () => term.options.macOptionIsMeta,
      minContrast: () => term.options.minimumContrastRatio, screenReader: () => term.options.screenReaderMode,
      paneCloseTitle: () => '', document: { querySelectorAll: () => [] }, PANE_CLOSE_SEL: '.fixture',
    });
    const events = pageEvents([{ file: 'uievents.js', names: ['connectUiEvents', 'perform'] }], { globals: {
      app, HostScopedSet, terminalDiagnostics,
      savedScrollback: () => savedScrollback(() => {
        storageReads++;
        return JSON.stringify({ termScrollback: saved, privateValue: 'fixture-not-exported' });
      }),
      hostFocused: id => id === 'self', apiFor: no,
      shouldReportPresent: () => false, PRESENT_EVERY: 30000,
      document: { addEventListener() {} }, setInterval: () => 0,
    } });
    events.connectUiEvents('w1', {
      diagnosticPane: (id, hostID) => pool.get(resourceKey(hostID, 'terminal', id)),
      diagnosticsVersion: () => 'combined-fixture', switchWorkspace: no, focusTerminal: no, addTerminal: no,
    });
    const ev = { id: 'request', op: 'terminal.diagnostics', ws: 'w1', targetTerminal: 't1' };
    const sample = async (active, applied, savedValue) => {
      const before = position(term), lru = pool.live();
      const out = await events.perform(ev, 'self');
      assert.equal(out.savedScrollback, savedValue);
      assert.equal(out.settingsScrollback, applied);
      assert.equal(out.scrollback, applied);
      assert.equal(out.activeBuffer, active);
      assert.deepEqual(out.normal, { baseY: term.buffer.normal.baseY, length: term.buffer.normal.length });
      assert.equal(out.normal.length, out.normal.baseY + out.rows);
      assert.ok(out.normal.length <= applied + out.rows);
      assert.equal(out.unavailableReason, '');
      assert.equal(out.moduleVersion, 'combined-fixture');
      assert.deepEqual(position(term), before, 'diagnostics leaves cursor/history/viewport unchanged');
      assert.deepEqual(pool.live(), lru, 'diagnostics leaves LRU order unchanged');
      assert.ok(!JSON.stringify(out).includes('fixture-not-exported'));
    };
    await write(term, Array.from({ length: n + 8 }, (_, i) => `ROW${i}\r\n`).join(''));
    await write(term, 'abcdefghijklmnopqrstuvwxy');
    term.resize(11, 4);
    await write(term, '!');
    assert.equal(term.buffer.normal.length, n + term.rows);
    await sample('normal', n, n);
    await write(term, '\x1b[?1049hALT');
    assert.equal(term.buffer.active.length, term.rows);
    await sample('alternate', n, n);
    const next = n === 5000 ? 10000 : 5000;
    app.settings.termScrollback = next;
    settingsHandler({ termScrollback: next, termLineHeight: term.options.lineHeight, termFontFamily: term.options.fontFamily });
    assert.equal(parked.options.scrollback, next, 'the real settings handler also updates parked terminals');
    await sample('alternate', next, n); // Saved, applied and live values remain separate.
    saved = next;
    await write(term, '\x1b[?1049l');
    await sample('normal', next, next);
    const reads = storageReads;
    await assert.rejects(events.perform({ ...ev, ws: 'other-workspace' }, 'self'), /当前工作区/);
    await assert.rejects(events.perform(ev, 'other-host'), /另一台主机/);
    assert.equal(storageReads, reads, 'foreign requests never read settings');
  });
});
