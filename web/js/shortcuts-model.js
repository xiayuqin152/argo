// FT8-01 「键盘快捷键」: the command palette listing only the commands that
// have a shortcut, grouped by category (first-registered category first,
// registration order inside a category). Pure, for node tests.
//
// 全局快捷键自定义（feat/custom-shortcuts）也放在这里：spec 解析与校验、
// 键盘事件捕获、覆盖层清洗、有效键计算、冲突检测和改派规划全部是平台无关
// 的纯函数，commands.js（页面键处理）和设置页共用同一份规则，node 单测
// 直接覆盖，不依赖 DOM。
import { withTerminalAlias } from './keylabel.js';

export function shortcutList(commands, isHidden = (c) => (typeof c.hidden === 'function' ? c.hidden() : !!c.hidden)) {
  const groups = new Map();
  for (const c of commands) {
    if (!c?.title || !c.keys?.length || isHidden(c)) continue;
    const cat = c.category || '其他';
    if (!groups.has(cat)) groups.set(cat, []);
    groups.get(cat).push(c);
  }
  return [...groups.values()].flat();
}

// ---------- spec 语法 ----------
// 一个 spec 是 'Mod+Shift+P' 形态：Mod 在 macOS 是 ⌘、其他平台是 Ctrl；
// Ctrl/Alt/Shift 同名；最后一段是主键（小写）。与 commands.js 注册表里
// 的默认 spec 同一套语法。
const MODIFIERS = new Set(['mod', 'ctrl', 'alt', 'shift']);
// KeyboardEvent.code 里能作为快捷键主键的键。
const NAMED_KEYS = new Set([
  'arrowup', 'arrowdown', 'arrowleft', 'arrowright', 'enter', 'escape', 'tab', 'space',
  'backspace', 'delete', 'home', 'end', 'pageup', 'pagedown',
]);
const PUNCT_CODES = new Map([
  ['backslash', '\\'], ['bracketleft', '['], ['bracketright', ']'], ['backquote', '`'],
  ['comma', ','], ['period', '.'], ['slash', '/'], ['equal', '='], ['minus', '-'],
  ['semicolon', ';'], ['quote', "'"],
]);
const PUNCT_KEYS = new Set(PUNCT_CODES.values());
const isKeyName = (key) => /^[a-z0-9]$/.test(key) || NAMED_KEYS.has(key) || PUNCT_KEYS.has(key) || /^f([1-9]|1[0-2])$/.test(key);

// KeyboardEvent.code → spec 主键名（commands.js 原来的 codeKey，统一到这里）。
const CODE_KEY_CACHE = new Map();
const CODE_KEY_CACHE_MAX = 256;
export function codeKeyName(code) {
  if (!code) return '';
  const raw = typeof code === 'string' ? code : String(code);
  const cached = CODE_KEY_CACHE.get(raw);
  if (cached !== undefined) return cached;
  const c = raw.toLowerCase();
  const out = PUNCT_CODES.get(c) ?? (c.startsWith('key') ? c.slice(3) : c.startsWith('digit') ? c.slice(5) : c);
  if (CODE_KEY_CACHE.size < CODE_KEY_CACHE_MAX) CODE_KEY_CACHE.set(raw, out);
  return out;
}

// 'Mod+Shift+P' → {mod,ctrl,alt,shift,key,spec}；语法不合法返回 null。
export function parseSpec(spec) {
  if (typeof spec !== 'string' || !spec) return null;
  const parts = spec.split('+');
  const name = parts.pop().toLowerCase();
  const key = PUNCT_CODES.get(name) || name;
  const k = { mod: false, shift: false, alt: false, ctrl: false, key, spec };
  for (const p of parts) {
    const t = p.toLowerCase();
    if (t === 'mod') k.mod = true;
    else if (t === 'shift') k.shift = true;
    else if (t === 'alt') k.alt = true;
    else if (t === 'ctrl') k.ctrl = true;
    else return null;
  }
  if (!isKeyName(k.key)) return null;
  return k;
}

