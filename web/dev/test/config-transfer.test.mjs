// FT28-01 导出配置 / 导入配置: the page's part of the file and its preview.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import * as M from '../../js/config-transfer-model.js';

const JS = path.join(path.dirname(fileURLToPath(import.meta.url)), '..', '..', 'js');

test('page preview: new, same, differs, invalid and unknown skipped', () => {
  const current = M.pageEntries({ termFont: 14, notifyDone: true, autoResume: false }, ['codex', 'claude']);
  const incoming = [
    { key: 'termFont', label: '终端字号', value: 16 },
    { key: 'notifyDone', value: true },
    { key: 'usageIndicator', value: false },
    { key: 'termLineHeight', value: 9 },
    { key: 'confirmAgentEdits', value: true },
    { key: 'agentRecent', value: ['codex', 'claude'] },
  ];
  const got = Object.fromEntries(M.planPage(incoming, current).map((it) => [it.key, it.status]));
  assert.deepEqual(got, { termFont: 'differs', notifyDone: 'same', usageIndicator: 'new', termLineHeight: 'skipped', confirmAgentEdits: 'skipped', agentRecent: 'same' });
});

test('page import writes new items, and different ones only when overwriting', () => {
  const items = M.planPage([{ key: 'termFont', value: 16 }, { key: 'usageIndicator', value: false }, { key: 'agentRecent', value: ['gemini'] }],
    M.pageEntries({ termFont: 14 }, ['codex']));
  const skip = M.applyPage(items, M.chosen(items, false), { termFont: 14, other: 1 });
  assert.deepEqual(skip, { settings: { termFont: 14, other: 1, usageIndicator: false }, agentRecent: null });
  const over = M.applyPage(items, M.chosen(items, true), { termFont: 14 });
  assert.deepEqual(over, { settings: { termFont: 16, usageIndicator: false }, agentRecent: ['gemini'] });
});

// Merge of a11y-more with TM-09/TM-10/FT18-02: the terminal values travel as the page stores them.
test('terminal page values: what the settings page offers is carried, anything else skipped', () => {
  for (const [key, ok, bad] of [
    ['chatWidth', 'full', 'narrow'],
    ['chatTextSize', 'large', 100],
    ['chatFoldPrompts', false, 'no'],
    ['termOptionMeta', 'left', true],
    ['termScrollback', 20000, 1234],
    ['termFontFamily', '"MesloLGS NF"', 'Menlo; color: red'],
    ['termCopyOnSelect', true, 'yes'],
    ['notifyNeedsYouSound', 'hero', 'not-a-sound'],
    ['notifyDoneVolume', 55, 101],
  ]) {
    const [good, skip] = M.planPage([{ key, value: ok }, { key, value: bad }], []);
    assert.equal(good.status, 'new', key);
    assert.equal(skip.status, 'skipped', key);
  }
});

test('every page setting is a page default, and the argo-owned switches stay out', () => {
  const src = fs.readFileSync(path.join(JS, 'state.js'), 'utf8');
  const defaults = [...src.match(/const DEFAULT_SETTINGS = \{([^}]*)\}/)[1].matchAll(/(\w+):/g)].map((m) => m[1]);
  const carried = Object.keys(M.PAGE_SETTINGS);
  for (const k of carried) assert.ok(defaults.includes(k), k);
  // These are written through loomd (the host's sections), never from the page.
  assert.deepEqual(defaults.filter((k) => !carried.includes(k)).sort(),
    ['autoManageCLI', 'autoResume', 'browserAgentTabLimit', 'browserAgentTools', 'checkpointAuto', 'checkpointAutoError', 'checkpointKeep', 'continuePlan', 'continuePlanLimit', 'fastForwardLocalMain', 'phoneAgentTools', 'uiAgentTools']);
});

