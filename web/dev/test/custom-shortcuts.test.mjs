// feat/custom-shortcuts: 全局快捷键自定义的纯规则（shortcuts-model.js）。
// 解析/校验、事件捕获、覆盖层清洗、有效键、冲突检测与改派规划都在
// 规则函数在 node 环境直接验证；底部的生产模块事件夹具覆盖捕获与 dispatcher
// 的执行顺序。完整 DOM、持久化与 Mac 壳同步由 e2e 覆盖。
import test from 'node:test';
import assert from 'node:assert/strict';
import { register as registerLoader } from 'node:module';
import { pageRegistrations } from './support/page-commands.mjs';
import {
  parseSpec, canonicalSpec, validateSpec, eventKeyName, specFromEvent, codeKeyName,
  normalizeOverrides, effectiveSpecs, findConflicts, planReassign, RESERVED_MAC_KEYS,
} from '../../js/shortcuts-model.js';

const mac = true;
const linux = false;

const cmds = [
  { id: 'a', defaultSpecs: ['Mod+T'] },
  { id: 'b', defaultSpecs: ['Mod+Shift+P'] },
  { id: 'c', defaultSpecs: ['Mod+Ctrl+J'] },
  { id: 'd', defaultSpecs: ['F6'] }, // 注册表里可能出现裸 F 键（实际上 F6 走 regions.js，这里只验规则不拦）
  { id: 'e', defaultSpecs: [] },
];
const ids = new Set(cmds.map((c) => c.id));

test('parseSpec 解析修饰键与主键，语法错误返回 null', () => {
  assert.deepEqual(parseSpec('Mod+Shift+P'), { mod: true, shift: true, alt: false, ctrl: false, key: 'p', spec: 'Mod+Shift+P' });
  assert.deepEqual(parseSpec('Ctrl+Alt+ArrowLeft'), { mod: false, shift: false, alt: true, ctrl: true, key: 'arrowleft', spec: 'Ctrl+Alt+ArrowLeft' });
  assert.equal(parseSpec(''), null);
  assert.equal(parseSpec('Mod+Nope+X'), null);
  assert.equal(parseSpec('Mod+'), null);
  assert.equal(parseSpec('Mod+F13'), null, '只支持到 F12');
});

test('canonicalSpec 修饰键固定排序，用于冲突比较', () => {
  assert.equal(canonicalSpec('Shift+Mod+P'), 'mod+shift+p');
  assert.equal(canonicalSpec('Mod+Ctrl+J'), 'mod+ctrl+j');
  assert.equal(canonicalSpec('mod+shift+p'), 'mod+shift+p', '小写输入同形');
  assert.equal(canonicalSpec('Mod+Nope+X'), '');
});

test('validateSpec 拒绝裸键和纯 Shift，要求至少一个主修饰键', () => {
  assert.equal(validateSpec('Mod+P').ok, true);
  assert.equal(validateSpec('Ctrl+P').ok, true);
  assert.equal(validateSpec('Alt+P').ok, true);
  assert.equal(validateSpec('Shift+P').ok, false);
  assert.equal(validateSpec('P').ok, false);
  assert.equal(validateSpec('Mod+Shift+ArrowDown').ok, true);
});

test('eventKeyName/specFromEvent 把 keydown 转成注册风格 spec', () => {
  assert.equal(eventKeyName('KeyP'), 'P');
  assert.equal(eventKeyName('Digit9'), '9');
  assert.equal(eventKeyName('ArrowLeft'), 'ArrowLeft');
  assert.equal(eventKeyName('F6'), 'F6');
  assert.equal(eventKeyName('Comma'), ',');
  assert.equal(codeKeyName('BracketLeft'), '[');
  const ev = (code, mods = {}) => ({ code, metaKey: false, ctrlKey: false, altKey: false, shiftKey: false, ...mods });
  assert.equal(specFromEvent(ev('KeyP', { metaKey: true, shiftKey: true }), mac), 'Mod+Shift+P');
  assert.equal(specFromEvent(ev('KeyJ', { ctrlKey: true, metaKey: true }), mac), 'Mod+Ctrl+J');
  // 非 Mac：Ctrl 是 Mod，Ctrl+Alt 记为 Mod+Ctrl（与 commands.js/keylabel.js 映射一致），Meta 不可绑定。
  assert.equal(specFromEvent(ev('KeyP', { ctrlKey: true }), linux), 'Mod+P');
  assert.equal(specFromEvent(ev('KeyP', { ctrlKey: true, altKey: true }), linux), 'Mod+Ctrl+P');
  assert.equal(specFromEvent(ev('KeyP', { metaKey: true }), linux), null);
  assert.equal(specFromEvent(ev('KeyP', { shiftKey: true }), mac), null, '纯 Shift 不产生 spec');
  assert.equal(specFromEvent(ev('ShiftLeft', { shiftKey: true }), mac), null, '只按修饰键继续等');
});

