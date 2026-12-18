// A compact tab header over two real terminal panes. The daemon owns relaying;
// closing this page never stops a debate or discards a terminal's user input.
import { h, bus } from './util.js';
import { apiFor } from './api.js';
import { activeClient, activeHostID } from './host-client.js';
import { subscribeFeed, unsubscribeFeed, sendFeed } from './events.js';
import { onCapsReady } from './caps.js';
import { app } from './state.js';
import { modal, toastError, toast } from './ui.js';
import { addSettingsSection } from './settings.js';
import { composerDraftTerminals } from './delivery.js';
import { addPaneMenuItem, tabHeaders, refreshTabHeaders, leafKeysOf, adoptTerminal, pairTerminals, revealPane } from './terminals.js';
import { configValues, authorRef, latestFor, ended, progressText, tokenText, GROUPS, issueStatus } from './debate-model.js';

const records = new Map(), bars = new Map(), paired = new Set(), briefEditors = new Map();
let subscription;
let lastDraftsSig = null;
const recordKey = (host, id) => `${host}/${id}`;
const recordsFor = (host) => [...records.values()].filter((d) => d.hostID === host);

function pruneDisconnectedBars() {
  for (const [key, entry] of bars) {
    if (!entry.el.isConnected) bars.delete(key);
  }
}

function receive(item, hostID) {
  const d = { ...item, hostID };
  records.set(recordKey(hostID, d.id), d);
  briefEditors.get(recordKey(hostID, d.id))?.(d);
  for (const [key, entry] of bars) {
    if (!entry.el.isConnected) { bars.delete(key); continue; }
    if (entry.hostID === hostID && entry.id === d.id) entry.update(d);
  }
  if (hostID === activeHostID()) { refreshTabHeaders(); arrange(); }
}
function connect() {
  if (subscription) unsubscribeFeed('review-debates', subscription);
  lastDraftsSig = null;
  const hostID = activeHostID();
  subscription = subscribeFeed('review-debates', '', {}, {
    client: activeClient(),
    onData: (d) => receive(d, hostID),
    onState: (state) => { if (state === 'open') { lastDraftsSig = null; queueMicrotask(sendDrafts); } },
  });
  refreshTabHeaders();
}
onCapsReady(connect);
function sendDrafts() {
  const drafts = composerDraftTerminals();
  const sig = drafts.join('\0');
  if (sig === lastDraftsSig) return;
  if (sendFeed('review-debates', { drafts })) lastDraftsSig = sig;
}
bus.on('composer-draft', sendDrafts);
bus.on('workspace', sendDrafts);
bus.on('host', connect);
window.addEventListener('pagehide', () => { if (subscription) unsubscribeFeed('review-debates', subscription); subscription = null; lastDraftsSig = null; });
window.addEventListener('pageshow', (e) => { if (e.persisted && !subscription) connect(); });

// A CLI-started debate is also discovered through the window feed. Pair once
// per window; later user rearrangements remain the user's choice.
function arrange() {
  for (const d of recordsFor(activeHostID())) {
    const key = recordKey(d.hostID, d.id);
    if (paired.has(key) || d.ws !== app.wsId || !d.reviewer.terminal) continue;
    if (pairTerminals(d.author.terminal, d.reviewer.terminal)) paired.add(key);
  }
}
bus.on('terminals-changed', () => { pruneDisconnectedBars(); arrange(); refreshTabHeaders(); });

tabHeaders.push((tab) => {
  const ids = new Set(leafKeysOf(tab).filter((k) => k.startsWith('terminal:')).map((k) => k.slice(9)));
  const ds = recordsFor(activeHostID()).filter((d) => d.ws === app.wsId && (ids.has(d.author.terminal) || ids.has(d.reviewer.terminal)));
  // Keep the newest debate of each author; completed ones remain inspectable
  // until that author starts another review.
  const latest = new Map();
  for (const d of ds) latest.set(d.author.terminal, d);
  return [...latest.values()].map((d) => {
    const key = `${recordKey(d.hostID, d.id)}/${tab.id}`;
    let entry = bars.get(key);
    if (!entry) { entry = createBar(d); bars.set(key, entry); }
    return entry.el;
  });
});

