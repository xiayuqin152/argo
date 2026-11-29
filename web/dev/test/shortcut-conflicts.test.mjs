// node --test web/dev/test/ — page shortcuts must not take a key the Mac
// shell's menus own (BH2-05).
//
// In the Mac shell the page receives keydown before the menu (WKWebView); a
// page command that matches preventDefault()s and the menu item never fires.
// CommandMenu only guards "one shortcut per table" inside Swift, so this
// test reads the Swift tables plus the native items added in Commands.swift
// and compares them with every page `register`/main.js `C(...)` key.
//
// Allowed overlap: a page command may use the same key as the CommandMenu
// item that forwards to it (same id, or a documented reroute in
// CommandMenu.script such as sendToAgent → browserFocusAddress). Everything
// else — two page commands, or a page key owned by a native menu item like
// ⌃⌘F 「进入全屏幕」 — fails.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { pageRegistrations, unescape } from './support/page-commands.mjs';

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../..');
const read = (rel) => fs.readFileSync(path.join(REPO, rel), 'utf8');

// ---------- Swift side ----------

const SWIFT_MODS = { command: 'mod', control: 'ctrl', shift: 'shift', option: 'alt' };
function swiftMods(text) {
  return [...text.matchAll(/\.(\w+)/g)].map((m) => SWIFT_MODS[m[1]]).filter(Boolean);
}
function canon(spec) {
  const parts = spec.split('+');
  const key = parts.pop().toLowerCase();
  const mods = new Set(parts.map((p) => p.toLowerCase()));
  return [...['mod', 'ctrl', 'alt', 'shift'].filter((m) => mods.has(m)), key].join('+');
}

// A Swift string literal's key: AppKit arrow function keys, \t, other escapes.
const SWIFT_KEYS = { '\\u{F700}': 'ArrowUp', '\\u{F701}': 'ArrowDown', '\\u{F702}': 'ArrowLeft', '\\u{F703}': 'ArrowRight', '\\t': 'Tab' };
function swiftKey(literal, src) {
  const named = literal.match(/^ArrowKey\.(\w+)$/);
  if (named) {
    const m = src.match(new RegExp('static let ' + named[1] + ' = "([^"]*)"'));
    return m ? swiftKey(m[1], src) : literal;
  }
  return SWIFT_KEYS[literal] ?? unescape(literal);
}

function commandMenuSpecs() {
  const src = read('mac/Sources/LoomKit/CommandMenu.swift');
  const out = [];
  for (const m of src.matchAll(/WebCommandSpec\(id:\s*"([^"]+)",\s*title:\s*"[^"]*",\s*key:\s*("([^"]*)"|ArrowKey\.\w+),\s*modifiers:\s*\[([^\]]*)\]\)/g)) {
    if (m[1].includes('\\(')) continue; // the focusTab\($0) template
    const literal = m[3] ?? m[2];
    if (!literal) continue;
    out.push({ id: m[1], spec: swiftKey(literal, src), mods: swiftMods(m[4]) });
  }
  if (/\(1\.\.\.9\)\.map/.test(src)) {
    for (let n = 1; n <= 9; n++) out.push({ id: `focusTab${n}`, spec: String(n), mods: ['mod'] });
  }
  // Menu items the page reroutes to another command id (CommandMenu.script).
  const reroute = new Map();
  for (const m of src.matchAll(/if \(id === '([^']+)'\)\s*return run\('([^']+)'\)/g)) reroute.set(m[1], m[2]);
  return { out, reroute };
}

