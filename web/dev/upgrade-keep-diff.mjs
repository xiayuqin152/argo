// The state inventory of web/dev/upgrade-keep.mjs and its item-by-item
// comparison. Pure (node-testable): snapshots in, a list of differences out.
//
// Every difference has a severity:
//   loss     something the user had is gone after the upgrade
//   changed  it is still there with another value
//   added    the new version shows/stores something extra (reported, not a failure)
//   equivalent  stored differently, reads back as the same value (reported)
// Only the documented migrations below turn an old value into a new one.
import {
  LAYOUT_LAST_WS, LAYOUT_LAST_WS_SAVED_AT, LAYOUT_SAVED_AT, LAYOUT_WS,
  OTHER_PER_HOST, OTHER_PER_WORKSPACE, parseSlot, storageSlot,
} from '../js/host-storage.js';
import { isHostID, SELF_HOST } from '../js/host-client.js';
import { UI_VERSION, upgradeUi } from '../js/layout-model.js';

const isObj = (v) => v !== null && typeof v === 'object' && !Array.isArray(v);
const show = (v) => (v === undefined ? '（无）' : typeof v === 'string' ? v : JSON.stringify(v));
const parse = (s) => { try { return JSON.parse(s); } catch { return s; } };

// Deep comparison: one entry per leaf that differs. Arrays are positional
// (tab order, pane order and row order are part of the state).
export function deepDiff(a, b, at = '') {
  const out = [];
  if (Array.isArray(a) && Array.isArray(b)) {
    for (let i = 0; i < Math.max(a.length, b.length); i++) {
      if (i >= b.length) out.push({ path: `${at}[${i}]`, severity: 'loss', before: a[i], after: undefined });
      else if (i >= a.length) out.push({ path: `${at}[${i}]`, severity: 'added', before: undefined, after: b[i] });
      else out.push(...deepDiff(a[i], b[i], `${at}[${i}]`));
    }
    return out;
  }
  if (isObj(a) && isObj(b)) {
    for (const k of new Set([...Object.keys(a), ...Object.keys(b)])) {
      const p = at ? `${at}.${k}` : k;
      if (!(k in b)) out.push({ path: p, severity: 'loss', before: a[k], after: undefined });
      else if (!(k in a)) out.push({ path: p, severity: 'added', before: undefined, after: b[k] });
      else out.push(...deepDiff(a[k], b[k], p));
    }
    return out;
  }
  if (JSON.stringify(a) !== JSON.stringify(b)) out.push({ path: at, severity: a === undefined ? 'added' : b === undefined ? 'loss' : 'changed', before: a, after: b });
  return out;
}

// Count of compared leaves, for the report's coverage line.
export function leaves(v) {
  if (Array.isArray(v)) return v.reduce((n, x) => n + leaves(x), 0) || 1;
  if (isObj(v)) return Object.values(v).reduce((n, x) => n + leaves(x), 0) || 1;
  return 1;
}

const pick = (o, keys) => Object.fromEntries(keys.filter((k) => o && k in o).map((k) => [k, o[k]]));
const byId = (list, id = 'id', map = (x) => x) => Object.fromEntries((Array.isArray(list) ? list : []).map((x) => [x[id], map(x)]));

// ---------------------------------------------------------------- loomd
const project = (p) => ({ ...pick(p, ['name', 'path']), roots: (p.roots || []).map((r) => r.path ?? r) });
const workspace = (w) => ({ ...pick(w, ['name', 'projectId', 'focus']), roots: (w.roots || []).map((r) => pick(r, ['path', 'kind', 'git'])) });
const terminal = (t) => ({ ...pick(t, ['ws', 'title', 'pinned', 'cwd', 'alive', 'context']), ...(t.agent ? { agent: pick(t.agent, ['run', 'profile', 'engine']) } : {}) });
const agent = (a) => ({ ...pick(a, ['title', 'state', 'stateText', 'terminal', 'profile', 'engine', 'created', 'leader', 'unread', 'continue']), ...(a.ask ? { ask: a.ask.text ?? a.ask } : {}) });
const tab = (t) => pick(t, ['ws', 'url', 'title', 'owner', 'context', 'takeover', 'order', 'active']);
const checkpoint = (c) => ({ ...pick(c, ['note', 'trigger', 'created']), repos: (c.repos || []).length });
const reviewNote = (n) => ({ ...pick(n, ['path', 'side', 'startLine', 'endLine', 'body', 'status', 'resolved']), replies: (n.replies || n.thread || []).length });
const notesOf = (raw) => (Array.isArray(raw) ? raw : raw?.notes || raw?.threads || []);

