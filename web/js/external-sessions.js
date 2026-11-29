import { h, cliLogo, bus, patchChildren } from './util.js';
import { app } from './state.js';
import { activeClient, activeHostID } from './host-client.js';
import { externalRows, externalSessionFeed } from './external-sessions-feed.js';
import { openSessionView } from './session-view.js';
import { openAnswer, answerMenuItems } from './agent-answer.js';
import { contextMenu, toastError } from './ui.js';
import { api } from './api.js';
import { copyLater } from './clipboard.js';
import { checkAnswerSource } from './agent-answer.js';
import { stateOf, stateLabel, activityAt, idleText, externalCacheAgent, externalCacheChip, compareExternal } from './external-sessions-model.js';
import { nextCacheChange } from './usage.js';
import { fullText } from './time-text.js';
import { openExternalDelivery } from './external-delivery.js';
const answerSource = (row) => ({ session: { engine: row.engine, id: row.id }, ws: app.wsId, ctx: row.context || app.ui.ctx, hostID: row.hostID, external: true, title: `${row.title || '其他会话'} · ${row.engine} · ${row.id}` });

// This is a read and clipboard action. Starting a CLI remains the explicit
// resume button in the read-only transcript, with its existing 409 guard.
export async function externalResumeCommand(row) {
  const src = answerSource(row);
  checkAnswerSource(src);
  const v = await api.sessionResumeCommand(row.id, { ws: src.ws, engine: row.engine, external: '1' });
  checkAnswerSource(src);
  return v.command;
}
function copyResume(row) {
  void copyLater(externalResumeCommand(row)).catch((e) => toastError('读取续接命令失败：', e));
}

