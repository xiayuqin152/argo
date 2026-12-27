// Terminal broadcast input (docs/api.md v1.37): one tab's keyboard input and
// pastes fan out to that tab's other plain shell panes. Pure helpers only —
// pane/tab objects and the per-tab switch live in terminals.js — so the
// source classification and target selection run under `node --test`.
//
// The source is decided before the bytes are inspected:
//   * xterm's `onUserInput` marker (the `user` flag the pane passes alongside
//     onData) says whether the terminal generated the reply itself (DA/DSR/
//     colour/focus/window reports → user=false);
//   * pointer events (mousedown/wheel/drag) mark the pane, because xterm sends
//     mouse reports with user=true;
//   * paste events mark the pane, because xterm wraps a paste by the source
//     pane's own bracketed-paste mode.
// Byte filters below are defence in depth for an input that reached onData
// with no source marker; they never see pastes.
import { PASTE_START, bracketed, stripPasteMarkers, wantsBracket } from './linkage.js';

// X10/normal (DECSET 9/1000/1002/1003 without 1006): ESC [ M + three bytes.
const X10 = /^\x1b\[M[\x20-\xff]{3}$/;
// SGR 1006 and SGR-pixels 1016: ESC [ < Cb ; Cx ; Cy M/m.
const SGR = /^\x1b\[<\d+;\d+;\d+[Mm]$/;
// urxvt 1015: ESC [ Cb ; Cx ; Cy M.
const URXVT = /^\x1b\[\d+;\d+;\d+M$/;
// Focus in / focus out (DECSET 1004).
const FOCUS = /^\x1b\[[IO]$/;
// Replies to device/window queries that xterm answers by itself. Anchored on
// the whole event: xterm emits one reply per event and never mixes it with a
// keystroke.
const DEVICE = [
  /^\x1b\[\??>?=?[0-9;]*c$/, // DA1 / DA2 / DA3: ESC [ ... c
  /^\x1b\[\??[0-9]+(?:;[0-9]+)?R$/, // DSR / CPR: ESC [ row ; col R / ESC [ ? n R
  /^\x1b\[\??[0-9]+;?[0-9]*\$y$/, // DECRQM: ESC [ ? mode ; value $ y
  /^\x1b\[[468];[0-9]+;[0-9]+t$/, // window pixel/cell/size report
  /^\x1b\][0-9]+;[^\x07\x1b]*(?:\x07|\x1b\\)$/, // OSC 4/10/11/12 colour reply
  /^\x1bP[^\x1b]*\x1b\\$/, // DCS reply (e.g. XTVERSION)
];

export function isMouseReport(data) {
  return typeof data === 'string' && (X10.test(data) || SGR.test(data) || URXVT.test(data));
}
export function isFocusReport(data) {
  return typeof data === 'string' && FOCUS.test(data);
}
export function isDeviceReport(data) {
  return typeof data === 'string' && DEVICE.some((re) => re.test(data));
}

// 'keyboard' | 'paste' are broadcast; 'mouse' | 'focus' | 'reply' are not.
// `user` is xterm's onUserInput marker: false means the terminal answered a
// query by itself (DA/DSR/colour/focus/window), which is never user input.
export function classifyInput(data, { user = true, source = 'keyboard' } = {}) {
  if (!user) return 'reply';
  if (source === 'mouse' || isMouseReport(data)) return 'mouse';
  if (source === 'paste') return 'paste';
  if (isFocusReport(data)) return 'focus';
  if (isDeviceReport(data)) return 'reply';
  return 'keyboard';
}
export const broadcastable = (kind) => kind === 'keyboard' || kind === 'paste';

// A pane that may take part in broadcast: a live terminal that is not an
// agent, whether managed (`agent`) or a CLI started by hand (`agentCli`),
// and is not detached into the floating terminal overlay (`floating`).
export const plainShell = (p) => !!p && p.kind === 'terminal' && p.alive !== false && !p.agent && !p.agentCli && !p.floating;

// Every participating pane of the tab (the source included: its own keyboard
// input is what the other panes copy). FT160-01: a plain shell the user
// excluded for this broadcast (`excluded`) sits it out.
export function broadcastGroup(panes) {
  return (panes || []).filter((p) => plainShell(p) && !p.excluded);
}
// The panes that receive a copy of the input typed into `currentKey`; none
// when that pane was excluded (its input stays local).
export function selectBroadcastTargets(panes, currentKey) {
  if ((panes || []).some((p) => p.key === currentKey && p.excluded)) return [];
  return broadcastGroup(panes).filter((p) => p.key !== currentKey);
}
// 「广播 count/total 个终端」: members of the plain shells that could take part.
export function broadcastTally(panes) {
  return { count: broadcastGroup(panes).length, total: (panes || []).filter(plainShell).length };
}

// FT160-02: whether a target still runs the previous command, from the page's
// command blocks (the newest block running = busy). A shell without blocks
// (no shell integration, e.g. fish) cannot tell.
export function busyState(recs) {
  if (!recs?.size) return 'unknown';
  let latest = null;
  for (const [seq, rec] of recs) if (!latest || seq > latest.seq) latest = { seq, b: rec.b };
  return latest.b?.state === 'running' ? 'busy' : 'idle';
}
// targets: [{n (1-based place in the tab), busy}] → the status bar's note for
// a broadcast Enter, '' when no target is known to be busy. Nothing is held
// back: Ctrl-C and answers are meant for the running program.
export function busyEnterNote(targets) {
  const busy = targets.filter((t) => t.busy === 'busy').map((t) => t.n);
  if (!busy.length) return '';
  const unknown = targets.filter((t) => t.busy === 'unknown').map((t) => t.n);
  const at = (ns) => `第 ${ns.join('、')} 格`;
  return `这次回车有 ${busy.length} 个终端还在跑上一条命令（${at(busy)}）${unknown.length ? `；${at(unknown)}无法判断` : ''}`;
}
// Broadcast cannot mean anything with fewer than two participating shells.
export const shouldAutoStop = (groupCount, targetCount) => groupCount < 2 || targetCount < 1;

// The page keeps broadcast switches across tab-object rebuilds by stable tab
// id (same page session only). Given the stored entries ({id,ws}) and the tab
// ids of the current workspace's layout, return the switches whose tab really
// disappeared. Entries of other workspaces are not judged while they are not
// open: switching workspace must not turn their broadcast off.
export function missingBroadcastIds(entries, ws, liveIds) {
  const live = new Set(liveIds || []);
  return (entries || []).filter((e) => e && e.ws === ws && !live.has(e.id)).map((e) => e.id);
}

// An Enter beyond this many receiving terminals asks once per broadcast
// session. A paste counts as an Enter in each target where it runs lines
// (FT59-01): it carries a newline and the target does not bracket it.
export const ENTER_CONFIRM_OVER = 8;
export const needsEnterConfirm = (targetCount, confirmed = false) => targetCount > ENTER_CONFIRM_OVER && !confirmed;
// The held Enter after the answer (BG238-02, BG270-02): it goes to the panes
// that were asked about (`targets`, the ones that got the typed line) and
// still receive at the moment of the answer (`now()`): a pane excluded or
// closed meanwhile gets none, nor one that joined meanwhile without the
// line. `count` is what the question counts (FT59-01: a paste only where
// it runs lines). `true` means the input is held back (or already was).
export function guardEnter(meta, targets, { ask, live, now, send, cancel }, count = targets.length) {
  if (!meta || !needsEnterConfirm(count, meta.enterConfirmed)) return false;
  if (meta.enterPending) return true;
  meta.enterPending = true;
  const asked = new Set(targets.map((t) => t.key));
  ask().then((yes) => {
    meta.enterPending = false;
    if (!live()) return;
    if (!yes) { cancel(); return; }
    meta.enterConfirmed = true;
    send(now().filter((t) => asked.has(t.key)));
  });
  return true;
}

export const pasteRunsLines = (payload) => /[\r\n]/.test(payload) && !payload.startsWith(PASTE_START);

// A paste is broadcast as its cleaned text: markers from the source pane's own
// bracketed mode are removed, then each target wraps it by its own mode.
export function pasteForTarget(text, target) {
  const inner = stripPasteMarkers(text);
  return wantsBracket(inner, target) ? bracketed(inner) : inner;
}
