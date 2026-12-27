// 「重启 Agent（接着当前会话）」 (FT13-02): after changing a CLI's config
// (~/.codex/config.toml, Claude settings/MCP) or when its TUI hangs, loomd
// ends the run's terminal and starts the same run again on its native session
// (POST /api/agents/{run}/restart). The new terminal takes the old pane's
// place: same tab, same split. Entries: pane-head menu, tab menu, sidebar
// Agent row menu, palette 「重启当前 Agent」 and 「重启多个 Agent…」.
import { bus, h } from './util.js';
import { apiFor } from './api.js';
import { app, focusRef, stillFocused } from './state.js';
import { register } from './commands.js';
import { modal, toast } from './ui.js';
import { allPanes, paneOf, swapTerminal, adoptTerminal, defaultSize, codexContextDialog } from './terminals.js';
import { interruptAgent, openAgentPicker, currentCard, cardOf, titleOf } from './interrupt.js';
import { interruptBlock } from './interrupt-model.js';
import { restartBlock, busyNow, batchText } from './restart-model.js';

const restarting = new Set(); // `${hostID}\0${run}` with a request in flight on this page
const restartKey = (hostID, run) => `${hostID || 'self'}\u0000${run}`;
const eqHost = (x, y) => String(x || 'self').toLowerCase() === String(y || 'self').toLowerCase();

const paneOfRun = (run, hostID = focusRef().hostID, termID = '') => {
  if (typeof paneOf === 'function' && termID) {
    const fp = paneOf(termID, hostID);
    if (fp?.kind === 'terminal' && !fp.released && fp.agent?.run === run && eqHost(fp.hostID || hostID, hostID)) return fp;
  }
  return eqHost(focusRef().hostID, hostID)
    ? allPanes().find((p) => p.kind === 'terminal' && p.agent?.run === run && eqHost(p.hostID || hostID, hostID)) || null
    : null;
};

// send asks loomd once; busy (409 code busy) comes back as {busy: message}.
// profile restarts it on that CLI of its engine instead (「切换默认 CLI」).
async function send(a, force, profile, options = {}, focus = focusRef(), { hostID = focus?.hostID || a?.hostID || focusRef().hostID, requireFocus = !!focus, floatingPane = null } = {}) {
  const targetHost = hostID || 'self';
  const floatingLive = () => !!(floatingPane && !floatingPane.released && floatingPane.floating && floatingPane.agent?.run === a?.run && (typeof paneOf !== 'function' || paneOf(floatingPane.id, targetHost) === floatingPane));
  if (requireFocus && !floatingLive() && (!stillFocused(focus) || (a?.hostID && !eqHost(a.hostID, targetHost)))) return { stale: true };
  const key = restartKey(targetHost, a.run);
  const pane = floatingLive() ? floatingPane : paneOfRun(a.run, targetHost, a?.terminal);
  restarting.add(key);
  pane?.showBanner?.('正在重启，接着原会话…');
  try {
    const res = await apiFor(targetHost).restartAgent(a.run, { force, ...(profile ? { profile } : {}), ...options, ...defaultSize() });
    const liveFloat = floatingLive();
    const onScope = liveFloat || (requireFocus ? stillFocused(focus) : eqHost(focusRef().hostID, targetHost));
    if (!onScope) return { res, ...(requireFocus ? { stale: true } : {}) };
    // The old pane gives its place to the new terminal; a page that no longer
    // shows it (another workspace) gets it on its next visit. A CLI that had
    // already exited left a shell in its terminal: loomd names no old terminal,
    // the shell stays and the resumed Agent opens in a new tab.
    const curPane = (liveFloat ? floatingPane : null) || paneOfRun(a.run, targetHost, a?.terminal) || pane;
    if (res.old || curPane) swapTerminal(res.old || curPane.id, res.terminal, targetHost);
    else if (eqHost(focusRef().hostID, targetHost) && a.ws === app.wsId) adoptTerminal(res.terminal, { placement: 'tab', focus: true });
    if (eqHost(focusRef().hostID, targetHost)) bus.emit('agents-changed');
    return { res };
  } catch (e) {
    if (pane && !pane.released && (eqHost(focusRef().hostID, targetHost) || pane.floating)) pane.showBanner?.(null);
    const stale = requireFocus && !floatingLive() && !stillFocused(focus);
    if (e.status === 409 && e.body?.code === 'busy') return { busy: e.message, ...(stale ? { stale: true } : {}) };
    return { error: e.message, ...(stale ? { stale: true } : {}) };
  } finally {
    restarting.delete(key);
  }
}

