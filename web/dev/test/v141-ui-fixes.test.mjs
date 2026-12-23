import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const readJS = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');
const readCSS = (file) => fs.readFileSync(new URL(`../../css/${file}`, import.meta.url), 'utf8');

test('Spec #1: Settings and Overview mutually dismiss each other without spurious revealVisibleChats()', () => {
  const mainSrc = readJS('main.js');
  const ovSrc = readJS('overview.js');
  assert.match(ovSrc, /const visible = \(\) => open && !document\.hidden && !document\.getElementById\?\.\('main'\)\?\.classList\?\.contains\?\.\('settings-active'\);/);

  const start = mainSrc.indexOf("bus.on('settings-visibility',");
  const end = mainSrc.indexOf('settings.initSettings(settingsEl);');
  assert.ok(start > 0 && end > start);

  const listeners = new Map();
  const bus = {
    on(ev, fn) { if (!listeners.has(ev)) listeners.set(ev, []); listeners.get(ev).push(fn); },
    emit(ev, val) { for (const fn of listeners.get(ev) || []) fn(val); },
  };
  let isSettingsOpen = false;
  let isOverviewOpen = false;
  let revealCalls = 0;
  let closeSettingsCalls = 0;
  let closeOverviewCalls = 0;
  const classes = new Set();

  const ctx = vm.createContext({
    bus,
    mainEl: {
      classList: {
        toggle(c, on) { if (on) classes.add(c); else classes.delete(c); },
        contains: (c) => classes.has(c),
      },
    },
    settingsEl: { hidden: true },
    dismissPanel: () => {},
    applyLayout: () => { ctx.syncCenterReveal(); },
    requestAnimationFrame: (fn) => fn(),
    term: {
      refitAll: () => {},
      revealVisibleChats: () => { revealCalls++; },
    },
    settings: {
      settingsOpen: () => isSettingsOpen,
      closeSettings: () => { isSettingsOpen = false; closeSettingsCalls++; bus.emit('settings-visibility', false); },
    },
    overview: {
      overviewOpen: () => isOverviewOpen,
      closeOverview: () => { isOverviewOpen = false; closeOverviewCalls++; bus.emit('overview-visibility', false); },
    },
  });
  ctx.centerHidden = false;
  ctx.syncCenterReveal = () => {
    const hidden = classes.has('settings-active');
    const revealed = ctx.centerHidden && !hidden;
    ctx.centerHidden = hidden;
    if (revealed && !ctx.overview.overviewOpen()) ctx.term.revealVisibleChats();
  };
  vm.runInContext(mainSrc.slice(start, end), ctx);

  // Direction A: Settings open -> open Overview -> Settings closes, settings-active clears, no spurious revealVisibleChats
  isSettingsOpen = true;
  bus.emit('settings-visibility', true);
  assert.equal(classes.has('settings-active'), true);
  isOverviewOpen = true;
  bus.emit('overview-visibility', true);
  assert.equal(closeSettingsCalls, 1);
  assert.equal(isSettingsOpen, false);
  assert.equal(classes.has('settings-active'), false);
  assert.equal(revealCalls, 0, 'opening Overview from Settings must not trigger revealVisibleChats');

  // Direction B: Overview open -> open Settings -> Overview closes, settings-active set, no spurious revealVisibleChats
  isSettingsOpen = true;
  bus.emit('settings-visibility', true);
  assert.equal(closeOverviewCalls, 1);
  assert.equal(isOverviewOpen, false);
  assert.equal(classes.has('settings-active'), true);
  assert.equal(revealCalls, 0, 'opening Settings over Overview must not trigger revealVisibleChats');

  // Closing Settings normally with Overview closed DOES reveal visible chats:
  isSettingsOpen = false;
  bus.emit('settings-visibility', false);
  assert.equal(revealCalls, 1);
});

test('Spec #2: .plan-pop and .budget-pop stack at z-index 1000 above open modals/bars and yield to 850 before later backdrops', () => {
  const planCss = readCSS('agentplan.css');
  const budgetCss = readCSS('budget.css');
  assert.match(planCss, /\.plan-pop\s*\{\s*position:\s*fixed;\s*z-index:\s*1000;/);
  assert.match(planCss, /\.plan-pop:has\(~\s*\.backdrop\),\s*\.plan-pop:has\(~\s*\.usage-backdrop\),\s*\.plan-pop:has\(~\s*\.monitor-backdrop\)\s*\{\s*z-index:\s*850;\s*\}/);
  assert.match(budgetCss, /\.budget-pop\s*\{[\s\S]*?z-index:\s*1000;\s*\}/);
  assert.match(budgetCss, /\.budget-pop:has\(~\s*\.backdrop\),\s*\.budget-pop:has\(~\s*\.usage-backdrop\),\s*\.budget-pop:has\(~\s*\.monitor-backdrop\)\s*\{\s*z-index:\s*850;\s*\}/);
});