test('标点主键在捕获、解析、校验、冲突改派及存储往返中使用相同字符', async (t) => {
  for (const [code, key] of [
    ['BracketLeft', '['], ['BracketRight', ']'], ['Minus', '-'], ['Equal', '='],
    ['Backslash', '\\'], ['Comma', ','], ['Period', '.'], ['Slash', '/'],
    ['Backquote', '`'], ['Semicolon', ';'], ['Quote', "'"],
  ]) {
    await t.test(code, () => {
      const spec = `Mod+${key}`;
      for (const [mac, mods] of [[true, { metaKey: true }], [false, { ctrlKey: true }]]) {
        assert.equal(specFromEvent({ code, ...mods }, mac), spec);
        assert.equal(specFromEvent({ code, shiftKey: true, ...mods }, mac), `Mod+Shift+${key}`);
        assert.equal(validateSpec(spec).ok, true);
        assert.equal(parseSpec(`Mod+${code}`)?.key, key, 'code 名统一为字符主键');
        assert.equal(canonicalSpec(`Mod+${code}`), canonicalSpec(spec));
        const commands = [{ id: 'owner', defaultSpecs: [spec] }, { id: 'target', defaultSpecs: [] }];
        const overrides = normalizeOverrides(JSON.parse(JSON.stringify({ target: spec })), ['owner', 'target']);
        assert.equal(overrides.get('target'), spec, '存储往返不丢标点覆盖');
        assert.deepEqual(findConflicts(commands, overrides, mac).get(canonicalSpec(spec, mac)), ['owner', 'target']);
        const alias = `Mod+Ctrl+${code}`;
        if (!mac) {
          assert.deepEqual(findConflicts(commands, new Map([['target', alias]]), mac).get(`ctrl+alt+${key}`), ['owner', 'target'], '终端别名参与冲突检测');
        }
        const plan = planReassign(commands, new Map(), 'target', `Mod+${code}`, mac);
        assert.deepEqual(plan.conflicts, [{ id: 'owner', title: 'owner' }]);
        assert.equal(plan.next.get('owner'), null, '原命令让出主键及其非 Mac 终端别名');
        assert.equal(findConflicts(commands, plan.next, mac).size, 0);
        const own = planReassign(commands, new Map([['owner', 'Mod+Y']]), 'owner', spec, mac);
        assert.deepEqual(own.conflicts, [], '默认键可以重新捕获并设回');
        assert.deepEqual(effectiveSpecs([spec], own.next.get('owner'), mac), effectiveSpecs([spec], undefined, mac));
      }
    });
  }
});

test('命令注册表中的默认快捷键均能解析，带主修饰键的默认可重新绑定', () => {
  for (const c of pageRegistrations()) {
    for (const spec of c.specs) {
      const parsed = parseSpec(spec);
      assert.ok(parsed, `${c.id}: ${spec}`);
      assert.equal(validateSpec(spec).ok, parsed.mod || parsed.ctrl || parsed.alt, `${c.id}: ${spec}`);
    }
  }
});

test('页面支持的编辑、导航及函数主键都能保留覆盖设置', () => {
  for (const code of ['Backspace', 'Delete', 'Home', 'End', 'PageUp', 'PageDown', ...Array.from({ length: 12 }, (_, i) => `F${i + 1}`)]) {
    const spec = specFromEvent({ code, metaKey: true }, mac);
    assert.ok(spec, code);
    assert.equal(validateSpec(spec).ok, true, code);
    assert.equal(normalizeOverrides({ a: spec }, ids).get('a'), spec, code);
  }
});

