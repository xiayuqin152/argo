// Regression tests for shortcuts-model memoization/canonicalSpec/planReassign,
// incremental DOM patching, ancestor-only MutationObserver (no document-wide
// subtree reflow), and hoisted eventKey in commands.js onKeyDown.
import test from 'node:test';
import assert from 'node:assert/strict';
import { register as registerLoader } from 'node:module';
import { createDOM } from './support/overlay-dom.mjs';
import { codeKeyName, canonicalSpec, planReassign } from '../../js/shortcuts-model.js';

test('codeKeyName 缓存命中且超过 256 个不同键后仍准确返回', () => {
  assert.equal(codeKeyName(''), '');
  assert.equal(codeKeyName(null), '');
  assert.equal(codeKeyName(undefined), '');
  assert.equal(codeKeyName('KeyP'), 'p');
  assert.equal(codeKeyName('KeyP'), 'p');
  assert.equal(codeKeyName('Digit7'), '7');
  assert.equal(codeKeyName('BracketLeft'), '[');
  assert.equal(codeKeyName('Key'), '');
  for (let i = 0; i < 320; i++) {
    assert.equal(codeKeyName(`KeySynthetic${i}`), `synthetic${i}`);
    assert.equal(codeKeyName(`Digit${i}`), String(i));
  }
  assert.equal(codeKeyName('KeyA'), 'a');
  assert.equal(codeKeyName('Semicolon'), ';');
});

test('canonicalSpec 直接拼接所有修饰键组合并过滤非法输入', () => {
  assert.equal(canonicalSpec('Shift+Alt+Ctrl+Mod+P'), 'mod+ctrl+alt+shift+p');
  assert.equal(canonicalSpec('Alt+Shift+BracketRight'), 'alt+shift+]');
  assert.equal(canonicalSpec('F12'), 'f12');
  assert.equal(canonicalSpec('Ctrl+Mod+Key'), '');
  assert.equal(canonicalSpec(''), '');
  assert.equal(canonicalSpec(null), '');
});

test('planReassign 单遍遍历保留冲突命令的第一个非冲突键', () => {
  const cmds = [
    { id: 'target', defaultSpecs: ['Mod+T'] },
    { id: 'multi', defaultSpecs: ['Mod+Shift+P', 'Mod+K', 'Mod+L'] },
    { id: 'single', defaultSpecs: ['Shift+Mod+P'] },
  ];
  const plan = planReassign(cmds, new Map(), 'target', 'Mod+Shift+P', true, new Map([['multi', '多键'], ['single', '单键']]));
  assert.deepEqual(plan.conflicts, [{ id: 'multi', title: '多键' }, { id: 'single', title: '单键' }]);
  assert.equal(plan.next.get('multi'), 'Mod+K');
  assert.equal(plan.next.get('single'), null);
  assert.equal(plan.next.get('target'), 'Mod+Shift+P');
});