// Every id in the Swift menu tables, including items without a shortcut.
function commandMenuIds() {
  const src = read('mac/Sources/LoomKit/CommandMenu.swift');
  const ids = [...src.matchAll(/WebCommandSpec\(id:\s*"([^"]+)"/g)]
    .map((m) => m[1]).filter((id) => !id.includes('\\('));
  if (/\(1\.\.\.9\)\.map/.test(src)) {
    for (let n = 1; n <= 9; n++) ids.push(`focusTab${n}`);
  }
  return ids;
}

// id → title of every Swift menu entry; focusTab\($0) expands over 1…9.
function commandMenuTitles() {
  const src = read('mac/Sources/LoomKit/CommandMenu.swift');
  const out = new Map();
  // A title is a literal, or for the tab loop `$0 < K ? "a" : "b"` (FT58-04).
  for (const m of src.matchAll(/WebCommandSpec\(id:\s*"([^"]+)",\s*title:\s*(?:"([^"]*)"|\$0\s*<\s*(\d+)\s*\?\s*"([^"]*)"\s*:\s*"([^"]*)")/g)) {
    if (m[1].includes('\\(')) {
      for (let n = 1; n <= 9; n++) {
        const title = m[2] ?? (n < Number(m[3]) ? m[4] : m[5]);
        out.set(m[1].replace('\\($0)', String(n)), title.replace('\\($0)', String(n)));
      }
    } else out.set(m[1], m[2]);
  }
  return out;
}

// Native items added directly in Commands.swift (not the forwarded table).
function nativeItems() {
  const src = read('mac/Sources/Loom/Commands.swift');
  const lines = src.split('\n');
  const out = [];
  for (let i = 0; i < lines.length; i++) {
    const m = lines[i].match(/addItem\(withTitle:\s*"([^"]*)",\s*action:\s*[^,]+,\s*keyEquivalent:\s*"([^"]*)"\)/);
    if (!m || !m[2]) continue;
    const name = lines[i].match(/let\s+(\w+)\s*=\s*[^=]*addItem/)?.[1];
    let mods = ['mod'];
    if (name) {
      for (let j = i + 1; j < Math.min(lines.length, i + 4); j++) {
        const mask = lines[j].match(new RegExp('\\b' + name + '\\.keyEquivalentModifierMask\\s*=\\s*\\[([^\\]]*)\\]'));
        if (mask) { mods = swiftMods(mask[1]); break; }
        if (/keyEquivalent:/.test(lines[j])) break;
      }
    }
    out.push({ title: m[1], spec: unescape(m[2]), mods });
  }
  return out;
}

// ---------- the guard ----------

// Menu entries whose command is VS Code's own, not the page's: with the
// editor iframe focused the key goes to VS Code and the editor acts. Focus
// anywhere else and the item does nothing, which is why each one needs a key
// the editor binds. Keep this list explicit and small.
const EDITOR_FORWARDED = new Set(['save', 'quickOpen', 'gitPanel', 'togglePanel', 'splitEditor']);

test('页面命令的快捷键不与 Mac 菜单或原生菜单项重复', () => {
  const regs = pageRegistrations();
  const ids = new Set(regs.map((r) => r.id));
  for (const id of ['newTerminal', 'newAgent', 'browserFindNext', 'reopenClosedTerminal', 'prevCommand', 'focusTab1', 'find']) {
    assert.ok(ids.has(id), `扫描器没有找到页面命令 ${id}，解析规则已失效`);
  }

  // EX1-07: the pane head's 「改动」 and the Agent composer have keys; the
  // menu items below forward the same keys (checked by the loop at the end).
  // EX1-08: 「链接提示」 ⇧⌘U, forwarded by the 「编辑」 menu item.
  for (const [id, spec] of [['reviewAgent', 'Mod+Shift+R'], ['agentComposer', 'Mod+Shift+M'], ['terminalHints', 'Mod+Shift+U']]) {
    assert.deepEqual(regs.find((r) => r.id === id)?.specs, [spec], `${id} 的快捷键是 ${spec}`);
  }

  // BH2-05: 「分叉 Agent」no longer has a default key; ⌃⌘F is full screen.
  const fork = regs.find((r) => r.id === 'forkAgent');
  assert.ok(fork, 'forkAgent 仍然是页面命令（命令面板、窗格按钮）');
  assert.deepEqual(fork.specs, [], 'forkAgent 不能注册默认快捷键（⌃⌘F 归 Mac 的「进入全屏幕」）');

  const { out: menu, reroute } = commandMenuSpecs();
  const native = nativeItems();
  assert.ok(menu.length >= 30, '解析到的 CommandMenu 条目太少，Swift 表格式可能已变');
  // S17 (b_merge): the native scan must not silently lose items; the one window
  // (B line) took ⌘N away from 「添加远程…」, so it has no key at all.
  assert.ok(native.length >= 8, `解析到的原生菜单快捷键太少（${native.length}），Commands.swift 格式可能已变`);
  assert.match(read('mac/Sources/Loom/Commands.swift'), /addItem\(withTitle:\s*"添加远程…",[^\n]*keyEquivalent:\s*""\)/, '「添加远程…」不注册快捷键');

  const menuByKey = new Map();
  for (const item of menu) {
    const c = canon([...item.mods, item.spec].join('+'));
    assert.ok(!menuByKey.has(c), `CommandMenu 自己重复绑定了 ${c}：${menuByKey.get(c)} 与 ${item.id}`);
    menuByKey.set(c, item.id);
  }
  const nativeByKey = new Map();
  for (const item of native) {
    const c = canon([...item.mods, item.spec].join('+'));
    const forwarded = menuByKey.get(c);
    assert.ok(!forwarded, `原生菜单项「${item.title}」与转发给页面命令 ${forwarded} 的快捷键 ${c} 重复`);
    nativeByKey.set(c, item.title);
  }

  const pageByKey = new Map();
  for (const r of regs) {
    for (const spec of r.specs) {
      const c = canon(spec);
      const list = pageByKey.get(c) || [];
      list.push({ ...r, spec });
      pageByKey.set(c, list);
    }
  }

  for (const [c, list] of pageByKey) {
    const owners = [...new Set(list.map((x) => x.id))];
    assert.equal(owners.length, 1, `${c} 被多个页面命令同时占用：${owners.join('、')}（${list.map((x) => `${x.file}:${x.line}`).join('、')}）`);
    const item = list[0];
    const nativeTitle = nativeByKey.get(c);
    assert.ok(!nativeTitle, `${item.file}:${item.line} 的 ${item.id}（${c}）抢占了 Mac 菜单「${nativeTitle}」的快捷键`);
    const menuId = menuByKey.get(c);
    if (menuId && menuId !== item.id && reroute.get(menuId) !== item.id) {
      assert.fail(`${item.file}:${item.line} 的 ${item.id}（${c}）抢占了转发给 ${menuId} 的菜单快捷键`);
    }
  }
});

// C1-05: a menu item that no focus can run is a dead entry. The page receives
// keydown before the menu (WKWebView), and when the VS Code iframe has focus
// VS Code's own shortcut wins (docs/api.md v1.5) — those items need no page
// command. Everything else must exist in the page registry.
test('CommandMenu 的每个 id 都在页面注册表或编辑器转发白名单里', () => {
  const registered = new Set(pageRegistrations().map((r) => r.id));
  const { reroute } = commandMenuSpecs();
  const menu = commandMenuIds();
  assert.ok(menu.length >= 35, `解析到的 CommandMenu id 太少（${menu.length}），Swift 表格式可能已变`);
  for (const id of menu) {
    const routedTo = reroute.get(id);
    assert.ok(registered.has(id) || EDITOR_FORWARDED.has(id) || (routedTo && registered.has(routedTo)),
      `${id} 没有页面命令，也不在编辑器转发白名单里；点它不会有任何反应`);
  }
  const ids = new Set(menu);
  for (const id of EDITOR_FORWARDED) assert.ok(ids.has(id), `白名单里的 ${id} 已不在菜单里，删除这条白名单`);
  assert.ok(!ids.has('toggleLayout'), 'toggleLayout 没有页面命令也没有快捷键，已从菜单删除');
});

// MAC-08/MAC-13: the key a menu item shows is a key the page binds to that
// command, so a menu label never promises a shortcut the page ignores (the
// page sees keydown first and would let the key through to the terminal).
test('菜单上显示的快捷键就是页面为同一命令绑定的键', () => {
  const regs = pageRegistrations();
  const byId = new Map();
  for (const r of regs) byId.set(r.id, [...(byId.get(r.id) || []), ...r.specs.map(canon)]);
  const { out: menu, reroute } = commandMenuSpecs();
  for (const item of menu) {
    if (EDITOR_FORWARDED.has(item.id)) continue;
    const c = canon([...item.mods, item.spec].join('+'));
    const keys = [...(byId.get(item.id) || []), ...(byId.get(reroute.get(item.id)) || [])];
    assert.ok(keys.includes(c), `菜单 ${item.id} 显示 ${c}，页面绑定的是 ${keys.join('、') || '（无）'}`);
  }
  for (const [id, key] of [['nextTab', 'mod+shift+]'], ['nextTab', 'ctrl+tab'], ['prevTab', 'ctrl+shift+tab'],
    ['focusPaneLeft', 'mod+alt+arrowleft'], ['focusPaneDown', 'mod+alt+arrowdown'], ['newAgent', 'mod+n'], ['newAgent', 'mod+shift+n']]) {
    assert.ok(menu.some((m) => m.id === id && canon([...m.mods, m.spec].join('+')) === key), `菜单缺少 ${id} 的 ${key}`);
  }
  const native = nativeItems();
  assert.ok(!native.some((n) => n.title === '添加远程…'), '「添加远程…」不再占用 ⌘N（MAC-13）');
});

// IA-05: one command, one name. The page command's title is the source; the
// Mac menu item that forwards it and the loom-bridge VS Code command that
// forwards it must say the same thing. A rerouted item (sendToAgent →
// browserFocusAddress) is named after what it does where it is not the
// page's own id.
test('Mac 菜单与 VS Code 转发命令和页面命令同名', () => {
  const titles = new Map();
  for (const r of pageRegistrations()) if (r.title) titles.set(r.id, r.title);
  for (const id of ['newAgent', 'openFolder', 'agentsPanel', 'focusTab3', 'focusTab9', 'dailyDigest']) {
    assert.ok(titles.has(id), `扫描器没有读到 ${id} 的标题，解析规则已失效`);
  }
  const { reroute } = commandMenuSpecs();
  const menu = commandMenuTitles();
  assert.ok(['focusTab3', 'focusTab9'].every((id) => menu.has(id)) && menu.size >= 35, `解析到的 CommandMenu 标题太少（${menu.size}）`);
  for (const [id, title] of menu) {
    if (EDITOR_FORWARDED.has(id)) continue;
    const owner = titles.has(id) ? id : reroute.get(id);
    assert.ok(owner && titles.has(owner), `菜单项 ${id}「${title}」找不到页面命令标题`);
    assert.equal(title, titles.get(owner), `菜单项 ${id} 叫「${title}」，页面命令 ${owner} 叫「${titles.get(owner)}」`);
  }

  const ext = read('vscode-ext/loom-bridge/extension.js');
  const map = ext.slice(ext.indexOf('const COMMANDS = {'), ext.indexOf('};', ext.indexOf('const COMMANDS = {')));
  const forwarded = [...map.matchAll(/'(loom\.[\w.]+)':\s*'(\w+)'/g)].map((m) => [m[1], m[2]]);
  assert.ok(forwarded.length >= 4, 'loom-bridge 的 COMMANDS 表解析失败');
  const pkg = JSON.parse(read('vscode-ext/loom-bridge/package.json'));
  for (const [cmd, id] of forwarded) {
    const entry = pkg.contributes.commands.find((c) => c.command === cmd);
    assert.ok(entry, `package.json 没有声明 ${cmd}`);
    assert.equal(entry.title, titles.get(id), `VS Code 命令 ${cmd} 叫「${entry.title}」，页面命令 ${id} 叫「${titles.get(id)}」`);
  }
});

// IA-02/IA-05: the sidebar's right-click entries that the command palette now
// also offers carry the command's title, so a user who learnt one finds the
// other. Each pair is [file with the menu entry, command id].
test('右键菜单项与对应命令同名', () => {
  const titles = new Map();
  for (const r of pageRegistrations()) if (r.title) titles.set(r.id, r.title);
  const PAIRS = [
    ['web/js/sidebar.js', 'newTerminal'], ['web/js/sidebar.js', 'newAgent'], ['web/js/sidebar.js', 'activeSessions'],
    ['web/js/sidebar.js', 'checkpointCreate'], ['web/js/sidebar.js', 'checkpointList'],
    ['web/js/tasks.js', 'newTask'], ['web/js/tasks.js', 'taskAddRepo'], ['web/js/tasks.js', 'retireTask'],
    ['web/js/worktrees.js', 'manageWorktrees'], ['web/js/worktreesetup.js', 'worktreeSetup'],
    ['web/js/ext/scm.js', 'extScmBuild'], ['web/js/ext/scm.js', 'extScmResult'],
    ['web/js/ext/tracker.js', 'extTrackerTodo'], ['web/js/ext/tracker.js', 'extTrackerGroups'],
  ];
  for (const [file, id] of PAIRS) {
    const title = titles.get(id);
    assert.ok(title, `没有读到命令 ${id} 的标题`);
    assert.ok(read(file).includes(`label: '${title}'`), `${file} 的右键菜单没有叫「${title}」的项（命令 ${id}）`);
  }
});

// The loom-bridge extension forwards VS Code keybindings as {type:"command",
// id}; the page runs that id (main.js onCommand → runShortcut). A forwarded id
// the page does not register is a key that silently does nothing in the
// editor. (The editor keys differ from the page's on purpose: Ctrl+Cmd
// globals such as ⌃⌘B for toggleCode, docs/api.md.)
test('loom-bridge 转发的每个命令都是页面命令', () => {
  const ids = new Set(pageRegistrations().map((r) => r.id));
  const table = read('vscode-ext/loom-bridge/extension.js').match(/const COMMANDS = \{([^}]*)\}/)?.[1] || '';
  const forwarded = [...table.matchAll(/'(loom\.[\w.]+)':\s*'(\w+)'/g)].map((m) => ({ command: m[1], id: m[2] }));
  assert.ok(forwarded.some((f) => f.command === 'loom.reviewAgent') && forwarded.length >= 5, `转发表解析结果不对：${JSON.stringify(forwarded)}`);
  const bound = new Set(JSON.parse(read('vscode-ext/loom-bridge/package.json')).contributes.keybindings.map((b) => b.command));
  for (const { command, id } of forwarded) {
    assert.ok(ids.has(id), `${command} 转发的 ${id} 不是页面命令`);
    assert.ok(bound.has(command), `${command} 在转发表里却没有键`);
  }
});

