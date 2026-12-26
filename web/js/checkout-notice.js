// FT33-03/04, BG67-01/02: a commit, discard, branch switch, stash, reset or
// pull in this Agent's shared checkout (the card's `checkout`, from loomd's
// checkout watch) shows once in the pane head. A commit notice opens that
// commit in review; the others are dismissed by the click. Seen ids stay in
// localStorage.
import { h, bus, store } from './util.js';
import { paneChips, allPanes } from './terminals.js';
import { noticeText, currentNotice, rememberSeen } from './checkout-notice-model.js';

const SEEN = 'loom.gitNotesSeen';
// A hidden chip still needs a name: e2e-misc checks every button has one.
const IDLE_LABEL = '共享检出的 git 提示';
const chips = new WeakMap(); // pane -> {btn, notice}

function paint(pane) {
  const c = chips.get(pane);
  if (!c) return;
  if (!pane.agent) {
    c.notice = null;
    c.btn.hidden = true;
    c.btn.setAttribute('aria-label', IDLE_LABEL);
    return;
  }
  const n = currentNotice(pane.card?.()?.checkout, new Set(store.get(SEEN, []) || []));
  c.notice = n;
  c.btn.hidden = !n;
  if (!n) {
    c.btn.setAttribute('aria-label', IDLE_LABEL);
    return;
  }
  const t = noticeText(n);
  c.btn.textContent = t.short;
  c.btn.title = t.title;
  c.btn.setAttribute('aria-label', t.title.replace(/\n/g, '，'));
  c.btn.dataset.kind = n.kind;
}

function open(pane) {
  if (!pane.agent?.run) return;
  const n = chips.get(pane)?.notice;
  if (!n) return;
  store.set(SEEN, rememberSeen(store.get(SEEN, []) || [], n.id));
  if (noticeText(n).action === 'commit') bus.emit('commit-review', { hostID: pane.hostID, ws: pane.ws, ctx: pane.ctx, repo: n.repo, commit: n.commit });
  paint(pane);
  for (const p of allPanes()) if (p !== pane) paint(p); // the same notice in another pane of this run
}

paneChips.push((pane) => {
  if (!pane.agent) return null;
  const btn = h('button.pane-git-note', { type: 'button', hidden: true, 'aria-label': IDLE_LABEL, onclick: () => open(pane) });
  chips.set(pane, { btn, notice: null });
  pane.onHeadUpdate?.(() => paint(pane));
  paint(pane);
  return btn;
});
bus.on('agents', (d) => { for (const p of allPanes()) if (chips.has(p) && (!d?.wsID || p.ws === d.wsID)) paint(p); });
bus.on('terminals-changed', () => { for (const p of allPanes()) if (chips.has(p)) paint(p); });