test('custom-shortcuts 增量 patch 与祖先级 MutationObserver 无整页 reflow', async (t) => {
  registerLoader(new URL('./support/shortcut-capture-loader.mjs', import.meta.url));
  const dom = createDOM();
  const { document, window, Node } = dom;
  let rectCalls = 0;
  let hiddenPop = false;
  Node.prototype.getClientRects = function () {
    rectCalls++;
    if (!this.isConnected || hiddenPop) return [];
    return [{}];
  };
  const observers = new Set();
  const observedCalls = [];
  globalThis.document = document;
  globalThis.window = window;
  globalThis.MutationObserver = class {
    constructor(callback) { this.callback = callback; this.disconnected = 0; }
    observe(target, options) {
      this.target = target;
      this.options = options;
      observers.add(this);
      observedCalls.push({ target, options });
    }
    disconnect() {
      this.disconnected++;
      observers.delete(this);
    }
  };
  const flatten = (items) => items.flat(Infinity).filter((x) => x !== null && x !== undefined && x !== false);
  const h = (selector, attrs, ...kids) => {
    if (!attrs || typeof attrs !== 'object' || attrs.nodeType || Array.isArray(attrs)) { kids.unshift(attrs); attrs = {}; }
    const [tag, ...classes] = selector.split('.');
    const node = document.createElement(tag);
    node.className = classes.join(' ');
    for (const [key, value] of Object.entries(attrs || {})) {
      if (key === 'dataset') Object.assign(node.dataset, value);
      else if (key.startsWith('on') && typeof value === 'function') node[key] = value;
      else if (key === 'hidden' || key === 'disabled') node[key] = value;
      else node.setAttribute(key, value);
    }
    node.append(...flatten(kids));
    return node;
  };
  const busListeners = new Map();
  const bus = {
    on(type, fn) { const list = busListeners.get(type) || []; list.push(fn); busListeners.set(type, list); },
    emit(type, ...args) { for (const fn of [...(busListeners.get(type) || [])]) fn(...args); },
  };
  const fixture = { h, bus, app: { settings: {} }, categories: [], toasts: [], saveSettings() {} };
  globalThis.__shortcutCaptureFixture = fixture;
  t.after(() => {
    bus.emit('settings-visibility', false);
    delete globalThis.__shortcutCaptureFixture;
    delete globalThis.document;
    delete globalThis.window;
    delete globalThis.MutationObserver;
  });

  const commands = await import('../../js/commands.js');
  await import('../../js/custom-shortcuts.js');
  const runs = [];
  commands.register('patch-a', { title: 'Alpha', category: '编辑', key: 'Mod+Shift+A', run: () => runs.push('a') });
  commands.register('patch-b', { title: 'Beta', category: '编辑', key: 'Mod+Shift+B', run: () => runs.push('b') });
  commands.register('patch-c', { title: 'Gamma', category: '导航', key: 'Mod+Shift+G', run: () => runs.push('c') });
  commands.installKeys();

  const wrap = h('div.wrap', {});
  const box = h('div.settings-own', {});
  wrap.append(box);
  document.body.append(wrap);

  const render = fixture.categories.find((c) => c.id === 'shortcuts').render;
  let replaceCount = 0;
  const origReplace = box.replaceChildren.bind(box);
  box.replaceChildren = (...args) => { replaceCount++; return origReplace(...args); };

  render(box);
  assert.equal(replaceCount, 1, '首次渲染构建整棵子树');

  const groupBefore = box.querySelector('.set-group');
  const rowA = box.querySelector('[data-cmd-row="patch-a"]');
  const rowB = box.querySelector('[data-cmd-row="patch-b"]');
  const rowC = box.querySelector('[data-cmd-row="patch-c"]');
  const keyAreaB = rowB.querySelector('.sc-key-cell');
  const keyAreaC = rowC.querySelector('.sc-key-cell');
  const resetAllBtn = [...box.querySelectorAll('button')].find((b) => b.textContent === '恢复全部默认');
  assert.equal(resetAllBtn.disabled, true);

  // 点击清除 patch-a：仅替换 patch-a 的 keyArea，其余行与 group 保持原节点引用
  const clearA = [...rowA.querySelectorAll('button')].find((b) => b.textContent === '清除');
  clearA.onclick();
  assert.equal(replaceCount, 1, '增量 patch 不触发 box.replaceChildren');
  assert.equal(box.querySelector('.set-group'), groupBefore, 'group 节点复用');
  assert.equal(box.querySelector('[data-cmd-row="patch-a"]'), rowA, '变更行外层节点复用');
  assert.equal(box.querySelector('[data-cmd-row="patch-b"]'), rowB, '未变更行复用');
  assert.equal(rowB.querySelector('.sc-key-cell'), keyAreaB, '未变更行 keyArea 不重建');
  assert.equal(rowC.querySelector('.sc-key-cell'), keyAreaC, '另一分类未变更行 keyArea 不重建');
  assert.equal(resetAllBtn.disabled, false, '有覆盖时启用恢复全部默认按钮');

  // 触发捕获 + 冲突：验证 observeAncestors 不监听 document subtree，且 childList 变更不触发 reflow
  observedCalls.length = 0;
  const rebindA = [...rowA.querySelectorAll('button')].find((b) => b.textContent === '改键');
  rebindA.onclick({ currentTarget: rebindA });
  assert.ok(observedCalls.length >= 2, '为祖先链建立逐节点 observer');
  for (const call of observedCalls) {
    assert.equal(call.options.subtree, undefined, '不使用 subtree 监听');
    if (call.target === document) assert.deepEqual(call.options, { childList: true });
  }

  observedCalls.length = 0;
  dom.dispatch(window, 'keydown', { key: 'B', code: 'KeyB', metaKey: true, shiftKey: true, repeat: false });
  dom.dispatch(window, 'keyup', { key: 'B', code: 'KeyB', metaKey: true, shiftKey: true });
  const pop = rowA.querySelector('.sc-conflict-pop');
  assert.ok(pop, '冲突弹层已挂载');
  const docObs = observedCalls.find((c) => c.target === document);
  assert.ok(docObs, '祖先链包含 document');
  assert.deepEqual(docObs.options, { childList: true }, 'Document 节点只传 childList: true');
  assert.ok(observedCalls.some((c) => c.target === pop && c.options.attributes === true), '元素节点监听 attributes');

  // childList 变更且 pop 仍在 DOM 内时，不调用 getClientRects()
  rectCalls = 0;
  for (const obs of [...observers]) obs.callback([{ type: 'childList', target: wrap }]);
  assert.equal(rectCalls, 0, 'childList-only 变更且弹层已连接时不触发 getClientRects reflow');
  assert.equal(pop.isConnected, true);

  // attributes 变更时才检查 getClientRects，且多次回调只 close 一次
  hiddenPop = true;
  const snapshot = [...observers];
  for (const obs of snapshot) obs.callback([{ type: 'attributes', target: rowA }]);
  assert.equal(rectCalls, 1, '首个回调关闭并幂等拦截后续回调');
  assert.equal(pop.isConnected, false);
  assert.equal(observers.size, 0, '关闭后全部祖先 observer 已断开');
  hiddenPop = false;

  // 恢复全部默认：继续走增量 patch，且按钮重新禁用
  resetAllBtn.onclick();
  assert.equal(replaceCount, 1);
  assert.equal(resetAllBtn.disabled, true);

  // 外部清空 box（模拟 settings.js:551 d.own.textContent = ''）后必须全量重建
  box.textContent = '';
  render(box);
  assert.equal(replaceCount, 3, 'textContent 清空 + 全量重建');
  assert.notEqual(box.querySelector('.set-group'), groupBefore, '重建新 group');

  // commands.js onKeyDown 提升 eventKey 后正常派发且忽略空 code
  dom.dispatch(window, 'keydown', { key: '', code: '', metaKey: true, shiftKey: true, repeat: false });
  assert.deepEqual(runs, []);
  dom.dispatch(window, 'keydown', { key: 'G', code: 'KeyG', metaKey: true, shiftKey: true, repeat: false });
  assert.deepEqual(runs, ['c']);
});
