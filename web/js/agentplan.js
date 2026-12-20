// v1.40 plan chip (「3/7」) and its popover. The chip sits on the sidebar agent
// row, the agent tab and the team members; hovering or clicking it lists every
// step. There is one popover; it follows its plan while it is open.
//
// Keyboard (UN-L bughunt_web a11y): inside the sidebar tree and the tab strip
// the chip is not a Tab stop (one stop per widget); the row's and the tab's
// menus offer 「查看计划」 and the palette has showAgentPlan, all via openPlan.
// In the session drawer the chip is a plain Tab stop (tabStop). Opened from the
// keyboard, the popover takes the focus and Esc gives it back.
import { h, bus } from './util.js';
import { registerDialog, dialogOpen, menuOpen } from './ui.js';
import { isImeOwned } from './ime.js';
import { captureFocusTarget, restoreFocus } from './focus.js';
import { planOf, planDone, currentStep, planHidden, chipText, chipLabel, stepMark } from './agentplan-model.js';

let pop = null;       // the open popover element
let open = null;      // {key, resolve, pinned, anchor, back}
let planDialog = null;
let hoverTimer = null, leaveTimer = null;

function syncPlanDialog() {
  if (open?.pinned && pop) {
    if (!planDialog && typeof registerDialog === 'function') {
      planDialog = registerDialog({
        close: () => close(false),
        onShortcut: (id) => { if (id === 'closeTab' || id === 'showAgentPlan') close(true); },
      });
    }
  } else if (planDialog) {
    const d = planDialog;
    planDialog = null;
    d.remove();
  }
}

// A plan chip for plan (null → no chip). key names the owner (run or run/member)
// so the popover can find its chip again after a re-render; resolve() returns
// the owner's current plan.
export function planChip(plan, key, resolve, { tabStop = false } = {}) {
  const p = planOf({ plan });
  if (!p) return null;
  const chip = h('button.plan-chip' + (planDone(p) ? '.done' : ''), {
    type: 'button', tabindex: tabStop ? '0' : '-1', title: chipLabel(p), 'aria-label': chipLabel(p), 'aria-haspopup': 'dialog',
    'aria-expanded': open?.key === key ? 'true' : 'false', dataset: { planKey: key, progress: chipText(p) }, style: { '--pct': `${Math.round((p.done / p.total) * 100)}%` },
    // detail 0: Enter/Space, not a pointer click.
    onclick: (e) => { e.stopPropagation(); clearTimeout(hoverTimer); toggle(chip, key, resolve, e.detail === 0); },
    onkeydown: (e) => { if (e.key === 'Enter' || e.key === ' ') e.stopPropagation(); },
    onpointerenter: (e) => { if (e.pointerType === 'mouse') { clearTimeout(leaveTimer); hoverTimer = setTimeout(() => show(chip, key, resolve, false), 180); } },
    onpointerleave: (e) => { if (e.pointerType === 'mouse') { clearTimeout(hoverTimer); leaveSoon(); } },
  }, planDone(p) ? h('span.plan-tick', { 'aria-hidden': 'true' }, '✓') : null, chipText(p));
  return chip;
}

function toggle(anchor, key, resolve, keyboard) {
  if (open?.key === key && open.pinned) { close(); return; }
  show(anchor, key, resolve, true, keyboard);
}

const resolveFallback = (fb) => (typeof fb === 'function' ? fb() : fb);

// The keyboard way in: prefer the first visible chip among `keys`. When a
// narrow tab hides every chip, use that chip's own visible tab/row so the
// popover stays with the same run instead of depending on the sidebar.
export function openPlan(keys, resolve, { fallbackAnchor = null } = {}) {
  const chips = keys.map((k) => document.querySelector(`.plan-chip[data-plan-key="${CSS.escape(k)}"]`)).filter(Boolean);
  for (const chip of chips) {
    if (chip.offsetParent === null) continue;
    show(chip, chip.dataset.planKey, resolve, true, true, fallbackAnchor);
    return !!pop;
  }
  for (const chip of chips) {
    const anchor = chip.closest('.tab, .t-row');
    if (!anchor || anchor.offsetParent === null) continue;
    show(anchor, chip.dataset.planKey, resolve, true, true, fallbackAnchor);
    return !!pop;
  }
  const fb = resolveFallback(fallbackAnchor);
  if (fb && fb.isConnected && fb.offsetParent !== null) {
    show(fb, keys[0] || 'floating', resolve, true, true, fallbackAnchor);
    return !!pop;
  }
  return false;
}

