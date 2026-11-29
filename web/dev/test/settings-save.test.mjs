// Real settings controls -> real API serialization -> controlled fetch/storage/socket.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { TermFlow } from '../../js/termflow.js';
import { El, records, windowListeners, app, saveSettings, settings, bus, themesFor, setRefuseStorage, all, control, emit, checked, openPage, closePage, saved, settle, number, sw, writes, disk, finish } from './support/settings-fixture.mjs';

test('theme: rapid selection, preview cancellation, close and reopen preserve committed values', async () => {
  const host = await openPage();
  try {
    for (const mode of ['light', 'dark', 'system', 'light']) control(host, 'uiAppearance:' + mode).click();
    assert.equal(saved().uiAppearance, 'light');
    assert.equal(app.settings.uiAppearance, 'light');
    const alternatives = themesFor('dark').filter((t) => t.id !== 'argo-dark');
    assert.ok(alternatives.length >= 2);
    control(host, 'termThemeDark:' + alternatives[0].id).click();
    assert.equal(saved().termThemeDark, alternatives[0].id);
    emit(control(host, 'termThemeDark:' + alternatives[1].id), 'mouseenter');
    const event = emit(control(host, 'termThemeDark:' + alternatives[1].id), 'keydown', { key: 'Escape' });
    assert.equal(event.defaultPrevented, true);
    assert.equal(saved().termThemeDark, alternatives[0].id);
    settings.closeSettings({ focus: false });
    settings.openSettings('appearance');
    await settle();
    assert.equal(control(host, 'uiAppearance:light').getAttribute('aria-pressed'), 'true');
    assert.equal(checked(host, 'termThemeDark'), 'termThemeDark:' + alternatives[0].id);
    const refreshed = await import('../../js/state.js?scout-refresh');
    assert.equal(refreshed.app.settings.uiAppearance, 'light');
    assert.equal(refreshed.app.settings.termThemeDark, alternatives[0].id);
  } finally { await closePage(host); }
});

test('theme: refused local storage emits failure and keeps durable value until a successful retry', async () => {
  const host = await openPage();
  const errors = [], saves = [];
  const offError = bus.on('settings-save-error', (e) => errors.push(e));
  const offSave = bus.on('settings', (_s, meta) => saves.push(meta));
  try {
    setRefuseStorage(true);
    control(host, 'uiAppearance:light').click();
    assert.equal(app.settings.uiAppearance, 'light');
    assert.equal(saved().uiAppearance, 'dark');
    assert.equal(saves.at(-1).persisted, false);
    assert.match(errors.at(-1).message, /浏览器拒绝保存设置/);
    setRefuseStorage(false);
    saveSettings();
    assert.equal(saved().uiAppearance, 'light');
    assert.equal(saves.at(-1).persisted, true);
  } finally { setRefuseStorage(false); offError(); offSave(); await closePage(host); }
});

test('theme: cross-window storage update refreshes the open settings selection and remains correct after reopen', async () => {
  const host = await openPage();
  try {
    const next = themesFor('dark').find((t) => t.id !== 'argo-dark').id;
    const text = JSON.stringify({ ...saved(), termThemeDark: next });
    records.set('loom.settings', text);
    for (const listener of windowListeners.get('storage') || []) listener({ key: 'loom.settings', newValue: text });
    assert.equal(app.settings.termThemeDark, next);
    assert.equal(saved().termThemeDark, next);
    assert.equal(checked(host, 'termThemeDark'), 'termThemeDark:' + next, 'external saved theme and settings checked option must agree');
    settings.closeSettings({ focus: false });
    settings.openSettings('appearance');
    await settle();
    assert.equal(checked(host, 'termThemeDark'), 'termThemeDark:' + next);
  } finally { await closePage(host); }
});

test('theme: external appearance choice refreshes even when its effective color is unchanged', async () => {
  const host = await openPage();
  try {
    control(host, 'uiAppearance:light').click();
    const text = JSON.stringify({ ...saved(), uiAppearance: 'system' });
    records.set('loom.settings', text);
    for (const listener of windowListeners.get('storage') || []) listener({ key: 'loom.settings', newValue: text });
    assert.equal(document.documentElement.getAttribute('data-theme'), 'light');
    assert.equal(control(host, 'uiAppearance:system').getAttribute('aria-pressed'), 'true');
    assert.equal(control(host, 'uiAppearance:light').getAttribute('aria-pressed'), 'false');
  } finally { await closePage(host); }
});