// FT156-03: register() replaces an existing id silently, so a second
// registration hides the first one's title and action (equalizePanes was
// 「等分窗格」 in main.js and 「均分窗格」 in tile.js).
test('每个页面命令 id 只注册一次', () => {
  const where = new Map();
  for (const r of pageRegistrations()) where.set(r.id, [...(where.get(r.id) || []), `${r.file}:${r.line}`]);
  // main.js's 1…9 tab loop is one registration per digit, not a repeat.
  const twice = [...where].filter(([, at]) => new Set(at).size > 1);
  assert.deepEqual(twice, [], '重复注册的命令 id');
});

// OR-026: 「下一个等你处理的 Agent」 is one command with one key on every
// surface: the page, the Mac 「前往」 menu and the VS Code bridge forward.
test('nextAttention 在页面、Mac 菜单和 VS Code 转发里是同一个 ⌃⌘J', () => {
  const page = pageRegistrations().filter((r) => r.id === 'nextAttention');
  assert.equal(page.length, 1, '页面注册了 nextAttention');
  assert.deepEqual(page[0].specs.map(canon), ['mod+ctrl+j']);
  const menu = commandMenuSpecs().out.filter((m) => m.id === 'nextAttention');
  assert.equal(menu.length, 1, 'CommandMenu 有 nextAttention');
  assert.equal(canon([...menu[0].mods, menu[0].spec].join('+')), 'mod+ctrl+j');
  const ext = JSON.parse(read('vscode-ext/loom-bridge/package.json'));
  const bind = ext.contributes.keybindings.find((k) => k.command === 'loom.nextAttention');
  assert.equal(bind?.mac, 'ctrl+cmd+j');
  assert.match(read('vscode-ext/loom-bridge/extension.js'), /'loom\.nextAttention': 'nextAttention'/);
});