addPaneMenuItem((pane) => (pane.agent || pane.info.unmanaged) ? {
  label: '对抗审阅…', icon: 'agents', title: '作者当场修改，审阅方只读复核，左右并排可见',
  onClick: () => openDebate(pane),
} : null);

function fields(c, suffix = '') {
  const max = h('input.num', { type: 'number', min: 1, max: 10, step: 1, value: c.maxRounds, 'aria-label': `最多轮数${suffix}` });
  const quiet = h('input.num', { type: 'number', min: 1, max: 10, step: 1, value: c.quietRounds, 'aria-label': `连续无新阻塞轮数${suffix}` });
  const budget = h('input.num', { type: 'number', min: 1000, max: 1000000000, step: 1, value: c.tokenBudget || '', placeholder: '不限', 'aria-label': `token 预算${suffix}` });
  const argue = h('input', { type: 'checkbox', checked: c.argueSuggestions, 'aria-label': `建议类也来回辩${suffix}` });
  return {
    el: h('div.debate-fields',
      h('label', '最多轮数', max), h('label', '连续几轮无新阻塞即停', quiet), h('label', '两边合计 token 预算（可选）', budget),
      h('label.debate-check', argue, '建议类也来回辩'),
      h('small', '建议默认只列一次，由作者自行处理。审阅方给出无阻塞结论时立即停止。')),
    value: () => configValues({ maxRounds: max.value, quietRounds: quiet.value, tokenBudget: budget.value, argueSuggestions: argue.checked }),
  };
}

const openingDebates = new Set();

async function openDebate(pane) {
  const hostID = pane.hostID, ws = pane.ws, api = apiFor(hostID);
  const startHost = activeHostID(), startWs = app.wsId;
  const inflightKey = `${hostID}\0${pane.id}`;
  if (openingDebates.has(inflightKey)) return;
  openingDebates.add(inflightKey);
  const stillValid = () => !pane.released && activeHostID() === startHost && (pane.floating || app.wsId === startWs);
  try {
    const [{ items }, defaults, profiles] = await Promise.all([api.reviewDebates(ws), api.debateSettings(), api.profiles()]);
    for (const d of items) receive(d, hostID);
    if (!stillValid()) return;
    const current = latestFor(items, pane.id);
    if (current && !ended(current)) { if (['briefing', 'brief-ready'].includes(current.status)) await editBrief(current, hostID); else toast('这次对抗审阅已在进行，状态栏在作者标签顶部'); return; }
    const picker = h('select', { 'aria-label': '审阅方 CLI 配置' }, profiles.filter((p) => p.available && !p.hidden).map((p) =>
      h('option', { value: p.name }, `${p.name}${p.fixedPermission ? '（固定权限，启动时检查只读档）' : ''}`)));
    const base = h('input', { type: 'text', placeholder: '默认：作者分支的 base / merge-base', 'aria-label': '对比基线' });
    const brief = h('textarea.debate-brief', { rows: 5, placeholder: '留空请作者生成；也可直接粘贴需求、已确认决定、取舍与改动范围', 'aria-label': '决策简报（可选）' });
    const config = fields(defaults), error = h('p.debate-error', { role: 'alert' });
    const body = h('div.debate-start', h('p', '只有作者修改代码，审阅方在作者工作树内只读复核。仅支持 Argo 终端内的会话；Argo 之外启动的会话不支持。'),
      h('label', '审阅方 CLI 配置', picker), h('label', '对比基线', base), config.el, h('label', '决策简报（可选）', brief), error);
    await modal({ title: '发起对抗审阅', body, draftKey: `debate-start/${hostID}/${pane.id}`,
      buttons: [{ label: '取消', value: null }, { label: '准备决策简报', primary: true, onClick: async (ctl) => {
        try {
          if (!picker.value) throw Error('没有可用的审阅方 CLI 配置；请先在设置中添加');
          const { item } = await api.startReviewDebate(ws, { author: authorRef(pane), reviewer: picker.value, base: base.value.trim(), brief: brief.value, ...config.value() });
          receive(item, hostID);
          // Close before opening a second modal so its focus trap is independent.
          ctl.close(item);
          if (hostID === activeHostID() && ws === app.wsId) {
            revealPane(`terminal:${pane.id}`);
            void editBrief(item, hostID);
          }
          return item;
        } catch (e) { error.textContent = e.message; return false; }
      } }] });
  } catch (e) { if (stillValid()) toastError('读取对抗审阅失败：', e); }
  finally { openingDebates.delete(inflightKey); }
}

