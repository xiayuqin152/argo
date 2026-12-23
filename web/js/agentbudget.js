// Budget guard UI: the card/pane chip, the threshold panel (a menu-styled
// popover, never a centered modal), the card menu entry and the one-shot
// notice toast. The thresholds, measurements and announcements all come from
// loomd's card `budget` view; this module only edits thresholds and offers
// the notice's actions.
import { h, icon, bus, cliLabel, store } from './util.js';
import { toast, registerDialog, menuOpen } from './ui.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { createImeGuard, bindImeGuard } from './ime.js';
import { app } from './state.js';
import {
  BUDGET_FIELDS, budgetOf, budgetRows, budgetSummary, thresholdInput,
  budgetFromInputs, noticeActions, budgetNoticeKey, costLine, budgetHints, budgetSavedText, unmeasuredCost,
} from './agentbudget-model.js';

const SEEN = 'loom.budgetSeen';
const SEEN_MAX = 200;

const titleOf = (card) => card?.title || cliLabel(card?.profile) || 'Agent';

function cardOf(run, hostID = activeHostID(), ws = null) {
  if (!run) return null;
  const target = hostID || activeHostID();
  const byWs = typeof app.agentsByWs?.bound === 'function' ? app.agentsByWs.bound(target) : app.agentsByWs;
  if (byWs) {
    if (ws && byWs.has?.(ws)) {
      const hit = (byWs.get(ws) || []).find((a) => a.run === run);
      if (hit) return hit;
    }
    for (const list of byWs.values?.() || []) {
      const hit = (list || []).find((a) => a.run === run);
      if (hit) return hit;
    }
  }
  if (target === activeHostID()) return app.agents?.get?.(run) || null;
  return app.agents?.bound?.(target)?.get?.(run) || null;
}

// ---------- panel ----------

let activeClose = null;

