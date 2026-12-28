import { copyText } from './clipboard.js';
// Team orchestration (docs/api.md v1.23, borrowed from herdr-hybrid):
// 「设置 › Agent › 团队角色」 edits the role table and checks CLI connectivity; the
// Agents drawer shows each background task as a card (process state, the
// worker's JSON report, the send/again chain); 「在终端旁查看」 opens a
// read-only pane next to the agent's terminal that scrolls the task's
// transcript live.
import { Terminal } from '/vendor/xterm/xterm.mjs';
import { SearchAddon } from './termsrch-addon.js';
import { OverlayScrollbarFitAddon } from './term-fit.js';
import { closeTerminalSearch } from './termsrch.js';
import { HIGHLIGHT_LIMIT } from './termsrch-model.js';
import { h, put, icon, bus, basename, cliLogo } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { app, focusRef, stillFocused } from './state.js';
import { navigationIntent } from './navigation.js';
import { bindXtermTheme } from './term-scheme.js';
import { addSettingsSection } from './settings.js';
import { memberExtras, memberOrder, teamHeaderExtras, contextOfRun, openChange } from './agents.js';
import { memberModel, teamMembers, teamExecutionById } from './team-search-model.js';
import { openAction, reportedScope } from './changes-model.js';
import { registerPaneType, addPane, revealPane, notePaneFocus, paneOf, allPanes, focusTerminal, visiblePane, closePane } from './terminals.js';
import { createPaneCloseButton } from './pane-close.js';
import { toast, modal, confirmDialog, contextMenu, toastError } from './ui.js';
import { sourceLabel, sessionHomeLabel, levelBlocked } from './clis.js';
import { addCliDialog } from './add-cli.js';
import { refreshProfiles, editProfile } from './profiles-cache.js';
import { previewArtifact } from './images.js';
import { queuedMessage } from './delivery-model.js';
import { sendSummary } from './multisend-model.js';
import * as T from './team-model.js';
import { memberReportComparison } from './task-report-comparison.js';
import { preflightLines } from './board-model.js';
import { LEDGER_STATUS, ledgerChange, ledgerFields, splitDraft, splitParts, splitRefusal, turnIndexOf, historyQuery } from './ledger-model.js';
import { openSessions } from './sessions.js';
import { deliver } from './delivery.js';
import { AUTONOMY, AUTONOMY_FIELD, autonomyLabel } from './autonomy.js';
import { showError, errorView } from './error-detail.js';
import { errorLine } from './error-model.js';
import { drafted, keepDraft, dropDraft } from './draft.js';
import { failureContext } from './failure-diagnostics-model.js';
import { progressExtras } from './tasks.js';
import { unseenIn, markSeen } from './seen-all.js';
import { createVisiblePoller, bindPageVisibility } from './polling.js';
import './model-tiers.js';

// ---------- settings: roles ----------
function rolesSection() {
  // The section reads and saves the host it was opened for (L1).
  const host = activeHostID(), hostApi = apiFor(host);
  const box = h('div.set-group', { role: 'group', 'aria-labelledby': 'team-roles-h' }, h('h3#team-roles-h', '团队角色'),
    h('p.team-note', '角色定义职责与权限，Lead 另按任务难度从「模型档位」选 CLI 和模型，用 argo task start --role <角色> --tier <档位ID> 派发。派发时读当前表；实现与评审使用独立会话，优先不同 CLI。'));
  const body = h('div', h('div.team-msg', '正在读取…'));
  box.append(body);
  let roles = [], profiles = [], custom = false, msg = null, saving = false, sending = false, isolation = '';
  let draftVersion = 0;
  let undo = null, undoTimer = null; // FT46-03: the table 「恢复默认」 replaced
  const known = () => new Set([...profiles.flatMap((p) => [p.name, p.command]),
    ...roles.filter((r) => r.profile && profiles.some((p) => p.name === r.profile)).map((r) => r.cli)]);
  const load = async () => {
    try {
      const [r, p] = await Promise.all([hostApi.roles(), refreshProfiles(host)]);
      profiles = p || []; roles = T.editRoles(r.roles || []); custom = !!r.custom; isolation = r.isolation || '';
      msg = null;
    } catch (e) { msg = { text: '读取失败：' + errorLine(e), cls: 'err' }; }
    render();
  };
  const field = (i, key, el) => {
    // The full value as a tooltip: narrow inputs would otherwise cut it off.
    const tip = () => { el.title = el.tagName === 'SELECT' ? el.selectedOptions[0]?.textContent || '' : el.value; };
    tip();
    el.addEventListener(el.tagName === 'SELECT' ? 'change' : 'input', () => {
      draftVersion++;
      roles[i][key] = el.value;
      if (key === 'cli') {
        const p = profiles.find((p) => p.name === el.value);
        roles[i].profile = p?.name || ''; roles[i].available = p?.available ?? false;
      }
      msg = null; tip(); renderMsg();
    });
    return el;
  };
  const msgEl = h('div.team-msg', { role: 'status', 'aria-live': 'polite' });
  const renderMsg = () => {
    const warn = T.sameCliWarning(roles);
    const m = msg || (warn ? { text: warn, cls: 'warn' } : { text: custom ? '' : '当前是默认角色表（还没保存过）', cls: '' });
    msgEl.className = 'team-msg' + (m.cls ? ' ' + m.cls : '');
    msgEl.textContent = m.text;
    if (undo && m.undo) msgEl.append(' ', h('button.btn.sm', { type: 'button', title: '写回恢复默认之前的角色表', onclick: undoReset }, '撤销'));
    // FT150-02: a running Leader keeps the table it started with.
    const leaders = m.leaders && activeHostID() === host ? T.liveLeaders(app.agents?.values()) : [];
    if (leaders.length) msgEl.append(h('span', ` · ${T.rolesNotice(leaders.length)} `),
      h('button.btn.sm', { type: 'button', disabled: sending || undefined, title: '给每个正在跑的主 Agent 发一条只含新角色表的说明（正忙的排队，不打断）', onclick: () => tellLeaders(leaders) }, '发给它们'));
  };
  const visibleBox = () => activeHostID() === host && box.isConnected && !box.closest?.('[hidden]');
  const tellLeaders = async (leaders) => {
    if (sending || !visibleBox()) return;
    const focus = focusRef();
    sending = true;
    renderMsg();
    const stillHere = () => stillFocused(focus) && visibleBox();
    try {
      let table;
      try { table = (await hostApi.runLeadPrompt(leaders[0].run)).roles; }
      catch (e) { if (stillHere()) msg = { text: '读取角色表失败：' + errorLine(e), cls: 'err' }; return; }
      if (!stillHere()) return;
      const all = [];
      for (const a of leaders) {
        if (!stillHere()) return;
        all.push({ key: a.run, run: a.run, r: await deliver({ run: a.run, hostID: host, valid: stillHere, text: T.rolesMessage(table), submit: true, source: 'roles', when: 'auto', focus: false, notify: false }) });
      }
      if (!stillHere()) return;
      const summary = sendSummary(all, run => run);
      msg = { text: summary.state, cls: all.every(x => x.r.ok && !x.r.unknown && !x.r.pasted && (!x.r.native || x.r.native.state === 'accepted')) ? '' : 'warn' };
    } finally {
      sending = false;
      if (box.isConnected) renderMsg();
    }
  };
  const save = async () => {
    const version = draftVersion;
    const list = T.cleanRoles(roles);
    const bad = T.roleProblem(list, known());
    if (bad) { msg = { text: bad.message, cls: 'err' }; render(); body.querySelector(`[data-row="${bad.index}"][data-field="${bad.field}"]`)?.focus(); return; }
    saving = true; render();
    try {
      const r = await hostApi.saveRoles(list); custom = true;
      if (version === draftVersion) {
        roles = T.editRoles(r.roles);
        msg = { text: '已保存', cls: '', leaders: true };
      } else msg = { text: '已保存提交时的角色表；之后的修改还未保存', cls: 'warn', leaders: true };
    } catch (e) {
      msg = { text: (version === draftVersion ? '保存失败：' : '保存提交时的角色表失败（之后的修改仍保留）：') + errorLine(e), cls: 'err' };
    }
    saving = false; render();
  };
  const adoptSuggestions = async () => {
    roles = T.adoptRoleSuggestions(roles);
    await save();
  };
  const undoReset = async () => {
    const back = undo;
    if (!back) return;
    undo = null; clearTimeout(undoTimer);
    try { const r = await hostApi.saveRoles(back); roles = T.editRoles(r.roles); custom = true; msg = { text: '已撤销：恢复为之前的角色表', cls: '', leaders: true }; }
    catch (e) { undo = back; msg = { text: '撤销失败：' + errorLine(e), cls: 'err', undo: true }; }
    render();
  };
  const preview = async () => {
    let d;
    try { d = await hostApi.defaultRoles(); } catch (e) { if (visibleBox()) { msg = { text: '读取默认角色表失败：' + errorLine(e), cls: 'err' }; renderMsg(); } return; }
    if (!visibleBox()) return;
    modal({ title: '默认角色表（只看，不会改动）', center: true,
      body: h('table.role-table', h('caption.sr-only', '默认角色表'),
        h('thead', h('tr', ...['角色', 'CLI', '自主级别', '用途'].map((t) => h('th', { scope: 'col' }, t)))),
        h('tbody', (d.roles || []).map((r) => h('tr', h('td', r.name), h('td', r.cli), h('td', autonomyLabel(r.autonomy)), h('td', r.desc))))),
      buttons: [{ label: '关闭', value: null }] });
  };
  const reset = async () => {
    // BG106-01: ask first; the server renames roles.json to a backup.
    if (!await confirmDialog('恢复默认角色表？', '当前的角色表会换成内置的表，原来的 roles.json 改名留底（roles.json.bak-<时间>）。', { ok: '恢复默认', danger: true })) return;
    const before = T.resetUndo(roles, custom);
    try {
      const r = await hostApi.resetRoles(); roles = T.editRoles(r.roles); custom = false;
      undo = before; clearTimeout(undoTimer);
      const kept = r.backup ? `，原表留底为 ${basename(r.backup)}` : '';
      msg = { text: `已恢复默认角色表${kept}${before ? '（15 秒内可以撤销）' : ''}`, cls: '', undo: !!before, leaders: true };
      if (before) undoTimer = setTimeout(() => { undo = null; if (msg?.undo) { msg = { text: '已恢复默认角色表' + kept, cls: '' }; renderMsg(); } }, T.RESET_UNDO_MS);
    }
    catch (e) { msg = { text: '恢复失败：' + errorLine(e), cls: 'err' }; }
    render();
  };
  function render() {
    body.textContent = '';
    if (!profiles.length && !roles.length) { body.append(msgEl); renderMsg(); return; }
    const groups = T.roleClis(profiles);
    const table = h('table.role-table', h('caption.sr-only', '团队角色表'),
      h('thead', h('tr', h('th', { scope: 'col' }, '角色'), h('th', { scope: 'col' }, 'CLI'), h('th', { scope: 'col' }, AUTONOMY_FIELD), h('th', { scope: 'col' }, '用途'), h('th', { scope: 'col', title: '这个角色的任务汇报完成后，Argo 在任务目录里自己跑一次的命令（可选；仓库默认优先）' }, '复核命令'), h('th', { scope: 'col' }, h('span.sr-only', '删除')))));
    const tb = h('tbody');
    roles.forEach((r, i) => {
      const bad = T.roleProblem([r], null);
      const selected = profiles.find((p) => p.name === r.profile) || profiles.find((p) => p.name === r.cli) || profiles.find((p) => p.command === r.cli);
      const cli = h('select', { 'aria-label': `角色 ${r.name || i + 1} 的 CLI`, dataset: { row: i, field: 'cli' } },
        r.cli && !selected ? h('option', { value: r.cli, selected: true }, `${r.cli}（不在 CLI 列表里）`) : null,
        ...groups.map((g) => h('optgroup', { label: g.label }, g.items.map((p) => h('option', { value: p.name, selected: p.name === selected?.name }, p.available === false ? `${p.name}（未安装）` : p.name)))));
      const au = h('select', { 'aria-label': `角色 ${r.name || i + 1} 的${AUTONOMY_FIELD}`, dataset: { row: i, field: 'autonomy' } },
        AUTONOMY.map((a) => h('option', { value: a.id, selected: a.id === r.autonomy, title: a.hint }, a.label)));
      const fixedPermission = h('span.fixed-permission', { hidden: true }, '权限固定');
      const permissionProblem = h('div.permission-problem', { role: 'alert', hidden: true });
      const paintPermission = () => {
        const p = profiles.find((p) => p.name === r.profile) || profiles.find((p) => p.name === r.cli) || profiles.find((p) => p.command === r.cli);
        fixedPermission.hidden = !p?.fixedPermission;
        fixedPermission.title = p?.fixedPermission || '';
        const blocked = p && levelBlocked(p, r.autonomy);
        const candidates = r.suggest?.length ? '；建议：' + r.suggest.map((s) => s.cli + (s.problem ? '（需处理）' : '')).join('、') : '；请选择或安装 CLI';
        const missing = !p ? `未找到 CLI「${r.cli}」${candidates}` : p.available === false ? `CLI「${r.cli}」未安装${candidates}` : '';
        const problem = blocked || missing;
        permissionProblem.hidden = !problem;
        permissionProblem.textContent = problem ? `需处理：${problem}` : '';
        permissionProblem.title = (r.suggest || []).filter((s) => s.problem).map((s) => `${s.cli}：${s.problem}`).join('\n');
        cli.setAttribute('aria-invalid', problem ? 'true' : 'false');
      };
      tb.append(h('tr',
        h('td.nm', field(i, 'name', h('input', { type: 'text', value: r.name, maxlength: 32, spellcheck: 'false', 'aria-label': `第 ${i + 1} 个角色名`, 'aria-invalid': bad?.field === 'name' ? 'true' : 'false', dataset: { row: i, field: 'name' } }))),
        h('td.cli', field(i, 'cli', cli), fixedPermission, permissionProblem),
        h('td.au', field(i, 'autonomy', au)),
        h('td.ds', field(i, 'desc', h('input', { type: 'text', value: r.desc, maxlength: 200, 'aria-label': `角色 ${r.name || i + 1} 的用途`, dataset: { row: i, field: 'desc' } }))),
        h('td.ck', field(i, 'check', h('input', { type: 'text', value: r.check || '', maxlength: 500, spellcheck: 'false', placeholder: '复核命令（可选）', 'aria-label': `角色 ${r.name || i + 1} 的复核命令`, dataset: { row: i, field: 'check' } }))),
        h('td.x', h('button.icon-btn', { type: 'button', title: '删除这个角色', 'aria-label': `删除角色 ${r.name || i + 1}`, onclick: () => { draftVersion++; roles.splice(i, 1); msg = null; render(); } }, icon('x')))));
      cli.addEventListener('change', paintPermission);
      au.addEventListener('change', paintPermission);
      paintPermission();
    });
    table.append(tb);
    put(body, table,
      h('div.team-actions',
        h('button.btn.sm', { type: 'button', onclick: () => { draftVersion++; roles.push({ name: '', cli: groups[0]?.items[0]?.name || '', desc: '', autonomy: 'full' }); msg = null; render(); body.querySelector(`[data-row="${roles.length - 1}"][data-field="name"]`)?.focus(); } }, icon('plus'), '添加角色'),
        h('button.btn.sm.primary', { type: 'button', disabled: saving, onclick: save }, saving ? '保存中…' : '保存'),
        roles.some((r) => r.available === false && r.suggest?.some((s) => !s.problem)) ? h('button.btn.sm', {
          type: 'button', disabled: saving, title: '为不可用角色采用第一项无需处理的建议后保存，权限级别保持当前选择', onclick: adoptSuggestions,
        }, '采用建议并保存') : null,
        custom ? h('button.btn.sm', { type: 'button', title: '换成内置的角色表（先确认，原表改名留底）；之后 15 秒内可以撤销', onclick: reset }, '恢复默认') : null,
        h('button.btn.sm', { type: 'button', title: '只看内置的默认角色表，不改动当前的表', onclick: preview }, '先看看默认表'),
        msgEl),
      h('p.team-note', AUTONOMY.map((a) => `${a.label}：${a.hint}`).join('；')),
      // append(null) would print 「null」 on a host that isolates tasks
      isolation ? h('p.team-note.warn', T.isolationNote(isolation)) : '');
    renderMsg();
  }
  load();
  return box;
}