// FT58-02: 「回到上一个上下文」 is one command with one key on every surface,
// like nextAttention: the page, the Mac 「前往」 menu and the VS Code forward.
test('previousContext 在页面、Mac 菜单和 VS Code 转发里是同一个 ⌃⌘-', () => {
  const page = pageRegistrations().filter((r) => r.id === 'previousContext');
  assert.equal(page.length, 1, '页面注册了 previousContext');
  assert.deepEqual(page[0].specs.map(canon), ['mod+ctrl+-']);
  const menu = commandMenuSpecs().out.filter((m) => m.id === 'previousContext');
  assert.equal(menu.length, 1, 'CommandMenu 有 previousContext');
  assert.equal(canon([...menu[0].mods, menu[0].spec].join('+')), 'mod+ctrl+-');
  const ext = JSON.parse(read('vscode-ext/loom-bridge/package.json'));
  assert.equal(ext.contributes.keybindings.find((k) => k.command === 'loom.previousContext')?.mac, 'ctrl+cmd+-');
  assert.match(read('vscode-ext/loom-bridge/extension.js'), /'loom\.previousContext': 'previousContext'/);
});

// Keys written in a less common form are still read: a backslash on both
// sides (the scanner used to skip such page literals and read Swift "\\" as
// two characters, so ⌃⌘\ 回到上一个终端 went unseen) and cmdblocks'
// key(k, true) (⇧⌘ on the Mac, FT60-07).
test('扫描器读出含反斜杠与 key(k, true) 的快捷键（页面与 Mac 菜单两侧）', () => {
  const regs = pageRegistrations();
  for (const [id, want] of [['focusLastTerminal', 'mod+ctrl+\\'], ['prevFailedCommand', 'mod+shift+arrowup'], ['prevCommand', 'mod+arrowup']]) {
    assert.deepEqual(regs.filter((r) => r.id === id).map((r) => r.specs.map(canon)), [[want]], id);
  }
  const menu = commandMenuSpecs().out.filter((m) => m.id === 'focusLastTerminal');
  assert.deepEqual(menu.map((m) => canon([...m.mods, m.spec].join('+'))), ['mod+ctrl+\\']);
});