// 修饰键固定排序后的规范形，冲突比较用。
// Mac 保持 'mod+ctrl+alt+shift+key'；非 Mac 按 commands.js:matches() 的实际物理修饰键
// 归一化（Mod/Ctrl 都对应 Ctrl，Mod+Ctrl 与 Ctrl+Alt/Mod+Alt 同为 ctrl+alt），
// 避免 Ctrl+Alt 与 Mod+Ctrl 绕过冲突检测。
export function canonicalSpec(spec, mac = true) {
  const k = parseSpec(spec);
  if (!k) return '';
  if (!mac) {
    const ctrl = k.mod || k.ctrl;
    const alt = k.alt || (k.mod && k.ctrl);
    return (ctrl ? 'ctrl+' : '') + (alt ? 'alt+' : '') + (k.shift ? 'shift+' : '') + k.key;
  }
  return (k.mod ? 'mod+' : '') + (k.ctrl ? 'ctrl+' : '') + (k.alt ? 'alt+' : '') + (k.shift ? 'shift+' : '') + k.key;
}

// 校验一个想绑定的 spec。空字符串/null 是合法的「清除」语义，由调用方区分。
// 返回 {ok:true} 或 {ok:false, reason}。纯 Shift 组合（Shift+单键只是大小写
// 或符号）和没有任何修饰键的裸键都拒绝：裸键会和打字、终端程序冲突。
export function validateSpec(spec) {
  const k = parseSpec(spec);
  if (!k) return { ok: false, reason: '快捷键格式无效，示例：Mod+Shift+P' };
  if (!k.mod && !k.ctrl && !k.alt) return { ok: false, reason: '快捷键要带 ⌘/Ctrl、⌥/Alt 或 Control 修饰键（纯 Shift 或裸键不算）' };
  return { ok: true };
}

// KeyboardEvent.code → 注册 spec 风格的主键名（'KeyP' → 'P'、
// 'ArrowLeft' → 'ArrowLeft'、'F6' → 'F6'、'Tab' → 'Tab'、标点原样）。
// parseKey() 全部按小写解析，所以这里只决定存储和菜单显示的长相。
export function eventKeyName(code) {
  const key = codeKeyName(code);
  if (!key) return '';
  if (key.length === 1) return /^[a-z]$/.test(key) ? key.toUpperCase() : key;
  if (key.startsWith('arrow')) return 'Arrow' + key.slice(5).replace(/^./, (c) => c.toUpperCase());
  if (/^f\d+$/.test(key)) return key.toUpperCase();
  return key.replace(/^./, (c) => c.toUpperCase());
}

// 捕获态里把一个真实 keydown 事件转成 spec。Mac 上 Meta→Mod，其他平台
// Ctrl→Mod、Ctrl+Alt→Mod+Ctrl（与 commands.js/keylabel.js 的平台映射一致；
// 非 Mac 的 Meta/Super 不会被 commands.js 匹配，直接忽略）。只有修饰键时返回 null。
export function specFromEvent(e, mac) {
  const name = eventKeyName(e.code || '');
  if (!name || !isKeyName(name.toLowerCase())) return null;
  if (!mac && e.metaKey) return null;
  const mods = [];
  if (mac ? e.metaKey : e.ctrlKey) mods.push('Mod');
  if (mac ? e.ctrlKey : (e.ctrlKey && e.altKey)) mods.push('Ctrl');
  if (mac ? e.altKey : (!e.ctrlKey && e.altKey)) mods.push('Alt');
  if (e.shiftKey) mods.push('Shift');
  // 纯 Shift 组合只是大小写/符号输入，不是快捷键（validateSpec 同样拒绝）。
  if (!mods.length || mods.every((m) => m === 'Shift')) return null;
  return [...mods, name].join('+');
}

// ---------- 覆盖层 ----------
// 存储形态：{ [commandId]: spec | null }，null 表示用户显式清除该命令的键；
// 没有条目表示沿用默认。清洗掉未知命令 id 和非法值，返回 Map（只保留有覆盖的）。
export function normalizeOverrides(raw, knownIds) {
  const out = new Map();
  const known = knownIds instanceof Set ? knownIds : new Set(knownIds || []);
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return out;
  for (const [id, spec] of Object.entries(raw)) {
    if (!known.has(id)) continue;
    if (spec === null) { out.set(id, null); continue; }
    if (typeof spec === 'string' && validateSpec(spec).ok) out.set(id, spec);
  }
  return out;
}

