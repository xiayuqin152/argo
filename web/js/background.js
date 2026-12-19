// Background Claude sessions in their cwd's sidebar context. One selected CLI
// (native Claude by default, or a Claude-family wrapper) lists and attaches its
// own jobs. All refreshes arrive over the socket; only a user click attaches.
import { api, apiFor, LiveSocket } from './api.js';
import { activeClient, activeHostID } from './host-client.js';
import { beginNavigation } from './navigation.js';
import { app, hostFocused, focusRef, stillFocused } from './state.js';
import { refreshProfiles as loadProfiles } from './profiles-cache.js';
import { bus, h, cliLogo, icon } from './util.js';
import { subscribeFeed, unsubscribeFeed } from './events.js';
import { adoptTerminal, defaultSize, focusTerminal } from './terminals.js';
import { toast, toastError, contextMenu, confirmDialog, modal } from './ui.js';
import { withBackground, backgroundProfiles } from './background-model.js';
import { statusText } from './status-words.js';
import { errorLine } from './error-model.js';

let snapshot = null, selected = '', error = '', unknown = true;
let generation = 0;
let profiles = [];
let profilesLoaded = false; // the focused host's catalog was read, even when it is empty
let controls, chooser, messageEl, retry;
const attaching = new Set();
const acting = new Set(); // "${hostID}\0${id}" background row ids with a logs/stop/rm request in flight
const actingKey = (hostID, id) => `${hostID || activeHostID()}\0${id}`;
const enabled = () => !!app.wsId;
const repaint = () => bus.emit('agents');

async function refreshProfiles(current, { force = false } = {}) {
  // The CLI catalog is global, not per workspace: a workspace switch must not
  // re-read it. The flag records a successful read, so an empty catalog (no
  // CLI installed yet) is cached too; a completed background detection still
  // forces one read when the catalog it needs is missing. The catalog belongs
  // to the focused host, so focusing another host starts over.
  if (!force && profilesLoaded) {
    profiles = backgroundProfiles(app.profiles); repaint();
    return;
  }
  const hostID = activeHostID();
  try {
    const list = await loadProfiles(); // stored for the focused host even by a stale generation
    if (!hostFocused(hostID)) return; // the page moved to another host while the catalog was in flight
    profilesLoaded = true;
    if (current !== generation) return;
    profiles = backgroundProfiles(list); repaint();
  } catch (e) {
    if (current !== generation) return;
    error = '读取 CLI 列表失败：' + errorLine(e); repaint();
  }
}

function connect() {
  const current = ++generation;
  snapshot = null; unknown = true; error = '';
  if (!enabled()) { unsubscribeFeed('background'); repaint(); return; }
  profiles = backgroundProfiles(app.profiles);
  refreshProfiles(current);
  subscribeFeed('background', app.wsId, selected ? { profile: selected } : {}, {
    client: activeClient(),
    onData: (m) => {
      if (current !== generation) return;
      error = m.error || '';
      unknown = !!error;
      if (!error) {
        snapshot = m;
        // Detection runs in the daemon's background. Its first catalog may
        // be empty; fetch the completed catalog when its first jobs arrive.
        if (!profiles.some((p) => p.name === m.profile)) refreshProfiles(current, { force: true });
      }
      repaint();
    },
    onState: (state) => {
      if (current !== generation) return;
      if (state === 'retry' || state === 'waiting-host' || state === 'exhausted' || state === 'gone') {
        unknown = true;
        error = state === 'exhausted' ? '自动重连已停止，后台会话状态未知' : '连接中断，后台会话状态未知';
        repaint();
      }
    },
  });
  repaint();
}
bus.on('host', () => { profilesLoaded = false; });
bus.on('workspace', () => { selected = ''; connect(); });

export function withBackgroundAgents(managed, ws) {
  return enabled() ? withBackground(managed, ws, snapshot, { unknown }) : managed;
}