// ---------- settings: CLI connectivity ----------
function cliSection() {
  const host = activeHostID();
  const hostApi = apiFor(host);
  const box = h('div.set-group', { role: 'group', 'aria-labelledby': 'team-cli-h' }, h('h3#team-cli-h', 'Agent CLI'),
    h('p.team-note', '全部发现项：PATH 上的公开 CLI、包装脚本、登录 shell 的 alias、实际用过的命令和手动配置。隐藏后不在新会话和启动菜单里显示。'),
    h('p.team-note', '会话目录按声明的 native_home 优先，否则使用引擎默认目录。wrapper 改了 CLAUDE_CONFIG_DIR / CODEX_HOME 时要填写 native_home（例如 wrapper 把会话写到 ~/.my-claude，就填 ~/.my-claude）。'));
  const actions = h('div.cli-actions',
    h('button.btn.sm', { type: 'button', onclick: () => addManual() }, '手动添加…'));
  const list = h('div.cli-list', { role: 'list', 'aria-label': 'Agent CLI' }, h('div.team-msg', '正在读取…'));
  box.append(actions, list);
  const results = new Map();
  const busy = new Set();
  let profiles = [];
  const render = (next) => {
    if (next) profiles = next;
    list.textContent = '';
    if (!profiles.length) { list.append(h('div.team-msg', '没有发现 Agent CLI；可以手动添加一个命令。')); return; }
    for (const p of profiles) {
      const r = results.get(p.name);
      const canPing = !p.hidden && p.available !== false && (p.engine === 'claude' || p.engine === 'codex');
      const ping = async () => {
        busy.add(p.name); render();
        try { results.set(p.name, await hostApi.pingCli(p.name)); }
        catch (e) { results.set(p.name, { ok: false, ms: 0, error: errorLine(e) }); }
        busy.delete(p.name); render();
      };
      const fallback = p.fallbackModels || [];
      const editFallback = () => {
        const input = h('input.text', { value: fallback.join(', '), placeholder: '例如 claude-sonnet-5-5，可留空', 'aria-label': '备用模型', spellcheck: 'false' });
        modal({
          title: `${p.name} 的备用模型`, center: true,
          body: h('div', h('div.form-row', h('label', '备用模型'), input),
            h('p.team-note', '可选，逗号分隔，按顺序尝试。只在主模型过载或不可用时生效，每轮开头会再试主模型。模型名照你填的传给 CLI，留空即不用。')),
          buttons: [{ label: '取消', value: null }, { label: '保存', primary: true, onClick: () => T.fallbackList(input.value) }],
        }).then(async (v) => {
          if (!v) return;
          try { render(await editProfile(host, { action: 'fallback', command: p.command, fallbackModels: v })); toast(v.length ? '已设置备用模型' : '已清除备用模型'); }
          catch (e) { toastError('未保存：', e); }
        });
      };
      const toggle = async () => {
        try { render(await editProfile(host, { action: p.hidden ? 'show' : 'hide', command: p.command })); }
        catch (e) { toastError((p.hidden ? '显示' : '隐藏') + '失败：', e); }
      };
      list.append(h('div.cli-row' + (p.hidden ? '.hidden' : ''), { role: 'listitem' },
        cliLogo(p.command, p.engine), h('span.nm', p.name), h('span.cmd', p.command),
        h('span.home', { title: '恢复、分叉、切换 CLI 和技能可见性使用的会话目录' }, `会话目录：${sessionHomeLabel(p.sessionHome, p.sessionHomeSource)}`),
        h('span.src', { title: '发现来源' }, sourceLabel(p.source)),
        h('span.res' + (r ? (r.ok ? '.ok' : '.bad') : ''), { role: 'status', title: r ? T.pingText(r) : '' },
          busy.has(p.name) ? '正在等回复…' : r ? T.pingText(r) : p.available === false ? '未安装' : ''),
        p.engine === 'claude' ? h('button.btn.sm', { type: 'button', title: fallback.length ? '备用模型：' + fallback.join(', ') : '主模型过载或不可用时自动换的模型', 'aria-label': `${p.name} 的备用模型`, onclick: editFallback }, fallback.length ? '备用：' + fallback.join(', ') : '备用模型') : null,
        canPing ? h('button.btn.sm', { type: 'button', disabled: busy.has(p.name), 'aria-label': `测 ${p.name} 的连通（会消耗少量额度）`, onclick: ping }, '测连通') : null,
        h('button.btn.sm', { type: 'button', 'aria-label': `${p.hidden ? '显示' : '隐藏'} ${p.name}`, onclick: toggle }, p.hidden ? '显示' : '隐藏')));
    }
  };
  const addManual = () => { addCliDialog(host).then((list) => { if (list) render(list); }); };
  refreshProfiles(host).then(render, (e) => { list.textContent = ''; list.append(h('div.team-msg.err', errorView(e, '读取失败：'))); });
  return box;
}
addSettingsSection('agent', rolesSection);
addSettingsSection('agent', cliSection);

// ---------- requirement ledger (v1.33) ----------
// The team card header shows 待办 N; clicking opens a compact dialog, never a
// permanent panel. Status edits go through PATCH /api/agents/{run}/ledger/{item}.
function ledgerPill(p, d) {
  if (!d?.ledger) return null;
  const n = d.ledger.open || 0;
  return h('button.ledger-pill', {
    type: 'button',
    title: '用户要求台账：点击逐条查看和修改状态',
    'aria-label': `需求台账，待办 ${n} 项`,
    onclick: (e) => { e.stopPropagation(); openLedger(p); },
  }, n > 0 ? `待办 ${n}` : '台账');
}

// FT159-01: the item's original words in the Lead terminal, located the way
// the user-message rail does it (AgentRail turns/locate/jumpTo, unchanged).
// Located: the dialog closes and the terminal scrolls there. Not located:
// the row says so and offers the session history instead of a guess.
async function locateOriginal(item, close, showHint, offerHistory) {
  const lead = app.agents.get(item._run);
  const rail = lead?.terminal ? paneOf(lead.terminal)?.rail : null;
  if (!rail) { showHint('Lead 的终端不在这个页面里，没法在终端里定位'); offerHistory(); return false; }
  if (!rail.turnsLoaded) await rail.loadTurns();
  const index = turnIndexOf(rail.turns, item);
  const row = index < 0 ? null : rail.locate(index);
  if (row === null) { showHint(index < 0 ? '原话已不在终端缓冲里' : rail.notFoundText()); offerHistory(); return false; }
  close();
  focusTerminal(lead.terminal);
  rail.jumpTo(row);
  return true;
}

function ledgerRow(item, refresh, hostApi, close = () => {}) {
  const status = h('select.ledger-status', { 'aria-label': `台账 ${item.id} 的状态` },
    LEDGER_STATUS.map((x) => h('option', { value: x.id, selected: x.id === item.status }, x.label)));
  const summary = h('span.ledger-sum', { title: item.text || item.summary }, item.summary);
  const hint = h('div.ledger-hint', { role: 'status' });
  const fields = h('div.ledger-fields');
  const extra = h('div.ledger-extra');
  const offerHistory = () => extra.replaceChildren(h('button.btn.sm', { type: 'button', title: '在历史会话里搜这句原话',
    onclick: () => { close(); openSessions({ query: historyQuery(item) }); } }, '在历史会话里打开'));
  const locate = item.nativeId ? h('button.btn.sm', { type: 'button', title: '关掉台账，在 Lead 终端里滚到这条原话',
    'aria-label': `在终端里定位台账 ${item.id} 的原话`, onclick: () => locateOriginal(item, close, showHint, offerHistory) }, '定位原话') : null;
  // FT159-02: split one message item into its requirements (loomd ledger split).
  const openSplit = () => {
    const refused = splitRefusal(item);
    if (refused) { showHint(refused); return; }
    const box = h('textarea.text.ledger-split', { rows: '4', 'aria-label': `台账 ${item.id} 拆成的几条，每行一条` }, splitDraft(item.text || item.summary));
    let busy = false;
    const go = async () => {
      if (busy) return;
      const parts = splitParts(box.value);
      const why = splitRefusal(item, parts);
      if (why) { showHint(why); return; }
      busy = true; showHint('');
      try { await hostApi.splitLedgerItem(item._run, item.id, parts); await refresh(); }
      catch (e) { busy = false; showHint('拆分失败：' + errorLine(e)); }
    };
    extra.replaceChildren(box, h('div.ledger-split-acts',
      h('button.btn.sm.primary', { type: 'button', onclick: go }, '拆分'),
      h('button.btn.sm', { type: 'button', onclick: () => { extra.replaceChildren(); showHint(''); } }, '取消')));
    box.focus?.();
  };
  const split = item.status === 'superseded' ? null : h('button.btn.sm', { type: 'button', title: '把这条按行拆成几条，原条目标为被取代',
    'aria-label': `拆分台账 ${item.id}`, onclick: openSplit }, '拆分…');
  const out = h('div.ledger-row', { role: 'listitem', dataset: { item: item.id } },
    h('div.ledger-line',
      h('span.ledger-id', item.id + (item.parent ? `（拆自 ${item.parent}）` : '')),
      summary, locate, split, status),
    fields, extra, hint);
  const evidence = h('input.text', { type: 'text', value: item.evidence || '', placeholder: '证据（文字）', 'aria-label': `台账 ${item.id} 的完成证据` });
  const task = h('input.text', { type: 'text', value: item.task || '', placeholder: '任务 id', spellcheck: 'false', 'aria-label': `台账 ${item.id} 的完成任务 id` });
  const reason = h('input.text', { type: 'text', value: item.reason || '', placeholder: '原因', 'aria-label': `台账 ${item.id} 的原因` });
  const by = h('input.text', { type: 'text', value: item.supersededBy || '', placeholder: '取代项，如 3', spellcheck: 'false', 'aria-label': `台账 ${item.id} 的取代项` });
  let saving = false;
  const trimVal = (v) => (typeof v === 'string' ? v.trim() : '');
  const showHint = (text) => { hint.textContent = text; hint.className = 'ledger-hint' + (text ? ' err' : ''); };
  const save = async () => {
    if (saving) return;
    const values = { evidence: evidence.value, task: task.value, reason: reason.value, supersededBy: by.value };
    if (status.value === item.status && ledgerFields(status.value).every((k) => trimVal(values[k]) === trimVal(item[k]))) {
      showHint('');
      return;
    }
    let body;
    try {
      body = ledgerChange(status.value, values);
    } catch (e) { showHint(errorLine(e)); return; }
    showHint('');
    saving = true;
    try { await hostApi.setLedgerItem(item._run, item.id, body); await refresh(); }
    catch (e) { showHint('保存失败：' + errorLine(e)); saving = false; }
  };
  const bind = (input) => {
    input.addEventListener('keydown', (e) => { if (e.key === 'Enter') { e.preventDefault(); save(); } });
    input.addEventListener('blur', (e) => {
      if (e?.relatedTarget && fields.contains(e.relatedTarget)) return;
      save();
    });
    input.addEventListener('input', () => showHint(''));
  };
  for (const input of [evidence, task, reason, by]) bind(input);
  const drawFields = () => {
    fields.textContent = '';
    showHint('');
    if (status.value === 'done') fields.append(evidence, task);
    else if (status.value === 'declined') fields.append(reason);
    else if (status.value === 'superseded') fields.append(reason, by);
  };
  status.addEventListener('change', () => {
    if (!ledgerFields(status.value).length) { fields.textContent = ''; save(); }
    else drawFields();
  });
  drawFields();
  return out;
}

