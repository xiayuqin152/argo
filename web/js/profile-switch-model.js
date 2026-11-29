// 「切换默认 CLI」 (the status bar's account switch): the CLI profile new
// Agents start on, changed by hand, and the running Agents still on another
// profile of the same engine, restarted in place on it when the user ticks
// them. Decisions without the DOM; profile-switch.js renders them.
//
// There is no stored "default": it is the first usable CLI of the engine's
// group in the ＋ menu (clis.js groupProfiles — the most recently started
// one, else the server's order), which is also what 「再开一个」 and the task
// dialog start. Switching puts the chosen CLI first in that recent list
// (rememberCLI), so the ＋ menu, the status bar and the dialogs agree.
// Nothing here switches on its own: no quota, no timer.
import { groupProfiles, profileTitle } from './clis.js';
import { restartBlock } from './restart-model.js';

// Only the engines loomd restarts in place (restart-model.js ENGINES).
export const SWITCH_ENGINES = ['claude', 'codex'];

const usable = (p) => !p.hidden && p.available !== false;

// switchGroups: for each such engine with two or more CLIs to choose from,
// {engine, header, options, current}: options as the ＋ menu lists them
// (recent first, an installed-but-missing configured one included, greyed),
// current the first usable one. Engines with a single CLI have nothing to
// switch and are left out; so is a catalog that has not been read yet.
export function switchGroups(profiles, recent = []) {
  return groupProfiles(Array.isArray(profiles) ? profiles : [], recent)
    .filter((g) => SWITCH_ENGINES.includes(g.engine))
    .map((g) => ({ engine: g.engine, header: g.header, options: g.items, current: g.items.find(usable) || null }))
    .filter((g) => g.current && g.options.filter(usable).length >= 2);
}

// running: how many live Agents each profile name has (cards of every
// workspace).
export function runningCounts(cards) {
  const out = new Map();
  for (const a of cards || []) if (a?.terminal && a.profile) out.set(a.profile, (out.get(a.profile) || 0) + 1);
  return out;
}

// barState is the status-bar item: null while there is nothing to switch.
// Each switchable engine shows its default CLI; the hover lists them all.
export function barState(groups, label = (name) => name) {
  if (!groups.length) return null;
  const items = groups.map((g) => ({ engine: g.engine, name: g.current.name, text: label(g.current.name) }));
  return {
    items,
    text: items.map((i) => i.text).join(' · '),
    title: ['新建 Agent 默认用的 CLI（点击切换）', ...groups.map((g, i) => `${g.header}：${items[i].text}`)].join('\n'),
  };
}

// pickRows are the menu rows of one engine group: a radio per CLI, the
// default checked. `id` keeps a row's node across redraws.
export function pickRows(group, running = new Map(), label = (name) => name) {
  return group.options.map((p) => {
    const n = running.get(p.name) || 0;
    return {
      id: `cli:${p.name}`, name: p.name, label: label(p.name), checked: p.name === group.current.name,
      disabled: p.available === false, sub: p.available === false ? '不可用' : n ? `${n} 个在跑` : '', title: profileTitle(p),
    };
  });
}

// ---------- the Agents a switch leaves on the old profile ----------

// switchRows joins loomd's answer for the target (GET
// /api/agents/profile-switch: {agents: [{run, from, ok, why}]}) with the
// live cards (GET /api/agents), which are fresher about a turn running.
// `ok` rows can be ticked; a busy one (a turn running, or a question
// waiting) starts unticked and is asked about again before it is restarted.
export function switchRows(check, cards, { label = (name) => name, wsName = () => '' } = {}) {
  const byRun = new Map((cards || []).map((a) => [a.run, a]));
  const rows = (check?.agents || []).map((r) => {
    const card = byRun.get(r.run) || null;
    const why = !r.ok ? r.why || '不能换到这个 CLI' : !card ? '它的终端已经关闭' : restartBlock(card);
    const busy = why ? '' : card.state === 'waiting' ? 'waiting' : card.state === 'working' ? 'working' : '';
    const name = card?.title || label(r.from);
    return {
      run: r.run, name, from: r.from, ok: !why, why, busy, checked: !why && !busy,
      sub: `${why ? '不能换' : busy === 'waiting' ? '在等你回答' : busy === 'working' ? '正在运行' : '空闲'} · ${label(r.from)}`,
      title: [`${name} · 现在用 ${label(r.from)}`, wsName(card?.ws), why || (busy ? BUSY_NOTE[busy] : '')].filter(Boolean).join('\n'),
    };
  });
  // Restartable first (idle before busy), the ones that cannot be last.
  const rank = (r) => (r.why ? 2 : r.busy ? 1 : 0);
  return rows.map((r, i) => ({ r, i })).sort((a, b) => rank(a.r) - rank(b.r) || a.i - b.i).map(({ r }) => r);
}

const BUSY_NOTE = { working: '正在运行这一轮：重启前要确认', waiting: '在等你回答：重启前要确认' };

export const affectedHeader = (n, targetLabel) => `默认已切到 ${targetLabel}；${n} 个 Agent 还在用别的 CLI`;
export const AFFECTED_TITLE = '勾选后重启：结束它们的进程，用同一个会话在新的 CLI 上重新启动，标签位置不变，会话上下文保留。没有勾选的不动。';
export const actionLabel = (n) => (n ? `重启所选（${n}）` : '重启所选');

// plan: what 「重启所选」 would do with the ticked rows.
export function plan(rows, picked) {
  const list = rows.filter((r) => r.ok && picked.has(r.run));
  return { list, busy: list.filter((r) => r.busy) };
}

// The second question for ticked Agents that are mid-turn or waiting: a
// running turn is interrupted first (what is already written is kept), a
// waiting one has nothing to interrupt and is restarted outright.
export const confirmHeader = (n) => `${n} 个 Agent 还在忙，确认重启吗`;
export const CONFIRM_TITLE = '正在运行的先打断再重启；在等你回答的直接重启，它们还没写进会话的内容会丢。';
export const confirmLabel = (n) => `仍然重启 ${n} 个`;