export function backgroundControls() {
  if (!enabled()) return null;
  const choices = profiles;
  const value = selected || snapshot?.profile || choices.find((p) => p.command.split('/').pop() === 'claude')?.name || choices[0]?.name || '';
  if (!controls) {
    chooser = h('select', { 'aria-label': 'Claude 后台会话 CLI', onchange: (e) => { selected = e.target.value; connect(); } });
    messageEl = h('div.bg-message');
    retry = h('button.btn.sm', { type: 'button', onclick: connect }, '重试');
    controls = h('div.bg-controls', { role: 'group', 'aria-label': 'Claude 后台会话' }, h('label', h('span', '后台会话'), chooser), messageEl, retry);
  }
  // Keep the focused picker mounted while events repaint the context tree.
  if (chooser.options.length !== choices.length || [...chooser.options].some((o, i) => o.value !== choices[i].name)) {
    chooser.replaceChildren(...choices.map((p) => h('option', { value: p.name }, p.name)));
  }
  chooser.value = value;
  const message = error || (snapshot ? (snapshot.sessions.length ? '' : '当前工作区没有后台会话') : '正在读取后台会话…');
  messageEl.textContent = message;
  messageEl.setAttribute('role', error ? 'alert' : 'status');
  messageEl.hidden = !message;
  retry.hidden = !error;
  return controls;
}

// Attach a job as a tab of ws. The attention panel and notifications use it
// too (FT149-02); a late answer after a workspace switch adds nothing.
export async function attachBackgroundSession({ ws, profile, id }, { hostID = activeHostID(), valid = () => true, intent = beginNavigation() } = {}) {
  const current = () => intent() && stillFocused({ hostID, wsID: ws }) && valid();
  if (!current()) return false;
  const hostApi = apiFor(hostID);
  const info = await hostApi.attachBackground({ ws, profile, id, ...defaultSize() });
  // The explicitly requested server session stays available for a later
  // visit. A cancelled navigation only drops this window's adopt/focus.
  if (!current()) return false;
  if (info.ws !== ws || info.hostID && info.hostID !== hostID) throw new Error('后台会话不属于目标主机或工作区');
  adoptTerminal({ ...info, hostID }, { placement: 'tab', focus: false });
  focusTerminal(info.id, { intent, valid: current });
  return true;
}

// FT149-01: logs / stop / rm, each the CLI's own subcommand on the server.
// rm never adds --discard-unpushed by itself: a refusal shows the CLI's text,
// and only 「仍然删除」 sends back the value that refusal reported. A newer
// refusal (the worktree moved meanwhile) replaces it and asks again.
async function backgroundAction(a, action) {
  const scope = focusRef();
  const hostID = scope.hostID, hostApi = apiFor(hostID);
  const id = a.run, ws = scope.wsID, body = { ws, profile: a.profile, id: a.background.id };
  const key = actingKey(hostID, id);
  if (acting.has(key)) return;
  if (action === 'stop' && (!await confirmDialog('停止后台会话', `停止「${a.title}」？对话会保留，之后可以再接入。`, { ok: '停止' }) || !stillFocused(scope))) return;
  // Claude Code 2.1.289 stops a running job before it decides on the
  // worktree, so a refused rm still leaves the job stopped.
  const running = a.state === 'working' || a.state === 'waiting';
  if (action === 'rm' && (!await confirmDialog('删除后台会话', `删除「${a.title}」和它的 worktree？${running ? '会话会先被停止；' : ''}有未推送的提交或未提交的改动时，CLI 会保留 worktree 并说明原因。`, { ok: '删除', danger: true }) || !stillFocused(scope))) return;
  acting.add(key); if (hostFocused(hostID)) repaint();
  try {
    for (let extra = {}; ;) {
      try {
        const r = await hostApi.backgroundAction(action, { ...body, ...extra });
        if (action === 'logs') {
          if (!stillFocused(scope)) return;
          const { viewText } = await import('./data-viewer.js');
          if (!stillFocused(scope)) return;
          viewText(r.text || '（没有输出）', { title: `${a.title} · 最近输出`, sub: `${a.profile} · ${a.background.id}` });
        } else {
          toast(action === 'stop' ? `已停止「${a.title}」` : `已删除「${a.title}」`);
        }
        return;
      } catch (e) {
        if (action !== 'rm' || e.status !== 409) throw e;
        if (!stillFocused(scope)) {
          toast(`后台会话「${a.title}」未删除（请切回原工作区处理）`, 'warn');
          return;
        }
        const value = e.body?.discard ? { discard: e.body.discard } : e.body?.forceRemove ? { forceRemove: e.body.forceRemove } : null;
        if (!await refusal(a, e.body?.output || e.message, value) || !stillFocused(scope)) return;
        extra = value;
      }
    }
  } catch (e) {
    if (stillFocused(scope)) toast(`${({ logs: '读取最近输出', stop: '停止后台会话', rm: '删除后台会话' })[action]}失败：${e.message}`, 'err');
  } finally { acting.delete(key); if (hostFocused(hostID)) repaint(); }
}

