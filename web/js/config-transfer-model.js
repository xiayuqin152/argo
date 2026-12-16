// 「导出配置…」「导入配置…」 (FT28-01): the file and the page's own part of it.
// Pure; config-transfer.js owns the DOM, loomd and the Mac shell.
//
// File: {format:'argo-config', version:1, exportedAt, note,
//   page: {settings, agentRecent},            this window's page settings
//   macHosts: [portable host] | null,         Mac 侧主机列表 (export only)
//   machines: [{name, current, host, sections, omitted}]}  one per host
// A machine's sections are loomd's (GET /api/config/export); the page part
// is previewed and written here with the same item statuses.
import { normalizeFontFamily } from './termfont.js';
import { isNotifySound, isNotifyVolume } from './notify-bridge-model.js';
import { validateSpec } from './shortcuts-model.js';
import { BROWSER_DARK_MODES, browserDarkMigrate, validBrowserDarkExceptions } from './browser-dark-model.js';
import { CHAT_WIDTHS, CHAT_SIZES, validAppearance } from './appearance-model.js';
import { validPerformanceMode } from './performance-model.js';
import { validTermTheme } from './terminal-themes.js';
import { validChatTheme } from './chat-themes.js';

export const FORMAT = 'argo-config';
export const VERSION = 1;
export const CREDENTIAL_NOTE = '凭据需重新填写：飞书 secret、通知地址、token、cookie 和代理密码都不在这个文件里';
export const MAX_FILE_BYTES = 8 << 20;

// Page settings the file carries, with what they must look like. Switches
// loomd enforces (改文件前确认, 计划续跑, 检查点, Agent 工具) travel in the
// host's own sections instead, so a page value never overrides them.
export const PAGE_SETTINGS = Object.freeze({
  termFont: { label: '终端字号', ok: (v) => Number.isFinite(v) && v >= 10 && v <= 24 },
  termLineHeight: { label: '终端行距', ok: (v) => Number.isFinite(v) && v >= 0.8 && v <= 3 },
  termFoldEdits: { label: '折叠终端代码改动', ok: (v) => typeof v === 'boolean' },
  chatWidth: { label: '会话行宽', ok: v => CHAT_WIDTHS.some(([w]) => v === w) },
  chatTextSize: { label: '会话字号', ok: v => CHAT_SIZES.some(([s]) => v === s) },
  chatContinuous: { label: '连续阅读', ok: v => typeof v === 'boolean' },
  chatFoldPrompts: { label: '折叠长提问', ok: v => typeof v === 'boolean' },
  termMinContrast: { label: '自动提亮看不清的文字', ok: (v) => typeof v === 'boolean' },
  workingEnterMode: { label: '工作中按回车', ok: (v) => v === 'cli' || v === 'queue' },
  workspaceMode: { label: '工作模式', ok: (v) => v === 'session' || v === 'terminal' },
  uiAppearance: { label: '界面外观', ok: validAppearance },
  performanceMode: { label: '性能模式', ok: validPerformanceMode },
  termThemeDark: { label: '暗色时的终端配色', ok: (v) => validTermTheme(v, 'dark') },
  termThemeLight: { label: '亮色时的终端配色', ok: (v) => validTermTheme(v, 'light') },
  chatThemeDark: { label: '暗色时的聊天配色', ok: (v) => validChatTheme(v, 'dark') },
  chatThemeLight: { label: '亮色时的聊天配色', ok: (v) => validChatTheme(v, 'light') },
  termFontFamily: { label: '终端字体', ok: (v) => typeof v === 'string' && normalizeFontFamily(v) === v },
  termScrollback: { label: '回看行数', ok: (v) => [5000, 10000, 20000].includes(v) },
  termOptionMeta: { label: 'Option 作为 Meta 键', ok: (v) => ['off', 'left', 'both'].includes(v) },
  termCopyOnSelect: { label: '选中后自动复制', ok: (v) => typeof v === 'boolean' },
  termScreenReader: { label: '读屏模式', ok: (v) => typeof v === 'boolean' },
  pasteGuard: { label: '多行粘贴前确认', ok: (v) => typeof v === 'boolean' },
  notifyNeedsYou: { label: '需要你时通知', ok: (v) => typeof v === 'boolean' },
  notifyDone: { label: '完成时通知', ok: (v) => typeof v === 'boolean' },
  notifyAsking: { label: '把以问句结尾的完成也当作等你回答', ok: (v) => typeof v === 'boolean' },
  notifyReply: { label: '通知里显示 Agent 最后一句话', ok: (v) => typeof v === 'boolean' },
  notifyNeedsYouSound: { label: '等你回答的提示音', ok: isNotifySound },
  notifyNeedsYouVolume: { label: '等你回答的音量', ok: isNotifyVolume },
  notifyDoneSound: { label: '完成时的提示音', ok: isNotifySound },
  notifyDoneVolume: { label: '完成时的音量', ok: isNotifyVolume },
  browserAutoOpen: { label: 'Agent 使用浏览器时自动打开', ok: (v) => typeof v === 'boolean' },
  browserPreview: { label: '会话模式使用浏览器小窗', ok: (v) => typeof v === 'boolean' },
  browserLinkSwap: { label: '终端链接打开方式对调', ok: (v) => typeof v === 'boolean' },
  // 旧版导出文件里的 `force` 是现在的「跟随 Argo 外观」(browser-dark-model.js)。
  browserDarkMode: { label: '网页暗色', ok: (v) => BROWSER_DARK_MODES.includes(browserDarkMigrate(v)), migrate: browserDarkMigrate },
  browserDarkExceptions: { label: '不强制暗色的网站', ok: validBrowserDarkExceptions },
  autoResume: { label: '出错后自动续跑', ok: (v) => typeof v === 'boolean' },
  usageIndicator: { label: '状态栏显示今日 Token', ok: (v) => typeof v === 'boolean' },
  takeoverHint: { label: '提示手敲的 Agent CLI 可转托管', ok: (v) => typeof v === 'boolean' },
  webSearchHint: { label: '选 CLI 时提示联网搜索不可用', ok: (v) => typeof v === 'boolean' },
  sidebarFollowOnPress: { label: '侧栏点击跟随', ok: (v) => typeof v === 'boolean' },
  // feat/custom-shortcuts: id → spec|null. Shape-only validation here;
  // unknown ids and specs the command table rejects are cleaned when the
  // override layer is applied (custom-shortcuts.js applyStoredShortcuts).
  customShortcuts: { label: '全局快捷键', ok: (v) => !!v && typeof v === 'object' && !Array.isArray(v)
    && Object.entries(v).every(([id, spec]) => /^[\w$]+$/.test(id) && (spec === null || (typeof spec === 'string' && validateSpec(spec).ok))) },
});
export const AGENT_RECENT_KEY = 'agentRecent';
const validRecent = (v) => Array.isArray(v) && v.length <= 50 && v.every((x) => typeof x === 'string' && x.length <= 200);