export function apiInventory(s) {
  const inv = {
    项目: byId(s.projects, 'id', project),
    工作区: byId(s.workspaces, 'id', workspace),
    终端: byId(s.terminals, 'id', terminal),
    设置: s.settings,
  };
  for (const [ws, x] of Object.entries(s.perWs || {})) {
    inv[`Agent 行 ${ws}`] = byId(x.agents, 'run', agent);
    inv[`浏览器标签 ${ws}`] = { tabs: byId(x.browser?.tabs?.filter((t) => t.ws === ws), 'id', tab), active: x.browser?.active ?? null, current: x.browser?.current ?? null };
    inv[`检查点 ${ws}`] = byId(x.checkpoints, 'id', checkpoint);
    inv[`审阅评论 ${ws}`] = Object.fromEntries(Object.entries(x.notes || {}).map(([repo, raw]) => [repo, byId(notesOf(raw), 'id', reviewNote)]));
    inv[`历史会话 ${ws}`] = byId(x.sessions, 'id', (v) => pick(v, ['title', 'cwd', 'engine', 'created']));
  }
  return inv;
}

// ------------------------------------------------------------------ page
// Documented migration (web/js/state.js, U082): the old single `notify`
// switch becomes both notifyNeedsYou and notifyDone.
export function settingsDiff(before, after, area = '页面设置（生效值）') {
  const out = [];
  for (const [k, v] of Object.entries(before || {})) {
    if (k === 'notify' && !(k in (after || {})) && ('notifyNeedsYou' in after || 'notifyDone' in after)) {
      for (const half of ['notifyNeedsYou', 'notifyDone']) {
        if (after[half] !== (v !== false)) out.push({ area, item: `${half}（由旧 notify 迁移）`, severity: 'changed', before: v, after: after[half] });
      }
      continue;
    }
    for (const d of deepDiff(v, after?.[k], k)) out.push({ area, item: d.path, ...d });
  }
  for (const k of Object.keys(after || {})) {
    if (k in (before || {})) continue;
    if ((k === 'notifyNeedsYou' || k === 'notifyDone') && 'notify' in (before || {})) continue;
    out.push({ area, item: k, severity: 'added', before: undefined, after: after[k] });
  }
  return out;
}

// U133 host-storage.js moves only these legacy keys, to their recorded owner
// or the page's actual host. Compare the old value with the observed new key;
// never strip host IDs from actual records (same workspace IDs may collide).
function scopedKey(key, before, hostID) {
  if (!isHostID(hostID)) return key;
  const layoutOwner = isHostID(before?.['loom.layout.owner']) ? before['loom.layout.owner'] : hostID;
  const metaHost = parse(before?.['loom.pageState.meta'])?.host;
  const stateOwner = isHostID(metaHost) ? metaHost : layoutOwner;
  for (const [prefixes, owner] of [[[LAYOUT_WS, LAYOUT_SAVED_AT], layoutOwner], [OTHER_PER_WORKSPACE, stateOwner]]) {
    for (const prefix of prefixes) {
      if (!key.startsWith(prefix + '.')) continue;
      const id = key.slice(prefix.length + 1);
      if (/^[A-Za-z0-9_-]{1,200}$/.test(id)) return storageSlot(prefix, owner, id);
    }
  }
  if ([LAYOUT_LAST_WS, LAYOUT_LAST_WS_SAVED_AT].includes(key)) return storageSlot(key, layoutOwner);
  if (OTHER_PER_HOST.includes(key)) return storageSlot(key, stateOwner);
  return key;
}