// One draft per pane survives closing the ledger while a request is pending.
// Once submitted, retries retain the exact payload and existing attempt id.
export function ledgerDispatchForm(p, items, hostApi, handlers) {
  if (p.ledgerDispatchDraft) {
    p.ledgerDispatchDraft.handlers = handlers;
    return p.ledgerDispatchDraft.element;
  }
  const scope = { hostID: p.hostID || activeHostID(), wsID: p.agent?.ws };
  const current = () => !p.disposed && stillFocused(scope);
  const draft = p.ledgerDispatchDraft = { items: items.map((it) => it.id), handlers, pending: false,
    attempt: 'ld-' + Date.now().toString(36) + '-' + Math.random().toString(36).slice(2) };
  const prompt = h('textarea.text.ledger-split', { rows: '4', 'aria-label': 'Worker执行指令', placeholder: '明确写下 worker 要做什么及验收要求；台账原文只作参考，不会自动执行。' });
  const role = h('select.text', { 'aria-label': 'Worker角色' }, h('option', { value: '' }, '选择角色'));
  const tier = h('select.text', { 'aria-label': 'Worker模型档位' }, h('option', { value: '' }, '选择模型档位'));
  const worktree = h('input', { type: 'checkbox', checked: true, 'aria-label': '在独立工作树执行' });
  const confirmed = h('input', { type: 'checkbox', 'aria-label': '确认执行指令与角色权限' });
  const roleNote = h('p.hint');
  const hint = h('div.ledger-hint', { role: 'status', 'aria-live': 'polite' }, '正在读取当前角色与模型档位…');
  const receipt = h('div.ledger-dispatch-receipt', { role: 'status' });
  let configured = false, roles = [];
  const controls = [prompt, role, tier, worktree, confirmed];
  const showError = (text) => { hint.textContent = text; hint.className = 'ledger-hint err'; };
  const open = () => {
    if (p.ledgerDispatchDraft === draft && !draft.receipt?.associationError) p.ledgerDispatchDraft = null;
    draft.handlers.openExecution(draft.receipt.execution);
  };
  const showReceipt = () => {
    const r = draft.receipt, task = r.execution;
    receipt.replaceChildren(h('p', `负责人：${task.role} / ${task.cli} · 模型：${task.model || 'CLI 默认（模型未知）'} · 状态：${T.stateLabel(task.state)} · ${task.id}`),
      h('button.btn.sm', { type: 'button', onclick: open }, '查看过程'));
    if (r.startError) showError('任务已有执行记录，启动报错：' + r.startError + '。请先查看过程。');
    else if (r.associationError) showError('Worker 已派发，待办关联失败：' + r.associationError + '。可仅补关联，无需重新派发。');
    else { hint.className = 'ledger-hint'; hint.textContent = '已派发并关联；完成状态与证据仍需另行确认。'; }
  };
  const update = () => {
    for (const el of controls) el.disabled = draft.pending || !!draft.payload || !!draft.receipt;
    submit.disabled = !configured || draft.pending || !!draft.receipt;
    submit.textContent = draft.pending ? '正在派发…' : draft.payload ? '重试原请求' : '确认并派发';
    repair.hidden = !draft.receipt?.associationError;
    repair.disabled = draft.pending;
    cancel.disabled = draft.pending || !!draft.receipt?.associated;
    cancel.textContent = draft.receipt ? '关闭' : '取消编辑';
    if (draft.element) {
      if (draft.receipt) draft.element.dataset.draft = 'off';
      else delete draft.element.dataset.draft;
    }
  };
  const send = async () => {
    if (draft.pending || draft.receipt) return;
    if (!current()) { showError('工作区或主机已切换，请回到原团队后操作'); return; }
    if (!draft.payload) {
      if (!configured || !prompt.value.trim() || !role.value || !tier.value || !confirmed.checked) {
        showError('请填写明确指令、选择角色与模型档位，并勾选确认'); return;
      }
      draft.payload = { items: draft.items, prompt: prompt.value.trim(), role: role.value, tier: tier.value, worktree: worktree.checked, confirmed: true };
    }
    draft.pending = true; hint.textContent = ''; update();
    try {
      draft.receipt = await hostApi.dispatchLedgerTask(scope.wsID, p.run, draft.payload, draft.attempt);
      showReceipt();
      if (draft.receipt.associated) await draft.handlers.onLinked();
      bus.emit('agents');
    } catch (e) {
      // These responses explicitly refuse the start; transport ambiguity
      // retains the immutable request for an idempotent retry.
      if (draft.receipt) {
        showError('Worker 已有执行记录，刷新待办失败：' + errorLine(e));
        return;
      }
      if ([400, 403, 404, 409, 502].includes(e.status)) draft.payload = null;
      showError('派发请求未完成：' + errorLine(e) + '。重试将沿用同一请求标识。');
    }
    finally {
      draft.pending = false; update();
      if (draft.receipt?.associated) p.ledgerDispatchDraft = null;
    }
  };
  const submit = h('button.btn.sm.primary', { type: 'button', disabled: true, onclick: send }, '确认并派发');
  const repair = h('button.btn.sm', { type: 'button', hidden: true, onclick: async () => {
    if (draft.pending || !draft.receipt || !current()) return;
    draft.pending = true; update();
    try {
      draft.receipt = await hostApi.linkLedgerTask(scope.wsID, p.run, draft.receipt.execution.id, draft.items);
      showReceipt();
      if (draft.receipt.associated) { await draft.handlers.onLinked(); bus.emit('agents'); }
    } catch (e) { showError('补关联失败：' + errorLine(e)); }
    finally {
      draft.pending = false; update();
      if (draft.receipt?.associated) p.ledgerDispatchDraft = null;
    }
  } }, '仅补关联');
  const cancel = h('button.btn.sm', { type: 'button', onclick: () => {
    if (draft.pending || draft.receipt?.associated) return;
    if (p.ledgerDispatchDraft === draft) p.ledgerDispatchDraft = null;
    draft.element.remove();
  } }, '取消编辑');
  draft.element = h('section.ledger-dispatch', { 'aria-label': '分派待办给worker' }, h('h3', `分派 ${items.length} 项待办`),
    h('ul', items.map((it) => h('li', `[${it.id}] ${it.text || it.summary}`))),
    h('label', '执行指令', prompt), h('div.ledger-fields', h('label', '角色', role), h('label', '模型档位', tier)), roleNote,
    h('label', worktree, ' 在独立工作树执行（基于 Lead 当前提交，未提交改动不包含在内）'),
    h('p.hint', '目录继承当前 Lead；不使用独立工作树时仍执行原有共享写入检查。'),
    h('label', confirmed, ' 我确认上述执行指令及所选角色权限，允许启动 worker。台账原文仅作参考。'),
    h('div.ledger-split-acts', submit, repair, cancel), receipt, hint);
  role.addEventListener('change', () => {
    const chosen = roles.find((r) => r.name === role.value);
    roleNote.textContent = chosen ? `${chosen.desc || ''} · ${autonomyLabel(chosen.autonomy)}：${AUTONOMY.find((a) => a.id === chosen.autonomy)?.hint || ''}` : '';
  });
  Promise.all([hostApi.roles(), hostApi.modelTiers()]).then(([r, t]) => {
    roles = r.roles || [];
    for (const entry of roles) role.append(h('option', { value: entry.name }, `${entry.name} · ${autonomyLabel(entry.autonomy)}`));
    const tiers = (t.tiers || []).filter((entry) => entry.available && !entry.problem);
    for (const entry of tiers) tier.append(h('option', { value: entry.id }, `${entry.id} · ${entry.cli} / ${entry.model || 'CLI 默认（模型未知）'}`));
    configured = roles.length > 0 && tiers.length > 0;
    if (!configured) showError('当前主机没有可用角色或模型档位，请先检查已有配置');
    else hint.textContent = '选择取自当前主机真实配置；提交后由既有引擎校验权限和启动条件。';
    update();
  }).catch((e) => showError('读取角色或模型档位失败：' + errorLine(e)));
  return draft.element;
}

export async function openLedger(p) {
  if (p.ledgerOpening) return;
  p.ledgerOpening = true;
  const run = p.run;
  // The ledger belongs to the run's host (the pane's), whatever host is on screen later (L1).
  const scope = { hostID: p.hostID || activeHostID(), wsID: p.agent?.ws };
  const hostApi = apiFor(scope.hostID);
  const body = h('div.ledger-list', { role: 'list', 'aria-label': '需求台账' });
  const open = h('div.team-msg');
  const selected = new Set();
  const composer = h('div');
  const assignmentButtons = new Map();
  let data = null;
  let locked = false, closeLedger = null;
  const current = () => !locked && !p.disposed && stillFocused(scope);
  const assignedMember = (family) => teamMembers(p).filter((m) => m.task && (m.task.taskID || m.task.id) === family)
    .sort((a, b) => (b.task.round || 0) - (a.task.round || 0))[0];
  // Project the existing feed into mounted labels, keeping ledger edits and
  // the dispatch draft untouched. No ledger read or task state is kept here.
  const updateAssignments = () => {
    if (!current() || !assignmentButtons.size) return;
    const latestByFamily = new Map();
    for (const m of teamMembers(p)) {
      const family = m.task && (m.task.taskID || m.task.id);
      if (!family) continue;
      const prev = latestByFamily.get(family);
      if (!prev || (m.task.round || 0) > (prev.task.round || 0)) latestByFamily.set(family, m);
    }
    for (const [button, family] of assignmentButtons) {
      const m = latestByFamily.get(family);
      const next = m ? `${m.task.role || ''} / ${m.task.cli || m.cli} · ${memberModel(m)} · ${T.stateLabel(m.task.state)} · 查看过程`
        : `任务 ${family} · 查看过程`;
      if (button.textContent !== next) button.textContent = next;
    }
  };
  const openExecution = (link) => {
    if (!stillFocused(scope)) { toast('请回到原主机和工作区后查看任务过程', 'warn'); return; }
    const member = assignedMember(link.family);
    closeLedger?.(null);
    // A fresh execution may precede the Agent feed. Its existing transcript
    // endpoint reads the real task directly, so opening never needs a fake row.
    if (member) p.openMember(member.id);
    else openTaskProcess(link.execution || link.id);
  };
  const showComposer = () => composer.replaceChildren(ledgerDispatchForm(p,
    (data?.items || []).filter((it) => selected.has(it.id)), hostApi, { onLinked: refresh, openExecution }));
  const assign = h('button.btn.sm.primary', { type: 'button', disabled: true, onclick: showComposer }, '分派给 worker…');
  const refresh = async () => {
    if (!current()) return;
    let next;
    try { next = await hostApi.ledger(run); }
    catch (e) { if (current()) body.replaceChildren(h('div.team-msg.err', errorView(e, '读取台账失败：'))); return; }
    if (!current()) return;
    data = next;
    open.textContent = `共 ${data.items.length} 项 · 待办 ${data.open} 项`;
    const active = document.activeElement;
    const heldFocus = active && body.contains(active) ? {
      label: active.getAttribute?.('aria-label') || '',
      item: active.closest?.('.ledger-row')?.dataset?.item || '',
      assignment: !!active.classList?.contains?.('ledger-assignment'),
    } : null;
    assignmentButtons.clear();
    body.replaceChildren(...data.items.map((it) => {
      const row = ledgerRow({ ...it, _run: run }, refresh, hostApi, () => closeLedger?.(null));
      if (it.assignment) {
        const button = h('button.btn.sm.ledger-assignment', { type: 'button', onclick: () => openExecution(it.assignment) });
        assignmentButtons.set(button, it.assignment.family);
        row.append(button);
      } else if (['open', 'doing'].includes(it.status)) {
        const pick = h('input', { type: 'checkbox', checked: selected.has(it.id), 'aria-label': `选择台账 ${it.id}`, dataset: { draft: 'off' },
          onchange: () => { if (pick.checked) selected.add(it.id); else selected.delete(it.id); assign.disabled = selected.size === 0; } });
        row.querySelector('.ledger-line').prepend(pick);
      }
      return row;
    }));
    updateAssignments();
    if (heldFocus && (!document.activeElement || document.activeElement === document.body)) {
      const rows = body.querySelectorAll('.ledger-row');
      const targetRow = heldFocus.item ? [...rows].find((r) => r.dataset?.item === heldFocus.item) : null;
      const byAria = heldFocus.label
        ? [...body.querySelectorAll('input, select, button, textarea')].find((el) => el.getAttribute?.('aria-label') === heldFocus.label)
        : null;
      const restore = byAria
        || (heldFocus.assignment && targetRow?.querySelector('.ledger-assignment'))
        || targetRow?.querySelector('.ledger-status');
      restore?.focus?.();
    }
    for (const id of selected) if (!data.items.some((it) => it.id === id && !it.assignment && ['open', 'doing'].includes(it.status))) selected.delete(id);
    assign.disabled = selected.size === 0;
    if (!data.items.length) body.append(h('div.team-msg', '还没有用户消息。主 Agent 收到真实用户消息后会自动记在这里。'));
    p.detail = { ...(p.detail || {}), ledger: data };
    p.update?.();
    p.render?.();
  };
  const close = () => { locked = true; closeLedger?.(null); };
  p.ledgerView = { update: updateAssignments, close };
  const offHost = bus.on('host', close), offWorkspace = bus.on('workspace', close);
  try {
    await refresh();
    if (!current()) return;
    if (p.ledgerDispatchDraft) showComposer();
    await modal({
      title: '需求台账',
      body: h('div', open, assign, body, composer, h('p.hint', '勾选待办后可分派；一个目标包含多项需求可一起选择，多种目标请先拆分。改状态立即保存，完成仍需证据。')),
      buttons: [{ label: '关闭', value: null }],
      init: (ctl) => {
        const done = ctl.close;
        ctl.close = (v) => { locked = true; done(v); };
        closeLedger = ctl.close;
      },
    });
  } finally {
    locked = true;
    offHost(); offWorkspace();
    delete p.ledgerView;
    p.ledgerOpening = false;
    bus.emit('agents');
  }
}
teamHeaderExtras.push((p, d) => ledgerPill(p, d));
// FT51-02: the finished-unseen Agents of the team's workspace (its rows in
// the sidebar; a card does not name its Lead), each through its own seen
// request. Waiting and failed Agents stay as they are.
teamHeaderExtras.push((p) => {
  const list = app.agentsByWs?.get(p.agent?.ws) || [];
  const n = unseenIn(list).length;
  return n ? h('button.btn.sm.team-seen', { type: 'button', title: `把这个工作区里做完未看的 ${n} 个 Agent 标为已看（等你回答和出错的不动）`, onclick: () => markSeen(list) }, '全部标为已看') : null;
});
// FT150-02: this Leader's session started with an older lead prompt, which a
// resume replays; offer the new text as a message (never sent by itself).
const LEAD_SENT = 'loom.leadPromptSent.';
// A header rebuild shares the original send, including its eventual receipt.
const leadPromptIntents = new Map();
function leadPromptSent(key, hash) {
  const saved = sessionStorage.getItem(key);
  if (saved === hash) return '已发送新版说明';
  try {
    const receipt = JSON.parse(saved);
    return receipt?.hash === hash ? receipt.state : '';
  } catch { return ''; }
}
teamHeaderExtras.push((p, d) => {
  const scope = focusRef(), run = p.run;
  const hostID = p?.hostID || scope.hostID, hostApi = apiFor(hostID);
  const lp = d?.leadPrompt;
  if (!lp) return null;
  const key = LEAD_SENT + run, hash = lp.current;
  let intents = leadPromptIntents.get(key);
  if (!intents) leadPromptIntents.set(key, intents = { next: 0, receipt: null, states: new Map() });
  const id = JSON.stringify([hostID, hash]), intent = intents.states.get(id);
  const saved = (version = hash) => !intents.receipt || intents.receipt.hostID === hostID ? leadPromptSent(key, version) : '';
  const sent = intent?.state || saved();
  const note = h('span.team-msg.warn.lead-stale', { title: `会话启动时 ${lp.started}，现在 ${lp.current}` }, '主 Agent 提示词已更新，这个会话仍是旧版（续接不会更新）');
  if (sent) return h('span.lead-stale-box', note, h('span.team-msg', ' · ' + sent));
  const btn = h('button.btn.sm', { type: 'button', disabled: !!intent, title: '把新版主 Agent 提示词作为一条消息发给它（正忙时排队）', onclick: async () => {
    const owned = () => !p.disposed && p.run === run
      && (p.hostID || scope.hostID) === hostID && stillFocused(scope);
    const current = () => owned() && btn.isConnected;
    if (!current() || btn.disabled || intents.states.has(id) || saved()) return;
    let sendingID = id;
    const sending = { order: ++intents.next, hostID, state: '' };
    intents.states.set(id, sending);
    btn.disabled = true;
    const release = () => {
      if (intents.states.get(sendingID) !== sending) return;
      intents.states.delete(sendingID);
      if (owned()) {
        if (current()) btn.disabled = false;
        else p.render?.();
      }
    };
    let lp;
    try { lp = await hostApi.runLeadPrompt(run); } catch (e) {
      if (current()) toastError('读取新版提示词失败：', e);
      release();
      return;
    }
    if (!current()) { release(); return; }
    // GET may return a newer version than the detail that created this button.
    const payloadID = JSON.stringify([hostID, lp.hash]), prior = intents.states.get(payloadID);
    const priorState = prior?.state || saved(lp.hash);
    if (prior && prior !== sending || priorState) {
      release();
      if (current()) { btn.disabled = true; btn.textContent = priorState || '正在发送…'; }
      return;
    }
    if (payloadID !== sendingID) {
      intents.states.delete(sendingID);
      sendingID = payloadID;
      intents.states.set(sendingID, sending);
    }
    const r = await deliver({ run, text: T.leadPromptMessage(lp.text), submit: true, source: 'lead-prompt', when: 'auto', focus: false, hostID, valid: current });
    if (!r.ok) { release(); return; } // deliver() only permits retry for notSent
    const state = r.delivered ? '已发送新版说明' : sendSummary([{ key: run, run, r }], () => '新版说明').rows[0].text;
    sending.state = state;
    if (!intents.receipt || sending.order > intents.receipt.order) {
      sessionStorage.setItem(key, r.delivered ? lp.hash : JSON.stringify({ hash: lp.hash, state }));
      intents.receipt = sending;
    }
    if (!owned()) return;
    if (current()) btn.textContent = state;
    p.render?.();
  } }, intent ? '正在发送…' : '发一份新版说明');
  return h('span.lead-stale-box', note, ' ', btn);
});