// A single collapsed sidebar group, outside the managed Project card tree.
// Keep its rows mounted across observations so pointer/keyboard targets stay
// stable, just as the sidebar retains its workspace cards.
export function externalSessionsGroup() {
  let feed = null, snapshot = null, error = '', scope = '';
  let timer = null;
  const rows = new Map();
  const sections = new Map();
  const title = h('span', '其他会话');
  const summary = h('summary', title);
  const list = h('div.external-session-list');
  const message = h('div.hint', { role: 'status' });
  const elsewhere = h('details.external-elsewhere', h('summary', '不在此工作区'), h('div'));
  const group = h('details.external-sessions', { ontoggle: () => sync() }, summary, message, list, elsewhere);

  const rowNode = (row) => {
    let entry = rows.get(row.key);
    if (!entry) {
      const name = h('span.external-session-title'), detail = h('span.external-session-detail'), meta = h('span.external-session-meta'), cache = h('span.external-cache'), state = h('span.external-agent-state');
      entry = { row, name, detail, meta, cache, state };
      entry.node = h('button.external-session-row', { oncontextmenu: (e) => { e.preventDefault(); contextMenu(e.clientX, e.clientY, answerMenuItems(answerSource(entry.row))); }, type: 'button', onclick: () => {
        const s = entry.row;
        openSessionView(s, { external: true, ctx: s.context || app.ui.ctx });
      } }, cliLogo(row.cli, row.engine), h('span.external-session-copy', name, detail, meta, cache), state);
      entry.answer = h('button.btn.sm.external-answer', { type: 'button', onclick: () => openAnswer(answerSource(entry.row)) }, '本轮回答');
      entry.resume = h('button.btn.sm.external-resume', { type: 'button', onclick: () => copyResume(entry.row) }, '复制续接命令');
      entry.send = h('button.btn.sm.external-send', { type: 'button', onclick: () => openExternalDelivery(entry.row) }, '在 tmux 里发送');
      entry.wrap = h('div.external-session-entry', entry.node, entry.answer, entry.resume, entry.send);
      rows.set(row.key, entry);
    }
    entry.row = row;
    entry.resume.hidden = !row.endedError;
    entry.send.hidden = row.delivery !== 'tmux';
    entry.answer.hidden = !row.replyAt;
    entry.answer.title = row.reply || '';
    entry.node.dataset.key = row.key;
    entry.node.dataset.session = row.id;
    entry.node.dataset.hostId = row.hostID;
    entry.node.dataset.state = stateOf(row);
    entry.name.textContent = row.title || '新会话';
    entry.detail.textContent = `${row.cli || row.engine} · ${row.cwd || '目录未知'}`;
    entry.meta.textContent = `${row.host || '其他终端'} · ${idleText(row)}${row.deliveryReason ? ' · ' + row.deliveryReason : ''}${row.continue?.status === 'pending' ? ' · 已安排自动续跑' : ''}${row.scheduled?.count ? ' · 定时 ' + row.scheduled.count + ' 条' : ''}`;
    const chip = externalCacheChip(row);
    entry.cache.hidden = !chip;
    entry.cache.textContent = chip?.text || '';
    entry.cache.title = chip?.title || '';
    entry.cache.classList.toggle('warn', !!chip?.warn);
    entry.cache.classList.toggle('cold', !!chip?.cold);
    entry.state.textContent = stateLabel(row);
    entry.node.title = `${row.endedAt ? '结束于 ' + fullText(row.endedAt) + '\n' : ''}${row.title || '新会话'}\n${entry.detail.textContent}\n${entry.meta.textContent}\n${stateLabel(row)}${row.waitingFor ? ' · ' + row.waitingFor : ''}\n${chip?.title || ''}\n${row.evidence || ''}`;
    entry.node.setAttribute('aria-label', `${entry.name.textContent}，${entry.detail.textContent}，${entry.meta.textContent}，${stateLabel(row)}${row.waitingFor ? '，' + row.waitingFor : ''}${chip ? '，' + chip.text : ''}，只读`);
    return entry.wrap;
  };

  const paint = () => {
    clearTimeout(timer); timer = null;
    const now = Date.now();
    const all = externalRows(snapshot, activeHostID()).sort((a, b) => compareExternal(a, b, now));
    const waiting = all.filter((r) => (r.live && stateOf(r) === 'waiting') || r.endedError).length;
    const busy = all.filter((r) => stateOf(r) === 'working').length;
    title.textContent = `其他会话${snapshot ? ` · ${all.length}${busy ? ` · 运行中 ${busy}` : ''}${waiting ? ` · 等你 ${waiting}` : ''}` : ''}`;
    const warnings = [error, ...all.filter((r) => r.readError).map((r) => r.readError)];
    if (snapshot && !snapshot.supported) warnings.push('此平台不支持列出其他会话（需要 Linux /proc）');
    if (snapshot?.unrecognized) warnings.push(`${snapshot.unrecognized} 条 Claude 登记无法识别`);
    for (const [engine, n] of Object.entries(snapshot?.unbound || {})) if (n) warnings.push(`${n} 个 ${engine} 交互会话尚未绑定记录；使用自定义目录时可在 CLI 配置中声明 native_home`);
    message.textContent = warnings.filter(Boolean).join('；') || (!snapshot ? '正在读取其他会话…' : !all.length ? '没有存活或最近 30 分钟结束的其他会话' : '缓存即将过期的优先，其余按空闲久到短排列');
    message.hidden = !message.textContent;
    const here = all.filter((r) => r.context), other = all.filter((r) => !r.context);
    const used = new Set();
    const grouped = (items, local) => {
      const groups = new Map();
      for (const r of items) {
        const label = local ? r.context.replace(/^root:/, '') : r.host || '其他终端';
        const key = `${local ? 'here' : 'elsewhere'}\0${label}`;
        if (!groups.has(key)) groups.set(key, { label, items: [] });
        groups.get(key).items.push(r);
      }
      return [...groups].map(([key, { label, items }]) => {
        used.add(key);
        let section = sections.get(key);
        if (!section) {
          section = h('details.external-session-section', { open: local }, h('summary.external-session-context'), h('div'));
          sections.set(key, section);
        }
        section.firstElementChild.textContent = `${label} · ${items.length}`;
        patchChildren(section.lastElementChild, items.map(rowNode), { scroll: group });
        return section;
      });
    };
    patchChildren(list, grouped(here, true), { scroll: group });
    patchChildren(elsewhere.lastElementChild, grouped(other, false), { scroll: group });
    elsewhere.hidden = !other.length;
    elsewhere.firstElementChild.textContent = `不在此工作区 · ${other.length}`;
    for (const key of sections.keys()) if (!used.has(key)) sections.delete(key);
    const keys = new Set(all.map((r) => r.key));
    for (const key of rows.keys()) if (!keys.has(key)) rows.delete(key);
    if (group.open && !document.hidden) {
      const changes = all.map((r) => activityAt(r)).filter((at) => at > 0).map((at) => now + 60_000 - Math.max(0, now - at) % 60_000);
      const cacheAt = nextCacheChange(all.map(externalCacheAgent).filter(Boolean), now);
      if (cacheAt !== null) changes.push(cacheAt);
      if (changes.length) timer = setTimeout(paint, Math.max(1, Math.min(...changes) - now));
    }
  };

  const sync = () => {
    const next = `${activeHostID()}\0${app.wsId || ''}`;
    if (next !== scope) {
      clearTimeout(timer); timer = null;
      feed?.close(); feed = null; snapshot = null; error = ''; scope = next; rows.clear(); sections.clear();
      group.open = false;
      list.replaceChildren(); elsewhere.lastElementChild.replaceChildren();
      title.textContent = '其他会话';
    }
    group.hidden = !app.wsId;
    if (!group.open || document.hidden || !app.wsId) {
      clearTimeout(timer); timer = null;
      feed?.close(); feed = null;
      return;
    }
    if (feed) return;
    const current = scope;
    feed = externalSessionFeed({ client: activeClient(), ws: app.wsId,
      onData: (data) => { if (scope !== current) return; snapshot = data; error = data.error || ''; paint(); },
      onState: (state, info) => {
        if (scope !== current || state === 'open' || state === 'connecting') return;
        error = info?.message || '其他会话连接中断，状态未知'; paint();
      },
    });
    feed.open(); paint();
  };
  bus.on('workspace', sync);
  bus.on('host', sync);
  document.addEventListener('visibilitychange', sync);
  sync();
  return group;
}