const SAVED_AT = /^loom\.layout\.(savedAt\.|lastWs\.savedAt(?:\.|$))/;
export function storageDiff(before, after, area = '页面 localStorage', hostID = null) {
  const out = [];
  const compared = new Set();
  for (const [k, raw] of Object.entries(before || {})) {
    const target = scopedKey(k, before, hostID);
    // Existing scoped data takes precedence in the migration. A conflicting
    // legacy record still needs a visible difference, not an overwritten key.
    const next = target !== k && target in before ? k : target;
    compared.add(next);
    const item = next === k ? k : `${k} → ${next}`;
    if (!(next in (after || {}))) { out.push({ area, item, severity: 'loss', before: raw, after: undefined }); continue; }
    const moved = () => { if (next !== k) out.push({ area, item, severity: 'equivalent', before: raw, after: after[next], note: '迁移到来源主机的 key，内容逐项相同' }); };
    // A write time is a version stamp, not user data: a later save may move it forward.
    if (SAVED_AT.test(k)) {
      if (!(Number(after[next]) >= Number(raw))) out.push({ area, item, severity: 'changed', before: raw, after: after[next] });
      else moved();
      continue;
    }
    if (k === 'loom.settings') { out.push(...settingsDiff(parse(raw), parse(after[next]), area + ' loom.settings')); continue; }
    const actual = parse(after[next]);
    let expected = parse(raw), upgraded = false;
    // D68's numbered workspace migration changes the representation of the
    // editor. Upgrade the old record only when the observed record explicitly
    // has the new version; still compare every tab, size and setting with it.
    if (k.startsWith(LAYOUT_WS + '.') && isObj(expected) && isObj(actual)
        && (expected.editorState ?? 0) < UI_VERSION && actual.editorState === UI_VERSION) {
      const migration = upgradeUi(expected);
      if (migration?.value) { expected = migration.value; upgraded = true; }
    }
    const diffs = deepDiff(expected, actual);
    for (const d of diffs) out.push({ area, item: d.path ? `${item} › ${d.path}` : item, ...d });
    if (!diffs.length) {
      moved();
      if (upgraded) out.push({ area, item: item + ' › editorState', severity: 'equivalent', before: parse(raw).editorState ?? 0, after: actual.editorState, note: '按 D68 迁移后逐字段相同' });
    }
  }
  for (const k of Object.keys(after || {})) if (!compared.has(k)) out.push({ area, item: k, severity: 'added', before: undefined, after: after[k] });
  return out;
}

// What the user sees. Settings are compared separately (settingsDiff).
const viewOf = (v) => v && {
  工作区: v.ws, 上下文: v.ctx, 侧栏收起: v.sidebarHidden,
  侧栏: byId(v.sidebar, 'id', (r) => pick(r, ['label', 'expanded', 'selected'])),
  终端标签: v.tabs, 窗格: [...(v.panes || [])].sort((a, b) => (a.kind + a.label).localeCompare(b.kind + b.label)), 编辑器标签: v.editorTabs,
};
export function viewDiff(before, after, area) {
  return deepDiff(viewOf(before), viewOf(after)).map((d) => ({ area, item: d.path, ...d }));
}
export function walkDiff(before = [], after = [], area = '逐个上下文打开') {
  const out = [];
  const a = Object.fromEntries(before.map((x) => [`${x.ws} ${x.ctx}`, x.view]));
  const b = Object.fromEntries(after.map((x) => [`${x.ws} ${x.ctx}`, x.view]));
  for (const k of new Set([...Object.keys(a), ...Object.keys(b)])) {
    if (!b[k]) { out.push({ area, item: k, severity: 'loss', before: viewOf(a[k])?.终端标签, after: undefined }); continue; }
    if (!a[k]) { out.push({ area, item: k, severity: 'added', before: undefined, after: viewOf(b[k])?.终端标签 }); continue; }
    const pickView = (v) => ({ 终端标签: viewOf(v).终端标签, 窗格: viewOf(v).窗格, 编辑器标签: viewOf(v).编辑器标签 });
    for (const d of deepDiff(pickView(a[k]), pickView(b[k]))) out.push({ area, item: `${k} › ${d.path}`, ...d });
  }
  return out;
}