// ---------- task cards ----------
const taskMember = (id) => 'task:' + id;
// UT-03: families whose older rounds are listed, per run; page memory only.
const expandedFamilies = new Set();
memberOrder.push((records, p) => T.orderTeamRecords(records, p?.run, { collapsed: p?.treeCollapsed, expandedFamilies }));
function historyToggle(m, a, refresh) {
  const c = m.task;
  if (m.history || !refresh || !(c.rounds > 1)) return null;
  const key = T.familyKey(a.run, m);
  const open = expandedFamilies.has(key);
  return h('button.btn.sm', {
    type: 'button', 'aria-expanded': open ? 'true' : 'false',
    title: open ? '收起这个任务之前的轮次' : '在下面列出这个任务之前的轮次',
    onclick: (e) => { e.stopPropagation(); if (open) expandedFamilies.delete(key); else expandedFamilies.add(key); refresh(); },
  }, open ? '收起历史' : `历史 ${c.rounds - 1} 轮`);
}
// UT-11: another CLI takes over the family in the same worktree, with a
// handoff of the work so far (loomd task start --again <id> --handoff).
async function handoffDialog(c) {
  const focus = focusRef();
  const hostApi = apiFor(focus.hostID);
  if (!app.profiles?.length) {
    try { await refreshProfiles(focus.hostID); } catch (e) { toastError('读取 Agent 配置失败：', e); return; }
    if (!stillFocused(focus)) return;
  }
  const clis = (app.profiles || []).filter((p) => (p.engine === 'claude' || p.engine === 'codex') && p.available !== false && !p.hidden);
  if (!clis.length) { toast('没有可用的 Claude/Codex 系 CLI', 'warn'); return; }
  const sel = h('select.text', { id: 'handoff-cli', 'aria-label': '接手的 CLI' }, clis.map((p) => h('option', { value: p.name, selected: p.command === c.cli }, p.name)));
  const err = h('div.error-text', { role: 'alert' });
  let busy = false;
  const res = await modal({
    title: '换 CLI 接手', center: true,
    body: h('div', h('p.hint', `在同一个工作树上由另一个 CLI 接着做：它收到原任务书原文、最新一轮的汇报和未完成项、报告文件和目前的改动（git diff --stat），同一份任务书不会作为新任务重放。`),
      h('div.form-row', h('label', { for: 'handoff-cli' }, 'CLI'), sel), err),
    buttons: [{ label: '取消', value: null }, { label: '接手', primary: true, onClick: async () => {
      if (busy) return false;
      busy = true; err.textContent = '正在启动…';
      try { return await hostApi.handoffTask(c.id, sel.value); } catch (e) { busy = false; err.textContent = errorLine(e); return false; }
    } }],
  });
  if (res?.id) toast(`已由 ${res.cli} 接手：${res.id}`);
}
// Shared explicit-send editor. Bind the card's original host/workspace before
// any await; a scope switch expires the intent even if the user switches back.
// Keep pending requests and accepted receipts across card rebuilds. The server
// remains the authority for process state, questions and successor races.
const taskSends = new Map();
const taskSendKey = (c, scope) => JSON.stringify([scope.hostID, scope.wsID, c.id]);
const followupDraftKey = (c, scope) => JSON.stringify(['task-followup', scope.hostID, scope.wsID, c.id]);
const RESUME_TEXT = '上一轮已停止。先检查已经执行过的操作、已有产物和工作树的当前状态，不要重复已经完成的步骤。此前的提交、发布、删除等操作不得默认重放；需要权限或 Lead 决定时发 question 或 blocked 帧。继续完成原任务，完成后按原完成要求发 result 帧。';
const resumeIdentity = (c) => JSON.stringify([c.sessionID, c.profile, c.engine, c.cli, c.model, c.role, c.autonomy, c.workdir, c.autoLimit || 0]);
async function readResumeMember(id, scope, signal) {
  const m = await apiFor(scope.hostID).member(scope.run, taskMember(id), { signal });
  if (m?.id !== taskMember(id) || m.task?.id !== id) throw new Error('读取结果不属于原执行，未续跑');
  return m;
}
function knownTaskSuccessor(c, scope) {
  const key = taskSendKey(c, scope), previous = taskSends.get(key);
  if (previous?.id || previous?.pending) return previous;
  const id = c.next?.[0] || c.retries?.[0] || (c.latest && c.latest !== c.id ? c.latest : '');
  if (!id) return null;
  const receipt = { id, status: 'unknown', bulk: true, discovered: true };
  taskSends.set(key, receipt);
  return receipt;
}
// One transport/receipt boundary for both editors. Only bulk-origin unknown
// outcomes add the read-before-retry interlock to the existing single editor.
async function postTaskSend(c, scope, text, { followupPosted = false, bulk = false, onState, roundName } = {}) {
  const key = taskSendKey(c, scope), previous = taskSends.get(key);
  if (previous?.pending || previous?.id) return null;
  taskSends.set(key, { pending: true, ...(followupPosted ? { followupPosted: true } : {}) }); onState?.();
  try {
    const next = await apiFor(scope.hostID).sendTask(c.id, text, roundName);
    if (!next?.id) throw new Error('续接回执没有新执行ID，请先核对原轮后继');
    const receipt = { ...next, ...(bulk ? { bulk: true } : {}) };
    taskSends.set(key, receipt);
    return receipt;
  } catch (e) {
    if (bulk || previous?.resumeUnconfirmed) taskSends.set(key, { resumeUnconfirmed: true, ...(followupPosted ? { followupPosted: true } : {}) });
    else if (followupPosted) taskSends.set(key, { followupPosted: true });
    else taskSends.delete(key);
    throw e;
  }
}
async function sendTaskDialog(c, scope, { title, text, hint, loadText, evidence, onState, onSent, followupDraft = false, draftOnly = '' }) {
  let cancelled = false, close = null, opened = false, modalCtl = null;
  const current = () => {
    if (activeHostID() !== scope.hostID || app.wsId !== scope.wsID || scope.valid?.() === false) cancelled = true;
    return !cancelled;
  };
  if (!current()) { toast('页面已切换，请在原任务所在的工作区重新打开续接。', 'warn'); return; }
  const hostApi = apiFor(scope.hostID);
  const key = taskSendKey(c, scope);
  const previous = taskSends.get(key);
  if (!draftOnly && previous?.pending) { toast('这个任务的续接请求正在发送，请等待结果。', 'warn'); return; }
  if (!draftOnly && previous?.id) {
    toast(`已续接：${previous.id} · 受理时${T.stateLabel(previous.status)}`);
    if (!previous.bulk) onSent?.(previous); return;
  }
  const cancel = () => { cancelled = true; close?.(null); };
  const offHost = bus.on('host', cancel), offWorkspace = bus.on('workspace', cancel);
  const checkScope = () => { if (!current()) cancel(); };
  const offLayout = bus.on('layout-saving', checkScope), offPanes = bus.on('terminals-changed', checkScope);
  const dispose = (value) => {
    if (!value?.id) cancelled = true;
    offHost(); offWorkspace(); offLayout(); offPanes();
  };
  const sent = (value, background = false) => {
    if (!current() || !value?.id) return;
    toast(`已发给 worker：新一轮 ${value.id} · ${T.stateLabel(value.status)}`);
    bus.emit('agents');
    if (!background) onSent?.(value);
    cancelled = true;
  };
  try {
    if (loadText) {
      try { text = await loadText(hostApi); }
      catch (e) { if (current()) toastError('读取复核结果失败：', e); return; }
    }
    if (!current()) return;
    const draftKey = followupDraft ? followupDraftKey(c, scope) : null;
    const saved = draftKey && drafted(draftKey);
    if (draftOnly && !saved) return;
    const area = h('textarea.text.code', { id: 'check-fix-text', rows: '14', spellcheck: 'false', readonly: !!draftOnly,
      'aria-label': draftOnly ? '暂存的追加要求（只读）' : '发给 worker 的话' }, draftOnly ? saved[0].value : text);
    const roundName = followupDraft ? h('input.text', { id: 'task-round-name', type: 'text', readonly: !!draftOnly,
      placeholder: '留空沿用当前名称', dataset: { localEnter: '1' },
      value: draftOnly ? saved.find(field => field.key === 'task-round-name')?.value || '' : '' }) : null;
    const err = h('div.error-text', { role: 'alert' });
    let busy = false, canStore = followupDraft && !previous?.followupPosted, storeButton = null;
    const canDraft = () => canStore && !taskSends.get(key)?.followupPosted && !taskSends.get(key)?.pending && !taskSends.get(key)?.id;
    const syncStore = () => { if (storeButton) storeButton.disabled = !canDraft() || busy || !area.value.trim(); };
    area.addEventListener('input', syncStore);
    const restore = saved && !draftOnly && canStore ? h('div.draft-restore', h('button.btn.sm', { type: 'button', onclick: () => {
      if (!current() || !canDraft()) return;
      const snapshot = drafted(draftKey);
      if (snapshot) {
        const { first } = modalCtl.restore(snapshot);
        dropDraft(draftKey); restore.remove(); syncStore(); first?.focus();
      }
    } }, icon('back'), '恢复上次没提交的内容')) : null;
    const draftHint = followupDraft ? h('p.hint', '仅当前页面暂存，重载后清除；恢复后仍需点击发送。') : null;
    const store = followupDraft && !draftOnly ? { label: '暂存并关闭', onClick: () => {
      if (!current()) { cancel(); return false; }
      if (!canDraft() || busy || !area.value.trim()) return false;
      keepDraft(draftKey, [{ key: 'check-fix-text', value: area.value }, { key: 'task-round-name', value: roundName.value }]);
      onState?.(); toast('已暂存到当前页面；回到这次执行可恢复，重载后清除。');
      return null;
    } } : null;
    const send = { label: '发送', primary: true, onClick: async () => {
      if (!current()) { cancel(); return false; }
      if (busy || taskSends.get(key)?.pending || taskSends.get(key)?.id) return false;
      if (!area.value.trim()) { err.textContent = '内容为空'; return false; }
      busy = true; err.textContent = '正在发送…';
      // A POST ends draft eligibility for this exact execution on this page,
      // including failure/reopen paths. R2 still owns the submitted editor.
      if (draftKey) { canStore = false; dropDraft(draftKey); restore?.remove(); syncStore(); }
      const followupPosted = !!draftKey || !!taskSends.get(key)?.followupPosted;
      try {
        if (taskSends.get(key)?.resumeUnconfirmed) {
          const fresh = await readResumeMember(c.id, scope);
          if (!current()) { cancel(); return false; }
          const known = knownTaskSuccessor(fresh.task, scope);
          const off = T.bulkResumeReason(fresh.task);
          if (known || off) throw new Error(known?.id ? `原执行已有后继 ${known.id}，请关闭后明确查看` : off || '原执行正在续接');
          if (resumeIdentity(fresh.task) !== resumeIdentity(c)) throw new Error('原会话身份已变化，请重新打开核对');
        }
        const next = await postTaskSend(c, scope, area.value, { followupPosted, onState, roundName: roundName?.value });
        if (!next) { busy = false; err.textContent = '已有续接请求或回执，请先核对'; onState?.(); return false; }
        if (current()) onState?.();
        else cancel();
        return next;
      } catch (e) {
        busy = false;
        if (current()) {
          showError(err, e, e.status ? '续接请求失败：' : '续接结果未确认：');
          if (!e.status) err.append(h('p.hint', '请求可能已受理。请先核对后继任务，再决定是否发送。'));
          onState?.();
        } else cancel();
        return false;
      }
    } };
    const res = await modal({
      title: draftOnly ? '暂存的追加要求' : title, center: true,
      body: h('div', evidence?.(current), h('p.hint', draftOnly || hint), draftHint, restore,
        roundName ? h('div.form-row', h('label', { for: 'task-round-name' }, '新一轮名称（可选）'), roundName) : null, area, err),
      buttons: draftOnly ? [{ label: '关闭', value: null }, { label: '丢弃暂存', onClick: () => {
        if (!current()) { cancel(); return false; }
        dropDraft(draftKey); onState?.(); return null;
      } }] : [{ label: '取消', value: null }, ...(store ? [store] : []), send],
      onLate: (value, { background }) => sent(value, background),
      onDispose: dispose,
      init: (ctl) => {
        opened = true; close = ctl.close; modalCtl = ctl; ctl.box.classList.add('check-fix-dialog');
        if (store) {
          storeButton = [...ctl.box.querySelector('footer').querySelectorAll('button')].find(b => b.textContent === store.label);
          storeButton.title = '仅当前页面暂存，重载后清除；首次发送后不可暂存'; syncStore();
        }
      },
    });
    sent(res);
  } finally { if (!opened) dispose(null); }
}
// FT115-02: keep the server's failed-check text editable, with the same send
// and readable 409 path as an interrupted upstream task.
function fixFromCheckDialog(c, scope) {
  return sendTaskDialog(c, scope, {
    title: '让它按复核结果接着修', loadText: async (hostApi) => (await hostApi.taskCheckFix(c.id)).text,
    hint: `用 task send 续任务 ${c.id} 的同一会话；新一轮照旧带着同一条复核。可以先改这段话。`,
  });
}
function resumeEvidence(m, a, current, scope) {
  const c = m.task;
  const reason = T.failureSummary(c) || c.protocolError || c.reportError || T.stateLabel(c.state);
  const box = h('section', { 'aria-label': '续跑前核对' },
    h('p', '上一轮：', errorView({ message: reason, detail: c.error || c.protocolError })),
    h('p.hint', `CLI：${c.cli} · 模型：${c.model || '沿用原记录'} · ${autonomyLabel(c.autonomy)} · 目录：${c.workdir}`),
    h('h3', '已记录的操作与产物'));
  const steps = (m.process || []).flatMap((item) => item.type === 'steps' ? item.steps || [] : []).slice(-6);
  box.append(steps.length ? h('ul', steps.map((step) => h('li',
    (step.Text || step.text || step.Kind || step.kind || '操作') + (step.failed ? '（失败）' : step.ended ? '（已结束）' : '（未记录结束）'))))
    : h('p.hint', '当前记录没有操作摘要；请先查看完整过程及工作树改动。'));
  if (m.changes?.length) box.append(h('p', '记录的改动：' + m.changes.map((f) => f.path).join('、')));
  if (c.report?.changed?.length) box.append(h('p', 'worker 汇报的改动：' + c.report.changed.join('、')));
  if (c.report?.commits?.length) box.append(h('p', 'worker 汇报的提交：' + c.report.commits.join('、')));
  const actions = h('div.tc-acts', h('button.btn.sm', { type: 'button', onclick: () => { if (current()) openTranscript(c.id, a); } }, '查看完整过程'));
  const refs = [...(c.reportFile ? [{ path: c.reportFile, label: '报告文件' }] : []), ...(c.artifacts || [])];
  for (const f of refs) actions.append(h('button.btn.sm', { type: 'button', title: f.path, onclick: () => {
    if (current()) previewArtifact({ hostID: scope.hostID, ws: scope.wsID, ctx: contextOfRun(a.run), path: T.changedPath(f.path, c.workdir), terminal: a.terminal }).catch((e) => toastError('', e));
  } }, f.label || basename(f.path)));
  box.append(actions);
  return box;
}
function resumeTaskDialog(m, a, scope, callbacks) {
  const c = m.task;
  return sendTaskDialog(c, scope, {
    title: '在原会话续跑',
    text: RESUME_TEXT,
    hint: `在任务 ${c.id} 的原会话继续，保持原任务关联、工作树、模型与权限。原配置不可用时会显示错误；请核对上面的记录后修改提示，点击发送才会续接。`,
    evidence: (current) => resumeEvidence(m, a, current, scope), ...callbacks,
  });
}
async function bulkResumeDialog(pane, a, target) {
  const scope = { hostID: target.hostID, wsID: target.wsID, run: target.run };
  let cancelled = false, busy = false, frozen = null, close = null, submitButton = null;
  const reads = new AbortController();
  const current = () => !cancelled && activeHostID() === scope.hostID && app.wsId === scope.wsID
    && !pane.disposed && pane.run === scope.run;
  const cancel = () => { cancelled = true; reads.abort(); close?.(null); };
  const offHost = bus.on('host', cancel), offWorkspace = bus.on('workspace', cancel);
  const offLayout = bus.on('layout-saving', () => { if (!current()) cancel(); });
  const offPanes = bus.on('terminals-changed', () => { if (!current()) cancel(); });
  const members = pane.agent?.members || pane.detail?.members || [];
  const candidates = [...new Map(members.filter(m => !m.history && m.task?.id && m.task.latest === m.task.id
    && ['failed', 'crashed'].includes(m.task.state)).map(m => [m.task.id, m])).values()];
  const area = h('textarea.text.code', { id: 'bulk-resume-text', rows: '8', 'aria-label': '共同的原会话续跑提示' }, RESUME_TEXT);
  const err = h('div.error-text', { role: 'alert' });
  let bodyEl = null;
  const rows = candidates.map((member, i) => {
    const check = h('input', { type: 'checkbox', id: 'bulk-resume-' + i, disabled: true, dataset: { draft: 'off' }, onchange: () => sync() });
    const meta = h('div'), state = h('p', { role: 'status' }, '正在读取原执行详情…'), actions = h('div.tc-acts');
    return { id: member.task.id, check, meta, state, actions, problem: '', record: null,
      el: h('section', h('label', { for: 'bulk-resume-' + i }, check, member.name || member.task.id), h('p', member.task.id), meta, state, actions) };
  });
  const picked = () => frozen ? frozen.rows : rows.filter(r => r.check.checked);
  function sync() {
    const left = picked().filter(r => !taskSends.get(taskSendKey({ id: r.id }, scope))?.id).length;
    if (submitButton) {
      submitButton.textContent = busy ? '正在逐项续跑…' : frozen ? `续跑剩余${left}项` : `续跑选中${left}项`;
      submitButton.disabled = busy || !left;
    }
    area.readOnly = !!frozen;
    if (bodyEl) {
      if (frozen && !left) bodyEl.dataset.draft = 'off';
      else delete bodyEl.dataset.draft;
    }
  }
  function paint(row) {
    const c = row.record?.task, sent = taskSends.get(taskSendKey({ id: row.id }, scope));
    const off = c ? T.bulkResumeReason(c) : '原执行详情尚不可用';
    row.check.disabled = !!frozen || !!sent?.id || !!sent?.pending || !c || !!off;
    row.meta.replaceChildren(...(c ? [h('p.hint', `Session：${c.sessionID || '未记录'} · profile：${c.profile || '未记录'} · 引擎：${c.engine || '未记录'}`),
      h('p.hint', `CLI：${c.cli || '未记录'} · 模型：${c.model || '未记录（沿用原记录）'} · 角色：${c.role || '未记录'} · 权限：${c.autonomy || '未记录'} · 目录：${c.workdir || '未记录'}`),
      h('p', '原失败：', errorView(T.failureDetail(c))),
      c.autoLimit ? h('p.hint', `原自动续跑预算：${c.autoLimit}；本次发送会按原设置续期，不修改配置。`) : h('p.hint', '原自动续跑预算：0（关闭）'),
      h('details', h('summary', '核对已做操作与产物'), resumeEvidence(row.record, a, current, scope))] : []));
    row.state.textContent = sent?.id ? `${sent.discovered ? '原轮已有后继' : '已受理'}：${row.id} → ${sent.id} · ${T.stateLabel(sent.status)}`
      : sent?.pending ? '原执行正在续接，请等待回执后重新核对'
        : row.problem || (sent?.resumeUnconfirmed ? '上次续接结果未确认；显式重试前会先核对原轮后继'
          : off || '可尝试原会话；远端额度及会话可用性仍由服务器检查');
    row.actions.replaceChildren();
    if (sent?.id) row.actions.append(h('button.btn.sm', { type: 'button', onclick: () => {
      if (!current()) return;
      cancel(); pane.openMember(taskMember(sent.id));
    } }, '查看后继 ' + sent.id));
    else if (row.problem || sent?.resumeUnconfirmed || sent?.pending) row.actions.append(h('button.btn.sm', { type: 'button', onclick: () => {
      if (current() && !busy) readRow(row);
    } }, '核对原执行（只读）'));
    sync();
  }
  async function readRow(row) {
    try {
      const m = await readResumeMember(row.id, scope, reads.signal);
      if (!current()) return;
      row.record = m; row.problem = '';
      knownTaskSuccessor(m.task, scope);
    } catch (e) { if (!current()) return; row.record = null; row.problem = '读取原执行失败：' + errorLine(e); }
    paint(row);
  }
  async function sendSelected() {
    if (busy || !current()) return;
    if (!frozen) {
      const selected = picked();
      if (!selected.length || !area.value.trim()) { err.textContent = '请勾选可续跑成员并填写提示'; return; }
      frozen = { rows: selected, text: area.value, accepted: new Set(), identities: new Map(selected.map(r => [r.id, resumeIdentity(r.record.task)])) };
    }
    busy = true; err.textContent = ''; rows.forEach(paint); sync();
    try {
      for (const row of frozen.rows) {
        if (!current()) return;
        let sent = taskSends.get(taskSendKey({ id: row.id }, scope));
        if (sent?.id) {
          paint(row);
          if (frozen.accepted.has(row.id)) continue;
          throw new Error(`${row.id} 已有后继 ${sent.id}；仅可查看，请关闭后重新选择剩余项`);
        }
        if (sent?.pending) throw new Error(`${row.id} 正在续接，已停止剩余项`);
        try {
          const m = await readResumeMember(row.id, scope, reads.signal);
          if (!current()) return;
          row.record = m;
          sent = knownTaskSuccessor(m.task, scope);
          if (sent?.id || sent?.pending) throw new Error('原执行已有后继或续接请求；仅可核对、查看，不自动发送其余项');
          const off = T.bulkResumeReason(m.task);
          if (off) throw new Error(off);
          if (resumeIdentity(m.task) !== frozen.identities.get(row.id)) throw new Error('原会话身份或预算已变化，请关闭后重新核对');
          row.problem = '正在发送原执行…'; paint(row);
          sent = await postTaskSend(m.task, scope, frozen.text, { bulk: true });
          if (!sent) throw new Error('原执行已有续接请求，请先核对');
          if (!['queued', 'starting', 'running', 'done'].includes(sent.status)) throw new Error(`已记录新执行ID，受理状态为${T.stateLabel(sent.status)}；已停止剩余项`);
          frozen.accepted.add(row.id);
          row.problem = '';
          if (!current()) return; // receipt remains under the original taskSends key
          paint(row);
        } catch (e) {
          row.problem = (taskSends.get(taskSendKey({ id: row.id }, scope))?.resumeUnconfirmed ? '续接结果未确认：' : '未继续：') + errorLine(e);
          if (current()) paint(row);
          throw e;
        }
      }
    } catch (e) { if (current()) showError(err, e, '已停止剩余项：'); }
    finally { busy = false; if (current()) { rows.forEach(paint); sync(); } }
  }
  try {
    if (!current()) return;
    bodyEl = h('div', h('p.hint', '仅当前宿主、工作区和Lead团队；默认全不选。勾选并确认后逐项重读、串行发送；关闭永久取消尚未发送项，已发请求仍可能受理。'),
      h('p.hint', '沿用每项原session、profile、模型、角色、权限与工作树；非零自动续跑预算会按原send语义续期。额度是否恢复由你判断。'),
      ...rows.map(r => r.el), !rows.length ? h('p', '当前团队没有最新失败或崩溃执行') : null, area, err);
    await modal({ title: '选择失败成员续跑', center: true,
      body: bodyEl,
      buttons: [{ label: '关闭', value: null }, { label: '续跑选中0项', primary: true, onClick: () => {
        // Deliberately not a Modal background job: closing cancels the unsent
        // suffix immediately; an already sent request keeps only its receipt.
        sendSelected(); return false;
      } }],
      onDispose: () => { cancelled = true; reads.abort(); },
      init: ctl => {
        close = ctl.close;
        submitButton = [...ctl.box.querySelector('footer').querySelectorAll('button')].find(b => b.textContent === '续跑选中0项'); sync();
        (async () => { for (const row of rows) { if (!current()) return; await readRow(row); } })();
      },
    });
  } finally { cancel(); offHost(); offWorkspace(); offLayout(); offPanes(); }
}
function followupTaskDialog(m, scope, callbacks) {
  const c = m.task;
  return sendTaskDialog(c, scope, {
    title: '继续这项任务', text: '', followupDraft: true,
    hint: `在任务 ${c.id} 的原会话补充要求，沿用原工作树、模型与权限。填写后点击发送才会继续。`,
    evidence: () => h('section', { 'aria-label': '继续的任务' }, h('p', m.name || c.id),
      h('p.hint', `执行：${c.id} · CLI：${c.cli} · 模型：${c.model || '沿用原记录'} · ${autonomyLabel(c.autonomy)} · 目录：${c.workdir}`)),
    ...callbacks,
  });
}
// Cards are rebuilt on every refresh; the open check logs survive it.
const openCheckLogs = new Set();
const openGuards = new Set();
function insertTaskDisclosure(card, content) {
  // Workspace details wrap the header; both layouts insert into the card.
  card.querySelector(':scope > .tc-head, :scope > .tc-execution').after(content);
}
function guardList(c, ctx) {
  const g = c.guard;
  return h('div.tc-guard-list.tc-list', { role: 'list', 'aria-label': '累计工作树待复核文本匹配' },
    h('div.team-msg', '工作树相对 base 的累计改动，可能含历史、接管及前轮内容，并非本轮归因。文本匹配不等于实际跳过测试；有扫描预算，不是完整审查，不改变任务结论。'),
    h('div.team-msg', T.guardCounts(g)),
    g.summary ? h('div.team-msg', `已展示命中中（分类计数）：${g.summary.replace(/^新增 /, '')}`) : null,
    g.error ? h('div.team-msg', `扫描错误：${g.error}`) : null,
    ...(g.hits || []).map((hit) => {
      const path = T.changedPath(hit.path, c.worktree?.path || c.workdir);
      const go = () => bus.emit('code-diff', { ctx, path });
      return h('div.list-row', { role: 'listitem', tabindex: '0', title: `${path}\n查看文件改动`,
        onclick: (e) => { e.stopPropagation(); go(); }, onkeydown: (e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); go(); } } },
      h('span.nm', T.guardRowText(hit)), h('span.sub', hit.text));
    }));
}
function checkLog(c) {
  const log = c.check;
  return h('div.tc-check-log',
    h('pre', (log.tail?.length ? log.tail : ['（没有输出）']).join('\n')),
    log.log ? h('div.team-msg', { title: log.log }, '完整日志：' + log.log) : null);
}
// D76: the user runs a default check the task's own autonomy may not run.
// The dialog names the command and where it runs; the server refuses (409)
// when the task changed since the card was drawn.
async function confirmCheck(c) {
  const hostApi = apiFor(activeHostID());
  const ok = await modal({
    title: '以你的身份运行复核？', center: true,
    body: h('div.tc-confirm',
      h('p', `任务 ${c.id} 的权限档不允许执行命令，所以 Argo 没有自动运行${c.checkSource === 'role' ? '角色' : '仓库'}默认的复核命令。确认后将在任务目录里以你的身份、不经沙箱运行一次：`),
      h('pre', c.check.command),
      h('p.hint', `目录：${c.workdir}。这条命令会执行 worker 可能改过的代码（测试、构建脚本）。`)),
    buttons: [{ label: '取消', value: false }, { label: '运行复核', value: true, primary: true }],
  });
  if (!ok) return;
  try { await hostApi.confirmTaskCheck(c.id, c.check.command); bus.emit('agents'); }
  catch (e) { toastError('没有运行复核：', e); }
}
// BG192-01: give up a check that still waits for its slot; it never runs.
async function cancelCheck(c) {
  const hostApi = apiFor(activeHostID());
  try { await hostApi.cancelTaskCheck(c.id); bus.emit('agents'); toast('已取消排队中的复核'); }
  catch (e) { toastError('没有取消复核：', e); }
}
// FT30-03: ask the task's Lead to rebase it on its base (the list line and
// the detail both offer it).
function syncButton(c, a) {
  const hostApi = apiFor(activeHostID());
  return c.worktree?.distance?.behind > 0 && a?.run ? h('button.btn.sm', {
    type: 'button', title: '给这个任务的 Lead 发一条消息，请它用 argo task send 让任务把分支 rebase 到最新的 base；Argo 不直接改分支',
    onclick: async (e) => {
      e.stopPropagation();
      const btn = e.currentTarget;
      btn.disabled = true;
      try {
        const out = await hostApi.enqueue(a.run, { text: T.syncText(c), submit: true, source: 'task-base', when: 'auto' });
        toast(out.delivered ? `已发给 Lead「${a.title || 'Agent'}」` : queuedMessage(out, a.title || 'Agent'));
      } catch (err) { btn.disabled = false; toastError('发给 Lead 失败：', err); }
    },
  }, icon('send'), '让 Lead 同步到最新 base') : null;
}
// FT29-05: the user's run of the task's check with the fix taken out. The
// dialog names the command and the branch commit; the server refuses (409)
// when either changed, or the task did, since it opened.
async function confirmMutation(c) {
  const focus = focusRef();
  const hostApi = apiFor(focus.hostID);
  let offer;
  try { offer = await hostApi.taskMutation(c.id); } catch (e) { if (stillFocused(focus)) toastError('读取变异验证失败：', e); return; }
  if (!stillFocused(focus)) return;
  if (offer.reason) { toast('不能做变异验证：' + offer.reason, 'warn'); return; }
  const ok = await modal({
    title: '变异验证：去掉修复再跑 check？', center: true,
    body: h('div.tc-confirm',
      h('p', `在临时工作树里取分支 ${offer.branch} 的 ${offer.commit.slice(0, 10)}，把测试文件以外的改动恢复成 base ${offer.base.slice(0, 10)}，再以你的身份运行：`),
      h('pre', offer.command),
      h('p.hint', '测试文件按 _test.*、*.test.*、test_*.py、tests/ 与 testdata/ 目录识别；测试写在源文件里的语言（如 Rust 的 #[cfg(test)]）拆不开。会占一个重活名额（heavy），跑完删除临时工作树。')),
    buttons: [{ label: '取消', value: false }, { label: '开始', value: true, primary: true }],
  });
  if (!ok || !stillFocused(focus)) return;
  try { await hostApi.startTaskMutation(c.id, offer.command, offer.commit); if (stillFocused(focus)) bus.emit('agents'); }
  catch (e) { if (stillFocused(focus)) toastError('没有开始变异验证：', e); }
}
function taskParentItem(m, a, { open, pane }, scope) {
  if (!pane) return null;
  const run = pane.run;
  const parent = T.taskParent(pane.agent?.members || pane.detail?.members || [], m);
  if (!parent) return null;
  const selectedID = String(m.id), parentID = String(parent.id);
  return {
    id: 'task-parent:' + parentID, label: '查看派发者', icon: 'agents', sub: parentID,
    title: `${parent.name || '未命名任务'}\n${parentID}`,
    onClick: () => {
      const members = pane.agent?.members || pane.detail?.members || [];
      const selected = members.find((member) => String(member.id) === selectedID);
      const currentParent = T.taskParent(members, selected);
      if (pane.disposed || pane.run !== run || String(pane.selected) !== selectedID || !stillFocused(scope)
        || !currentParent || String(currentParent.id) !== parentID) {
        toast('派发者或当前团队已变化，未打开其他执行', 'warn');
        return;
      }
      open(currentParent.id);
    },
  };
}
function taskDependencyItem(m, pane, scope) {
  const c = m.task, after = Array.isArray(c.after) ? [...c.after] : [];
  if (!pane || !after.length) return null;
  const run = pane.run, selected = String(m.id), visit = pane.memberOpenIntent;
  const signature = JSON.stringify(after);
  const sameTask = () => stillFocused(scope) && !pane.disposed && pane.run === run
    && String(pane.selected) === selected && pane.memberOpenIntent === visit
    && pane.member?.data?.task?.id === c.id
    && JSON.stringify(pane.member.data.task.after) === signature;
  return {
    label: `查看前置任务（${after.length}）`, icon: 'agents',
    onClick: () => {
      if (!sameTask()) { toast('当前任务或团队已变化，请重新打开前置任务', 'warn'); return; }
      const intent = navigationIntent();
      const current = () => intent() && sameTask();
      let closed = false, ctl = null;
      const body = h('div.tc-confirm');
      const cancel = () => { closed = true; ctl?.close(null, { restoreFocus: false }); };
      const check = () => { if (!closed && current()) return true; cancel(); return false; };
      const offHost = bus.on('host', cancel), offWorkspace = bus.on('workspace', cancel);
      const guard = () => { if (!current()) cancel(); };
      const offLayout = bus.on('layout-saving', guard), offPanes = bus.on('terminals-changed', guard);
      const offAgents = bus.on('agents', guard);
      const render = () => {
        if (!check()) return;
        const source = pane.member.data, task = source.task;
        const scroll = body.parentElement, top = scroll?.scrollTop;
        const rows = after.map((id) => {
          const member = teamExecutionById(teamMembers(pane), id), badge = T.reportBadge(member?.task);
          return h('li',
            h('p', member?.name || '前置任务', ' · ', h('code', id)),
            member ? h('p', `进程：${T.stateLabel(member.task.state)} · `,
              badge ? h('span', { title: badge.title }, badge.text) : 'worker 尚无结果')
              : h('p.hint', '当前团队未找到或记录不可读，请刷新后重试'),
            h('button.btn.sm', { type: 'button', disabled: !member, 'aria-label': `查看前置任务 ${id}`, onclick: () => {
              if (!check()) return;
              if (!teamExecutionById(teamMembers(pane), id)) { render(); return; }
              cancel();
              pane.openMember(taskMember(id));
            } }, '查看'));
        });
        body.replaceChildren(...[h('p', source.name || '当前任务', ' · ', h('code', c.id)),
          task.blockedReason ? h('p.tc-hint', '依赖：' + task.blockedReason) : null,
          task.queueMessage ? h('p.tc-hint', '排队：' + task.queueMessage) : null,
          h('p.hint', '以下是登记的前置执行；当前排队原因以这条任务的记录为准。'), h('ol', rows)].filter(Boolean));
        if (scroll) scroll.scrollTop = top;
      };
      modal({ title: '前置任务', body, navigationIntent: intent,
        buttons: [{ label: '刷新列表', onClick: () => { render(); return false; } }, { label: '关闭', value: null }],
        init(controller) { ctl = controller; render(); },
        onDispose() { closed = true; offHost(); offWorkspace(); offLayout(); offPanes(); offAgents(); },
      });
    },
  };
}
function taskMoreMenu(c, anchor, parentItem = null, followup = null, bulk = null, dependencies = null, stopItem = null) {
  const r = anchor.getBoundingClientRect();
  contextMenu(r.left, r.bottom + 2, [parentItem, dependencies, followup, bulk, stopItem, { ...T.mutationItem(c), onClick: () => confirmMutation(c) }].filter(Boolean), { anchor, label: `任务 ${c.id} 的更多操作` });
}