// 一个命令在当前覆盖层下的有效 spec 列表（未展开 parseKey）。
//   - 覆盖条目存在：null → 无键；字符串 → 仅此一个键；
//   - 没有条目：注册时的默认 specs；
//   - 非 Mac 给纯 Mod 键补终端里也能用的 Ctrl+Alt 别名（keylabel.js）。
export function effectiveSpecs(defaultSpecs, override, mac) {
  let specs;
  if (override === undefined) specs = [...defaultSpecs];
  else if (override === null) specs = [];
  else specs = [override];
  if (!mac) {
    const taken = new Set(); // 单命令视角没有其他命令的表，别名去重在 commands.js 补
    specs = withTerminalAlias(specs, taken);
  }
  return specs;
}

// macOS 原生菜单保留的键（Commands.swift 里的系统项，不是转发给页面的
// WebCommand）。页面自定义不能占用它们，否则菜单派发会落到系统动作上。
// key 是 canonicalSpec 形态（Mac 语义）。
export const RESERVED_MAC_KEYS = Object.freeze(new Map([
  ['mod+q', '退出 Argo'],
  ['mod+h', '隐藏 Argo'],
  ['mod+alt+h', '隐藏其他'],
  ['mod+m', '最小化窗口'],
  ['mod+shift+w', '关闭窗口'],
  ['mod+ctrl+f', '进入全屏幕'],
  ['mod+z', '撤销'],
  ['mod+shift+z', '重做'],
  ['mod+x', '剪切'],
  ['mod+c', '拷贝'],
  ['mod+v', '粘贴'],
  ['mod+a', '全选'],
]));

// 计算整张命令表的有效键冲突。commands: [{id, defaultSpecs}]；overrides 是
// normalizeOverrides 的结果。返回 Map(canon → [命令 id…])，只含多命令占用的
// 键。非 Mac 展开终端别名后比较，与页面 onKeyDown 的实际派发口径一致。
export function findConflicts(commands, overrides, mac) {
  const byKey = new Map();
  for (const c of commands) {
    const specs = effectiveSpecs(c.defaultSpecs || [], overrides.has(c.id) ? overrides.get(c.id) : undefined, mac);
    for (const spec of specs) {
      const canon = canonicalSpec(spec, mac);
      if (!canon) continue;
      if (!byKey.has(canon)) byKey.set(canon, []);
      const list = byKey.get(canon);
      if (!list.includes(c.id)) list.push(c.id);
    }
  }
  const out = new Map();
  for (const [canon, ids] of byKey) if (ids.length > 1) out.set(canon, ids);
  return out;
}

// 一次改派的完整规划：把 targetId 绑到 spec，同时让出现有占用者。
// 返回：
//   {reserved:'macOS 保留用途'}                      Mac 保留键，不允许绑定；
//   {conflicts:[{id,title}], next:新覆盖层 Map}      有命令占着这个键，next 里
//                                                    占用者已让出（移除该键，
//                                                    其他键保留，没有其他键则
//                                                    变 null），等用户确认；
//   {conflicts:[], next}                              空闲键，直接生效。
// titles: Map(id → 标题)，只用于把冲突命令的标题带给 UI。
export function planReassign(commands, overrides, targetId, spec, mac, titles = new Map()) {
  if (mac) {
    const macCanon = canonicalSpec(spec, true);
    if (RESERVED_MAC_KEYS.has(macCanon)) return { reserved: RESERVED_MAC_KEYS.get(macCanon) };
  }
  const targetCanons = new Set(effectiveSpecs([], spec, mac).map((s) => canonicalSpec(s, mac)).filter(Boolean));
  const conflicts = [];
  const next = new Map(overrides);
  for (const c of commands) {
    if (c.id === targetId) continue;
    const current = effectiveSpecs(c.defaultSpecs || [], next.has(c.id) ? next.get(c.id) : undefined, mac);
    let hit = false;
    let firstLeft = null;
    for (const s of current) {
      const sCanons = effectiveSpecs([], s, mac).map((x) => canonicalSpec(x, mac));
      if (sCanons.some((canon) => targetCanons.has(canon))) hit = true;
      else if (firstLeft === null) firstLeft = s;
    }
    if (!hit) continue;
    conflicts.push({ id: c.id, title: titles.get(c.id) || c.id });
    next.set(c.id, firstLeft);
  }
  next.set(targetId, spec);
  return { conflicts, next };
}