test('customShortcuts: a valid override map is carried, a malformed one is skipped', () => {
  const good = { newTerminal: 'Mod+Y', toggleSidebar: null, overview: 'Mod+Alt+ArrowLeft' };
  const bad = { newTerminal: 'Shift+P' }; // bare Shift is not a shortcut
  const [okRow, skipRow] = M.planPage(
    [{ key: 'customShortcuts', value: good }, { key: 'customShortcuts', value: bad }], []);
  assert.equal(okRow.status, 'new');
  assert.equal(skipRow.status, 'skipped');
  // A non-object or an entry with a non-string id is rejected at validation too.
  assert.equal(M.PAGE_SETTINGS.customShortcuts.ok(null), false);
  assert.equal(M.PAGE_SETTINGS.customShortcuts.ok([]), false);
  assert.equal(M.PAGE_SETTINGS.customShortcuts.ok({ 'bad id!': 'Mod+P' }), false);
  assert.equal(M.PAGE_SETTINGS.customShortcuts.ok({}), true, 'an empty map means all defaults');
});

test('parseFile accepts an export and names what is wrong with anything else', () => {
  const file = M.buildFile({ page: { settings: { termFont: 15 }, agentRecent: [] }, machines: [{ name: 'SG', host: 'sg-1', sections: {} }], now: new Date(0) });
  const doc = M.parseFile(JSON.stringify(file));
  assert.equal(doc.machines.length, 1);
  assert.equal(doc.page.settings.termFont, 15);
  assert.equal(doc.macHosts, null);
  for (const [text, msg] of [['', /空/], ['{', /JSON/], ['{"format":"x"}', /不是 Argo/],
    [JSON.stringify({ ...file, version: 2 }), /更新版本/], [JSON.stringify({ format: M.FORMAT, version: 1 }), /没有可以导入/]]) {
    assert.throws(() => M.parseFile(text), msg, text);
  }
});

test('pickMachine: same dev-machine host, then display name, then the exporting window', () => {
  const ms = [{ name: 'SG', host: 'sg-1', current: true }, { name: 'BOE', host: 'boe-1' }];
  assert.equal(M.pickMachine(ms, { host: 'boe-1' }), 1);
  assert.equal(M.pickMachine(ms, { host: 'other', name: 'BOE' }), 1);
  assert.equal(M.pickMachine(ms, { host: 'other' }), 0);
  assert.equal(M.pickMachine([], {}), -1);
});

test('fileName uses the local date', () => {
  assert.equal(M.fileName(new Date(2026, 10, 6, 0, 5)), 'argo-config-2026-11-06.json');
});

test('BG58-01: categories that run something start off; the confirm list holds exactly what will run', () => {
  const wt = { id: 'worktreeSetup', label: '工作树初始化', items: [
    { key: 'a', label: 'a', status: 'new', runs: [{ label: '初始化脚本', text: 'make deps\necho 完成' }] },
    { key: 'b', label: 'b', status: 'differs', runs: [{ label: '初始化脚本', text: 'npm ci', current: 'npm i' }],
      changes: [{ path: 'init', current: 'npm i', incoming: 'npm ci' }, { path: 'timeoutSeconds', incoming: 60 }] },
    { key: 'c', label: 'c', status: 'skipped', runs: [{ label: '初始化脚本', text: 'never' }] },
  ] };
  const notify = { id: 'notify', label: '通知事件', items: [{ key: 'n', label: 'n', status: 'new' }] };
  assert.equal(M.defaultOn(wt), false);
  assert.equal(M.defaultOn(notify), true);
  const choices = new Map([['worktreeSetup', { on: true, overwrite: false }], ['notify', { on: true, overwrite: false }]]);
  assert.deepEqual(M.selectedRuns([wt, notify], choices).map((r) => r.text), ['make deps\necho 完成']);
  choices.get('worktreeSetup').overwrite = true;
  assert.deepEqual(M.selectedRuns([wt, notify], choices).map((r) => [r.text, r.current]), [['make deps\necho 完成', ''], ['npm ci', 'npm i']]);
  choices.get('worktreeSetup').on = false;
  assert.deepEqual(M.selectedRuns([wt, notify], choices), []);
  // The script is a run (shown whole); the other field is a labelled change.
  assert.deepEqual(M.changeRows(wt.items[1]), [{ field: '超时（秒）', current: '（没有）', incoming: '60' }]);
});
