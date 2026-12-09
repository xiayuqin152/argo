// 同排工具栏控件的离线盒模型契约。这里只推导 CSS 几何，不宣称覆盖原生浏览器像素。
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';

const read = name => fs.readFileSync(new URL(`../../css/${name}`, import.meta.url), 'utf8').replace(/\/\*[\s\S]*?\*\//g, '');
const css = Object.fromEntries(['app.css', 'agent-chat.css', 'workspace-status.css', 'team.css', 'overview.css'].map(name => [name, read(name)]));
function rule(sheet, selector) {
  const out = {};
  for (const match of css[sheet].matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
    if (!match[1].split(',').map(part => part.trim()).includes(selector)) continue;
    for (const item of match[2].split(';')) {
      const colon = item.indexOf(':');
      if (colon >= 0) out[item.slice(0, colon).trim()] = item.slice(colon + 1).trim();
    }
  }
  return out;
}
const style = (...rules) => Object.assign({}, ...rules);
const px = value => Number.parseFloat(value) || 0;
const verticalPadding = value => {
  const parts = (value || '0').split(/\s+/);
  return px(parts[0]) + px(parts[2] ?? parts[0]);
};

test('窗格文字、图标与终端/聊天动作共享 22px 外高', () => {
  const textAction = style(rule('app.css', '.pane-link'), rule('app.css', '.pane-head > .pane-link'));
  const iconAction = style(rule('app.css', '.icon-btn'), rule('app.css', '.pane-head .icon-btn'));
  const chatGroup = rule('agent-chat.css', '.agent-chat-toggle');
  const chatOption = rule('agent-chat.css', '.agent-chat-toggle button');
  const navGroup = rule('agent-chat.css', '.chat-navigation-actions');
  const navBtn = rule('agent-chat.css', '.chat-navigation-actions .btn');
  const chatHeight = px(chatOption.height) + verticalPadding(chatGroup.padding) + 2 * px(chatGroup.border);
  for (const [name, declarations] of Object.entries({ textAction, iconAction, chatGroup, navGroup, navBtn })) {
    assert.equal(px(declarations.height), 22, name);
  }
  assert.equal(chatHeight, 22, 'terminal/chat options and group chrome stay on the same integer grid');
  assert.equal(chatOption.display, 'inline-flex');
  assert.equal(chatOption['align-items'], 'center');
  assert.equal(chatOption['justify-content'], 'center');
  assert.equal(chatOption['line-height'], chatOption.height);
  assert.equal(textAction.display, 'inline-flex');
  assert.equal(textAction['align-items'], 'center');
  assert.equal(textAction['justify-content'], 'center');
  assert.equal(rule('app.css', '.pane-head .acts')['align-items'], 'center');
});

test('共享视图分段为 28px，选项显式双向居中', () => {
  const group = rule('workspace-status.css', '.ov-view-switch');
  const option = rule('workspace-status.css', '.ov-view');
  const contentHeight = px(option.height) + verticalPadding(group.padding) + 2 * px(group.border);
  assert.equal(group.display, 'inline-flex');
  assert.equal(group['align-items'], 'center');
  assert.equal(group.height, '28px');
  assert.equal(contentHeight, 28, 'option, padding and border fill the group without fractional height');
  assert.equal(option.display, 'inline-flex');
  assert.equal(option['align-items'], 'center');
  assert.equal(option['justify-content'], 'center');
});

test('团队看板搜索、动作、下拉与视图分段共享外高', () => {
  const controls = {
    search: style(rule('app.css', '.text'), rule('team.css', '.team-search')),
    reports: style(rule('app.css', '.btn'), rule('app.css', '.btn.sm'), rule('team.css', '.team-filters > .btn.sm')),
    state: style(rule('app.css', '.text'), rule('team.css', '.team-state-filter')),
    category: style(rule('app.css', '.text'), rule('team.css', '.team-view-mode')),
    viewSwitch: rule('workspace-status.css', '.ov-view-switch'),
  };
  for (const [name, declarations] of Object.entries(controls)) {
    assert.equal(px(declarations.height), 28, name);
  }
  assert.equal(rule('team.css', '.team-filters')['align-items'], 'center');
  assert.equal(controls.reports.display, 'inline-flex');
  assert.equal(controls.reports['align-items'], 'center');
  assert.equal(controls.reports['justify-content'], 'center');
});

test('总览工具组对齐图标按钮，筛选胶囊几何保持不变', () => {
  const controls = {
    viewSwitch: rule('workspace-status.css', '.ov-view-switch'),
    filter: rule('overview.css', '.ov-filter'),
    hostScope: rule('overview.css', '.ov-scope'),
    sort: rule('overview.css', '.ov-sort'),
    interrupt: style(rule('app.css', '.btn'), rule('app.css', '.btn.sm'), rule('overview.css', '.ov-head > .btn.sm')),
    refreshAndClose: rule('app.css', '.icon-btn'),
  };
  for (const [name, declarations] of Object.entries(controls)) {
    assert.equal(px(declarations.height), 28, name);
  }
  assert.equal(rule('overview.css', '.ov-head')['align-items'], 'center');
  assert.equal(controls.interrupt['justify-content'], 'center');
  assert.equal(controls.refreshAndClose.display, 'grid');
  assert.equal(controls.refreshAndClose['place-items'], 'center');
  for (const selector of ['.ov-chip', '.ov-clear']) {
    const chip = rule('overview.css', selector);
    assert.equal(chip.height, '20px', selector);
    assert.equal(chip.display, 'inline-flex', selector);
    assert.equal(chip['align-items'], 'center', selector);
  }
});