// The CLI's refusal verbatim. With a value it offers 「仍然删除」, which
// discards what the text lists; without one there is nothing to confirm.
function refusal(a, output, value) {
  const label = value?.discard ? '仍然删除（丢弃这些提交和改动）' : '仍然删除 worktree';
  return modal({ title: `「${a.title}」没有删除`, body: h('div', h('p', value ? 'CLI 拒绝删除，原因如下。仍然删除会带上 CLI 给出的值重新执行：' : 'CLI 拒绝删除，原因如下：'),
    h('pre.bg-refusal', output)),
  buttons: value ? [{ label: '取消', value: false }, { label, value: true, danger: true }] : [{ label: '知道了', value: false }] }).then((v) => v === true);
}

function rowMenu(a, x, y, anchor, attach) {
  const busy = unknown || acting.has(actingKey(activeHostID(), a.run));
  contextMenu(x, y, [
    { header: a.title },
    { label: '接入', icon: 'terminal', disabled: unknown, onClick: attach },
    { label: '看最近输出', icon: 'eye', disabled: busy || a.state === 'interrupted', title: a.state === 'interrupted' ? '已停止的会话没有最近输出可读；接入后可以看完整对话' : '', onClick: () => backgroundAction(a, 'logs') },
    { label: '停止…', icon: 'x', disabled: busy || a.state === 'interrupted', title: '对话会保留，之后可以再接入', onClick: () => backgroundAction(a, 'stop') },
    '-',
    { label: '删除…', icon: 'trash', danger: true, disabled: busy, title: '删除会话和它的 worktree；有未推送的提交时会先问你', onClick: () => backgroundAction(a, 'rm') },
  ], { anchor, label: `后台会话 ${a.title} 菜单` });
}

export function backgroundRow(a, lvl) {
  const id = a.run, focus = focusRef(), ws = focus.wsID;
  const label = statusText(a.state);
  const attach = async () => {
    if (attaching.has(id) || unknown) return;
    attaching.add(id); repaint();
    try {
      await attachBackgroundSession({ ws, profile: a.profile, id: a.background.id }, { hostID: focus.hostID });
    } catch (e) { toastError('接入后台会话失败：', e); }
    finally { attaching.delete(id); repaint(); }
  };
  const more = h('button.btn.sm.bg-more', { type: 'button', 'aria-haspopup': 'menu', 'aria-label': `更多操作：${a.title}`, title: '看最近输出、停止、删除',
    onclick: (e) => { e.stopPropagation(); const r = e.currentTarget.getBoundingClientRect(); rowMenu(a, r.left, r.bottom + 2, e.currentTarget, attach); } }, icon('more'));
  return h('div.t-row.agent-row.bg-row', { role: 'treeitem', tabindex: '-1', 'aria-level': String(lvl + 1),
    'aria-label': `${a.profile}：${a.title}，后台会话，${label}，接入`, 'aria-selected': 'false',
    title: `${a.title}\n${a.background.cwd}\n${a.background.id} · ${label}`, dataset: { id }, style: { '--lvl': lvl }, onclick: attach,
    oncontextmenu: (e) => { e.preventDefault(); e.stopPropagation(); rowMenu(a, e.clientX, e.clientY, more, attach); } },
    h('span.tw', { 'aria-hidden': 'true' }), cliLogo(a.profile), h('span.nm', a.title),
    h('span.bg-status', acting.has(actingKey(focus.hostID, id)) ? '处理中…' : label), h('button.btn.sm', { type: 'button', disabled: unknown || attaching.has(id),
      'aria-label': `接入后台会话 ${a.title}`, onclick: (e) => { e.stopPropagation(); attach(); } }, attaching.has(id) ? '接入中…' : '接入'), more);
}