// restartAgent restarts card a; a turn in progress asks first: 「打断」 then
// restart, or force it (the CLI no longer reacts).
export async function restartAgent(a) {
  const focus = focusRef();
  const targetHost = a?.hostID || focus.hostID;
  const candPane = a?.terminal && typeof paneOf === 'function' ? paneOf(a.terminal, targetHost) : null;
  const floatingPane = candPane?.floating && !candPane.released && candPane.agent?.run === a?.run && eqHost(candPane.hostID || targetHost, targetHost) ? candPane : null;
  if (a?.hostID && !eqHost(a.hostID, focus.hostID) && !floatingPane) return null;
  const validScope = () => (floatingPane
    ? !floatingPane.released && floatingPane.floating && floatingPane.agent?.run === a?.run && (typeof paneOf !== 'function' || paneOf(floatingPane.id, targetHost) === floatingPane)
    : stillFocused(focus));
  const block = restartBlock(a);
  if (block) { toast(`${a ? `「${titleOf(a)}」` : ''}${block}`, 'warn'); return null; }
  if (restarting.has(restartKey(targetHost, a.run))) return null;
  let options = {};
  if (a.leader && a.engine === 'codex') {
    try {
      const detail = await apiFor(targetHost).agent(a.run);
      if (!validScope()) return null;
      const picked = await codexContextDialog({ initial: detail.codexContext, action: '按此选项重启', title: '重启 Codex LD（接着当前会话）' });
      if (!picked || !validScope()) return null;
      options = picked;
    } catch (e) { if (validScope()) toast(`读取 LD 上下文选项失败：${e.message}`, 'err'); return null; }
  }
  // The card already says a turn runs: ask before the request (loomd checks
  // again and answers 409 busy when the turn started since).
  const sendOpts = { hostID: targetHost, requireFocus: true, floatingPane };
  let out = busyNow(a) ? { busy: a.state === 'waiting' ? '它在等你回答：先在终端里回答或拒绝再重启，或强制重启。' : '先打断再重启，或强制重启（这一轮还没写进会话的内容会丢）。' } : await send(a, false, undefined, options, focus, sendOpts);
  if (!validScope()) return null;
  if (out.busy) {
    const stop = !interruptBlock(a);
    const pick = await modal({ title: `「${titleOf(a)}」还在运行这一轮`, center: true, body: h('p', out.busy),
      buttons: [{ label: '取消', value: null },
        stop ? { label: '先打断再重启', value: 'stop', primary: true } : null,
        { label: '强制重启', value: 'force', danger: true }].filter(Boolean) });
    if (!validScope()) return null;
    if (pick === 'stop') {
      const res = await interruptAgent({ ...a, hostID: targetHost });
      if (!validScope() || (!res?.stopped && res?.reason !== 'not_working')) return null;
      out = await send(a, false, undefined, options, focus, sendOpts);
    } else if (pick === 'force') out = await send(a, true, undefined, options, focus, sendOpts);
    else return null;
  }
  if (!validScope()) return null;
  if (out.res) toast(`已重启「${titleOf(a)}」，接着原会话`);
  else toast(`重启「${titleOf(a)}」失败：${out.busy || out.error}`, 'err');
  return out.res || null;
}

