// Pure rule for a terminal pane's 30px header (docs/api.md 「终端」 pane head).
//
// A split tab repeats nothing the tab strip or the pane above already shows: a
// program name equal to the tab label, and a directory equal to the previous
// pane's. A lone pane with no information at all (no name, directory, status,
// badge, remote mark, usage or session action) loses its header, so a single
// plain shell cannot sit under an empty 30px strip. Inside a split tab the
// header always stays, full-height and aligned: with nothing left to show it is
// a compact header holding the pane name and its close ✕, never an overlay. The
// 1px active-pane line is CSS, not this rule, and stays on top either way.
//
// The inputs are already-rendered facts. Pure so node --test can cover the
// rule without a DOM.
import { stateLabel, failLine } from './agentstate.js';
import { endReason, unexpectedEnd } from './end-reason-model.js';

export function paneHeadState({
  paneCount = 1, rich = false, name = '', label = '', dir = '', prevDir = null,
  status = false, tag = false, remote = false, usage = false, check = false, bcast = false, change = false, members = false, gitOp = false, badge = false,
} = {}) {
  const split = paneCount > 1;
  let hideName = split && !!name && name === label;
  const hideDir = split && !!dir && dir === prevDir;
  const info = (!hideName && !!name) || (!hideDir && !!dir)
    || status || tag || remote || usage || check || bcast || change || members || gitOp || badge;
  // A plain shell alone in its tab has no header even though its own name is
  // "information"; the tab strip already shows it. A rebase/merge stopped half
  // way in its repository (gitOp, FT30-01) or an active/collapsed tool badge
  // (browser/Mac/phone) is shown there all the same.
  let headless = (paneCount === 1 && !rich && !gitOp && !badge) || !info;
  // A split tab always keeps a real, full-height header (the close ✕ lives in
  // it, never as an overlay over the terminal). When de-duplication removed
  // every piece of information, bring the pane name back so the compact header
  // still holds the name plus the ✕ rather than an empty 30px strip.
  if (split && headless) {
    headless = false;
    if (name) hideName = false;
  }
  return { hideName, hideDir, headless };
}

// The small ✕ in a pane head: only while its tab holds two or more panes, and
// never for the one terminal borrowed into the floating window (that window has
// its own 放回原位置). A lone pane is closed from the tab strip's own ✕.
export function paneCloseVisible({ paneCount = 1, floating = false } = {}) {
  return !floating && paneCount > 1;
}

// FT4-04: a pane head names a launch that does not have full permission.
// Full permission is the default and gets no mark, so a row of panes is not
// covered in labels. The tooltip quotes the CLI arguments behind the level.
const PERMISSION = {
  full: { text: '完全自主', what: '启动时允许改文件和执行命令，不逐条确认' },
  edits: { text: '需确认', what: '部分改文件或运行命令要在终端里确认' },
  readonly: { text: '只读', what: '只能读，改动会被拒绝或要在终端里确认' },
  // BG56-01: dontAsk with allowed tools that may change things.
  limited: { text: '受限', what: '只自动放行列出的工具，其余一律拒绝' },
};
export function permissionMark(card, includeFull = false) {
  if (card?.permission === 'full' && !includeFull) return null;
  const p = PERMISSION[card?.permission];
  if (!p) return null;
  const args = Array.isArray(card.permissionArgs) ? card.permissionArgs.filter(Boolean).join(' ') : '';
  const allowed = Array.isArray(card.permissionAllowed) ? card.permissionAllowed.filter(Boolean) : [];
  const from = card.permissionFrom === 'launch' ? '启动时选的权限档' : 'CLI 参数设置';
  const lines = [`${p.what}。`];
  if (args) lines.push(`启动参数：${args}（${from}）`);
  if (card.permission === 'limited' && allowed.length) lines.push(`放行：${allowed.slice(0, 12).join('、')}${allowed.length > 12 ? ` 等 ${allowed.length} 项` : ''}`);
  return { level: card.permission, text: p.text, title: lines.join('\n') };
}

// WOW-06: why an Agent pane needs the user, as a chip beside the CLI name.
// An error says loomd's label (「上游出错」, a quota's reset time), a question
// 「等你回答」, and an end the user did not cause its UD-02 word (「退出码 1」,
// 「内存不足」). Working, done and a normal end add nothing. card is the
// agent card, alive whether its terminal process still runs.
export function paneStateChip(card, alive) {
  if (!card) return null;
  if (!alive) {
    const end = unexpectedEnd(card) ? endReason(card) : null;
    return end ? { kind: 'ended', text: end.short, title: end.long } : null;
  }
  if (card.state !== 'error' && card.state !== 'waiting') return null;
  const text = stateLabel(card);
  const why = card.state === 'error' ? failLine(card) || card.error : card.ask?.text;
  // failNote already leads with the label (「模型不可用：x-1」).
  return { kind: card.state, text, title: !why ? text : why.startsWith(text) ? why : `${text}：${why}` };
}