function stopTaskItem(m, a, pane, scope) {
  const c = m?.task;
  if (!c || (T.stateEnded(c.state) && !c.autoPending && c.check?.state !== 'checking')) return null;
  return {
    label: '停止任务…',
    icon: 'stop',
    onClick: () => stopTaskDialog(m, a, pane, scope),
  };
}

async function stopTaskDialog(m, a, pane, scope) {
  const c = m?.task;
  if (!c) return;
  const focus = focusRef();
  const hostApi = apiFor(scope?.hostID || a?.hostID || focus.hostID || activeHostID());
  let activeDesc = [];
  let totalDesc = 0;
  if (typeof hostApi.taskStopPreview === 'function') {
    try {
      const preview = await hostApi.taskStopPreview(c.id);
      if (Array.isArray(preview?.activeDescendants)) {
        activeDesc = preview.activeDescendants;
        totalDesc = preview.totalDescendants || activeDesc.length;
      }
    } catch {
      const local = T.cascadeStopTargets(teamMembers(pane), m.id);
      activeDesc = local.descendants.map((d) => ({
        id: d.task?.id || String(d.id).replace(/^task:/, ''),
        name: d.name || d.id,
        cli: d.task?.cli || d.cli || '',
        status: d.task?.state || d.status || '',
        level: d.depth ?? d.level ?? null,
      }));
      totalDesc = local.totalDescendants;
    }
    if (!stillFocused(focus) || pane?.disposed) return;
  } else {
    const local = T.cascadeStopTargets(teamMembers(pane), m.id);
    activeDesc = local.descendants.map((d) => ({
      id: d.task?.id || String(d.id).replace(/^task:/, ''),
      name: d.name || d.id,
      cli: d.task?.cli || d.cli || '',
      status: d.task?.state || d.status || '',
      level: d.depth ?? d.level ?? null,
    }));
    totalDesc = local.totalDescendants;
  }

  const body = h('div.stop-preview-box',
    h('p', activeDesc.length
      ? `停止「${m.name || c.id}」时发现 ${activeDesc.length} 个仍在运行或排队的下级任务（共 ${totalDesc} 个下级节点）：`
      : `确认停止任务「${m.name || c.id}」（${c.id}）？`));
  if (activeDesc.length) {
    body.append(h('ul.stop-preview-list', ...activeDesc.slice(0, 20).map((d) => h('li.stop-preview-item',
      Number.isInteger(d.level) ? h('span.level-badge.level-' + d.level, `L${d.level}`) : null,
      h('span.nm', d.name || d.id),
      h('span.sub', `${d.cli ? d.cli + ' · ' : ''}${T.stateLabel(d.status)} · ${d.id}`)))));
    if (activeDesc.length > 20) body.append(h('div.sub', `另有 ${activeDesc.length - 20} 个活跃下级任务…`));
  }
  const errBox = h('div.error-text', { role: 'alert' });
  body.append(errBox);

  const runStop = async (cascade) => {
    errBox.textContent = '';
    try {
      const res = await hostApi.stopTaskTree(c.id, cascade);
      const stoppedCount = Array.isArray(res?.stopped) && res.stopped.length ? res.stopped.length : (cascade ? 1 + activeDesc.length : 1);
      toast(cascade && activeDesc.length ? `已请求级联停止 ${stoppedCount} 个任务` : `已请求停止任务 ${c.id}`, 'ok');
      if (stillFocused(focus)) bus.emit('agents');
      return res || true;
    } catch (e) {
      errBox.textContent = e?.message || String(e);
      return false;
    }
  };

  const buttons = activeDesc.length
    ? [
        { label: '取消', value: false },
        { label: '仅停止此任务', onClick: () => runStop(false) },
        { label: `级联停止全部（${1 + activeDesc.length}）`, danger: true, primary: true, onClick: () => runStop(true) },
      ]
    : [
        { label: '取消', value: false },
        { label: '停止任务', danger: true, primary: true, onClick: () => runStop(false) },
      ];
  await modal({
    title: activeDesc.length ? '停止任务与下级子树' : '停止任务',
    body,
    buttons,
  });
}
function taskCard(m, a, { detail, open, refresh, pane, workspace = false }) {
  const hostApi = apiFor(activeHostID());
  const c = m.task;
  if (!c) return null;
  const sendScope = { hostID: a.hostID || activeHostID(), wsID: a.ws || app.wsId, run: pane?.run ?? a.run,
    valid: () => !pane?.disposed && (!pane || (pane.run === sendScope.run && pane.selected === taskMember(c.id))) };
  const badge = T.reportBadge(c);
  const check = T.checkBadge(c);
  const hint = T.failureHint(c);
  const base = T.baseLine(c.worktree);
  const r = c.report;
  const round = T.roundText(c);
  const familyHint = m.familyName && m.familyName !== m.name ? `原任务：${m.familyName}\n` : '';
  const guard = T.guardBadge(c);
  const mutation = T.mutationLine(c);
  if (!detail) {
    // UT-13: one fixed-height line in the list; everything else is in the
    // member's detail, one click away (the row above opens it).
    const line = T.compactLine(c, m.history ? [] : preflightLines(c.taskID || c.id, sendScope.hostID));
    const stopItem = stopTaskItem(m, a, pane, sendScope);
    return h('div.task-card.compact', {
      role: 'listitem', 'aria-label': `任务 ${c.id} 的状态与汇报`, title: line.text,
      style: Number.isFinite(m.treeDepth) && m.treeDepth > 1 ? { marginLeft: `${30 + (m.treeDepth - 1) * 14}px` } : undefined,
      onclick: () => open(taskMember(c.id)),
    },
      round ? h('span.tc-badge', { title: familyHint + (c.round === c.rounds ? `这个任务共 ${c.rounds} 轮，这是最新一轮` : `这个任务共 ${c.rounds} 轮，最新一轮是 ${c.latest}`) }, round) : null,
      h('span.tc-badge.' + T.stateTone(c.state), { title: '进程状态' }, '进程：' + T.stateLabel(c.state)),
      badge ? h('span.tc-badge.' + badge.tone, { title: badge.title }, badge.text) : null,
      // FT29: an unconfirmed default check stays one click away in the list;
      // its log and the per-command crosscheck are in the detail.
      !check ? null : check.confirm ? h('button.tc-badge.tc-check.' + check.tone, {
        type: 'button', title: check.title + '\n点击确认后以你的身份运行', 'aria-haspopup': 'dialog',
        onclick: (e) => { e.stopPropagation(); confirmCheck(c); },
      }, check.text) : h('span.tc-badge.tc-check.' + check.tone, { title: check.title }, check.text),
      // BG192-01's cancel stays in the line too: a queued check is a list-level decision.
      c.check?.state === 'checking' && c.check.queue ? h('button.tc-badge.tc-check', { type: 'button', title: '复核还没开始（在排队）；取消后不会运行', onclick: (e) => { e.stopPropagation(); cancelCheck(c); } }, '取消复核') : null,
      T.checkDisagrees(c) ? h('span.tc-badge.bad', { title: 'worker 自报完成，但 Argo 在它的目录里跑的复核没有通过' }, '与复核不一致') : null,
      c.verifyMismatch ? h('span.tc-badge.warn', { title: '自报 ✓ 的验收命令在本轮过程里失败了，或过程里没有这条命令；点开看验收命令' }, T.mismatchText(c.verifyMismatch)) : null,
      // FT30-03: a task behind its base says so in the line too (the sync
      // action is in the detail).
      base && (c.worktree.distance.behind > 0 || c.worktree.distance.error) ? h('span.tc-badge.warn', { title: '与任务基线的距离：只比本地引用，不 fetch' }, base) : null,
      syncButton(c, a),
      // FT29-04 / FT29-05 (next's list card): the guard finding and the
      // mutation verdict show in the line (their lists are in the detail);
      // 「更多」 opens the same menu without opening the member.
      guard ? h('span.tc-badge.' + guard.tone, { title: guard.title }, guard.text) : null,
      mutation ? h('span.tc-badge.tc-mutation.' + mutation.tone, { title: mutation.title }, mutation.text) : null,
      h('button.btn.sm.tc-more', { type: 'button', title: '更多操作', 'aria-haspopup': 'menu', 'aria-expanded': 'false', onclick: (e) => { e.stopPropagation(); taskMoreMenu(c, e.currentTarget, null, null, null, null, stopItem); } }, '更多'),
      h('span.tc-line' + (line.tone ? '.' + line.tone : ''), line.text),
      c.model ? h('span.tc-badge', { title: '任务选择的模型' }, c.model) : null,
      historyToggle(m, a, refresh),
      h('span.tc-badge.tc-id', { title: '任务 id' }, c.id));
  }
  const settled = !!check && !check.confirm && c.check.state !== 'checking';
  const logOpen = settled && openCheckLogs.has(c.id);
  // Settled: the badge opens the log tail inside the card (no new panel).
  const checkBtn = !check ? null : check.confirm ? h('button.tc-badge.tc-check.' + check.tone, {
    type: 'button', title: check.title + '\n点击确认后以你的身份运行', 'aria-haspopup': 'dialog',
    onclick: (e) => { e.stopPropagation(); confirmCheck(c); },
  }, check.text) : !settled ? h('span.tc-badge.tc-check.' + check.tone, { title: check.title }, check.text) : h('button.tc-badge.tc-check.' + check.tone, {
    type: 'button', title: check.title + '\n点击查看 check.log 尾部', 'aria-expanded': String(logOpen),
    onclick: (e) => {
      e.stopPropagation();
      const btn = e.currentTarget;
      const el = btn.closest('.task-card');
      const shown = el.querySelector(':scope > .tc-check-log');
      if (shown) { shown.remove(); openCheckLogs.delete(c.id); } else { insertTaskDisclosure(el, checkLog(c)); openCheckLogs.add(c.id); }
      btn.setAttribute('aria-expanded', String(!shown));
    },
  }, check.text);
  const guardOpen = !!guard && !!c.guard?.hits?.length && openGuards.has(c.id);
  const guardBtn = !guard ? null : !c.guard?.hits?.length ? h('span.tc-badge.' + guard.tone, { title: guard.title }, guard.text) : h('button.tc-badge.tc-check.' + guard.tone, {
    type: 'button', title: guard.title, 'aria-expanded': String(guardOpen),
    onclick: (e) => {
      e.stopPropagation();
      const btn = e.currentTarget, el = btn.closest('.task-card');
      const shown = el.querySelector(':scope > .tc-guard-list');
      if (shown) { shown.remove(); openGuards.delete(c.id); } else { insertTaskDisclosure(el, guardList(c, contextOfRun(a.run))); openGuards.add(c.id); }
      btn.setAttribute('aria-expanded', String(!shown));
    },
  }, guard.text);
  const signals = [
    T.checkDisagrees(c) ? h('span.tc-badge.bad', { title: 'worker 自报完成，但 Argo 在它的目录里跑的复核没有通过' }, '与复核不一致') : null,
    checkBtn, guardBtn,
    c.check?.state === 'checking' && c.check.queue ? h('button.tc-badge.tc-check', { type: 'button', title: '复核还没开始（在排队）；取消后不会运行', onclick: (e) => { e.stopPropagation(); cancelCheck(c); } }, '取消复核') : null,
    c.verifyMismatch ? h('span.tc-badge.warn', { title: '自报 ✓ 的验收命令在本轮过程里失败了，或过程里没有这条命令；见下方验收命令' }, T.mismatchText(c.verifyMismatch)) : null,
    c.unacked ? h('span.tc-badge.warn', { title: '尚未通过 task ack 收回的重要消息；收件不代表验收' }, `未确认 ${c.unacked}`) : null,
  ];
  const card = h('div.task-card' + (detail ? '.detail' : ''), { role: detail ? 'region' : 'listitem', 'aria-label': `任务 ${c.id} 的状态与汇报` },
    h('div.tc-head',
      round ? h('span.tc-badge', { title: familyHint + (c.round === c.rounds ? `这个任务共 ${c.rounds} 轮，这是最新一轮` : `这个任务共 ${c.rounds} 轮，最新一轮是 ${c.latest}`) }, round) : null,
      h('span.tc-badge.' + T.stateTone(c.state), { title: '进程状态' }, '进程：' + T.stateLabel(c.state)),
      badge ? h('span.tc-badge.' + badge.tone, { title: badge.title }, badge.text) : null,
      workspace ? null : signals,
      c.role ? h('span.tc-badge', { title: '角色' }, c.role) : null,
      c.model ? h('span.tc-badge', { title: '任务选择的模型' }, c.model) : null,
      h('span.tc-badge', { title: T.autonomyTitle(c) }, autonomyLabel(c.autonomy) + (T.unisolated(c) ? ' · 未隔离' : '')),
      h('button.tc-badge.team-id-copy', { type: 'button', title: '复制执行 ID', 'aria-label': '复制执行 ID ' + c.id,
        onclick: () => copyText(c.id, '已复制执行 ID：' + c.id) }, c.id),
      base ? h('span.tc-badge' + (c.worktree.distance.behind > 0 || c.worktree.distance.error ? '.warn' : ''), { title: '与任务基线的距离：只比本地引用，不 fetch' }, base) : null));
  if (workspace) {
    card.replaceChildren(h('details.tc-execution', { dataset: { key: 'execution:' + c.id } },
      h('summary', { dataset: { key: 'execution:' + c.id + ':summary' } }, '执行信息'), card.querySelector('.tc-head')));
    // Checks and decisions remain visible even while raw execution metadata
    // is folded. The existing disclosure anchor and actions stay unchanged.
    if (signals.some(Boolean)) card.prepend(h('div.tc-attention', signals));
  }
  if (logOpen) card.append(checkLog(c));
  const failed = detail ? T.checkFailLines(c) : [];
  if (failed.length) card.append(h('div.tc-check-fail', { title: '复核日志的最后几行；点「Argo 复核」徽章看更多' }, h('pre', failed.join('\n'))));
  if (detail && !m.history && T.canFixFromCheck(c)) {
    card.append(h('div.tc-acts', h('button.btn.sm', { type: 'button', title: '把复核命令、退出码和日志尾部发给同一个 worker，让它接着修（发送前可以改）',
      onclick: (e) => { e.stopPropagation(); fixFromCheckDialog(c, sendScope); } }, icon('send'), '让它按复核结果接着修')));
  }
  if (guardOpen) card.append(guardList(c, contextOfRun(a.run)));
  if (c.progress && !T.stateEnded(c.state)) card.append(h('div.tc-sum', '进展：' + c.progress));
  if (c.question) card.append(h('div.tc-hint', '等待主会话处理'));
  if (c.blockers?.length) card.append(h('div.tc-hint', '阻塞：' + c.blockers.join('；')));
  if (c.blockedReason) card.append(h('div.tc-hint', '依赖阻塞：' + c.blockedReason));
  if (c.queueMessage && !c.blockedReason) card.append(h('div.tc-hint', '排队：' + c.queueMessage));
  const auto = T.autoLine(c);
  if (auto) card.append(h('div.tc-hint', { title: 'argo task stop <id> 停止自动续跑' }, auto));
  if (r?.summary) card.append(h('div.tc-sum', 'worker 汇报：' + r.summary));
  if (!m.history) for (const l of preflightLines(c.taskID || c.id, sendScope.hostID)) card.append(h('div.tc-hint.' + l.tone, { title: '审阅台「合并预检」的结果，分支有新提交后重新预检' }, l.text));
  if (c.protocolError) card.append(h('div.tc-err.tc-protocol-error', errorView({ message: '报告格式错误', detail: c.protocolError }, '', null, {
    compact: true, copyDetail: c.protocolError,
    copySource: { hostID: sendScope.hostID, workspace: sendScope.wsID, run: c.run, task: c.id },
  })));
  // c is the failed worker. Omit its unknown run/terminal rather than borrow
  // the Lead's identities from a.
  if (c.error && (c.state === 'failed' || c.state === 'crashed')) card.append(h('div.tc-err', errorView(T.failureDetail(c), '', failureContext({
    hostID: a.hostID, workspace: a.ws, run: c.run, task: c.id,
    state: c.state, exitCode: c.exitCode, errorCode: c.errorCode, gateway: c.gateway,
  }))));
  if (hint) card.append(h('div.tc-hint', hint));
  if (mutation) card.append(h('div.tc-mutation.' + mutation.tone, { title: mutation.title }, mutation.text));
  if (detail && !r && c.reportError && T.stateEnded(c.state) && c.state !== 'cancelled') card.append(h('div.tc-hint', c.reportError));
  const ctx = contextOfRun(a.run);
  // UT-08: the worker's long report file, also after a round without a result.
  if (c.reportFile) {
    card.append(h('div.tc-acts', h('button.btn.sm', { type: 'button', title: c.reportFile + '\n用现有的文件预览打开 worker 写的长报告', 'aria-label': `打开任务 ${c.id} 的报告文件`,
      onclick: (e) => { e.stopPropagation(); previewArtifact({ hostID: sendScope.hostID, ws: sendScope.wsID, ctx, path: T.changedPath(c.reportFile, c.workdir), terminal: a.terminal }).catch((err) => toastError('', err)); } }, icon('file'), '报告文件')));
  }
  if (c.artifacts?.length) {
    const refs = h('div.tc-acts', { 'aria-label': 'worker 引用的产物' });
    const seen = new Set();
    for (const f of c.artifacts) {
      const path = T.changedPath(f.path, c.workdir);
      if (seen.has(path)) continue;
      seen.add(path);
      refs.append(h('button.btn.sm', { type: 'button', title: path, onclick: (e) => {
        e.stopPropagation(); previewArtifact({ hostID: sendScope.hostID, ws: sendScope.wsID, ctx, path, terminal: a.terminal }).catch((err) => toastError('', err));
      } }, f.label || basename(path)));
    }
    card.append(refs);
  }
  let workspaceFiles = null;
  if (r?.changed?.length) {
    const files = h('div.tc-list', { role: 'list', 'aria-label': '汇报的改动文件' });
    r.changed.slice(0, detail ? 100 : 8).forEach((f, i) => {
      // FT84-01: loomd says whether HEAD has the file; a new file opens as itself.
      const ch = { ...reportedScope(c, i), path: T.changedPath(f, c.workdir) };
      const action = openAction(ch);
      const go = () => openChange(ch, ctx, a.terminal);
      files.append(h('div.list-row', { role: 'listitem', tabindex: '0', 'data-open': action,
        'data-key': 'reported-file:' + JSON.stringify([sendScope.hostID, sendScope.wsID, a.run, c.id, action, ch.path]),
        title: `${ch.path}\n${action === 'diff' ? '查看文件改动' : action === 'markdown' ? '点击打开 Markdown 预览' : '点击打开文件'}`,
        'aria-label': action === 'diff' ? `查看 ${f} 的 diff` : `打开 ${f}`,
        onclick: (e) => { e.stopPropagation(); go(); }, onkeydown: (e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); go(); } } },
      icon(action === 'diff' ? 'diff' : 'files'), h('span.nm', basename(f)), h('span.sub', f.includes('/') ? f.slice(0, f.lastIndexOf('/')) : '')));
    });
    if (!detail && r.changed.length > 8) files.append(h('div.team-msg', `另 ${r.changed.length - 8} 个文件`));
    if (workspace) {
      const key = 'reported-files:' + c.id;
      workspaceFiles = h('details.tc-files', { dataset: { key } },
        h('summary', { dataset: { key: key + ':summary' } }, `改动文件 · ${r.changed.length}`), files,
        r.changed.length > 100 ? h('p.team-msg', '仅展示前 100 个文件；完整清单见报告。') : null);
    } else card.append(files);
  }
  if (r?.verified?.length) {
    const v = h('div.tc-list', { role: 'list', 'aria-label': '验收命令' });
    r.verified.forEach((s, i) => {
      const note = T.crosscheckNote(c.crosscheck?.[i]);
      v.append(h('div.tc-v', { role: 'listitem' }, h('span.' + (s.ok ? 'ok' : 'bad'), { 'aria-label': s.ok ? '自报通过' : '自报未通过' }, s.ok ? '✓' : '✗'), h('span.cmd', s.cmd),
        note ? h('span.tc-vx.' + note.tone, { title: note.title }, note.text) : null));
    });
    card.append(v);
  }
  if (detail && r) {
    for (const [label, items] of [['report 提交（用途未区分）', c.worktree ? [] : r.commits], ['假设', r.assumptions], ['阻塞', r.blockers]]) {
      if (items?.length) card.append(h('div', h('span.team-msg', label + '：'), items.join('；')));
    }
  }
  if (workspaceFiles) card.append(workspaceFiles);
  const links = T.chainLinks(c);
  const comparison = memberReportComparison(pane, c, { ...sendScope, memberID: m.id });
  if (comparison) card.append(comparison);
  if (links.length) {
    card.append(h('div.tc-chain', links.map((l) => h('button', { type: 'button', onclick: (e) => { e.stopPropagation(); open(taskMember(l.id)); } }, l.text))));
  }
  if (c.worktree) {
    const w = c.worktree, source = w.source;
    const scope = h('div.tc-diff-source', { 'aria-label': '改动来源', 'data-source-status': source?.status || 'unknown' },
      h('div.tc-hint', `登记工作树差量 · 分支 ${w.branch || '未知'} · ${w.path || '路径未知'}`));
    if (detail) {
      scope.append(h('div.tc-hint', `登记仓库：${w.repo || '未知'} · base ${source?.base_commit || w.baseCommit || w.base || '未知'} · head ${source?.head || '尚未核验'}`),
        h('div.' + (source?.status === 'mismatch' ? 'tc-err' : 'tc-hint'), source?.message || '报告提交来源尚未核验。'),
        h('div.tc-hint', 'report.commits 未区分交付与证据；交付覆盖未知。'));
      if (source?.error) scope.append(h('div.tc-hint', source.error));
      if (source?.report_commits?.length) {
        for (const commit of source.report_commits) scope.append(h('div.tc-hint', `report commit ${commit.commit}：${commit.message}`));
      } else if (r?.commits?.length) {
        scope.append(h('div.tc-hint', 'report 提交（来源尚未核验）：' + r.commits.join('；')));
      }
      scope.append(h('div.tc-hint', '指定提交审阅：argo review --repo <明确目录> --base <基线> --head <SHA>；新任务可用 --adopt-worktree 登记实际工作树。'));
    }
    card.append(scope);
  }
  const viewChanges = c.worktree ? h('button.btn.sm', {
    type: 'button',
    title: '查看登记工作树当前相对基线的差量（含已提交和未提交文件）；report 交付覆盖未知',
    onclick: async (e) => {
      e.stopPropagation();
      const intent = navigationIntent();
      const current = () => intent() && stillFocused(sendScope);
      if (!current()) { toast('当前页面或编辑器权限已变化，请重新打开成员改动', 'warn'); return; }
      if (!c.worktree.path) { toast('这个任务没有工作树路径，无法查看登记工作树差量', 'warn'); return; }
      try {
        const st = await apiFor(sendScope.hostID).stat(sendScope.wsID, c.worktree.path);
        if (!current()) { toast('当前页面或编辑器权限已变化，请重新打开成员改动', 'warn'); return; }
        if (!st?.dir) { toast('这个任务的工作树已不存在或不是目录，无法查看登记工作树差量', 'warn'); return; }
        const { openReview } = await import('./review.js');
        if (!current()) { toast('当前页面或编辑器权限已变化，请重新打开成员改动', 'warn'); return; }
        await openReview(ctx, {
          mode: 'branch', repo: c.worktree.path,
          base: c.worktree.baseCommit || c.worktree.base,
        });
      } catch (err) {
        if (!current()) return;
        if (err.status === 404) toast('这个任务的工作树已不存在，无法查看登记工作树差量', 'warn');
        else toastError('打开改动失败：', err);
      }
    },
  }, icon('diff'), '查看登记工作树改动') : null;
  const sent = taskSends.get(taskSendKey(c, sendScope));
  const onState = () => { if (!pane?.disposed) { if (pane) pane.render(); else refresh?.(); } };
  const current = () => activeHostID() === sendScope.hostID && app.wsId === sendScope.wsID
    && !pane?.disposed && (!pane || (pane.run === sendScope.run && pane.selected === taskMember(c.id)));
  const onSent = (next) => {
    if (!current()) return;
    open(taskMember(next.id));
    pane?.load();
  };
  const offer = detail ? T.followupItem(c) : null;
  const draftOnly = detail && drafted(followupDraftKey(c, sendScope)) && (m.history || !offer || offer.disabled);
  const followup = draftOnly ? {
    label: '查看暂存要求…', icon: 'file', sub: offer?.sub || '当前执行已不能追加要求',
    onClick: () => {
      if (!current()) return;
      const record = pane ? pane.member?.data : m;
      if (record?.task?.id !== c.id) return;
      const reason = T.followupItem(record.task)?.sub || '当前执行已不能追加要求';
      followupTaskDialog(record, sendScope, { onState, draftOnly: reason });
    },
  } : offer && !m.history ? {
    ...offer, disabled: offer.disabled || !!sent?.pending || !!sent?.id,
    sub: sent?.pending ? '正在续接…' : sent?.id ? `已续接：${sent.id}` : offer.sub,
    onClick: () => {
      if (!current()) return;
      const record = pane ? pane.member?.data : m;
      const latestOffer = T.followupItem(record?.task);
      if (record?.history || record?.task?.id !== c.id || !latestOffer || latestOffer.disabled) return;
      followupTaskDialog(record, sendScope, { onState, onSent });
    },
  } : null;
  const successor = detail && sent?.id ? h('div.tc-hint', { role: 'status', 'aria-live': 'polite' },
    `已续接：${sent.id} · 受理时${T.stateLabel(sent.status)} `,
    h('button.btn.sm', { type: 'button', onclick: (e) => { e.stopPropagation(); onSent(sent); } }, '查看后继任务')) : null;
  if (successor) card.append(successor);
  const resume = detail && !m.history && !sent?.id && T.canResumeAfterFailure(c) ? h('button.btn.sm', {
    type: 'button', disabled: !!sent?.pending, title: '核对失败原因与已有操作，再发送提示继续原会话',
    onclick: (e) => { e.stopPropagation(); resumeTaskDialog(m, a, sendScope, { onState, onSent }); },
  }, icon('send'), sent?.pending ? '正在续接…' : '在原会话续跑') : null;
  const handoff = detail && T.stateEnded(c.state) && (!c.latest || c.latest === c.id) ? h('button.btn.sm', { type: 'button', title: '由另一个 CLI 在同一个工作树上接着做，带上目前的进展（argo task start --again --handoff）',
    onclick: (e) => { e.stopPropagation(); handoffDialog(c); } }, '换 CLI 接手') : null;
  const sync = syncButton(c, a);
  const bulk = detail && !m.history && pane && (pane.agent?.leader || pane.detail?.leader) && c.latest === c.id && ['failed', 'crashed'].includes(c.state)
    ? { label: '选择失败成员续跑…', icon: 'agents', onClick: () => { if (current()) bulkResumeDialog(pane, a, sendScope); } } : null;
  const stopItem = stopTaskItem(m, a, pane, sendScope);
  const stopBtn = detail && stopItem ? h('button.btn.sm', {
    type: 'button', title: '预览活跃下级任务并停止此任务或整棵子树',
    onclick: (e) => { e.stopPropagation(); stopTaskDialog(m, a, pane, sendScope); },
  }, icon('stop'), '停止…') : null;
  card.append(h('div.tc-acts',
    resume,
    handoff,
    viewChanges,
    sync,
    stopBtn,
    h('button.btn.sm', { type: 'button', title: '在这个 Agent 终端旁用只读窗格实时滚动这个任务的过程', onclick: (e) => { e.stopPropagation(); openTranscript(c.id, a); } }, icon('terminal'), '在终端旁查看'),
    h('button.btn.sm.tc-more', { type: 'button', title: '更多操作', 'aria-haspopup': 'menu', 'aria-expanded': 'false', onclick: (e) => { e.stopPropagation(); taskMoreMenu(c, e.currentTarget, taskParentItem(m, a, { open, pane }, sendScope), followup, bulk, taskDependencyItem(m, pane, sendScope), stopItem); } }, '更多')));
  return card;
}
memberExtras.push(taskCard);