// ------------------------------------------------------------------- Mac
const macPerHost = (h) => Object.fromEntries(Object.entries(h || {}).map(([id, x]) => {
  // The bootstrap script embeds the shell's own capability list, which is
  // expected to grow; the record it carries is compared as `layout`.
  const { bootstrapScript, layoutBootstrap, notify, ...rest } = x;
  return [id, rest];
}));
export function macDiff(before, after) {
  const out = [];
  for (const d of deepDiff(byId(before?.hosts, 'id'), byId(after?.hosts, 'id'))) out.push({ area: 'Mac 开发机列表（HostArchive）', item: d.path, ...d });
  for (const d of deepDiff(macPerHost(before?.perHost), macPerHost(after?.perHost))) out.push({ area: 'Mac 每台开发机的存储', item: d.path, ...d });
  for (const k of ['hostsLoadError', 'hostsRecoveryNotice']) if (after?.[k]) out.push({ area: 'Mac 开发机列表（HostArchive）', item: k, severity: 'changed', before: before?.[k] ?? null, after: after[k] });
  return out;
}
// The two Agent notification switches after the upgrade: an old shell value
// wins; without one the shell adopts what the page proposes, which is the old
// page's `notify` migrated.
export function notifyDiff({ oldPage = {}, oldShell = null, proposed = null, adopted = null }) {
  const area = 'Agent 通知开关（Mac 壳）';
  const expect = oldShell?.stored ? { needsYou: oldShell.needsYou, done: oldShell.done }
    : 'notifyNeedsYou' in oldPage ? { needsYou: oldPage.notifyNeedsYou, done: oldPage.notifyDone }
    : { needsYou: oldPage.notify !== false, done: oldPage.notify !== false };
  if (!adopted) return [{ area, item: '新版 LoomKit 没有通知开关存储', severity: 'changed', before: expect, after: null }];
  return deepDiff(expect, adopted).map((d) => ({ area, item: d.path, ...d, note: `页面提议 ${show(proposed)}` }));
}
// Mirror: only the layout records and the last workspace cross origins.
export function mirrorDiff(beforeStorage = {}, mirror) {
  const area = 'Mac 布局镜像（换端口后的新 origin）';
  if (!mirror) return [{ area, item: '未运行', severity: 'changed', before: 'layout', after: undefined }];
  const layoutKeys = (s) => Object.fromEntries(Object.entries(s || {}).filter(([k]) => k.startsWith('loom.ws.') || k === 'loom.lastWs' || k.startsWith('loom.lastWs.')));
  // A workspace record key the copy omits reads back as its default (loadUi
  // is {...defaultUi(), ...saved}; every default is false or null), so a
  // missing false/null is the same layout.
  const hostID = mirror.first?.hostID || mirror.probe?.hostID;
  // The browser page keeps its layout under the `self` host; the Mac shell
  // injects the origin's own host id, so the same records land on that slot.
  const onMirrorHost = (key) => {
    for (const prefix of [LAYOUT_WS, LAYOUT_SAVED_AT]) {
      const slot = parseSlot(key, prefix);
      if (slot?.hostID === SELF_HOST) return storageSlot(prefix, hostID, slot.id);
    }
    for (const prefix of [LAYOUT_LAST_WS, LAYOUT_LAST_WS_SAVED_AT]) {
      if (key === storageSlot(prefix, SELF_HOST)) return storageSlot(prefix, hostID);
    }
    return key;
  };
  const before = isHostID(hostID) && hostID !== SELF_HOST
    ? Object.fromEntries(Object.entries(layoutKeys(beforeStorage)).map(([k, v]) => [onMirrorHost(k), v]))
    : layoutKeys(beforeStorage);
  return storageDiff(before, layoutKeys(mirror.storage), area, hostID).map((d) => (
    d.severity === 'loss' && (d.before === false || d.before === null) && !d.path?.includes('.') && d.item.startsWith('loom.ws.') && d.item.includes(' › ')
      ? { ...d, severity: 'equivalent', note: '副本省略默认值，读回同值' }
      : d));
}