// restartBetweenTurns restarts card a only if loomd finds it between turns
// (FT52-02's list): {res}, {busy: message}, {error: message}, or {stale: true}; never forced.
export const restartBetweenTurns = (a) => {
  const focus = focusRef();
  const hostID = a?.hostID || focus.hostID;
  if (restarting.has(restartKey(hostID, a?.run))) return Promise.resolve({ busy: '正在重启，稍候' });
  return send(a, false, undefined, {}, focus, { hostID, requireFocus: true });
};

// restartMany restarts cards one after another (a burst of CLI starts would
// compete for the machine); busy ones are skipped, never forced.
export async function restartMany(list, { hostID } = {}) {
  const batchHost = hostID || list[0]?.hostID || focusRef().hostID;
  const outcomes = [];
  for (const a of list) {
    const cardHost = a.hostID || batchHost;
    const out = busyNow(a) ? { busy: true } : await send(a, false, undefined, {}, null, { hostID: cardHost, requireFocus: false });
    outcomes.push(out.error ? { error: `「${titleOf(a)}」${out.error}` } : out);
  }
  const { text, kind } = batchText(outcomes);
  toast(text, kind);
  return outcomes;
}

// restartOnProfile restarts cards one after another on `profile` (the status
// bar's 「切换默认 CLI」), same session. A card between turns is restarted; one
// mid-turn or waiting is skipped unless its run is in `confirmed`, which the
// user agreed to: a turn is interrupted first (and the restart is skipped if
// it does not stop), a waiting one is forced.
export async function restartOnProfile(list, profile, { confirmed = new Set(), label = profile, hostID } = {}) {
  const batchHost = hostID || list[0]?.hostID || focusRef().hostID;
  const outcomes = [];
  for (const a of list) {
    const cardHost = a.hostID || batchHost;
    let out;
    if (!busyNow(a)) out = await send(a, false, profile, {}, null, { hostID: cardHost, requireFocus: false });
    else if (!confirmed.has(a.run)) out = { busy: true };
    else if (a.state === 'waiting') out = await send(a, true, profile, {}, null, { hostID: cardHost, requireFocus: false });
    else {
      const stopped = await interruptAgent(a.hostID ? a : { ...a, hostID: cardHost });
      out = stopped?.stopped || stopped?.reason === 'not_working'
        ? await send(a, false, profile, {}, null, { hostID: cardHost, requireFocus: false })
        : { busy: true };
    }
    outcomes.push(out.error ? { error: `「${titleOf(a)}」${out.error}` } : out);
  }
  const { text, kind } = batchText(outcomes, label);
  toast(text, kind);
  return outcomes;
}

// restartItem is the menu entry for card a (pane head, tab, sidebar row).
export function restartItem(a) {
  if (!a) return null;
  const block = restartBlock(a);
  return { label: '重启（接着当前会话）', icon: 'refresh', disabled: !!block,
    title: block || (busyNow(a) ? '它还在运行这一轮：会先问你是打断还是强制重启' : '结束这个 Agent 的进程，用同一个会话重新启动（改了 CLI 配置或界面卡住时用）'),
    onClick: () => restartAgent(cardOf(a.run, a.hostID) || a) };
}

export const openRestartPicker = () => openAgentPicker({
  title: '重启多个 Agent', verb: '重启', empty: '没有可以重启的 Agent',
  hint: '依次结束每个选中的 Agent 的进程，用同一个会话重新启动，标签位置不变。还在运行这一轮的默认不勾选，勾上也会被跳过：先打断它们。',
  listed: (a) => !!a.terminal, block: restartBlock, checked: (a) => !busyNow(a), act: restartMany,
});

register('restartAgent', { title: '重启当前 Agent（接着当前会话）', icon: 'refresh', category: 'Agent',
  enabled: () => !!currentCard(), why: () => '先点一下要操作的 Agent 窗格（或只显示一个 Agent）', run: () => { restartAgent(currentCard()); return true; } });
register('restartAgents', { title: '重启多个 Agent…', icon: 'refresh', category: 'Agent', run: () => { openRestartPicker(); return true; } });