test('normalizeOverrides 只保留已知 id 和合法值，null 表示清除', () => {
  const map = normalizeOverrides({ a: 'Mod+Y', b: null, unknown: 'Mod+X', c: 'Shift+P', d: 42 }, ids);
  assert.deepEqual([...map.entries()], [['a', 'Mod+Y'], ['b', null]]);
  assert.deepEqual([...normalizeOverrides(null, ids).entries()], []);
  assert.deepEqual([...normalizeOverrides([], ids).entries()], []);
});

test('effectiveSpecs：覆盖存在时替换/清空，缺省走默认；非 Mac 补终端别名', () => {
  assert.deepEqual(effectiveSpecs(['Mod+T'], undefined, mac), ['Mod+T']);
  assert.deepEqual(effectiveSpecs(['Mod+T'], null, mac), []);
  assert.deepEqual(effectiveSpecs(['Mod+T'], 'Mod+Y', mac), ['Mod+Y']);
  const aliased = effectiveSpecs(['Mod+T'], undefined, linux);
  assert.ok(aliased.includes('Mod+T') && aliased.includes('Mod+Ctrl+T'), '非 Mac 纯 Mod 键补 Ctrl+Alt 别名');
  assert.deepEqual(effectiveSpecs(['Mod+T'], null, linux), [], '清除后不再补别名');
});

test('findConflicts 报出多命令占用的同一规范键', () => {
  // a 改到 b 的默认键，b 未动 → 冲突。
  const overrides = new Map([['a', 'Mod+Shift+P']]);
  const conflicts = findConflicts(cmds, overrides, mac);
  assert.deepEqual([...conflicts.entries()], [['mod+shift+p', ['a', 'b']]]);
  // b 让出后冲突消失。
  const resolved = new Map(overrides);
  resolved.set('b', null);
  assert.equal(findConflicts(cmds, resolved, mac).size, 0);
});

test('findConflicts 非 Mac 把终端别名也算进冲突口径', () => {
  const base = [{ id: 'x', defaultSpecs: ['Mod+K'] }, { id: 'y', defaultSpecs: [] }];
  // y 绑 Mod+Ctrl+K 或 Mod+Alt+K：x 的非 Mac 别名与它们同为 ctrl+alt+k。
  const conflicts = findConflicts(base, new Map([['y', 'Mod+Ctrl+K']]), linux);
  assert.deepEqual(conflicts.get('ctrl+alt+k'), ['x', 'y']);
  const altConflicts = findConflicts(base, new Map([['y', 'Mod+Alt+K']]), linux);
  assert.deepEqual(altConflicts.get('ctrl+alt+k'), ['x', 'y']);
});

test('planReassign 空闲键直接生效，占用键给出冲突并让占用者让出', () => {
  const plan = planReassign(cmds, new Map(), 'a', 'Mod+Y', mac, new Map([['a', 'A'], ['b', 'B']]));
  assert.deepEqual(plan.conflicts, []);
  assert.equal(plan.next.get('a'), 'Mod+Y');

  const clash = planReassign(cmds, new Map(), 'a', 'Mod+Shift+P', mac, new Map([['b', '命令面板']]));
  assert.deepEqual(clash.conflicts, [{ id: 'b', title: '命令面板' }]);
  assert.equal(clash.next.get('a'), 'Mod+Shift+P');
  assert.equal(clash.next.get('b'), null, 'b 只有这一个键，让出后为 null');
  // 占用者还有第二个键时保留另一个。
  const multi = [{ id: 'a', defaultSpecs: ['Mod+T'] }, { id: 'b', defaultSpecs: ['Mod+K', 'Mod+Shift+P'] }];
  const plan2 = planReassign(multi, new Map(), 'a', 'Mod+Shift+P', mac);
  assert.equal(plan2.next.get('b'), 'Mod+K');
});

