// Agent CLI catalog helpers (api.md v1.21): icons by name, and the ＋ menu's
// grouping into Claude 系 / Codex 系 / 其他 with recently used CLIs first.
// No DOM here, so node --test can load it.

// Match explicit brands before wrapper names. Unrecognized profiles use
// their engine; a shell or unknown runtime has no brand.
const brands = new Map([
  ['claude', 'claudecode', 'anthropic'],
  ['codex', 'codexcli', 'openai'],
  ['agy', 'agycli', 'agyreal', 'antigravity', 'antigravitycli'],
  ['gemini', 'geminicli', 'googlegemini'],
  ['kiro', 'kirocli'],
  ['trae', 'traex', 'traecli', 'traeide', 'traework'],
  ['cursor', 'cursorcli', 'cursoragent'],
  ['opencode', 'opencodecli'],
  ['deepseek', 'deepseekcli', 'dsh'],
  ['kimi', 'kimicli', 'moonshot'],
  ['copilot', 'githubcopilot', 'githubcopilotcli'],
].flatMap(names => names.map(name => [name, names[0]])));

export function cliIcon(name = '') {
  const command = String(name).trim().toLowerCase().split('/').pop();
  const brand = brands.get(command.replace(/[\s._-]+/g, ''));
  if (brand) return brand;
  if (/(^|[\s._-])agy($|[\s._-])|antigravity/.test(command)) return 'agy';
  return command.match(/claude|codex|gemini|kiro/)?.[0] || '';
}

// Source labels for the ＋ menu and the settings CLI list (api.md v1.21).
export const SOURCE_LABELS = {
  path: 'PATH',
  wrapper: '包装',
  alias: 'alias',
  usage: '使用记录',
  config: '手动配置',
  detected: '自动检测',
};

export function sourceLabel(source = '') {
  return SOURCE_LABELS[source] || (source ? String(source) : '');
}

export function sessionHomeLabel(home, source) {
  if (!home) return '无法确定（请声明 native_home）';
  return `${home}（${source === 'declared' ? '已声明' : source === 'default' ? '默认' : '来源未知'}）`;
}

// FT8-03: a ＋ menu launch picks one of the shared levels (autonomy.js,
// FT43-03); full is the default. levelBlocked says why profile p cannot start at `level`, or ''. Only the
// full default works for every CLI; the server's fixedPermission names a
// wrapper or profile whose own switches would override a lower level.
export function levelBlocked(p, level = 'full') {
  if (level === 'full') return '';
  if (p?.engine !== 'claude' && p?.engine !== 'codex') return '不支持权限档';
  return p.fixedPermission || '';
}

// A ＋ menu row's subtitle only carries what changes the choice (OR-007).
// Where the CLI was found and its version stay in the hover title.
export function profileSubtitle(p, leader = false, level = 'full', searchHint = '') {
  if (!p || p.available === false) return '不可用';
  const plain = p.engine !== 'claude' && p.engine !== 'codex';
  if (leader && plain) return '不支持团队 Leader';
  return levelBlocked(p, level) ? '不支持此权限档' : searchHint;
}

// The one-time note on the first Agent started with full permission (FT8-03),
// remembered under this key of the loom.seen record.
export const PERM_NOTE_KEY = 'agent-full-permission';
export const PERM_NOTE = '这个 Agent 以「完全自主」启动：改文件、执行命令（含 rm、git push）都不逐条确认。以后可以在 ＋ 菜单的「启动权限」里选更低的档。';
export function showPermNote(seen, level = 'full') {
  return level === 'full' && !(seen && typeof seen === 'object' && seen[PERM_NOTE_KEY]);
}

export function profileTitle(p, source = sourceLabel(p?.source)) {
  if (!p || p.available === false) return '在远程上不可用';
  return [p.path || p.command, p.version, source].filter(Boolean).join(' · ');
}

export const ENGINE_GROUPS = [
  { engine: 'claude', header: 'Claude 系' },
  { engine: 'codex', header: 'Codex 系' },
  { engine: 'other', header: '其他' },
];

// groupProfiles lists the CLIs the ＋ menu offers: not hidden, and available
// (a configured one that is not installed stays, to be shown disabled).
// Within a group, names in `recent` (most recent first) lead; the rest keep
// the server's order. Empty groups are dropped.
export function groupProfiles(profiles = [], recent = []) {
  const rank = (p) => { const i = recent.indexOf(p.name); return i < 0 ? recent.length : i; };
  const shown = profiles.filter((p) => !p.hidden && (p.available !== false || p.source === 'config'));
  return ENGINE_GROUPS.map((g) => ({
    ...g,
    items: shown
      .map((p, i) => ({ p, i }))
      .filter(({ p }) => (ENGINE_GROUPS.some((x) => x.engine === p.engine) ? p.engine : 'other') === g.engine)
      .sort((a, b) => rank(a.p) - rank(b.p) || a.i - b.i)
      .map(({ p }) => p),
  })).filter((g) => g.items.length);
}

// rememberCLI puts `name` first in the recent list, keeping at most `max`.
export function rememberCLI(recent = [], name, max = 20) {
  return [name, ...recent.filter((x) => x !== name)].slice(0, max);
}

// FT43-01: the most recently started CLI that can start now, across groups
// (「再开一个」 in the ＋ menu, the task dialog's default), or null.
export function lastCLI(profiles = [], recent = []) {
  for (const name of recent) {
    const p = profiles.find((x) => x.name === name);
    if (p && !p.hidden && p.available) return p;
  }
  return null;
}

// FT21-01: a CLI's load from GET /api/agents/launch-hints for its ＋ menu
// row. The row has room for about one short phrase, so the subtitle is
// compact and most important first (upstream errors, then how many run, then
// speed) and the ellipsis cuts the least important; the hover title says the
// same in full, with the model. A part that is 0 or has no data is left out;
// warn is set once UPSTREAM_WARN Agents failed upstream in the last hour.
export const UPSTREAM_WARN = 2;
export function cliLoad(hint) {
  if (!hint || typeof hint !== 'object') return { sub: '', warn: false, title: '' };
  const short = [], long = [];
  if (hint.upstream > 0) { short.push(`上游出错 ${hint.upstream}`); long.push(`近 1 小时上游出错 ${hint.upstream} 个`); }
  if (hint.working > 0) { short.push(`在跑 ${hint.working}`); long.push(`在跑 ${hint.working} 个`); }
  if (hint.rate > 0) { short.push(`${Math.round(hint.rate)} t/s`); long.push(`近 15 分钟 ${hint.rate} t/s`); }
  if (hint.model) long.push(`模型 ${hint.model}（最近一次调用）`);
  return { sub: short.join(' · '), warn: hint.upstream >= UPSTREAM_WARN, title: long.join(' · ') };
}

// FT33-01: who already works in a checkout (launch hints `checkouts[root]`).
export const checkoutNote = (users) => (Array.isArray(users) && users.length ? `已有 ${users.length} 个 Agent` : '');


// FT33-01 ③: the one-time note on an Agent started next to others in the
// same checkout, or '' when it is alone there.
export function sameCheckoutText(users) {
  if (!Array.isArray(users) || !users.length) return '';
  const first = users[0].title ? `「${users[0].title}」` : '';
  if (users.length > 1) return `和 ${users.length} 个 Agent${first ? `（${first}等）` : ''}在同一个检出里改文件`;
  return `和${first || '另一个 Agent '}在同一个检出里改文件`;
}