export const PAGE_SECTION = { id: 'page', label: '页面设置' };

// The page's entries, same shape as loomd's {key, label, value}.
export function pageEntries(settings = {}, agentRecent = []) {
  const out = [];
  for (const [key, def] of Object.entries(PAGE_SETTINGS)) {
    if (key in settings) out.push({ key, label: def.label, value: settings[key] });
  }
  if (validRecent(agentRecent) && agentRecent.length) out.push({ key: AGENT_RECENT_KEY, label: '＋ 菜单排序', value: agentRecent });
  return out;
}

function pageSkip(e) {
  if (e.key === AGENT_RECENT_KEY) return validRecent(e.value) ? '' : '已跳过：内容无效';
  const def = PAGE_SETTINGS[e.key];
  if (!def) return '已跳过：这版页面不认识这一项';
  return def.ok(e.value) ? '' : '已跳过：内容无效';
}

// Same statuses as loomd's configxfer.Plan: new, same, differs, skipped.
export function planPage(incoming, current) {
  const have = new Map(current.map((e) => [e.key, e]));
  return incoming.map((e) => {
    const it = { key: e.key, label: e.label || e.key, incoming: PAGE_SETTINGS[e.key]?.migrate?.(e.value) ?? e.value };
    const why = pageSkip(e);
    if (why) return { ...it, status: 'skipped', reason: why };
    const cur = have.get(e.key);
    if (!cur) return { ...it, status: 'new' };
    // Page values are numbers, booleans and string lists: their JSON text is their content.
    if (JSON.stringify(cur.value) === JSON.stringify(it.incoming)) return { ...it, status: 'same' };
    return { ...it, status: 'differs', current: cur.value };
  });
}

// What an import writes from a plan (configxfer.Chosen).
export function chosen(items, overwrite) {
  return new Set(items.filter((it) => it.status === 'new' || (overwrite && it.status === 'differs')).map((it) => it.key));
}

// The page writes: next settings object and the ＋ menu order (null: unchanged).
export function applyPage(items, keys, settings) {
  const next = { ...settings };
  let agentRecent = null;
  for (const it of items) {
    if (!keys.has(it.key)) continue;
    if (it.key === AGENT_RECENT_KEY) agentRecent = [...it.incoming];
    else next[it.key] = it.incoming;
  }
  return { settings: next, agentRecent };
}

export const counts = (items) => items.reduce((c, it) => { c[it.status] = (c[it.status] || 0) + 1; return c; }, {});

const pad = (n) => String(n).padStart(2, '0');
// Local date: the user's day, not UTC's.
export const fileName = (d = new Date()) => `argo-config-${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}.json`;

export function buildFile({ page, macHosts = null, machines, now = new Date() }) {
  return { format: FORMAT, version: VERSION, exportedAt: now.toISOString(), note: CREDENTIAL_NOTE, page, macHosts, machines };
}