// ---------- read-only transcript pane ----------
const FONT = '"SF Mono", SFMono-Regular, ui-monospace, Menlo, "JetBrains Mono", "DejaVu Sans Mono", Consolas, monospace';
class TranscriptPane {
  constructor(leaf, ctx) {
    // The task lives on the host whose workspace the pane is in (L1).
    this.hostApi = apiFor(activeHostID());
    this.kind = 'transcript';
    this.id = leaf.id;
    this.key = 'transcript:' + leaf.id;
    this.ctx = ctx;
    this.offset = 0;
    this.generation = undefined;
    this.state = '';
    this.disposed = false;
    this.abortController = new AbortController();
    this.opened = false;
    this.intersecting = false;
    this.term = new Terminal({ disableStdin: true, cursorBlink: false, cursorStyle: 'bar', cursorInactiveStyle: 'none', fontFamily: FONT, fontSize: 12, lineHeight: 1.2, scrollback: app.settings.termScrollback,
      minimumContrastRatio: app.settings.termMinContrast === false ? 1 : 4.5, drawBoldTextInBrightColors: false });
    this.unbindTermTheme = bindXtermTheme(this.term, { transcript: true });
    this.fit = new OverlayScrollbarFitAddon();
    this.term.loadAddon(this.fit);
    this.searchAddon = new SearchAddon({ highlightLimit: HIGHLIGHT_LIMIT });
    this.term.loadAddon(this.searchAddon);
    this.nameEl = h('span.nm', `任务 ${this.id}`);
    this.stEl = h('span.dir', { role: 'status' });
    this.host = h('div.xterm-host', { 'aria-label': `任务 ${this.id} 的过程（只读）` });
    this.el = h('div.pane.tr-pane', { dataset: { pane: this.key } },
      h('div.pane-head', icon('terminal'), this.nameEl, h('span.ro', '只读'), this.stEl, createPaneCloseButton(() => closePane(this.key))),
      this.host);
    this.el.addEventListener('focusin', () => notePaneFocus(this.key));
    this.el.addEventListener('mousedown', () => notePaneFocus(this.key));
    this.poller = createVisiblePoller({
      load: () => this.hostApi.taskTranscript(this.id, this.offset, this.generation, { signal: this.abortController.signal }),
      onData: (r) => this.accept(r),
      onError: (e) => {
        if (this.disposed) return null;
        showError(this.stEl, e, '读取失败：');
        if (e.status === 404) { this.poller.stop(); return null; } // the task is gone
        return 1000;
      },
      isVisible: () => !this.disposed && !document.hidden && this.intersecting && this.el.isConnected && visiblePane(this.key),
    });
    this.unbindVisibility = bindPageVisibility(this.poller);
    this.observer = new IntersectionObserver((entries) => {
      this.intersecting = entries.some((e) => e.isIntersecting);
      if (this.intersecting) this.poller.resume(); else this.poller.pause();
    }, { threshold: 0.01 });
    this.observer.observe(this.el);
    this.poller.start();
  }
  label() { return `任务 ${this.id}`; }
  logo() { return icon('terminal'); }
  status() { return null; }
  update() {}
  ensureOpen() {
    if (this.opened || !this.host.isConnected) return;
    this.opened = true;
    this.term.open(this.host);
    this.resizeObserver = new ResizeObserver(() => this.refit());
    this.resizeObserver.observe(this.host);
    this.refit();
  }
  refit() { if (this.opened && this.host.offsetParent !== null) try { this.fit.fit(); } catch { /* hidden */ } }
  focus() { this.ensureOpen(); this.term.focus(); notePaneFocus(this.key); }
  dispose() {
    this.disposed = true;
    this.abortController.abort();
    closeTerminalSearch(this);
    this.observer.disconnect();
    this.resizeObserver?.disconnect();
    this.unbindVisibility();
    this.unbindTermTheme();
    this.term.dispose();
    this.searchAddon = null;
  }
  poll() { return this.poller.refresh(); }
  accept(r) {
    if (this.disposed) return null;
    const sameGeneration = r.generation === this.generation;
    const previousOffset = this.offset;
    if (!sameGeneration || r.next < previousOffset) { this.term.reset(); }
    this.generation = r.generation;
    if (r.text) this.term.write(T.termText(r.text));
    this.offset = r.next;
    this.state = r.status;
    this.stEl.textContent = T.stateLabel(r.status);
    // after the end, read on at once until the same log's cursor stops moving
    if (r.ended && r.next === (sameGeneration ? previousOffset : 0)) {
      this.term.write(T.termText(`■ 任务${T.stateLabel(r.status)}\n`));
      this.poller.stop();
      return null;
    }
    return r.ended ? 0 : 1000;
  }
}
registerPaneType('transcript', { create: (leaf, ctx) => new TranscriptPane(leaf, ctx) });

