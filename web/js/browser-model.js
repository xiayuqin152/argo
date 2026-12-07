// Pure presentation rules for the local-host browser catalog. Server owns tab identity and scope.
import { whenText } from './time-text.js';
import { mention } from './drop-format.js';
export const ACTIVE_MS = 15000;
export const SEARCH_URL = 'https://www.google.com/search?q=';

const SCHEME = /^([a-z][\w+.-]*):(?!\d)/i; // "host:8080" is not a scheme
const LOCALISH = /^(localhost|127(?:\.\d{1,3}){3}|0\.0\.0\.0|\[::1\]|10(?:\.\d{1,3}){3}|192\.168(?:\.\d{1,3}){2}|172\.(?:1[6-9]|2\d|3[01])(?:\.\d{1,3}){2}|[\w-]+\.local)(?::\d+)?(?:[/?#]|$)/i;
const HOSTISH = /^(?:[\w-]+\.)+(?:[a-z]{2,}|xn--[a-z0-9-]+)(?::\d+)?(?:[/?#]|$)|^(?:\d{1,3}\.){3}\d{1,3}(?::\d+)?(?:[/?#]|$)|^[\w-]+:\d+(?:[/?#]|$)/i;

// WHATWG canonicalizes IDN, full-width and numeric hosts before the same
// domain/port rules. Bare userinfo is search text, not navigation authority.
// The caller keeps the original text, preserving path escapes and port spelling.
function normalizedBareHost(s) {
  const split = s.search(/[/?#]/);
  const authority = split < 0 ? s : s.slice(0, split);
  if (!authority || /[@\\]/.test(authority)) return null;
  try {
    const u = new URL('https://' + s);
    if (!u.host || u.username || u.password) return null;
    // URL.host omits the default port; retain the explicit authority port for
    // single-label host:port classification while URL validates its value.
    const explicitPort = /:\d+$/.exec(authority)?.[0] || '';
    return u.hostname + explicitPort + (split < 0 ? '' : s.slice(split));
  } catch {
    return null;
  }
}

export const isWebUrl = (u) => typeof u === 'string' && /^https?:\/\/[^\s]+$/i.test(u);

// CSS-pixel rectangles {x, y, width, height}. Touching edges do not overlap:
// a popup that ends exactly where the pane begins must not move the pane.
export function rectsOverlap(a, b) {
  return !!a && !!b &&
    a.width > 0 && a.height > 0 && b.width > 0 && b.height > 0 &&
    a.x < b.x + b.width && a.x + a.width > b.x &&
    a.y < b.y + b.height && a.y + a.height > b.y;
}

// Address bar text → the URL to load, or null for nothing to do.
// http(s) as typed; local / private hosts get http://, other hosts https://;
// anything else (words, spaces) becomes a search. Other schemes are refused.
export function normalizeUrl(input) {
  const s = String(input ?? '').trim();
  if (!s) return null;
  if (/\s/.test(s)) return SEARCH_URL + encodeURIComponent(s);
  const sch = s.match(SCHEME);
  if (sch && /^https?$/i.test(sch[1]) && /^[a-z]+:\/\//i.test(s)) return isWebUrl(s) ? s : null;
  if (sch) return null; // javascript:, file:, data:, about: …
  if (LOCALISH.test(s)) return 'http://' + s;
  if (HOSTISH.test(s)) return 'https://' + s;
  const normalized = normalizedBareHost(s);
  if (normalized) {
    if (LOCALISH.test(normalized)) return 'http://' + s;
    if (HOSTISH.test(normalized)) return 'https://' + s;
  }
  return SEARCH_URL + encodeURIComponent(s);
}

// Text shown in the address bar for a tab URL.
export const displayUrl = (u) => (typeof u === 'string' && u !== 'about:blank' ? u : '');

// "agent:<run>" → run; anything else → null (a user tab)
export function ownerRun(owner) {
  return typeof owner === 'string' && owner.startsWith('agent:') && owner.length > 6 ? owner.slice(6) : null;
}

// "terminal:<id>" → terminal id; anything else → null
export function ownerTerminal(owner) {
  return typeof owner === 'string' && owner.startsWith('terminal:') && owner.length > 9 ? owner.slice(9) : null;
}

// "session:<key>" → external session key; anything else → null
export function ownerSession(owner) {
  return typeof owner === 'string' && owner.startsWith('session:') && owner.length > 8 ? owner.slice(8) : null;
}

// "<ws>/run/<id>" | "<ws>/terminal/<id>" | "<ws>/session/<key>" → { kind, id } | null
export function sessionOwner(session) {
  if (typeof session !== 'string' || !session) return null;
  const match = session.match(/\/(run|terminal|session)\/([^/]+)$/);
  return match ? { kind: match[1], id: match[2] } : null;
}

// Keep only well-formed tabs from the scoped server directory (ids must be unique strings).
export function sanitizeTabs(list, ws) {
  if (!Array.isArray(list)) return [];
  const seen = new Set();
  const out = [];
  for (const t of list) {
    if (!t || (ws && t.ws !== ws) || typeof t.id !== 'string' || !t.id || seen.has(t.id)) continue;
    seen.add(t.id);
    out.push({
      id: t.id, ws: t.ws, order: t.order, active: !!t.active, url: typeof t.url === 'string' ? t.url : '', title: typeof t.title === 'string' ? t.title : '',
      name: typeof t.name === 'string' ? t.name : '', context: typeof t.context === 'string' ? t.context : '',
      group: typeof t.group === 'string' ? t.group : '',
      loading: !!t.loading, canGoBack: !!t.canGoBack, canGoForward: !!t.canGoForward,
      owner: typeof t.owner === 'string' ? t.owner : 'user',
      favicon: typeof t.favicon === 'string' && /^data:image\/(png|x-icon|vnd\.microsoft\.icon|gif|jpeg|webp|svg\+xml)[;,]/.test(t.favicon) ? t.favicon : null, // CSP img-src 'self' data:
      takeover: !!t.takeover,
      agentWaiting: !!t.takeover && !!t.agentWaiting, // UD-04: an Agent write was refused while the user holds the tab
      // The Agent runs the user handed this page to (quote / element pick); the
      // hand-off follows the tab across navigation and can be revoked.
      grantedRuns: Array.isArray(t.grantedRuns) ? t.grantedRuns.filter((r) => typeof r === 'string' && r) : [],
    });
  }
  return out;
}

// {mine: [tab], agents: [{run, tabs}]} in push order; agents ordered by first appearance.
export function groupTabs(tabs) {
  const mine = [];
  const byRun = new Map();
  for (const t of tabs) {
    const run = ownerRun(t.owner);
    if (!run) { mine.push(t); continue; }
    if (!byRun.has(run)) byRun.set(run, []);
    byRun.get(run).push(t);
  }
  return { mine, agents: [...byRun].map(([run, list]) => ({ run, tabs: list })) };
}

export function tabLabel(t) {
  if (!t) return '新标签页';
  if (t.name) return t.name;
  if (t.title) return t.title;
  const u = displayUrl(t.url);
  if (!u) return '新标签页';
  try { const x = new URL(u); return x.host + (x.pathname === '/' ? '' : x.pathname); } catch { return u; }
}

// A pane only displays pages in its own top-level browser tab.
export const paneTabs = (tabs, group) => group ? tabs.filter((t) => t.group === group) : tabs;
export const groupLabel = (group, tab, draft = '') => group?.name || (!group && draft) || (tab ? tabLabel(tab) : '浏览器');

export function sanitizeGroups(list, ws) {
  if (!Array.isArray(list)) return [];
  const ids = new Set();
  return list.filter((g) => g && typeof g.id === 'string' && g.id && g.ws === ws && !ids.has(g.id) && ids.add(g.id))
    .map((g) => ({ id: g.id, ws, session: typeof g.session === 'string' ? g.session : '', terminal: typeof g.terminal === 'string' ? g.terminal : '',
      name: typeof g.name === 'string' ? g.name : '', current: typeof g.current === 'string' ? g.current : '' }));
}

// Snapshot the sanitized directory without serializing base64 favicons: metadata
// is stringified immutably (so in-place takeover/rename mutations cannot alias it),
// while immutable favicon strings are compared by reference/value equality.
export function tabsSnapshot(tabs, groups, ev) {
  const favicons = new Array(tabs.length);
  const metaTabs = new Array(tabs.length);
  for (let i = 0; i < tabs.length; i++) {
    const t = tabs[i];
    favicons[i] = t.favicon ?? null;
    metaTabs[i] = { ...t, favicon: null };
  }
  const meta = JSON.stringify([
    metaTabs,
    groups,
    ev?.active ?? null,
    Number.isSafeInteger(ev?.revision) ? ev.revision : null,
    ev?.host ?? null,
  ]);
  return { meta, favicons };
}
export function sameTabsSnapshot(a, b) {
  if (!a || !b || a.meta !== b.meta) return false;
  if (a.favicons.length !== b.favicons.length) return false;
  for (let i = 0; i < a.favicons.length; i++) {
    if (a.favicons[i] !== b.favicons[i]) return false;
  }
  return true;
}

// Terminal http(s) link click → 'loom' (Argo browser tab) | 'external' (system browser) | null.
// Mac: Cmd+click → primary, Shift+Cmd+click → alternate. Other platforms:
// Ctrl / Shift+Ctrl. `swap` exchanges primary/alternate without changing the
// default (swap=false: Argo primary, system alternate). The menu's system row
// never uses this helper; it always opens externally.
export function linkAction({ meta = false, ctrl = false, shift = false } = {}, { mac = false, swap = false } = {}) {
  const mod = mac ? meta : ctrl;
  if (!mod) return null;
  const alternate = shift;
  const external = swap ? !alternate : alternate;
  return external ? 'external' : 'loom';
}

// Which tab a pane should show after a push: keep its own if still there, else
// a neighbour of the same owner, else null (start page).
export function nextTabFor(current, prevTabs, tabs) {
  if (!current) return null;
  const nextIds = new Set(tabs.map((t) => t.id));
  if (nextIds.has(current)) return current;
  const idx = prevTabs.findIndex((t) => t.id === current);
  if (idx < 0) return null;
  const owner = ownerRun(prevTabs[idx].owner) || '';
  for (let i = idx + 1; i < prevTabs.length; i++) {
    const c = prevTabs[i];
    if ((ownerRun(c.owner) || '') === owner && nextIds.has(c.id)) return c.id;
  }
  for (let i = idx - 1; i >= 0; i--) {
    const c = prevTabs[i];
    if ((ownerRun(c.owner) || '') === owner && nextIds.has(c.id)) return c.id;
  }
  return null;
}

// Receipt time of a browserActivity message (the dev machine's clock may differ
// from the Mac's, so "is active" is measured from when the page got it).
export function activityFrom(msg, now = Date.now()) {
  if (!msg || msg.type !== 'browserActivity' || !(msg.run || msg.terminal || msg.session)) return null;
  return { run: msg.run || '', terminal: msg.terminal || '', session: msg.session || '', group: msg.group || '', tab: typeof msg.tab === 'string' && msg.tab ? msg.tab : null, op: typeof msg.op === 'string' ? msg.op : '', at: msg.at ?? null, claim: typeof msg.claim === 'string' ? msg.claim : '', seen: now };
}
export const isActive = (act, now = Date.now(), ms = ACTIVE_MS) => !!act && now - act.seen < ms;

// Minimum interval between passive Agent-driven tab switches in the same
// browser pane so parallel multi-tab tool calls do not strobe/flash the view.
export const ACTIVITY_FOLLOW_COOLDOWN_MS = 3000;

// Whether an incoming browserActivity event for `targetTab` should switch a
// browser pane away from `currentTab`. Never hijacks a tab the user explicitly
// picked, owns, took over, or is actively interacting with.
export function shouldFollowActivity({
  currentTab = null,
  targetTab = null,
  userLocked = false,
  interactive = false,
  lastSwitchAt = 0,
  now = Date.now(),
  cooldown = ACTIVITY_FOLLOW_COOLDOWN_MS,
} = {}) {
  if (!targetTab || targetTab === currentTab?.id) return false;
  if (userLocked || interactive) return false;
  if (currentTab?.takeover) return false;
  if (currentTab && !ownerRun(currentTab.owner) && !ownerTerminal(currentTab.owner) && !ownerSession(currentTab.owner)) return false;
  if (currentTab && lastSwitchAt > 0 && now - lastSwitchAt < cooldown) return false;
  return true;
}

export function agentTabCount(tabs, run) {
  if (!run || !Array.isArray(tabs)) return 0;
  let count = 0;
  for (const t of tabs) if (ownerRun(t?.owner) === run) count++;
  return count;
}

export function terminalTabCount(tabs, terminal, groups = []) {
  if (!terminal || !Array.isArray(tabs)) return 0;
  const termGroups = new Set();
  for (const g of Array.isArray(groups) ? groups : []) {
    if (!g || typeof g.id !== 'string' || !g.id) continue;
    const so = sessionOwner(g.session);
    if (g.terminal === terminal || (so?.kind === 'terminal' && so.id === terminal)) termGroups.add(g.id);
  }
  let count = 0;
  for (const t of tabs) {
    if (!t) continue;
    if (ownerTerminal(t.owner) === terminal || (t.group && termGroups.has(t.group))) count++;
  }
  return count;
}

// Terminal-header and sidebar badge for an Agent's browser state:
//   ask    — Agent is waiting for the user in a browser tab (highest priority)
//   busy   — Agent is actively running browser commands right now
//   hidden — Agent still has open background tabs while its pane is collapsed
export function agentBadgeModel({ ask = null, busy = false, tabCount = 0, paneOpen = false } = {}) {
  if (ask) {
    return {
      kind: 'ask',
      tab: ask.tab,
      label: '等你',
      terminalLabel: '等你在浏览器里操作',
      title: '打开它在等你操作的标签',
    };
  }
  if (busy) {
    return {
      kind: 'busy',
      label: '浏览器',
      terminalLabel: '正在用浏览器',
      title: '点击打开它正在用的标签',
    };
  }
  if (tabCount > 0 && !paneOpen) {
    return {
      kind: 'hidden',
      label: tabCount > 1 ? `浏览器 · ${tabCount}` : '浏览器',
      terminalLabel: tabCount > 1 ? `展开浏览器 (${tabCount})` : '展开浏览器',
      title: '浏览器已收起（网页在后台继续供 Agent 使用），点击重新展开',
    };
  }
  return null;
}

// ---- element pick (toolbar 选取元素, api.md 2026-11-02) ----
// The draft gets the compact @page: reference and the uploaded files; the
// details (selector, ways to act on it, styles, scrubbed HTML) are a Markdown
// file the Agent reads when it needs them.
export function pickDetails(sel, { shot = '' } = {}) {
  const tick = (s) => '`' + String(s).replace(/`/g, "'") + '`';
  const lines = ['# 网页元素（用户在 Argo 浏览器里选取）', '', `- 引用：${sel.pageRef}`, `- 页面：${sel.title ? sel.title + '  ' : ''}${sel.url}`];
  if (sel.frameURL) lines.push(`- 所在 iframe：${sel.frameURL}`);
  lines.push(`- CSS 选择器：${tick(sel.selector)}${sel.shadow ? '（在 shadow DOM 内，从 shadow root 起算）' : ''}`);
  if (sel.role) lines.push(`- 角色：${sel.role}${sel.name ? `「${sel.name}」` : ''}`);
  if (sel.ref) lines.push(`- 直接操作：${tick(`argo browser --tab ${sel.tab} click @${sel.ref}`)}（MCP：browser_click ref=${sel.ref} tab=${sel.tab}；页面刷新或跳转后 ref 失效）`);
  if (sel.role && sel.name) lines.push(`- 重新定位：${tick(`argo browser --tab ${sel.tab} find --role ${sel.role} --name ${JSON.stringify(sel.name)}`)}`);
  if (Array.isArray(sel.rect) && sel.rect.length === 4) lines.push(`- 位置：视口内 x=${sel.rect[0]} y=${sel.rect[1]}，${sel.rect[2]}×${sel.rect[3]}（CSS 像素）`);
  if (shot) lines.push(`- 截图：${shot}`);
  else if (sel.screenshotError) lines.push(`- 截图：${sel.screenshotError}`);
  if (sel.styles?.length) lines.push('', '## 计算样式', '', ...sel.styles.map(([k, v]) => `- ${k}: ${v}`));
  // FT42-03: the table's numbers in full, not only what the 4 KB HTML and the screenshot show.
  if (typeof sel.table?.tsv === 'string' && sel.table.tsv) {
    const t = sel.table;
    const fence = '`'.repeat(Math.max(3, ...[...t.tsv.matchAll(/`+/g)].map((m) => m[0].length + 1)));
    lines.push('', '## 表格内容（TSV）', '', t.rows > t.kept ? `共 ${t.rows} 行，只取前 ${t.kept} 行${t.header ? '（另有表头）' : ''}。` : `共 ${t.rows} 行${t.header ? '，第一行是表头' : ''}。`,
      '', fence + 'tsv', t.tsv, fence);
  }
  if (sel.html) {
    const fence = '`'.repeat(Math.max(3, ...[...sel.html.matchAll(/`+/g)].map((m) => m[0].length + 1)));
    lines.push('', '## HTML（已脱敏，最多 4 KB）', '', fence + 'html', sel.html, fence);
  }
  return lines.join('\n') + '\n';
}
export const pickDraft = (sel, paths = []) => [sel.pageRef, ...paths.map(mention)].join(' ') + ' ';

// ---- page zoom (toolbar pill, U148 / D42) ----
// The shell fits a page to its pane and tells the page each tab's zoom
// ({level, mode: 'adaptive' | 'manual'}); the page shows what the shell decided.
const isActualZoom = (level) => Math.abs(level - 1) < 0.005;
export const zoomLabel = (level) => `${Math.round(level * 100)}%`;

// The state to keep for a shell `zoom` event, or null for one that is not a zoom.
export function zoomState(ev) {
  const level = Number(ev?.level);
  if (!Number.isFinite(level) || level <= 0) return null;
  return { level, mode: ev.mode === 'manual' ? 'manual' : 'adaptive' };
}

// The pill's text and tooltip for a tab's zoom state; a tab at the plain 100% of adaptive mode
// has none. A level the user chose keeps its pill at 100%: it is how they find their way back.
export function zoomPill(z) {
  if (!z || (z.mode !== 'manual' && isActualZoom(z.level))) return null;
  const text = zoomLabel(z.level);
  return { text, manual: z.mode === 'manual', title: z.mode === 'manual' ? `网页缩放 ${text}（手动，这个网站记住了）` : `网页缩放 ${text}（自动适应窗格宽度）` };
}

// The pill's menu: back to adaptive, plain 100%, and one step either way. `keys` are the shortcut labels.
export function zoomMenu(z, keys = {}) {
  const manual = z?.mode === 'manual';
  return [
    { header: `网页缩放 ${zoomLabel(z?.level ?? 1)}` },
    { action: 'adaptive', label: '自适应', checked: !manual, key: keys.adaptive },
    { action: 'actual', label: '100%', checked: manual && isActualZoom(z.level) },
    '-',
    { action: 'in', label: '放大', key: keys.in },
    { action: 'out', label: '缩小', key: keys.out },
  ];
}

// An Agent terminal and the browser it opened share the room 40 : 60: a desktop page needs width
// the terminal does not (a split the user makes or drags is theirs and keeps its own ratio).
export const AUTO_SPLIT_SHARE = 0.6;

// ---- Agent action cues (B-04) and browser ask-user (B-01) ----
// The pane's top bar names what the Agent is doing: loomd's browserActivity
// gives the op, the shell's `action` event adds the element's (redacted) name.
const ACTION_VERBS = {
  click: '点击', hover: '指向', fill: '填写', select: '选择', type: '输入', press: '按键', scroll: '滚动',
  screenshot: '截图', pdf: '导出 PDF', upload: '上传文件', drag: '拖动', goto: '打开网页', open: '打开网页',
  back: '后退', forward: '前进', reload: '刷新', snapshot: '读取页面', find: '查找元素', wait: '等待页面',
  eval: '运行脚本', dialog: '处理对话框', console: '读取控制台', network: '读取网络请求', use: '切换页面',
};
export function actionText(op, target = '') {
  const verb = ACTION_VERBS[op] || '操作';
  const name = typeof target === 'string' ? target.trim() : '';
  return name ? `正在${verb}：${name}` : `正在${verb}`;
}
// The shell's action event for a tab, or null for one that is not.
export function actionFrom(ev, now = Date.now()) {
  if (!ev || ev.type !== 'action' || typeof ev.tab !== 'string' || !ev.tab || typeof ev.op !== 'string') return null;
  return { tab: ev.tab, op: ev.op, target: typeof ev.target === 'string' ? ev.target.slice(0, 40) : '', seen: now };
}
// The live action's text: the element name only when the shell's cue is about
// the same op loomd reported and arrived after it.
export function liveActionText(act, cue, now = Date.now()) {
  const named = cue && cue.op === act.op && cue.seen >= act.seen - 1000 && now - cue.seen < ACTIVE_MS;
  return actionText(act.op, named ? cue.target : '');
}
// Rapid actions must not make the bar flicker: a text stays at least `hold` ms
// before the next replaces it. Returns what to show now and how long until
// `want` may be shown (0 when it already is).
export const ACTION_HOLD_MS = 600;
export function holdText(shown, want, now, hold = ACTION_HOLD_MS) {
  if (!shown || shown.text === want) return { shown: shown?.text === want ? shown : { text: want, at: now }, wait: 0 };
  const left = hold - (now - shown.at);
  return left > 0 ? { shown, wait: left } : { shown: { text: want, at: now }, wait: 0 };
}
// ask-user is the Agent waiting for the user, not using the browser (B-01).
export const busyActivity = (act, now = Date.now()) => isActive(act, now) && act.op !== 'ask-user';
// The browser ask-user an Agent card is waiting on ({tab, text, questionID}), or null.
export function browserAsk(agent) {
  const ask = agent?.state === 'waiting' ? agent.ask : null;
  return ask && ask.kind === 'browser' && typeof ask.tab === 'string' && ask.tab ? ask : null;
}

// `ask-user --point`: what the pane shows for the control the Agent named. The
// shell reports it with the request; no point, or a state this page does not
// know, adds nothing to the bar.
const POINT_TEXT = {
  shown: '要操作的控件已用橙色框标出。',
  offscreen: '要操作的控件在当前可见区域之外，滚动页面可以找到。',
  gone: '标出的控件已不在页面上。',
};
export const assistPointText = (point) => (Object.hasOwn(POINT_TEXT, point) ? POINT_TEXT[point] : '');

// ---- toolbar at a pane's width (UN-L:browser_agent) ----
// What the address row shows at `width` px. Below 460 px (raised when single-tab
// compact actions or the Agent history pill occupy the row) the grant button uses
// its short label in every pane (its title keeps the full wording) and never
// shrinks below that text; lower-priority buttons go first so it, the collapse
// and close buttons, and a usable address field always fit.
export const NARROW_BAR = 460;
// `problems` is the FT119-01 item's mode: a count stays at every width, the
// 「记录报错」 offer goes in a narrow pane.
export function toolbarPlan({ width, single = false, native = true, recording = false, history = false, grant = 'none', problems = null }) {
  const narrowAt = NARROW_BAR + (single ? 64 : 0) + (history ? 88 : 0);
  const narrow = width < narrowAt;
  const crowded = narrow && (history || single);
  const control = grant === 'mine' ? (narrow ? '停止' : '停止 Agent')
    : grant === 'other' ? (narrow ? '已授权' : '已授权其他工作区')
      : (narrow ? '允许' : '允许 Agent');
  const navGone = width < (history ? 340 : 300) + (single ? 64 : 0);
  return {
    narrow,
    control,
    hidden: {
      inspectBtn: !native || recording || narrow,
      pickBtn: !native || recording || crowded,
      pickMenuBtn: !native || recording || crowded, // FT42-02: goes with 选取元素
      recordBtn: !native || (crowded && !recording),
      backBtn: navGone,
      fwdBtn: navGone,
      extBtn: recording || narrow,
      controlBtn: !native || (recording && narrow),
      problemsBtn: !native || !problems || recording || (problems === 'record' && narrow),
      demoLibBtn: !native || recording || crowded,
    },
  };
}

// B-11: the toast after the shell reloaded a crashed page.
export function crashText(ev, tab) {
  const message = typeof ev?.message === 'string' && ev.message ? ev.message : '网页进程已崩溃，已重新加载';
  return tab ? `${tabLabel(tab)}：${message}` : message;
}

// ---- sleeping tabs (FT65-02) ----
// The shell's `sleeping` event: the ids of this workspace's tabs whose page was
// released after 30 minutes out of sight; null when malformed.
export function sleepingFrom(ev) {
  if (typeof ev?.ws !== 'string' || !Array.isArray(ev.tabs)) return null;
  return new Set(ev.tabs.filter((id) => typeof id === 'string' && id));
}
export const SLEEP_HINT = '已休眠，再次打开会重新加载';

// ---- download rows (B-07, B-08, FT42-01) ----
// What the pane's download bar shows: this workspace's newest downloads (not
// only the current tab's), at most `limit`, each with the actions its state
// allows. The shell owns the files; the page only names them by id.
export const DOWNLOAD_ROWS = 5;
export const TRANSFER_LIMIT = 200 * 1024 * 1024;

// The first frame after a browser subscription carries this workspace's
// records that outlived a restart, so the bar shows them before any new
// download arrives. Ids stay the shell's ids for live rows and the persisted
// sequence for restarted ones; a row the server cannot vouch for is dropped
// instead of rendering a half record.
export function downloadSnapshot(list) {
  const rows = [];
  for (const d of Array.isArray(list) ? list : []) {
    if (!d || typeof d.id !== 'string' || !d.id || typeof d.name !== 'string' || !d.name) continue;
    const state = ['inProgress', 'completed', 'failed', 'canceled'].includes(d.state) ? d.state : null;
    if (!state) continue;
    const row = { id: d.id, name: d.name, state, agent: d.agent === true };
    for (const k of ['tab', 'run', 'error', 'path', 'at']) if (typeof d[k] === 'string' && d[k]) row[k] = d[k];
    for (const k of ['size', 'receivedBytes', 'totalBytes']) if (Number.isFinite(d[k]) && d[k] >= 0) row[k] = d[k];
    rows.push(row);
  }
  return rows;
}

export function downloadRows(list, ws, { limit = DOWNLOAD_ROWS, hidden = new Set() } = {}) {
  const rows = list.filter((m) => m.ws === ws && !hidden.has(m.id)).slice(-limit).reverse();
  return rows.map((m) => {
    const done = m.state === 'completed';
    const state = done ? (m.agent ? '已存到远程' : '已下载') : m.state === 'canceled' ? '已取消'
      : m.state === 'failed' ? `失败（${m.error || '原因未知'}）` : (m.totalBytes ? Math.round(100 * m.receivedBytes / m.totalBytes) + '%' : '下载中');
    const actions = [];
    if (m.state === 'inProgress') actions.push({ action: 'cancel', label: '取消' });
    if (done && !m.agent) {
      const big = (m.totalBytes || m.receivedBytes || 0) > TRANSFER_LIMIT;
      const why = big ? '超过 200 MiB，不能传到远程' : '';
      actions.push({ action: 'reveal', label: '在 Finder 中显示' }, { action: 'open', label: '打开' },
        { action: 'agent', label: '发给 Agent', disabled: big, title: why || '上传到远程，把 @路径 放进 Agent 的输入框（不发送）' },
        { action: 'path', label: '上传到远程', disabled: big, title: why || '上传到当前项目主机的上传目录，并复制它的路径' });
    }
    if (m.state !== 'inProgress') actions.push({ action: 'clear', label: '✕', title: '从列表里清除（不删除文件）' });
    return { id: m.id, text: `${m.agent ? 'Agent 下载 ' : ''}${m.name}：${state}`, actions };
  });
}

// FT46-02: the shell's closedTabs event, newest first; malformed entries dropped.
export function closedTabsFrom(ev) {
  const list = Array.isArray(ev?.tabs) ? ev.tabs : [];
  return list.filter((c) => c && typeof c.key === 'string' && isWebUrl(c.url))
    .map((c) => ({ key: c.key, url: c.url, title: typeof c.title === 'string' ? c.title : '', closedAt: typeof c.closedAt === 'string' ? c.closedAt : '' }));
}
export function closedAgo(at, now = Date.now()) {
  const t = Date.parse(at);
  if (!Number.isFinite(t)) return '';
  const min = Math.max(0, Math.round((now - t) / 60000));
  return min < 1 ? '刚刚' : min < 60 ? `${min} 分钟前` : `${Math.round(min / 60)} 小时前`;
}

// ---- 「从远程选择…」 in a page's file chooser (B-12) ----
// The picked dev-machine files the shell stages for the page: at most 10, each
// at most 50 MiB (the Agent upload limits), one unless the page allows several.
export const REMOTE_PICK_FILES = 10;
export const REMOTE_PICK_BYTES = 50 * 1024 * 1024;
export function remotePickToggle(chosen, entry, { multiple = false } = {}) {
  if (!entry || entry.dir) return { chosen, error: '' };
  if (chosen.some((c) => c.path === entry.path)) return { chosen: chosen.filter((c) => c.path !== entry.path), error: '' };
  if (entry.size > REMOTE_PICK_BYTES) return { chosen, error: `${entry.name} 超过 50 MiB，不能用于网页上传` };
  const pick = { path: entry.path, name: entry.name, size: entry.size || 0 };
  if (!multiple) return { chosen: [pick], error: '' };
  if (chosen.length >= REMOTE_PICK_FILES) return { chosen, error: `一次最多 ${REMOTE_PICK_FILES} 个文件` };
  return { chosen: [...chosen, pick], error: '' };
}

// FT61-05: the tab that takes the keyboard after `closed` goes: its right
// neighbour, else its left one, else none (the address bar takes it).
export function neighbourAfterClose(ids, closed) {
  const i = ids.indexOf(closed);
  if (i < 0) return null;
  return ids[i + 1] ?? ids[i - 1] ?? null;
}

// ---- page errors for the user (FT119-01) ----
// The toolbar item for a tab: 「记录报错」 while the shell records nothing for
// it, the count of this document's console errors and failed requests once
// there are any, else nothing.
export function problemsButton(state, { available = true } = {}) {
  if (!available) return null;
  if (!state?.recording) return { mode: 'record', label: '记录报错', title: '只为这个标签记录报错和失败的请求，关闭标签即停；刷新页面以重现' };
  const errors = Number(state.errors) || 0, failed = Number(state.failed) || 0;
  if (errors + failed <= 0) return null;
  const parts = [errors && `${errors} 个错误`, failed && `${failed} 个失败的请求`].filter(Boolean).join('、');
  return { mode: 'list', label: `⚠ ${errors + failed}`, title: `这个网页有 ${parts}；点开查看，可发给 Agent` };
}

// One list row: what the user reads, and the lines an Agent gets.
export function problemLines(e, clock = (at) => whenText(at, new Date(), { seconds: true })) {
  const when = e.at ? `[${clock(e.at)}] ` : '';
  const frame = e.frameURL ? `（框架 ${e.frameURL}）` : '';
  if (e.kind === 'network') {
    const outcome = e.status ? `→ ${e.status}` : `→ 失败${e.error ? `（${e.error}）` : ''}`;
    const took = Number.isFinite(e.duration) ? ` · ${e.duration} ms` : '';
    // FT119-02: what a local or project host answered, under the line like a stack.
    const body = typeof e.body === 'string' && e.body ? `响应：${e.body}` : '';
    return { head: `${when}请求失败 ${e.method} ${e.url} ${outcome}${took}${frame}`, stack: body };
  }
  return { head: `${when}错误 ${e.text}${frame}`, stack: typeof e.stack === 'string' ? e.stack : '' };
}

// The text that goes into an Agent's input box: one fenced plain-text block
// (a fence longer than any backtick run inside, so a page cannot close it).
// The caller redacts it as a whole (/api/redact) before inserting it.
export function problemsText(list, { url = '', title = '' } = {}, clock) {
  const lines = [];
  for (const e of list) {
    const { head, stack } = problemLines(e, clock);
    lines.push(head);
    for (const s of stack ? stack.split('\n') : []) lines.push('    ' + s.trim());
  }
  const body = lines.join('\n');
  const longest = Math.max(0, ...(body.match(/`+/g) || []).map((m) => m.length));
  const fence = '`'.repeat(Math.max(3, longest + 1));
  const from = [title, url].filter(Boolean).join(' ');
  return `网页报错（${list.length} 条${from ? `，${from}` : ''}）：\n${fence}text\n${body}\n${fence}\n`;
}

// ---- closing several tabs at once (FT51-03) ----
// An Agent's group: every tab it opened except the ones the user took over
// and the one it is operating right now (busyTab), which are named instead.
export function closeGroupPlan(list, busyTab = null) {
  const close = [], kept = { taken: 0, busy: 0 };
  for (const t of list) {
    if (t.takeover) kept.taken++;
    else if (busyTab && t.id === busyTab) kept.busy++;
    else close.push(t.id);
  }
  const why = [kept.taken && `保留你接管的 ${kept.taken} 个`, kept.busy && '保留正在操作的 1 个'].filter(Boolean).join('，');
  return { close, kept, label: close.length ? `关闭这 ${close.length} 个${why ? `（${why}）` : ''}` : `没有可关的${why ? `（${why}）` : ''}` };
}
// The strip's 关闭其他 / 关闭右侧, in the order the strip shows them.
export const closeOthers = (ids, id) => ids.filter((x) => x !== id);
export const closeRight = (ids, id) => (ids.includes(id) ? ids.slice(ids.indexOf(id) + 1) : []);