async function editBrief(d, hostID) {
  const api = apiFor(hostID);
  const text = h('textarea.debate-brief', { rows: 14, 'aria-label': '决策简报', value: d.brief || '' });
  // Textareas use textContent for their initial value in this DOM helper.
  text.value = d.brief || '';
  let edited = false;
  text.addEventListener('input', () => { edited = true; });
  const note = h('p', d.status === 'briefing' ? '作者正在生成简报。可等待，或直接粘贴自己的简报。' : '核对需求、已确认的决定（尽量附原话）、已知取舍与改动范围。确认后才启动只读审阅方。');
  const key = recordKey(hostID, d.id);
  const update = (next) => {
    d = next;
    if (!edited && d.brief && !text.value) text.value = d.brief;
    if (d.status === 'brief-ready') note.textContent = '作者简报已准备好。可编辑，确认后才启动只读审阅方。';
  };
  briefEditors.set(key, update);
  const error = h('p.debate-error', { role: 'alert' });
  await modal({ title: '确认决策简报', draftKey: `debate-brief/${hostID}/${d.id}`,
    body: h('div.debate-brief-form', note, text, error),
    buttons: [{ label: '稍后确认', value: null }, { label: '确认简报并启动审阅方', primary: true, onClick: async () => {
      try {
        if (!text.value.trim()) throw Error('请填写简报，或稍后等作者生成');
        if (d.status === 'briefing') await api.setDebateBrief(d.ws, d.id, text.value);
        const { item } = await api.debateAction(d.ws, d.id, 'confirm', { brief: text.value });
        receive(item, hostID);
        const info = await api.terminal(item.reviewer.terminal);
        if (hostID === activeHostID() && item.ws === app.wsId) {
          adoptTerminal(info, { nextTo: item.author.terminal });
          arrange();
          revealPane(`terminal:${item.author.terminal}`);
        }
        return item;
      } catch (e) { error.textContent = e.message; return false; }
    } }] });
  if (briefEditors.get(key) === update) briefEditors.delete(key);
}