test('planReassign 拒绝 macOS 保留键', () => {
  for (const [spec] of RESERVED_MAC_KEYS) {
    const label = RESERVED_MAC_KEYS.get(spec);
    const plan = planReassign(cmds, new Map(), 'a', canonicalToSpec(spec), mac);
    assert.equal(plan.reserved, label, spec);
  }
  // 非 Mac 不拦保留键（菜单归浏览器/系统，页面规则不同）。
  const planLinux = planReassign(cmds, new Map(), 'a', 'Mod+Q', linux);
  assert.equal(planLinux.reserved, undefined);
});

// RESERVED_MAC_KEYS 的键是 canonical 形态，转回注册 spec 形态喂给 planReassign。
function canonicalToSpec(canon) {
  return canon.split('+').map((p, i, arr) => {
    if (i === arr.length - 1) return p.toUpperCase();
    return { mod: 'Mod', ctrl: 'Ctrl', alt: 'Alt', shift: 'Shift' }[p];
  }).join('+');
}

test('改派到已清除的命令的旧键不会产生假冲突', () => {
  const overrides = new Map([['b', null]]);
  const plan = planReassign(cmds, overrides, 'a', 'Mod+Shift+P', mac);
  assert.deepEqual(plan.conflicts, [], 'b 已无键，a 可以接管');
  assert.equal(plan.next.get('b'), null);
});