// openBudgetPanel edits thresholds for a run (run set) or prepares a launch
// budget (run null, onSaved called with the thresholds). view is the run's
// last budget view, for the current figures; card is the run's card, which
// tells a run without a budget whether its CLI reports live token counters.
export function openBudgetPanel({ run = null, hostID = null, ws = null, view = null, card = null, initial = null, title = '', anchor = null, x = null, y = null, onSaved = null } = {}) {
  activeClose?.(false);
  const targetHost = hostID || card?.hostID || activeHostID();
  const targetWs = ws || card?.ws || null;
  const thresholds = initial || view || {};
  const err = h('div.error-text', { role: 'alert' });
  const inputs = {};
  const fields = BUDGET_FIELDS.map(([kind, label, unit]) => {
    const suffix = kind === 'cost' ? `（${view?.currency || 'USD'}）` : unit ? `（${unit}）` : '';
    const input = h('input.text.budget-input', {
      type: 'text', inputmode: kind === 'cost' ? 'decimal' : 'numeric', autocomplete: 'off',
      value: thresholdInput(thresholds[kind]),
      'aria-label': `${label}预算${suffix}`,
      placeholder: kind === 'minutes' ? '例如 30' : kind === 'tokens' ? '例如 5000000 或 500万' : '例如 5',
    });
    inputs[kind] = input;
    return h('label.budget-field', h('span.budget-label', label + (unit ? `（${unit}）` : '')), input,
      kind === 'tokens' ? h('span.budget-unit', 'Token') : kind === 'cost' ? h('span.budget-unit', view?.currency || 'USD') : null);
  });

  let closed = false;
  const prev = document.activeElement;
  const close = (restore = true) => {
    if (closed) return;
    closed = true;
    if (activeClose === close) activeClose = null;
    dialog.remove();
    unbindIme();
    offHost();
    pop.remove();
    window.removeEventListener('resize', position);
    document.removeEventListener('pointerdown', outside, true);
    document.removeEventListener('keydown', escape, true);
    anchor?.setAttribute('aria-expanded', 'false');
    if (restore && prev?.isConnected) prev.focus?.({ preventScroll: true });
  };
  activeClose = close;
  const dialog = registerDialog({
    close: () => close(false),
    onShortcut: (id) => { if (id === 'closeTab') close(true); },
  });
  const offHost = bus.on('host', () => close(false));
  const ime = createImeGuard();
  const outside = (e) => {
    if (!dialog.isTop() || menuOpen()) return;
    if (!pop.contains(e.target) && !anchor?.contains?.(e.target)) close(false);
  };
  const escape = (e) => {
    if (!dialog.isTop() || menuOpen() || ime.ownsKeyDown(e)) return;
    if (e.key === 'Escape' && !e.defaultPrevented) { e.preventDefault(); e.stopPropagation(); close(true); }
  };

  let saving = false;
  const save = async (clear = false) => {
    if (saving || closed) return;
    const parsed = clear ? { budget: { minutes: 0, tokens: 0, cost: 0 } } : budgetFromInputs({
      minutes: inputs.minutes.value, tokens: inputs.tokens.value, cost: inputs.cost.value,
    });
    if (parsed.error) { err.textContent = parsed.error; inputs.minutes.focus(); return; }
    saving = true;
    err.textContent = '';
    try {
      if (run) {
        await apiFor(targetHost).setAgentBudget(run, parsed.budget);
        if (!closed) {
          close(true);
          toast(clear ? '已清除预算提醒' : budgetSavedText(parsed.budget, view, card));
        }
      } else {
        close(false);
        onSaved?.(parsed.budget);
      }
    } catch (e) {
      if (!closed) err.textContent = '保存失败：' + (e?.message || e);
    } finally { saving = false; }
  };

  const actions = [];
  if (view?.notice) {
    const n = view.notice;
    const live = cardOf(run, targetHost, targetWs) || card;
    const a = noticeActions(live);
    actions.push(h('div.budget-notice', { role: 'status' },
      h('div.budget-notice-text', n.text || '超出预算'),
      h('div.budget-notice-acts',
        h('button.btn.sm', { type: 'button', onclick: () => close(true) }, a.watch.label),
        h('button.btn.sm', { type: 'button', onclick: () => {
          close(false);
          if (targetHost === activeHostID() && (!targetWs || targetWs === app.wsId)) {
            bus.emit('open-agent', run);
          } else if (targetWs) {
            bus.emit('open-in-workspace', { hostID: targetHost, ws: targetWs, ctx: live?.context || null, then: () => bus.emit('open-agent', run) });
          }
        } }, a.open.label),
        h('button.btn.sm.danger', {
          type: 'button', disabled: a.interrupt.disabled ? 'disabled' : undefined, title: a.interrupt.title,
          onclick: async () => {
            const current = cardOf(run, targetHost, targetWs) || card;
            close(true);
            const { interruptAgent } = await import('./interrupt.js');
            await interruptAgent(current ? { ...current, hostID: current.hostID || targetHost } : null);
          },
        }, a.interrupt.label))));
  }
  if (view) {
    const rows = budgetRows(view);
    if (rows.length) actions.push(h('div.budget-now', rows.map((r) => h('div.budget-now-row',
      h('span', r.label), h('span.budget-now-value', `${r.usedText} / ${r.limitText}`)))));
    actions.push(h('div.budget-hint', `已运行 ${view.elapsedSeconds ? Math.floor(view.elapsedSeconds / 60) + ' 分钟' : '不到 1 分钟'} · ${costLine(view)}`));
    for (const line of budgetHints(view)) actions.push(h('div.budget-hint', line));
  } else if (unmeasuredCost(card)) {
    actions.push(h('div.budget-hint', '这个 CLI 没有实时累计 Token：Token 和费用预算都不会触发，只有时间预算可用'));
  }

  const pop = h('div.menu.budget-pop', { 'data-native-overlay': true, role: 'dialog', 'aria-label': '预算提醒', tabindex: '-1' },
    h('div.budget-head', h('strong', title ? `预算提醒 · ${title}` : '预算提醒'),
      h('button.icon-btn', { type: 'button', title: '关闭', 'aria-label': '关闭预算提醒', onclick: () => close(true) }, icon('x'))),
    actions,
    h('div.budget-fields', ...fields),
    h('p.budget-help', '只提醒，不停止也不换号。时间从设置预算起算；同一阈值只提醒一次，调高后到新的阈值会再提醒。'),
    err,
    h('div.budget-acts',
      run && (view || initial) ? h('button.btn.sm', { type: 'button', onclick: () => save(true) }, '清除') : null,
      h('button.btn.sm.primary', { type: 'button', onclick: () => save(false) }, '保存')));
  const unbindIme = typeof pop.addEventListener === 'function' ? bindImeGuard(pop, ime) : () => {};
  (document.getElementById('overlays') || document.body).append(pop);
  const position = () => {
    if (anchor?.isConnected) {
      const r = anchor.getBoundingClientRect();
      pop.style.left = Math.max(8, Math.min(r.left, innerWidth - pop.offsetWidth - 8)) + 'px';
      pop.style.top = Math.max(8, Math.min(r.bottom + 5, innerHeight - pop.offsetHeight - 8)) + 'px';
    } else {
      pop.style.left = Math.max(8, Math.min(x ?? innerWidth - pop.offsetWidth - 16, innerWidth - pop.offsetWidth - 8)) + 'px';
      pop.style.top = Math.max(8, Math.min(y ?? 72, innerHeight - pop.offsetHeight - 8)) + 'px';
    }
  };
  position();
  window.addEventListener('resize', position);
  anchor?.setAttribute('aria-expanded', 'true');
  document.addEventListener('pointerdown', outside, true);
  document.addEventListener('keydown', escape, true);
  inputs.minutes.focus();
  return pop;
}