// The page half of the inventory, for both the upgrade and the baseline.
function pageDiffs(before, after, prefix = '') {
  return [
    ...storageDiff(before.storage, after.storage, prefix + '页面 localStorage', after.first.hostID),
    ...settingsDiff(before.first.settings, after.first.settings, prefix + '页面设置（生效值）'),
    ...viewDiff(before.first, after.first, prefix + '首屏（重新加载后）'),
  ];
}
export const BASELINE = '基线（旧版自身重新加载）› ';

export function diffState({ before, after, baseline, macBefore, macAfter, notify, mirror }) {
  const out = [];
  const a = apiInventory(before.api), b = apiInventory(after.api);
  for (const area of new Set([...Object.keys(a), ...Object.keys(b)])) {
    for (const d of deepDiff(a[area], b[area])) out.push({ area: `Argo ${area}`, item: d.path, ...d });
  }
  const pageOut = pageDiffs(before.page, after.page);
  // What the old version itself does not keep over a plain reload is not
  // caused by the upgrade; it is listed apart and marked on the upgrade rows.
  const base = baseline ? pageDiffs(before.page, baseline.page, BASELINE) : [];
  const inBase = new Set(base.map((d) => d.area.slice(BASELINE.length) + '\u0000' + d.item));
  for (const d of pageOut) if (inBase.has(d.area + '\u0000' + d.item)) d.note = '旧版重新加载也如此';
  out.push(...pageOut, ...base);
  out.push(...walkDiff(before.page.walk, after.page.walk));
  if (macBefore || macAfter) out.push(...macDiff(macBefore, macAfter));
  if (notify) out.push(...notifyDiff(notify));
  if (mirror) {
    out.push(...mirrorDiff(before.page.storage, mirror));
    out.push(...viewDiff(before.page.first, mirror.first, 'Mac 布局镜像首屏').filter((d) => !d.item.startsWith('侧栏')));
  }
  return out;
}

export function coverage({ before, macBefore }) {
  const inv = apiInventory(before.api);
  return {
    loomd: leaves(inv), localStorage: Object.keys(before.page.storage).length,
    首屏: leaves(viewOf(before.page.first)), 上下文: before.page.walk.length, Mac: macBefore ? leaves(macBefore) : 0,
  };
}

const esc = (s) => show(s).replaceAll('|', '\\|').replaceAll('\n', ' ').slice(0, 300);
export const failing = (d) => (d.severity === 'loss' || d.severity === 'changed') && !d.area.startsWith(BASELINE);
export function renderDiff(diffs, { old, new: next } = {}) {
  const fail = diffs.filter(failing);
  const base = diffs.filter((d) => d.area.startsWith(BASELINE) && d.severity !== 'added');
  const added = diffs.filter((d) => d.severity === 'added' || d.severity === 'equivalent');
  const lines = [
    `# 升级前后状态比对：${old?.version || ''} ${old?.commit || ''} → ${next?.version || ''} ${next?.commit || ''}`,
    '',
    fail.length ? `**${fail.length} 处丢失/变化**，${added.length} 处新增。` : `**无丢失、无变化**，${added.length} 处新增。`,
    '',
  ];
  const table = (rows) => ['| 区域 | 项目 | 升级前 | 升级后 | 判定 |', '|---|---|---|---|---|',
    ...rows.map((d) => `| ${esc(d.area)} | ${esc(d.item)} | ${esc(d.before)} | ${esc(d.after)} | ${{ loss: '丢失', changed: '变化', added: '新增', equivalent: '等同' }[d.severity] || d.severity}${d.note ? '（' + esc(d.note) + '）' : ''} |`)];
  if (fail.length) lines.push('## 丢失/变化', '', ...table(fail), '');
  if (base.length) lines.push('## 基线：旧版自身重新加载就保不住的（不计入升级失败）', '', ...table(base), '');
  if (added.length) lines.push('## 新增与等同（不计失败）', '', ...table(added), '');
  return lines.join('\n') + '\n';
}