function show(anchor, key, resolve, pinned, keyboard = false, fallbackAnchor = null) {
  const back = keyboard && !pop?.contains(document.activeElement) ? document.activeElement : open?.back || null;
  if (open?.key === key) { open.pinned ||= pinned; open.anchor = anchor; if (fallbackAnchor) open.fallbackAnchor = fallbackAnchor; if (keyboard) { open.back = back; open.backTarget = captureFocusTarget(back); } syncPlanDialog(); fill(); if (keyboard) pop?.focus(); return; }
  close();
  open = { key, resolve, pinned, anchor, fallbackAnchor, back: keyboard ? back : null, backTarget: keyboard ? captureFocusTarget(back) : null };
  pop = h('div.plan-pop', { 'data-native-overlay': true, role: 'dialog', 'aria-label': '计划进度', tabindex: '-1',
    onpointerenter: () => clearTimeout(leaveTimer), onpointerleave: (e) => { if (e.pointerType === 'mouse') leaveSoon(); } });
  (document.getElementById?.('overlays') || document.body).append(pop);
  syncPlanDialog();
  fill();
  if (keyboard) pop?.focus();
}

function leaveSoon() {
  clearTimeout(leaveTimer);
  leaveTimer = setTimeout(() => { if (open && !open.pinned) close(); }, 250);
}

// A popover that holds the keyboard gives it back to where it was opened from
// (the row, the tab, the chip, the terminal), or to the node that replaced it.
function close(restore = true) {
  clearTimeout(hoverTimer); clearTimeout(leaveTimer);
  const d = planDialog;
  planDialog = null;
  d?.remove();
  if (!pop) return;
  if (open.anchor?.classList?.contains('plan-chip')) open.anchor.setAttribute('aria-expanded', 'false');
  const had = pop.contains(document.activeElement);
  const { back, backTarget } = open;
  pop.remove(); pop = null; open = null;
  if (restore !== false && had && back) restoreFocus(back, backTarget);
}

// Re-reads the plan and anchors the popover to the owner's current chip, which
// the sidebar and tabs rebuild on every update.
function fill() {
  if (!pop) return;
  const p = planOf({ plan: open.resolve() });
  const chip = document.querySelector(`.plan-chip[data-plan-key="${CSS.escape(open.key)}"]`);
  const owner = chip?.closest('.tab, .t-row');
  const fb = resolveFallback(open.fallbackAnchor);
  const anchor = chip && chip.offsetParent !== null ? chip
    : owner && owner.offsetParent !== null ? owner
      : open.anchor?.isConnected && open.anchor.offsetParent !== null ? open.anchor
        : fb && fb.isConnected && fb.offsetParent !== null ? fb : null;
  // A hover popover whose chip was rebuilt under a pointer that has since left
  // gets no leave event: it closes here.
  if (!p || !anchor || (!open.pinned && !anchor.matches(':hover') && !pop.matches(':hover'))) { close(); return; }
  open.anchor = anchor;
  if (anchor === chip) anchor.setAttribute('aria-expanded', 'true');
  const step = currentStep(p);
  pop.replaceChildren(
    h('div.pp-head', h('b', '计划'), h('span.pp-count' + (planDone(p) ? '.done' : ''), planDone(p) ? `✓ 全部完成 ${chipText(p)}` : chipText(p)),
      step ? null : h('span.pp-note', planDone(p) ? '' : '没有进行中的步骤')),
    h('ol.pp-list', p.items.map((i) => h('li.pp-item.' + i.status.replace('_', '-'), { 'aria-current': i.status === 'in_progress' ? 'step' : undefined },
      h('span.pp-mark', { 'aria-hidden': 'true' }, stepMark(i.status)),
      h('span.pp-text', i.text),
      h('span.sr-only', i.status === 'done' ? '（已完成）' : i.status === 'in_progress' ? '（进行中）' : '（未开始）')))),
    ...(planHidden(p) ? [h('div.pp-more', `另有 ${planHidden(p)} 项未列出`)] : []));
  position(anchor);
}

function position(anchor) {
  const r = anchor.getBoundingClientRect();
  const b = pop.getBoundingClientRect();
  const left = Math.min(Math.max(8, r.left), window.innerWidth - b.width - 8);
  let top = r.bottom + 4;
  if (top + b.height > window.innerHeight - 8) top = Math.max(8, r.top - b.height - 4);
  pop.style.left = `${left}px`;
  pop.style.top = `${top}px`;
}

document.addEventListener('pointerdown', (e) => {
  if (!pop || (planDialog && !planDialog.isTop()) || menuOpen()) return;
  if (!pop.contains(e.target) && !e.target.closest?.('.plan-chip')) close(false);
}, true);
document.addEventListener('keydown', (e) => {
  if (!pop || e.key !== 'Escape' || e.defaultPrevented || isImeOwned(e) || menuOpen()) return;
  if (planDialog ? !planDialog.isTop() : dialogOpen()) return;
  e.preventDefault();
  e.stopPropagation();
  close(true);
}, true);
window.addEventListener('resize', () => close(false));
// The chip belongs to one workspace/context. Keyboard navigation can switch
// without a pointerdown, which would otherwise leave the old popover floating
// over the new page; the sidebar also rebuilds its rows before agents updates.
bus.on('host', () => close(false));
bus.on('workspace', () => close(false));
bus.on('context', () => close(false));
bus.on('agents', () => { if (open) fill(); });
bus.on('agents-host', () => { if (open) fill(); });