// ---------- card menus ----------

// agentBudgetItems is the Agent's 「预算提醒…」 menu row (pane menu, sidebar
// row menu). The click opens the same popover.
export function agentBudgetItems(run, { anchor = null, x = null, y = null, hostID = null, ws = null, card = null } = {}) {
  const targetHost = hostID || card?.hostID || activeHostID();
  const targetWs = ws || card?.ws || null;
  const resolved = card || cardOf(run, targetHost, targetWs);
  const b = budgetOf(resolved);
  return [{
    label: b ? '预算提醒…' : '设置预算提醒…', icon: 'bell', sub: budgetSummary(b),
    title: '超过设置的时间、Token 或估算费用时提醒一次；只提醒，不停止 Agent。点开可以改阈值或清除',
    onClick: () => {
      const live = cardOf(run, targetHost, targetWs) || resolved;
      openBudgetPanel({ run, hostID: targetHost, ws: targetWs, view: budgetOf(live), card: live, anchor, x, y });
    },
  }];
}

// launchBudgetSummary is the ＋ menu row's subtitle for a chosen launch
// budget (null: not set).
export { budgetSummary as launchBudgetSummary };

// ---------- notice toast ----------

// remembered keeps one toast per announced crossing across page reloads, so
// a reload does not repeat a notice the user already saw. The map is bounded.
function remembered() {
  const m = store.get(SEEN, {});
  return m && typeof m === 'object' ? m : {};
}
function remember(seenKey, key) {
  const m = remembered();
  m[seenKey] = key;
  const keys = Object.keys(m);
  if (keys.length > SEEN_MAX) for (const k of keys.slice(0, keys.length - SEEN_MAX)) delete m[k];
  store.set(SEEN, m);
}

let noticeScanning = false;
function scanNotices() {
  if (noticeScanning) return;
  noticeScanning = true;
  queueMicrotask(() => {
    noticeScanning = false;
    const seen = remembered();
    for (const card of app.agents?.values?.() || []) {
      const b = budgetOf(card);
      const key = budgetNoticeKey(b);
      const hostID = card.hostID || activeHostID();
      const ws = card.ws || app.wsId;
      const seenKey = `${hostID}:${card.run}`;
      if (!key || seen[seenKey] === key || seen[card.run] === key) continue;
      remember(seenKey, key);
      const text = `「${titleOf(card)}」${b.notice.text || '超出预算'}`;
      toast(text, 'warn', {
        ms: 12000,
        action: { label: '查看', run: () => {
          const live = cardOf(card.run, hostID, ws) || card;
          openBudgetPanel({ run: card.run, hostID, ws, view: budgetOf(live), card: live, anchor: null });
        } },
      });
    }
  });
}
bus.on('agents', (d) => { if (!d?.wsID || d.wsID === app.wsId) scanNotices(); });