// FT136-03: 任务进度's 复核 cell. The rows share one task-list read; the cell
// opens that task's read-only process pane in the current context.
const tasksReads = new Map();
progressExtras.push(async (ws, root) => {
  const hostID = ws.hostID || activeHostID();
  const key = `${hostID}\0${ws.id}`;
  const hostApi = apiFor(hostID);
  let req = tasksReads.get(key);
  if (!req) {
    req = hostApi.tasks(ws.id).finally(() => { if (tasksReads.get(key) === req) tasksReads.delete(key); });
    tasksReads.set(key, req);
  }
  let list;
  try { list = (await req).tasks; }
  catch (e) { return { key: 'check', text: '复核未知', tone: 'none', need: '', title: errorLine(e), unknown: { what: '复核', why: errorLine(e) } }; }
  const cell = T.progressCheckCell(list, root);
  const target = { hostID, wsID: ws.id };
  const ctxKey = root ? 'root:' + root : null;
  return cell && {
    ...cell,
    onClick: () => {
      if (stillFocused(target)) { openTaskProcess(cell.task); return; }
      bus.emit('open-in-workspace', {
        hostID,
        ws: ws.id,
        ctx: ctxKey,
        then: () => { if (stillFocused(target)) openTaskProcess(cell.task); },
      });
    },
  };
});
function openTaskProcess(id) {
  const key = 'transcript:' + id;
  if (allPanes().some((p) => p.key === key)) { revealPane(key); return; }
  addPane({ k: 'transcript', id }, { ctx: app.ui.ctx });
}

// Next to the agent's terminal (no focus change); reveal it when it is open.
export function openTranscript(id, a) {
  const key = 'transcript:' + id;
  if (allPanes().some((p) => p.key === key)) { revealPane(key); return; }
  const term = paneOf(a.terminal);
  const ctx = contextOfRun(a.run);
  if (!ctx) { toast('找不到这个 Agent 的终端', 'warn'); return; }
  addPane({ k: 'transcript', id }, { ctx, nextTo: term?.key || null, dir: 'h', focus: false });
}