test('theme: refreshing an external theme preserves an unrelated feature draft', async () => {
  const input = new El('input');
  input.value = 'unsubmitted feature draft';
  const category = { id: 'save-draft-fixture', label: 'Draft', icon: 'clock', render: (box) => box.append(input) };
  settings.settingsCategories.push(category);
  const host = await openPage();
  try {
    const panel = all(host).find((node) => node.getAttribute('id') === 'settings-panel-' + category.id);
    assert.ok(panel.contains(input));
    const text = JSON.stringify({ ...saved(), termThemeLight: themesFor('light').find((t) => t.id !== 'argo-light').id });
    records.set('loom.settings', text);
    for (const listener of windowListeners.get('storage') || []) listener({ key: 'loom.settings', newValue: text });
    assert.ok(panel.contains(input));
    assert.equal(input.value, 'unsubmitted feature draft');
    assert.equal(checked(host, 'termThemeLight'), 'termThemeLight:' + app.settings.termThemeLight);
  } finally {
    settings.settingsCategories.splice(settings.settingsCategories.indexOf(category), 1);
    await closePage(host);
  }
});

test('save: earlier success cannot replace a newer pending or final browser choice', async () => {
  const host = await openPage('browser');
  try {
    number(host, 'browserAgentTabLimit', 4); number(host, 'browserAgentTabLimit', 5);
    assert.equal(writes.length, 1, 'newer request waits for the earlier response');
    await finish(0);
    assert.equal(app.settings.browserAgentTabLimit, 5);
    assert.equal(saved().browserAgentTabLimit, 5);
    assert.equal(writes.length, 2);
    await finish(1);
    assert.equal(disk.self.agentTabLimit, 5);
    assert.equal(control(host, 'browserAgentTabLimit').getAttribute('value'), '5');
    settings.closeSettings({ focus: false }); settings.openSettings('browser'); await settle();
    assert.equal(app.settings.browserAgentTabLimit, 5);
  } finally { await closePage(host); }
});

test('save: an earlier failure preserves the newer choice and allows its PUT', async () => {
  const host = await openPage('browser');
  try {
    number(host, 'browserAgentTabLimit', 4); number(host, 'browserAgentTabLimit', 5);
    await finish(0, 500);
    assert.equal(app.settings.browserAgentTabLimit, 5);
    assert.deepEqual(writes[1].body, { agentTabLimit: 5 });
    await finish(1);
    assert.equal(app.settings.browserAgentTabLimit, 5); assert.equal(disk.self.agentTabLimit, 5);
  } finally { await closePage(host); }
});

test('save: a single failed write restores the saved browser value', async () => {
  const host = await openPage('browser');
  try {
    number(host, 'browserAgentTabLimit', 4); await finish(0, 500);
    assert.equal(app.settings.browserAgentTabLimit, 3); assert.equal(saved().browserAgentTabLimit, 3);
    assert.equal(control(host, 'browserAgentTabLimit').getAttribute('value'), '3');
  } finally { await closePage(host); }
});

test('save: both queued failures restore the original browser value', async () => {
  const host = await openPage('browser');
  try {
    number(host, 'browserAgentTabLimit', 4); number(host, 'browserAgentTabLimit', 5);
    await finish(0, 500);
    assert.equal(app.settings.browserAgentTabLimit, 5);
    await finish(1, 500);
    assert.equal(app.settings.browserAgentTabLimit, 3); assert.equal(disk.self.agentTabLimit, 3);
  } finally { await closePage(host); }
});

test('save: a latest failure cannot arrive before its queued earlier failure', async () => {
  const host = await openPage('browser');
  try {
    number(host, 'browserAgentTabLimit', 4); number(host, 'browserAgentTabLimit', 5);
    assert.equal(writes[1], undefined, 'the old reverse-completion failure schedule is prevented');
    await finish(0, 500); await finish(1, 500);
    assert.equal(saved().browserAgentTabLimit, 3); assert.equal(app.settings.browserAgentTabLimit, 3);
  } finally { await closePage(host); }
});

test('save: failed latest browser choice restores its acknowledged predecessor', async () => {
  const host = await openPage('browser');
  try {
    number(host, 'browserAgentTabLimit', 4); number(host, 'browserAgentTabLimit', 5);
    await finish(0);
    assert.equal(app.settings.browserAgentTabLimit, 5);
    await finish(1, 500);
    assert.equal(app.settings.browserAgentTabLimit, 4); assert.equal(saved().browserAgentTabLimit, 4);
    assert.equal(disk.self.agentTabLimit, 4);
  } finally { await closePage(host); }
});

test('save: newer failure waits for earlier success to supply its rollback value', async () => {
  const host = await openPage('browser');
  try {
    number(host, 'browserAgentTabLimit', 4); number(host, 'browserAgentTabLimit', 5);
    assert.equal(writes.length, 1);
    assert.equal(control(host, 'browserAgentTabLimit').getAttribute('value'), '5');
    await finish(0); await finish(1, 500);
    settings.closeSettings({ focus: false }); settings.openSettings('browser'); await settle();
    assert.equal(app.settings.browserAgentTabLimit, 4); assert.equal(saved().browserAgentTabLimit, 4);
  } finally { await closePage(host); }
});