function createBar(initial) {
  let d = initial, busy = false, actionsKey = '', issuesKey = '';
  const title = h('strong', '对抗审阅'), progress = h('span.debate-progress'), tokens = h('span.debate-tokens');
  const actions = h('span.debate-actions'), hint = h('div.debate-hint', { role: 'status' });
  const details = h('details.debate-disputes'), summary = h('summary'), list = h('div.debate-issue-list');
  details.append(summary, list);
  const el = h('section.debate-bar', { 'aria-label': '对抗审阅状态', dataset: { debate: d.id } }, h('div.debate-line', title, progress, tokens, actions), hint, details);
  const button = (label, fn, cls = '') => h('button.btn.sm' + cls, { type: 'button', disabled: busy, onclick: fn }, label);
  async function act(action, body = {}) {
    if (busy) return;
    busy = true; update(d);
    try { const { item } = await apiFor(d.hostID).debateAction(d.ws, d.id, action, body); receive(item, d.hostID); }
    catch (e) { toastError('对抗审阅操作失败：', e); }
    finally { busy = false; update(d); }
  }
  function update(next) {
    d = next;
    progress.textContent = progressText(d);
    tokens.textContent = tokenText(d);
    title.title = `作者 ${d.author.name} · 审阅方 ${d.reviewer.name}（只读） · 基线 ${d.base.label || d.base.commit || '当前目录'}`;
    const nextActions = `${d.status}/${busy}/${d.summary.disputed.length}`;
    if (actionsKey !== nextActions) {
      actionsKey = nextActions;
      actions.replaceChildren();
      if (['briefing', 'brief-ready'].includes(d.status)) actions.append(button('编辑并确认简报', () => editBrief(d, d.hostID)));
      if (d.status === 'running' || d.status === 'paused') actions.append(button(d.status === 'paused' ? '继续' : '暂停', () => act(d.status === 'paused' ? 'resume' : 'pause')));
      if (!ended(d)) actions.append(button('结束并汇总', () => act('stop')));
      if (ended(d) && d.summary.disputed.length) actions.append(button('我来裁决', () => { details.open = true; list.querySelector('button')?.focus(); }));
    }
    hint.textContent = [d.reasonText, d.held, d.notice].filter(Boolean).join(' · ');
    hint.hidden = !hint.textContent;
    summary.textContent = `${ended(d) ? '审阅汇总' : '争议清单'} · ${d.disputes?.length || 0} 条${d.summary.disputed.length ? ` · 待你裁决 ${d.summary.disputed.length}` : ''}`;
    const nextIssues = JSON.stringify([d.summary, ended(d), busy]);
    if (issuesKey === nextIssues) return;
    issuesKey = nextIssues;
    list.replaceChildren();
    for (const [key, label] of GROUPS) {
      const items = d.summary[key] || [];
      if (!items.length) continue;
      list.append(h('h4', label));
      for (const item of items) {
        const row = h('div.debate-issue', { dataset: { issue: item.id } }, h('strong', `[${item.id}] ${issueStatus[item.status] || item.status}`), h('p', item.text));
        if (item.notes?.length) row.append(h('details', h('summary', '逐轮依据'), ...item.notes.map((n) => h('p', `第 ${n.round} 轮 · ${{ author: '作者', reviewer: '审阅方', user: '你' }[n.by] || n.by} · ${n.verb}：${n.text || ''}`))));
        if (key === 'disputed' && ended(d)) row.append(button('接受', () => act('verdict', { rules: [{ id: item.id, verdict: 'accept' }] }), '.debate-accept'), button('驳回', () => act('verdict', { rules: [{ id: item.id, verdict: 'reject' }] }), '.debate-reject'));
        list.append(row);
      }
    }
    if (!d.disputes?.length) list.append(h('p', '还没有争议条目。未标记的回复会保留提示，不推断它的意思。'));
  }
  update(d);
  return { el, update, hostID: d.hostID, id: d.id };
}

addSettingsSection('automation', () => {
  const hostID = activeHostID(), api = apiFor(hostID);
  const root = h('div.set-group.debate-settings', h('h3', '对抗审阅默认设置'));
  const error = h('p.debate-error', { role: 'status' });
  async function load() {
    root.replaceChildren(h('h3', '对抗审阅默认设置'), error);
    try {
      const config = fields(await api.debateSettings(), '（全局默认）');
      const save = h('button.btn.sm', { type: 'button', onclick: async () => {
        save.disabled = true;
        try { await api.setDebateSettings(config.value()); error.textContent = '已保存；之后发起时使用这些默认值'; }
        catch (e) { error.textContent = '保存失败：' + e.message; }
        finally { save.disabled = false; }
      } }, '保存对抗审阅默认设置');
      root.append(h('p', '每次发起都可覆盖。作者在审阅中直接修改，审阅方始终只读。'), config.el, save);
    } catch (e) { error.textContent = '读取失败：' + e.message; root.append(h('button.btn.sm', { type: 'button', onclick: load }, '重试')); }
  }
  void load();
  return root;
});