const isObj = (v) => !!v && typeof v === 'object' && !Array.isArray(v);

// Reads an export file. Throws a Chinese message the dialog shows as is.
export function parseFile(text) {
  if (typeof text !== 'string' || !text.trim()) throw new Error('文件是空的');
  if (text.length > MAX_FILE_BYTES) throw new Error('文件太大，不像是 Argo 导出的配置');
  let doc;
  try { doc = JSON.parse(text); } catch { throw new Error('文件不是有效的 JSON'); }
  if (!isObj(doc) || doc.format !== FORMAT) throw new Error('这不是 Argo 导出的配置文件');
  if (!Number.isInteger(doc.version) || doc.version > VERSION) throw new Error(`这个文件由更新版本的 Argo 导出（格式 ${doc.version}），请先升级`);
  if (doc.version < 1) throw new Error('配置文件的格式版本无效');
  const machines = Array.isArray(doc.machines) ? doc.machines.filter((m) => isObj(m) && isObj(m.sections)) : [];
  const page = isObj(doc.page) ? { settings: isObj(doc.page.settings) ? doc.page.settings : {}, agentRecent: Array.isArray(doc.page.agentRecent) ? doc.page.agentRecent : [] } : null;
  const macHosts = Array.isArray(doc.macHosts) ? doc.macHosts.filter(isObj) : null;
  if (!machines.length && !page) throw new Error('文件里没有可以导入的配置');
  return { exportedAt: typeof doc.exportedAt === 'string' ? doc.exportedAt : '', machines, page, macHosts };
}

// The machine to import into this host: same dev-machine host name first,
// then the same display name, then the one exported from its own window.
export function pickMachine(machines, { host = '', name = '' } = {}) {
  if (!machines.length) return -1;
  let i = host ? machines.findIndex((m) => m.host === host) : -1;
  if (i < 0 && name) i = machines.findIndex((m) => m.name === name);
  if (i < 0) i = machines.findIndex((m) => m.current);
  return i < 0 ? 0 : i;
}

export const machineLabel = (m) => [m.name, m.host && m.host !== m.name ? m.host : ''].filter(Boolean).join(' · ') || '未命名主机';

// ---- what an import runs here (BG58-01) ----
// loomd lists, per item, every command or script writing it makes this host
// run (`runs`, full text) and a different item's fields (`changes`). A
// category with runs starts unchecked, and the confirm area lists the runs
// of what is about to be written.

// The runs of one category's items that an import would write.
export function sectionRuns(sec, overwrite = true) {
  const out = [];
  for (const it of sec.items || []) {
    if (!(it.status === 'new' || (overwrite && it.status === 'differs'))) continue;
    for (const r of it.runs || []) out.push({ section: sec.label, item: it.label, label: r.label, text: r.text, current: r.current || '' });
  }
  return out;
}

export const defaultOn = (sec) => sectionRuns(sec).length === 0;

// Runs of every checked category, in the order the import writes them.
export function selectedRuns(sections, choices) {
  return sections.flatMap((sec) => {
    const c = choices.get(sec.id);
    return c?.on ? sectionRuns(sec, c.overwrite) : [];
  });
}

// Fields whose full text is already shown as a run.
const RUN_FIELD = /(^|\.)(command|args|init|archive|check|prompt|text)$/;
const FIELD_LABELS = {
  name: '名称', engine: '引擎', native_home: '会话目录', hidden: '隐藏', alias: '别名', copy: '复制文件', timeoutSeconds: '超时（秒）',
  desc: '说明', autonomy: '自主级别', cli: 'CLI', 'cwd.kind': '目录', 'cwd.path': '目录路径', target: '打开位置', appendEnter: '自动回车',
  kind: '类型', events: '事件', includeBody: '带正文', onlyWhenAway: '只在离开时', enabled: '启用', plan: '开关', planLimit: '最多次数',
  mode: '模式', proxy: '代理地址', noProxy: '不走代理', noProxyMode: '不走代理方式', gatewayMetricsURL: '指标地址', project: '项目目录',
};

// A different item's fields as rows {field, current, incoming}; the run
// fields are left to the runs, which show them in full.
export function changeRows(it) {
  return (it.changes || []).filter((c) => !RUN_FIELD.test(c.path)).map((c) => {
    const path = c.path.replace(/^item\./, '');
    return { field: FIELD_LABELS[path] || path || '内容', current: c.current === undefined ? '（没有）' : brief(c.current), incoming: c.incoming === undefined ? '（没有）' : brief(c.incoming) };
  });
}

// A short text of one value for the 「不同」 row.
export function brief(v, max = 80) {
  let s = typeof v === 'string' ? v : JSON.stringify(v);
  if (s === undefined) s = '';
  return s.length > max ? s.slice(0, max - 1) + '…' : s;
}