test('save: closing and reopening with pending writes retains newest browser intent', async () => {
  const host = await openPage('browser');
  try {
    number(host, 'browserAgentTabLimit', 4); number(host, 'browserAgentTabLimit', 5);
    settings.closeSettings({ focus: false }); settings.openSettings('browser'); await settle();
    assert.equal(control(host, 'browserAgentTabLimit').getAttribute('value'), '5');
    await finish(0);
    assert.equal(app.settings.browserAgentTabLimit, 5);
    await finish(1);
    assert.equal(saved().browserAgentTabLimit, 5); assert.equal(disk.self.agentTabLimit, 5);
  } finally { await closePage(host); }
});

test('save: a new browser choice after latest failure persists without stale rollback', async () => {
  const host = await openPage('browser');
  try {
    number(host, 'browserAgentTabLimit', 4); number(host, 'browserAgentTabLimit', 5);
    await finish(0); await finish(1, 500);
    number(host, 'browserAgentTabLimit', 6);
    assert.equal(app.settings.browserAgentTabLimit, 6);
    await finish(2);
    assert.equal(saved().browserAgentTabLimit, 6); assert.equal(disk.self.agentTabLimit, 6);
  } finally { await closePage(host); }
});

// Scrollback: existing settings DOM/storage fixture + real shipped xterm.
// Only the production settings handler is extracted; no renderer or PTY starts.
const terminalSource = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const start = terminalSource.indexOf("bus.on('settings', (s) => {");
const end = terminalSource.indexOf('\n});', start);
assert.ok(start >= 0 && end > start);
const handler = terminalSource.slice(start, end + 4).replace("bus.on('settings',", "this.off = bus.on('settings',");
const encode = text => new TextEncoder().encode(text);
const lines = n => Array.from({ length: n }, (_, i) => `ROW${i}\r\n`).join('');
const write = (term, text) => new Promise(done => term.write(text, done));
const selected = host => all(control(host, 'termScrollback'))
  .find(node => node.getAttribute('aria-pressed') === 'true')?.dataset.key;
const choose = (host, n) => control(host, `termScrollback:${n}`).click();

function liveBuffer(t) {
  const term = new Terminal({ cols: 20, rows: 4, allowProposedApi: true, scrollback: app.settings.termScrollback });
  const pane = { term, refit() {} };
  const context = vm.createContext({
    bus: bus, pool: { panes: new Map([['fixture', pane]]) }, viewPanes: () => [pane], Set,
    fontFamilyFor: () => term.options.fontFamily, optionIsMeta: () => term.options.macOptionIsMeta,
    minContrast: () => term.options.minimumContrastRatio, screenReader: () => term.options.screenReaderMode,
    paneCloseTitle: () => '', PANE_CLOSE_SEL: '.fixture', document: { querySelectorAll: () => [] },
  });
  vm.runInContext(handler, context);
  t.after(() => { context.off(); term.dispose(); });
  return term;
}
function snapshot(host, term) {
  return { selected: selected(host), settings: app.settings.termScrollback,
    saved: saved().termScrollback, applied: term.options.scrollback,
    rows: term.rows, normalBaseY: term.buffer.normal.baseY, viewportY: term.buffer.normal.viewportY };
}
function aligned(host, term, n) {
  assert.equal(selected(host), `termScrollback:${n}`);
  assert.equal(app.settings.termScrollback, n);
  assert.equal(term.options.scrollback, n);
  assert.ok(term.buffer.normal.baseY <= n);
}
function flowFor(term) {
  return new TermFlow({ write: (bytes, done) => term.write(bytes, done),
    reset: () => term.write(Uint8Array.of(0x18, 0x1b, 0x63)),
    resize: (cols, rows) => term.resize(cols, rows), ack() {}, ready() {} });
}
async function replay(flow, term, text, { offset = 0, resume = false } = {}) {
  const bytes = encode(text);
  flow.open();
  assert.equal(flow.snapshot({ offset, end: offset + bytes.length, cols: 20, rows: 4, sizes: [], prefix: 0, resume }), true);
  if (bytes.length) flow.data(bytes);
  await write(term, '');
}

