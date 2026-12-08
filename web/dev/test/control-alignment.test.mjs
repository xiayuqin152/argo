// Bounded settings/model-picker/project-toolbar control geometry. The CSS
// arithmetic is not a browser pixel measurement; the DOM checks load the real
// components without starting a browser or a terminal.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { overlayPage } from './support/overlay-page.mjs';
import { openPage, closePage, all } from './support/settings-fixture.mjs';

const read = name => fs.readFileSync(new URL(`../../css/${name}`, import.meta.url), 'utf8').replace(/\/\*[\s\S]*?\*\//g, '');
const appCSS = read('app.css'), worktreesCSS = read('worktrees.css');
function declaration(css, selector) {
  const out = {};
  for (const match of css.matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
    if (!match[1].split(',').map(part => part.trim()).includes(selector)) continue;
    for (const item of match[2].split(';')) {
      const colon = item.indexOf(':');
      if (colon >= 0) out[item.slice(0, colon).trim()] = item.slice(colon + 1).trim();
    }
  }
  return out;
}
const appRule = selector => declaration(appCSS, selector);
const worktreeRule = selector => declaration(worktreesCSS, selector);
const style = (...rules) => Object.assign({}, ...rules);
const px = (value, fallback = 0) => Number.parseFloat(value ?? fallback);
function geometry(rule, fontSize) {
  const line = fontSize * 1.4;
  const border = px(rule.border) || 0;
  const fixed = rule.height && rule.height !== 'auto';
  const outer = fixed ? px(rule.height) : Math.max(px(rule['min-height']), line + 2 * border);
  const content = outer - 2 * border;
  const top = (content - line) / 2;
  return { height: outer, line, content, textTop: top, textBottom: top + line };
}
function assertContains(metric, expected100, label) {
  assert.ok(metric.textTop >= 0 && metric.textBottom <= metric.content,
    `${label}: text [${metric.textTop}, ${metric.textBottom}] exceeds content height ${metric.content}`);
  if (expected100 !== undefined) assert.equal(metric.height, expected100, label + ': ordinary height');
}

const small = style(appRule('.btn'), appRule('.btn.sm'));
const surfaces = [
  { name: 'settings-small', font: 12, ordinary: 24, rule: style(small, appRule('#settings .btn'), appRule('#settings .btn.sm')) },
  { name: 'settings-regular', font: 12, ordinary: 28, rule: style(appRule('.btn'), appRule('#settings .btn')) },
  { name: 'settings-notify-test', font: 12, ordinary: 30, rule: style(small, appRule('#settings .btn'), appRule('#settings .btn.sm'), appRule('#settings .set-row.notify-test > .btn.sm')) },
  { name: 'settings-notify-sound', font: 12, ordinary: 30, rule: style(small, appRule('#settings .btn'), appRule('#settings .btn.sm'), appRule('#settings .set-row.notify-sound-settings > .btn.sm')) },
  { name: 'model-footer', font: 12, ordinary: 28, rule: style(appRule('.btn'), appRule('.dialog.chat-model-dialog footer .btn')) },
  { name: 'project-toolbar', font: 12, ordinary: 24, rule: style(small, worktreeRule('.wt-toolbar .btn.sm')) },
];

test('text buttons contain their complete line box at 100% and 200%', t => {
  const evidence = { kind: 'css_derived_not_browser_pixels', lineHeight: 1.4, cases: {} };
  for (const surface of surfaces) for (const scale of [1, 2]) {
    const key = `${surface.name}-${scale * 100}pct`;
    const metric = geometry(surface.rule, surface.font * scale);
    evidence.cases[key] = metric;
    assertContains(metric, scale === 1 ? surface.ordinary : undefined, key);
  }
  t.diagnostic(JSON.stringify(evidence));
});

test('settings tabs and segmented buttons grow without changing ordinary heights', () => {
  const tab = appRule('.settings-tab');
  const segmented = style(appRule('.seg button'), appRule('#settings .seg button'));
  for (const scale of [1, 2]) {
    assertContains(geometry(tab, 13 * scale), scale === 1 ? 30 : undefined, `settings-tab-${scale * 100}`);
    assertContains(geometry(segmented, 12 * scale), scale === 1 ? 24 : undefined, `settings-segmented-${scale * 100}`);
  }
  assert.equal(tab['text-overflow'], undefined, 'the child span owns horizontal ellipsis');
  const label = appRule('.settings-tab span');
  assert.equal(label.overflow, 'hidden');
  assert.equal(label['text-overflow'], 'ellipsis');
  assert.equal(label['white-space'], 'nowrap');
});

test('model footer reuses the established long-label wrapping contract', () => {
  const footer = appRule('.dialog.chat-model-dialog footer');
  const button = appRule('.dialog.chat-model-dialog footer .btn');
  assert.equal(footer['flex-wrap'], 'wrap');
  assert.equal(button['max-width'], '100%');
  assert.equal(button['white-space'], 'normal');
  assert.equal(button['overflow-wrap'], 'anywhere');
  // At 200%, two CJK buttons cannot share a 320px viewport's footer. This
  // horizontal budget uses a 1em CJK glyph assumption, not font measurement.
  const footerWidth = 320 * .94 - 2 - 32;
  const cancelWidth = 2 * 24 + 24 + 2;
  const confirmWidth = [...'按所选模型重启并恢复'].length * 24 + 24 + 2;
  assert.ok(cancelWidth + confirmWidth + 8 > footerWidth, 'fixture exercises wrapping');
});

function modelFixture(p, engine = 'codex') {
  const agent = { run: 'run', terminal: 'terminal', id: 'native', profile: 'Fixture', engine, state: 'done', modelSelection: 'gpt-6-astra', usage: { model: 'gpt-6-astra' } };
  p.app.agents = { bound: () => new Map([['run', agent]]) };
  const chat = { active: true, identity: { engine, run: 'run', session: 'native' }, p: { id: 'terminal', agent: { run: 'run', engine } }, pending: [],
    failedModelSwitch: null, notice: p.util.h('div'), modelBtn: p.util.h('button.btn.sm.chat-model'), sameSession: owner => chat.identity === owner.identity,
    api: { agent: async () => agent, modelTiers: async () => ({ tiers: [{ profile: 'Fixture', engine, model: 'gpt-6-astra', available: true }] }) } };
  const context = { hostID: 'self', ws: 'w1', run: 'run', identity: chat.identity, focusDialogs: new Set(), restoreFocus: { ownsFocus: () => true } };
  return { agent, chat, context };
}

for (const [engine, expectedPrimary] of [['codex', '按所选模型重启并恢复'], ['claude', '切换模型']]) test(`real model dialog (${engine}) keeps Chinese actions and keyboard focus reachable`, async () => {
  const p = await overlayPage({ controlAlignment: true });
  const { chat, context } = modelFixture(p, engine);
  const pending = p.chatModel.switchChatModel(chat, context);
  await new Promise(setImmediate);
  const dialog = p.document.querySelector('.dialog');
  assert.ok(dialog, 'real switchChatModel opened its modal');
  assert.ok(dialog.classList.contains('chat-model-dialog'));
  assert.match(dialog.textContent, /最近报告模型：gpt-6-astra/);
  assert.equal(context.focusDialogs.has(dialog), true);
  const primary = p.document.querySelector('.dialog footer .btn.primary');
  const close = p.document.querySelector('.dialog .dlg-close');
  assert.equal(primary.textContent, expectedPrimary);
  assert.equal(p.document.activeElement.getAttribute('aria-label'), '已配置的模型');
  primary.focus();
  const tab = p.dispatch(primary, 'keydown', { key: 'Tab', code: 'Tab' });
  assert.equal(tab.defaultPrevented, true);
  assert.equal(p.document.activeElement, close, 'Tab wraps the last action to the close button');
  const back = p.dispatch(close, 'keydown', { key: 'Tab', code: 'Tab', shiftKey: true });
  assert.equal(back.defaultPrevented, true);
  assert.equal(p.document.activeElement, primary, 'Shift+Tab returns to the primary action');
  close.click();
  await pending;
  assert.equal(context.focusDialogs.size, 0);
  assert.equal(p.document.activeElement, p.terminal, 'the current owner receives focus after cancellation');

  const disabled = p.util.h('button.btn.sm', { disabled: true }, '模型读取中…');
  p.document.body.append(disabled); p.terminal.focus(); disabled.focus();
  assert.equal(p.document.activeElement, p.terminal, 'disabled/loading control cannot take focus');
});

for (const stale of ['terminal', 'snapshot']) test(`real model dialog keeps unproven ${stale} models unknown`, async () => {
  const p = await overlayPage({ controlAlignment: true });
  const { agent, chat, context } = modelFixture(p);
  if (stale === 'terminal') agent.terminal = 'old-terminal';
  else delete agent.id;
  const pending = p.chatModel.switchChatModel(chat, context);
  await new Promise(setImmediate);
  const dialog = p.document.querySelector('.dialog');
  assert.ok(dialog.classList.contains('chat-model-dialog'));
  assert.match(dialog.textContent, /最近报告模型：尚未报告/);
  const input = dialog.querySelector('input');
  if (stale === 'terminal') {
    assert.equal(dialog.querySelector('select'), null);
    assert.equal(input.value, '');
    assert.doesNotMatch(dialog.textContent, /gpt-6-astra|Fixture/);
    assert.equal(p.document.activeElement, input);
  } else {
    assert.equal(input.value, 'gpt-6-astra', 'a proven launch choice is separate from an unknown observation');
    assert.match(dialog.textContent, /启动选择：gpt-6-astra/);
  }
  dialog.querySelector('.dlg-close').click();
  await pending;
});

test('real model dialog cannot restore focus or restart after a host change', async () => {
  const p = await overlayPage({ controlAlignment: true });
  const { chat, context } = modelFixture(p);
  let restarts = 0;
  chat.api.restartAgent = async () => { restarts++; throw Error('stale dialog must not restart'); };
  const pending = p.chatModel.switchChatModel(chat, context);
  await new Promise(setImmediate);
  const dialog = p.document.querySelector('.dialog.chat-model-dialog');
  p.app.hostID = 'other-host';
  p.destination.focus();
  dialog.querySelector('footer .btn.primary').click();
  await pending;
  assert.equal(restarts, 0);
  assert.equal(context.focusDialogs.size, 0);
  assert.equal(p.document.activeElement, p.destination);
});

test('real model dialog ignores a catalog arriving after native session replacement', async () => {
  const p = await overlayPage({ controlAlignment: true });
  const { chat, context } = modelFixture(p);
  let finishCatalog;
  chat.api.modelTiers = () => new Promise(resolve => { finishCatalog = resolve; });
  const pending = p.chatModel.switchChatModel(chat, context);
  chat.identity = { ...chat.identity, session: 'other-native' };
  p.destination.focus();
  finishCatalog({ tiers: [] });
  await pending;
  assert.equal(p.document.querySelector('.dialog'), null);
  assert.equal(context.focusDialogs.size, 0);
  assert.equal(p.document.activeElement, p.destination);
});

test('real project toolbar exposes loading, disabled and focus states', async () => {
  const p = await overlayPage({ controlAlignment: true });
  p.app.projects[0].name = '项目一';
  const opening = p.worktrees.openWorktrees();
  const loading = p.document.querySelector('.wt-summary');
  assert.match(loading.textContent, /正在读取/);
  const safe = p.document.querySelector('.wt-toolbar .btn.primary');
  assert.equal(safe.disabled, true);
  p.terminal.focus(); safe.focus();
  assert.equal(p.document.activeElement, p.terminal, 'loading-disabled action cannot take focus');
  await opening;
  await new Promise(setImmediate);
  const filter = p.document.querySelector('.wt-toolbar .wt-filter');
  assert.match(filter.textContent, /全部/);
  filter.focus();
  assert.equal(p.document.activeElement, filter);
  assert.equal(appRule(':focus-visible').outline, 'var(--ring-w) solid var(--ring)');
  p.document.querySelector('.wt-dialog footer .btn').click();
});

test('真实通知声音行将 30px 动作绑定到 30px 下拉框', async () => {
  const previousWebkit = globalThis.webkit, previousLoom = globalThis.loom;
  globalThis.webkit = { messageHandlers: { loom: { postMessage() {} } } };
  globalThis.loom = { shell: { build: 1, caps: ['agent.notify', 'agent.notify.sound'] } };
  let host;
  try {
    host = await openPage('notify');
    const rows = all(host).filter(node => node.classList.contains('notify-sound-settings'));
    assert.equal(rows.length, 2, 'waiting and done each have a sound row');
    const actionRule = style(small, appRule('#settings .btn'), appRule('#settings .btn.sm'), appRule('#settings .set-row.notify-sound-settings > .btn.sm'));
    for (const row of rows) {
      assert.ok(row.children.some(node => node.classList.contains('notify-sound-select') && node.classList.contains('text')));
      const actions = row.children.filter(node => node.classList.contains('btn') && node.classList.contains('sm'));
      assert.ok(actions.some(node => node.classList.contains('notify-preview')), 'the preview is a direct row action');
      for (const action of actions) assertContains(geometry(actionRule, 12), 30, action.textContent || 'reset');
    }
  } finally {
    try { if (host) await closePage(host); } finally {
      if (previousWebkit === undefined) delete globalThis.webkit; else globalThis.webkit = previousWebkit;
      if (previousLoom === undefined) delete globalThis.loom; else globalThis.loom = previousLoom;
    }
  }
});

test('real settings DOM keeps Chinese choices and keyboard focus reachable', async () => {
  const host = await openPage('appearance');
  try {
    const nodes = all(host);
    const choice = nodes.find(node => node.dataset.key === 'uiAppearance:dark');
    assert.ok(choice, 'real segmented setting exists');
    assert.equal(choice.textContent, '暗色');
    choice.focus();
    assert.equal(globalThis.document.activeElement, choice);
    const tab = nodes.find(node => node.classList.contains('settings-tab'));
    tab.focus();
    assert.equal(globalThis.document.activeElement, tab);
  } finally {
    await closePage(host);
  }
});