test('生产捕获链的按键手势与设置视图生命周期', async (t) => {
  registerLoader(new URL('./support/shortcut-capture-loader.mjs', import.meta.url));
  const children = (items) => items.flat(Infinity).filter((x) => x !== null && x !== undefined && x !== false);
  const h = (sel, attrs, ...kids) => {
    if (!attrs || typeof attrs !== 'object' || Array.isArray(attrs) || attrs.sel) { kids.unshift(attrs); attrs = {}; }
    const node = {
      sel, attrs: {}, dataset: {}, children: children(kids), connected: true,
      get isConnected() { return this.connected && (!this.parent || this.parent.isConnected); },
      set isConnected(value) { this.connected = value; },
      append(...next) { for (const child of children(next)) { if (child && typeof child === 'object') { child.parent = this; child.isConnected = true; } this.children.push(child); } },
      replaceChildren(...next) { for (const child of this.children) if (child && typeof child === 'object') { child.parent = null; child.isConnected = false; } this.children = []; this.append(...next); },
      remove() { if (this.parent) this.parent.children = this.parent.children.filter((child) => child !== this); this.parent = null; this.isConnected = false; },
      contains(node) { return !!findNode(this, (child) => child === node); }, focus() {}, querySelector() { return null; },
    };
    for (const [key, value] of Object.entries(attrs || {})) {
      if (key === 'dataset') Object.assign(node.dataset, value);
      else if (key.startsWith('on') && typeof value === 'function') node[key] = value;
      else node.attrs[key] = value;
    }
    for (const child of node.children) if (child && typeof child === 'object') child.parent = node;
    return node;
  };
  const findNode = (root, predicate) => {
    if (!root || typeof root !== 'object') return null;
    if (predicate(root)) return root;
    for (const child of root.children || []) {
      const found = findNode(child, predicate);
      if (found) return found;
    }
    return null;
  };
  const busListeners = new Map();
  const bus = {
    on(type, fn) {
      if (!busListeners.has(type)) busListeners.set(type, []);
      busListeners.get(type).push(fn);
    },
    emit(type, ...args) { for (const fn of [...(busListeners.get(type) || [])]) fn(...args); },
  };
  const fixture = {
    h, bus, app: { settings: {} }, categories: [], toasts: [], saves: 0,
    saveSettings() { this.saves++; },
  };
  let box = h('div', {});
  const row = (id) => findNode(box, (node) => node.dataset.cmdRow === id);
  const button = (root, text) => findNode(root, (node) => typeof node.onclick === 'function' && node.children.includes(text));
  const listeners = new Map();
  globalThis.__shortcutCaptureFixture = fixture;
  globalThis.window = {
    addEventListener(type, fn) {
      if (!listeners.has(type)) listeners.set(type, []);
      listeners.get(type).push(fn);
    },
    removeEventListener(type, fn) { listeners.set(type, (listeners.get(type) || []).filter((x) => x !== fn)); },
  };
  globalThis.document = {
    querySelector(selector) {
      const match = selector.match(/^\[data-cmd-row="([^"]+)"\]$/);
      return match ? row(match[1]) : null;
    },
  };
  const observers = new Set();
  globalThis.MutationObserver = class {
    constructor(callback) { this.callback = callback; }
    observe() { observers.add(this); }
    disconnect() { observers.delete(this); }
  };
  t.after(() => {
    bus.emit('settings-visibility', false);
    delete globalThis.__shortcutCaptureFixture;
    delete globalThis.window;
    delete globalThis.document;
    delete globalThis.MutationObserver;
  });

  const commands = await import('../../js/commands.js');
  const shortcuts = await import('../../js/custom-shortcuts.js');
  const runs = [];
  commands.register('capture-alpha', { title: 'Alpha', key: 'Mod+Shift+B', run: () => { runs.push('capture-alpha'); } });
  commands.register('capture-beta', { title: 'Beta', key: 'Mod+Shift+P', run: () => { runs.push('capture-beta'); } });
  commands.installKeys();
  fixture.categories.find((category) => category.id === 'shortcuts').render(box);
  const start = (id) => button(row(id), '改键').onclick({ currentTarget: { focus() {} } });
  const dispatch = (type, code, mods = {}) => {
    const event = {
      type, key: code === 'Escape' ? 'Escape' : code.replace(/^Key/, ''), code,
      metaKey: false, ctrlKey: false, altKey: false, shiftKey: false, keyCode: 0, repeat: false,
      target: { closest: () => null }, defaultPrevented: false, propagationStopped: false,
      preventDefault() { this.defaultPrevented = true; },
      stopPropagation() { this.propagationStopped = true; },
      ...mods,
    };
    // DOM stopPropagation() does not suppress later listeners on this same window.
    for (const fn of [...(listeners.get(type) || [])]) fn(event);
    return event;
  };
  const press = (code, mods = {}) => dispatch('keydown', code, mods);

  start('capture-alpha');
  const captured = press('KeyB', { metaKey: true, shiftKey: true });
  assert.deepEqual(runs, [], '捕获已有组合键不能先执行原命令');
  assert.equal(fixture.app.settings.customShortcuts['capture-alpha'], 'Mod+Shift+B');
  assert.equal(captured.defaultPrevented, true, '捕获事件仍由设置页消费');
  press('KeyB', { metaKey: true, shiftKey: true });
  assert.deepEqual(runs, ['capture-alpha'], '完成捕获后同一组合键恢复正常派发');

  runs.length = 0;
  start('capture-alpha');
  press('KeyP', { metaKey: true, shiftKey: true });
  const conflictRepeat = press('KeyP', { metaKey: true, shiftKey: true, repeat: true });
  assert.deepEqual(runs, [], '触发冲突提示及后续 repeat 都不执行占用者的原命令');
  assert.equal(conflictRepeat.defaultPrevented, true, '冲突手势的 repeat 仍被消费');
  dispatch('keyup', 'KeyP', { metaKey: true, shiftKey: true });
  assert.ok(button(row('capture-alpha'), '取消'), '冲突提示保持现有取消入口');
  assert.equal(fixture.app.settings.customShortcuts['capture-beta'], undefined, '冲突提示不改占用者设置');
  button(row('capture-alpha'), '取消').onclick();
  press('KeyP', { metaKey: true, shiftKey: true });
  assert.deepEqual(runs, ['capture-beta'], '取消冲突后普通快捷键不受捕获影响');

  runs.length = 0;
  start('capture-alpha');
  const ime = press('KeyB', { metaKey: true, shiftKey: true, isComposing: true, keyCode: 229 });
  assert.deepEqual(runs, [], 'IME 组合输入不执行命令');
  assert.equal(ime.defaultPrevented, false, 'IME 事件仍交给输入法');
  press('Escape');
  assert.deepEqual(runs, [], 'Esc 只取消捕获');
  press('KeyB', { metaKey: true, shiftKey: true });
  assert.deepEqual(runs, ['capture-alpha'], 'Esc 退出后恢复原快捷键');

  const reset = () => {
    bus.emit('settings-visibility', false);
    fixture.app.settings.customShortcuts = {};
    commands.setOverrides(new Map());
    runs.length = 0;
  };
  const chord = { metaKey: true, shiftKey: true };

  await t.test('录入手势的 repeat 被消费，keyup 或 blur 后恢复普通 repeat', () => {
    reset();
    start('capture-alpha');
    press('KeyB', chord);
    const repeated = press('KeyB', { ...chord, repeat: true });
    assert.deepEqual(runs, [], '同一录入手势的 repeat 不能执行新绑定');
    assert.equal(repeated.defaultPrevented, true, '录入手势的 repeat 仍被消费');
    press('KeyP', { ...chord, repeat: true });
    assert.deepEqual(runs, ['capture-beta'], '手势防护不误拦其他命令的 repeat');
    runs.length = 0;
    dispatch('keyup', 'KeyB', chord);
    press('KeyB', { ...chord, repeat: true });
    assert.deepEqual(runs, ['capture-alpha'], '普通快捷键保留 repeat 派发语义');

    runs.length = 0;
    start('capture-alpha');
    press('KeyB', chord);
    dispatch('blur', '');
    press('KeyB', { ...chord, repeat: true });
    assert.deepEqual(runs, ['capture-alpha'], 'blur 释放未收到 keyup 的手势');
  });

  await t.test('设置关闭释放隐藏捕获和 dispatcher', () => {
    reset();
    start('capture-alpha');
    bus.emit('settings-visibility', false);
    const hidden = press('KeyY', chord);
    assert.equal(fixture.app.settings.customShortcuts['capture-alpha'], undefined, '关闭后不能保存隐藏捕获');
    assert.equal(hidden.defaultPrevented, false, '关闭后未绑定的键不再被隐藏监听消费');
    press('KeyP', chord);
    assert.deepEqual(runs, ['capture-beta'], '关闭后 App 快捷键恢复派发');
  });

  await t.test('替换设置视图清理旧捕获，新视图可独立录入', () => {
    reset();
    start('capture-alpha');
    box.isConnected = false;
    box = h('div', {});
    fixture.categories.find((category) => category.id === 'shortcuts').render(box);
    const replaced = press('KeyY', chord);
    assert.equal(fixture.app.settings.customShortcuts['capture-alpha'], undefined, '旧视图不能保存隐藏捕获');
    assert.equal(replaced.defaultPrevented, false, '旧视图监听已解除');
    press('KeyP', chord);
    assert.deepEqual(runs, ['capture-beta'], '替换视图不阻断普通 App 派发');

    runs.length = 0;
    start('capture-alpha');
    press('KeyY', chord);
    assert.deepEqual(runs, [], '新视图录入不执行其他命令');
    assert.equal(fixture.app.settings.customShortcuts['capture-alpha'], 'Mod+Shift+Y');
    dispatch('keyup', 'KeyY', chord);
  });

  await t.test('活动捕获时 blur 取消监听并恢复 App 快捷键', () => {
    reset();
    start('capture-alpha');
    dispatch('blur', '');
    press('KeyP', chord);
    assert.deepEqual(runs, ['capture-beta'], 'blur 后不再进入隐藏冲突或捕获');
    assert.equal(fixture.app.settings.customShortcuts['capture-alpha'], undefined);
  });

  const listenerCounts = () => ({
    keydown: listeners.get('keydown')?.length || 0,
    pointerdown: listeners.get('pointerdown')?.length || 0,
    keyup: listeners.get('keyup')?.length || 0,
    blur: listeners.get('blur')?.length || 0,
    observers: observers.size,
  });
  const openConflict = () => {
    start('capture-alpha');
    press('KeyP', chord);
    dispatch('keyup', 'KeyP', chord);
    const confirm = button(row('capture-alpha'), '替换为「Alpha」');
    assert.ok(confirm, 'real conflict confirmation is rendered');
    return { confirm, cancel: button(row('capture-alpha'), '取消') };
  };
  for (const mode of ['cancel', 'confirm', 'hide', 'category', 'replace', 'remove']) {
    await t.test(`conflict lifecycle: ${mode} releases keys to the current pane`, () => {
      reset();
      const baseline = listenerCounts();
      const actions = openConflict();
      if (mode === 'cancel' || mode === 'confirm') {
        const action = actions[mode];
        dispatch('pointerdown', '', { target: action });
        action.onclick();
      } else if (mode === 'hide') bus.emit('settings-visibility', false);
      else if (mode === 'category') bus.emit('settings-category', 'terminal');
      else if (mode === 'replace') {
        box.isConnected = false;
        box = h('div', {});
        fixture.categories.find((category) => category.id === 'shortcuts').render(box);
      } else {
        box.isConnected = false;
        // The browser delivers the ancestor removal at its mutation checkpoint.
        for (const observer of [...observers]) observer.callback([]);
      }
      assert.deepEqual(listenerCounts(), baseline, 'all popup listeners and its observer are released');
      const escape = press('Escape');
      assert.equal(escape.defaultPrevented, false, 'old settings popup does not swallow the pane Escape');
      assert.equal(escape.propagationStopped, false, 'Escape can reach the focused pane');
      press('KeyP', chord);
      assert.deepEqual(runs, [mode === 'confirm' ? 'capture-alpha' : 'capture-beta'], 'one key runs the current binding exactly once');
      if (mode === 'remove') {
        box = h('div', {});
        fixture.categories.find((category) => category.id === 'shortcuts').render(box);
      }
    });
  }

  await t.test('live binding changes survive workspace/host context and late command registration', () => {
    reset();
    const seen = [], baseline = listenerCounts();
    let active = 'host-A/workspace-1';
    commands.register('pane-action', { title: 'Pane action', key: 'Mod+Shift+L', run: () => seen.push(active) });
    fixture.categories.find((category) => category.id === 'shortcuts').render(box);
    start('pane-action'); press('KeyY', chord); dispatch('keyup', 'KeyY', chord);
    press('KeyL', chord); assert.deepEqual(seen, [], 'old key stops on the already registered command');
    press('KeyY', chord);
    active = 'host-A/workspace-2'; bus.emit('settings-visibility', false); press('KeyY', chord);
    active = 'host-B/workspace-3'; bus.emit('host', 'host-B'); press('KeyY', chord);
    assert.deepEqual(seen, ['host-A/workspace-1', 'host-A/workspace-2', 'host-B/workspace-3']);
    commands.register('pane-action', { title: 'Pane action', key: 'Mod+Shift+L', run: () => seen.push('new/' + active) });
    press('KeyY', chord);
    assert.equal(seen.at(-1), 'new/host-B/workspace-3', 'late registration keeps the override and replaces the old action');
    assert.equal(seen.length, 4, 'no duplicate action from the old registration');
    fixture.app.settings.customShortcuts = { 'pane-action': 'Mod+Shift+U' };
    bus.emit('settings-external', { keys: ['customShortcuts'] });
    press('KeyY', chord); assert.equal(seen.length, 4);
    press('KeyU', chord); assert.equal(seen.length, 5, 'cross-window configuration is immediate');
    button(row('pane-action'), '清除').onclick();
    press('KeyU', chord); assert.equal(seen.length, 5, 'cleared binding stops immediately');
    button(row('pane-action'), '恢复默认').onclick();
    press('KeyL', chord); assert.equal(seen.length, 6, 'restored default works immediately');
    assert.deepEqual(listenerCounts(), baseline, 'configuration and contexts did not add window dispatchers');
  });

  for (const source of ['external', 'import', 'native']) {
    await t.test(`conflict ownership: ${source} configuration retires the old confirmation`, () => {
      reset();
      const baseline = listenerCounts(), { confirm } = openConflict();
      const incoming = { 'capture-beta': 'Mod+Shift+U' };
      if (source === 'native') dispatch('loom:native', '', { detail: { type: 'shortcutOverrides', overrides: incoming } });
      else {
        fixture.app.settings.customShortcuts = incoming;
        if (source === 'external') bus.emit('settings-external', { keys: ['customShortcuts'] });
        else shortcuts.applyStoredShortcuts();
      }
      confirm.onclick();
      assert.deepEqual(fixture.app.settings.customShortcuts, incoming, 'retired confirmation cannot restore its obsolete reassignment plan');
      assert.deepEqual(listenerCounts(), baseline);
      press('KeyU', chord);
      assert.deepEqual(runs, ['capture-beta'], 'the incoming binding remains the only current action');
    });
  }
});