test('quota refusal and rapid local choices keep the UI, settings and live limit aligned', async t => {
  const host = await openPage('terminal');
  const errors = [], saves = [];
  const offError = bus.on('settings-save-error', event => errors.push(event));
  const offSave = bus.on('settings', (_settings, meta) => saves.push(meta));
  try {
    choose(host, 20000); await settle();
    const term = liveBuffer(t); await write(term, lines(6000));
    setRefuseStorage(true);
    for (const n of [10000, 5000, 20000, 5000]) {
      choose(host, n); aligned(host, term, n);
      assert.equal(saves.at(-1).persisted, false);
      assert.equal(saved().termScrollback, 20000);
    }
    assert.equal(errors.length, 4);
    t.diagnostic(JSON.stringify({ scenario: 'failed-save-local', ...snapshot(host, term) }));
    setRefuseStorage(false); saveSettings();
    aligned(host, term, 5000);
    assert.equal(saved().termScrollback, 5000);
    assert.equal(saves.at(-1).persisted, true);
  } finally { setRefuseStorage(false); offError(); offSave(); await closePage(host); }
});

test('resume and gap reset retain the current limit after a refused save', async t => {
  const host = await openPage('terminal');
  try {
    choose(host, 20000); await settle();
    const term = liveBuffer(t), flow = flowFor(term);
    await replay(flow, term, lines(300));
    setRefuseStorage(true); choose(host, 5000);
    const offset = flow.since(); assert.notEqual(offset, null);
    flow.closed();
    await replay(flow, term, lines(100), { offset, resume: true });
    aligned(host, term, 5000);
    assert.equal(flow.stats.resumes, 1);
    flow.gap();
    await replay(flow, term, lines(6000), { offset: 100000 });
    aligned(host, term, 5000);
    assert.equal(flow.stats.resets, 1);
    assert.equal(saved().termScrollback, 20000);
    t.diagnostic(JSON.stringify({ scenario: 'failed-save-reconnect', ...snapshot(host, term), flow: flow.stats }));
    flow.closed();
  } finally { setRefuseStorage(false); await closePage(host); }
});

test('external scrollback saves refresh the open settings selection together with xterm', async t => {
  const host = await openPage('terminal');
  try {
    choose(host, 20000); await settle();
    const term = liveBuffer(t); await write(term, lines(6000));
    for (const n of [10000, 5000]) {
      const text = JSON.stringify({ ...saved(), termScrollback: n });
      records.set('loom.settings', text);
      for (const listener of windowListeners.get('storage') || []) listener({ key: 'loom.settings', newValue: text });
    }
    await settle();
    t.diagnostic(JSON.stringify({ scenario: 'external-save-open-settings', ...snapshot(host, term) }));
    assert.equal(app.settings.termScrollback, 5000);
    assert.equal(saved().termScrollback, 5000);
    assert.equal(term.options.scrollback, 5000);
    assert.equal(selected(host), 'termScrollback:5000', 'the open control must display the applied history limit');
  } finally { await closePage(host); }
});

test('external growth must retire a displayed 5000 choice before retaining more history', async t => {
  const host = await openPage('terminal');
  try {
    choose(host, 5000); await settle();
    const term = liveBuffer(t); await write(term, lines(6000));
    for (const n of [10000, 20000]) {
      const text = JSON.stringify({ ...saved(), termScrollback: n });
      records.set('loom.settings', text);
      for (const listener of windowListeners.get('storage') || []) listener({ key: 'loom.settings', newValue: text });
    }
    await write(term, lines(1000)); await settle();
    t.diagnostic(JSON.stringify({ scenario: 'external-growth-open-settings', ...snapshot(host, term) }));
    assert.equal(app.settings.termScrollback, 20000);
    assert.equal(saved().termScrollback, 20000);
    assert.equal(term.options.scrollback, 20000);
    assert.ok(term.buffer.normal.baseY > 5000, 'history alone exceeds the stale displayed choice');
    assert.equal(selected(host), 'termScrollback:20000', 'the open control must retire its stale 5000 selection');
  } finally { await closePage(host); }
});

test('scrollback pending: a refused local edit owns the field until retry succeeds', async t => {
  const host = await openPage('terminal');
  try {
    choose(host, 5000); await settle();
    const term = liveBuffer(t);
    setRefuseStorage(true); choose(host, 10000);
    aligned(host, term, 10000);
    assert.equal(saved().termScrollback, 5000);
    const text = JSON.stringify({ ...saved(), termScrollback: 20000 });
    records.set('loom.settings', text);
    for (const listener of windowListeners.get('storage') || []) listener({ key: 'loom.settings', newValue: text });
    await settle();
    aligned(host, term, 10000);
    assert.equal(saved().termScrollback, 20000, 'the other window saved independently');
    setRefuseStorage(false); saveSettings();
    aligned(host, term, 10000);
    assert.equal(saved().termScrollback, 10000, 'retry commits the pending local choice');
    const next = JSON.stringify({ ...saved(), termScrollback: 5000 });
    records.set('loom.settings', next);
    for (const listener of windowListeners.get('storage') || []) listener({ key: 'loom.settings', newValue: next });
    await settle();
    aligned(host, term, 5000);
    assert.equal(saved().termScrollback, 5000);
  } finally { setRefuseStorage(false); await closePage(host); }
});
