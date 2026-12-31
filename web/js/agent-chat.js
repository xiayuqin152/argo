// Live native transcript projection inside an existing terminal pane. The PTY
// remains mounted and connected; only this presentation and its polling pause.
import { h, bus, asset, icon, isMac } from './util.js';
import { apiFor } from './api.js';
import { approvalSnapshotVersion, agentApprovalCard, getCachedApprovalItems } from './agent-approvals.js';
import { app } from './state.js';
import { activeHostID, hostDirectory } from './host-client.js';
import { registerDialog, menuOpen } from './ui.js';
import { visiblePane, notePaneFocus, windowActive, centerOccluded } from './terminals.js';
import { renderMarkdown, renderInlineRichText, renderPersonaRelay } from './session-markdown.js';
import { inNativeShell } from './bridge.js';
import { handleTerminalLink, terminalLinkHint } from './link-actions.js';
import { askChoices, askLabels } from './ask-model.js';
import { CAP, hasCap } from './caps.js';
import { createImeGuard, bindImeGuard } from './ime.js';
import { newAttemptID, LINK_WAIT_MS } from './link.js';
import { cleanText, loadDrafts, setDraft, draftKey, pasteImageHint, isImageType, interjectActions, WAITING_REFUSAL, sendNowBlocked, queuedActions, queueCounts, preview, sourceLabel, laterText, withdrawFailure, nativeLabel, isDeliveryUnknown, UNKNOWN_DELIVERY_MESSAGE, normalizeDeliveryError, slashQuery, applySlash, replyText } from './delivery-model.js';
import { resolveTermPath } from './linkage.js';
import { checkFiles, safeForTerminal, mention, hasFiles, isVscodeDrag, vscodePaths } from './drop-format.js';
import { pastedImages, unsupportedImagesText } from './clip-model.js';
import { isRemoteDrag, readRemoteDrag } from './xfer-format.js';
import { chatScope, capChatReceipts, chatReceiptStatus, nearChatBottom, CHAT_DELIVERED_GRACE_MS, reconcileChatReceipts, isSlashCommandText, chatSlashMatches, resolveChatSendMode, backgroundActivitySummary } from './agent-chat-model.js';
import { slashTable } from './slash-commands.js';
import { usageMetrics, consumptionRows, cacheExpiryNote, resumeRefusal } from './usage.js';
import { chatModelNameOK, chatModelBlock } from './chat-model-model.js';
import { ChatWindow } from './agent-chat-window.js';
import { ChatNavigation } from './agent-chat-navigation.js';
import { ChatRail } from './agent-chat-rail.js';
import { ChatDelegations } from './agent-chat-delegation.js';
import { projectChat, chatElapsed, resolveToolFile } from './agent-chat-tools-model.js';
import { chatToolNode } from './agent-chat-tools.js';
import { isImage, fileURL, extractChatImagePaths, chatImageURL, unwrapPastedContent, stripNativeImagePlaceholders } from './images-model.js';
import { viewImage } from './images.js';
import { mediaURL, retryImageWithMediaKey } from './page-key.js';
import { copyText } from './clipboard.js';
import { openLocalPath } from './file-links.js';
import { createSourceLinkProber } from './source-link-prober.js';
import { questionAnswered } from './agent-seen.js';
import { toast, contextMenu } from './ui.js';
import { permissionMark } from './panehead-model.js';
import { messageQuote, messageComment, commentPreviewParts, formatChatPayload, MAX_INLINE_COMMENTS } from './quote-model.js';
import { resolveEffortBadge } from './chat-composer-status-model.js';
import { createContextRingControl } from './chat-composer-status.js';
import { createChatStatusFloat } from './chat-status-float.js';
import { MAX_CODE_CONTEXTS } from './code-context-model.js';
import { bindMessageQuote, quoteDraftFits } from './agent-chat-quote.js';
import { ChatSelectionBar } from './agent-chat-selection.js';
import { isChatFeedLive as chatFeedLive } from './chat-changes.js';

// A programmatic focus (updateComposer, restoreFocus) must not silently clear
// an unseen finished turn while the window is unfocused, hidden, or occluded
// by Overview/Settings. A visible floating pane sits above Overview and outside
// #center, so its own interactions are not blocked by center occlusion.
// In VM tests the terminals.js imports are absent; the fallback keeps the same
// browser defaults (missing hasFocus means focused).
function chatWindowActive(pane = null) {
  if (typeof windowActive === 'function') return windowActive(pane);
  if (typeof document === 'undefined' || document.hidden) return false;
  if (!(typeof document.hasFocus !== 'function' || document.hasFocus() || (typeof nativeWindowKey !== 'undefined' && nativeWindowKey === true))) return false;
  const isFloat = !!pane && (
    (typeof floating !== 'undefined' && floating?.pane === pane)
    || (typeof isFloating === 'function' && isFloating(pane))
    || (typeof floating !== 'undefined' && !!floating?.owns?.(pane))
    || pane.floating === true
  );
  if (isFloat) return typeof floating === 'undefined' || !floating || typeof floating.visible !== 'function' || !!floating.visible(pane);
  const occluded = typeof centerOccluded === 'function'
    ? centerOccluded()
    : (typeof document.getElementById === 'function' && (() => {
        const m = document.getElementById('main'), o = document.getElementById('overview');
        if (o && o === m) return false;
        return !!m?.classList?.contains?.('settings-active') || !!(o && !o.hidden);
      })());
  return !occluded;
}
let deliverMessage;
let chatQueueActions = null;
export function setChatDelivery(fn, extras = null) { deliverMessage = fn; chatQueueActions = extras || null; }
const UPLOAD_NOTE = '正在上传附件…';
const PURE_GROW = new Set(['insertText', 'insertLineBreak', 'insertCompositionText']);
function countNewlines(s) {
  let n = 0;
  for (let i = s.indexOf('\n'); i >= 0; i = s.indexOf('\n', i + 1)) n++;
  return n;
}
function resolveLocalImagePath(src, cwd = '', home = '') {
  if (typeof src !== 'string') return null;
  let p = src.trim();
  if (!p || p.startsWith('//') || /^[a-z][\w+.-]*:/i.test(p) || /[\x00-\x1f\x7f?#*]/.test(p)) return null;
  try { p = decodeURIComponent(p); } catch { return null; }
  if (!p || p.startsWith('//') || /^[a-z][\w+.-]*:/i.test(p) || /[\x00-\x1f\x7f?*]/.test(p)) return null;
  if (typeof isImage === 'function' && !isImage(p)) return null;
  if (typeof resolveTermPath === 'function') return resolveTermPath(p, cwd || '', home || '');
  let abs;
  if (p.startsWith('~/')) {
    if (!home || !home.startsWith('/')) return null;
    abs = `${home.replace(/\/+$/, '')}${p.slice(1)}`;
  } else if (p.startsWith('/')) {
    abs = p;
  } else {
    if (!cwd || !cwd.startsWith('/')) return null;
    abs = `${cwd.replace(/\/+$/, '')}/${p}`;
  }
  const out = [];
  for (const seg of abs.split('/')) {
    if (!seg || seg === '.') continue;
    if (seg === '..') out.pop();
    else out.push(seg);
  }
  return '/' + out.join('/');
}
function isQueueItemUnknown(it) {
  return !!(it?.deliveryUnknown || (it?.native && it.native.state !== 'accepted'));
}
const CHAT_IMAGE_STRIP_SEL = 'button.chat-attachment-preview, button.chat-image-thumb, button.image-thumb';
function handleChatImageStripKey(container, e) {
  if (!container || !e || e.metaKey || e.ctrlKey || e.altKey || e.shiftKey) return;
  if (e.isComposing || e.keyCode === 229) return;
  if (e.key !== 'ArrowLeft' && e.key !== 'ArrowRight') return;
  const current = e.target?.closest?.(CHAT_IMAGE_STRIP_SEL);
  if (!current || !container.contains?.(current)) return;
  if (typeof container.querySelectorAll !== 'function') return;
  const items = [...container.querySelectorAll(CHAT_IMAGE_STRIP_SEL)].filter((el) => !el.disabled && !el.hidden);
  const i = items.indexOf(current);
  if (i < 0 || items.length < 2) return;
  const nextIndex = Math.max(0, Math.min(items.length - 1, i + (e.key === 'ArrowRight' ? 1 : -1)));
  e.preventDefault();
  e.stopPropagation();
  if (nextIndex === i) return;
  const target = items[nextIndex];
  target.focus();
  target.scrollIntoView?.({ block: 'nearest', inline: 'nearest' });
}
function bindChatImageStrip(el) {
  el?.addEventListener?.('keydown', (e) => handleChatImageStripKey(el, e));
  return el;
}
function onCopyAnimEnd(e) {
  const btn = e.currentTarget || e.target;
  if (e.target === btn && (!e.animationName || e.animationName === 'chat-copy-hold')) {
    delete btn.dataset.copied;
    btn.removeEventListener?.('animationend', onCopyAnimEnd);
  }
}
function flashCopyButton(btn) {
  if (!btn?.dataset) return;
  if (btn.dataset.copied === 'true') {
    delete btn.dataset.copied;
    void btn.offsetWidth;
  }
  btn.dataset.copied = 'true';
  btn.addEventListener?.('animationend', onCopyAnimEnd);
}
function onCommentFlashEnd(e) {
  const node = e.currentTarget || e.target;
  if (!e.animationName || e.animationName === 'chat-comment-flash') {
    clearCommentFlash(node);
  }
}
function clearCommentFlash(node) {
  if (node?._commentFlashTimer && typeof clearTimeout === 'function') {
    clearTimeout(node._commentFlashTimer);
    node._commentFlashTimer = 0;
  }
  if (node?.dataset) delete node.dataset.commentFlash;
  node?.removeEventListener?.('animationend', onCommentFlashEnd);
}
function prefersReducedMotion() {
  try {
    return typeof matchMedia === 'function' && !!matchMedia('(prefers-reduced-motion: reduce)').matches;
  } catch {
    return false;
  }
}
function flashCommentSource(node) {
  if (!node?.dataset) return;
  if (node._commentFlashTimer && typeof clearTimeout === 'function') {
    clearTimeout(node._commentFlashTimer);
    node._commentFlashTimer = 0;
  }
  if (node.dataset.commentFlash === 'true') {
    delete node.dataset.commentFlash;
    void node.offsetWidth;
  }
  node.dataset.commentFlash = 'true';
  node.addEventListener?.('animationend', onCommentFlashEnd);
  // Reduced motion sets `animation: none`, so animationend never fires and
  // the highlight attribute/listener would stay stuck on the message node.
  if (prefersReducedMotion() && typeof setTimeout === 'function') {
    node._commentFlashTimer = setTimeout(() => {
      node._commentFlashTimer = 0;
      clearCommentFlash(node);
    }, 1000);
  }
}
function dispatchDisclosureToggle(det) {
  if (typeof det.dispatchEvent === 'function' && typeof Event === 'function') {
    det.dispatchEvent(new Event('toggle'));
  } else if (typeof det.event === 'function') {
    det.event('toggle');
  } else if (typeof det.listeners?.get === 'function') {
    const ev = { type: 'toggle', target: det, currentTarget: det };
    for (const l of [...(det.listeners.get('toggle') || [])]) (typeof l === 'function' ? l : l.fn)(ev);
  }
}
function chatImageSummary(it) {
  const count = it.images?.length || 0;
  return count > 1 ? `[${count} 张图片]` : count ? '[图片]' : '';
}
function outgoingPreview(it) {
  return preview(it.text, 120) || chatImageSummary(it);
}
function isUserNotice(row) {
  return row?.type === 'tool' && row.kind === 'user-notice';
}
function chatMessageModel(row) {
  if (!isUserNotice(row)) return row;
  return { ...row, type: 'message', role: 'assistant', text: typeof row.message === 'string' ? row.message : '', images: undefined };
}
function isVisibleTurnMessage(row) {
  return row?.type === 'message' && (
    (typeof row.text === 'string' && row.text.trim().length > 0)
    || (Array.isArray(row.images) && row.images.length > 0)
  );
}
function isPinnedTurnItem(row) {
  return row?.type === 'tool' && (row.kind === 'plan' || row.kind === 'plan-doc' || row.kind === 'question' || row.kind === 'user-notice');
}
function isTurnActivity(row) {
  return row?.type === 'thinking' || row?.kind === 'reads' || row?.type === 'tool' && !isPinnedTurnItem(row);
}
function validProcessTime(at) {
  return typeof at === 'string' && !!at.trim() && Number.isFinite(Date.parse(at));
}
function processState(items) {
  let failed = 0, pending = 0;
  let reads = 0, searches = 0, edits = 0, commands = 0, other = 0;
  for (const child of items) {
    const rows = child.kind === 'reads' ? child.children : [child];
    for (const row of rows) {
      if (row.type !== 'tool') continue;
      if (row.failed) failed++;
      else if (!row.done) pending++;
      switch (row.kind) {
        case 'read': case 'list': reads++; break;
        case 'web': case 'search': searches++; break;
        case 'edit': edits++; break;
        case 'command': commands++; break;
        default: other++; break;
      }
    }
  }
  const summary = [reads && `${reads} 次读取`, searches && `${searches} 次检索`,
    commands && `${commands} 条命令`, edits && `${edits} 次编辑`, other && `${other} 次工具调用`]
    .filter(Boolean).join('  ·  ');
  const steps = reads + searches + edits + commands + other;
  return { failed, running: pending > 0, steps, summary };
}
function stepSummary(state, active, elapsed) {
  const { steps } = state;
  if (!steps) return '';
  if (active) return state.summary;
  const status = state.running || state.failed ? `共 ${steps} 步` : `已完成 ${steps} 步`;
  return elapsed ? `${status} · ${elapsed}` : status;
}
// Null retains pending native tools as the fallback for waiting/unknown states.
// Only explicit done/error settles the turn; working/compacting is active.
function processTurnRunning(card) {
  if (card?.state === 'working' || card?.compacting) return true;
  if (card?.state === 'done' || card?.state === 'error') return false;
  return null;
}
function foldTurnProcessRows(rows, turnId = '', turnLive = false, turnRunning = null) {
  const out = [];
  let seg = [];
  const flush = (endAt = '') => {
    if (!seg.length) return;
    const firstRow = seg[0];
    const firstNative = firstRow?.kind === 'reads' ? firstRow.children?.[0] : firstRow;
    const firstNativeId = firstNative?.id || firstRow?.id || turnId || 'turn';
    const startedAt = validProcessTime(firstNative?.at) ? firstNative.at : '';
    const endedAt = validProcessTime(endAt) ? endAt : '';
    out.push({
      id: `process:${firstNativeId}`,
      kind: 'process',
      children: seg,
      startedAt,
      endedAt,
      live: turnLive,
      running: null,
      isLast: false,
    });
    seg = [];
  };
  // Fold only contiguous tool/thinking activity into a process. Every
  // non-empty prose message (including Codex commentary updates) stays
  // directly in the turn body in chronological order.
  for (let i = 0; i < rows.length; i++) {
    const row = rows[i];
    if (isTurnActivity(row)) {
      seg.push(row);
      continue;
    }
    if (row?.type === 'message' && !isVisibleTurnMessage(row)) continue;
    if (isVisibleTurnMessage(row) || isPinnedTurnItem(row)) {
      flush(row.at);
      out.push(row);
      continue;
    }
    flush(row?.at);
    out.push(row);
  }
  flush('');
  if (out.length === 0) return rows;
  let lastProcIdx = -1;
  for (let i = out.length - 1; i >= 0; i--) {
    if (out[i].kind === 'process') { lastProcIdx = i; break; }
  }
  if (lastProcIdx >= 0) {
    for (let i = 0; i < out.length; i++) {
      if (out[i].kind !== 'process') continue;
      if (i === lastProcIdx) {
        out[i].isLast = true;
        out[i].running = turnRunning;
      } else {
        out[i].isLast = false;
        out[i].running = turnRunning === false ? false : null;
      }
    }
  }
  return out;
}
function moveNodeTo(target, el) {
  const prevParent = el.parentNode || el.parent;
  if (prevParent === target) return;
  target.append(el);
  if (prevParent && Array.isArray(prevParent.children)) {
    const idx = prevParent.children.indexOf(el);
    if (idx >= 0) prevParent.children.splice(idx, 1);
  }
}
function revealEnclosingDisclosures(node, stopAt = null, onOpen = null) {
  const chain = [];
  for (let cur = node?.parentElement || node?.parentNode || node?.parent; cur && cur !== stopAt; cur = cur.parentElement || cur.parentNode || cur.parent) {
    if (cur.tagName === 'DETAILS' || cur.classList?.contains?.('chat-process') || cur.classList?.contains?.('chat-tool')) {
      chain.push(cur);
    }
  }
  let opened = false;
  for (let i = chain.length - 1; i >= 0; i--) {
    const det = chain[i];
    if (!det.open) {
      onOpen?.(det);
      det.open = true;
      dispatchDisclosureToggle(det);
      opened = true;
    }
  }
  return opened;
}
const EFFORT_LABELS = { low: '低', medium: '中', high: '高', xhigh: '超高', max: '最高', auto: '自动' };
const EFFORT_OPTIONS = [
  { id: 'low', label: 'low', desc: '低 · 快速响应' },
  { id: 'medium', label: 'medium', desc: '中 · 平衡' },
  { id: 'high', label: 'high', desc: '高 · 深度推理' },
  { id: 'xhigh', label: 'xhigh', desc: '超高 · 复杂任务' },
  { id: 'max', label: 'max', desc: '最高 · 全力推理' },
  { id: 'auto', label: 'auto', desc: '自动 · 由 CLI 决定' },
];
const SLASH_CMD_FALLBACK_RE = /^\/([A-Za-z][A-Za-z0-9_:-]*)(?:[ \t]+[^\r\n]*)?$/;
function fallbackIsSlashText(text) {
  if (typeof isSlashCommandText === 'function') return isSlashCommandText(text);
  if (typeof text !== 'string') return false;
  const trimmed = text.trim();
  return !!trimmed && !/[\r\n]/.test(trimmed) && SLASH_CMD_FALLBACK_RE.test(trimmed);
}
const RASTER_IMAGE_RE = /\.(?:png|jpe?g|gif|webp)$/i;
const LEGACY_IMAGE_PREFIXES = ['请用 Read查看图片：', '请用图片查看工具查看图片：'];
const NON_IMAGE_KINDS = new Set(['message', 'comment', 'terminal', 'web', 'page', 'answer', 'path', 'requirements', 'code', 'restored']);
const ATTACHED_IMAGE_BLOCK_EXACT_RE = /^<attached_images>\r?\n((?:(?!<\/attached_images>)[\s\S])*?)\r?\n<\/attached_images>$/i;
function parseLegacyImagePath(raw) {
  let v = String(raw || '').trim();
  if (!v) return '';
  if (v.startsWith('@')) v = v.slice(1).trim();
  if (v.startsWith('"') && v.endsWith('"') && v.length >= 2) {
    try {
      const parsed = JSON.parse(v);
      v = typeof parsed === 'string' ? parsed : v.slice(1, -1);
    } catch { v = v.slice(1, -1); }
  } else if (v.startsWith("'") && v.endsWith("'") && v.length >= 2) {
    v = v.slice(1, -1);
  }
  return v.trim();
}
function nativeImagePathsOf(a) {
  if (!a || typeof a !== 'object') return null;
  if (typeof a.kind === 'string' && NON_IMAGE_KINDS.has(a.kind)) return null;
  const text = typeof a.text === 'string' ? a.text.trim() : '';
  const m = ATTACHED_IMAGE_BLOCK_EXACT_RE.exec(text);
  if (m) {
    const paths = [];
    for (const rawLine of m[1].split(/\r?\n/)) {
      const t = rawLine.trim();
      if (!t) continue;
      const p = parseLegacyImagePath(t.replace(/^path:\s*/i, ''));
      if (p) paths.push(p);
    }
    if (paths.length) return paths;
  }
  for (const prefix of LEGACY_IMAGE_PREFIXES) {
    if (text.startsWith(prefix)) {
      const rest = text.slice(prefix.length);
      if (!/[\r\n]/.test(rest)) {
        const p = parseLegacyImagePath(rest);
        if (p) return [p];
      }
    }
  }
  if (a.image === true) {
    const p = (typeof a.title === 'string' && a.title.trim()) || text;
    if (p) return [p];
  }
  return null;
}
function partitionChatAttachments(attachments) {
  const images = [];
  const otherAttachments = [];
  for (const a of Array.isArray(attachments) ? attachments : []) {
    if (!a) continue;
    const imgPaths = nativeImagePathsOf(a);
    if (imgPaths && imgPaths.length) images.push(...imgPaths);
    else otherAttachments.push(a);
  }
  return { images, otherAttachments };
}
const store = (() => { try { return window.localStorage; } catch { return null; } })();
if (!document.querySelector('link[data-loom="agent-chat"]')) document.head.append(h('link', { rel: 'stylesheet', href: asset('/css/agent-chat.css'), dataset: { loom: 'agent-chat' } }));

export class AgentChat {
  constructor(pane, syncChatFeed) {
    this.p = pane;
    this.syncChatFeed = syncChatFeed;
    this.api = apiFor(pane.hostID);
    this.scope = chatScope(pane);
    this.active = false;
    this.disposed = false;
    this.items = new Map();
    this.windowPage = new ChatWindow();
    this.pending = [];
    this.claimedEchoRows = new Map();
    this.attachments = [];
    this.attachmentPreviews = new Map();
    this.editingComment = null;
    this.flushCommentEdit = null;
    this.unbindCommentEditIme = null;
    this.queueView = null;
    this.queueController = null;
    this.queueActing = false;
    this.queueExpanded = false;
    this.draftCaret = null;
    this.pendingDraft = null;
    this.pendingUserEdited = false;
    this.retainedFromSession = '';
    this.draftGen = 0;
    this.hasLoadedOnce = false;
    this.unboundWritable = null;
    this.waitingDefaultModel = '';
    this.waitingModelSelection = '';
    this.waitingRun = '';
    this.clearedBanner = null;
    const initDead = this.p?.info?.alive === false;
    this.lifecycle = {
      alive: !initDead,
      exited: initDead,
      released: false,
      awaitingViewer: !initDead && this.p?.info?.awaitingViewer === true,
      exitCode: initDead && Number.isInteger(this.p?.info?.exitCode) ? this.p.info.exitCode : null,
    };
    this.lifecycleRenderKey = '';
    this.lastIdentity = null;
    this.attentionReceipts = new Set();
    this.resumingError = false;
    this.slashItems = [];
    this.slashIndex = 0;
    this.slashMenuOpen = false;
    this.slashLookupSeq = 0;
    this.slashLookupPending = false;
    this.effortOpen = false;
    this.seq = 0;
    this.stuck = true;
    this.start = this.end = 0;
    this.hydratingTranscript = false;
    this.mode = 'latest';
    this.terminalBtn = h('button', { type: 'button', 'aria-pressed': 'true', 'aria-label': '终端', title: '终端视图', onmousedown: (e) => e.preventDefault?.(), onclick: () => this.setActive(false, true) }, icon('terminal'));
    this.chatBtn = h('button', { type: 'button', 'aria-pressed': 'false', 'aria-label': '聊天', title: '聊天视图', onmousedown: (e) => e.preventDefault?.(), onclick: () => this.setActive(true, true) }, icon('chat'));
    this.toggle = h('div.agent-chat-toggle', { role: 'group', 'aria-label': 'Agent 视图', hidden: true }, this.terminalBtn, this.chatBtn);
    const acts = pane.head.querySelector('.acts');
    if (acts?.before) acts.before(this.toggle);
    else if (acts && pane.head?.insertBefore) pane.head.insertBefore(this.toggle, acts);
    else (acts || pane.head)?.prepend?.(this.toggle);
    this.earlier = h('button.chat-page.chat-earlier', { type: 'button', hidden: true, onclick: () => this.readEdge('before') }, '更早的消息');
    this.list = h('div.chat-list', { role: 'log', 'aria-label': '消息', 'aria-live': 'off' });
    this.list.addEventListener('keydown', (e) => {
      if (e.defaultPrevented || e.metaKey || e.ctrlKey || e.altKey || e.shiftKey || e.isComposing || e.keyCode === 229) return;
      const parentEl = (el) => el?.parentElement || el?.parentNode || null;
      const isDisclosure = (el) => el?.tagName === 'DETAILS' && (el.classList?.contains?.('chat-tool') || el.classList?.contains?.('chat-process') || el.classList?.contains?.('chat-raw') || el.classList?.contains?.('chat-event-details') || el.classList?.contains?.('delegate-row') || el.classList?.contains?.('delegate-group'));
      const directSummary = (det) => {
        for (const c of det?.children || []) if (c.tagName === 'SUMMARY') return c;
        return null;
      };
      if (e.key === 'Escape') {
        for (let cur = e.target; cur && cur !== this.list; cur = parentEl(cur)) {
          if (isDisclosure(cur) && cur.open) {
            e.preventDefault();
            e.stopPropagation();
            cur.open = false;
            dispatchDisclosureToggle(cur);
            this.reconcileDisclosureToggle();
            directSummary(cur)?.focus?.({ preventScroll: true });
            return;
          }
        }
        return;
      }
      if (e.target?.tagName !== 'SUMMARY') return;
      const det = parentEl(e.target);
      if (!isDisclosure(det)) return;
      const isVisibleSummary = (s) => {
        if (s?.tagName !== 'SUMMARY') return false;
        const owner = parentEl(s);
        if (!isDisclosure(owner) || owner.hidden || s.hidden) return false;
        for (let p = parentEl(owner); p && p !== this.list; p = parentEl(p)) {
          if (p.hidden) return false;
          if (p.tagName === 'DETAILS' && !p.open) return false;
        }
        return true;
      };
      if (e.key === 'ArrowRight') {
        e.preventDefault();
        if (!det.open) {
          det.open = true;
          dispatchDisclosureToggle(det);
          this.reconcileDisclosureToggle();
          return;
        }
        for (const s of det.querySelectorAll?.('summary') || []) {
          if (s !== e.target && isVisibleSummary(s)) {
            s.focus?.({ preventScroll: true });
            this.markUserScrollIntent();
            s.scrollIntoView?.({ block: 'nearest' });
            return;
          }
        }
        return;
      }
      if (e.key === 'ArrowLeft') {
        e.preventDefault();
        if (det.open) {
          det.open = false;
          dispatchDisclosureToggle(det);
          this.reconcileDisclosureToggle();
          return;
        }
        for (let p = parentEl(det); p && p !== this.list; p = parentEl(p)) {
          if (isDisclosure(p)) {
            const ps = directSummary(p);
            if (ps) { ps.focus?.({ preventScroll: true }); this.markUserScrollIntent(); ps.scrollIntoView?.({ block: 'nearest' }); }
            return;
          }
        }
        return;
      }
      if (e.key !== 'ArrowDown' && e.key !== 'ArrowUp' && e.key !== 'Home' && e.key !== 'End') return;
      let scope = det.closest?.('.chat-turn-body');
      if (!scope) {
        scope = det.closest?.('.chat-process');
        // Element.closest includes the element itself; a standalone .chat-process
        // must walk its siblings through the parent container instead.
        if (!scope || scope === det) scope = det.parentElement || this.list;
      }
      const summaries = [...(scope.querySelectorAll?.('summary') || [])].filter(isVisibleSummary);
      const idx = summaries.indexOf(e.target);
      if (idx < 0 || !summaries.length) return;
      let nextIdx = idx;
      if (e.key === 'ArrowDown') nextIdx = Math.min(summaries.length - 1, idx + 1);
      else if (e.key === 'ArrowUp') nextIdx = Math.max(0, idx - 1);
      else if (e.key === 'Home') nextIdx = 0;
      else if (e.key === 'End') nextIdx = summaries.length - 1;
      e.preventDefault();
      if (nextIdx !== idx) {
        summaries[nextIdx].focus?.({ preventScroll: true });
        this.markUserScrollIntent();
        summaries[nextIdx].scrollIntoView?.({ block: 'nearest' });
      }
    });
    this.clearedBar = h('div.chat-cleared-banner', { role: 'status', hidden: true });
    this.emptyTitle = h('h3', '正在读取会话');
    this.empty = h('div.chat-empty', this.emptyTitle);
    this.next = h('button.chat-page.chat-next', { type: 'button', hidden: true, onclick: () => this.readEdge('after') }, '后续消息');
    this.scroller = h('div.chat-scroll', { role: 'region', 'aria-label': '聊天记录', tabindex: '0' }, this.earlier, this.clearedBar, this.empty, this.list, this.next);
    this.queuePanel = h('div.chat-queue', { hidden: true, role: 'region', 'aria-label': '排队消息' });
    this.receiptPreview = h('span.chat-receipt-preview');
    this.receiptStatus = h('span.chat-receipt-status', { role: 'status' });
    this.receiptCount = h('span.chat-receipt-count');
    this.receiptList = h('div.chat-pending-list');
    this.receipts = h('details.chat-pending', { 'aria-label': '发送记录', hidden: true },
      h('summary.chat-pending-summary', icon('send'), this.receiptPreview, this.receiptStatus, this.receiptCount, icon('chevronDown')),
      this.receiptList);
    this.jumpLabel = h('span', '回到最新');
    this.jump = h('button.btn.sm.chat-jump', { type: 'button', hidden: true, onclick: () => this.latest() }, icon('chevronDown'), this.jumpLabel);
    this.inlineCardHost = h('div.chat-inline-card-host', { hidden: true });
    this.notice = h('div.chat-notice', { role: 'status' });
    this.cards = h('div.chat-cards', { role: 'region', 'aria-label': 'Agent 提问', 'aria-live': 'polite' });
    this.approvals = h('div.chat-approvals', { role: 'region', 'aria-label': '审批请求', 'aria-live': 'polite' });
    this.runText = h('span.chat-run-text');
    this.runTime = h('time.chat-run-time', { 'aria-hidden': 'true' });
    this.stopBtn = h('button.btn.sm.chat-stop', { type: 'button', title: '打断当前回复', 'aria-label': '打断当前回复', onclick: () => {
      this.stopFocus?.(); this.stopFocus = this.holdControlFocus(this.stopBtn); this.interrupt();
    } }, icon('stop'), h('span', '中断'), h('kbd', 'Esc'));
    this.lifecycleBar = h('div.chat-lifecycle-banner', { role: 'status', hidden: true });
    this.runStatus = h('div.chat-run', { hidden: true, role: 'status' }, h('span.chat-run-dot', { 'aria-hidden': 'true' }), this.runText, this.runTime, this.stopBtn);
    this.bgText = h('span.chat-bg-text');
    this.bgActionBtn = h('button.btn.sm.chat-bg-action', {
      type: 'button',
      hidden: true,
      'aria-label': '查看后台活动',
      onclick: () => this.openBackgroundActivity(),
    });
    this.bgStatus = h('div.chat-bg-status', { hidden: true, role: 'status' },
      h('span.chat-bg-dot', { 'aria-hidden': 'true' }), this.bgText, this.bgActionBtn);
    this.bgStatusKey = '';
    this.slashMenu = h('div.chat-slash-menu', { role: 'listbox', 'aria-label': '斜杠命令', hidden: true });
    this.effortPopover = h('div.chat-effort-popover', { role: 'dialog', 'aria-label': '选择推理强度', hidden: true });
    this.attachmentList = bindChatImageStrip(h('div.chat-attachments', { 'aria-label': '待发附件' }));
    this.draftWarning = h('div.chat-draft-warning', { role: 'status', hidden: true });
    this.basePlaceholder = '描述目标，或输入 / 使用命令…';
    this.latestTranscriptEnd = 0;
    this.ghostSuggestion = '';
    this.ghostStintKey = '';
    this.ghostProbeDoneKey = '';
    this.ghostConsumedKey = '';
    this.ghostProbe = null;
    this.ghostRetryTimer = null;
    this.ghostUnsupported = false;
    this.input = h('textarea.text.chat-input', { rows: '1', 'aria-label': '聊天消息', disabled: this.isDead(), placeholder: this.basePlaceholder, title: 'Enter 发送 · Shift+Enter 换行' });
    this.ghostTextEl = h('span.chat-ghost-text');
    this.ghostBadgeEl = h('kbd.chat-ghost-badge', {
      onmousedown: (e) => { e.preventDefault?.(); e.stopPropagation?.(); },
      onclick: (e) => { e.preventDefault?.(); e.stopPropagation?.(); this.acceptGhostSuggestion(); },
    }, 'Tab');
    this.ghostOverlay = h('div.chat-ghost-overlay', { hidden: true, 'aria-hidden': 'true' }, this.ghostTextEl, this.ghostBadgeEl);
    this.inputWrap = h('div.chat-input-wrap', this.input, this.ghostOverlay);
    this.fileInput = h('input.chat-file-input', { type: 'file', multiple: true, hidden: true, tabindex: '-1', 'aria-label': '选择附件', onchange: () => {
      if (this.disposed) return;
      const files = [...this.fileInput.files]; this.fileInput.value = '';
      if (files.length) this.addFiles(files);
      this.focus();
    } });
    this.extraBtn = h('button.chat-extra', { type: 'button', 'aria-label': '会话工具', title: '会话工具', 'aria-haspopup': 'menu',
      onclick: () => this.openComposerMenu() }, icon('plus'));
    this.attachBtn = h('button.btn.sm.chat-attach', { type: 'button', disabled: true, title: '添加附件，也可粘贴图片或拖入文件', onclick: () => this.fileInput.click() }, icon('paperclip'), h('span', '添加附件'));
    this.modelLabel = h('span.chat-model-label', '选择模型');
    this.modelLogo = h('span.chat-model-logo', { 'aria-hidden': 'true' });
    this.modelBtn = h('button.btn.sm.chat-model', { type: 'button', 'aria-label': '切换聊天模型', 'aria-haspopup': 'dialog', title: '查看当前模型并切换后续请求使用的模型', onclick: () => this.changeModel() }, this.modelLogo, this.modelLabel, icon('chevronDown'));
    this.effortLabel = h('span');
    this.effortBtn = h('button.chat-effort', {
      type: 'button', 'aria-label': '推理强度', 'aria-haspopup': 'dialog', 'aria-expanded': 'false', hidden: true,
      onclick: () => (this.effortOpen ? this.closeEffortPopover(true) : this.openEffortPopover()),
    }, icon('tune'), this.effortLabel, icon('chevronDown'));
    this.accessLabel = h('span');
    this.access = h('button.chat-access', { type: 'button', 'aria-label': '启动权限', hidden: true, onclick: () => this.showStatusCard() }, icon('shield'), this.accessLabel);
    this.contextRingCtl = typeof createContextRingControl === 'function' ? createContextRingControl({ onActivate: () => this.showUsageCard() }) : null;
    this.contextRing = this.contextRingCtl?.el || null;
    this.stopAction = h('button.chat-stop-action', { type: 'button', hidden: true, 'aria-label': '停止生成', title: '中断当前回复 · Esc', onclick: () => this.stopBtn.click() }, icon('stop'));
    this.keyboardHint = h('small.chat-keyboard-hint', 'Enter 发送 · Shift+Enter 换行');
    this.interruptSendBtn = h('button.btn.sm.chat-interrupt-send', { type: 'button', hidden: true, disabled: true, onmousedown: (e) => { if (this.editingComment) e.preventDefault(); }, onclick: () => this.send('interrupt') }, '打断并发送');
    this.interjectBtn = h('button.btn.sm.chat-interject', { type: 'button', hidden: true, disabled: true, onmousedown: (e) => { if (this.editingComment) e.preventDefault(); }, onclick: () => {
      if (this.interjectBtn.dataset?.when === 'queue') this.send('queue');
      else this.sendImmediate();
    } }, '插话');
    this.sendBtn = h('button.btn.primary.chat-send', { type: 'button', disabled: true, title: '发送消息 · Enter', onmousedown: (e) => { if (this.editingComment) e.preventDefault(); }, onclick: () => this.send() }, h('span', '发送'), icon('arrowUp'));
    this.composer = h('div.chat-composer', { tabindex: '-1' }, this.attachmentList, this.draftWarning, this.inputWrap,
      h('div.chat-compose-actions', this.extraBtn, this.attachBtn, this.access, ...(this.contextRing ? [this.contextRing] : []), this.modelBtn, this.effortBtn,
        this.keyboardHint, this.interruptSendBtn, this.interjectBtn, this.stopAction, this.sendBtn), this.fileInput);
    this.attention = h('div.chat-attention', this.cards, this.approvals);
    this.delegations = typeof ChatDelegations === 'function' ? new ChatDelegations(this) : null;
    this.dockStatus = h('div.chat-dock-status', ...(this.delegations?.dock ? [this.delegations.dock] : []), this.lifecycleBar, this.runStatus, this.bgStatus, this.queuePanel, this.receipts, this.inlineCardHost, this.notice);
    this.metaPath = h('span.chat-meta-path', icon('folder'));
    this.speedLabel = h('span');
    this.firstTokenLabel = h('span');
    this.speed = h('span.chat-speed', { hidden: true, title: '本会话最近一次有计时记录的输出速度' }, icon('meter'), this.speedLabel);
    this.firstToken = h('span.chat-first-token', { hidden: true, title: '本会话最近一次记录的首个 Token 延迟' }, icon('stopwatch'), this.firstTokenLabel);
    this.metaStats = h('div.chat-meta-stats', this.speed, this.firstToken);
    this.meta = h('div.chat-meta', this.metaPath, this.metaStats);
    this.dock = h('div.chat-dock', this.dockStatus, this.slashMenu, this.effortPopover, this.composer, this.meta);
    this.navigation = new ChatNavigation(this);
    if (this.navigation.actions) {
      if (this.toggle?.before) this.toggle.before(this.navigation.actions);
      else if (this.toggle && pane.head?.insertBefore) pane.head.insertBefore(this.navigation.actions, this.toggle);
      else pane.head?.append?.(this.navigation.actions);
    }
    this.rail = typeof ChatRail === 'function' ? new ChatRail(this) : null;
    this.selectionBar = typeof ChatSelectionBar === 'function' ? new ChatSelectionBar(this) : null;
    this.statusFloat = typeof createChatStatusFloat === 'function' ? createChatStatusFloat(this) : null;
    this.stage = h('div.chat-stage', this.scroller, ...(this.rail ? [this.rail.el] : []), ...(this.statusFloat ? [this.statusFloat.el] : []), this.jump, ...(this.selectionBar ? [this.selectionBar.el] : []));
    this.el = h('section.agent-chat', { hidden: true, 'aria-label': 'Agent 聊天' }, this.navigation.el, this.stage,
      this.attention, this.dock);
    if (this.navigation?.wide) this.el.classList?.toggle?.('chat-wide', true);
    pane.host.after(this.el);
    this.ime = createImeGuard();
    this.unbindIme = bindImeGuard(this.input, this.ime);
    this.input.addEventListener('compositionstart', () => this.syncGhostOverlay());
    this.input.addEventListener('compositionend', () => this.syncGhostOverlay());
    this.input.addEventListener('keydown', (e) => {
      e.stopPropagation();
      this.restoreDraftCaret();
      if (chatWindowActive(this.p)) this.p.markSeen();
      if (this.ime.ownsKeyDown(e)) return;
      if (this.handleSlashKeyDown(e)) return;
      if ((e.key === 'Tab' || e.key === 'ArrowRight') && !e.defaultPrevented
        && !e.shiftKey && !e.metaKey && !e.ctrlKey && !e.altKey && this.acceptGhostSuggestion()) {
        e.preventDefault();
        return;
      }
      if (e.key === 'Escape' && this.effortOpen && (!this.effortDialog || this.effortDialog.isTop()) && !(typeof menuOpen === 'function' && menuOpen())) {
        e.preventDefault();
        this.closeEffortPopover(true);
        return;
      }
      if (this.sessionMode && e.key === 'Escape' && !e.repeat && !e.defaultPrevented
        && !e.metaKey && !e.ctrlKey && !e.shiftKey && !e.altKey && !this.runStatus.hidden
        && !this.editingComment && this.navigation.panel.hidden) {
        e.preventDefault();
        this.stopBtn.click();
        return;
      }
      if (e.key === 'Escape' && !e.repeat && !e.defaultPrevented
        && !e.metaKey && !e.ctrlKey && !e.shiftKey && !e.altKey
        && !this.editingComment && this.navigation.panel.hidden && this.dismissGhostSuggestion()) {
        e.preventDefault();
        return;
      }
      const mac = typeof isMac !== 'undefined' && isMac;
      const mod = mac ? e.metaKey : e.ctrlKey;
      if (mod && !e.altKey && e.key.toLowerCase() === 'f') { e.preventDefault(); this.navigation.open('search'); return; }
      if (e.key === 'Enter') {
        if (mod && e.shiftKey && !e.altKey) { e.preventDefault(); this.sendImmediate(); return; }
        if (!e.shiftKey && !e.altKey) {
          e.preventDefault();
          if (mod && (this.p?.agent?.run || this.unboundWritable?.run)) this.send('queue');
          else this.send();
        }
      }
    });
    this.input.addEventListener('pointerdown', () => {
      this.draftCaret = null;
      if (typeof notePaneFocus === 'function') notePaneFocus(this.p.key);
    });
    this.input.addEventListener('focus', () => {
      if (typeof notePaneFocus === 'function') notePaneFocus(this.p.key);
      if (chatWindowActive(this.p)) this.p.markSeen?.();
      if (typeof document === 'undefined' || !document.hidden) this.p.restoreTerminalFocusReport?.();
      // WebKit applies its Tab caret after the focus event's default action.
      if (this.draftCaret != null) requestAnimationFrame(() => this.restoreDraftCaret());
    });
    this.approvalsLoaded = false;
    this.approvalsLoading = false;
    this.hadDraftPresence = false;
    this.draftCaretDirty = false;
    this.ignoreNextDockResize = false;
    this.minInputHeight = 0;
    this.input.addEventListener('input', (e) => { this.editDraft(); this.draftCaret = null; if (chatWindowActive(this.p)) this.p.markSeen(); this.syncDraftPresence(); this.scheduleSaveDraft(); this.scheduleResizeInput(e); this.updateComposer(); this.syncSlashMenu(); });
    this.input.addEventListener('select', () => { this.draftCaretDirty = true; if (document.activeElement === this.input) this.draftCaret = null; });
    this.input.addEventListener('blur', (e) => {
      if (!this.slashMenu?.contains?.(e?.relatedTarget)) this.closeSlashMenu();
      if (this.draftSaveTimer || this.draftCaretDirty) this.saveDraft();
    });
    const onFindKeyDown = (e) => {
      if (!this.active || this.disposed || e.isComposing || e.keyCode === 229 || this.ime.composing || this.navigation.ime.composing) return;
      const mac = typeof isMac !== 'undefined' && isMac;
      if ((mac ? e.metaKey : e.ctrlKey) && !e.altKey && e.key.toLowerCase() === 'f') {
        e.preventDefault(); e.stopPropagation(); this.navigation.open('search');
      }
    };
    this.el.addEventListener('keydown', (e) => {
      if (e.isComposing || e.keyCode === 229 || this.ime.composing || this.navigation.ime.composing) return;
      if (e.key === 'Escape' && this.effortOpen && (!this.effortDialog || this.effortDialog.isTop()) && !(typeof menuOpen === 'function' && menuOpen())) {
        e.preventDefault(); e.stopPropagation(); this.closeEffortPopover(true); return;
      }
      onFindKeyDown(e);
    });
    this.navigation.actions?.addEventListener?.('keydown', onFindKeyDown);
    this.toggle?.addEventListener?.('keydown', onFindKeyDown);
    this.bindAttachments();
    this.lastScrollGeom = null;
    this.pinningLayout = false;
    this.scrollPinSeq = 0;
    this.scrollPinFrame = 0;
    this.scrollPinFrame2 = 0;
    this.scrollPinFrame3 = 0;
    this.pendingScrollRestore = null;
    this.pendingIdentityCheck = false;
    this.identityProbeController = null;
    this.userScrollUntil = 0;
    this.userScrollAwayUntil = 0;
    this._inBottom = false;
    this.programmaticToggle = new WeakMap();
    this._revealingDisclosures = false;
    this._suppressedProgrammaticToggle = null;
    this.timer = 0;
    this.pollDelay = null;
    this.pendingJumpLatest = false;
    this.runTickTimer = null;
    this.scroller.addEventListener('scroll', () => {
      if (this._inBottom) return;
      if (!this.visible && !this.hasRecentUserScrollIntent()) return;
      const wasStuck = this.stuck;
      const prevTop = this.lastScrollGeom?.top;
      const geomChanged = this.hasScrollGeomChanged();
      if (wasStuck && this.mode === 'latest' && !this.hasRecentUserScrollAwayIntent() && (this.pinningLayout || geomChanged)) {
        if (!nearChatBottom(this.scroller)) this.bottom();
        else {
          this.recordScrollGeom();
          if (!this.jump.hidden) this.jump.hidden = true;
        }
        return;
      }
      const rawTop = this.scroller.scrollTop;
      const rawTopNum = rawTop || 0;
      this.stuck = this.mode === 'latest' && nearChatBottom(this.scroller);
      if (!wasStuck && this.stuck) this.userScrollAwayUntil = 0;
      if (this.earlier?.dataset?.holdSpace === 'true') {
        const maxScroll = Math.max(0, (this.scroller.scrollHeight || 0) - (this.scroller.clientHeight || 0));
        if (rawTopNum >= 60 || (maxScroll < 60 && nearChatBottom(this.scroller))) {
          const rectH = typeof this.earlier.getBoundingClientRect === 'function'
            ? (this.earlier.getBoundingClientRect()?.height || 0)
            : 28;
          const releaseH = rectH > 0 ? rectH + 16 : 0;
          const threshold = Math.max(60, releaseH);
          if (rawTopNum >= threshold || (maxScroll < threshold && rawTopNum >= releaseH && nearChatBottom(this.scroller))) {
            delete this.earlier.dataset.holdSpace;
            if (releaseH > 0) this.scroller.scrollTop = Math.max(0, rawTopNum - releaseH);
          }
        }
      }
      this.recordScrollGeom();
      const jumpHidden = this.stuck && this.mode === 'latest';
      if (this.jump.hidden !== jumpHidden) this.jump.hidden = jumpHidden;
      if (!geomChanged && this.hasRecentUserScrollIntent() && rawTop !== prevTop) {
        this.approachEdge(rawTop < prevTop);
      }
      if (!wasStuck && this.stuck && this.mode === 'latest' && this.tailEnd !== undefined && !this.loading) {
        this.schedulePoll(0);
      }
    }, { passive: true });
    this.imageBottomPending = false;
    const onImageSettle = (e) => {
      if (e?.target?.tagName !== 'IMG') return;
      this.scheduleImageSettle(e.target);
    };
    this.list.addEventListener('load', onImageSettle, true);
    this.list.addEventListener('error', onImageSettle, true);
    this.list.addEventListener('chat-image-settle', (e) => this.scheduleImageSettle(e?.target && e.target !== this.list ? e.target : null), true);
    this.list.addEventListener('chat-layout-settle', () => {
      if (!this.disposed && this.active && this.visible && !this.stuck) this.recordScrollGeom();
    }, true);
    this.list.addEventListener('click', (e) => {
      if (e?.defaultPrevented) return;
      const target = e?.target?.nodeType === 1 ? e.target : e?.target?.parentElement;
      const summary = target?.closest?.('summary');
      if (!summary || !this.list.contains?.(summary)) return;
      const interactive = target?.closest?.('button, a, input, select, textarea');
      if (interactive && summary.contains?.(interactive)) return;
      const det = summary.parentElement || summary.parentNode;
      if (!det || det.tagName !== 'DETAILS') return;
      let firstSummary = null;
      for (const c of det.children || []) {
        if (c.tagName === 'SUMMARY') { firstSummary = c; break; }
      }
      if (firstSummary !== summary) return;
      this.markUserScrollIntent();
    });
    this.list.addEventListener('toggle', (e) => {
      this._suppressedProgrammaticToggle = null;
      const det = e?.target;
      if (!det || det.tagName !== 'DETAILS' || this._revealingDisclosures) return;
      if (this.programmaticToggle?.has(det)) {
        const expected = this.programmaticToggle.get(det);
        this.programmaticToggle.delete(det);
        if (!!det.open === expected) {
          this._suppressedProgrammaticToggle = e;
          return;
        }
      }
      this.cancelLayoutPin();
      if (det.open && det.classList?.contains?.('chat-tool') && !det.chatFilled) {
        Promise.resolve().then(() => this.reconcileDisclosureToggle());
      } else {
        this.reconcileDisclosureToggle();
      }
    }, true);
    const onScrollInteract = (e) => {
      if (this.active && !this.disposed && chatWindowActive(this.p)) {
        this.p.markSeen?.();
      }
      if (e?.type === 'wheel' && (!Number.isFinite(e.deltaY) || e.deltaY === 0 || e.ctrlKey)) return;
      const away = !(e?.type === 'wheel' && e.deltaY > 0);
      this.markUserScrollIntent({ away });
      // A short page or the very edge won't dispatch another scroll event.
      if (e.type === 'wheel' && !e.target?.closest?.('pre, textarea, .chat-code')) {
        const s = this.scroller;
        const maxScroll = Math.max(0, (s?.scrollHeight || 0) - (s?.clientHeight || 0));
        if (maxScroll <= 0) {
          const now = Date.now();
          const lastAt = this._lastUnderfillEdgeAt || 0;
          const lastDir = this._lastUnderfillEdgeDir || '';
          const wantDir = away ? 'before' : 'after';
          // Prevent trackpad inertia packets and bounce-back ticks on an underfilled
          // viewport from machine-gunning or ping-ponging window slides.
          if (now - lastAt < (lastDir && lastDir !== wantDir ? 450 : 260)) return;
          this._lastUnderfillEdgeAt = now;
          this._lastUnderfillEdgeDir = wantDir;
          this.approachEdge(away);
        } else if (away ? (s?.scrollTop || 0) <= 1 : maxScroll - (s?.scrollTop || 0) <= 1) {
          this.approachEdge(away);
        }
      }
    };
    this.scroller.addEventListener('wheel', onScrollInteract, { passive: true });
    this.scroller.addEventListener('touchmove', onScrollInteract, { passive: true });
    this.scroller.addEventListener('pointerdown', (e) => {
      const scroller = this.scroller;
      if (!e || e.target !== scroller) return;
      if (!Number.isFinite(e.clientX) || !Number.isFinite(e.clientY)) return;
      if (typeof scroller.getBoundingClientRect !== 'function') return;
      const rect = scroller.getBoundingClientRect();
      if (!rect || !Number.isFinite(rect.left) || !Number.isFinite(rect.right)
        || !Number.isFinite(rect.top) || !Number.isFinite(rect.bottom)
        || !Number.isFinite(rect.width) || !Number.isFinite(rect.height)) return;
      const cw = scroller.clientWidth || 0;
      const ch = scroller.clientHeight || 0;
      const sw = scroller.scrollWidth || 0;
      const sh = scroller.scrollHeight || 0;
      const cs = typeof getComputedStyle === 'function' ? getComputedStyle(scroller) : null;
      const isRtl = cs?.direction === 'rtl';
      const parseBorder = (v, fb = 0) => {
        const n = parseFloat(v);
        return Number.isFinite(n) && n >= 0 ? n : fb;
      };
      const borderL = parseBorder(cs?.borderLeftWidth, !isRtl && Number.isFinite(scroller.clientLeft) ? scroller.clientLeft : 0);
      const borderR = parseBorder(cs?.borderRightWidth, 0);
      const borderT = parseBorder(cs?.borderTopWidth, Number.isFinite(scroller.clientTop) ? scroller.clientTop : 0);
      const borderB = parseBorder(cs?.borderBottomWidth, 0);
      const vGutter = rect.width - cw - borderL - borderR;
      const hGutter = rect.height - ch - borderT - borderB;
      const hitVertical = sh > ch && (isRtl
        ? (vGutter >= 4 ? e.clientX < rect.right - borderR - cw : e.clientX <= rect.left + borderL + 16)
        : (vGutter >= 4 ? e.clientX >= rect.left + borderL + cw : e.clientX >= rect.right - borderR - 16));
      const hitHorizontal = sw > cw && (hGutter >= 4
        ? e.clientY >= rect.top + borderT + ch
        : e.clientY >= rect.bottom - borderB - 16);
      if (hitVertical || hitHorizontal) this.markUserScrollIntent({ away: true });
    }, { passive: true });
    this.scroller.addEventListener('keydown', (e) => {
      if (e.defaultPrevented || e.target?.closest?.('input, textarea, select, [contenteditable=true]')) return;
      if (e.key === ' ' && e.target?.closest?.('summary, button')) return;
      if (e.key === 'PageUp' || e.key === 'Home' || e.key === 'ArrowUp' || (e.key === ' ' && e.shiftKey)) {
        this.markUserScrollIntent({ away: true });
        this.approachEdge(true);
      } else if (e.key === 'PageDown' || e.key === 'End' || e.key === 'ArrowDown' || e.key === ' ') {
        this.markUserScrollIntent({ away: false });
        this.approachEdge(false);
      }
    });
    const canPinVisible = () => !this.disposed && this.active && this.visible
      && this.stuck && this.mode === 'latest' && !this.hasRecentUserScrollAwayIntent()
      && (this.scroller?.clientHeight || 0) > 0 && (this.el?.clientWidth || 0) > 0;
    this.observer = new IntersectionObserver((entries) => {
      const wasVisible = this.visible;
      this.visible = entries.at(-1).isIntersecting;
      this.lastScrollerHeight = undefined;
      if (this.visible) {
        if (!wasVisible && this.active) {
          if (this.stuck && this.mode === 'latest' && !this.hasRecentUserScrollAwayIntent()) {
            this.pinToBottomAfterLayout({ immediate: (this.scroller?.clientHeight || 0) > 0 });
          } else if (!this.stuck && this.pendingScrollRestore && !this.pendingScrollRestore.stuck
            && !this.hasRecentUserScrollIntent()
            && this.scroller?.isConnected && (this.scroller?.clientHeight || 0) > 0) {
            const saved = this.pendingScrollRestore;
            this.pendingScrollRestore = null;
            this.restoreScrollState(saved);
          }
        }
        this.renderQuestion(); this.renderApprovals(); this.syncQueue(); this.updateComposer(); this.poll(); this.navigation.resume(); this.rail?.syncVisibility?.(); this.selectionBar?.syncVisibility?.();
      } else {
        this.cancelGhostProbe({ clearState: false });
        this.closeSlashMenu?.(); this.closeEffortPopover?.(false);
        this.stopRunTick?.(); this.cancelRead(); this.cancelQueueRead(); this.delegations?.pause(); this.navigation.pause(); this.rail?.syncVisibility?.(); this.selectionBar?.syncVisibility?.();
      }
    });
    this.observer.observe(pane.el);
    this.resizeObserver = new ResizeObserver((entries) => {
      if (this.disposed || !this.active) return;
      if (this.ignoreNextDockResize && Array.isArray(entries) && entries.length === 1 && entries[0]?.target === this.dock) {
        this.ignoreNextDockResize = false;
        if (this.el.clientWidth === this.lastInputWidth && this.el.clientHeight === this.lastElHeight) {
          const sh = this.scroller.clientHeight;
          if (sh !== this.lastScrollerHeight) {
            this.lastScrollerHeight = sh;
            if (canPinVisible()) this.bottom();
          }
          return;
        }
      }
      this.ignoreNextDockResize = false;
      if (canPinVisible()) this.bottom();
      else if (!this.stuck && this.pendingScrollRestore && !this.pendingScrollRestore.stuck
        && !this.hasRecentUserScrollIntent()
        && this.visible && this.scroller?.isConnected
        && (this.scroller?.clientHeight || 0) > 0 && (this.el?.clientWidth || 0) > 0) {
        const saved = this.pendingScrollRestore;
        this.pendingScrollRestore = null;
        this.restoreScrollState(saved);
      }
      this.scheduleResizeInput();
    });
    this.resizeObserver.observe(this.el);
    this.resizeObserver.observe(this.dock);
    this.resizeObserver.observe(this.attention);
    this.resizeObserver.observe(this.navigation.el);
    if (typeof document !== 'undefined' && document.fonts?.ready && typeof document.fonts.ready.then === 'function') {
      document.fonts.ready.then(() => {
        if (!canPinVisible()) return;
        const gap = (this.scroller.scrollHeight || 0) - (this.scroller.clientHeight || 0) - (this.scroller.scrollTop || 0);
        if (gap > 1) this.pinToBottomAfterLayout({ immediate: true });
      }, () => {});
    }
    this.onVisibility = () => {
      if (document.hidden) { if (this.localQueueTimer && typeof clearTimeout === 'function') { clearTimeout(this.localQueueTimer); this.localQueueTimer = 0; } this.cancelGhostProbe({ clearState: false }); this.closeSlashMenu?.(); this.closeEffortPopover?.(false); if (this.draftSaveTimer || this.draftCaretDirty) this.saveDraft(); this.stopRunTick?.(); this.cancelRead(); this.cancelQueueRead(); this.delegations?.pause(); this.navigation.pause(); this.rail?.syncVisibility?.(); this.selectionBar?.syncVisibility?.(); }
      else {
        if (this.active && this.visible) {
          this.p.restoreTerminalFocusReport?.();
          if (this.stuck && this.mode === 'latest' && !this.hasRecentUserScrollAwayIntent()) {
            this.pinToBottomAfterLayout({ immediate: true });
          }
        }
        this.renderQuestion(); this.renderApprovals(); this.syncQueue(); if (this.active && this.visible) this.updateComposer(); this.poll(); this.navigation.resume(); this.rail?.syncVisibility?.(); this.selectionBar?.syncVisibility?.();
      }
    };
    document.addEventListener('visibilitychange', this.onVisibility);
    this.unsub = bus.on('agents', (d) => {
      if (d?.hostID && d.hostID !== this.p.hostID) return;
      if (d?.wsID && d.wsID !== this.p.ws) return;
      if (this.active) {
        if (this.canRender()) {
          this.renderQuestion(); this.renderBackgroundStatus?.(this.currentCard());
        }
        this.syncQueue();
        if (this.mode === 'history' && this.canPoll()) {
          if (this.hasObservedSessionChange()) {
            if (!this.loading) this.schedulePoll(120);
          } else {
            this.pendingIdentityCheck = true;
            if (!this.loading) {
              const card = this.currentCard();
              this.schedulePoll(card?.state === 'working' || !!card?.compacting ? null : 150);
            }
          }
        }
        if (!this.loading && this.canPoll() && this.pollDelay > 1200) {
          const card = this.currentCard();
          if (card?.state === 'working' || !!card?.compacting) this.schedulePoll();
        }
      }
    });
    this.unsubAgentEvent = bus.on('agent-event', (m) => {
      if (!this.canPoll() || !m) return;
      if (m.hostID && m.hostID !== this.p.hostID) return;
      if (m.ws && m.ws !== this.p.ws) return;
      const run = this.p.agent?.run || '';
      if ((run && m.run === run) || (m.terminal && m.terminal === this.p.id)) {
        this.renderBackgroundStatus?.(this.currentCard());
        if (this.mode === 'history') this.pendingIdentityCheck = true;
        this.schedulePoll(150);
        if (run && m.run === run) this.syncQueue();
        this.rail?.onAgentActivity?.(m);
      }
    });
    this.unsubTerminalState = bus.on('terminal-state', (m) => {
      if (!this.canPoll() || !m || this.p.agent) return;
      if (m.hostID && m.hostID !== this.p.hostID) return;
      if (m.ws && m.ws !== this.p.ws) return;
      if (m.terminal !== this.p.id) return;
      this.renderBackgroundStatus?.(this.currentCard());
      if (this.mode === 'history') this.pendingIdentityCheck = true;
      this.schedulePoll(150);
      this.rail?.onAgentActivity?.(m);
    });
    this.unsubApproval = bus.on('agent-approval', ({ hostID, item, items, live = true, snapshot = 0 }) => {
      if (hostID !== this.p.hostID) return;
      if (items) {
        if (snapshot <= (this.approvalSnapshotBase || 0) || snapshot <= (this.approvalGlobalSnapshot || 0)) return;
        this.approvalGlobalSnapshot = snapshot;
        const own = this.p.ws ? items.filter((it) => !it?.workspace || it.workspace === this.p.ws) : items;
        this.approvalItems = new Map(own.map((it) => [it.id, it]));
        if (!this.approvalsLoading && !this.approvalsInFlight) this.approvalVersions?.clear?.();
        this.approvalsLoaded = true;
        this.renderApprovals();
        return;
      }
      if (!item || (this.p.ws && item.workspace && item.workspace !== this.p.ws)) return;
      this.approvalItems ||= new Map();
      if (live) {
        this.approvalVersions ||= new Map();
        this.approvalVersions.set(item.id, this.approvalSeq = (this.approvalSeq || 0) + 1);
      }
      this.approvalItems.set(item.id, item);
      if (this.approvalItems.size > 32) {
        for (const [id, it] of this.approvalItems) {
          if (this.approvalItems.size <= 32) break;
          if (it?.status !== 'pending' && it?.status !== 'approved' && !this.approvalCards?.has(id)) {
            this.approvalItems.delete(id);
            if (!this.approvalsLoading && !this.approvalsInFlight) this.approvalVersions?.delete?.(id);
          }
        }
      }
      this.renderApprovals();
    });
    this.unsubReplySuggestionSettings = typeof bus?.on === 'function' ? bus.on('reply-suggestion-settings-changed', (d) => {
      if (this.disposed) return;
      if (d?.hostID && this.p?.hostID && d.hostID !== this.p.hostID) return;
      this.cancelGhostProbe({ clearState: true });
      this.syncGhostOverlay?.();
      if (this.active && this.visible !== false) this.syncGhostSuggestionProbe?.();
    }) : null;
    this.unsubSettingsVisibility = typeof bus?.on === 'function' ? bus.on('settings-visibility', (open) => {
      if (open || this.disposed || this.ghostSuggestion) return;
      this.ghostProbeDoneKey = '';
      this.ghostStintKey = '';
      if (this.active && this.visible !== false) this.syncGhostSuggestionProbe?.();
    }) : null;
    this.onPageHide = () => {
      this.flushCommentEdit?.({ restoreFocus: false, silentInvalid: false, render: true });
      this.saveDraft();
    };
    window.addEventListener('pagehide', this.onPageHide);
    const token = this.preferenceToken();
    try { this.preferred = !!token && store?.getItem?.(this.scope) === token; } catch { this.preferred = false; }
  }
  static clearStoredPreference(pane) {
    if (!pane) return;
    try {
      const key = chatScope(pane);
      if (typeof store?.removeItem === 'function') store.removeItem(key);
      else store?.setItem?.(key, '');
    } catch { /* storage blocked */ }
  }
  preferenceToken() {
    const run = this.p?.agent?.run || '';
    if (run) return `chat:run:${run}`;
    const engine = this.p?.info?.unmanaged?.engine || (this.p?.info?.alive === false ? this.p?.info?.unmanagedExited?.engine : '') || '';
    return engine === 'claude' || engine === 'codex' ? `chat:unmanaged:${engine}` : '';
  }
  clearPreference() {
    this.terminalToken = null;
    this.preferred = false;
    this.storedPref = null;
    if (!this.scope) return;
    try {
      if (typeof store?.removeItem === 'function') store.removeItem(this.scope);
      else store?.setItem?.(this.scope, '');
    } catch { /* storage blocked */ }
  }
  get draftStoreKey() { return draftKey(`${this.p.hostID}:chat`); }
  draftTargetRun() {
    return this.waitingRun || this.draftRun || this.p?.agent?.run || '';
  }
  pendingDraftTarget() {
    return !(this.identity && this.identity.session) && !this.unboundWritable;
  }
  pendingDraftKey(run = this.draftTargetRun()) {
    return run ? `${this.p.ws}:${this.p.id}:pending:${run}` : '';
  }
  get draftID() {
    if (this.identity?.session) return `${this.p.ws}:${this.p.id}:${this.identity.session}`;
    if (this.unboundWritable) return `${this.p.ws}:${this.p.id}:unbound`;
    const run = this.draftTargetRun();
    return run ? this.pendingDraftKey(run) : `${this.p.ws}:${this.p.id}:unbound`;
  }
  get agentLabel() {
    const engine = this.identity?.engine || this.p?.agent?.engine || this.p?.info?.unmanaged?.engine
      || (this.p?.info?.alive === false ? this.p?.info?.unmanagedExited?.engine : '');
    return engine === 'codex' ? 'Codex' : 'Claude';
  }
  // Action responses may arrive after a native rebind, even to the same ID.
  sessionContext() { return { identity: this.identity, hostID: this.p.hostID, ws: this.p.ws, run: this.p.agent?.run || '' }; }
  sameSession(context) {
    if (this.disposed) return false;
    this.syncRun();
    return this.identity === context.identity && this.p.hostID === context.hostID && this.p.ws === context.ws && (this.p.agent?.run || '') === context.run;
  }
  syncRun() {
    const curRun = this.p.agent?.run || '';
    const prevIdentity = this.identity;
    const prevWasPending = !(prevIdentity && prevIdentity.session) && !this.unboundWritable;
    const prevRun = prevIdentity?.run || this.unboundWritable?.run || this.waitingRun || this.lastIdentity?.run || this.lifecycle?.releasedRun || this.draftRun || '';
    const identityChanged = !!prevIdentity && (prevIdentity.run || '') !== curRun;
    const unboundChanged = !!this.unboundWritable && (this.unboundWritable.run || '') !== curRun;
    const releasedChanged = !!this.lifecycle?.released && !!curRun && this.p.info?.alive !== false
      && curRun !== (prevIdentity?.run || this.lastIdentity?.run || this.lifecycle.releasedRun || '');
    const invalidated = identityChanged || unboundChanged || releasedChanged;
    const preText = this.input?.value || '';
    const preRefs = Array.isArray(this.attachments) ? [...this.attachments] : [];
    const preCaret = this.draftCaret ?? this.input?.selectionStart ?? 0;
    const preEdited = !!this.pendingUserEdited;
    if (releasedChanged) {
      this.lifecycle = { alive: true, exited: false, released: false, awaitingViewer: !!this.p.info?.awaitingViewer, exitCode: null };
      this.renderLifecycleBanner();
    }
    if (this.lastIdentity && invalidated && (this.lastIdentity.run || '') !== curRun) {
      this.lastIdentity = null;
    }
    if (invalidated) {
      if (prevRun && (preText || preRefs.length || preEdited) && (prevWasPending || !curRun)) this.draftRun = prevRun;
      this.invalidateSession('session', curRun);
    }
    if (prevRun && curRun && prevRun !== curRun) {
      const hasDraft = !!(preText || preRefs.length);
      // A pending target's old run is about to disappear from draftID; keep
      // the text under that run's own key before the composer switches (unless
      // invalidateSession above already saved and transitioned the composer).
      if (!invalidated && (hasDraft || preEdited) && prevWasPending && prevRun !== curRun
        && typeof store !== 'undefined' && typeof loadDrafts === 'function' && typeof setDraft === 'function' && this.p?.ws && this.p?.id) {
        const storeKey = this.draftStoreKey;
        const oldID = `${this.p.ws}:${this.p.id}:pending:${prevRun}`;
        const now = Date.now();
        const draft = { text: preText, caret: preCaret, refs: preRefs, ws: this.p.ws };
        if (typeof quoteDraftFits !== 'function' || quoteDraftFits(draft, now)) {
          setDraft(loadDrafts(store, storeKey), store, storeKey, oldID, draft, now);
        }
      }
      if (this.resumedDraft?.session !== 'unbound'
        && typeof store !== 'undefined' && typeof loadDrafts === 'function' && typeof setDraft === 'function' && this.p?.ws && this.p?.id) {
        const storeKey = this.draftStoreKey;
        const unboundID = `${this.p.ws}:${this.p.id}:unbound`;
        const drafts = loadDrafts(store, storeKey);
        if (drafts.has(unboundID)) setDraft(drafts, store, storeKey, unboundID, { text: '', refs: [] }, Date.now());
      }
      this.waitingRun = '';
      this.draftRun = curRun;
      this.draftCaret = null;
      this.pendingDraft = null;
      this.pendingUserEdited = false;
      this.draftGen = (this.draftGen || 0) + 1;
      if (this.input?.value) {
        this.input.value = '';
        if (this.el) this.resizeInput?.();
      }
      if (Array.isArray(this.attachments) && this.attachments.length) {
        this.attachments = [];
        if (this.attachmentsEl) this.renderAttachments?.();
      }
      let restored = false;
      if (typeof store !== 'undefined' && typeof loadDrafts === 'function' && this.p?.ws && this.p?.id) {
        const nextDraft = loadDrafts(store, this.draftStoreKey).get(`${this.p.ws}:${this.p.id}:pending:${curRun}`);
        if (nextDraft && (nextDraft.text || nextDraft.refs?.length)) {
          this.input.value = nextDraft.text || '';
          this.attachments = Array.isArray(nextDraft.refs) ? [...nextDraft.refs] : [];
          this.draftCaret = Math.min(nextDraft.caret || 0, this.input.value.length);
          if (this.attachmentsEl) this.renderAttachments?.();
          this.resizeInput?.();
          restored = true;
        }
      }
      if (hasDraft || restored) this.syncDraftPresence?.();
    } else if (curRun && !prevRun) {
      this.draftRun = curRun;
    }
  }
  resetSessionActions() {
    this.stopRunTick?.();
    this.clearScreenDialog();
    this.retryIntent = null;
    this.failedModelSwitch = null;
    this.modelSwitching?.restoreFocus?.();
    this.modelSwitching = null; this.modelBtn.disabled = false;
    this.stopFocus?.(); this.jumpFocus?.();
    this.stopFocus = this.jumpFocus = null;
    this.closeSlashMenu?.();
    this.closeEffortPopover?.(false);
    this.dismissInlineCard?.();
    this.editingComment = null;
    this.flushCommentEdit = null;
    this.unbindCommentEditIme?.();
    this.unbindCommentEditIme = null;
    this.selectionBar?.close?.();
    if (document.activeElement && (document.activeElement === this.stopBtn || document.activeElement === this.jump || document.activeElement === this.modelBtn || document.activeElement === this.bgActionBtn)) document.activeElement.blur?.();
    this.renderBackgroundStatus?.(null);
    this.interruptSeq = (this.interruptSeq || 0) + 1;
    this.cancelUploads(); this.cancelQueueRead(); this.stopBtn.disabled = false; if (this.stopAction) this.stopAction.disabled = false; this.answeredQuestion = this.answeredReviewID = this.answeredDialog = this.unknownQuestion = this.askKey = null;
    this.clearQuestionForm();
    this.pendingQuestionReply = null;
    this.pendingDialogAction = null;
    this.resumingError = false;
    this.queueView = null; this.queueExpanded = false; this.queueRenderKey = '';
    if (this.queuePanel) { this.queuePanel.hidden = true; this.queuePanel.replaceChildren(); }
    this.approvalCards = null; this.approvalKey = null;
    this.approvals.replaceChildren();
    this.cancelGhostProbe?.({ clearState: true });
  }
  cancelUploads() {
    for (const ctl of this.uploadControllers || []) ctl.abort();
    this.uploadControllers?.clear();
    // Only the retired uploads own this progress text; keep other notices.
    if (this.uploading && this.notice.textContent === UPLOAD_NOTE) this.notice.textContent = '';
    this.uploading = 0;
  }
  clearUploadState() {
    if ((this.uploadFailures || []).length || this.uploadReady) this.notice.textContent = '';
    this.uploadFailures = []; this.uploadReady = ''; this.uploadReadyVersion = 0;
  }
  updateUploadNotice() {
    const failures = this.uploadFailures || [], parts = [];
    if (this.uploadReady) parts.push(this.uploadReady);
    for (const failure of failures) parts.push(`附件未完成：${failure.files.join('、')}：${failure.message}${failure.pasteWarning ? `；${failure.pasteWarning}` : ''}`);
    if (this.uploading) parts.push(UPLOAD_NOTE);
    if (failures.length) parts.push('请重新粘贴或重新选择失败附件，也可仅发送已加入附件');
    if (parts.length) this.notice.textContent = parts.join('；');
    else if (!this.uploading && this.notice.textContent === UPLOAD_NOTE) this.notice.textContent = '';
  }
  currentEngine() {
    return this.identity?.engine
      || this.unboundWritable?.engine
      || this.p?.agent?.engine
      || this.p?.info?.unmanaged?.engine
      || (this.p?.info?.alive === false ? this.p?.info?.unmanagedExited?.engine : '')
      || this.lastIdentity?.engine
      || '';
  }
  isDead() {
    if (!this.lifecycle) return this.p?.info?.alive === false;
    return !this.lifecycle.alive || !!this.lifecycle.exited || !!this.lifecycle.released;
  }
  updateEmptyTitle() {
    if (!this.emptyTitle) return;
    const loadingFirst = !!this.loading && !this.hasLoadedOnce && !this.waiting
      && !this.isDead() && (this.items?.size || 0) === 0;
    const title = loadingFirst ? '正在读取会话' : (this.isDead() ? '暂无会话记录' : `与 ${this.agentLabel} 开始对话`);
    if (this.emptyTitle.textContent !== title) this.emptyTitle.textContent = title;
  }
  applyLifecycle(page = null) {
    const prev = this.lifecycle;
    const prevDead = this.isDead();
    const paneDead = this.p?.info?.alive === false;
    const pageDead = page
      ? (page.alive === false || page.exited === true || page.released === true)
      : (!paneDead && !!prev && (!prev.alive || !!prev.exited || !!prev.released));
    const alive = !(pageDead || paneDead);
    const exited = (page ? page.exited === true : !!prev?.exited) || pageDead || paneDead;
    const released = page ? page.released === true : (!!prev?.released && !alive);
    const releasedRun = released
      ? (page
        ? (page.identity?.run || this.identity?.run || this.lastIdentity?.run || (prev?.released ? prev.releasedRun : '') || this.p?.agent?.run || (typeof this.p?.releasedRun === 'string' ? this.p.releasedRun : ''))
        : (prev?.releasedRun || ''))
      : '';
    const awaitingViewer = alive && !exited && !released && (
      page
        ? (typeof page.alive === 'boolean' ? page.awaitingViewer === true : (page.awaitingViewer === true || this.p?.info?.awaitingViewer === true))
        : this.p?.info?.awaitingViewer === true
    );
    const exitCode = exited
      ? (Number.isInteger(page?.exitCode)
        ? page.exitCode
        : (Number.isInteger(this.p?.info?.exitCode)
          ? this.p.info.exitCode
          : (!page && Number.isInteger(prev?.exitCode) ? prev.exitCode : null)))
      : null;
    this.lifecycle = { alive, exited, released, ...(releasedRun ? { releasedRun } : {}), awaitingViewer, exitCode };
    if (this.input) this.input.disabled = this.isDead();
    this.renderLifecycleBanner();
    this.updateEmptyTitle();
    if (this.isDead() && (this.uploading || this.uploadControllers?.size || this.uploadFailures?.length || this.uploadReady)) {
      this.cancelUploads();
      this.clearUploadState();
    }
    if (prevDead !== this.isDead()) {
      this.renderBackgroundStatus?.(this.currentCard());
      if (this.active && this.cards) this.renderQuestion();
      if (this.receipts && this.pending?.length) this.renderPending();
    }
  }
  onLifecycleChange() {
    this.applyLifecycle(null);
    if (this.input) this.input.disabled = this.isDead();
    this.updateComposer();
    if (this.canPoll()) this.schedulePoll(0);
  }
  resumeOrRestart() {
    if ((typeof activeHostID === 'function' && this.p?.hostID && activeHostID() !== this.p.hostID)
      || (typeof app !== 'undefined' && app.wsId && this.p?.ws && app.wsId !== this.p.ws)) {
      if (this.notice) this.notice.textContent = '请切到此会话所属的主机和工作区后再重启或续接';
      return false;
    }
    const run = this.p?.agent?.run || this.identity?.run || this.lastIdentity?.run || '';
    const engine = this.currentEngine();
    const card = this.currentCard();
    if (run && typeof chatQueueActions?.resumeRun === 'function') {
      return chatQueueActions.resumeRun(run, {
        run,
        session: this.identity?.session || this.lastIdentity?.session || this.p?.agent?.session || card?.id || card?.session?.id || '',
        engine,
        ...(this.source ? { source: this.source } : {}),
        cwd: this.p?.info?.cwdNow || this.p?.info?.cwd || card?.cwd || '',
        context: this.p?.ctx || '',
        pane: this.p?.id || '',
      });
    }
    return this.openNativeHistory(engine);
  }
  renderLifecycleBanner() {
    if (!this.lifecycleBar) return;
    const lc = this.lifecycle || { alive: true, exited: false, released: false, awaitingViewer: false, exitCode: null };
    const dead = this.isDead();
    const run = this.p?.agent?.run || this.identity?.run || this.lastIdentity?.run || '';
    const state = dead ? 'exited' : lc.awaitingViewer ? 'starting' : '';
    const key = `${state}:${lc.released ? 1 : 0}:${lc.exitCode ?? ''}:${run ? 1 : 0}`;
    if (key === this.lifecycleRenderKey) return;
    this.lifecycleRenderKey = key;
    if (!state) {
      this.lifecycleBar.hidden = true;
      if (this.lifecycleBar.dataset) delete this.lifecycleBar.dataset.state;
      this.lifecycleBar.replaceChildren();
      return;
    }
    this.lifecycleBar.hidden = false;
    if (this.lifecycleBar.dataset) this.lifecycleBar.dataset.state = state;
    if (state === 'exited') {
      const text = lc.released
        ? '原 Agent 已退出并返回终端 shell；历史记录仍可查看'
        : `CLI 已退出${Number.isInteger(lc.exitCode) ? `（退出码 ${lc.exitCode}）` : ''}；历史记录仍可查看`;
      const resumeLabel = run ? '重启并续接' : '续接会话';
      this.lifecycleBar.replaceChildren(
        h('span.chat-lifecycle-text', text),
        h('div.chat-lifecycle-acts',
          h('button.btn.sm.primary.chat-lifecycle-resume', { type: 'button', onclick: () => this.resumeOrRestart() }, resumeLabel),
          h('button.btn.sm.chat-lifecycle-terminal', { type: 'button', onclick: () => this.setActive(false, true) }, '切到终端'),
        ),
      );
      return;
    }
    this.lifecycleBar.replaceChildren(
      h('span.chat-lifecycle-text', '正在等待 Codex 启动就绪，发送的消息会自动排队并在就绪后送达'),
      h('div.chat-lifecycle-acts',
        h('button.btn.sm.chat-lifecycle-terminal', { type: 'button', onclick: () => this.setActive(false, true) }, '切到终端'),
      ),
    );
  }
  isComposerReady() {
    return ((!!this.identity && !!this.identity.session) || !!this.unboundWritable) && !this.waiting && !this.isDead() && !this.input?.disabled && !this.modelSwitching;
  }
  updateComposer() {
    const ready = this.isComposerReady();
    if (ready && this.composer && document.activeElement === this.composer) this.focus();
    const sendDisabled = !ready || !!this.uploading || !!this.pendingQuestionReply || (!this.input.value.trim() && !this.attachments.length);
    const attachDisabled = !ready || !!this.uploading;
    const attachBusy = String(!!this.uploading);
    if (this.sendBtn.disabled !== sendDisabled) this.sendBtn.disabled = sendDisabled;
    if (this.attachBtn.disabled !== attachDisabled) this.attachBtn.disabled = attachDisabled;
    if (this.lastAttachBusy !== attachBusy) {
      this.lastAttachBusy = attachBusy;
      this.attachBtn.setAttribute('aria-busy', attachBusy);
    }
    this.updateDeliveryControls(this.currentCard());
    this.navigation?.updateReady?.(!!this.identity && !this.waiting && (this.isDead() || !this.input.disabled) && !this.modelSwitching);
    this.selectionBar?.syncBadgeNumber?.();
  }
  currentCard() {
    if (this.p?.agent) {
      const active = typeof app !== 'undefined' ? app.agents?.bound?.(this.p.hostID)?.get?.(this.p.agent.run) || null : null;
      if (active) return active;
      const fromPane = typeof this.p.card === 'function' ? this.p.card() : null;
      return fromPane && fromPane !== this.p.agent ? fromPane : null;
    }
    return this.p?.info?.unmanaged || null;
  }
  currentSendDecision(card = this.currentCard()) {
    const run = this.p?.agent?.run || this.unboundWritable?.run || '';
    const engine = this.currentEngine();
    const text = this.input?.value || '';
    const hasAttachments = !!(this.attachments?.length);
    const isSlash = fallbackIsSlashText(text);
    const mac = typeof isMac !== 'undefined' && isMac;
    const qid = card?.ask?.questionID || '';
    const settledQuestion = qid && (this.answeredQuestion === qid || this.answeredReviewID === qid || this.unknownQuestion === qid) ? qid : null;
    if (typeof resolveChatSendMode === 'function') {
      return resolveChatSendMode({
        managed: !!run,
        engine,
        card,
        queueView: this.queueView,
        text,
        hasAttachments,
        isSlash,
        workingEnterMode: typeof app !== 'undefined' ? app.settings?.workingEnterMode : undefined,
        answeredQuestion: settledQuestion,
        isMac: mac,
      });
    }
    return {
      enter: 'auto', modEnter: run ? 'queue' : 'auto', modShiftEnter: run ? 'auto' : null,
      canDirectReply: false, hasArgoQueuePending: false, codexApprovalsOK: true,
      secondary: { show: false, label: '插话', when: 'steer', disabled: true, title: '' },
      interrupt: { show: false, label: '打断并发送', disabled: true, title: '' },
      keyboardHint: 'Enter 发送 · Shift+Enter 换行',
    };
  }
  openComposerMenu() {
    const anchor = this.extraBtn;
    const r = anchor.getBoundingClientRect();
    const canInsert = () => this.isComposerReady() && !this.input.value && !this.attachments.length && !this.uploading;
    contextMenu(r.left, r.top, [
      { label: '插入斜杠命令', icon: 'terminal', disabled: !canInsert(),
        onClick: () => {
          if (!canInsert()) return;
          this.focus();
          this.input.setRangeText('/', 0, 0, 'end');
          this.input.dispatchEvent(new Event('input', { bubbles: true }));
        } },
      { label: '会话状态', icon: 'signal', onClick: () => this.showStatusCard() },
      { label: '用量详情', icon: 'chart', onClick: () => this.showUsageCard() },
      typeof this.navigation?.toggleFocusReading === 'function' && {
        label: this.navigation.focusReading ? '退出专注阅读' : '专注阅读',
        icon: 'eye',
        onClick: () => this.navigation.toggleFocusReading(),
      },
      !this.interruptSendBtn.hidden && { label: '打断并发送', disabled: this.interruptSendBtn.disabled,
        onClick: () => this.interruptSendBtn.click() },
      !this.interjectBtn.hidden && { label: this.interjectBtn.textContent, disabled: this.interjectBtn.disabled,
        onClick: () => this.interjectBtn.click() },
    ].filter(Boolean), { anchor, label: '会话工具' });
  }
  syncStopControl() {
    if (!this.stopAction) return;
    const stop = this.sessionMode && !this.runStatus.hidden && !this.input.value.trim() && !this.attachments.length;
    if (this.sendBtn.hidden !== stop) {
      this.sendBtn.hidden = stop;
      this.stopAction.hidden = !stop;
    }
  }
  renderPerformance(performance) {
    const speed = performance?.outputPerSecond, delay = performance?.ttftMs;
    const rate = Number.isFinite(speed) && speed > 0 ? `${speed >= 10 ? Math.round(speed) : +speed.toFixed(1)} tok/s` : '';
    const ttft = Number.isFinite(delay) && delay > 0 ? `TTFT ${delay < 100 ? delay + ' ms' : +(delay / 1000).toFixed(1) + 's'}` : '';
    if (this.speedLabel.textContent !== rate) {
      this.speedLabel.textContent = rate;
      this.speed.hidden = !rate;
    }
    if (this.firstTokenLabel.textContent !== ttft) {
      this.firstTokenLabel.textContent = ttft;
      this.firstToken.hidden = !ttft;
    }
  }
  updateDeliveryControls(card) {
    if (!this.interjectBtn && !this.interruptSendBtn && !this.keyboardHint) return;
    const ready = this.isComposerReady();
    const hasPayload = !!(this.input?.value?.trim() || this.attachments?.length);
    const canSend = ready && !this.uploading && !this.pendingQuestionReply && hasPayload;
    const decision = this.currentSendDecision(card);
    this.syncStopControl();
    this.contextRingCtl?.update(card?.usage || null);
    if (this.sessionMode) {
      const hint = card?.state === 'working'
        ? decision.enter === 'steer' ? '补充说明，直接加入当前回合…'
          : decision.enter === 'queue' ? '补充说明，当前回合结束后发送…' : '补充说明…'
        : '描述目标，或输入 / 使用命令…';
      this.basePlaceholder = hint;
      const locked = !ready || hasPayload || !!this.uploading || card?.state === 'working' || card?.compacting === true || card?.engine !== 'claude';
      if (this.effortBtn.disabled !== locked) this.effortBtn.disabled = locked;
      if (locked && this.effortOpen) this.closeEffortPopover(false);
    } else {
      this.basePlaceholder = '描述目标，或输入 / 使用命令…';
      if (this.effortOpen && (!ready || !!this.uploading || card?.state === 'working' || card?.state === 'waiting' || card?.compacting === true || this.currentEngine() !== 'claude')) {
        this.closeEffortPopover(false);
      }
    }
    this.syncGhostSuggestionProbe(card);
    if (this.pending?.some?.((it) => it?.kind === 'local-queued')) void this.flushLocalQueuedUnmanaged(card);
    this.syncGhostOverlay(card);
    if (this.interjectBtn) {
      const sec = decision.secondary;
      if (this.interjectBtn.hidden !== !sec.show) this.interjectBtn.hidden = !sec.show;
      if (this.interjectBtn.textContent !== sec.label) this.interjectBtn.textContent = sec.label;
      const secDisabled = !canSend || sec.disabled;
      if (this.interjectBtn.disabled !== secDisabled) this.interjectBtn.disabled = secDisabled;
      if (this.interjectBtn.title !== sec.title) this.interjectBtn.title = sec.title;
      if (this.interjectBtn.dataset && this.interjectBtn.dataset.when !== sec.when) this.interjectBtn.dataset.when = sec.when;
    }
    if (this.interruptSendBtn) {
      const intr = decision.interrupt;
      if (this.interruptSendBtn.hidden !== !intr.show) this.interruptSendBtn.hidden = !intr.show;
      const intrDisabled = !canSend || intr.disabled;
      if (this.interruptSendBtn.disabled !== intrDisabled) this.interruptSendBtn.disabled = intrDisabled;
      if (this.interruptSendBtn.title !== intr.title) this.interruptSendBtn.title = intr.title;
    }
    if (this.keyboardHint && this.keyboardHint.textContent !== decision.keyboardHint) {
      this.keyboardHint.textContent = decision.keyboardHint;
      this.input.title = decision.keyboardHint;
    }
    if (this.sendBtn && card?.state !== 'working' && !card?.compacting) {
      const sendTitle = decision.enter === 'reply' ? '回复此问题 · Enter' : '发送消息 · Enter';
      if (this.sendBtn.title !== sendTitle) this.sendBtn.title = sendTitle;
    }
  }
  insertDraft(text) {
    if (this.disposed || !text || (!this.identity && !this.unboundWritable) || this.waiting || this.input?.disabled || this.modelSwitching) return false;
    this.editDraft();
    const val = this.input.value || '';
    const start = Number.isInteger(this.input.selectionStart) ? this.input.selectionStart : val.length;
    const end = Number.isInteger(this.input.selectionEnd) ? this.input.selectionEnd : start;
    const pre = start > 0 && !/[\s\n]$/.test(val.slice(0, start)) ? '\n' : '';
    const ins = pre + text;
    if (typeof this.input.setRangeText === 'function') {
      this.input.setRangeText(ins, start, end, 'end');
    } else {
      this.input.value = val.slice(0, start) + ins + val.slice(end);
      const caret = start + ins.length;
      this.input.selectionStart = this.input.selectionEnd = caret;
    }
    this.draftCaret = null;
    this.resizeInput();
    this.updateComposer();
    this.saveDraft();
    this.focus();
    return true;
  }
  scheduleResizeInput(e = null) {
    if (e) {
      if (PURE_GROW.has(e.inputType)) this.inputPureGrow = true;
      else this.inputMayShrink = true;
    }
    if (typeof requestAnimationFrame !== 'function' || typeof cancelAnimationFrame !== 'function') {
      this.resizeInput();
      return;
    }
    if (this.resizeFrame) cancelAnimationFrame(this.resizeFrame);
    this.resizeFrame = requestAnimationFrame(() => {
      this.resizeFrame = 0;
      if (!this.disposed) this.resizeInput();
    });
  }
  resizeInput({ skipBottom = false } = {}) {
    // Batch all DOM layout reads BEFORE style/class mutations to avoid forced reflows.
    const width = this.el.clientWidth;
    if (!this.active || !width) { this.lastScrollerHeight = undefined; return; }
    const height = this.el.clientHeight, compact = height < 500, navigating = !this.navigation.panel.hidden;
    const narrow = width <= 560;
    if (this.dockPaddingNarrow !== narrow) {
      this.dockPaddingNarrow = narrow;
      this.dockPaddingBottom = parseFloat(getComputedStyle(this.dock).paddingBottom) || 0;
    }
    const padding = this.dockPaddingBottom;
    const prevInputOffset = this.input.offsetHeight;
    const prevInputClient = this.input.clientHeight;
    const inputScrollHeight = this.input.scrollHeight;
    const composerScrollHeight = this.composer.scrollHeight;
    const attentionOffset = this.attention.offsetHeight;
    const navOffset = this.navigation.el.offsetHeight;
    const dockStatusScroll = this.dockStatus.scrollHeight;
    const scrollerHeight = this.scroller.clientHeight;
    const layoutKey = `${height}:${compact ? 1 : 0}:${navigating ? 1 : 0}`;
    if (this.lastLayoutKey !== layoutKey) {
      this.lastLayoutKey = layoutKey;
      if (this.lastCompact !== compact) {
        this.lastCompact = compact;
        this.el.classList.toggle('chat-compact', compact);
      }
      if (this.lastNavigating !== navigating) {
        this.lastNavigating = navigating;
        this.el.classList.toggle('chat-navigating', navigating);
      }
      const receiptsMax = `${Math.max(36, Math.min(180, Math.floor(height * (compact ? .12 : .18))))}px`;
      if (this.lastReceiptsMax !== receiptsMax) {
        this.lastReceiptsMax = receiptsMax;
        this.receiptList.style.setProperty('--chat-receipts-max', receiptsMax);
      }
      const attentionMax = `${Math.min(220, Math.floor(height * (compact ? navigating ? .08 : .18 : .25)))}px`;
      if (this.lastAttentionMax !== attentionMax) {
        this.lastAttentionMax = attentionMax;
        this.attention.style.setProperty('--chat-attention-max', attentionMax);
      }
      const navigationMax = `${Math.max(128, Math.min(260, Math.floor(height * (compact ? .4 : .34))))}px`;
      if (this.lastNavigationMax !== navigationMax) {
        this.lastNavigationMax = navigationMax;
        this.navigation.el.style.setProperty('--chat-navigation-max', navigationMax);
      }
    }
    const inputBoxDelta = Math.max(0, prevInputOffset - prevInputClient);
    const fixed = composerScrollHeight - prevInputOffset + (this.meta?.offsetHeight || 0) + attentionOffset + navOffset + (compact && navigating ? 44 : 60) + padding;
    const status = Math.min(dockStatusScroll, compact ? 32 : 100);
    const max = Math.max(52, Math.min(216, Math.floor(height * .32), height - fixed - status));
    const maxStr = `${max}px`;
    const val = this.input.value;
    const sameVal = val === this.lastInputValue;
    const newlines = sameVal ? (this.lastInputLines || 0) : countNewlines(val);
    const prevLen = this.lastInputLen || 0;
    const prevLines = this.lastInputLines || 0;
    const mayShrink = !!this.inputMayShrink;
    const pureGrow = !!this.inputPureGrow;
    const wide = !!this.el.classList?.contains?.('chat-wide');
    const wideChanged = this.lastWide !== undefined && this.lastWide !== wide;
    const widthChanged = this.lastInputWidth !== width || wideChanged;
    const heightChanged = this.lastElHeight !== undefined && this.lastElHeight !== height;
    this.lastInputValue = val;
    this.lastInputLen = val.length;
    this.lastInputLines = newlines;
    this.lastInputWidth = width;
    this.lastWide = wide;
    this.lastElHeight = height;
    this.inputMayShrink = false;
    this.inputPureGrow = false;
    let nextInputHeight;
    const currentHeight = this.input.style.height;
    const currentMaxHeight = this.input.style.maxHeight;
    if (!val) {
      if (currentHeight !== 'auto') {
        this.input.style.height = 'auto';
        if (this.input.style.maxHeight !== maxStr) this.input.style.maxHeight = maxStr;
        nextInputHeight = Math.min(this.input.scrollHeight, max);
      } else {
        nextInputHeight = Math.min(inputScrollHeight, max);
        if (this.input.style.maxHeight !== maxStr) this.input.style.maxHeight = maxStr;
      }
      const clientH = this.input.clientHeight;
      const emptyMin = Number.isFinite(clientH) && clientH > 0 ? Math.min(nextInputHeight, clientH) : nextInputHeight;
      if (Number.isFinite(emptyMin) && emptyMin > 0 && (!this.minInputHeight || emptyMin < this.minInputHeight)) this.minInputHeight = emptyMin;
    } else if (currentHeight === 'auto' || inputScrollHeight > prevInputClient) {
      nextInputHeight = Math.min(inputScrollHeight, max);
      if (this.input.style.maxHeight !== maxStr) this.input.style.maxHeight = maxStr;
      if (currentHeight !== 'auto' || inputScrollHeight > prevInputClient) {
        const heightStr = `${nextInputHeight}px`;
        if (currentHeight !== heightStr) this.input.style.height = heightStr;
      }
    } else if (!widthChanged && currentHeight && currentHeight.endsWith('px')
      && (sameVal || (!mayShrink && pureGrow && val.length >= prevLen && newlines >= prevLines)
        || (newlines === 0 && this.minInputHeight > 0 && prevInputClient <= this.minInputHeight && inputScrollHeight <= prevInputClient))) {
      nextInputHeight = Math.min(parseFloat(currentHeight), max);
      if (this.input.style.maxHeight !== maxStr) this.input.style.maxHeight = maxStr;
      const heightStr = `${nextInputHeight}px`;
      if (currentHeight !== heightStr) this.input.style.height = heightStr;
    } else {
      this.input.style.height = 'auto';
      if (this.input.style.maxHeight !== maxStr) this.input.style.maxHeight = maxStr;
      nextInputHeight = Math.min(this.input.scrollHeight, max);
      this.input.style.height = `${nextInputHeight}px`;
    }
    if ((this.input.style.height !== currentHeight || this.input.style.maxHeight !== currentMaxHeight)
      && Number.isFinite(nextInputHeight) && nextInputHeight !== prevInputClient) {
      this.ignoreNextDockResize = true;
    }
    const statusMax = `${Math.max(0, height - fixed - (nextInputHeight + inputBoxDelta))}px`;
    if (this.dockStatus.style.maxHeight !== statusMax) this.dockStatus.style.maxHeight = statusMax;
    const scrollerChanged = this.lastScrollerHeight !== scrollerHeight;
    this.lastScrollerHeight = scrollerHeight;
    if (!skipBottom && (scrollerChanged || widthChanged || this.hasScrollGeomChanged()) && this.stuck && this.mode === 'latest' && !this.hasRecentUserScrollAwayIntent()) this.bottom();
    else if (!(this.stuck && this.mode === 'latest' && typeof nearChatBottom === 'function' && !nearChatBottom(this.scroller))) this.recordScrollGeom();
    if (widthChanged || heightChanged || scrollerChanged || (this.rail?.preview && !this.rail.preview.hidden)) this.rail?.onResize?.();
    if (widthChanged || heightChanged || scrollerChanged || this.selectionBar?.open) this.selectionBar?.onResize?.();
  }
  scheduleSaveDraft() {
    if (this.disposed) return;
    if (typeof setTimeout !== 'function' || typeof clearTimeout !== 'function') {
      this.saveDraft();
      return;
    }
    if (this.draftSaveTimer) clearTimeout(this.draftSaveTimer);
    this.draftSaveTimer = setTimeout(() => {
      this.draftSaveTimer = 0;
      if (!this.disposed) this.saveDraft();
    }, 250);
  }
  syncDraftPresence() {
    const has = !!(this.input?.value?.trim() || this.attachments?.length || this.uploading);
    if (has !== !!this.hadDraftPresence) {
      this.hadDraftPresence = has;
      bus.emit('composer-draft');
    }
  }
  saveDraft() {
    if (this.draftSaveTimer && typeof clearTimeout === 'function') clearTimeout(this.draftSaveTimer);
    this.draftSaveTimer = 0;
    this.draftCaretDirty = false;
    if (this.dropDraft) return false;
    if (!this.input) return false;
    const draft = { text: this.input.value, caret: this.draftCaret ?? this.input.selectionStart, refs: this.attachments, ws: this.p.ws }, now = Date.now();
    if (typeof quoteDraftFits === 'function' && !quoteDraftFits(draft, now)) {
      this.draftWarning.textContent = '草稿超过 20 KiB，当前修改尚未保存；已保留上次完整草稿。请缩短正文或移除引用后保存。';
      this.draftWarning.hidden = false;
      return false;
    }
    this.draftWarning.textContent = ''; this.draftWarning.hidden = true;
    const pendingTarget = this.pendingDraftTarget();
    if (pendingTarget) {
      const empty = !draft.text && !(Array.isArray(draft.refs) && draft.refs.length);
      // Never let an unloaded or untouched pending pane wipe a stored
      // pending:<run> draft during pagehide, setActive(false), blur, or dispose.
      if (empty && !this.pendingUserEdited) {
        if (!this.draftTargetRun()) this.pendingDraft = null;
        this.syncDraftPresence();
        return false;
      }
      const run = this.draftTargetRun();
      if (!run) {
        // Before the target run is known, keep the draft in memory bound to
        // this terminal's current load generation; never share it across a
        // run switch.
        const text = draft.text || '';
        const refs = Array.isArray(draft.refs) ? draft.refs : [];
        if (text || refs.length) {
          this.pendingDraft = { text, caretStart: draft.caret || 0, caretEnd: draft.caret || 0,
            refs: [...refs], inc: ((this.pendingDraft?.inc) || 0) + 1, gen: this.draftGen || 0 };
        } else {
          this.pendingDraft = null;
        }
        this.syncDraftPresence();
        return true;
      }
      if (typeof store !== 'undefined' && typeof loadDrafts === 'function' && typeof setDraft === 'function' && this.p?.ws && this.p?.id) {
        const drafts = loadDrafts(store, this.draftStoreKey);
        const id = this.draftID;
        const was = drafts.get(id);
        const same = empty ? !was : !!was && was.text === draft.text && (was.caret || 0) === (draft.caret || 0)
          && (was.ws || '') === (draft.ws || '') && JSON.stringify(was.refs || []) === JSON.stringify(draft.refs);
        if (!same) setDraft(drafts, store, this.draftStoreKey, id, draft, now);
      }
      this.syncDraftPresence();
      return true;
    }
    const drafts = loadDrafts(store, this.draftStoreKey);
    const was = drafts.get(this.draftID);
    const empty = !draft.text && !draft.refs.length;
    const same = empty ? !was : !!was && was.text === draft.text && (was.caret || 0) === (draft.caret || 0)
      && (was.ws || '') === (draft.ws || '') && JSON.stringify(was.refs || []) === JSON.stringify(draft.refs);
    if (!same) setDraft(drafts, store, this.draftStoreKey, this.draftID, draft, now);
    this.syncDraftPresence();
    return true;
  }
  // Capture storage ownership before a restart can dispose/rebind the pane.
  // A successful response must hand off that scope even after navigation.
  modelDraftOwner(context) {
    return { ...context, key: this.draftStoreKey, id: this.draftID };
  }
  handoffModelDraft(owner, terminalID) {
    const drafts = loadDrafts(store, owner.key);
    const same = this.identity === owner.identity && this.p.hostID === owner.hostID && this.p.ws === owner.ws && (this.p.agent?.run || '') === owner.run;
    const draft = same ? { text: this.input.value, refs: [...this.attachments], caret: this.draftCaret ?? this.input.selectionStart, ws: owner.ws } : drafts.get(owner.id);
    const session = owner.identity?.session || 'unbound';
    const id = `${owner.ws}:${terminalID}:${session}`;
    // A terminal-list refresh may already have created the replacement Chat.
    // Its own saved edits take precedence over the retiring pane's draft.
    const next = drafts.get(id) || draft;
    const now = Date.now(), saved = next && quoteDraftFits(next, now) ? next : drafts.get(owner.id);
    if (saved) setDraft(drafts, store, owner.key, id, saved, now);
    return { ...next, session };
  }
  restoreDraft() {
    if (this.draftSaveTimer && typeof clearTimeout === 'function') clearTimeout(this.draftSaveTimer);
    this.draftSaveTimer = 0;
    this.retryIntent = null;
    this.draftWarning.textContent = ''; this.draftWarning.hidden = true;
    const curSession = this.identity?.session || 'unbound';
    const resumed = this.resumedDraft?.session === curSession ? this.resumedDraft : null;
    const pending = this.pendingDraftTarget() && !this.draftTargetRun();
    const memory = pending && this.pendingDraft && (this.pendingDraft.gen || 0) === (this.draftGen || 0)
      ? { text: this.pendingDraft.text, caret: this.pendingDraft.caretStart,
        refs: Array.isArray(this.pendingDraft.refs) ? [...this.pendingDraft.refs] : [] } : null;
    const d = resumed || memory || (typeof store !== 'undefined' && typeof loadDrafts === 'function'
      ? loadDrafts(store, this.draftStoreKey).get(this.draftID) : null);
    this.draftRun = this.identity?.run || this.unboundWritable?.run || this.waitingRun || this.p?.agent?.run || '';
    this.pendingUserEdited = false;
    this.retainedFromSession = '';
    this.input.value = d?.text || '';
    this.attachments = d?.refs || []; this.renderAttachments();
    this.draftCaret = Math.min(d?.caret || 0, this.input.value.length);
    this.restoreDraftCaret();
    this.resizeInput();
    this.syncDraftPresence();
    if (resumed) { this.resumedDraft = null; this.saveDraft(); }
  }
  restoreDraftCaret() {
    if (this.draftCaret == null || document.activeElement !== this.input) return;
    const at = this.draftCaret; this.draftCaret = null;
    // WebKit moves editing focus even when setSelectionRange targets a disabled input.
    this.input.setSelectionRange(at, at);
  }
  update() {
    this.syncRun();
    const engine = this.p.agent?.engine || this.p.info?.unmanaged?.engine || (this.p.info?.alive === false ? this.p.info?.unmanagedExited?.engine : '');
    const available = engine === 'claude' || engine === 'codex';
    if (this.toggle.hidden !== !available) this.toggle.hidden = !available;
    if (!available && this.navigation?.actions && !this.navigation.actions.hidden) this.navigation.actions.hidden = true;
    if (!available) {
      this.clearPreference();
      if (this.active) this.setActive(false);
      if (this.identity || this.unboundWritable) this.invalidateSession('session');
      this.lastIdentity = null;
      const paneDead = this.p?.info?.alive === false;
      this.lifecycle = {
        alive: !paneDead,
        exited: paneDead,
        released: false,
        awaitingViewer: false,
        exitCode: paneDead && Number.isInteger(this.p?.info?.exitCode) ? this.p.info.exitCode : null,
      };
      this.renderLifecycleBanner();
      this.renderBackgroundStatus?.(null);
      return;
    }
    if ((this.identity && this.identity.engine !== engine) || (this.unboundWritable && this.unboundWritable.engine !== engine)) {
      this.lastIdentity = null;
      this.invalidateSession('session');
    }
    const token = this.preferenceToken();
    let stored = null;
    if (this.scope) {
      try { stored = store?.getItem?.(this.scope) || null; } catch { stored = null; }
    }
    if (stored && stored !== token) {
      if (this.p.agent?.run && stored === `chat:unmanaged:${engine}` && token === `chat:run:${this.p.agent.run}`) {
        this.preferred = true;
        this.storedPref = token;
        try { store?.setItem?.(this.scope, token); } catch { /* selection still lives in this pane */ }
      } else {
        this.clearPreference();
        if (this.active) this.setActive(false);
      }
    } else if (stored && stored === token) {
      this.preferred = true;
    }
    this.updateEmptyTitle();
    // A pane can temporarily stay on the raw CLI while the other splits
    // follow session mode. A new run in that pane gets the workspace default.
    if (this.terminalToken && this.terminalToken !== token) {
      this.terminalToken = this.terminalToken === `chat:unmanaged:${engine}` && this.p.agent?.run ? token : null;
    }
    if (!this.active && (this.preferred || (this.sessionMode && token && this.terminalToken !== token))) this.setActive(true);
    if (this.active) {
      this.renderQuestion(); this.renderBackgroundStatus?.(this.currentCard()); this.renderApprovals(); this.syncQueue();
      if (!this.loading && this.canPoll() && this.pollDelay > 1200) {
        const card = this.currentCard();
        if (card?.state === 'working' || !!card?.compacting) this.schedulePoll();
      }
      if (!this.p.agent && this.p.info?.unmanaged) {
        const umSig = `${this.p.info.unmanaged.state || ''}:${this.p.info.unmanaged.session?.id || ''}`;
        if (umSig !== this.lastUnmanagedSig) {
          this.lastUnmanagedSig = umSig;
          this.rail?.onAgentActivity?.();
        }
      }
    }
  }
  get sessionMode() {
    return typeof app !== 'undefined' && app.settings?.workspaceMode === 'session';
  }
  setActive(active, user = false) {
    const wasActive = !!this.active;
    this.active = active;
    this.lastScrollerHeight = undefined;
    if (user) {
      const token = this.preferenceToken();
      this.terminalToken = active ? null : token;
      this.preferred = active && !!token;
      this.storedPref = active && token ? token : null;
      try {
        if (active && token) store?.setItem?.(this.scope, token);
        else if (typeof store?.removeItem === 'function') store.removeItem(this.scope);
        else store?.setItem?.(this.scope, '');
      } catch { /* selection still lives in this pane */ }
    }
    this.el.hidden = !active;
    if (active) this.p.closeHints?.();
    if (this.navigation?.actions) this.navigation.actions.hidden = !active;
    this.p.el.classList.toggle('chat-active', active);
    this.p.placeChatDetails?.(active && this.sessionMode ? this : null);
    this.p.rail?.applyVisible();
    this.terminalBtn.setAttribute('aria-pressed', String(!active));
    this.chatBtn.setAttribute('aria-pressed', String(active));
    if (active) {
      this.p.dropWebgl?.();
      this.delegations?.sync();
      if (user || (this.visible && this.p.released)) this.p.ensureOpen?.({ refit: false });
      if (typeof document === 'undefined' || !document.hidden) this.p.restoreTerminalFocusReport?.();
      this.applyLifecycle(null);
      if (user && chatWindowActive(this.p)) this.p.markSeen?.();
      const userEnterChat = !!(user && !wasActive);
      const willRevealLatest = userEnterChat && (this.mode === 'history' || this.tailEnd !== undefined || !this.identity || !this.stuck);
      const willPin = (this.stuck && this.mode === 'latest') || willRevealLatest;
      this.p.takeoverToast?.remove(); this.resizeInput({ skipBottom: willPin }); this.renderQuestion(); this.renderApprovals(); this.syncQueue();
      if (willRevealLatest) this.revealLatest();
      else this.poll();
      this.navigation.resume(); this.rail?.syncVisibility?.(); this.selectionBar?.syncVisibility?.(); if (user) this.focus();
      if (willPin && !willRevealLatest) this.pinToBottomAfterLayout({ immediate: true });
      else if (!willPin && !this.stuck && this.pendingScrollRestore && !this.pendingScrollRestore.stuck
        && !this.hasRecentUserScrollIntent()
        && this.scroller?.isConnected && (this.scroller?.clientHeight || 0) > 0) {
        const saved = this.pendingScrollRestore;
        this.pendingScrollRestore = null;
        this.restoreScrollState(saved);
      }
    } else {
      this.cancelGhostProbe({ clearState: false });
      this.closeSlashMenu?.(); this.closeEffortPopover?.(false);
      if (this.editingComment) {
        const flushed = this.flushCommentEdit?.({ restoreFocus: false, silentInvalid: false, render: true });
        if (flushed === undefined) {
          this.editingComment = null;
          this.flushCommentEdit = null;
          this.unbindCommentEditIme?.();
          this.unbindCommentEditIme = null;
          this.renderAttachments();
        }
      }
      this.stopFocus?.(); this.jumpFocus?.(); this.modelSwitching?.restoreFocus?.(); this.saveDraft(); this.stopRunTick?.(); this.cancelLayoutPin?.({ keepPendingRestore: true }); this.cancelRead(); this.cancelQueueRead(); this.delegations?.pause(); this.navigation.pause(); this.rail?.syncVisibility?.(); this.selectionBar?.syncVisibility?.();
      if (user || this.visible) {
        this.p.ensureOpen?.(); this.p.flushOutbox(); this.p.refit();
        if (user) this.p.focus();
      }
    }
  }
  focus() {
    if (typeof notePaneFocus === 'function') notePaneFocus(this.p.key);
    if (chatWindowActive(this.p)) this.p.markSeen();
    // A new run can be visible before its identity is ready. Keep keyboard
    // ownership on the composer only until the user focuses something else.
    if (this.input.disabled) this.composer.focus({ preventScroll: true });
    else {
      this.input.focus({ preventScroll: true });
      this.restoreDraftCaret();
    }
  }
  // A control can lose focus when it is disabled or hidden. Keep its keyboard
  // handoff only until another element or window takes focus, even if that
  // element later blurs back to the body while the request is pending.
  holdControlFocus(control, dialogs = new Set()) {
    let owned = document.activeElement === control;
    const windowActiveNow = () => {
      if (typeof chatWindowActive === 'function') return chatWindowActive(this.p);
      if (typeof document === 'undefined' || document.hidden) return false;
      if (!(typeof document.hasFocus !== 'function' || document.hasFocus() || (typeof nativeWindowKey !== 'undefined' && nativeWindowKey === true))) return false;
      const pane = this.p;
      const isFloat = !!pane && (
        (typeof floating !== 'undefined' && floating?.pane === pane)
        || (typeof isFloating === 'function' && isFloating(pane))
        || (typeof floating !== 'undefined' && !!floating?.owns?.(pane))
        || pane.floating === true
      );
      if (isFloat) return typeof floating === 'undefined' || !floating || typeof floating.visible !== 'function' || !!floating.visible(pane);
      const occluded = typeof centerOccluded === 'function'
        ? centerOccluded()
        : (typeof document.getElementById === 'function' && (() => {
            const m = document.getElementById('main'), o = document.getElementById('overview');
            if (o && o === m) return false;
            return !!m?.classList?.contains?.('settings-active') || !!(o && !o.hidden);
          })());
      return !occluded;
    };
    const cancel = () => {
      owned = false;
      document.removeEventListener('focusin', moved, true);
      window.removeEventListener('blur', cancel);
    };
    const moved = (e) => { if (e.target !== control && ![...dialogs].some(box => box.contains(e.target))) cancel(); };
    if (owned) {
      document.addEventListener('focusin', moved, true);
      window.addEventListener('blur', cancel);
    }
    const restoreFocus = (target) => {
      const restore = owned && target && this.active && !this.disposed && windowActiveNow() && activeHostID() === this.p.hostID
        && (document.activeElement === control || document.activeElement === document.body)
        && !target.disabled && target.isConnected && target.getClientRects().length;
      cancel();
      if (!restore) return;
      const pendingCaret = target === this.input && this.draftCaret != null;
      const { selectionStart, selectionEnd, selectionDirection } = target;
      target.focus({ preventScroll: true });
      if (pendingCaret) this.restoreDraftCaret();
      else if (typeof target.setSelectionRange === 'function') target.setSelectionRange(selectionStart, selectionEnd, selectionDirection);
    };
    restoreFocus.ownsFocus = () => owned;
    return restoreFocus;
  }
  cancelEdgeRead() {
    if (this.edgeReadFrame && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(this.edgeReadFrame);
    this.edgeReadFrame = 0;
    this.edgeReadDir = null;
  }
  cancelRead() {
    this.cancelEdgeRead();
    clearTimeout(this.timer); this.timer = 0; this.pollDelay = null;
    this.controller?.abort(); this.controller = null;
    this.identityProbeController?.abort(); this.identityProbeController = null;
    this.seq++; this.loading = false; this.loadingDir = null; this.dirtyTranscript = false;
    if (!this.canPoll()) {
      this.clearScreenDialog();
      this.syncChatFeed?.(this);
    }
  }
  transcriptChanged() {
    if (!this.canPoll()) return;
    if (this.mode === 'history') {
      // A history page is pinned: light the jump indicator and probe
      // identity/EOF lazily on the next tick instead of restarting periodic
      // tail polling.
      this.markHistoryNewActivity();
      this.pendingIdentityCheck = true;
      this.schedulePoll(150);
      return;
    }
    if (this.mode !== 'latest') return;
    // A write during a read can belong to the next page. Remember it once,
    // without interrupting the request or starting concurrent reads.
    if (this.loading) this.dirtyTranscript = true;
    else this.schedulePoll(Math.max(0, this.nextTranscriptRead - Date.now()));
  }
  canRender() {
    return this.canPoll() && (this.p.floating
      ? visiblePane(this.p.key, this.p.hostID)
      : activeHostID() === this.p.hostID && visiblePane(this.p.key));
  }
  canPoll() { return !this.disposed && this.active && this.visible && !document.hidden; }
  get isChatFeedLive() {
    if (typeof this._forceChatFeedLive === 'boolean') return this._forceChatFeedLive;
    try {
      if (typeof chatFeedLive === 'function') return !!chatFeedLive(this);
    } catch { /* feed registry unavailable */ }
    return false;
  }
  set isChatFeedLive(value) { this._forceChatFeedLive = !!value; }
  onChatFeedState(live) {
    if (this.disposed || this.loading || !this.canPoll()) return;
    this.schedulePoll();
  }
  schedulePoll() {
    this.syncChatFeed?.(this);
    const overrideMs = arguments.length ? arguments[0] : null;
    if (!this.canPoll()) {
      clearTimeout(this.timer);
      this.timer = 0;
      this.pollDelay = null;
      return;
    }
    let ms = overrideMs;
    if (ms === null) {
      const card = this.currentCard();
      const busy = !this.identity || !!this.unboundWritable || this.waiting || (this.sending?.size > 0) || card?.state === 'working' || !!card?.compacting;
      const live = !!this.isChatFeedLive && this.mode === 'latest' && !!this.identity?.session
        && !this.waiting && !this.clearedSession && !this.isDead();
      ms = live ? (busy ? 6000 : 25000) : (busy ? 1200 : 5000);
    }
    if (this.timer && this.pollDelay !== null && ms >= this.pollDelay) return;
    clearTimeout(this.timer);
    this.pollDelay = ms;
    this.timer = setTimeout(() => {
      this.timer = 0;
      this.pollDelay = null;
      return this.poll();
    }, ms);
  }
  hasObservedSessionChange() {
    if (!this.identity?.session) return false;
    if (this.identity.run) {
      const card = this.currentCard?.();
      const observed = card?.id || card?.session?.id || '';
      return !!(observed && observed !== this.identity.session);
    }
    const observed = this.p?.info?.unmanaged?.session?.id || '';
    return !!(observed && observed !== this.identity.session);
  }
  async poll() {
    if (!this.canPoll()) return;
    clearTimeout(this.timer);
    this.timer = 0;
    this.pollDelay = null;
    if (!this.loading && this.mode === 'latest') {
      const jumpLatest = this.pendingJumpLatest && this.stuck;
      this.pendingJumpLatest = false;
      await this.load(!this.identity || jumpLatest ? 'latest' : 'tail');
    } else if (!this.loading && this.mode === 'history' && this.hasObservedSessionChange()) {
      this.pendingIdentityCheck = false;
      await this.load('latest');
    } else if (!this.loading && this.mode === 'history' && this.pendingIdentityCheck && this.identity && typeof this.api?.terminalChat === 'function') {
      if (this.identityProbeController) return;
      this.pendingIdentityCheck = false;
      const seq = this.seq;
      const expectedKey = this.identityKey;
      const expectedSource = this.source || '';
      const ctl = new AbortController();
      this.identityProbeController = ctl;
      let switched = false;
      let transcriptGrew = false;
      try {
        const probe = await this.api.terminalChat(this.p.id, { identity: 1 }, ctl.signal);
        if (ctl.signal.aborted || this.disposed || seq !== this.seq || this.mode !== 'history') return;
        const nextKey = probe?.identity ? JSON.stringify(probe.identity) : null;
        const nextSource = probe?.source || '';
        switched = !!probe?.cleared || !!probe?.waiting
          || (nextKey !== null && nextKey !== expectedKey)
          || (nextSource && nextSource !== expectedSource);
        transcriptGrew = !switched && typeof probe?.end === 'number' && this.transcriptSize > 0 && probe.end > this.transcriptSize;
      } catch { /* keep history page undisturbed on transient probe error */ }
      finally {
        if (this.identityProbeController === ctl) this.identityProbeController = null;
      }
      if (ctl.signal.aborted || this.disposed || seq !== this.seq || this.mode !== 'history') return;
      if (switched) {
        await this.load('latest');
        return;
      }
      if (transcriptGrew) this.markHistoryNewActivity();
      if (this.pendingIdentityCheck) this.schedulePoll(150);
      else if (this.mode !== 'history' || this.hasObservedSessionChange()) this.schedulePoll();
    } else if (this.mode === 'history' && !this.pendingIdentityCheck && !this.hasObservedSessionChange()) {
      // A pinned history page has nothing to tail; agent-event, terminal-state
      // or returning to latest re-arms polling when the session changes.
    } else this.schedulePoll();
  }
  applyWaitingPage(page) {
    const pageRun = typeof page?.run === 'string' ? page.run : '';
    const nextWaitingDefaultModel = typeof page?.defaultModel === 'string' ? page.defaultModel.trim() : '';
    const nextWaitingModelSelection = typeof page?.modelSelection === 'string' ? page.modelSelection.trim() : '';
    const applyPageModel = (resolvedRun = pageRun) => {
      this.waitingDefaultModel = nextWaitingDefaultModel;
      this.waitingModelSelection = nextWaitingModelSelection;
      this.waitingRun = resolvedRun;
    };
    this.applyLifecycle(page);
    if (this.isDead()) {
      const deadRun = this.identity?.run || this.unboundWritable?.run || this.lastIdentity?.run || this.lifecycle?.releasedRun || '';
      if (deadRun && (this.input?.value || this.attachments?.length)) this.draftRun = deadRun;
      const wasUnboundWritable = !!this.unboundWritable;
      this.unboundWritable = null;
      if (this.identity) {
        const prevIdentity = this.identity;
        this.lastIdentity = prevIdentity;
        this.flushCommentEdit?.({ restoreFocus: false, silentInvalid: true, render: true });
        this.saveDraft(); this.cancelRead(); this.cancelQueueRead();
        this.clearDeliveredSlashReceipts?.(prevIdentity);
        for (const it of this.pending) {
          if (it.context?.identity !== prevIdentity) continue;
          if (this.sending?.has(it) && !it.failed && !it.status) {
            it.failed = '会话已结束，请检查终端中的送达情况';
          }
        }
        this.claimedEchoRows?.clear?.();
        const hadPreviews = !!this.attachmentPreviews?.size;
        this.pruneAttachmentPreviews(true);
        if (hadPreviews && this.attachments?.length) this.renderAttachments?.();
        this.identityKey = null; this.identity = null; this.source = '';
        if (this.earlier?.dataset?.holdSpace) delete this.earlier.dataset.holdSpace;
        this.earlier.hidden = this.next.hidden = true;
        this.renderPending();
        this.resetSessionActions(); this.clearUploadState();
      } else {
        if (wasUnboundWritable) { this.resetSessionActions(); this.clearUploadState(); }
        this.source = '';
      }
      applyPageModel();
      this.renderModel(this.currentCard());
      this.notice.textContent = this.readNote = '';
      this.waiting = true;
      if (this.input) this.input.disabled = true;
      this.updateComposer();
      if (this.receipts && this.pending?.length) this.renderPending();
      this.rail?.syncVisibility?.();
      return;
    }
    if (page.writable && page.engine === 'codex') {
      const prevIdentity = this.identity;
      const prevUnboundRun = this.unboundWritable?.run || '';
      const wasUnboundWritable = !!this.unboundWritable;
      const prevWasPending = !(prevIdentity && prevIdentity.session) && !wasUnboundWritable;
      const prevWaitingRun = this.waitingRun || '';
      const nextRun = page.run || this.p?.agent?.run || '';
      const prevRun = prevIdentity?.run || prevUnboundRun || prevWaitingRun || this.lastIdentity?.run || this.lifecycle?.releasedRun || this.draftRun || '';
      const crossRun = !!(prevRun && nextRun && prevRun !== nextRun);
      const clearedByInvalidate = !!prevIdentity || (wasUnboundWritable && prevUnboundRun !== nextRun);
      const carryLivePending = prevWasPending && !crossRun && (!!this.input?.value || !!this.attachments?.length || !!this.pendingUserEdited);
      if (prevIdentity) {
        this.clearDeliveredSlashReceipts(prevIdentity);
        this.invalidateSession('session', nextRun);
      } else if (wasUnboundWritable && prevUnboundRun !== nextRun) {
        this.invalidateSession('session', nextRun);
      }
      if (crossRun) {
        if (!clearedByInvalidate) {
          if ((this.input?.value || this.attachments?.length || this.pendingUserEdited) && prevWasPending && prevRun
            && typeof store !== 'undefined' && typeof loadDrafts === 'function' && typeof setDraft === 'function' && this.p?.ws && this.p?.id) {
            const storeKey = this.draftStoreKey;
            const oldID = `${this.p.ws}:${this.p.id}:pending:${prevRun}`;
            const now = Date.now();
            const draft = { text: this.input?.value || '', caret: this.draftCaret ?? this.input?.selectionStart ?? 0, refs: this.attachments || [], ws: this.p.ws };
            if (typeof quoteDraftFits !== 'function' || quoteDraftFits(draft, now)) {
              setDraft(loadDrafts(store, storeKey), store, storeKey, oldID, draft, now);
            }
          }
          this.draftCaret = null;
          const hadDraft = !!(this.input?.value || this.attachments?.length);
          if (this.input?.value) {
            this.input.value = '';
            if (this.el) this.resizeInput?.();
          }
          if (Array.isArray(this.attachments) && this.attachments.length) {
            this.attachments = [];
            if (this.attachmentsEl) this.renderAttachments?.();
          }
          if (hadDraft) this.syncDraftPresence?.();
        }
        // Always purge stale :unbound storage on cross-run transitions, even
        // when invalidateSession already ran and saved run-1 to :unbound.
        if (this.resumedDraft?.session !== 'unbound'
          && typeof store !== 'undefined' && typeof loadDrafts === 'function' && typeof setDraft === 'function' && this.p?.ws && this.p?.id) {
          const storeKey = this.draftStoreKey;
          const unboundID = `${this.p.ws}:${this.p.id}:unbound`;
          const drafts = loadDrafts(store, storeKey);
          if (drafts.has(unboundID)) setDraft(drafts, store, storeKey, unboundID, { text: '', refs: [] }, Date.now());
        }
        this.pendingDraft = null;
        this.pendingUserEdited = false;
      }
      this.unboundWritable = { engine: 'codex', run: nextRun };
      if (nextRun) this.draftRun = nextRun;
      this.waiting = false;
      if (this.input.disabled !== false) this.input.disabled = false;
      const storeReady = typeof store !== 'undefined' && typeof loadDrafts === 'function' && typeof setDraft === 'function' && this.p?.ws && this.p?.id;
      const pendingKeyForNext = nextRun ? `${this.p.ws}:${this.p.id}:pending:${nextRun}` : '';
      if (carryLivePending) {
        if (pendingKeyForNext && storeReady) {
          const storeKey = this.draftStoreKey;
          const drafts = loadDrafts(store, storeKey);
          if (drafts.has(pendingKeyForNext)) setDraft(drafts, store, storeKey, pendingKeyForNext, { text: '', refs: [] }, Date.now());
        }
        this.pendingDraft = null;
        this.pendingUserEdited = false;
        this.saveDraft();
      } else if ((!wasUnboundWritable || crossRun) && !this.input?.value && !this.attachments?.length && !this.pendingUserEdited) {
        this.restoreDraft();
        if (!this.input?.value && !this.attachments?.length && pendingKeyForNext && storeReady) {
          const storeKey = this.draftStoreKey;
          const drafts = loadDrafts(store, storeKey);
          const pendingNext = drafts.get(pendingKeyForNext);
          if (pendingNext && (pendingNext.text || pendingNext.refs?.length)) {
            this.input.value = pendingNext.text || '';
            this.attachments = Array.isArray(pendingNext.refs) ? [...pendingNext.refs] : [];
            this.draftCaret = Math.min(pendingNext.caret || 0, this.input.value.length);
            if (this.attachmentsEl) this.renderAttachments?.();
            this.resizeInput?.();
            setDraft(drafts, store, storeKey, this.draftID, pendingNext, Date.now());
            setDraft(drafts, store, storeKey, pendingKeyForNext, { text: '', refs: [] }, Date.now());
            this.pendingUserEdited = false;
            this.syncDraftPresence?.();
          } else if (drafts.has(pendingKeyForNext)) {
            setDraft(drafts, store, storeKey, pendingKeyForNext, { text: '', refs: [] }, Date.now());
          }
        }
      } else if (pendingKeyForNext && storeReady) {
        // If invalidateSession already preloaded pending:nextRun into input on crossRun,
        // promote it to :unbound and retire pending:nextRun so later edits/sends stick.
        const storeKey = this.draftStoreKey;
        const drafts = loadDrafts(store, storeKey);
        if (drafts.has(pendingKeyForNext)) {
          setDraft(drafts, store, storeKey, pendingKeyForNext, { text: '', refs: [] }, Date.now());
          this.saveDraft();
        }
      }
      if (this.clearedBar) {
        if (this.clearedBanner) { this.clearedBar.textContent = this.clearedBanner; this.clearedBar.hidden = false; }
        else { this.clearedBar.textContent = ''; this.clearedBar.hidden = true; }
      }
      if (this.notice.textContent && this.notice.textContent === this.readNote) this.notice.textContent = '';
      this.readNote = '';
      applyPageModel(nextRun);
      this.renderModel(this.currentCard());
      this.updateComposer();
      if (this.receipts && this.pending?.length) this.renderPending();
      this.rail?.syncVisibility?.();
      return;
    }
    const prevIdentity = this.identity;
    const prevUnboundRun = this.unboundWritable?.run || '';
    const prevWaitingRun = this.waitingRun || '';
    const wasUnboundWritable = !!this.unboundWritable;
    const prevWasPending = !(prevIdentity && prevIdentity.session) && !wasUnboundWritable;
    const waitPrevRun = prevIdentity?.run || prevUnboundRun || prevWaitingRun || this.draftRun || '';
    const effectiveWaitRun = pageRun || (this.p?.info?.alive !== false ? (this.p?.agent?.run || '') : '');
    const waitCrossRun = !!(waitPrevRun && effectiveWaitRun && waitPrevRun !== effectiveWaitRun);
    const pendingWaitingCrossRun = waitCrossRun && prevWasPending;
    if (waitPrevRun && (this.input?.value || this.attachments?.length)) this.draftRun = waitPrevRun;
    if (prevIdentity || wasUnboundWritable) this.invalidateSession('session', effectiveWaitRun);
    else this.source = '';
    if (waitCrossRun && this.resumedDraft?.session !== 'unbound'
      && typeof store !== 'undefined' && typeof loadDrafts === 'function' && typeof setDraft === 'function' && this.p?.ws && this.p?.id) {
      const storeKey = this.draftStoreKey;
      const unboundID = `${this.p.ws}:${this.p.id}:unbound`;
      const drafts = loadDrafts(store, storeKey);
      if (drafts.has(unboundID)) setDraft(drafts, store, storeKey, unboundID, { text: '', refs: [] }, Date.now());
    }
    if (pendingWaitingCrossRun) {
      if ((this.input?.value || this.attachments?.length || this.pendingUserEdited) && waitPrevRun
        && typeof store !== 'undefined' && typeof loadDrafts === 'function' && typeof setDraft === 'function' && this.p?.ws && this.p?.id) {
        const storeKey = this.draftStoreKey;
        const oldID = `${this.p.ws}:${this.p.id}:pending:${waitPrevRun}`;
        const now = Date.now();
        const draft = { text: this.input?.value || '', caret: this.draftCaret ?? this.input?.selectionStart ?? 0, refs: this.attachments || [], ws: this.p.ws };
        if (typeof quoteDraftFits !== 'function' || quoteDraftFits(draft, now)) {
          setDraft(loadDrafts(store, storeKey), store, storeKey, oldID, draft, now);
        }
      }
      this.draftCaret = null;
      const hadDraft = !!(this.input?.value || this.attachments?.length);
      if (this.input?.value) {
        this.input.value = '';
        if (this.el) this.resizeInput?.();
      }
      if (Array.isArray(this.attachments) && this.attachments.length) {
        this.attachments = [];
        if (this.attachmentsEl) this.renderAttachments?.();
      }
      this.pendingDraft = null;
      this.pendingUserEdited = false;
      if (hadDraft) this.syncDraftPresence?.();
    }
    this.unboundWritable = null;
    applyPageModel(effectiveWaitRun);
    if (effectiveWaitRun) this.draftRun = effectiveWaitRun;
    else if (waitCrossRun) this.draftRun = '';
    this.notice.textContent = this.readNote = page.waiting; this.waiting = true;
    if (this.input) this.input.disabled = this.isDead();
    if (effectiveWaitRun && !this.input?.value && !this.attachments?.length && !this.pendingUserEdited
      && !(this.identity && this.identity.session) && !this.unboundWritable) {
      this.restoreDraft?.();
    }
    this.updateComposer();
    this.renderModel(this.currentCard());
    if (this.receipts && this.pending?.length) this.renderPending();
    this.rail?.syncVisibility?.();
  }
  clearDeliveredSlashReceipts(prevIdentity, { cleared = false } = {}) {
    if (!prevIdentity || !Array.isArray(this.pending) || !this.pending.length) return;
    const before = this.pending.length;
    this.pending = this.pending.filter((it) => {
      if (it.context?.identity !== prevIdentity) return true;
      if (it.failed || it.unknown || it.notSent) return true;
      const word = fallbackIsSlashText(it.text) ? String(it.text || '').trim().split(/\s+/)[0].toLowerCase() : '';
      if (!word) return true;
      if (cleared && it.kind === 'queued' && (word === '/new' || word === '/clear')) return false;
      if (it.kind !== 'delivered' && it.kind !== 'steered' && it.kind !== 'native-accepted' && !(it.kind === 'queued' && it.queueDelivered === true)) return true;
      return false;
    });
    if (this.pending.length !== before) this.renderPending();
  }
  get continuousHistory() {
    return this.sessionMode && app.settings.chatContinuous !== false;
  }
  edgeWithinLimit(up) {
    const s = this.scroller;
    if (!s) return false;
    const ch = s.clientHeight || 0;
    const maxScroll = Math.max(0, (s.scrollHeight || 0) - ch);
    const gap = up ? s.scrollTop : maxScroll - s.scrollTop;
    const rawLimit = Math.min(Math.max(480, Math.round(ch * 0.8)), 720);
    const bothEdges = !this.earlier.hidden && !this.next.hidden && maxScroll > 0;
    const limit = maxScroll > 0
      ? Math.min(rawLimit, Math.max(32, Math.floor(maxScroll * (bothEdges ? 0.22 : 0.35))))
      : rawLimit;
    return gap <= limit;
  }
  approachEdge(up) {
    if (!this.continuousHistory || !this.canPoll() || (up ? this.earlier : this.next).hidden) {
      if (this.edgeReadDir === (up ? 'before' : 'after')) this.cancelEdgeRead();
      return;
    }
    const dir = up ? 'before' : 'after';
    if (this.edgeWithinLimit(up)) {
      if (typeof requestAnimationFrame !== 'function') {
        void this.readEdge(dir, { auto: true });
        return;
      }
      if (this.edgeReadFrame && this.edgeReadDir === dir) return;
      this.cancelEdgeRead();
      this.edgeReadDir = dir;
      this.edgeReadFrame = requestAnimationFrame(() => {
        this.edgeReadFrame = 0;
        const nextDir = this.edgeReadDir;
        this.edgeReadDir = null;
        const wantUp = nextDir === 'before';
        if (!this.disposed && this.continuousHistory && this.canPoll() && !(wantUp ? this.earlier : this.next).hidden && this.edgeWithinLimit(wantUp)) {
          void this.readEdge(nextDir, { auto: true });
        }
      });
    } else if (this.edgeReadDir) {
      this.cancelEdgeRead();
    }
  }
  async readEdge(dir, { auto = false } = {}) {
    if (this.loading && this.loadingDir !== 'tail') return;
    const button = dir === 'before' ? this.earlier : this.next;
    if (button.hasAttribute('aria-busy')) return;
    if (auto && button.dataset) button.dataset.autoBusy = 'true';
    button.setAttribute('aria-busy', 'true');
    try { await this.load(dir); }
    finally {
      if (button.dataset?.autoBusy) delete button.dataset.autoBusy;
      button.removeAttribute('aria-busy');
    }
  }
  windowReadOpts() {
    return this.continuousHistory && (this.scroller?.clientHeight || 0) > 0
      ? { foldedProcess: true }
      : null;
  }
  async load(dir, location = null, fill = false, backfill = false) {
    if (location?.signal?.aborted || (location?.valid && !location.valid())) return;
    if (dir === 'around' || dir === 'latest' || ((dir === 'before' || dir === 'after') && this.loading && this.loadingDir === 'tail')) this.cancelRead();
    if (this.loading || this.disposed) return;
    if (dir !== 'tail') this.pendingJumpLatest = false;
    if (dir !== 'before' && dir !== 'after' && dir !== 'around') this.pendingIdentityCheck = false;
    const winOpts = this.windowReadOpts();
    if (this.windowPage.move(dir, this.continuousHistory, winOpts)) { this.showWindow(dir, true, true, fill); this.schedulePoll(); return; }
    clearTimeout(this.timer);
    this.timer = 0;
    this.pollDelay = null;
    this.identityProbeController?.abort();
    this.identityProbeController = null;
    const seq = ++this.seq;
    this.loading = true;
    this.loadingDir = dir;
    this.updateEmptyTitle?.();
    this.nextTranscriptRead = Date.now() + 100;
    let nextPollMs = null;
    const ctl = new AbortController(); this.controller = ctl;
    const locationSignal = location?.signal || null;
    const onLocationAbort = locationSignal ? () => ctl.abort() : null;
    if (onLocationAbort) locationSignal.addEventListener?.('abort', onLocationAbort, { once: true });
    const after = dir === 'tail' && !this.stuck ? this.tailEnd ?? this.end : this.end;
    let q = dir === 'around' ? { around: location.offset } : dir === 'before' ? { before: this.start } : dir === 'after' || dir === 'tail' ? { after } : {};
    if (this.identity && dir !== 'latest') q.session = this.identity.session;
    let identityChanged = false;
    let hydratingHere = false;
    try {
      let page = await this.api.terminalChat(this.p.id, q, ctl.signal);
      if (this.disposed || seq !== this.seq) return;
      if (locationSignal?.aborted || (location?.valid && !location.valid())) { nextPollMs = 0; return; }
      this.hasLoadedOnce = true;
      this.updateEmptyTitle?.();
      if (page.waiting) {
        this.applyWaitingPage(page);
        return;
      }
      let source = page.source || '';
      let identityKey = JSON.stringify(page.identity);
      const cursored = q.after !== undefined || q.before !== undefined || q.around !== undefined;
      identityChanged = identityKey !== this.identityKey || source !== (this.source || '');
      if (identityChanged && cursored) {
        page = await this.api.terminalChat(this.p.id, {}, ctl.signal);
        if (this.disposed || seq !== this.seq) return;
        if (page.waiting) {
          this.applyWaitingPage(page);
          return;
        }
        source = page.source || '';
        identityKey = JSON.stringify(page.identity);
        identityChanged = identityKey !== this.identityKey || source !== (this.source || '');
        dir = 'latest';
        location = null;
      }
      const prevUnboundRun = this.unboundWritable?.run || '';
      const wasUnboundWritable = !!this.unboundWritable;
      this.unboundWritable = null;
      if (identityChanged) {
        const prevIdentity = this.identity;
        // A manual CLI can briefly lose its identity while rewriting an empty
        // file. Compare complete read cursors once the same session returns.
        // A different session or an earlier page says nothing about delivery.
        const prior = this.interruptedRead;
        this.interruptedRead = null;
        if (prior && !page.cleared && !page.newer && page.end < prior.end && JSON.stringify(prior.identity) === identityKey) {
          this.invalidateReceipts(prior.identity, 'cursor');
          this.renderPending();
        }
        const nextBoundRun = page.identity?.run || '';
        const prevOwnerRun = prevIdentity?.run || prevUnboundRun || this.waitingRun || this.lastIdentity?.run || this.lifecycle?.releasedRun || this.draftRun || '';
        const crossBoundRun = !!(prevOwnerRun && nextBoundRun && prevOwnerRun !== nextBoundRun);
        const carryUnboundDraft = !prevIdentity && wasUnboundWritable && !crossBoundRun && (!!this.input?.value || !!this.attachments?.length);
        const adoptUnboundEdited = !prevIdentity && wasUnboundWritable && !crossBoundRun && !carryUnboundDraft && !!this.pendingUserEdited;
        const prevDraftID = carryUnboundDraft ? `${this.p.ws}:${this.p.id}:unbound` : '';
        const prevStoreKey = (carryUnboundDraft || adoptUnboundEdited) ? this.draftStoreKey : '';
        const pendingBoundary = !prevIdentity && !wasUnboundWritable;
        const pendingRun = this.waitingRun || this.draftRun || this.p?.agent?.run || '';
        const pendingKeyName = pendingRun ? `${this.p.ws}:${this.p.id}:pending:${pendingRun}` : '';
        const pendingCrossRun = pendingBoundary && (pendingRun && nextBoundRun
          ? pendingRun !== nextBoundRun
          : (!pendingRun && crossBoundRun && !!nextBoundRun));
        const pendingMemoryConflict = pendingBoundary && !!this.pendingDraft
          && (this.pendingDraft.gen || 0) !== (this.draftGen || 0);
        const staleRetainedSession = pendingBoundary && !!this.retainedFromSession
          && this.retainedFromSession !== (page.identity?.session || '') && !this.pendingUserEdited;
        const pendingHasContent = pendingBoundary && !staleRetainedSession && (!!(this.input?.value) || !!(this.attachments?.length));
        const pendingEdited = pendingBoundary && !!this.pendingUserEdited;
        const adoptPending = (pendingHasContent || pendingEdited) && !pendingCrossRun && !pendingMemoryConflict;
        const cleanPending = pendingBoundary ? pendingCrossRun : crossBoundRun;
        const storeReady = typeof store !== 'undefined' && typeof loadDrafts === 'function' && typeof setDraft === 'function' && this.p?.ws && this.p?.id;
        let pendingStored = null;
        if (pendingBoundary && !adoptPending && !pendingCrossRun && pendingKeyName && storeReady) {
          pendingStored = loadDrafts(store, this.draftStoreKey).get(pendingKeyName) || null;
        }
        const pendingStoredHasContent = !!(pendingStored && (pendingStored.text || pendingStored.refs?.length));
        const hadEditingComment = !!this.editingComment;
        this.flushCommentEdit?.({ restoreFocus: false, silentInvalid: true, render: false });
        if (!carryUnboundDraft && !adoptUnboundEdited && !adoptPending && !pendingCrossRun && !pendingBoundary) this.saveDraft();
        if ((crossBoundRun || cleanPending)
          && typeof store !== 'undefined' && typeof loadDrafts === 'function' && typeof setDraft === 'function' && this.p?.ws && this.p?.id) {
          const storeKey = this.draftStoreKey;
          const unboundID = `${this.p.ws}:${this.p.id}:unbound`;
          const drafts = loadDrafts(store, storeKey);
          const now = Date.now();
          if (crossBoundRun && this.resumedDraft?.session !== 'unbound' && drafts.has(unboundID)) {
            setDraft(drafts, store, storeKey, unboundID, { text: '', refs: [] }, now);
          }
          if (cleanPending) {
            const prefix = `${this.p.ws}:${this.p.id}:pending:`;
            for (const id of [...drafts.keys()]) {
              if (id.startsWith(prefix) && id.slice(prefix.length) !== nextBoundRun) {
                setDraft(drafts, store, storeKey, id, { text: '', refs: [] }, now);
              }
            }
          }
        }
        if (prevIdentity && (JSON.stringify(prevIdentity) !== identityKey || source !== (this.source || ''))) this.clearUploadState();
        if (prevIdentity) {
          this.clearDeliveredSlashReceipts(prevIdentity);
          for (const it of this.pending) {
            const fromCleared = !!it.clearedFromSession
              && it.clearedFromSession === prevIdentity.session
              && it.context?.identity === prevIdentity
              && it.context.hostID === this.p.hostID
              && it.context.ws === this.p.ws
              && it.context.terminal === this.p.id
              && (it.context.run || '') === (page.identity?.run || '')
              && !it.failed && !it.unknown && !it.notSent;
            if (fromCleared && (!this.sending?.has(it) || it.dispatched)) {
              it.context.identity = page.identity;
              it.context.source = source;
              it.boundaryOffset = 0;
              it.reboundFromCleared = true;
              delete it.clearedFromSession;
              continue;
            }
            if (this.sending?.has(it) && !it.failed && !it.status && it.context?.identity === prevIdentity) {
              it.failed = '会话已切换，请检查原终端中的送达情况';
            }
          }
        } else if (wasUnboundWritable && Array.isArray(this.pending) && this.pending.length) {
          for (const it of this.pending) {
            if (it.context && it.context.identity == null && it.context.hostID === this.p.hostID
              && it.context.ws === this.p.ws && it.context.terminal === this.p.id
              && (it.context.run || '') === (page.identity?.run || '')
              && !it.failed && !it.unknown && !it.notSent) {
              it.context.identity = page.identity;
              it.context.source = source;
            }
          }
        }
        this.clearedBanner = null;
        this.clearedSession = null;
        this.clearedBoundary = 0;
        if (this.clearedBar) { this.clearedBar.textContent = ''; this.clearedBar.hidden = true; }
        hydratingHere = true;
        this.hydratingTranscript = true;
        this.identity = page.identity; this.lastIdentity = page.identity; this.identityKey = identityKey; this.source = source; this.resetSessionActions();
        if (page.identity?.run) this.draftRun = page.identity.run;
        this.resetWindow();
        if (carryUnboundDraft) {
          const drafts = loadDrafts(store, prevStoreKey);
          const now = Date.now();
          if (drafts.has(prevDraftID)) setDraft(drafts, store, prevStoreKey, prevDraftID, { text: '', refs: [] }, now);
          const carriedRun = page.identity?.run || this.draftRun || '';
          const carriedPending = carriedRun ? `${this.p.ws}:${this.p.id}:pending:${carriedRun}` : '';
          if (carriedPending && drafts.has(carriedPending)) setDraft(drafts, store, prevStoreKey, carriedPending, { text: '', refs: [] }, now);
          this.saveDraft();
          this.pendingUserEdited = false;
          if (hadEditingComment) this.renderAttachments();
        } else if (adoptUnboundEdited) {
          const drafts = loadDrafts(store, prevStoreKey);
          const unboundID = `${this.p.ws}:${this.p.id}:unbound`;
          if (drafts.has(unboundID)) setDraft(drafts, store, prevStoreKey, unboundID, { text: '', refs: [] }, Date.now());
          if (pendingKeyName && drafts.has(pendingKeyName)) setDraft(drafts, store, prevStoreKey, pendingKeyName, { text: '', refs: [] }, Date.now());
          this.pendingDraft = null;
          this.pendingUserEdited = false;
          this.saveDraft();
          if (hadEditingComment) this.renderAttachments?.();
          else this.syncDraftPresence?.();
          this.resizeInput?.();
        } else if (adoptPending) {
          if (pendingRun && storeReady) {
            const storeKey = this.draftStoreKey;
            const pendingKey = `${this.p.ws}:${this.p.id}:pending:${pendingRun}`;
            const drafts = loadDrafts(store, storeKey);
            if (drafts.has(pendingKey)) setDraft(drafts, store, storeKey, pendingKey, { text: '', refs: [] }, Date.now());
          }
          this.pendingDraft = null;
          this.pendingUserEdited = false;
          this.saveDraft();
          if (hadEditingComment) this.renderAttachments?.();
          else this.syncDraftPresence?.();
          this.resizeInput?.();
          this.restoreDraftCaret?.();
        } else {
          let promotedStored = false;
          if (pendingBoundary) {
            if (pendingKeyName && storeReady) {
              const storeKey = this.draftStoreKey;
              const drafts = loadDrafts(store, storeKey);
              const stored = drafts.get(pendingKeyName);
              const boundID = this.draftID;
              const existingBound = drafts.get(boundID);
              const pendingIsNewer = !existingBound || Number(stored?.at || 0) >= Number(existingBound?.at || 0);
              if (pendingStoredHasContent && stored && pendingIsNewer) {
                setDraft(drafts, store, storeKey, boundID, stored, Date.now());
                setDraft(drafts, store, storeKey, pendingKeyName, { text: '', refs: [] }, Date.now());
                this.input.value = stored.text || '';
                this.attachments = Array.isArray(stored.refs) ? [...stored.refs] : [];
                this.draftCaret = Math.min(stored.caret || 0, this.input.value.length);
                this.renderAttachments?.();
                this.resizeInput?.();
                this.restoreDraftCaret?.();
                this.syncDraftPresence?.();
                promotedStored = true;
              } else if (drafts.has(pendingKeyName)) {
                setDraft(drafts, store, storeKey, pendingKeyName, { text: '', refs: [] }, Date.now());
              }
            }
            if (pendingCrossRun || pendingMemoryConflict) this.draftGen = (this.draftGen || 0) + 1;
            this.pendingDraft = null;
            this.pendingUserEdited = false;
          }
          if (!promotedStored) this.restoreDraft();
          else if (hadEditingComment) this.renderAttachments?.();
        }
        this.pendingUserEdited = false;
        this.retainedFromSession = '';
        dir = 'latest';
        location = null;
      }
      if (page.cleared) {
        this.clearDeliveredSlashReceipts(this.identity, { cleared: true });
        this.clearedBanner = '已开启新对话，发送下一条消息后自动绑定新会话记录';
        this.clearedSession = page.identity?.session || null;
        this.clearedBoundary = 0;
        if (this.items.size || this.end > 0 || (this.tailEnd ?? 0) > 0) {
          hydratingHere = true;
          this.hydratingTranscript = true;
          this.cancelGhostProbe?.({ clearState: true });
          this.resetWindow(); this.renderItems(true);
        }
        if (this.clearedBar) { this.clearedBar.textContent = this.clearedBanner; this.clearedBar.hidden = false; }
      } else if (this.clearedSession && page.identity?.session === this.clearedSession) {
        const freshItems = (page.items || []).filter((it) => !Number.isFinite(it.offset) || it.offset >= (this.clearedBoundary || 0));
        if (!freshItems.length) {
          page = { ...page, items: [] };
        } else {
          page = { ...page, items: freshItems };
          this.clearedBanner = null;
          this.clearedSession = null;
          this.clearedBoundary = 0;
          if (this.clearedBar) { this.clearedBar.textContent = ''; this.clearedBar.hidden = true; }
        }
      } else if (page.items?.length) {
        this.clearedBanner = null;
        this.clearedSession = null;
        this.clearedBoundary = 0;
        if (this.clearedBar) { this.clearedBar.textContent = ''; this.clearedBar.hidden = true; }
      }
      if (identityChanged || page.fresh || page.cleared) {
        this.waitingDefaultModel = '';
        this.waitingModelSelection = '';
      }
      this.waitingRun = '';
      const pageRun = typeof page.run === 'string' ? page.run : '';
      const pageEngine = typeof page.engine === 'string' ? page.engine : '';
      if (!(pageRun && this.p?.agent?.run && pageRun !== this.p.agent.run)
        && !(pageEngine && this.p?.agent?.engine && pageEngine !== this.p.agent.engine)) {
        if (typeof page.defaultModel === 'string') this.waitingDefaultModel = page.defaultModel.trim();
        if (typeof page.modelSelection === 'string') this.waitingModelSelection = page.modelSelection.trim();
      }
      this.applyLifecycle(page);
      this.transcriptSize = page.size;
      this.freshTranscript = !!page.fresh;
      if (dir === 'latest' || dir === 'tail') this.latestPerformance = page.cleared ? null : page.performance;
      this.waiting = false;
      const disabled = this.isDead();
      if (this.input.disabled !== disabled) this.input.disabled = disabled;
      const settledEnd = Math.max(this.end || 0, this.tailEnd || 0);
      if (!hydratingHere && !page.cleared && ((dir === 'tail' && page.items?.length > 0) || (dir === 'latest' && this.stuck))
        && Number.isFinite(page.end) && page.end !== settledEnd) {
        hydratingHere = true;
        this.hydratingTranscript = true;
      }
      this.updateComposer();
      const readNote = page.skipped ? `有 ${page.skipped} 条超大记录已略过，请到终端查看` : '';
      if ((!this.notice.textContent || this.notice.textContent === this.readNote) && this.notice.textContent !== readNote) this.notice.textContent = readNote;
      this.readNote = readNote;
      if (dir === 'latest' && !this.stuck) {
        // Latest is not a sequential page from the displayed cursor. Keep that
        // window and the detached scan cursor without skipping pending records.
        if (identityChanged && !page.cleared && Number.isFinite(page.end)) {
          this.tailEnd = page.end;
          this.noteTranscriptEnd(page.end, page.items?.length > 0 || this.windowPage.items.length > 0);
        } else this.tailEnd ??= this.end;
        if (hydratingHere) { this.hydratingTranscript = false; hydratingHere = false; }
        if (this.jump.hidden !== false) this.jump.hidden = false;
        this.syncGhostSuggestionProbe?.();
        this.syncGhostOverlay?.();
        return;
      }
      if (dir === 'tail' && !this.stuck && (page.items.length || this.tailEnd !== undefined)) {
        // Keep checking the native session without downloading the same pending
        // records. The displayed cursor stays put until following resumes.
        this.tailEnd = page.end;
        if (!page.cleared) this.noteTranscriptEnd(page.end, page.items.length > 0 || this.windowPage.items.length > 0);
        if (this.jump.hidden !== false) this.jump.hidden = false;
        if (hydratingHere) { this.hydratingTranscript = false; hydratingHere = false; }
        if (this.jumpLabel && page.items.length) {
          const message = page.items.some(it => it.type === 'message' || isUserNotice(it));
          if (message || !this.jump.dataset.unseen) {
            const nextJumpLabel = message ? '有新消息' : '有新进展';
            if (this.jumpLabel.textContent !== nextJumpLabel) this.jumpLabel.textContent = nextJumpLabel;
            if (this.jump.dataset && this.jump.dataset.unseen !== 'true') this.jump.dataset.unseen = 'true';
          }
        }
        if (page.items.length && this.reconcilePending(page.items)) this.renderPending();
        this.syncGhostSuggestionProbe?.();
        this.syncGhostOverlay?.();
        return;
      }
      if (dir === 'tail' && page.newer && !page.cleared && this.stuck && this.mode === 'latest') {
        // We fell >1 page behind while pinned to latest (e.g. returning to a tab
        // left idle for hours). Skip rendering stale intermediate pages and jump
        // straight to the newest page immediately instead of crawling 5s/page.
        if (page.items?.length && this.reconcilePending(page.items)) this.renderPending();
        this.pendingJumpLatest = true;
        nextPollMs = 0;
        return;
      }
      if (dir === 'tail' && !page.cleared && q.after !== this.end) {
        // The user reached the bottom while a scanned-cursor request was in
        // flight. Read from the displayed cursor on the next poll to fill gaps.
        this.tailEnd = page.end;
        this.noteTranscriptEnd(page.end, page.items?.length > 0 || this.windowPage.items.length > 0);
        nextPollMs = 0; return;
      }
      const replace = dir !== 'tail';
      let changed = true;
      if (dir === 'around') {
        const located = new ChatWindow(); located.read(page, dir);
        if (!located.seek(location.id, location.offset)) throw Error('原消息位置已变化，请重新查找');
        this.windowPage = located; this.mode = located.later ? 'history' : 'latest';
      } else changed = this.windowPage.read(page, fill && dir === 'before' ? 'fill' : dir, this.continuousHistory, winOpts);
      this.showWindow(dir, replace, changed, fill);
      if (identityChanged) void this.syncQueue();
      if (location) {
        const node = [...this.list.querySelectorAll('.chat-message')].find(
          (el) => el.dataset.id === location.id || el._chatIds?.includes?.(location.id),
        );
        if (node) {
          try {
            this._revealingDisclosures = true;
            revealEnclosingDisclosures(node, this.list, (det) => this.programmaticToggle?.set(det, true));
          } finally {
            this._revealingDisclosures = false;
          }
          node.expandPrompt?.();
          this.navigation.highlight(node, location.query);
          const hit = location.query && node.querySelector('mark[data-chat-find], .chat-math-hit');
          const viewport = this.scroller.getBoundingClientRect();
          const top = node.getBoundingClientRect().top;
          const offset = hit && hit.getBoundingClientRect().top - top;
          // Keep a short reply intact. For a long message, bring the match
          // into view with a few preceding lines for context.
          const target = offset > viewport.height - 56 ? top + offset - viewport.height / 3 : top - 16;
          this.scroller.scrollTop += target - viewport.top;
        }
      }
      if (dir === 'around' && this.mode === 'latest' && typeof nearChatBottom === 'function' && nearChatBottom(this.scroller)) {
        this.stuck = true;
        this.jump.hidden = true;
      }
      if (dir === 'around' || location) this.recordScrollGeom();
      if (location) this.rail?.updateCurrentFromScroll?.();
    } catch (e) {
      const locationCanceled = !!(locationSignal?.aborted || (location?.valid && !location.valid()));
      if (ctl.signal.aborted || this.disposed || seq !== this.seq || locationCanceled) {
        if (locationCanceled && !this.disposed && seq === this.seq) nextPollMs = 0;
        return;
      }
      if (e.status === 409 || identityChanged) {
        this.invalidateSession(e.code === 'session_changed' || identityChanged ? 'session' : 'cursor');
      }
      this.notice.textContent = e.status === 409 ? '会话或记录已变化，正在重新读取…' : `读取失败：${e.message}`;
      this.readNote = this.notice.textContent;
      return;
    } finally {
      if (hydratingHere) this.hydratingTranscript = false;
      if (onLocationAbort) locationSignal.removeEventListener?.('abort', onLocationAbort);
      if (seq === this.seq) {
        this.loading = false;
        this.loadingDir = null;
        this.updateEmptyTitle?.();
        if (this.dirtyTranscript && this.mode === 'latest' && nextPollMs === null) {
          nextPollMs = Math.max(0, this.nextTranscriptRead - Date.now());
        }
        this.dirtyTranscript = false;
        if (nextPollMs === null) this.schedulePoll();
        else this.schedulePoll(nextPollMs);
      }
    }
    // Render the newest page immediately. A single tool-heavy turn can be
    // taller than the viewport, so measure actual prompts as well as height.
    if (fill || backfill) return;
    if (dir === 'latest') {
      for (let extra = 0; extra < 2 && this.continuousHistory && this.windowPage.canFillWith(this.windowReadOpts()); extra++) {
        if (!this.stuck || this.hasRecentUserScrollAwayIntent() || !this.canRender() || !this.scroller.clientHeight) break;
        if (this.scroller.scrollHeight > this.scroller.clientHeight
            && this.projection().groups.filter(group => group.kind === 'user').length >= 12) break;
        const start = this.start;
        await this.load('before', null, true);
        if (this.start >= start || this.seq !== seq + extra + 1) break;
      }
    } else if (dir === 'before' && this.continuousHistory && (this.scroller?.clientHeight || 0) > 0) {
      for (let extra = 0; extra < 2 && this.windowPage.older; extra++) {
        if (this.disposed || !this.canRender() || !this.scroller.clientHeight || this.scroller.scrollHeight > this.scroller.clientHeight * 1.1) break;
        const start = this.start;
        const from = this.windowPage.from;
        const seqBefore = this.seq;
        const expectedSeq = from > 0 ? seqBefore : seqBefore + 1;
        await this.load('before', null, false, true);
        if ((this.start >= start && this.windowPage.from >= from) || this.seq !== expectedSeq) break;
      }
    }
  }
  resetWindow() {
    this.clearUnread();
    this.waitingDefaultModel = '';
    this.waitingModelSelection = '';
    this.waitingRun = '';
    this.sourceProber?.clearPending?.();
    this._pendingPromptFolds = null;
    this.promptObserver?.disconnect();
    this.delegations?.reset();
    this.navigation?.reset();
    this.rail?.onSessionReset?.();
    const wasEditingComment = !!this.editingComment;
    this.flushCommentEdit?.({ restoreFocus: false, silentInvalid: true, render: false });
    this.editingComment = null;
    this.flushCommentEdit = null;
    this.unbindCommentEditIme?.();
    this.unbindCommentEditIme = null;
    this.selectionBar?.onSessionReset?.();
    if (wasEditingComment) this.renderAttachments?.();
    this.claimedEchoRows?.clear?.();
    this.windowPage.clear(); this.items.clear();
    this.pendingJumpLatest = false;
    this.pendingIdentityCheck = false;
    this.pendingScrollRestore = null;
    this.lastScrollGeom = null;
    this.userScrollUntil = 0;
    this.userScrollAwayUntil = 0;
    this.cancelEdgeRead?.();
    this.cancelLayoutPin?.();
    this.projectedRows = this.projected = this.renderedProjection = null;
    for (const proc of this.latestProcessNodes || []) proc._procSetLive?.(false);
    this.latestProcessNodes = [];
    this.latestProcessTurnID = '';
    this.start = this.end = this.latestTranscriptEnd = 0; this.mode = 'latest'; this.stuck = true;
    this.latestPerformance = null;
    this.renderPerformance(null);
    if (this.earlier?.dataset?.holdSpace) delete this.earlier.dataset.holdSpace;
    this.earlier.hidden = this.next.hidden = true;
  }
  clearUnread() {
    if (this.jump?.dataset?.unseen) {
      delete this.jump.dataset.unseen;
      this.jumpLabel.textContent = '回到最新';
    }
    this.tailEnd = undefined;
  }
  markHistoryNewActivity() {
    if (this.mode !== 'history') return;
    if (this.jump) {
      if (this.jump.hidden !== false) this.jump.hidden = false;
      if (this.jump.dataset && this.jump.dataset.unseen !== 'true') this.jump.dataset.unseen = 'true';
    }
    if (this.jumpLabel && this.jumpLabel.textContent !== '有新消息') this.jumpLabel.textContent = '有新消息';
  }
  invalidateSession(reason = 'cursor', nextTargetRun = '') {
    this.flushCommentEdit?.({ restoreFocus: false, silentInvalid: true, render: true });
    const prevIdentity = this.identity;
    const wasUnbound = !!this.unboundWritable;
    const hadSessionDraft = !!(prevIdentity && prevIdentity.session) || wasUnbound;
    const storeAvailable = typeof store !== 'undefined' && typeof loadDrafts === 'function' && typeof setDraft === 'function' && !!this.p?.ws && !!this.p?.id;
    this.saveDraft(); this.cancelRead(); this.cancelQueueRead();
    const prevDraftRun = prevIdentity?.run || this.unboundWritable?.run || this.waitingRun || this.draftRun || this.lifecycle?.releasedRun || '';
    const nextDraftRun = nextTargetRun || this.p?.agent?.run || this.waitingRun || '';
    const crossRunSwitch = reason === 'session' && !!prevDraftRun && !!nextDraftRun && prevDraftRun !== nextDraftRun;
    if (wasUnbound && crossRunSwitch && this.resumedDraft?.session !== 'unbound' && storeAvailable) {
      const storeKey = this.draftStoreKey;
      const unboundID = `${this.p.ws}:${this.p.id}:unbound`;
      const drafts = loadDrafts(store, storeKey);
      if (drafts.has(unboundID)) setDraft(drafts, store, storeKey, unboundID, { text: '', refs: [] }, Date.now());
    }
    if (prevIdentity) {
      if (reason === 'session') this.clearDeliveredSlashReceipts?.(prevIdentity);
      this.interruptedRead = reason === 'session' && this.pending.length
        ? { identity: prevIdentity, end: this.tailEnd ?? this.end } : null;
      this.invalidateReceipts(prevIdentity, reason);
    }
    this.claimedEchoRows?.clear?.();
    const hadPreviews = !!this.attachmentPreviews?.size;
    this.pruneAttachmentPreviews(true);
    if (hadPreviews && this.attachments?.length) this.renderAttachments?.();
    this.identityKey = null; this.identity = null; this.source = ''; this.unboundWritable = null;
    this.pendingUserEdited = false;
    this.retainedFromSession = (!crossRunSwitch && prevIdentity?.session) ? prevIdentity.session : '';
    this.waitingDefaultModel = '';
    this.waitingModelSelection = '';
    this.waitingRun = '';
    this.hydratingTranscript = false;
    this.renderPending();
    this.renderModel();
    this.resetSessionActions(); this.clearUploadState();
    this.resetWindow(); this.renderItems(true);
    if (crossRunSwitch) {
      this.draftCaret = null;
      this.pendingDraft = null;
      const hadDraft = !!(this.input?.value || this.attachments?.length);
      if (this.input?.value) {
        this.input.value = '';
        if (this.el) this.resizeInput?.();
      }
      if (Array.isArray(this.attachments) && this.attachments.length) {
        this.attachments = [];
        if (this.attachmentsEl) this.renderAttachments?.();
      }
      this.draftRun = nextDraftRun;
      let restored = false;
      if (nextDraftRun && storeAvailable) {
        const nextID = `${this.p.ws}:${this.p.id}:pending:${nextDraftRun}`;
        const nextDraft = loadDrafts(store, this.draftStoreKey).get(nextID);
        if (nextDraft && (nextDraft.text || nextDraft.refs?.length)) {
          this.input.value = nextDraft.text || '';
          this.attachments = Array.isArray(nextDraft.refs) ? [...nextDraft.refs] : [];
          this.draftCaret = Math.min(nextDraft.caret || 0, this.input.value.length);
          if (this.attachmentsEl) this.renderAttachments?.();
          this.resizeInput?.();
          restored = true;
        }
      }
      if (hadDraft || restored) this.syncDraftPresence?.();
    }
    this.input.disabled = !this.lifecycle || this.isDead();
    this.updateComposer();
    this.schedulePoll();
  }
  invalidateReceipts(prevIdentity, reason) {
    for (const it of this.pending) {
      if (it.context?.identity !== prevIdentity) continue;
      const inFlight = !!this.sending?.has(it) && !it.failed && !it.status;
      const unconfirmed = reason !== 'session' && !it.failed && !it.confirmed && !it.unknown && !it.notSent;
      if (inFlight || unconfirmed) it.failed = '会话或记录已变化，请检查终端中的送达情况';
    }
  }
  async locateMessage(item, query = '', opts = null) {
    await this.load('around', {
      id: item.id,
      offset: item.offset,
      query,
      valid: opts?.valid || null,
      signal: opts?.signal || null,
    });
  }
  noteTranscriptEnd(end, hasItems = this.windowPage?.items?.length > 0) {
    if (!this.clearedSession && Number.isFinite(end) && (hasItems || this.latestTranscriptEnd > 0)) {
      this.latestTranscriptEnd = Math.max(this.latestTranscriptEnd || 0, end);
    }
  }
  showWindow(dir, replace, changed = true, fill = false) {
    this.clearUnread();
    if (dir === 'tail' && !changed) {
      this.renderPerformance(this.latestPerformance);
      const prevEnd = this.end;
      const wasHydrating = !!this.hydratingTranscript;
      this.end = this.windowPage.end;
      this.noteTranscriptEnd(this.windowPage.end);
      this.hydratingTranscript = false;
      const nextHidden = !this.windowPage.later;
      if (this.next.hidden !== nextHidden) this.next.hidden = nextHidden;
      this.syncRun();
      if (this.pending?.length && typeof CHAT_DELIVERED_GRACE_MS === 'number') {
        const card = this.currentCard();
        const now = Date.now();
        if (card?.state !== 'working' && this.pending.some((it) => (it.kind === 'delivered' || it.kind === 'steered')
          && !it.failed && !it.unknown && Number.isFinite(it.deliveredAt) && now - it.deliveredAt >= CHAT_DELIVERED_GRACE_MS)) {
          if (this.reconcilePending([])) this.renderPending();
        }
      }
      if (this.canRender()) {
        const card = this.currentCard();
        if (card?.state === 'working' || card?.compacting) this.renderRun(card);
        else this.renderBackgroundStatus?.(card);
      }
      if (!(this.approvalsLoaded ?? !!this.approvalItems) && !this.approvalsLoading) this.loadApprovals();
      const jumpHidden = this.stuck && this.mode === 'latest';
      if (this.jump.hidden !== jumpHidden) this.jump.hidden = jumpHidden;
      if (this.active && this.visible && this.stuck && this.mode === 'latest'
        && !this.hasRecentUserScrollAwayIntent()
        && (this.scroller?.clientHeight || 0) > 0
        && typeof nearChatBottom === 'function' && !nearChatBottom(this.scroller)) {
        this.pinToBottomAfterLayout({ immediate: true });
      }
      if (wasHydrating || this.end !== prevEnd) { this.syncGhostSuggestionProbe?.(); this.syncGhostOverlay?.(); }
      return;
    }
    const keepLatest = fill && this.stuck && !this.windowPage.later && !this.hasRecentUserScrollAwayIntent();
    const scroll = !keepLatest && (dir === 'before' || dir === 'after') && this.continuousHistory
      ? this.captureScrollState({ reading: true }) : null;
    const nextItems = new Map();
    const visible = this.windowPage.visible;
    for (let i = 0; i < visible.length; i++) nextItems.set(visible[i].id, visible[i]);
    this.items = nextItems;
    const prevEnd = this.end;
    const wasHydrating = !!this.hydratingTranscript;
    this.start = this.windowPage.start; this.end = this.windowPage.end;
    if (!this.clearedSession && Number.isFinite(this.windowPage.end) && (this.windowPage.items.length > 0 || this.latestTranscriptEnd > 0)) {
      this.latestTranscriptEnd = dir === 'latest' && !this.windowPage.later
        ? this.windowPage.end
        : Math.max(this.latestTranscriptEnd || 0, this.windowPage.end);
    }
    this.hydratingTranscript = false;
    const wasEarlierVisible = !this.earlier.hidden;
    const earlierHidden = !this.windowPage.older;
    const nextHidden = !this.windowPage.later;
    if (this.earlier.hidden !== earlierHidden) this.earlier.hidden = earlierHidden;
    if (this.next.hidden !== nextHidden) this.next.hidden = nextHidden;
    if (this.earlier?.dataset) {
      if (!fill && !keepLatest && scroll && dir === 'before' && this.continuousHistory
        && wasEarlierVisible && earlierHidden
        && this.scroller?.isConnected && (this.scroller.clientHeight || 0) > 0
        && (this.scroller.scrollTop || 0) < 44) {
        this.earlier.dataset.holdSpace = 'true';
      } else if (this.earlier.dataset.holdSpace) {
        delete this.earlier.dataset.holdSpace;
      }
    }
    if (dir === 'before' || dir === 'after' || dir === 'around') this.mode = this.windowPage.later ? 'history' : 'latest';
    else if (dir === 'latest') this.mode = 'latest';
    this.renderPerformance(this.mode === 'history' ? null : this.latestPerformance);
    this.reconcilePending(this.windowPage.items);
    this.renderItems(replace);
    this.renderPending(); this.renderQuestion(); this.renderApprovals();
    if (wasHydrating || this.end !== prevEnd) { this.syncGhostSuggestionProbe?.(); this.syncGhostOverlay?.(); }
    if (!(this.approvalsLoaded ?? !!this.approvalItems) && !this.approvalsLoading) this.loadApprovals();
    if ((dir === 'latest' || dir === 'tail' || keepLatest) && this.stuck && !this.hasRecentUserScrollAwayIntent()) {
      if (this.active && this.mode === 'latest') this.pinToBottomAfterLayout({ immediate: true });
      else this.bottom();
    } else if ((dir === 'latest' || dir === 'tail') && this.stuck) {
      if (typeof nearChatBottom === 'function' && Number.isFinite(this.scroller?.scrollHeight) && Number.isFinite(this.scroller?.clientHeight) && this.scroller.clientHeight > 0) {
        this.stuck = this.mode === 'latest' && nearChatBottom(this.scroller);
        const jumpHidden = this.stuck && this.mode === 'latest';
        if (this.jump && this.jump.hidden !== jumpHidden) this.jump.hidden = jumpHidden;
      }
      this.recordScrollGeom();
    } else if (scroll) {
      this.restoreScrollState(scroll);
      if (this.earlier?.dataset?.holdSpace === 'true') {
        const rectH = typeof this.earlier.getBoundingClientRect === 'function'
          ? (this.earlier.getBoundingClientRect()?.height || 0)
          : 28;
        const releaseH = rectH > 0 ? rectH + 16 : 0;
        const curTop = this.scroller?.scrollTop || 0;
        const maxScroll = Math.max(0, (this.scroller?.scrollHeight || 0) - (this.scroller?.clientHeight || 0));
        if (releaseH === 0 || curTop >= releaseH || maxScroll < 60) {
          delete this.earlier.dataset.holdSpace;
          if (releaseH > 0 && curTop > 0) this.scroller.scrollTop = Math.max(0, curTop - releaseH);
          this.recordScrollGeom();
        }
      }
    }
    else if (replace && dir !== 'latest') { this.cancelLayoutPin(); this.pendingScrollRestore = null; this.scroller.scrollTop = 0; this.stuck = false; if (this.jump.hidden !== false) this.jump.hidden = false; this.recordScrollGeom(); }
    else if (!this.stuck) { if (this.jump.hidden !== false) this.jump.hidden = false; this.recordScrollGeom(); }
    else this.recordScrollGeom();
    this.rail?.onItemsChanged?.(dir);
    this.selectionBar?.onItemsChanged?.();
  }
  renderItems(replace) {
    // Page reads can overlap the displayed window. Only a session/source
    // reset discards all nodes; otherwise reconcile native IDs and content.
    if (replace && !this.renderedProjection) this.list.replaceChildren();
    const projection = this.projection();
    if (this.renderedProjection === projection && this.renderedMode === this.mode) return;
    this.renderedProjection = projection;
    this.renderedMode = this.mode;
    const { groups } = projection;
    const latestTurnID = this.mode === 'latest' && groups.at(-1)?.kind === 'assistant' ? groups.at(-1).id : '';
    const card = this.currentCard?.();
    const turnRunning = processTurnRunning(card);
    if (this.latestProcessTurnID !== latestTurnID) {
      if (this.latestProcessTurnID) {
        const prevTurn = Array.from(this.list.children || []).find((child) => child.dataset?.id === this.latestProcessTurnID);
        if (prevTurn) this.settleStreamingTurnMessages?.(prevTurn);
        for (const msg of prevTurn?.querySelectorAll?.('.chat-message') || []) {
          msg._mdCache = undefined;
          msg._mdCacheKey = undefined;
          msg._mdPrevText = undefined;
        }
      }
      for (const proc of this.latestProcessNodes || []) proc._procSetLive?.(false);
      this.latestProcessNodes = [];
    }
    this.latestProcessTurnID = latestTurnID;
    const emptyHidden = groups.length > 0;
    if (this.empty.hidden !== emptyHidden) this.empty.hidden = emptyHidden;
    this.syncNodes(this.list, groups, (it, previous) => {
      if (it.kind === 'user') return this.itemNode(it, previous);
      if (it.kind === 'event') return this.eventNode(it, previous);
      const turnBody = h('div.chat-turn-body');
      const turn = h('section.chat-turn', h('div.chat-turn-head', this.agentLabel), turnBody);
      turn._turnBody = turnBody;
      return turn;
    }, (node, it) => {
      if (it.kind !== 'assistant') return false;
      this.renderTurn(node._turnBody || node.querySelector('.chat-turn-body'), it.children, it.id, it.id === latestTurnID, it.id === latestTurnID ? turnRunning : false, it.changes);
    }, true);
    if (turnRunning !== true) this.settleStreamingTurnMessages?.();
    this.delegations?.sync(card);
    const prevLatest = this.latestProcessNodes || [];
    const nextLatest = [];
    if (latestTurnID) {
      const turn = Array.from(this.list.children || []).find((child) => child.dataset?.id === latestTurnID);
      const body = turn?._turnBody || turn?.querySelector?.('.chat-turn-body');
      for (const child of body?.children || []) {
        if (child._procBody || child.classList?.contains?.('chat-process')) nextLatest.push(child);
      }
      for (const proc of nextLatest) {
        proc._procSetLive?.(true);
        proc._procSetTurnRunning?.(proc._procIsLast ? turnRunning : (turnRunning === false ? false : null));
      }
    }
    for (const proc of prevLatest) {
      if (!nextLatest.includes(proc)) proc._procSetLive?.(false);
    }
    this.latestProcessNodes = nextLatest;
    this.syncPromptFolds?.();
    this.recordScrollGeom?.();
  }
  projection() {
    const prev = this.projectedRows;
    // ChatWindow retains raw row objects on an empty tail poll. Reuse their
    // projection for rendering and status updates without serializing history.
    const older = !!this.windowPage?.older, later = !!this.windowPage?.later;
    if (prev && prev.length === this.items.size && this.projected?.older === older && this.projected?.later === later) {
      let i = 0, same = true;
      for (const row of this.items.values()) {
        if (row !== prev[i++]) { same = false; break; }
      }
      if (same) return this.projected;
    }
    const rows = [...this.items.values()];
    this.projectedRows = rows;
    const projected = { ...projectChat(rows, this.projected, { older, later }), older, later, lastUser: rows.findLast(it => it.type === 'message' && it.role === 'user') };
    // Prepending or clipping across a turn boundary changes the turn's first
    // block. Preserve each assistant turn's container ID whenever any child
    // still belongs to a previously projected turn, avoiding full DOM rebuilds.
    if (this.projected?.groups?.length) {
      const prevTurnByChild = new Map();
      for (const prevGroup of this.projected.groups) {
        if (prevGroup.kind !== 'assistant') continue;
        for (const child of prevGroup.children) {
          if (child.kind === 'reads') {
            for (const sub of child.children) prevTurnByChild.set(sub.id, prevGroup.id);
          } else {
            prevTurnByChild.set(child.id, prevGroup.id);
          }
        }
      }
      if (prevTurnByChild.size) {
        const claimed = new Set();
        for (const group of projected.groups) {
          if (group.kind !== 'assistant') continue;
          let matchedId = '';
          outer: for (const child of group.children) {
            if (child.kind === 'reads') {
              for (const sub of child.children) {
                const pid = prevTurnByChild.get(sub.id);
                if (pid && !claimed.has(pid)) { matchedId = pid; break outer; }
              }
            } else {
              const pid = prevTurnByChild.get(child.id);
              if (pid && !claimed.has(pid)) { matchedId = pid; break outer; }
            }
          }
          if (matchedId) {
            group.id = matchedId;
            claimed.add(matchedId);
          }
        }
      }
    }
    return this.projected = projected;
  }
  renderTurn(parent, children, turnId = '', turnLive = false, turnRunning = false, changes = null) {
    const nonMsg = [];
    for (let i = 0; i < children.length; i++) {
      const child = children[i];
      if (child.type !== 'message' && !isUserNotice(child)) nonMsg.push(child);
    }
    // A dispatch can outlive the answer. Keep one live progress section at
    // the end of its own turn, even when more steps arrive between calls.
    const calls = nonMsg.filter(row => row.delegate);
    const timeline = calls.length ? children.filter(row => !row.delegate) : children;
    const foldedRows = foldTurnProcessRows(timeline, turnId, turnLive, turnRunning);
    let turnImages = [];
    let turnImgTools = null;
    if (typeof chatImageURL === 'function' && nonMsg.length) {
      const imgCtxKey = `${this.identity?.session || ''}\0${this.hostHome()}\0${this.p.hostID}\0${this.p.id}`;
      const prevDeps = parent._turnImgDeps;
      let cached = null;
      if (prevDeps && parent._turnImgCtx === imgCtxKey && prevDeps.length === nonMsg.length) {
        let sameDeps = true;
        for (let i = 0; i < nonMsg.length; i++) {
          if (prevDeps[i] !== nonMsg[i]) { sameDeps = false; break; }
        }
        if (sameDeps) cached = parent._turnImgResult;
      }
      if (cached) {
        turnImages = cached;
        turnImgTools = parent._turnImgTools || null;
      } else {
        turnImgTools = new Set();
        turnImages = this.collectTurnImages(nonMsg, turnImgTools);
        parent._turnImgDeps = nonMsg;
        parent._turnImgCtx = imgCtxKey;
        parent._turnImgResult = turnImages;
        parent._turnImgTools = turnImgTools;
      }
    } else if (parent._turnImgDeps) {
      parent._turnImgDeps = null;
      parent._turnImgResult = null;
      parent._turnImgTools = null;
    }
    const displayRows = turnImages.length ? [...foldedRows] : foldedRows;
    if (turnImages.length) {
      const rowHasTurnImage = (row) => {
        if (!row || !turnImgTools?.size) return false;
        if (row.kind === 'process') {
          for (const child of row.children || []) {
            if (child?.kind === 'reads') {
              if ((child.children || []).some((sub) => turnImgTools.has(sub))) return true;
            } else if (turnImgTools.has(child)) {
              return true;
            }
          }
          return false;
        }
        if (row.kind === 'reads') return (row.children || []).some((sub) => turnImgTools.has(sub));
        return turnImgTools.has(row);
      };
      let lastImageRowIdx = -1;
      let lastMsgIdx = -1;
      for (let i = displayRows.length - 1; i >= 0; i--) {
        if (lastMsgIdx < 0 && isVisibleTurnMessage(displayRows[i])) lastMsgIdx = i;
        if (lastImageRowIdx < 0 && rowHasTurnImage(displayRows[i])) lastImageRowIdx = i;
        if (lastMsgIdx >= 0 && lastImageRowIdx >= 0) break;
      }
      const at = lastMsgIdx > lastImageRowIdx ? lastMsgIdx : displayRows.length;
      const keySet = new Set(turnImages.map((e) => e.key));
      let preservedTurnImagesId = '';
      for (const existing of parent?.children || []) {
        if (existing?.dataset?.id?.startsWith('turn-images:') && Array.isArray(existing._turnImagesKeys)
          && existing._turnImagesKeys.some((k) => keySet.has(k))) {
          preservedTurnImagesId = existing.dataset.id;
          break;
        }
      }
      displayRows.splice(at, 0, {
        id: preservedTurnImagesId || `turn-images:${children[0]?.id || 'turn'}`,
        kind: 'turn-images',
        images: turnImages,
        key: turnImages.map((e) => e.key).join('\0'),
      });
    }
    if (calls.length) displayRows.push({ id: `delegations:${turnId}`, kind: 'delegations', children: calls });
    if (changes) displayRows.push({ id: `turn-changes:${turnId}`, kind: 'turn-changes', changes });
    const lastAssistantRow = turnLive && turnRunning === true
      ? displayRows.findLast((r) => isVisibleTurnMessage(r) && r.role !== 'user' && !isUserNotice(r))
      : null;
    this.reparentTurnNodes(parent, displayRows);
    this.syncNodes(parent, displayRows, (it, previous) => {
      if (it.kind === 'turn-changes') {
        const button = h('button.chat-changes', {
          type: 'button', 'aria-haspopup': 'dialog',
          onclick: async () => {
            const context = this.sessionContext();
            try {
              const { openTurnChanges } = await import('./change-view.js');
              if (!button.isConnected || !this.sameSession(context)) return;
              const hostID = this.p.hostID, ws = this.p.ws, ctx = this.p.ctx, terminal = this.p.id;
              openTurnChanges(button._changes, {
                hostID, ws, ctx, terminal,
                valid: () => !this.disposed && !this.p.released && (this.p.floating || (hostID === activeHostID() && ws === app.wsId && ctx === app.ui.ctx)),
              });
            } catch (error) { toast(error.message, 'err'); }
          },
        }, icon('file'), h('span.chat-changes-label'), h('span.change-counts'), icon('chevron'));
        return h('div.chat-turn-footer', button);
      }
      if (it.kind === 'delegations') return this.delegations.makeSlot();
      if (it.kind === 'process') return this.makeProcessNode();
      if (it.kind === 'turn-images') {
        const { gallery, indexOf } = this.buildImageGallery(it.images);
        const strip = bindChatImageStrip(h('div.chat-turn-images', { role: 'group', 'aria-label': '本轮查看的图片' },
          ...it.images.map((e) => this.makeImageTile(e, { className: 'chat-image-thumb chat-turn-image', compact: true, gallery, index: indexOf.get(e) ?? 0 }))));
        strip._turnImagesKey = it.key;
        strip._turnImagesKeys = it.images.map((e) => e.key);
        return strip;
      }
      const streamingMsg = Boolean(lastAssistantRow && it === lastAssistantRow);
      return this.itemNode(it, previous, turnLive, streamingMsg);
    }, (node, it) => {
      if (it.kind === 'turn-changes') {
        node = node.querySelector('.chat-changes');
        const { counts, files, partial } = it.changes;
        const previous = node._changes;
        node._changes = it.changes;
        if (!previous || previous.files.length !== files.length || previous.partial !== partial) {
          node.querySelector('.chat-changes-label').textContent = `${partial ? '这段记录中修改' : '共修改'} ${files.length} 个文件`;
          node.title = partial ? '查看已加载记录中的文件改动' : '查看本轮编辑记录';
        }
        if (previous?.counts?.added !== counts?.added || previous?.counts?.removed !== counts?.removed) {
          node.querySelector('.change-counts').replaceChildren(...(counts ? [
            h('span.added', `+${counts.added}`), h('span.removed', `−${counts.removed}`),
          ] : []));
        }
        return true;
      }
      if (it.kind === 'delegations') return this.delegations.updateGroup(node.group || node, it.children);
      if (it.kind === 'process') return this.updateProcessNode(node, it);
      if (it.kind === 'turn-images') {
        if (node._turnImagesKey === it.key) return true;
        node._turnImagesKey = it.key;
        node._turnImagesKeys = it.images.map((e) => e.key);
        const { gallery, indexOf } = this.buildImageGallery(it.images);
        node.replaceChildren(...it.images.map((e) => this.makeImageTile(e, { className: 'chat-image-thumb chat-turn-image', compact: true, gallery, index: indexOf.get(e) ?? 0 })));
        return true;
      }
      if (it.type === 'message' || isUserNotice(it)) {
        const streamingMsg = Boolean(lastAssistantRow && it === lastAssistantRow);
        return this.updateMessageNode(node, it, turnLive, streamingMsg);
      }
      return false;
    }, true);
    if (turnLive) this.settleStreamingTurnMessages?.(parent, lastAssistantRow);
  }
  reparentTurnNodes(parent, displayRows) {
    const topById = new Map();
    const procNodes = new Map();
    const existingProcs = [];
    const curKids = parent.children || [];
    for (let i = 0; i < curKids.length; i++) {
      const el = curKids[i];
      const id = el.dataset?.id;
      if (id) topById.set(id, el);
      if (el._procBody) {
        if (id) procNodes.set(id, el);
        existingProcs.push(el);
      }
    }
    if (!topById.size && !existingProcs.length) return;
    const wantedTopIds = new Set();
    const wantedProcByChild = new Map();
    const wantedProcs = [];
    const wantedProcIds = new Set();
    for (let i = 0; i < displayRows.length; i++) {
      const r = displayRows[i];
      if (r.kind === 'process') {
        wantedProcs.push(r);
        wantedProcIds.add(r.id);
        for (let j = 0; j < r.children.length; j++) {
          const child = r.children[j];
          wantedProcByChild.set(child.id, r.id);
          if (child.kind === 'reads' && Array.isArray(child.children)) {
            for (let k = 0; k < child.children.length; k++) {
              if (child.children[k]?.id) wantedProcByChild.set(child.children[k].id, r.id);
            }
          }
        }
      } else {
        wantedTopIds.add(r.id);
      }
    }
    const survivingProcTargets = (oldProc) => {
      const targets = new Set();
      const bodyKids = oldProc._procBody?.children || [];
      for (let j = 0; j < bodyKids.length; j++) {
        const el = bodyKids[j];
        const cid = el.dataset?.id;
        if (cid && wantedProcByChild.has(cid)) targets.add(wantedProcByChild.get(cid));
        if (el.chatItem?.kind === 'reads' && Array.isArray(el.chatItem.children)) {
          for (const sub of el.chatItem.children) {
            if (sub?.id && wantedProcByChild.has(sub.id)) targets.add(wantedProcByChild.get(sub.id));
          }
        } else if (el.dataset?.tool === 'reads') {
          for (const sub of el.querySelector?.('.chat-read-run')?.children || []) {
            const sid = sub?.dataset?.id;
            if (sid && wantedProcByChild.has(sid)) targets.add(wantedProcByChild.get(sid));
          }
        }
      }
      return targets;
    };
    for (let i = 0; i < existingProcs.length; i++) {
      const oldProc = existingProcs[i];
      const oldId = oldProc.dataset?.id;
      if (!oldId) continue;
      if (wantedProcIds.has(oldId)) continue;
      const targets = survivingProcTargets(oldProc);
      if (targets.size === 1) {
        const [targetProcId] = targets;
        if (!procNodes.has(targetProcId)) {
          if (procNodes.get(oldId) === oldProc) procNodes.delete(oldId);
          if (topById.get(oldId) === oldProc) topById.delete(oldId);
          oldProc.dataset.id = targetProcId;
          procNodes.set(targetProcId, oldProc);
          topById.set(targetProcId, oldProc);
          continue;
        }
      }
      if (procNodes.get(oldId) === oldProc) procNodes.delete(oldId);
      if (topById.get(oldId) === oldProc) topById.delete(oldId);
      oldProc.remove?.();
    }
    const ensureProcNode = (procId, inheritOpenFrom = null) => {
      let proc = procNodes.get(procId);
      if (!proc) {
        proc = this.makeProcessNode();
        proc.dataset.id = procId;
        if (inheritOpenFrom?.open) {
          this.programmaticToggle?.set(proc, true);
          proc.open = true;
        }
        parent.append(proc);
        procNodes.set(procId, proc);
      } else if (inheritOpenFrom?.open && !proc.open) {
        this.programmaticToggle?.set(proc, true);
        proc.open = true;
      }
      return proc;
    };
    for (let i = 0; i < existingProcs.length; i++) {
      const oldProc = existingProcs[i];
      const oldId = oldProc.dataset?.id;
      const body = oldProc._procBody;
      const bodyKids = [...(body?.children || [])];
      for (let j = 0; j < bodyKids.length; j++) {
        const el = bodyKids[j];
        const id = el.dataset?.id;
        if (!id) continue;
        if (wantedTopIds.has(id) && !topById.has(id)) {
          moveNodeTo(parent, el);
          topById.set(id, el);
        } else {
          const targetProcId = wantedProcByChild.get(id);
          if (targetProcId && targetProcId !== oldId) {
            const targetProc = ensureProcNode(targetProcId, oldProc);
            moveNodeTo(targetProc._procBody, el);
          }
        }
      }
    }
    for (let i = 0; i < wantedProcs.length; i++) {
      const r = wantedProcs[i];
      for (let j = 0; j < r.children.length; j++) {
        const id = r.children[j].id;
        const el = topById.get(id);
        if (!el || el._procBody) continue;
        const targetProc = ensureProcNode(r.id);
        moveNodeTo(targetProc._procBody, el);
        topById.delete(id);
      }
    }
  }
  makeProcessNode() {
    const dot = h('span.chat-process-dot', { 'aria-hidden': 'true' });
    const label = h('span.chat-process-label');
    const activity = h('span.chat-process-summary');
    const elapsed = h('span.chat-process-elapsed');
    const failure = h('span.chat-process-failure');
    const procBody = h('div.chat-process-body');
    const proc = h('details.chat-process',
      h('summary', { tabindex: '0' }, dot, h('span.chat-process-icon', icon('layers')), activity, label, elapsed, failure, icon('chevron')),
      procBody);
    proc._procSummary = activity;
    proc._procLabel = label;
    proc._procElapsed = elapsed;
    proc._procFailure = failure;
    proc._procBody = procBody;
    proc.addEventListener?.('toggle', (e) => {
      const programmatic = !!(this._revealingDisclosures || (e && this._suppressedProgrammaticToggle === e));
      if (e && this._suppressedProgrammaticToggle === e) this._suppressedProgrammaticToggle = null;
      this.revealProcessReads(proc, { programmatic });
    });
    return proc;
  }
  revealProcessReads(proc, { programmatic = false } = {}) {
    if (!proc.open) return;
    for (const child of proc._procBody?.children || []) {
      if (child.dataset?.tool !== 'reads' || child.chatProcessOpened) continue;
      child.chatProcessOpened = true;
      const wasOpen = !!child.open;
      if (programmatic) {
        if (!wasOpen) this.programmaticToggle?.set(child, true);
        child.open = true;
        const prev = this._revealingDisclosures;
        this._revealingDisclosures = true;
        try { dispatchDisclosureToggle(child); }
        finally { this._revealingDisclosures = prev; }
      } else {
        child.open = true;
        try { dispatchDisclosureToggle(child); }
        finally { if (!wasOpen) this.programmaticToggle?.set(child, true); }
      }
    }
  }
  updateProcessNode(node, it) {
    const procBody = node._procBody || node.querySelector?.('.chat-process-body');
    if (!procBody) return false;
    const state = processState(it.children);
    if (node._procSummary.title !== state.summary) node._procSummary.title = state.summary;
    node._procToolRunning = state.running;
    node._procLive = !!it.live;
    node._procIsLast = !!it.isLast;
    node._procTurnRunning = it.running;
    node._procRunning = node._procLive && (node._procTurnRunning ?? node._procToolRunning);
    const label = node._procLabel || node.querySelector('.chat-process-label');
    const elapsedNode = node._procElapsed || node.querySelector('.chat-process-elapsed');
    const failure = node._procFailure || node.querySelector('.chat-process-failure');
    const updateLabel = () => {
      let elapsed = '';
      if (validProcessTime(it.startedAt)) {
        if (node._procRunning) {
          const value = chatElapsed(it.startedAt);
          if (value !== '计时中') elapsed = value;
        } else if (validProcessTime(it.endedAt)) {
          const start = Date.parse(it.startedAt), end = Date.parse(it.endedAt);
          if (end - start >= 1000) elapsed = chatElapsed(it.startedAt, end);
        }
      }
      const text = node._procRunning ? '进行中' : elapsed ? `已工作 ${elapsed}` : '工作过程';
      const elapsedText = node._procRunning ? elapsed : '';
      const summary = stepSummary(state, node._procRunning, elapsed);
      if (node._procSummary.textContent !== summary) node._procSummary.textContent = summary;
      if (label.textContent !== text) label.textContent = text;
      if (elapsedNode.textContent !== elapsedText) elapsedNode.textContent = elapsedText;
    };
    node._procTick = updateLabel;
    const syncRunning = () => {
      const next = !!node._procLive && (node._procTurnRunning ?? !!node._procToolRunning);
      const changed = node._procRunning !== next;
      node._procRunning = next;
      const runningStr = String(next);
      if (node.dataset.running !== runningStr) node.dataset.running = runningStr;
      if (changed) updateLabel();
    };
    node._procSetLive = (live) => {
      node._procLive = !!live;
      if (!live) node._procTurnRunning = false;
      syncRunning();
    };
    node._procSetTurnRunning = (turnRunning) => {
      node._procTurnRunning = turnRunning;
      syncRunning();
    };
    node._procSetLive(!!it.live);
    node._procSetTurnRunning(it.running);
    updateLabel();
    const failureText = state.failed > 1 ? `${state.failed} 项失败` : state.failed ? '失败' : '';
    if (failure.textContent !== failureText) failure.textContent = failureText;
    const failedStr = String(state.failed > 0);
    if (node.dataset.failed !== failedStr) node.dataset.failed = failedStr;
    this.syncNodes(procBody, it.children, (child, previous) => this.itemNode(child, previous), (childNode, child) => {
      if (child.type === 'message') {
        return this.updateMessageNode(childNode, child);
      }
      if (child.kind === 'reads' && typeof childNode.chatUpdateSummary === 'function') {
        childNode.chatUpdateSummary(child);
        if (childNode.chatFilled) {
          const run = childNode.querySelector('.chat-read-run');
          if (run) this.syncNodes(run, child.children, (c, prev) => this.itemNode(c, prev), null, true);
        }
        return true;
      }
      return false;
    }, true);
    this.revealProcessReads(node, { programmatic: true });
    return true;
  }
  settleStreamingTurnMessages(scope = this.list, exceptRow = null) {
    if (!scope?.querySelectorAll) return;
    for (const msg of scope.querySelectorAll('.chat-message')) {
      if (!msg._mdStreaming) continue;
      if (exceptRow && msg._chatRow === exceptRow) continue;
      msg._mdStreaming = false;
      if (msg._mdStreamingDirty && msg._chatRow) {
        this.updateMessageNode(msg, msg._chatRow, false, false);
      }
    }
  }
  updateMessageNode(node, rawIt, keepMdCache = false, streamingMsg = false) {
    const userNotice = isUserNotice(rawIt);
    if (!!node?._userNotice !== userNotice) return false;
    const it = chatMessageModel(rawIt);
    node._chatRow = rawIt;
    if (it.phase !== node.dataset.phase) {
      if (it.phase) node.dataset.phase = it.phase;
      else delete node.dataset.phase;
    }
    if (!(node?.dataset?.role === it.role && node._msgIdentity === this.identity && node._msgSource === this.source)) return false;
    if (userNotice) {
      const failed = String(!!it.failed);
      if (node.dataset.failed !== failed) node.dataset.failed = failed;
      if (node._noticeFailure) node._noticeFailure.hidden = !it.failed;
    }
    const prevCwd = node._msgCwd;
    const effectiveCwd = it.cwd || prevCwd || this.p?.info?.cwdNow || this.p?.info?.cwd || '';
    const wasStreamingDirty = !!node._mdStreamingDirty;
    const needStreamingSettle = !!(wasStreamingDirty && !streamingMsg);
    if ((node._msgRawPrompt ?? node._msgText) === it.text && prevCwd === effectiveCwd && this.sameTranscriptValue(node._msgRawImages, it.images) && !needStreamingSettle) {
      node._mdStreaming = streamingMsg;
      return true;
    }
    // A corrected prompt needs its attachment strip and fold state rebuilt.
    // Only assistant Markdown is incrementally patched below.
    if (it.role === 'user') return false;
    const body = node._msgBody || node.querySelector('.sv-text');
    if (!body) return false;
    node._msgText = it.text;
    node._msgCwd = effectiveCwd;
    node._msgRawImages = it.images;
    const inlinePaths = new Set();
    const gallery = node._msgGallery ||= [];
    gallery.length = 0;
    const cacheKey = `${effectiveCwd}\0${it.offset ?? ''}\0${this.source || ''}\0${this.hostHome()}\0${this.p.hostID}\0${this.p.ws}\0${this.p.ctx || ''}\0${this.p.id}`;
    const prevCache = node._mdCache;
    const curKids = body.childNodes;
    let canReuse = Array.isArray(prevCache) && prevCache.length > 0
      && node._mdCacheKey === cacheKey
      && prevCache.length === curKids.length
      && !body.querySelector?.('mark[data-chat-find]');
    if (canReuse) {
      for (let i = 0; i < prevCache.length; i++) {
        if (prevCache[i]?.node !== curKids[i]) { canReuse = false; break; }
      }
    }
    const nextCache = keepMdCache ? [] : null;
    const streamOut = streamingMsg ? { repaired: false, heldBackPath: false } : null;
    const rawText = it.text || '';
    const normText = rawText.includes('\r') ? rawText.replace(/\r\n?/g, '\n') : rawText;
    const freshBlocks = renderMarkdown(normText, this.assistantMarkdownOpts(it, inlinePaths, gallery, {
      cwd: effectiveCwd,
      reuse: canReuse ? prevCache : null,
      prevText: canReuse ? (node._mdPrevText || '') : '',
      streaming: streamingMsg,
      streamingOut: streamOut,
      ...(nextCache ? { cacheOut: nextCache } : {}),
    }));
    node._mdStreaming = streamingMsg;
    node._mdStreamingDirty = Boolean(streamingMsg && (streamOut?.repaired || streamOut?.heldBackPath));
    if (nextCache) {
      node._mdCache = nextCache;
      node._mdCacheKey = cacheKey;
      node._mdPrevText = normText;
    } else {
      node._mdCache = undefined;
      node._mdCacheKey = undefined;
      node._mdPrevText = undefined;
    }
    // Reuse unchanged leading block DOM nodes during streaming so text
    // selection on completed paragraphs and <pre> scroll positions survive.
    let prefix = 0;
    const limit = Math.min(curKids.length, freshBlocks.length);
    while (prefix < limit && curKids[prefix] === freshBlocks[prefix]) prefix++;
    if (!needStreamingSettle && !(wasStreamingDirty && !canReuse) && prevCwd === effectiveCwd && prefix < limit && typeof curKids[prefix]?.outerHTML === 'string') {
      while (prefix < limit) {
        const cur = curKids[prefix], fresh = freshBlocks[prefix];
        if (cur === fresh) { prefix++; continue; }
        if (canReuse && typeof prevCache[prefix]?.raw !== 'string') break;
        if (cur.tagName !== fresh.tagName) break;
        if (cur.outerHTML === fresh.outerHTML || (cur.outerHTML.includes(' data-copied="true"') && cur.outerHTML.replace(/ data-copied="true"/g, '') === fresh.outerHTML)) {
          if (nextCache && nextCache[prefix]) nextCache[prefix].node = cur;
          prefix++;
        } else break;
      }
    }
    if (prefix > 0) {
      while (body.childNodes.length > prefix) body.childNodes[body.childNodes.length - 1].remove();
      for (let i = prefix; i < freshBlocks.length; i++) body.append(freshBlocks[i]);
    } else {
      body.replaceChildren(...freshBlocks);
    }
    const inlineCount = gallery.length;
    const extra = this.assistantExtraImages(it, inlinePaths);
    const { indexOf } = this.buildImageGallery(extra, gallery);
    const imagesKey = extra.length ? `${inlineCount}\0${extra.map((e) => e.key).join('\0')}` : '';
    if (imagesKey !== (node._msgImagesKey || '')) {
      node._msgImagesKey = imagesKey;
      const prevBar = node._msgImagesBar ?? node.querySelector('.chat-message-images');
      if (extra.length) {
        const tiles = extra.map((e) => this.makeImageTile(e, { gallery, index: indexOf.get(e) ?? 0 }));
        if (prevBar) prevBar.replaceChildren(...tiles);
        else {
          const bar = bindChatImageStrip(h('div.chat-message-images', { role: 'group', 'aria-label': '消息中的图片' }, ...tiles));
          node._msgImagesBar = bar;
          const acts = node._msgActions || node.querySelector('.chat-message-actions');
          if (acts && typeof node.insertBefore === 'function') node.insertBefore(bar, acts);
          else node.append(bar);
        }
      } else if (prevBar) {
        prevBar.remove();
        node._msgImagesBar = null;
      }
    }
    return true;
  }
  syncNodes(parent, items, make, update, transcript = false, keyOf = null) {
    const existing = new Map();
    const stale = [];
    const curChildren = parent.children;
    for (let i = 0; i < curChildren.length; i++) {
      const child = curChildren[i];
      const prev = existing.get(child.dataset.id);
      if (prev) stale.push(prev);
      existing.set(child.dataset.id, child);
    }
    const ordered = [];
    let sameOrder = curChildren.length === items.length;
    for (let idx = 0; idx < items.length; idx++) {
      const it = items[idx];
      let node = existing.get(it.id);
      const container = transcript && !!update && Array.isArray(it.children);
      const containerSame = container && node?.chatItem?.changes === it.changes && node?.chatItem?.kind === it.kind && node?.chatItem?.children?.length === it.children.length && it.children.every((child, i) => child === node.chatItem.children[i])
        && (it.kind !== 'process' || node.chatItem.startedAt === it.startedAt && node.chatItem.endedAt === it.endedAt && node.chatItem.live === it.live && node.chatItem.running === it.running && node.chatItem.isLast === it.isLast);
      // Native rows are replaced, never mutated. Receipts remain mutable and
      // continue using the content comparison below.
      if (transcript && (node?.chatItem === it || containerSame)) {
        ordered.push(node);
        if (sameOrder && curChildren[idx] !== node) sameOrder = false;
        existing.delete(it.id);
        continue;
      }
      const content = transcript ? undefined : JSON.stringify(keyOf ? keyOf(it) : it);
      if (transcript ? (!container && node && this.sameTranscriptValue(node.chatItem, it)) : (node?.chatContent === content)) {
        if (transcript) node.chatItem = it;
        ordered.push(node);
        if (sameOrder && curChildren[idx] !== node) sameOrder = false;
        existing.delete(it.id);
        continue;
      }
      if (node && update && update(node, it) !== false) {
        if (transcript) node.chatItem = it; else node.chatContent = content;
        ordered.push(node);
        if (sameOrder && curChildren[idx] !== node) sameOrder = false;
        existing.delete(it.id);
        continue;
      }
      const fresh = make(it, node);
      fresh.dataset.id = it.id;
      if (transcript) fresh.chatItem = it; else fresh.chatContent = content;
      if (update) update(fresh, it);
      if (node && !fresh.chatRestoreFocus) {
        const open = [node, ...node.querySelectorAll('details')].map((el) => !!el.open);
        for (const [i, el] of [fresh, ...fresh.querySelectorAll('details')].entries()) if (open[i]) el.open = true;
      }
      if (transcript) {
        for (const el of [fresh, ...(fresh.querySelectorAll?.('details') || [])]) {
          if (el?.tagName === 'DETAILS' && el.open) this.programmaticToggle?.set(el, true);
        }
      }
      if (node) {
        if (node.expandPrompt) this.promptObserver.unobserve(node._msgBody);
        node.replaceWith(fresh);
        fresh.chatRestoreFocus?.();
        sameOrder = false;
      } else if (sameOrder && curChildren.length === idx) {
        parent.append(fresh);
      } else {
        if (typeof parent.insertBefore !== 'function') parent.append(fresh);
        sameOrder = false;
      }
      ordered.push(fresh);
      existing.delete(it.id);
    }
    if (stale.length || existing.size) {
      sameOrder = false;
      for (const el of stale) {
        if (el.expandPrompt) this.promptObserver.unobserve(el._msgBody);
        el.remove();
      }
      for (const el of existing.values()) {
        if (el.expandPrompt) this.promptObserver.unobserve(el._msgBody);
        el.remove();
      }
    }
    if (!sameOrder) {
      if (typeof parent.insertBefore === 'function') {
        for (let i = 0; i < ordered.length; i++) {
          const node = ordered[i];
          if (parent.children[i] !== node) parent.insertBefore(node, parent.children[i] || null);
        }
        while (parent.children.length > ordered.length) {
          parent.children[parent.children.length - 1].remove();
        }
      } else if (typeof parent.replaceChildren === 'function') {
        parent.replaceChildren(...ordered);
      } else if (Array.isArray(parent.children)) {
        parent.children.splice(0, parent.children.length, ...ordered);
      }
    }
  }
  sameTranscriptValue(a, b) {
    if (a === b) return true;
    if (!a || !b || typeof a !== 'object' || typeof b !== 'object') return false;
    if (Array.isArray(a)) {
      if (!Array.isArray(b) || a.length !== b.length) return false;
      for (let i = 0; i < a.length; i++) if (!this.sameTranscriptValue(a[i], b[i])) return false;
      return true;
    }
    if (Array.isArray(b)) return false;
    let countA = 0;
    for (const k in a) {
      if (!Object.hasOwn(a, k) || a[k] === undefined) continue;
      countA++;
      if (!Object.hasOwn(b, k) || !this.sameTranscriptValue(a[k], b[k])) return false;
    }
    let countB = 0;
    for (const k in b) {
      if (Object.hasOwn(b, k) && b[k] !== undefined) countB++;
    }
    return countA === countB;
  }
  // Observe the natural text height, not the clipped box. Reflow, font
  // changes and narrow splits can all change whether there is more to read.
  foldPrompt(article, content, body) {
    this.promptObserver ??= new ResizeObserver(entries => {
      if (this.disposed || typeof getComputedStyle !== 'function') return;
      const updates = [];
      for (const { target, contentRect } of entries) {
        if (!contentRect.width) continue;
        const btn = target.parentElement?.nextElementSibling;
        if (!btn) continue;
        const lh = parseFloat(getComputedStyle(target).lineHeight);
        if (!Number.isFinite(lh) || lh <= 0) continue;
        const hide = contentRect.height <= 12 * lh + 1;
        if (btn.hidden !== hide) updates.push([btn, hide]);
      }
      if (!updates.length) return;
      let anchor = null;
      let beforeTop = 0;
      if (!this.stuck && this.active && this.scroller?.isConnected && (this.scroller.clientHeight || 0) > 0
        && typeof this.scroller.getBoundingClientRect === 'function' && this.list) {
        const sr = this.scroller.getBoundingClientRect();
        if (sr && Number.isFinite(sr.top)) {
          for (const child of this.list.children || []) {
            if (typeof child.getBoundingClientRect !== 'function') continue;
            const cr = child.getBoundingClientRect();
            if (cr && cr.bottom > sr.top) {
              anchor = child;
              beforeTop = cr.top - sr.top;
              break;
            }
          }
        }
      }
      for (const [btn, hide] of updates) {
        btn.hidden = hide;
      }
      if (!this.active || !this.scroller?.isConnected || !((this.scroller.clientHeight || 0) > 0)) return;
      if (this.stuck && this.mode === 'latest') {
        const gap = (this.scroller.scrollHeight || 0) - (this.scroller.clientHeight || 0) - (this.scroller.scrollTop || 0);
        if (this.visible && !this.hasRecentUserScrollAwayIntent() && gap > 1) {
          this.bottom();
        } else if (!(typeof nearChatBottom === 'function' && !nearChatBottom(this.scroller))) {
          this.recordScrollGeom();
        }
        return;
      }
      if (anchor?.isConnected) {
        const sr = this.scroller.getBoundingClientRect();
        const ar = anchor.getBoundingClientRect();
        if (sr && ar && Number.isFinite(sr.top) && Number.isFinite(ar.top)) {
          const delta = (ar.top - sr.top) - beforeTop;
          if (Math.abs(delta) > 0.5) {
            this.scroller.scrollTop = Math.max(0, (this.scroller.scrollTop || 0) + delta);
          }
        }
      }
      this.recordScrollGeom();
    });
    const clip = h('div.chat-prompt-clip', body);
    const toggle = h('button.chat-prompt-more', { type: 'button', hidden: true }, '展开全文');
    const expand = (open) => {
      toggle.setAttribute('aria-expanded', String(open));
      toggle.textContent = open ? '收起全文' : '展开全文';
    };
    article.expandPrompt = () => expand(true);
    toggle.addEventListener('click', () => {
      this.markUserScrollIntent({ away: true });
      const open = toggle.getAttribute('aria-expanded') !== 'true';
      expand(open);
      if (!open) content.scrollIntoView({ block: 'nearest' });
      this.reconcileDisclosureToggle();
    });
    clip.addEventListener('focusin', article.expandPrompt);
    expand(false);
    content.append(clip, toggle);
    (this._pendingPromptFolds ||= []).push(body);
    this.promptObserver.observe(body);
  }
  syncPromptFolds() {
    const bodies = this._pendingPromptFolds;
    this._pendingPromptFolds = null;
    if (!bodies?.length || typeof getComputedStyle !== 'function' || !this.scroller?.isConnected || !((this.scroller.clientHeight || 0) > 0)) return;
    const updates = [];
    for (let i = 0; i < bodies.length; i++) {
      const body = bodies[i];
      if (!body?.isConnected || typeof body.getBoundingClientRect !== 'function') continue;
      const btn = body.parentElement?.nextElementSibling;
      if (!btn) continue;
      const rect = body.getBoundingClientRect();
      if (!rect || !(rect.width > 0)) continue;
      const lh = parseFloat(getComputedStyle(body).lineHeight);
      if (!Number.isFinite(lh) || lh <= 0) continue;
      const hide = rect.height <= 12 * lh + 1;
      if (btn.hidden !== hide) updates.push([btn, hide]);
    }
    for (let i = 0; i < updates.length; i++) {
      updates[i][0].hidden = updates[i][1];
    }
  }
  itemNode(rawIt, previous, keepMdCache = false, streamingMsg = false) {
    const userNotice = isUserNotice(rawIt);
    const it = chatMessageModel(rawIt);
    if (it.type === 'message') {
      const identity = this.identity, hostID = this.p.hostID, ws = this.p.ws;
      const speaker = it.role === 'user' ? '你' : this.agentLabel;
      const isUser = it.role === 'user';
      const effectiveCwd = it.cwd || this.p?.info?.cwdNow || this.p?.info?.cwd || '';
      let displayText = it.text || '';
      let copyRawText = it.text;
      let imageEntries = [], files = [];
      let mdOpts = {
        source: { hostID: this.p.hostID, ws: this.p.ws, ctx: this.p.ctx, terminal: this.p.id, cwd: effectiveCwd, home: this.hostHome() },
        openFile: openLocalPath,
        openLink: (url, ev) => this.openHttpLink(url, ev),
        linkHint: (url) => this.httpLinkHint(url),
        ...this.sourceLinkProbeOpts(),
      };
      const inlinePaths = new Set();
      const msgGallery = [];
      let mdCache = null;
      let mdPrevText = '';
      const streamOut = !isUser && streamingMsg ? { repaired: false, heldBackPath: false } : null;
      if (isUser) {
        const media = this.userBubbleMedia(it);
        imageEntries = media.entries;
        files = media.files;
        displayText = media.displayText;
        copyRawText = media.copyText;
      } else {
        mdCache = keepMdCache ? [] : null;
        mdPrevText = displayText.includes('\r') ? displayText.replace(/\r\n?/g, '\n') : displayText;
        mdOpts = this.assistantMarkdownOpts(it, inlinePaths, msgGallery, {
          streaming: streamingMsg,
          streamingOut: streamOut,
          ...(mdCache ? { cacheOut: mdCache } : {}),
        });
      }
      const body = h('div.sv-text', ...renderMarkdown(isUser ? displayText : mdPrevText, mdOpts));
      const noticeFailure = userNotice ? h('span.chat-user-notice-failure', { role: 'status', hidden: !it.failed }, '通知发送失败') : null;
      const inlineCount = msgGallery.length;
      if (!isUser) imageEntries = this.assistantExtraImages(it, inlinePaths);
      const { gallery, indexOf } = this.buildImageGallery(imageEntries, msgGallery);
      const content = h('div.chat-message-content', body, ...(noticeFailure ? [noticeFailure] : []));
      if (isUser && (imageEntries.length || files.length) && !displayText.trim()) content.hidden = true;
      const fileBar = files.length ? h('div.chat-message-files', { role: 'group', 'aria-label': '发送的文件' },
        ...files.map((path) => {
          const name = path.slice(path.lastIndexOf('/') + 1);
          return h('button.chat-message-file', {
            type: 'button', title: `${path}\n点击复制完整路径`, 'aria-label': `复制 ${name} 的完整路径`,
            onclick: () => copyText(path, '已复制文件路径'),
          }, icon('file'), h('span', name));
        })) : null;
      const imagesBar = imageEntries.length
        ? bindChatImageStrip(h('div.chat-message-images', { role: 'group', 'aria-label': isUser ? '发送的图片' : '消息中的图片' },
          ...imageEntries.map((e) => this.makeImageTile(e, { gallery, index: indexOf.get(e) ?? 0 }))))
        : null;
      const copyBtn = h('button.icon-btn.chat-copy', {
        type: 'button', title: '复制消息', 'aria-label': '复制消息',
        onclick: () => Promise.resolve(copyText(article._msgText ?? it.text, '已复制消息')).then((ok) => { if (ok !== false) flashCopyButton(copyBtn); }),
      }, icon('copy', 'copy-glyph'), icon('check', 'copied-glyph'));
      const quote = h('button.btn.sm.chat-quote', { type: 'button', title: '引用选中片段；未选中时引用整条消息', 'aria-label': '引用消息' }, icon('quote'));
      const actions = h('div.chat-message-actions', copyBtn, quote);
      const parts = isUser
        ? [imagesBar, fileBar, content, actions].filter(Boolean)
        : [content, ...(imagesBar ? [imagesBar] : []), actions];
      const article = h('article.sv-msg.chat-message', {
        dataset: { role: it.role, ...(it.phase ? { phase: it.phase } : {}), ...(userNotice ? { notice: 'user', failed: String(!!it.failed) } : {}), ...(it.offset !== undefined && it.offset !== null ? { offset: String(it.offset) } : {}) },
        'aria-label': isUser ? '你的消息' : userNotice ? `${speaker} 的通知` : `${speaker} 的消息`,
      }, ...parts);
      if (userNotice) {
        article.classList.add('chat-user-notice');
        article._userNotice = true;
        article._noticeFailure = noticeFailure;
      }
      if (isUser) article._msgRawPrompt = it.text;
      article._msgText = copyRawText;
      article._msgCwd = effectiveCwd;
      article._msgRawImages = it.images;
      article._msgIdentity = identity;
      article._msgSource = this.source;
      article._msgGallery = gallery;
      article._msgBody = body;
      if (isUser && (displayText.length > 160 || countNewlines(displayText) >= 10)) this.foldPrompt(article, content, body);
      article._msgActions = actions;
      article._msgImagesBar = imagesBar;
      if (!isUser) {
        article._mdStreaming = streamingMsg;
        article._mdStreamingDirty = Boolean(streamingMsg && (streamOut?.repaired || streamOut?.heldBackPath));
      }
      if (!isUser && mdCache) {
        article._mdCache = mdCache;
        article._mdCacheKey = `${effectiveCwd}\0${it.offset ?? ''}\0${this.source || ''}\0${this.hostHome()}\0${this.p.hostID}\0${this.p.ws}\0${this.p.ctx || ''}\0${this.p.id}`;
        article._mdPrevText = mdPrevText;
      }
      article._chatRow = rawIt;
      article._msgImagesKey = imageEntries.length ? `${inlineCount}\0${imageEntries.map((e) => e.key).join('\0')}` : '';
      article._chatIds = Array.isArray(it.mergedIds) && it.mergedIds.length ? it.mergedIds : [it.id];
      bindMessageQuote(quote, body, (selected) => {
        if (this.disposed || this.identity !== identity || this.p.hostID !== hostID || this.p.ws !== ws || activeHostID() !== hostID || !body.isConnected || !this.list.contains(body)) return;
        this.addMessageQuote(selected || (article._msgText ?? it.text), { speaker, selected: !!selected });
      });
      return article;
    }
    return chatToolNode(rawIt, this.p, previous, this.toolImageOpts());
  }
  eventNode(it, previous = null) {
    const name = it.name || 'event';
    const failed = !!it.failed;
    const dataset = { event: name, failed: String(failed) };
    const chatIds = Array.isArray(it.mergedIds) && it.mergedIds.length ? it.mergedIds : [it.id];
    if (name === 'persona_relay') {
      const node = renderPersonaRelay(it.text, dataset);
      node._chatIds = chatIds;
      return node;
    }
    if (name === 'compact') {
      const label = it.text || '已压缩上下文';
      const summaryText = typeof it.summary === 'string' ? it.summary.trim() : '';
      let summaryBtn = null;
      let summaryBox = null;
      if (summaryText) {
        const wasOpen = previous?.querySelector?.('.chat-event-summary-toggle')?.getAttribute?.('aria-expanded') === 'true';
        summaryBox = h('div.chat-event-summary', { hidden: !wasOpen },
          h('div.chat-event-summary-title', '压缩摘要'),
          h('div.chat-event-summary-body', summaryText));
        summaryBtn = h('button.chat-event-summary-toggle', {
          type: 'button',
          'aria-expanded': String(wasOpen),
          onclick: () => {
            const open = summaryBox.hidden;
            summaryBox.hidden = !open;
            summaryBtn.setAttribute('aria-expanded', String(open));
            summaryBtn.textContent = open ? '收起摘要 ▾' : '查看摘要 ▸';
          },
        }, wasOpen ? '收起摘要 ▾' : '查看摘要 ▸');
      }
      const center = h('span.chat-event-compact-center',
        icon('compress', 'chat-event-compact-ico'),
        h('span.chat-event-compact-label', label),
        summaryBtn);
      const row = h('div.chat-event-compact-row',
        h('span.chat-event-line', { 'aria-hidden': 'true' }),
        center,
        h('span.chat-event-line', { 'aria-hidden': 'true' }));
      const node = h('div.chat-event.chat-event-compact', {
        role: summaryText ? 'group' : 'separator',
        'aria-label': label,
        dataset,
      }, row, summaryBox);
      node._chatIds = chatIds;
      return node;
    }
    const cmd = it.command || '';
    const body = String(it.text || '').trim();
    const isLong = body.includes('\n') || body.length > 120;
    if (isLong) {
      const firstLine = body.split('\n')[0].slice(0, 120);
      const summaryParts = [
        icon('chevron', 'chat-event-chevron'),
        cmd ? h('code.chat-event-cmd', cmd) : null,
        h('span.chat-event-preview', firstLine || '命令输出'),
        failed ? h('span.chat-event-badge', '报错') : null,
      ].filter(Boolean);
      const det = h('details.chat-event-details',
        h('summary', { tabindex: '0' }, ...summaryParts),
        h('pre.chat-event-output', body));
      const node = h('div.chat-event', { dataset, 'aria-label': cmd ? `命令 ${cmd}` : '命令输出' }, det);
      node._chatIds = chatIds;
      return node;
    }
    const pillParts = [
      cmd ? h('code.chat-event-cmd', cmd) : null,
      body ? h('span.chat-event-text', body) : (cmd ? h('span.chat-event-text', '已执行') : null),
      failed ? h('span.chat-event-badge', '报错') : null,
    ].filter(Boolean);
    const node = h('div.chat-event', { dataset, 'aria-label': [cmd, body].filter(Boolean).join(' ') || '系统事件' },
      h('span.chat-event-pill', ...pillParts));
    node._chatIds = chatIds;
    return node;
  }
  openChatImage(file, opts) {
    if (typeof viewImage === 'function') viewImage(file, opts).catch?.(() => {});
  }
  chatImageFile(entry) {
    return {
      hostID: this.p.hostID,
      url: entry.url,
      leafUrl: entry.leafUrl,
      name: entry.name,
      path: entry.path || undefined,
      ctx: this.p.ctx,
      terminal: this.p.id,
    };
  }
  buildImageGallery(entries, gallery = []) {
    const indexOf = new Map();
    for (const entry of entries || []) {
      if (!entry || entry.failed || !entry.url) continue;
      indexOf.set(entry, gallery.length);
      gallery.push(this.chatImageFile(entry));
    }
    return { gallery, indexOf };
  }
  buildChatImageEntry(spec) {
    if (typeof chatImageURL !== 'function' || !this.p?.id || !spec) return null;
    const params = {
      hostID: this.p.hostID,
      terminal: this.p.id,
      session: this.identity?.session || '',
      offset: spec.offset,
      ...(spec.path ? { path: spec.path } : { item: spec.item, index: spec.index }),
    };
    try {
      const url = chatImageURL(params, { leaf: false });
      let leafUrl;
      try { leafUrl = chatImageURL(params, { leaf: true }); } catch { leafUrl = undefined; }
      return { ...spec, url, leafUrl, failed: false };
    } catch {
      return { ...spec, url: '', leafUrl: undefined, failed: true };
    }
  }
  makeImageTile(entry, { className = 'chat-image-thumb', compact = false, gallery = null, index = 0 } = {}) {
    if (!entry || entry.failed || !entry.url) {
      return h(`div.${className.replace(/\s+/g, '.')}.chat-image-failed`, {
        role: 'img',
        'aria-label': '图片无法读取或已过期',
        title: '图片无法读取或已过期',
      }, h('span.chat-image-failed-icon', icon('image')));
    }
    const img = h('img', {
      src: typeof mediaURL === 'function' ? mediaURL(entry.url) : entry.url,
      alt: entry.name || '图片',
      loading: 'lazy',
      decoding: 'async',
      ...(!compact && entry.width > 0 && entry.height > 0 ? { width: String(entry.width), height: String(entry.height) } : {}),
    });
    const file = this.chatImageFile(entry);
    const btn = h(`button.${className.replace(/\s+/g, '.')}`, {
      type: 'button',
      title: entry.name || entry.path || '查看图片',
      'aria-label': `查看图片 ${entry.name || ''}`.trim(),
      onclick: () => {
        if (Array.isArray(gallery) && gallery.length > 0) this.openChatImage(file, { images: gallery, index });
        else this.openChatImage(file);
      },
    }, img);
    const settle = () => this.scheduleImageSettle(btn);
    const onFail = () => {
      btn.classList.add('chat-image-failed');
      btn.title = '图片无法读取或已过期';
      btn.setAttribute('aria-label', '图片无法读取或已过期');
      btn.replaceChildren(h('span.chat-image-failed-icon', icon('image')));
      settle();
    };
    if (typeof retryImageWithMediaKey === 'function') retryImageWithMediaKey(img, entry.url, onFail, settle);
    else img.addEventListener('error', onFail, { once: true });
    return btn;
  }
  hostHome() {
    return typeof activeHostID === 'function' && this.p.hostID === activeHostID() && typeof app !== 'undefined' ? (app.home || '') : '';
  }
  resolveChatFilePath(it, path) {
    const home = this.hostHome();
    if (typeof resolveToolFile === 'function') return resolveToolFile(it, path, home);
    if (typeof path !== 'string' || !path) return { path: String(path ?? ''), open: false };
    if (path.startsWith('~/')) {
      if (home && home.startsWith('/')) {
        const joined = `${home.replace(/\/+$/, '')}${path.slice(1)}`;
        const resolved = typeof resolveTermPath === 'function' ? resolveTermPath(joined, it?.cwd || '', home) : joined;
        return resolved ? { path: resolved, open: true } : { path, open: false };
      }
      return { path, open: false };
    }
    return { path, open: path.startsWith('/') };
  }
  userBubbleMedia(it) {
    const raw = it.text || '';
    const unwrapped = typeof unwrapPastedContent === 'function' ? unwrapPastedContent(raw) : raw;
    const hasNativeImages = Array.isArray(it.images) && it.images.length > 0;
    const cleaned = hasNativeImages && typeof stripNativeImagePlaceholders === 'function'
      ? stripNativeImagePlaceholders(unwrapped)
      : unwrapped;
    const cwd = it.cwd || '';
    const home = this.hostHome();
    const extracted = typeof extractChatImagePaths === 'function'
      ? extractChatImagePaths(cleaned, cwd, home)
      : { paths: [], displayText: cleaned };
    const entries = [];
    const seen = new Set();
    const push = (spec) => {
      if (!spec || seen.has(spec.key)) return;
      const entry = this.buildChatImageEntry(spec);
      if (!entry) return;
      seen.add(spec.key);
      entries.push(entry);
    };
    let embeddedNativeCount = 0;
    if (hasNativeImages) {
      for (const img of it.images) {
        const offset = Number.isInteger(img.offset) ? img.offset : it.offset;
        if (!Number.isInteger(offset) || offset < 0) continue;
        if (img.path) {
          const target = this.resolveChatFilePath({ cwd }, img.path);
          if (!target.open) continue;
          push({ key: `path:${target.path}`, offset, path: target.path, width: img.width, height: img.height, type: img.type, name: target.path.split('/').pop() });
        } else {
          const item = img.itemId || it.id;
          const index = Number.isInteger(img.index) ? img.index : 0;
          if (!item) continue;
          embeddedNativeCount++;
          push({ key: `item:${item}:${index}`, offset, item, index, width: img.width, height: img.height, type: img.type, name: `图片 #${index + 1}` });
        }
      }
    }
    if (Number.isInteger(it.offset) && it.offset >= 0) {
      // When Persona / paste-with-fallback embeds native base64 blocks AND also
      // emits `<attached_images>` for the same attached images, skip the duplicate
      // attachment paths while keeping any extra attachments or prose image refs.
      const skipAttached = embeddedNativeCount > 0 && Array.isArray(extracted.attachedPaths) && extracted.attachedPaths.length > 0
        ? new Set(extracted.attachedPaths.slice(0, embeddedNativeCount))
        : null;
      for (const p of extracted.paths) {
        if (skipAttached?.has(p)) continue;
        push({ key: `path:${p}`, offset: it.offset, path: p, name: p.split('/').pop() });
      }
    }
    const files = extracted.files || [];
    return { entries, files, displayText: entries.length || files.length ? extracted.displayText : cleaned, copyText: cleaned };
  }
  openHttpLink(url, ev) {
    const origin = typeof document !== 'undefined' ? document.activeElement : null;
    const fromTranscript = !!(origin && origin !== this.input && this.el?.contains?.(origin));
    const focusBack = () => {
      if (this.disposed) return false;
      if (!this.active) { this.p?.focus?.(); return true; }
      if (fromTranscript && origin.isConnected && !origin.disabled) return false;
      if (this.input?.isConnected && !this.input.disabled) {
        this.input.focus({ preventScroll: true });
        if (typeof document === 'undefined' || document.activeElement === this.input) return true;
      }
      if (this.scroller?.isConnected) {
        this.scroller.focus({ preventScroll: true });
        if (typeof document === 'undefined' || document.activeElement === this.scroller) return true;
      }
      return false;
    };
    if (typeof this.p?.activateHttpLink === 'function') {
      return this.p.activateHttpLink(url, ev, { focusTerminal: focusBack });
    }
    if (typeof handleTerminalLink === 'function') {
      return handleTerminalLink(url, ev, {
        native: typeof inNativeShell === 'function' ? inNativeShell() : false,
        mac: typeof isMac === 'boolean' ? isMac : false,
        swap: !!app?.settings?.browserLinkSwap,
        ctx: this.p?.ctx,
        key: this.p?.key,
        hostID: this.p?.hostID,
        remoteHost: typeof this.p?.remoteHost === 'function' ? this.p.remoteHost() : '',
        focusTerminal: focusBack,
      });
    }
    return undefined;
  }
  httpLinkHint(url) {
    if (typeof this.p?.urlHint === 'function') return this.p.urlHint(url);
    if (typeof terminalLinkHint === 'function') {
      return terminalLinkHint({
        native: typeof inNativeShell === 'function' ? inNativeShell() : false,
        mac: typeof isMac === 'boolean' ? isMac : false,
        swap: !!app?.settings?.browserLinkSwap,
      });
    }
    return '';
  }
  ensureSourceProber() {
    if (this.sourceProber || typeof createSourceLinkProber !== 'function') return this.sourceProber || null;
    this.sourceProber = createSourceLinkProber({
      hostID: () => this.p?.hostID,
      container: () => this.list,
      root: () => this.scroller,
      extraContains: (el) => !!(this.delegations?.dock?.contains?.(el) || this.cards?.contains?.(el)),
      aroundMutate: (mutate) => {
        const s = this.scroller;
        const canAnchor = !this.disposed && this.active && this.visible && s?.isConnected && (s.clientHeight || 0) > 0 && !this.hasRecentUserScrollIntent();
        if (!canAnchor) { mutate(); return; }
        const prevH = s.scrollHeight;
        if (!this.stuck) {
          const saved = this.captureScrollState({ reading: true });
          mutate();
          if (saved && s.scrollHeight !== prevH) this.restoreScrollState(saved);
        } else {
          mutate();
          if (this.mode === 'latest' && !this.hasRecentUserScrollAwayIntent() && s.scrollHeight !== prevH) this.bottom();
        }
      },
    });
    return this.sourceProber;
  }
  sourceLinkProbeOpts() {
    return this.ensureSourceProber()?.opts() || {};
  }
  markdownBaseOpts(cwd = '') {
    const effectiveCwd = cwd || this.p?.info?.cwdNow || this.p?.info?.cwd || '';
    const source = { hostID: this.p.hostID, ws: this.p.ws, ctx: this.p.ctx, terminal: this.p.id, cwd: effectiveCwd, home: this.hostHome() };
    return {
      source,
      openFile: openLocalPath,
      openLink: (url, ev) => this.openHttpLink(url, ev),
      linkHint: (url) => this.httpLinkHint(url),
      ...this.sourceLinkProbeOpts(),
    };
  }
  assistantMarkdownOpts(it, inlinePaths, gallery = null, memo = null) {
    const cwd = memo?.cwd || it.cwd || this.p?.info?.cwdNow || this.p?.info?.cwd || '';
    const home = this.hostHome();
    const opts = this.markdownBaseOpts(cwd);
    let activeBlockPaths = null;
    if (memo) {
      if (memo.streaming) {
        opts.streaming = true;
        if (memo.streamingOut) opts.streamingOut = memo.streamingOut;
      }
      if (memo.reuse) {
        opts.reuse = memo.reuse;
        if (typeof memo.prevText === 'string') opts.prevText = memo.prevText;
      }
      if (memo.cacheOut) opts.cacheOut = memo.cacheOut;
      if (inlinePaths) {
        opts.onReplayPaths = (paths) => { for (const p of paths) inlinePaths.add(p); };
        opts._setBlockPaths = (arr) => { activeBlockPaths = arr; };
      }
    }
    if (Number.isInteger(it.offset) && it.offset >= 0 && typeof chatImageURL === 'function') {
      if (Array.isArray(gallery)) opts.gallery = gallery;
      opts.imageURL = (src, alt) => {
        const abs = resolveLocalImagePath(src, cwd, home);
        if (!abs) return null;
        inlinePaths?.add(abs);
        if (activeBlockPaths) activeBlockPaths.push(abs);
        const entry = this.buildChatImageEntry({ offset: it.offset, path: abs, name: alt || abs.split('/').pop() });
        if (!entry?.url) return null;
        return {
          url: entry.url, leafUrl: entry.leafUrl, name: entry.name, path: entry.path,
          ...(entry.width > 0 && entry.height > 0 ? { width: entry.width, height: entry.height } : {}),
          hostID: this.p.hostID, ctx: this.p.ctx, terminal: this.p.id,
        };
      };
      opts.openImage = (file, viewOpts) => this.openChatImage(file, viewOpts);
      opts.onImageSettle = (el) => this.scheduleImageSettle(el);
    }
    return opts;
  }
  assistantExtraImages(it, inlinePaths = null) {
    if (!Array.isArray(it?.images) || !it.images.length) return [];
    const entries = [];
    const seen = new Set();
    const push = (spec) => {
      if (!spec || seen.has(spec.key)) return;
      const entry = this.buildChatImageEntry(spec);
      if (!entry) return;
      seen.add(spec.key);
      entries.push(entry);
    };
    const cwd = it.cwd || '';
    for (const img of it.images) {
      const offset = Number.isInteger(img.offset) ? img.offset : it.offset;
      if (!Number.isInteger(offset) || offset < 0) continue;
      if (img.path) {
        const target = this.resolveChatFilePath({ cwd }, img.path);
        if (!target.open || inlinePaths?.has(target.path)) continue;
        push({ key: `path:${target.path}`, offset, path: target.path, width: img.width, height: img.height, type: img.type, name: target.path.split('/').pop() });
      } else {
        const item = img.itemId || it.id;
        const index = Number.isInteger(img.index) ? img.index : 0;
        if (!item) continue;
        push({ key: `item:${item}:${index}`, offset, item, index, width: img.width, height: img.height, type: img.type, name: `图片 #${index + 1}` });
      }
    }
    return entries;
  }
  toolImageOpts() {
    const session = this.identity?.session || '';
    const home = this.hostHome();
    const key = `${session}\0${home}`;
    if (this._toolImageOptsKey === key && this._toolImageOpts) return this._toolImageOpts;
    this._toolImageOptsKey = key;
    return this._toolImageOpts = {
      session,
      home,
      imageURL: (spec) => this.buildChatImageEntry(spec),
      openImage: (file, viewOpts) => this.openChatImage(file, viewOpts),
      markdownOpts: (cwd) => this.markdownBaseOpts(cwd),
    };
  }
  collectTurnImages(children, sourceTools = null) {
    if (typeof chatImageURL !== 'function' || !Array.isArray(children)) return [];
    const entries = [];
    const seen = new Set();
    let currentTool = null;
    const push = (spec) => {
      if (!spec) return;
      if (seen.has(spec.key)) {
        if (sourceTools && currentTool) sourceTools.add(currentTool);
        return;
      }
      const entry = this.buildChatImageEntry(spec);
      if (!entry) return;
      seen.add(spec.key);
      if (sourceTools && currentTool) sourceTools.add(currentTool);
      entries.push(entry);
    };
    const tools = [];
    for (const child of children) {
      if (child?.kind === 'reads' && Array.isArray(child.children)) tools.push(...child.children);
      else if (child?.type === 'tool') tools.push(child);
    }
    for (const t of tools) {
      currentTool = t;
      if (Array.isArray(t.images) && t.images.length) {
        for (const img of t.images) {
          const offset = Number.isInteger(img.offset) ? img.offset : t.offset;
          if (!Number.isInteger(offset) || offset < 0) continue;
          if (img.path) {
            const target = this.resolveChatFilePath(t, img.path);
            if (!target.open) continue;
            push({ key: `path:${target.path}`, offset, path: target.path, width: img.width, height: img.height, type: img.type, name: target.path.split('/').pop() });
          } else {
            const item = img.itemId || t.id;
            const index = Number.isInteger(img.index) ? img.index : 0;
            if (!item) continue;
            push({ key: `item:${item}:${index}`, offset, item, index, width: img.width, height: img.height, type: img.type, name: `图片 #${index + 1}` });
          }
        }
      } else if (t.imagePath && t.done && !t.failed) {
        const offset = Number.isInteger(t.imageOffset) ? t.imageOffset : t.offset;
        const target = this.resolveChatFilePath(t, t.imagePath);
        if (target.open && Number.isInteger(offset) && offset >= 0) {
          push({ key: `path:${target.path}`, offset, path: target.path, name: target.path.split('/').pop() });
        }
      }
    }
    return entries;
  }
  addMessageQuote(raw, source) {
    if ((!this.identity && !this.unboundWritable) || this.waiting || this.input.disabled) { this.notice.textContent = '正在等待会话身份，请稍后引用'; return; }
    if (this.attachments.filter((a) => a.kind === 'message').length >= MAX_CODE_CONTEXTS) { this.notice.textContent = `一条消息最多添加 ${MAX_CODE_CONTEXTS} 条引用`; return; }
    if (this.attachments.length >= 20) { this.notice.textContent = '一条消息最多添加 20 个附件'; return; }
    const { quote, error } = messageQuote(raw, source);
    if (error) { this.notice.textContent = error; return; }
    const refs = [...this.attachments, quote];
    if (!quoteDraftFits({ text: this.input.value, caret: this.input.selectionStart, refs, ws: this.p.ws })) {
      this.notice.textContent = '加入引用后草稿超过 20 KiB，请缩短正文或选中较短片段'; return;
    }
    this.editDraft(); this.attachments = refs; this.saveDraft(); this.renderAttachments(); this.resizeInput(); this.focus();
    this.notice.textContent = '引用已加入草稿，点击发送才投递';
  }
  addMessageComment(raw, opts = {}, range = null) {
    if (this.disposed || (!this.identity && !this.unboundWritable) || this.waiting || this.isDead?.() || this.input?.disabled || this.modelSwitching) {
      this.notice.textContent = '正在等待会话身份，请稍后添加评论';
      return false;
    }
    const maxComments = typeof MAX_INLINE_COMMENTS === 'number' ? MAX_INLINE_COMMENTS : 10;
    if (this.attachments.filter((a) => a.kind === 'comment').length >= maxComments) {
      this.notice.textContent = `一条消息最多添加 ${maxComments} 条划词评论`;
      return false;
    }
    if (this.attachments.length >= 20) {
      this.notice.textContent = '一条消息最多添加 20 个附件';
      return false;
    }
    if (typeof messageComment !== 'function') return false;
    const { quote, error } = messageComment(raw, opts);
    if (error) {
      this.notice.textContent = error;
      return false;
    }
    const refs = [...this.attachments, quote];
    if (typeof quoteDraftFits === 'function' && !quoteDraftFits({ text: this.input.value, caret: this.draftCaret ?? this.input.selectionStart, refs, ws: this.p.ws })) {
      this.notice.textContent = '加入评论后草稿超过 20 KiB，请缩短正文或选中较短片段';
      return false;
    }
    this.editDraft();
    this.attachments = refs;
    if (range) this.selectionBar?.registerCommentAnchor?.(quote, range);
    this.saveDraft();
    this.renderAttachments();
    this.resizeInput();
    this.notice.textContent = '评论已加入草稿，可继续划词添加或点击发送';
    return true;
  }
  locateCommentSource(comment) {
    if (this.disposed || !comment || !this.list?.querySelectorAll) return null;
    const messages = [...this.list.querySelectorAll('.chat-message')];
    let node = null;
    if (typeof comment.messageId === 'string' && comment.messageId) {
      node = messages.find((el) => el.dataset?.id === comment.messageId || el._chatIds?.includes?.(comment.messageId)) || null;
    }
    if (!node && Number.isInteger(comment.offset)) {
      node = messages.find((el) => el.dataset?.offset !== undefined && el.dataset?.offset !== '' && Number(el.dataset.offset) === comment.offset) || null;
    }
    if (!node) return null;
    this.cancelLayoutPin();
    this.pendingScrollRestore = null;
    try {
      this._revealingDisclosures = true;
      revealEnclosingDisclosures(node, this.list, (det) => this.programmaticToggle?.set(det, true));
    } finally {
      this._revealingDisclosures = false;
    }
    if (this.scroller && typeof node.getBoundingClientRect === 'function' && typeof this.scroller.getBoundingClientRect === 'function') {
      const delta = node.getBoundingClientRect().top - this.scroller.getBoundingClientRect().top - 24;
      const curTop = Number.isFinite(this.scroller.scrollTop) ? this.scroller.scrollTop : 0;
      const targetTop = Math.max(0, curTop + delta);
      const maxScroll = Number.isFinite(this.scroller.scrollHeight) && Number.isFinite(this.scroller.clientHeight)
        ? Math.max(0, this.scroller.scrollHeight - this.scroller.clientHeight)
        : null;
      const clampedTop = maxScroll !== null ? Math.min(maxScroll, targetTop) : targetTop;
      if (typeof this.scroller.scrollTo === 'function') {
        this.scroller.scrollTo({ top: clampedTop, behavior: 'smooth' });
      } else {
        this.scroller.scrollTop = clampedTop;
      }
      const nearBottom = maxScroll !== null ? (maxScroll - clampedTop) <= 48 : false;
      this.stuck = nearBottom && this.mode === 'latest';
      if (this.jump) this.jump.hidden = this.stuck && this.mode === 'latest';
    }
    this.recordScrollGeom();
    this.navigation?.highlight?.(node, '');
    flashCommentSource(node);
    return node;
  }
  addQuoteChip(quote) {
    if (this.disposed || (!this.identity && !this.unboundWritable) || this.waiting || this.input?.disabled) {
      this.notice.textContent = '正在等待会话身份，请稍后引用';
      return false;
    }
    if (!quote || typeof quote.text !== 'string' || !quote.text) return false;
    const kind = quote.kind || 'message';
    if (this.attachments.filter((a) => a.kind === kind).length >= MAX_CODE_CONTEXTS) {
      this.notice.textContent = `一条消息最多添加 ${MAX_CODE_CONTEXTS} 条引用`;
      return false;
    }
    if (this.attachments.length >= 20) {
      this.notice.textContent = '一条消息最多添加 20 个附件';
      return false;
    }
    const chip = {
      ...quote,
      kind,
      label: quote.label || '引用',
      title: quote.title || quote.text,
      text: quote.text,
    };
    const refs = [...this.attachments, chip];
    if (typeof quoteDraftFits === 'function' && !quoteDraftFits({ text: this.input.value, caret: this.input.selectionStart, refs, ws: this.p.ws })) {
      this.notice.textContent = '加入引用后草稿超过 20 KiB，请缩短正文或移除部分引用';
      return false;
    }
    this.editDraft(); this.attachments = refs; this.saveDraft(); this.renderAttachments(); this.resizeInput(); this.focus();
    this.notice.textContent = '引用已加入草稿，点击发送才投递';
    return true;
  }
  // An explicit recovery binds one failed message to the composer. Editing,
  // even away and back to identical content, starts a new logical message.
  editDraft() {
    if (this.pendingQuestionReply?.fromComposer) this.pendingQuestionReply.edited = true;
    this.retryIntent = null;
    if (this.pendingDraftTarget() || this.unboundWritable) this.pendingUserEdited = true;
    // Edits (including clearing) cancel recovery only for this draft slot.
    // Another session may still be waiting for its own failed-send receipt.
    const sending = this.draftSends?.get(JSON.stringify([this.draftStoreKey, this.draftID]));
    if (sending) sending.edited = true;
  }
  canRetry(it) {
    const c = it.context;
    if (!c || this.disposed) return false;
    const sameId = c.identity == null ? (!this.identity && !!this.unboundWritable) : this.identity === c.identity;
    return sameId && this.p.hostID === c.hostID
      && this.p.ws === c.ws && this.p.id === c.terminal && (this.p.agent?.run || '') === c.run;
  }
  canCopyDraft(it) {
    const c = it.context;
    const engine = this.currentEngine();
    const origEngine = c?.identity?.engine || '';
    return !!c && !this.disposed && (!!this.identity || !!this.unboundWritable) && !this.waiting && !this.isDead() && !this.input?.disabled && !this.modelSwitching
      && activeHostID() === this.p.hostID
      && this.p.hostID === c.hostID && this.p.ws === c.ws && this.p.id === c.terminal
      && (!origEngine || engine === origEngine);
  }
  reconcilePending(rows = this.windowPage?.items) {
    if (!this.pending?.length || !this.identity || typeof reconcileChatReceipts !== 'function') return false;
    const card = this.currentCard();
    const working = card?.state === 'working';
    const claimed = this.claimedEchoRows ||= new Map();
    const { remaining, changed } = reconcileChatReceipts(this.pending, rows, {
      identity: this.identity,
      source: this.source || '',
      claimed,
      now: Date.now(),
      working,
    });
    if (!changed) return false;
    this.pending = remaining;
    this.pruneAttachmentPreviews();
    if (this.pending.some((it) => it?.kind === 'local-queued')) void this.flushLocalQueuedUnmanaged();
    return true;
  }
  renderPending() {
    if (!this.pending?.length) {
      if (this.attachmentPreviews?.size) this.pruneAttachmentPreviews();
      if (this.pendingKey === '[]') return;
      this.pendingKey = '[]';
      if (!this.receipts.hidden) this.receipts.hidden = true;
      if (this.receipts.open) this.receipts.open = false;
      if (this.receipts.dataset && this.receipts.dataset.failed !== 'false') this.receipts.dataset.failed = 'false';
      if (this.receipts.dataset && this.receipts.dataset.warn !== 'false') this.receipts.dataset.warn = 'false';
      this.receiptPreview.textContent = '';
      this.receiptStatus.textContent = '正在发送…';
      this.receiptCount.textContent = '0 条发送记录';
      this.failedReceipts = new Set();
      this.attentionReceipts = new Set();
      if (this.receiptList.children?.length) {
        if (typeof this.receiptList.replaceChildren === 'function') this.receiptList.replaceChildren();
        else this.receiptList.children = [];
      }
      return;
    }
    this.pending = capChatReceipts(this.pending);
    if (this.attachmentPreviews?.size) this.pruneAttachmentPreviews();
    const queueShown = !!(this.queuePanel && !this.queuePanel.hidden && this.queueView);
    const liveQueueIds = queueShown
      ? new Set([...(this.queueView.items || []), ...(this.queueView.later || [])]
        .filter((it) => !isQueueItemUnknown(it) && !it.native)
        .map((it) => it.id))
      : null;
    const visible = liveQueueIds?.size
      ? this.pending.filter((it) => !((it.kind === 'queued' || it.kind === 'pasted') && !it.failed && !it.unknown && it.queueItemId && liveQueueIds.has(it.queueItemId)))
      : this.pending;
    const canRetryRow = (it) => !this.isDead() && !this.input?.disabled && this.canRetry(it);
    const last = visible.at(-1);
    const own = visible.length === 1 && this.canRetry(last) && (last.context.source || '') === (this.source || '');
    const key = JSON.stringify([own, visible.map((it) => [it, canRetryRow(it), this.canCopyDraft(it)])]);
    if (key === this.pendingKey) return;
    this.pendingKey = key;
    this.receipts.hidden = !visible.length;
    if (!visible.length) this.receipts.open = false;
    const failed = visible.filter((it) => it.failed);
    const warnOnly = visible.filter((it) => !it.failed && (it.unknown || it.kind === 'pasted'));
    const attention = [...failed, ...warnOnly];
    // Reuse the receipt while the CLI is still writing this message.
    // It stays outside the transcript so search, reply links and scroll anchors
    // only address native records.
    this.receiptPreview.textContent = own && !attention.length ? outgoingPreview(last) : '';
    if (this.receipts.dataset) {
      this.receipts.dataset.failed = String(!!failed.length);
      this.receipts.dataset.warn = String(!failed.length && !!warnOnly.length);
    }
    this.receiptStatus.textContent = failed.length
      ? `${failed.length} 条消息需要处理`
      : warnOnly.length > 1
        ? `${warnOnly.length} 条消息需到终端确认`
        : warnOnly.length === 1
          ? (warnOnly[0].status || '1 条消息需到终端确认')
          : (last?.status || '正在发送…');
    this.receiptCount.textContent = `${visible.length} 条发送记录`;
    if (failed.some((it) => !this.failedReceipts?.has(it.id)) || attention.some((it) => !this.attentionReceipts?.has(it.id))) this.receipts.open = true;
    this.failedReceipts = new Set(failed.map((it) => it.id));
    this.attentionReceipts = new Set(attention.map((it) => it.id));
    this.syncNodes(this.receiptList, visible, (it) => {
      const localQueued = it.kind === 'local-queued' && !it.failed;
      const recoverable = !!(it.failed && it.notSent && !it.unknown);
      const canRetry = recoverable && canRetryRow(it);
      const canCopy = recoverable && !canRetry && this.canCopyDraft(it);
      const canOpenTerm = !!(it.failed && (it.code === 'guard' || /请先在终端|终端输入框里/.test(it.failed)));
      const warn = !it.failed && (!!it.unknown || it.kind === 'pasted');
      const statusText = it.failed
        || (it.note && it.status && !it.status.includes(it.note) ? `${it.status}（${it.note}）` : it.status)
        || '正在发送…';
      const imgCount = Array.isArray(it.images) ? it.images.length : 0;
      const summaryText = outgoingPreview(it);
      const preText = it.text || (imgCount ? it.images.join('\n') : '');
      return h('div.chat-pending-item', { dataset: { attempt: it.id, failed: String(!!it.failed), warn: String(warn) } },
        h('details.chat-receipt-message', h('summary', summaryText), h('pre', preText)),
        h('small', statusText, ...(imgCount ? [' · ', h('span.chat-queue-badge', `附图 ${imgCount} 张`)] : [])),
        h('div.chat-receipt-actions',
          localQueued && canRetryRow(it) ? h('button.btn.sm', { type: 'button', onclick: () => {
            if (it.kind !== 'local-queued' || this.localQueueDispatching === it) return;
            const text = it.draft ?? it.text, refs = it.attachments || [];
            if ((this.input.value || this.attachments.length) && (this.input.value !== text || JSON.stringify(this.attachments) !== JSON.stringify(refs))) {
              this.notice.textContent = '输入框已有新草稿；请先发送或清空，再取回这条排队消息'; this.focus(); return;
            }
            this.pending = this.pending.filter((p) => p !== it);
            this.editDraft(); this.retryIntent = null;
            this.draftCaret = null; this.input.value = text; this.attachments = [...refs]; this.renderAttachments(); this.resizeInput(); this.saveDraft(); this.renderPending(); this.focus();
            this.notice.textContent = '已取消排队并放回输入框';
          } }, '放回输入框') : null,
          canRetry ? h('button.btn.sm', { type: 'button', onclick: () => {
            if (!it.failed || !it.notSent || it.unknown) return;
            if (!canRetryRow(it) || activeHostID() !== this.p.hostID) {
              this.notice.textContent = '消息所属主机或会话已切换；请检查原终端中的送达情况'; return;
            }
            const text = it.draft ?? it.text, refs = it.attachments || [];
            if ((this.input.value || this.attachments.length) && (this.input.value !== text || JSON.stringify(this.attachments) !== JSON.stringify(refs))) {
              this.notice.textContent = '输入框已有新草稿；请先发送或清空，再恢复这条消息'; this.focus(); return;
            }
            this.editDraft(); this.retryIntent = it;
            this.draftCaret = null; this.input.value = text; this.attachments = [...refs]; this.renderAttachments(); this.resizeInput(); this.saveDraft(); this.focus();
            this.notice.textContent = '已恢复原消息；直接发送重试，编辑后作为新消息发送';
          } }, '放回输入框') : null,
          canOpenTerm ? h('button.btn.sm', { type: 'button', onclick: () => this.setActive(false, true) }, '切到终端查看') : null,
          canCopy ? h('button.btn.sm', { type: 'button', onclick: () => {
            if (!it.failed || !it.notSent || it.unknown) return;
            if (!this.canCopyDraft(it)) {
              this.notice.textContent = '当前输入框不可用或会话类型已变化；可以复制待发内容后手动粘贴'; return;
            }
            const text = it.draft ?? it.text, refs = it.attachments || [];
            if ((this.input.value || this.attachments.length) && (this.input.value !== text || JSON.stringify(this.attachments) !== JSON.stringify(refs))) {
              this.notice.textContent = '输入框已有新草稿；请先发送或清空，再放入这条消息'; this.focus(); return;
            }
            this.editDraft(); this.retryIntent = null;
            this.draftCaret = null; this.input.value = text; this.attachments = [...refs]; this.renderAttachments(); this.resizeInput(); this.saveDraft(); this.focus();
            this.notice.textContent = '已放入当前会话输入框；发送将作为新消息投递';
          } }, '放入当前输入框') : null,
          recoverable && !canRetry ? h('button.btn.sm', { type: 'button', onclick: () => {
            if (!it.failed || !it.notSent || it.unknown) return;
            copyText(it.text || (imgCount ? it.images.join('\n') : ''), '已复制待发内容');
          } }, '复制待发内容') : null,
          h('button.btn.sm', { type: 'button', onclick: () => {
            if (this.localQueueDispatching === it) return;
            this.pending = this.pending.filter((p) => p !== it);
            this.renderPending();
          } }, localQueued ? '取消排队' : '移除提示')));
    }, null, false, (it) => [it, canRetryRow(it), this.canCopyDraft(it)]);
  }
  optionTone(label, idx) {
    const s = String(label || '').trim().toLowerCase();
    if (/^(?:no\b|discard\b|否|拒绝|取消)/.test(s) || /^no[,.\s]/.test(s)) return 'deny';
    if (idx === 0 && (/^(?:yes\b|是|允许|确认|继续|同意|提交)/.test(s) || /\(recommended\)|（推荐）/.test(s))) return 'affirm';
    return '';
  }
  clearScreenDialog() {
    this.dialogProbe?.abort();
    this.dialogProbe = null;
    if (this.dialogRetryTimer) clearTimeout(this.dialogRetryTimer);
    this.dialogRetryTimer = 0;
    this.dialogProbeKey = '';
    this.screenDialog = null;
  }
  dialogKey(card = this.currentCard()) {
    const ask = card?.ask;
    return JSON.stringify([this.p.id, this.p.agent?.run, this.identityKey, card?.state, ask?.agent, ask?.kind, ask?.plan, ask?.multi,
      ask?.questionID || [card?.stateStartedAt || card?.stateAt, card?.activity || card?.stateText]]);
  }
  syncScreenDialogProbe(card, ask, retry = 0) {
    const waiting = card?.state === 'waiting' && !this.isDead();
    const wantScreen = waiting && this.currentEngine() === 'claude' && !ask?.plan && !ask?.multi
      && (!ask || ask.kind === 'permission' || !this.p?.agent?.run)
      && typeof this.api?.terminalDialog === 'function'
      && (!this.p?.hostID || this.p.hostID !== activeHostID() || hasCap(CAP.terminalDialog));
    const probeKey = (wantScreen || this.inlineDialogKey || this.answeredDialog) && this.dialogKey(card);
    if (this.inlineDialogKey && this.inlineDialogKey !== probeKey) this.dismissInlineCard();
    if (this.answeredDialog?.key !== probeKey) this.answeredDialog = null;
    if (!wantScreen) {
      this.clearScreenDialog();
      return;
    }
    if (this.answeredDialog?.unknown || (probeKey === this.dialogProbeKey && !retry)) return;
    this.clearScreenDialog();
    this.dialogProbeKey = probeKey;
    const ctl = this.dialogProbe = new AbortController();
    const context = this.sessionContext();
    const finish = (res) => {
      if (this.dialogProbe !== ctl) return;
      this.dialogProbe = null;
      if (!this.sameSession(context) || !this.canRender()) {
        this.clearScreenDialog();
        return;
      }
      const next = res?.open && Array.isArray(res.menu?.options) && res.menu.options.length ? res.menu : null;
      // PermissionRequest can arrive before Ink paints the choices. The
      // waiting card may never change again. Retry reads only, never a key.
      const delay = [250, 750, 1500, 3000][retry];
      if (!next && delay && !this.isPlainTextAsk(card) && !this.answeredDialog) {
        this.dialogRetryTimer = setTimeout(() => {
          this.dialogRetryTimer = 0;
          if (this.dialogProbeKey !== probeKey) return;
          if (!this.canRender() || !this.sameSession(context)) {
            this.clearScreenDialog();
            return;
          }
          const current = this.currentCard();
          this.syncScreenDialogProbe(current, current?.ask, retry + 1);
        }, delay);
      }
      if (!next || next.notAnsweredYet || next.fingerprint !== this.answeredDialog?.fingerprint) this.answeredDialog = null;
      if (next || !this.dialogRetryTimer) {
        this.screenDialog = next;
        this.askKey = null;
        this.renderQuestion();
      }
    };
    Promise.resolve(this.api.terminalDialog(this.p.id, ctl.signal)).then(finish, () => finish(null));
  }
  refreshTerminalCardAfterDialog(context) {
    bus.emit('agents-changed');
    const answered = this.answeredDialog;
    const syncUnmanaged = () => {
      if (this.disposed || !this.sameSession(context) || this.p?.agent || typeof this.api?.terminal !== 'function') return;
      Promise.resolve(this.api.terminal(this.p.id)).then((res) => {
        const info = res?.data || res;
        if (this.disposed || !this.sameSession(context) || !info || typeof info !== 'object') return;
        if (this.p?.info) this.p.info = { ...this.p.info, ...info };
        this.dialogProbeKey = '';
        this.askKey = null;
        this.renderQuestion();
        bus.emit('agents');
      }, () => {});
    };
    syncUnmanaged();
    if (this.dialogRefreshTimer) clearTimeout(this.dialogRefreshTimer);
    this.dialogRefreshTimer = setTimeout(() => {
      this.dialogRefreshTimer = null;
      if (!context.run) return syncUnmanaged();
      // Claude can ignore a key pressed while its menu is still opening.
      // Re-read once so "Not answered yet" lets the user choose again.
      if (answered && this.answeredDialog === answered && this.canRender() && this.sameSession(context)) {
        this.dialogProbeKey = '';
        this.renderQuestion();
      }
    }, context.run ? 1100 : 260);
  }
  // A terminal permission can appear in the waiting card and the inline
  // command result at once. A redraw must not create another send path.
  dialogButton(selector, role, label, onclick, tone = '') {
    const key = this.dialogKey();
    return h(selector, {
      type: 'button', disabled: !!this.pendingDialogAction,
      onclick: () => { if (key === this.dialogKey()) return onclick(); },
      dataset: { dialogAction: '1', askRole: role, ...(tone ? { tone } : {}) },
    }, label);
  }
  setDialogAction(action) {
    this.pendingDialogAction = action;
    for (const host of [this.cards, this.inlineCardHost]) {
      for (const button of host?.querySelectorAll?.('[data-dialog-action]') || []) button.disabled = !!action;
    }
  }
  dialogTarget(context, ask, menu) {
    const target = context.identity ? { target: context.identity } : {};
    if (menu?.fingerprint) target.fingerprint = menu.fingerprint;
    if (context.run && ask?.kind === 'permission' && !ask.plan && ask.questionID) {
      target.questionID = ask.questionID;
      target.agent = ask.agent || '';
    }
    return target;
  }
  retireInlineDialog(key, menu) {
    if (this.inlineDialogKey !== key || (this.inlineDialogMenu && this.inlineDialogMenu.fingerprint !== menu?.fingerprint)) return;
    this.dismissInlineCard();
  }
  refreshStaleDialog(key, menu) {
    this.retireInlineDialog(key, menu);
    if (menu && this.screenDialog?.fingerprint === menu.fingerprint) {
      this.dialogProbeKey = '';
      this.renderQuestion();
    }
    bus.emit('agents-changed');
  }
  finishScreenDialog(menu, status, unknown) {
    if (this.currentCard()?.state !== 'waiting') return;
    if (menu && this.screenDialog && this.screenDialog.fingerprint !== menu.fingerprint) return;
    if (!menu && !unknown) return;
    // A screen read started before an inline choice may arrive after its
    // receipt. Retire that read and its retry timer with the old controls.
    const key = this.dialogKey();
    this.clearScreenDialog();
    this.answeredDialog = { key, fingerprint: menu?.fingerprint, status, unknown };
    if (!this.canRender()) return;
    this.dialogProbeKey = key;
    this.screenDialog = menu;
    this.askKey = null;
    this.renderQuestion();
  }
  async sendDialogChoice(context, ask, menu, index, current) {
    if (this.pendingDialogAction || !current() || this.answeredDialog?.fingerprint === menu.fingerprint) return;
    const key = this.dialogKey(), fingerprint = menu.fingerprint;
    const target = this.dialogTarget(context, ask, menu);
    const pending = {};
    this.setDialogAction(pending);
    // After dispatch the request belongs to the permission, even if the
    // user closed the inline card that started it.
    const owns = () => this.pendingDialogAction === pending && this.sameSession(context) && this.dialogKey() === key;
    let unknown = false;
    try {
      const res = await this.api.answerTerminalDialog(this.p.id, {
        ...target, index, label: menu.options[index],
      }, {
        attempt: newAttemptID(), waitLink: LINK_WAIT_MS,
        onDispatch: () => {
          const live = this.currentCard()?.ask;
          if (!owns() || !current() || activeHostID() !== context.hostID
            || (target.questionID && (live?.kind !== 'permission' || live.plan))) {
            throw Object.assign(new Error('终端确认请求已变化，请核对当前选项'), { notSent: true });
          }
        },
      });
      if (!owns()) return;
      unknown = !res?.sent;
    } catch (e) {
      if (!owns()) return;
      if (!e?.mayHaveBeenDelivered) {
        if (e?.status === 409) this.refreshStaleDialog(key, menu);
        this.notice.textContent = '确认未发送：' + (e?.message || e);
        return;
      }
      unknown = true;
    } finally {
      if (this.pendingDialogAction === pending) this.setDialogAction(null);
    }
    const inline = this.inlineDialogMenu?.fingerprint === fingerprint;
    this.retireInlineDialog(key, menu);
    const status = unknown ? '选择的送达状态未知，请先到终端核对' : '已发送选择 · 等待 Claude 继续…';
    if (unknown) this.notice.textContent = status;
    else if (inline) this.notice.textContent = '已选择「' + menu.options[index] + '」';
    this.finishScreenDialog(menu, status, unknown);
    if (unknown) return;
    this.refreshTerminalCardAfterDialog(context);
    this.poll();
    if (inline && typeof setTimeout === 'function') {
      clearTimeout(this.inlineDialogPollTimer);
      this.inlineDialogPollTimer = setTimeout(() => {
        this.inlineDialogPollTimer = 0;
        if (this.sameSession(context)) {
          bus.emit('agents-changed');
          this.poll();
        }
      }, 400);
    }
  }
  appendScreenDialogButtons(block, menu, canEsc, goLabel, ask = null) {
    const fp = menu.fingerprint;
    const answered = fp && this.answeredDialog?.fingerprint === fp;
    if (answered) {
      block.append(h('p', { dataset: { askRole: 'status' } }, this.answeredDialog.status));
    } else {
      const context = this.sessionContext();
      const current = () => this.sameSession(context) && this.screenDialog === menu;
      menu.options.forEach((label, idx) => {
        const tone = this.optionTone(label, idx);
        block.append(this.dialogButton('button.btn.sm' + (tone === 'affirm' ? '.primary' : ''), 'opt', label,
          () => this.sendDialogChoice(context, ask, menu, idx, current), tone));
      });
      if (canEsc) block.append(this.dialogButton('button.btn.sm', 'esc', '发 Esc 取消',
        () => { if (current()) return this.cancelTerminalDialog(menu); }));
    }
    block.append(h('button.btn.sm', { type: 'button', dataset: { askRole: 'term' }, onclick: () => this.setActive(false, true) }, goLabel));
  }
  isPlainTextAsk(card = this.currentCard()) {
    if (this.p?.agent?.run || !card?.ask || card.ask.kind !== 'question') return false;
    if (card.ask.plainText === true) return true;
    if (card.ask.plainText === false) return false;
    return !card.ask.questionID && !(Array.isArray(card.ask.options) && card.ask.options.length);
  }
  clearQuestionForm() {
    this.questionForm?.unbindIme?.();
    this.questionForm = null;
  }
  // Share the displayed question and its actions with the reconnect check.
  // Read markers and changed-file counts can update while the user types.
  questionFields(ask) {
    return [ask.questionID, ask.agent, ask.kind, ask.text, ask.options, ask.optionNotes, ask.optionPreviews,
      ask.index, ask.count, ask.questions, ask.multi, ask.preview, ask.plan, ask.terminalOnly, ask.async, ask.followUp];
  }
  renderQuestion() {
    this.syncRun();
    if (!this.canRender()) return;
    const card = this.currentCard();
    this.renderModel(card);
    this.renderRun(card);
    this.updateDeliveryControls(card);
    const waiting = card?.state === 'waiting' && (!this.isDead() || card.ask?.kind !== 'permission');
    const rawAsk = waiting ? card.ask : null;
    this.syncScreenDialogProbe(card, rawAsk);
    const screenMenu = waiting && !this.isDead() ? this.screenDialog : null;
    const lineCount = screenMenu?.hiddenLines ? h('span.chat-ask-step', `终端上方还有 ${screenMenu.hiddenLines} 行`) : null;
    const warning = screenMenu?.warning ? `⚠ ${screenMenu.warning}` : '';
    const plainTextAsk = waiting && !screenMenu && this.isPlainTextAsk(card);
    const ask = plainTextAsk ? null : rawAsk;
    // Esc is available even when no numbered menu can be read. Its receipt
    // still belongs to this wait and must survive a redraw or a tab switch.
    if (!screenMenu && this.answeredDialog?.unknown) {
      if (this.askKey === this.answeredDialog) return;
      this.askKey = this.answeredDialog;
      this.clearQuestionForm();
      this.cards.replaceChildren(h('div.chat-question',
        h('b', rawAsk?.text || card.activity || '终端确认'),
        h('p', { dataset: { askRole: 'status' } }, this.answeredDialog.status),
        h('button.btn.sm', { type: 'button', dataset: { askRole: 'term' }, onclick: () => this.setActive(false, true) }, '去终端查看')));
      return;
    }
    const retryDialog = !screenMenu && this.dialogProbeKey && !this.dialogProbe && !this.dialogRetryTimer
      && !plainTextAsk && (!ask || ask.kind === 'permission')
      ? h('button.btn.sm', {
        type: 'button', dataset: { askRole: 'retry-dialog' },
        onclick: () => { this.dialogProbeKey = ''; this.askKey = null; this.renderQuestion(); },
      }, '重新读取选项') : null;
    if (!ask) {
      if (waiting && !plainTextAsk && !this.isDead()) {
        const activity = screenMenu?.prompt || card.activity || '终端中存在待确认的弹窗或提示，回答或关闭后将继续运行。';
        const canEsc = typeof this.api?.cancelTerminalDialog === 'function';
        const key = JSON.stringify(['waiting-fallback', this.dialogKey(card), activity, canEsc, screenMenu, this.answeredDialog?.fingerprint]);
        if (key === this.askKey) return;
        this.askKey = key;
        this.clearQuestionForm();
        if (screenMenu && typeof this.api?.answerTerminalDialog === 'function') {
          const block = h('div.chat-question', { dataset: { kind: 'screen-dialog' } },
            h('b', '等你确认', lineCount),
            warning || screenMenu.detail ? h('pre.chat-ask-detail', [warning, screenMenu.detail].filter(Boolean).join('\n')) : null,
            h('p', { dataset: { askRole: 'prompt' } }, activity));
          this.appendScreenDialogButtons(block, screenMenu, canEsc, '去终端查看');
          this.cards.replaceChildren(block);
          return;
        }
        this.cards.replaceChildren(
          h('div.chat-question', { dataset: { kind: 'waiting-fallback' } },
            h('b', 'Agent 正在终端等待确认'),
            h('p', { dataset: { askRole: 'prompt' } }, activity),
            retryDialog,
            canEsc ? this.dialogButton('button.btn.sm', 'esc', '发 Esc 取消', () => this.cancelTerminalDialog()) : null,
            h('button.btn.sm.primary', { type: 'button', dataset: { askRole: 'term' }, onclick: () => this.setActive(false, true) }, '去终端查看'),
          ),
        );
        return;
      }
      if (card?.state === 'error' && !this.isDead()) {
        const run = this.p.agent?.run || '';
        const errText = card.error || card.activity || '上一轮执行失败；你可以直接发送新消息继续，或前往终端查看详情。';
        const canResume = !!run && typeof this.api?.resume === 'function' && !!card.errorAt;
        const key = JSON.stringify(['error', this.identityKey, run, errText, card.errorAt || '', canResume, !!this.resumingError]);
        if (key === this.askKey) return;
        this.askKey = key;
        this.clearQuestionForm();
        this.cards.replaceChildren(
          h('div.chat-question.chat-error-card', { dataset: { kind: 'error' } },
            h('b', '上一轮出错已停止'),
            h('p', { dataset: { askRole: 'prompt' } }, errText),
            canResume ? h('button.btn.sm.primary', {
              type: 'button',
              disabled: !!this.resumingError,
              onclick: () => this.resumeErroredRun(card),
            }, '续跑') : null,
            h('button.btn.sm', { type: 'button', dataset: { askRole: 'term' }, onclick: () => this.setActive(false, true) }, '去终端查看'),
          ),
        );
        return;
      }
      if (this.askKey === 'empty') {
        if (plainTextAsk) this.syncGhostSuggestionProbe?.(card);
        return;
      }
      this.askKey = 'empty';
      this.clearQuestionForm();
      if (this.cards.children?.length) this.cards.replaceChildren();
      if (plainTextAsk) this.syncGhostSuggestionProbe?.(card);
      return;
    }
    const answered = ask?.questionID && (ask.questionID === this.answeredQuestion || ask.questionID === this.answeredReviewID);
    const unknown = ask?.questionID && ask.questionID === this.unknownQuestion;
    const key = JSON.stringify([this.identityKey, this.p.agent?.run, this.questionFields(ask),
      answered, unknown, screenMenu, this.answeredDialog?.fingerprint]);
    if (key === this.askKey) return;
    this.askKey = key;
    const previous = this.questionForm;
    const draft = previous && previous.questionID === ask.questionID && previous.agent === ask.agent
      && this.sameSession(previous.context) ? previous.free.value : '';
    this.clearQuestionForm();
    this.cards.replaceChildren();
    const unknownMsg = typeof UNKNOWN_DELIVERY_MESSAGE === 'string' ? UNKNOWN_DELIVERY_MESSAGE : '接收结果未知 · 请查看原会话';
    const labels = askLabels(ask), choices = askChoices(ask);
    if (((ask.kind === 'permission' && !ask.plan) || !this.p?.agent?.run) && screenMenu && typeof this.api?.answerTerminalDialog === 'function') {
      const canEsc = typeof this.api?.cancelTerminalDialog === 'function';
      const promptText = screenMenu.prompt || ask.text || '需要确认后继续执行';
      const detail = screenMenu.detail || (ask.text && screenMenu.prompt && ask.text !== screenMenu.prompt ? ask.text : '');
      const detailText = [warning, detail].filter(Boolean).join('\n');
      const block = h('div.chat-question', { dataset: { kind: ask.kind === 'permission' ? 'permission-dialog' : 'screen-dialog' } },
        h('b', labels.title, lineCount),
        detailText ? h('pre.chat-ask-detail', detailText) : null,
        h('p', { dataset: { askRole: 'prompt' } }, promptText));
      this.appendScreenDialogButtons(block, screenMenu, canEsc, '去终端查看', ask);
      this.cards.append(block);
      return;
    }
    const promptRich = (txt, interactive = true) => (
      typeof renderInlineRichText === 'function'
        ? renderInlineRichText(txt, interactive ? this.markdownBaseOpts() : { interactive: false })
        : [txt]
    );
    const block = h('div.chat-question',
      h('b', labels.title, choices.step ? h('span.chat-ask-step', choices.step) : null),
      h('p', { dataset: { askRole: 'prompt' } }, ...promptRich(ask.text || '问题内容见终端', true)));
    const run = this.p.agent?.run;
    if (choices.plan && run) {
      const planCacheKey = `${run}:${choices.plan}`;
      const planPreviewEl = h('div.chat-plan-preview.sv-text', { hidden: true, dataset: { askRole: 'plan-preview' } });
      const cachedPlan = this._planPreviewCache?.get(planCacheKey);
      if (typeof cachedPlan === 'string' && cachedPlan) {
        planPreviewEl.hidden = false;
        planPreviewEl.replaceChildren(...renderMarkdown(cachedPlan, this.markdownBaseOpts()));
      } else if (typeof this.api?.agentPlan === 'function') {
        this.planPreviewProbe?.abort?.();
        const ctl = typeof AbortController === 'function' ? new AbortController() : { signal: null, abort() {} };
        this.planPreviewProbe = ctl;
        const context = this.sessionContext();
        Promise.resolve(this.api.agentPlan(run, choices.plan, { signal: ctl.signal })).then((res) => {
          if (this.planPreviewProbe === ctl) this.planPreviewProbe = null;
          if (this.disposed || ctl.signal?.aborted || !this.sameSession(context) || this.askKey !== key) return;
          const text = typeof res?.text === 'string' ? res.text.trim() : '';
          if (!text) return;
          const cache = (this._planPreviewCache ||= new Map());
          cache.set(planCacheKey, text);
          while (cache.size > 8) cache.delete(cache.keys().next().value);
          planPreviewEl.hidden = false;
          planPreviewEl.replaceChildren(...renderMarkdown(text, this.markdownBaseOpts()));
        }, () => {
          if (this.planPreviewProbe === ctl) this.planPreviewProbe = null;
        });
      }
      block.append(planPreviewEl);
    } else {
      this.planPreviewProbe?.abort?.();
      this.planPreviewProbe = null;
    }
    if (ask.followUp && !answered && !unknown && !choices.note) {
      block.append(h('p', { dataset: { askRole: 'note' } }, '本轮已结束，回复将作为新消息发送。'));
    }
    if (answered) block.append(h('p', { dataset: { askRole: 'status' } }, '已回答 · 等待 Agent 更新'));
    else if (unknown) block.append(h('p', { dataset: { askRole: 'status' } }, unknownMsg));
    if (run && ask.questionID && !choices.note && !answered && !unknown) {
      const context = this.sessionContext();
      const buttons = [];
      const free = h('input.text', { 'aria-label': '回复这个问题', placeholder: '其他回答…', dataset: { askRole: 'input', questionId: ask.questionID } });
      if (draft) free.value = draft;
      const form = this.questionForm = {
        context, questionID: ask.questionID, agent: ask.agent, free,
        setBusy(busy) {
          for (const b of buttons) b.disabled = busy;
          free.readOnly = busy;
        },
      };
      const answer = (text) => {
        if (this.questionForm === form && this.sameSession(context)) return this.replyToQuestion(ask, text);
      };
      const hasNotesOrPreviews = choices.options.some((o) => o.note || o.preview);
      const optsContainer = hasNotesOrPreviews ? h('div.chat-ask-opts') : null;
      choices.options.forEach((o, idx) => {
        const tone = this.optionTone(o.label, idx);
        const noteId = o.note ? `chat-ask-note-${this.p.id}-${idx}` : '';
        const optBtn = h('button.btn.sm' + (tone === 'affirm' && choices.options.length === 1 ? '.primary' : ''), {
          type: 'button',
          title: o.note || '',
          ...(noteId ? { 'aria-describedby': noteId } : {}),
          dataset: { askRole: 'opt', ...(tone ? { tone } : {}), ...(o.note ? { note: o.note } : {}) },
          onclick: () => answer(o.label),
        }, ...promptRich(o.label, false));
        buttons.push(optBtn);
        if (optsContainer) {
          optsContainer.append(h('div.chat-ask-opt-row',
            optBtn,
            o.note ? h('span.chat-ask-opt-note', { id: noteId, dataset: { askRole: 'opt-note' } }, ...promptRich(o.note, true)) : null,
            o.preview ? h('pre.chat-ask-opt-preview', { dataset: { askRole: 'opt-preview' } }, o.preview) : null));
        } else {
          block.append(optBtn);
        }
      });
      if (optsContainer) block.append(optsContainer);
      const reviewConfirmOnly = choices.options.length === 1 && choices.options[0].label === '提交答案';
      if (!reviewConfirmOnly) {
        const reply = h('button.btn.sm', { type: 'button', dataset: { askRole: 'reply' }, onclick: () => { if (free.value.trim()) answer(free.value); } }, '回复');
        buttons.push(reply);
        const ime = createImeGuard(); form.unbindIme = bindImeGuard(free, ime);
        free.addEventListener('keydown', (e) => {
          if (ime.ownsKeyDown(e)) { e.stopPropagation(); return; }
          if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); e.stopPropagation(); reply.click(); }
        });
        block.append(free, reply);
      }
      if (this.pendingQuestionReply) form.setBusy(true);
    }
    if (ask.kind === 'permission' && this.dialogProbeKey) {
      block.append(h('p', { dataset: { askRole: 'note' } }, retryDialog ? '暂时没读到 Claude 的确认选项' : '正在读取 Claude 的确认选项…'));
      if (retryDialog) block.append(retryDialog);
    } else if (choices.note) block.append(h('p', { dataset: { askRole: 'note' } }, choices.note));
    if (choices.plan && run) {
      block.append(h('button.btn.sm', {
        type: 'button',
        dataset: { askRole: 'plan' },
        title: '打开完整计划预览弹窗',
        onclick: () => {
          const loader = this._loadAnswerModule ? this._loadAnswerModule() : import('./agent-answer.js');
          Promise.resolve(loader).then((m) => m?.openPlan?.({
            run,
            hostID: this.p.hostID,
            ws: this.p.ws,
            terminal: this.p.id,
            ctx: this.p.ctx,
            plan: choices.plan,
            floating: !!this.p.floating,
            toTerminal: () => this.setActive(false, true),
          })).catch(() => {});
        },
      }, icon('eye'), '查看完整计划'));
    }
    if (ask.terminalOnly && typeof this.api?.cancelTerminalDialog === 'function') {
      block.append(this.dialogButton('button.btn.sm', 'esc', '发 Esc 取消', () => this.cancelTerminalDialog()));
    }
    if (!(ask.async || ask.followUp) || choices.note || !run || !ask.questionID) {
      block.append(h('button.btn.sm', { type: 'button', dataset: { askRole: 'term' }, onclick: () => this.setActive(false, true) }, labels.go));
    }
    this.cards.append(block);
  }
  async resumeErroredRun(card) {
    const run = this.p?.agent?.run || '';
    if (!run || !card?.errorAt || typeof this.api?.resume !== 'function' || this.resumingError || this.disposed) return;
    const context = this.sessionContext();
    this.resumingError = true;
    this.askKey = null;
    this.renderQuestion();
    try {
      const res = await this.api.resume(run, { error: card.errorAt });
      if (!this.sameSession(context)) return;
      this.notice.textContent = res?.sent
        ? '已发送续跑请求'
        : (res?.reason && typeof resumeRefusal === 'function'
          ? resumeRefusal(res)
          : (res?.message ? `未能续跑：${res.message}` : '未能续跑，请检查终端'));
      bus.emit('agents-changed');
      this.poll();
    } catch (e) {
      if (!this.sameSession(context)) return;
      this.notice.textContent = `续跑失败：${e?.message || e}`;
    } finally {
      this.resumingError = false;
      if (!this.disposed) {
        this.askKey = null;
        this.renderQuestion();
      }
    }
  }
  renderModel(card) {
    // Agent/terminal cards arrive independently of the native transcript.
    // A launch choice belongs to the terminal; an observation also needs the
    // snapshot's session, not the run's possibly newer current binding.
    const identity = this.identity;
    const paneAgent = this.p?.agent || null;
    const waitingRun = typeof this.waitingRun === 'string' ? this.waitingRun : '';
    const waitingRunMismatch = !!(waitingRun && paneAgent?.run && waitingRun !== paneAgent.run);
    const launch = !waitingRunMismatch && !!(identity?.session && identity.run && card?.engine === identity.engine
      && card?.run === identity.run && card?.terminal === this.p.id);
    // A managed Claude/Codex session has no native transcript before its first
    // turn. The pane's current launch metadata is owned by this terminal until
    // the native identity binds; a different terminal's card is still rejected.
    const launchUnbound = !waitingRunMismatch && !identity && (
      (paneAgent?.run && card && card.run === paneAgent.run
        && (!card.terminal || card.terminal === this.p.id)
        && (!card.engine || !paneAgent.engine || card.engine === paneAgent.engine))
      || (this.unboundWritable && paneAgent?.run && card
        && card.run === paneAgent.run && card.engine === this.unboundWritable.engine
        && card.terminal === this.p.id)
    );
    // Manual observations also need the process incarnation and exact native
    // source. Resuming a copied ID in another home supplies neither by itself.
    const owner = card?.session?.identity;
    const manual = identity?.session && !identity.run && identity.pid > 0 && identity.start && identity.started
      && owner && !owner.run && card.engine === identity.engine && card.session.engine === identity.engine
      && card.session.id === identity.session && this.source && card.session.source === this.source
      && ['engine', 'session', 'pid', 'start', 'started'].every(key => owner[key] === identity[key]);
    const bound = launch && card.id === identity.session || manual;
    const observed = bound ? card?.usage?.model : '';
    const effort = bound ? card.effort || '' : '';
    const agentCurrent = !waitingRunMismatch && !!(paneAgent?.run
      && (!identity?.run || identity.run === paneAgent.run)
      && (!identity?.engine || !paneAgent.engine || identity.engine === paneAgent.engine));
    const cardSelection = (launch || launchUnbound) ? card?.modelSelection || '' : '';
    const agentSelection = agentCurrent ? paneAgent?.modelSelection || '' : '';
    const waitingModelAllowed = !identity || !!identity.run || !!this.source;
    const waitingSelection = waitingModelAllowed && typeof this.waitingModelSelection === 'string' ? this.waitingModelSelection : '';
    const selected = cardSelection || agentSelection || waitingSelection;
    // defaultModel is the CLI/profile default, not an observed session model.
    // Accept it only from a card proven to this terminal/session and never from
    // a snapshot with a different native session ID.
    const cardDefaultProven = launchUnbound || manual
      || (launch && (!card?.id || card.id === identity.session));
    const cardDefault = cardDefaultProven ? card?.defaultModel || '' : '';
    const agentDefault = agentCurrent ? paneAgent?.defaultModel || '' : '';
    const waitingDefault = waitingModelAllowed && typeof this.waitingDefaultModel === 'string' ? this.waitingDefaultModel : '';
    const defaultModel = cardDefault || agentDefault || waitingDefault;
    const disabled = !!this.modelSwitching && !this.modelSwitching.dialog;
    if (this.modelBtn.disabled !== disabled) this.modelBtn.disabled = disabled;
    const permission = (bound || launchUnbound) && card?.permission || '';
    const permissionArgs = Array.isArray(card?.permissionArgs) ? card.permissionArgs.filter(Boolean).join('\0') : '';
    const permissionAllowed = Array.isArray(card?.permissionAllowed) ? card.permissionAllowed.filter(Boolean).join('\0') : '';
    const permissionFrom = (bound || launchUnbound) && card?.permissionFrom || '';
    const engine = this.currentEngine();
    const modelKey = `${engine}\0${observed || ''}\0${selected || ''}\0${defaultModel || ''}\0${effort}\0${permission}\0${permissionArgs}\0${permissionAllowed}\0${permissionFrom}`;
    if (this.lastModelKey === modelKey) return;
    this.lastModelKey = modelKey;
    const model = observed || (selected ? `预选 ${selected}` : (defaultModel || '选择模型'));
    (this.modelLabel || this.modelBtn).textContent = model;
    if (this.effortBtn) {
      const badge = typeof resolveEffortBadge === 'function' ? resolveEffortBadge(effort, this.currentEngine()) : (effort ? { label: EFFORT_LABELS[effort] || effort, tone: effort === 'xhigh' || effort === 'max' ? 'ultra' : 'standard', title: `当前推理强度 · ${effort}`, ariaLabel: `推理强度 · ${EFFORT_LABELS[effort] || effort}` } : null);
      this.effortBtn.hidden = !badge;
      this.effortLabel.textContent = badge ? badge.label : '';
      this.effortBtn.title = badge ? badge.title : '';
      this.effortBtn.setAttribute('aria-label', badge ? badge.ariaLabel : '推理强度');
      if (this.effortBtn.dataset) {
        if (badge?.tone) this.effortBtn.dataset.tone = badge.tone;
        else delete this.effortBtn.dataset.tone;
      }
      const access = permission && permissionMark(card, true);
      this.access.hidden = !access;
      this.accessLabel.textContent = access?.text || '';
      this.access.title = access?.title || '';
      this.access.setAttribute('aria-label', access ? `启动权限 · ${access.text}` : '启动权限');
      this.access.dataset.level = permission;
    }
    const report = observed
      ? `最近使用 ${observed}`
      : (defaultModel ? `默认配置模型：${defaultModel} · CLI 尚未报告` : 'CLI 尚未报告当前模型');
    this.modelBtn.title = [report, effort && `推理强度 ${effort}`, selected && `启动选择 ${selected}`, '切换后续请求的模型'].filter(Boolean).join(' · ');
    this.modelBtn.setAttribute('aria-label', this.modelBtn.title);
  }
  async changeModel(retry = null, opts = null) {
    if (this.modelSwitching) return;
    const context = this.sessionContext();
    if (activeHostID() !== context.hostID || app.wsId !== context.ws) { this.notice.textContent = '请切到此会话所属的主机和工作区后再切换模型'; return; }
    this.modelSwitching = context;
    context.focusDialogs = new Set();
    context.restoreFocus = this.holdControlFocus(this.modelBtn, context.focusDialogs);
    this.modelBtn.disabled = true; this.updateComposer();
    try {
      const { switchChatModel } = await import('./chat-model.js');
      await switchChatModel(this, context, retry, opts);
    } catch (e) {
      if (!this.sameSession(context)) return;
      if (e?.code === 'dialog' || e?.code === 'dialog_enter' || /正显示对话框/.test(e?.message || '')) {
        this.showTerminalDialogCard?.({ message: e.message || '终端当前存在对话框，模型切换未执行。' });
      }
      this.notice.textContent = `切换模型失败：${e.message}`;
      const failed = this.failedModelSwitch;
      if (failed?.context.identity === context.identity) toast(this.notice.textContent, 'err', { action: { label: '重试', run: () => {
        if (this.sameSession(context) && this.failedModelSwitch === failed) return this.changeModel(failed);
      } } });
    } finally {
      const restore = context.restoreFocus;
      context.restoreFocus = null;
      if (this.modelSwitching === context) {
        this.modelSwitching = null;
        if (!this.disposed) { this.modelBtn.disabled = false; this.updateComposer(); }
        if (!this.disposed && activeHostID() === context.hostID && app.wsId === context.ws && this.sameSession(context)) restore?.(this.modelBtn);
        else {
          restore?.(null);
          if (document.activeElement === this.modelBtn) this.modelBtn.blur();
        }
      } else restore?.(null);
    }
  }
  sendImmediate() {
    const run = this.p?.agent?.run || '';
    if (!run) {
      this.notice.textContent = '手动启动的 CLI 不支持插话或排队；请直接按 Enter 发送';
      return;
    }
    const card = this.currentCard();
    const state = card?.state || '';
    if (state === 'waiting') {
      this.notice.textContent = typeof WAITING_REFUSAL === 'string' ? WAITING_REFUSAL : 'Agent 正在等你回答，请先回答或改为排队';
      return;
    }
    const draft = cleanText(this.input?.value || '').trim();
    const isSlash = fallbackIsSlashText(draft);
    if (state === 'working') {
      if (isSlash) return this.send('auto');
      const decision = this.currentSendDecision(card);
      if (decision.modShiftEnter === 'blocked') {
        this.notice.textContent = decision.secondary?.title || 'Codex 当前需要终端审批确认，暂不支持运行中插话';
        return;
      }
      const engine = this.currentEngine();
      const when = decision.modShiftEnter && decision.modShiftEnter !== 'refuse-waiting'
        ? decision.modShiftEnter
        : (typeof interjectActions === 'function'
          ? interjectActions('working', engine).now.when
          : ((engine === 'claude' || engine === 'codex') ? 'steer' : 'now'));
      return this.send(when);
    }
    const hasLiveQueueOrHeld = (card?.queued || 0) > 0
      || !!(this.queueView && ((this.queueView.items || []).some((it) => !queuedActions(it).readonly) || this.queueView.hold));
    if (state === 'error' || hasLiveQueueOrHeld) return this.send('now');
    return this.send('auto');
  }
  // Buttons and the composer answer the same native question. Keep one
  // in-flight attempt even if an agent update redraws the form mid-request.
  async replyToQuestion(ask, text, fromComposer = false) {
    const context = this.sessionContext();
    const { run } = context;
    const { questionID, agent = '', followUp = false } = ask;
    if (!run || !questionID || !text?.trim() || this.pendingQuestionReply) return;
    const current = (id = questionID) => {
      if (!this.sameSession(context)) return null;
      const card = this.currentCard();
      return card?.state === 'waiting' && card.ask?.questionID === id && (card.ask.agent || '') === agent ? card.ask : null;
    };
    if (!current()) return;
    const target = JSON.stringify(this.questionFields(ask));
    const pending = this.pendingQuestionReply = { fromComposer, edited: false };
    const original = fromComposer ? this.input.value : '';
    this.questionForm?.setBusy(true);
    this.updateComposer();
    let dispatched = false;
    try {
      const receipt = await this.api.replyAgent(run, { terminal: this.p.id, agent, questionID, text, ...(followUp ? { followUp: true } : {}) }, {
        attempt: newAttemptID(),
        waitLink: LINK_WAIT_MS,
        onDispatch: () => {
          const live = current();
          if (this.pendingQuestionReply !== pending || !live || live.terminalOnly || activeHostID() !== context.hostID
            || JSON.stringify(this.questionFields(live)) !== target) {
            throw Object.assign(new Error('问题已变化或已切换会话，没有发送'), { notSent: true });
          }
          dispatched = true;
        },
      });
      dispatched = true;
      if (this.pendingQuestionReply !== pending || !this.sameSession(context)) return;
      if (receipt?.status !== 'sent' || receipt.id !== questionID) throw new Error('回复状态未知，请到终端查看');
      // The next question can arrive before the HTTP receipt. Clear only
      // the submitted draft, including when it is no longer on the same step.
      if (fromComposer && !pending.edited && !this.ime?.composing && this.input.value === original) {
        this.draftCaret = null;
        this.input.value = '';
        this.resizeInput();
        this.saveDraft();
      }
      // Claude may already be showing the review auto-submitted by this reply.
      if (!current() && !(receipt.submittedID && current(receipt.submittedID))) return;
      this.answeredQuestion = questionID;
      this.answeredReviewID = receipt.submittedID || null;
      questionAnswered(run, questionID, context.hostID);
      if (receipt.submittedID) questionAnswered(run, receipt.submittedID, context.hostID);
      if (fromComposer && !pending.edited) this.notice.textContent = '已回复问题 · 等待 Agent 更新';
      this.renderQuestion();
    } catch (e) {
      if (this.pendingQuestionReply !== pending || !current()) return;
      if (e?.status === 409) bus.emit('agents-changed');
      if (e?.notSent || (!dispatched && !e?.mayHaveBeenDelivered)) {
        this.notice.textContent = `回答未发送：${e.message}`;
      } else {
        this.unknownQuestion = questionID;
        this.notice.textContent = typeof UNKNOWN_DELIVERY_MESSAGE === 'string' ? UNKNOWN_DELIVERY_MESSAGE : '接收结果未知 · 请查看原会话';
        this.renderQuestion();
      }
    } finally {
      if (this.pendingQuestionReply === pending) {
        this.pendingQuestionReply = null;
        this.questionForm?.setBusy(false);
        if (!this.disposed) this.updateComposer();
      }
    }
  }
  async send(when = undefined) {
    if ((!this.identity && !this.unboundWritable) || !deliverMessage || this.sendBtn.disabled || this.isDead() || this.modelSwitching) return;
    if (activeHostID() !== this.p.hostID) { this.notice.textContent = '请切到消息所属主机再发送'; return; }
    if (this.uploading) { this.notice.textContent = '附件正在上传，请稍候再发送'; return; }
    if (this.editingComment && this.flushCommentEdit && !this.flushCommentEdit({ restoreFocus: false, silentInvalid: false, render: true })) return;
    const card = this.currentCard();
    const draft = cleanText(this.input.value).trim(), attachments = this.attachments;
    const isSlash = fallbackIsSlashText(draft);
    if (isSlash && attachments.length > 0) {
      this.notice.textContent = '斜杠命令不能携带附件或引用，请先移除附件后再执行';
      return;
    }
    if (isSlash && !attachments.length) {
      const handled = await this.tryHandleNativeSlash(draft, card);
      if (handled) return;
    }
    let mode;
    if (when === undefined) {
      const decision = this.currentSendDecision(card);
      if (decision.enter === 'reply') {
        await this.replyToQuestion(card.ask, replyText(draft, card.ask.options), true);
        return;
      }
      mode = decision.enter || 'auto';
    } else {
      mode = typeof when === 'string' && when ? when : 'auto';
    }
    if (isSlash && (mode === 'steer' || mode === 'interrupt')) mode = 'auto';
    if ((mode === 'steer' || mode === 'now' || mode === 'interrupt') && card?.state === 'waiting') {
      this.notice.textContent = typeof WAITING_REFUSAL === 'string' ? WAITING_REFUSAL : 'Agent 正在等你回答，请先回答或改为排队';
      return;
    }
    if (this.retryIntent && (!this.retryIntent.notSent || this.retryIntent.unknown || !this.canRetry(this.retryIntent))) {
      this.notice.textContent = '消息所属主机或会话已切换；请检查原终端中的送达情况'; return;
    }
    const ownedFailures = [...(this.uploadFailures || [])], ownedReadyVersion = this.uploadReadyVersion || 0;
    const { images, otherAttachments } = partitionChatAttachments(attachments);
    const text = typeof formatChatPayload === 'function'
      ? formatChatPayload(draft, otherAttachments)
      : [draft, ...otherAttachments.map((a) => a.text)].filter(Boolean).join('\n');
    if (!text && !images.length) return;
    this.closeSlashMenu?.();
    this.closeEffortPopover?.(false);
    this.selectionBar?.close?.();
    const identity = this.identity, unbound = !identity && this.unboundWritable ? this.unboundWritable : null;
    const draftID = this.draftID, hostID = this.p.hostID, ws = this.p.ws;
    const draftStoreKey = this.draftStoreKey;
    const draftSends = this.draftSends ||= new Map(), slot = JSON.stringify([draftStoreKey, draftID]);
    const previous = draftSends.get(slot);
    const now = Date.now();
    const pendingCandidate = this.draftSaveTimer
      ? { at: now, text: this.input.value, caret: this.draftCaret ?? this.input.selectionStart ?? 0, refs: [...attachments], ws }
      : null;
    const pendingDraft = pendingCandidate && quoteDraftFits(pendingCandidate, now) ? pendingCandidate : null;
    const savedDraft = pendingDraft || loadDrafts(store, draftStoreKey).get(draftID) || previous?.savedDraft;
    this.notice.textContent = '';
    const retry = this.retryIntent;
    // Content equality only checks an explicitly restored intent's payload;
    // it never identifies a new send as a retry. Changing when mints a new ID.
    const sameImages = JSON.stringify(retry?.images || []) === JSON.stringify(images);
    const pending = retry && this.canRetry(retry) && retry.text === text && sameImages && (retry.when || 'auto') === mode ? retry
      : {
        id: newAttemptID(), text, ...(images.length ? { images: [...images] } : {}), draft, when: mode, attachments: [...attachments],
        context: { identity, source: this.source || '', hostID, ws, terminal: this.p.id, run: this.p.agent?.run || '' },
      };
    this.retryIntent = null;
    delete pending.failed; delete pending.status;
    pending.when = mode;
    pending.kind = 'sending';
    if (pending.context) pending.context.source = this.source || '';
    const draftSend = { savedDraft };
    if (previous) previous.supersededBy = pending.id;
    draftSends.set(slot, draftSend);
    if (!this.pending.includes(pending)) this.pending.push(pending);
    this.renderPending();
    const wasHistory = this.mode === 'history';
    // Receipts can be dismissed or capped while the native boundary read is
    // pending. Model switching and ghost-suggestion suppression must see the
    // actual in-flight delivery BEFORE renderAttachments() -> updateComposer() runs.
    const sending = this.sending ||= new Set();
    sending.add(pending);
    const curGhostStint = this.ghostStintKey || this.computeGhostStintKey(card);
    if (curGhostStint) this.ghostConsumedKey = curGhostStint;
    this.ghostSuggestion = '';
    this.cancelGhostProbe({ clearState: false });
    this.draftCaret = null; this.input.value = ''; this.attachments = []; this.renderAttachments(); this.resizeInput(); this.syncGhostOverlay(); this.saveDraft();
    if (!wasHistory) { this.userScrollUntil = 0; this.userScrollAwayUntil = 0; this.pendingScrollRestore = null; this.stuck = true; this.bottom(); }
    this.focus();
    // Input remains editable during delivery. A failing older request restores
    // its text only if no newer draft/send has taken its place.
    const runForSend = identity?.run || unbound?.run || this.p?.agent?.run || '';
    let heldBehindLocalQueue = false;
    let result, dispatched = false;
    let boundarySessionChanged = false;
    let boundaryDead = false;
    try {
      // A clean quote names a location on disk. Reject a stale range
      // before submitting it, including after a draft or file was reopened.
      const sources = attachments.filter(a => a.kind === 'code' && a.source);
      if (sources.length) {
        const revisions = new Map();
        for (const { source: { path, revision } } of sources) {
          if (!revisions.has(path)) {
            const result = await this.api.sourceContent(ws, path);
            revisions.set(path, (result.data || result).revision);
          }
          if (revisions.get(path) !== revision) throw new Error('引用的文件已变化，请重新选择');
        }
        if (!this.canRetry(pending)) throw new Error('当前会话已切换，消息未发送');
      }
      const sendEngine = identity?.engine || unbound?.engine || this.currentEngine();
      const sendCmdWord = isSlash ? draft.split(/\s+/)[0].toLowerCase() : '';
      const isCodexClear = sendEngine === 'codex' && (sendCmdWord === '/new' || sendCmdWord === '/clear');
      if (identity) {
        // Read the native EOF at the send boundary. A last painted page may lag
        // behind a same-text user record already written by the CLI.
        const boundary = await this.api.terminalChat(this.p.id, { identity: 1 });
        if (!this.canRetry(pending)) {
          throw Object.assign(new Error('当前会话已切换，消息未发送'), { notSent: true });
        }
        this.applyLifecycle(boundary);
        if (this.isDead()) {
          boundaryDead = true;
          throw Object.assign(
            new Error(boundary?.released ? '原 Agent 已退出并返回终端 shell，消息未发送' : '当前 CLI 已退出，消息未发送'),
            { notSent: true },
          );
        }
        const expectedSource = pending.context?.source || '';
        if (!boundary?.identity || boundary.waiting || JSON.stringify(boundary.identity) !== JSON.stringify(identity)
          || (expectedSource && boundary.source && boundary.source !== expectedSource)) {
          boundarySessionChanged = true;
          throw Object.assign(new Error('当前会话已切换，消息未发送'), { notSent: true, sessionChanged: true });
        }
        const fromCleared = boundary?.cleared === true || (!!this.clearedSession && identity.session === this.clearedSession);
        if (fromCleared && !isCodexClear) {
          pending.clearedFromSession = identity.session;
          pending.boundaryOffset = 0;
        } else {
          pending.boundaryOffset = Number.isFinite(boundary?.end) ? boundary.end : Math.max(this.tailEnd ?? 0, this.end || 0);
        }
      } else {
        pending.boundaryOffset = 0;
      }
      heldBehindLocalQueue = !runForSend
        && sendEngine === 'claude'
        && !this.supportsTerminalSuggestion()
        && (!!this.localQueueDispatching || this.pending.slice(0, this.pending.indexOf(pending)).some((it) => it?.kind === 'local-queued' && this.canRetry(it)));
      result = heldBehindLocalQueue
        ? { ok: false, notSent: true, code: 'guard', error: '终端输入框里有你还没发出的内容，消息没有发送' }
        : await deliverMessage({
          terminal: this.p.id,
          run: runForSend || undefined,
          hostID,
          ...(identity ? { target: identity } : {}),
          text,
          ...(images.length ? { images } : {}),
          submit: true,
          source: 'chat',
          when: mode,
          focus: false,
          notify: false,
          attempt: pending.id,
          waitLink: LINK_WAIT_MS,
          valid: () => this.canRetry(pending),
          onDispatch: () => { dispatched = true; pending.dispatched = true; if (runForSend) this.cancelQueueRead(); },
        });
    } catch (e) {
      result = dispatched && !e.notSent
        ? { ok: true, unknown: true }
        : { ok: false, notSent: true, error: e.message, ...(e.code ? { code: e.code } : {}), ...(e.sessionChanged ? { sessionChanged: true } : {}) };
    } finally { sending.delete(pending); delete pending.dispatched; }
    if (!result.ok && !result.notSent) result = { ...result, ok: true, unknown: true };
    const nativeUnknown = !!(result.item?.native && result.item.native.state !== 'accepted');
    pending.notSent = !!result.notSent; pending.unknown = !!(result.unknown || nativeUnknown);
    if (draftSends.get(slot) === draftSend) draftSends.delete(slot);
    if (result.ok) {
      delete pending.failed;
      pending.confirmed = result.item?.native?.state === 'accepted';
      if (pending.unknown) {
        pending.kind = 'unknown';
        pending.note = result.note || '';
      } else if (pending.confirmed) {
        pending.kind = 'native-accepted';
      } else if (result.pasted) {
        pending.kind = 'pasted';
        pending.queueItemId = result.item?.id || '';
        pending.note = result.note || '';
      } else if (result.queued) {
        pending.kind = 'queued';
        pending.queueItemId = result.item?.id || '';
        pending.queueDelivered = false;
      } else if (result.steered) {
        pending.kind = 'steered';
        pending.deliveredAt = Date.now();
      } else {
        pending.kind = 'delivered';
        pending.deliveredAt = Date.now();
      }
      pending.status = chatReceiptStatus(result);
      if (this.canRetry(pending)) {
        const owned = new Set(ownedFailures);
        this.uploadFailures = (this.uploadFailures || []).filter((failure) => !owned.has(failure));
        if (this.uploadReadyVersion === ownedReadyVersion) this.uploadReady = '';
        if (result.queue) {
          this.cancelQueueRead();
          this.applyQueueView(result.queue, { syncBadge: true });
        }
        const note = result.note;
        const statusNote = (note && note !== result.queue?.hold && note !== result.queue?.notice ? note : '')
          || (pending.unknown ? (typeof UNKNOWN_DELIVERY_MESSAGE === 'string' ? UNKNOWN_DELIVERY_MESSAGE : '接收结果未知 · 请查看原会话') : '')
          || (result.pasted ? '已粘贴进终端输入框但未按回车，请到终端查看' : '');
        if (statusNote) this.notice.textContent = statusNote;
        const engineNow = identity?.engine || unbound?.engine || this.currentEngine();
        const cmdWord = isSlash ? draft.split(/\s+/)[0].toLowerCase() : '';
        if (result.delivered && !result.queued && !pending.unknown && engineNow === 'codex' && (cmdWord === '/new' || cmdWord === '/clear')) {
          const prevEnd = Math.max(this.tailEnd ?? 0, this.end || 0, pending.boundaryOffset || 0);
          this.pending = this.pending.filter((p) => p !== pending);
          this.clearedBanner = '已开启新对话，发送下一条消息后自动绑定新会话记录';
          this.clearedSession = identity?.session || null;
          this.clearedBoundary = prevEnd;
          this.resetWindow();
          this.renderItems(true);
          if (this.clearedBar) { this.clearedBar.textContent = this.clearedBanner; this.clearedBar.hidden = false; }
        }
      }
    } else {
      const sessionRotated = (boundarySessionChanged || result.code === 'session_changed') && this.canRetry(pending);
      if (sessionRotated) {
        pending.kind = 'failed';
        pending.failed = result.error || '当前会话已切换，消息未发送';
        pending.notSent = true;
        this.invalidateSession('session');
        this.notice.textContent = '当前会话已切换，消息未发送；已刷新到最新会话，可在发送记录中点「放入当前输入框」或复制内容';
        this.reconcilePending(this.windowPage?.items);
        this.renderPending();
        void this.load('latest');
        return;
      }
      const deadFailure = boundaryDead || (result.code === 'terminal_exited' && this.canRetry(pending));
      if (deadFailure) {
        pending.kind = 'failed';
        pending.failed = result.error || '当前 CLI 已退出，消息未发送';
        pending.notSent = true;
        this.unboundWritable = null;
        if (!boundaryDead) this.applyLifecycle({ alive: false, exited: true });
        if (this.input) this.input.disabled = true;
        this.updateComposer();
        this.notice.textContent = pending.failed;
        this.reconcilePending(this.windowPage?.items);
        this.renderPending();
        if (!boundaryDead && this.canPoll()) this.schedulePoll(0);
        return;
      }
      const sendEngineNow = identity?.engine || unbound?.engine || this.currentEngine();
      const errMsg = typeof normalizeDeliveryError === 'function'
        ? normalizeDeliveryError(result.error || '', 'chat')
        : String(result.error || '').replaceAll('常用命令没有发送', '消息没有发送');
      const canHoldLegacyQueued = !runForSend
        && sendEngineNow === 'claude'
        && !this.supportsTerminalSuggestion()
        && result.notSent
        && result.code === 'guard'
        && (heldBehindLocalQueue || (
          this.currentCard()?.state === 'working'
          && /终端输入框里有你还没发出的内容/.test(errMsg)
          && this.hasEarlierInFlightUnmanaged(pending)
        ));
      if (canHoldLegacyQueued) {
        pending.notSent = false;
        pending.unknown = false;
        delete pending.failed;
        pending.kind = 'local-queued';
        pending.localQueuePayload = { text, images: [...images], identity, hostID };
        pending.status = '已排队 · 等待上一条消息处理后自动发送';
        if (this.canRetry(pending)) {
          const owned = new Set(ownedFailures);
          this.uploadFailures = (this.uploadFailures || []).filter((failure) => !owned.has(failure));
          if (this.uploadReadyVersion === ownedReadyVersion) this.uploadReady = '';
          this.notice.textContent = '上一条消息仍在终端排队中，本条已暂存，将在上一条处理后自动发送';
        }
      } else {
        pending.kind = 'failed';
        pending.code = result.code || '';
        pending.failed = errMsg || '发送未完成，请检查终端';
        if (result.code === 'dialog' || result.code === 'dialog_enter') {
          this.showTerminalDialogCard?.({ message: errMsg || '终端当前存在待确认的对话框，本次消息未发送。' });
        }
        // Only the latest send may restore this slot, even if its receipt was
        // removed. A complete user draft saved during delivery still wins.
        if (!draftSend.supersededBy && !draftSend.edited) {
          const drafts = loadDrafts(store, draftStoreKey), hasNewDraft = drafts.has(draftID);
          if (savedDraft && !hasNewDraft) setDraft(drafts, store, draftStoreKey, draftID, savedDraft, savedDraft.at);
          if (!hasNewDraft && this.canRetry(pending) && this.draftID === draftID && !this.input.value && !this.attachments.length) {
            this.retryIntent = pending;
            this.draftCaret = null; this.input.value = draft; this.attachments = attachments; this.renderAttachments(); this.resizeInput();
            this.saveDraft();
            this.notice.textContent = errMsg
              ? `${errMsg}；原消息已放回输入框，直接发送重试，编辑后作为新消息发送`
              : '原消息已放回输入框；直接发送重试，编辑后作为新消息发送';
          }
        }
      }
    }
    this.reconcilePending(this.windowPage?.items);
    this.renderPending();
    if (pending.kind === 'local-queued') void this.flushLocalQueuedUnmanaged();
    if (wasHistory) {
      if ((result.ok || pending.kind === 'local-queued') && this.canRetry(pending)) {
        this.userScrollUntil = 0;
        this.userScrollAwayUntil = 0;
        this.pendingScrollRestore = null;
        if (this.windowPage?.later) {
          this.stuck = true;
          void this.load('latest');
        } else {
          this.mode = 'latest';
          this.bottom();
          this.poll();
        }
      }
    } else {
      this.poll();
    }
  }
  renderBackgroundStatus(card = this.currentCard()) {
    if (!this.bgStatus || typeof backgroundActivitySummary !== 'function') return;
    const dead = this.isDead() || !!this.p?.exited;
    this.delegations?.sync(card);
    const summary = dead ? null : backgroundActivitySummary(card, !!this.delegations && !!this.p.agent?.run);
    const run = this.p?.agent?.run || '';
    let actionKind = '';
    let actionLabel = '';
    if (summary?.bgCount > 0) {
      if (run) {
        actionKind = 'managed-bg';
        actionLabel = '查看后台';
      } else {
        actionKind = 'terminal';
        actionLabel = '去终端查看';
      }
    }
    const key = summary
      ? `${summary.text}\0${summary.title}\0${actionKind}\0${actionLabel}`
      : '';
    if (key === this.bgStatusKey) return;
    this.bgStatusKey = key;
    const hidingBtn = !summary || !actionKind;
    const restoreFocus = hidingBtn && this.bgActionBtn && typeof this.holdControlFocus === 'function'
      ? this.holdControlFocus(this.bgActionBtn)
      : null;
    if (!summary) {
      if (!this.bgStatus.hidden) this.bgStatus.hidden = true;
      if (this.bgText) {
        if (this.bgText.textContent) this.bgText.textContent = '';
        if (this.bgText.title) this.bgText.title = '';
      }
      if (this.bgActionBtn) {
        if (!this.bgActionBtn.hidden) this.bgActionBtn.hidden = true;
        if (this.bgActionBtn.textContent) this.bgActionBtn.textContent = '';
        if (this.bgActionBtn.title) this.bgActionBtn.title = '';
        if (this.bgActionBtn.getAttribute?.('aria-label') !== '查看后台活动') {
          this.bgActionBtn.setAttribute?.('aria-label', '查看后台活动');
        }
        if (this.bgActionBtn.dataset?.action) delete this.bgActionBtn.dataset.action;
      }
      restoreFocus?.(this.input);
      return;
    }
    if (this.bgStatus.hidden) this.bgStatus.hidden = false;
    if (this.bgText) {
      if (this.bgText.textContent !== summary.text) this.bgText.textContent = summary.text;
      const nextTitle = summary.title || summary.text;
      if (this.bgText.title !== nextTitle) this.bgText.title = nextTitle;
    }
    if (this.bgActionBtn) {
      const hasAction = !!actionKind;
      if (this.bgActionBtn.hidden !== !hasAction) this.bgActionBtn.hidden = !hasAction;
      if (hasAction) {
        if (this.bgActionBtn.textContent !== actionLabel) this.bgActionBtn.textContent = actionLabel;
        if (this.bgActionBtn.getAttribute?.('aria-label') !== actionLabel) {
          this.bgActionBtn.setAttribute?.('aria-label', actionLabel);
        }
        if (this.bgActionBtn.dataset && this.bgActionBtn.dataset.action !== actionKind) {
          this.bgActionBtn.dataset.action = actionKind;
        }
        const btnTitle = actionKind === 'managed-bg'
          ? '查看后台运行中的命令列表与输出'
          : '切换到终端视图查看后台命令';
        if (this.bgActionBtn.title !== btnTitle) this.bgActionBtn.title = btnTitle;
      } else {
        if (this.bgActionBtn.textContent) this.bgActionBtn.textContent = '';
        if (this.bgActionBtn.title) this.bgActionBtn.title = '';
        if (this.bgActionBtn.getAttribute?.('aria-label') !== '查看后台活动') {
          this.bgActionBtn.setAttribute?.('aria-label', '查看后台活动');
        }
        if (this.bgActionBtn.dataset?.action) delete this.bgActionBtn.dataset.action;
        restoreFocus?.(this.input);
      }
    }
  }
  openBackgroundActivity() {
    if (this.disposed || this.isDead() || this.p?.exited) return;
    const action = this.bgActionBtn?.dataset?.action || '';
    if (action === 'managed-bg') {
      const run = this.p?.agent?.run || '';
      if (!run) return;
      const label = typeof this.p?.label === 'function' ? this.p.label() : (this.currentCard()?.title || this.agentLabel);
      const hostID = this.p?.hostID || '';
      const loader = this._loadBgCommandsModule ? this._loadBgCommandsModule() : import('./bg-commands.js');
      void Promise.resolve(loader)
        .then((m) => {
          if (!this.disposed && !this.isDead() && !this.p?.exited && (this.p?.agent?.run || '') === run) {
            return m?.openBackground?.(run, label, hostID);
          }
        })
        .catch(() => {});
      return;
    }
    if (action === 'terminal') {
      this.setActive(false, true);
    }
  }
  renderRun(card) {
    this.renderBackgroundStatus?.(card);
    this.delegations?.tick();
    const working = card?.state === 'working';
    const compacting = !!card?.compacting;
    const busy = working || compacting;
    const turnRunning = processTurnRunning(card);
    if (turnRunning !== true) this.settleStreamingTurnMessages?.();
    if (this.mode === 'latest') {
      for (const proc of this.latestProcessNodes || []) {
        proc._procSetLive?.(true);
        proc._procSetTurnRunning?.(proc._procIsLast ? turnRunning : (turnRunning === false ? false : null));
        proc._procTick?.();
      }
    } else {
      for (const proc of this.latestProcessNodes || []) {
        proc._procSetLive?.(false);
      }
    }
    const restore = !busy && (this.stopFocus || (typeof this.holdControlFocus === 'function' ? this.holdControlFocus(this.stopBtn) : null));
    if (!busy) {
      this.syncRunTick?.(!!this.delegations?.timing);
      if (!this.runStatus.hidden) this.runStatus.hidden = true;
      this.syncStopControl();
      if (this.sendBtn.title !== '发送消息 · Enter') this.sendBtn.title = '发送消息 · Enter';
      this.stopFocus = null; restore?.(this.input); return;
    }
    if (this.runStatus.hidden) {
      this.runStatus.hidden = false;
      this.syncStopControl();
    }
    const unmanaged = !this.p?.agent?.run && !this.identity?.run;
    const title = unmanaged
      ? '手动启动的 CLI 不支持排队；仅在终端停在空输入框时直接写入，否则发送会被拒绝'
      : '发送消息 · 运行时由现有投递规则处理';
    if (this.sendBtn.title !== title) this.sendBtn.title = title;
    const proj = this.projection();
    if (compacting) {
      if (this.runTime && this.runTime.textContent !== '') this.runTime.textContent = '';
      const since = card.compactingAt || '';
      const elapsed = since ? chatElapsed(since) : '';
      const compactText = elapsed && elapsed !== '计时中'
        ? `正在压缩上下文… · 已用时 ${elapsed}`
        : '正在压缩上下文…';
      if (this.runText.textContent !== compactText) this.runText.textContent = compactText;
      this.syncRunTick?.(!!since && elapsed !== '计时中');
      return;
    }
    if (proj.activeToolLabel === undefined) {
      let label = '';
      const turn = proj.groups.at(-1);
      const kids = turn?.children;
      if (kids) {
        outer: for (let i = kids.length - 1; i >= 0; i--) {
          const it = kids[i];
          if (it.kind === 'reads') {
            for (let j = it.children.length - 1; j >= 0; j--) {
              const sub = it.children[j];
              if (sub.type === 'tool' && sub.kind !== 'user-notice' && !sub.done) { label = sub.label || ''; break outer; }
            }
          } else if (it.type === 'tool' && it.kind !== 'user-notice' && !it.done) {
            label = it.label || '';
            break;
          }
        }
      }
      proj.activeToolLabel = label;
    }
    const action = (this.mode !== 'history' && proj.activeToolLabel) || card.activity || (this.sessionMode ? '正在工作…' : '正在回复');
    if (this.runText.textContent !== action) this.runText.textContent = action;
    if (this.runTime) {
      const time = chatElapsed(card.stateStartedAt || proj.lastUser?.at || card.stateAt);
      if (this.runTime.textContent !== time) this.runTime.textContent = time;
    }
    this.syncRunTick?.(true);
  }
  stopRunTick() {
    if (this.runTickTimer) {
      clearTimeout(this.runTickTimer);
      this.runTickTimer = null;
    }
  }
  syncRunTick(active) {
    if (!active || this.disposed || typeof setTimeout !== 'function' || typeof clearTimeout !== 'function'
      || typeof this.canRender !== 'function' || !this.canRender()) {
      this.stopRunTick();
      return;
    }
    if (this.runTickTimer) return;
    this.runTickTimer = setTimeout(() => {
      this.runTickTimer = null;
      if (this.disposed || !this.canRender()) return;
      this.renderRun(this.currentCard());
    }, 1000);
    this.runTickTimer?.unref?.();
  }
  async interrupt() {
    this.syncRun();
    const targetRun = this.identity?.run || this.unboundWritable?.run || '';
    if ((!this.identity && !targetRun) || this.stopBtn.disabled) return;
    const context = this.sessionContext();
    const seq = this.interruptSeq = (this.interruptSeq || 0) + 1;
    this.stopBtn.disabled = true;
    if (this.stopAction) this.stopAction.disabled = true;
    try {
      const res = targetRun ? await this.api.interruptAgent(targetRun) : await this.api.interruptTerminal(this.p.id, context.identity);
      if (this.interruptSeq !== seq || !this.sameSession(context)) return;
      this.notice.textContent = res.sent ? res.stopped ? '已打断' : '已发送打断，请等待 CLI 停下' : '这一轮已停止';
      bus.emit('agents-changed');
    } catch (e) {
      if (this.interruptSeq === seq && this.sameSession(context)) { this.stopFocus?.(); this.stopFocus = null; this.notice.textContent = `打断失败：${e.message}`; }
    } finally {
      if (!this.disposed && this.interruptSeq === seq && this.sameSession(context)) {
        this.stopBtn.disabled = false;
        if (this.stopAction) this.stopAction.disabled = false;
      }
    }
  }
  cancelQueueRead() {
    this.queueController?.abort();
    this.queueController = null;
    this.queueLoading = false;
    this.queueDirty = false;
    this.queueSeq = (this.queueSeq || 0) + 1;
  }
  hasLocalQueuedOrPasted() {
    return (this.pending || []).some((it) => (it.kind === 'queued' || it.kind === 'pasted') && !!it.queueItemId && this.canRetry(it));
  }
  async syncQueue({ force = false } = {}) {
    if (this.disposed) return;
    const run = this.p?.agent?.run || '';
    if (!run || typeof this.api?.queue !== 'function') return;
    if (!this.canRender()) return;
    const card = this.currentCard();
    const need = force
      || (card?.queued || 0) > 0
      || (card?.nativeUnknown || 0) > 0
      || !!(this.queuePanel && !this.queuePanel.hidden)
      || this.hasLocalQueuedOrPasted();
    if (!need) return;
    if (this.queueLoading) {
      this.queueDirty = true;
      return;
    }
    const ctl = new AbortController();
    this.queueController = ctl;
    this.queueLoading = true;
    this.queueDirty = false;
    const context = this.sessionContext();
    const seq = this.queueSeq = (this.queueSeq || 0) + 1;
    let qv = null;
    try {
      qv = await this.api.queue(run, { signal: ctl.signal });
    } catch {
      qv = null;
    } finally {
      if (this.queueController === ctl) this.queueController = null;
      if (seq === this.queueSeq) this.queueLoading = false;
    }
    if (this.disposed || ctl.signal.aborted || seq !== this.queueSeq || !this.sameSession(context)) return;
    if (qv && typeof qv === 'object') this.applyQueueView(qv, { syncBadge: false });
    if (this.queueDirty && this.canRender() && !this.disposed) {
      this.queueDirty = false;
      void this.syncQueue();
    }
  }
  applyQueueView(qv, { syncBadge = true } = {}) {
    if (!qv || typeof qv !== 'object' || this.disposed) return;
    this.queueView = qv;
    const run = this.p?.agent?.run || '';
    if (syncBadge && run && typeof chatQueueActions?.setQueued === 'function' && typeof queueCounts === 'function') {
      const counts = queueCounts(qv);
      chatQueueActions.setQueued(run, counts.pending, counts.history, qv.nativeSourcesError || '', this.p.hostID);
    }
    if (this.pending?.length) {
      const itemsById = new Map((qv.items || []).map((it) => [it.id, it]));
      const laterIds = new Set((qv.later || []).map((it) => it.id));
      const sentSet = new Set(Array.isArray(qv.sent) ? qv.sent : []);
      const sentOffsets = qv.sentOffsets && typeof qv.sentOffsets === 'object' ? qv.sentOffsets : null;
      const pastedOutId = qv.pastedOut?.id || '';
      const unknownMsg = typeof UNKNOWN_DELIVERY_MESSAGE === 'string' ? UNKNOWN_DELIVERY_MESSAGE : '接收结果未知 · 请查看原会话';
      const nextPending = [];
      let pendingChanged = false;
      for (const p of this.pending) {
        if (!((p.kind === 'queued' || p.kind === 'pasted') && p.queueItemId && this.canRetry(p))) {
          nextPending.push(p);
          continue;
        }
        const qid = p.queueItemId;
        if (p.kind === 'queued') {
          if (itemsById.has(qid)) {
            const qi = itemsById.get(qid);
            const textTruncated = Array.isArray(qi.truncatedFields) && qi.truncatedFields.includes('text');
            if (typeof qi.text === 'string' && (qi.text || qi.images?.length) && !textTruncated && p.text !== qi.text) {
              p.text = qi.text;
              pendingChanged = true;
            }
            if (qi.deliveryUnknown) {
              p.kind = 'unknown'; p.unknown = true; p.status = unknownMsg; pendingChanged = true;
            } else if (qi.native) {
              if (qi.native.state === 'accepted') {
                p.kind = 'native-accepted'; p.confirmed = true; p.status = 'Codex 已接收'; pendingChanged = true;
              } else {
                p.kind = 'unknown'; p.unknown = true; p.status = unknownMsg; pendingChanged = true;
              }
            } else if (qi.pasted) {
              p.kind = 'pasted'; p.status = chatReceiptStatus({ ok: true, pasted: true }); pendingChanged = true;
            }
            nextPending.push(p);
          } else if (laterIds.has(qid)) {
            nextPending.push(p);
          } else if (sentSet.has(qid)) {
            p.kind = 'delivered';
            p.queueDelivered = true;
            p.deliveredAt = Date.now();
            p.status = chatReceiptStatus({ ok: true, delivered: true });
            if (sentOffsets && Number.isFinite(sentOffsets[qid]) && !p.clearedFromSession && !p.reboundFromCleared) p.boundaryOffset = sentOffsets[qid];
            pendingChanged = true;
            nextPending.push(p);
          } else {
            pendingChanged = true;
          }
        } else {
          if (pastedOutId && pastedOutId === qid) {
            pendingChanged = true;
          } else if (itemsById.has(qid)) {
            const qi = itemsById.get(qid);
            if (qi.deliveryUnknown) {
              p.kind = 'unknown'; p.unknown = true; p.status = unknownMsg; pendingChanged = true;
            }
            nextPending.push(p);
          } else if (sentSet.has(qid)) {
            p.kind = 'delivered';
            p.queueDelivered = true;
            p.deliveredAt = Date.now();
            p.status = chatReceiptStatus({ ok: true, delivered: true });
            if (sentOffsets && Number.isFinite(sentOffsets[qid]) && !p.clearedFromSession && !p.reboundFromCleared) p.boundaryOffset = sentOffsets[qid];
            pendingChanged = true;
            nextPending.push(p);
          } else {
            pendingChanged = true;
          }
        }
      }
      if (pendingChanged) this.pending = nextPending;
    }
    this.reconcilePending(this.windowPage?.items);
    this.renderQueue();
    this.renderPending();
    this.updateDeliveryControls(this.currentCard());
  }
  renderQueue() {
    if (!this.queuePanel) return;
    const v = this.queueView;
    const run = this.p?.agent?.run || '';
    const items = Array.isArray(v?.items) ? v.items : [];
    const later = Array.isArray(v?.later) ? v.later : [];
    const pendingItems = items.filter((it) => !queuedActions(it).readonly);
    const sendable = pendingItems.filter((it) => !queuedActions(it).detached).length;
    const unknownItems = items.filter(isQueueItemUnknown);
    if (!run || !v || (!pendingItems.length && !later.length && !unknownItems.length)) {
      if (!this.queuePanel.hidden) this.queuePanel.hidden = true;
      if (this.queueRenderKey !== '') {
        this.queueRenderKey = '';
        this.queuePanel.replaceChildren();
      }
      return;
    }
    const waitingBlocked = typeof sendNowBlocked === 'function'
      ? sendNowBlocked(v.state)
      : (v.state === 'waiting' ? 'Agent 正在等你回答，请先回答或改为排队' : '');
    const unknownBlocked = unknownItems.length ? '有接收结果未知的记录，请查看原会话；不会再次发送' : '';
    const blocked = waitingBlocked || unknownBlocked;
    const totalPending = sendable + later.length;
    const saved = pendingItems.length - sendable;
    // Routine waits fit on the message itself. Preserve any specific hold
    // (permission, draft, disconnection, handoff…) and its recovery actions.
    const waiting = v.hold === 'Agent 在等你回答，回答后它继续工作，完成后再送达';
    const busy = v.hold === 'Agent 正在工作，完成后按顺序送达';
    const reason = (!busy && !waiting && v.hold) || v.notice || '';
    const ordinary = !reason && !v.ended && !saved && !unknownItems.length && !later.length
      && pendingItems.every(it => !it.parked && !it.pasted);
    const single = ordinary && pendingItems.length === 1;
    const waitLabel = waiting || waitingBlocked ? '待你回答' : busy || v.state === 'working' ? '本轮结束后发送' : '等待发送';
    const key = JSON.stringify({
      run, state: v.state || '', ended: !!v.ended, hold: v.hold || '', notice: v.notice || '',
      blocked, acting: !!this.queueActing, expanded: !!this.queueExpanded,
      hasDetail: typeof chatQueueActions?.openQueue === 'function',
      canResume: typeof chatQueueActions?.resumeRun === 'function',
      pending: pendingItems.map((it) => [it.id, it.text, it.images?.length || 0, it.source, !!it.parked, !!it.pasted, !!it.target]),
      later: later.map((it) => [it.id, it.text, it.images?.length || 0, it.not_before, it.source]),
      unknown: unknownItems.map((it) => [it.id, it.text, it.images?.length || 0, !!it.native, it.native?.state || '', it.deliveryUnknown || '']),
    });
    if (key === this.queueRenderKey && !this.queuePanel.hidden) return;
    this.queueRenderKey = key;
    const summaryText = [totalPending && `排队 ${totalPending} 条`, saved && `原会话 ${saved} 条`,
      unknownItems.length && `接收状态未知 ${unknownItems.length} 条`].filter(Boolean).join(' · ');
    const openDetails = typeof chatQueueActions?.openQueue === 'function'
      ? () => chatQueueActions.openQueue(run, { hostID: this.p.hostID }) : null;
    const headActs = !single && h('div.chat-queue-head-acts',
      v.ended && totalPending > 0 ? h('button.btn.sm.primary.chat-queue-resume', {
        type: 'button',
        onclick: () => this.resumeOrRestart(),
      }, '续接并送达') : null,
      (reason || v.ended || unknownItems.length > 0) ? h('button.btn.sm.chat-queue-terminal', {
        type: 'button',
        onclick: () => this.setActive(false, true),
      }, '去终端查看') : null,
      sendable > 1 && !v.ended ? h('button.btn.sm.chat-queue-flush', {
        type: 'button',
        disabled: !!blocked || !!this.queueActing,
        title: blocked || '按顺序立即发送全部排队消息',
        onclick: () => this.runQueueAction(() => this.api.flushQueue(run), '已发送'),
      }, '全部立即发送') : null,
      openDetails ? h('button.btn.sm.chat-queue-detail', {
        type: 'button', onclick: openDetails,
      }, '队列详情') : null);
    const head = !single && h('div.chat-queue-head',
      h('span.chat-queue-title', summaryText),
      headActs);
    const holdBar = reason ? h('div.chat-queue-hold', { role: 'status' }, reason) : null;
    const srcOf = (source) => (typeof sourceLabel === 'function' ? sourceLabel(source) : source || '');
    const rowModels = [
      ...pendingItems.map((it) => ({ kind: 'pending', it })),
      ...later.map((it) => ({ kind: 'later', it })),
      ...unknownItems.map((it) => ({ kind: 'unknown', it })),
    ];
    const folded = rowModels.length > 4 && !this.queueExpanded;
    const shownModels = folded ? rowModels.slice(0, 3) : rowModels;
    const rows = shownModels.map(({ kind, it }) => {
      if (kind === 'pending') {
        const act = queuedActions(it);
        const badges = [];
        if (it.parked) badges.push(h('span.chat-queue-badge.is-warn', act.detached ? act.mark : '会话已清空'));
        if (it.pasted && !act.detached) badges.push(h('span.chat-queue-badge.is-warn', '待确认：已在输入框'));
        if (it.images?.length) badges.push(h('span.chat-queue-badge', `附图 ${it.images.length} 张`));
        const src = it.source && it.source !== 'chat' ? srcOf(it.source) : '';
        if (src) badges.push(h('span.chat-queue-src', src));
        return h('div.chat-queue-row', { dataset: { id: it.id } },
          h('div.chat-queue-main',
            h('span.chat-queue-text', { title: it.text || chatImageSummary(it) }, outgoingPreview(it)),
            badges.length ? h('div.chat-queue-meta', ...badges) : null),
          h('div.chat-queue-row-acts',
            act.detached || (ordinary && blocked) || v.ended ? null : h('button.btn.sm.chat-queue-send-now', {
              type: 'button',
              disabled: !!blocked || !!this.queueActing,
              title: blocked || act.sendTitle,
              onclick: () => this.runQueueAction(() => this.api.sendQueued(run, it.id), '已发送'),
            }, single ? icon('bolt') : null, act.send || '立即发送'),
            single ? h(openDetails ? 'button.chat-queue-state.chat-queue-detail' : 'span.chat-queue-state',
              openDetails ? { type: 'button', title: '查看队列详情', onclick: openDetails } : {},
              icon('clock'), h('span', h('span.chat-queue-prefix', '已排队 · '), waitLabel)) : null,
            h('button.btn.sm.chat-queue-withdraw', {
              type: 'button', title: '撤回排队消息', 'aria-label': '撤回排队消息',
              disabled: !!this.queueActing,
              onclick: () => this.runQueueAction(() => this.api.withdrawQueued(run, it.id), act.withdrawn || '已撤回', { isWithdraw: true }),
            }, single ? icon('x') : '撤回')));
      }
      if (kind === 'later') {
        const whenLabel = typeof laterText === 'function' ? laterText(it.not_before) : '定时发送';
        return h('div.chat-queue-row.is-later', { dataset: { id: it.id } },
          h('div.chat-queue-main',
            h('span.chat-queue-text', { title: it.text || chatImageSummary(it) }, outgoingPreview(it)),
            h('div.chat-queue-meta', h('span.chat-queue-badge', whenLabel), ...(it.images?.length ? [h('span.chat-queue-badge', `附图 ${it.images.length} 张`)] : []), it.source ? h('span.chat-queue-src', srcOf(it.source)) : null)),
          h('div.chat-queue-row-acts',
            h('button.btn.sm.chat-queue-withdraw', {
              type: 'button',
              disabled: !!this.queueActing,
              onclick: () => this.runQueueAction(() => this.api.withdrawQueued(run, it.id), '已取消定时发送', { isWithdraw: true }),
            }, '取消')));
      }
      return h('div.chat-queue-row.is-unknown', { dataset: { id: it.id } },
        h('div.chat-queue-main',
          h('span.chat-queue-text', { title: it.text || chatImageSummary(it) }, outgoingPreview(it)),
          h('div.chat-queue-meta', h('span.chat-queue-badge.is-warn', it.native ? '接收结果未知' : '终端接收结果未知'), ...(it.images?.length ? [h('span.chat-queue-badge', `附图 ${it.images.length} 张`)] : []))),
        h('div.chat-queue-row-acts',
          typeof chatQueueActions?.openQueue === 'function' ? h('button.btn.sm.chat-queue-detail', {
            type: 'button',
            onclick: () => chatQueueActions.openQueue(run, { hostID: this.p.hostID }),
          }, '查看队列') : null));
    });
    const footer = rowModels.length > 4
      ? h('button.btn.sm.chat-queue-more', {
        type: 'button',
        'aria-expanded': String(!folded),
        onclick: () => { this.queueExpanded = !this.queueExpanded; this.renderQueue(); },
      }, folded ? `还有 ${rowModels.length - 3} 条` : '收起')
      : null;
    this.queuePanel.hidden = false;
    this.queuePanel.classList.toggle('is-single', single);
    this.queuePanel.replaceChildren(...(head ? [head] : []), ...(holdBar ? [holdBar] : []), h('div.chat-queue-rows', ...rows), ...(footer ? [footer] : []));
  }
  async runQueueAction(fn, okNotice = '', { isWithdraw = false } = {}) {
    if (this.queueActing || this.disposed) return;
    const context = this.sessionContext();
    this.queueActing = true;
    this.queueRenderKey = '';
    this.renderQueue();
    this.cancelQueueRead();
    try {
      const res = await fn();
      if (!this.sameSession(context)) return;
      const qv = res?.queue || (res && Array.isArray(res.items) ? res : null);
      if (qv) this.applyQueueView(qv, { syncBadge: true });
      else void this.syncQueue({ force: true });
      if (okNotice) {
        const unknown = typeof isDeliveryUnknown === 'function'
          ? isDeliveryUnknown(res)
          : !res?.item?.native && !!(res?.unknown || res?.item?.deliveryUnknown || res?.mayHaveBeenDelivered);
        this.notice.textContent = res?.item?.native
          ? (typeof nativeLabel === 'function' ? nativeLabel(res.item) : (res.item.native.state === 'accepted' ? 'Codex 已接收' : '接收结果未知'))
          : unknown
            ? (typeof UNKNOWN_DELIVERY_MESSAGE === 'string' ? UNKNOWN_DELIVERY_MESSAGE : '接收结果未知 · 请查看原会话')
            : res?.delivered === false && res?.queue?.nativeHistory
              ? '交接状态已更新，请查看记录'
              : okNotice;
      }
      this.poll();
    } catch (e) {
      if (!this.sameSession(context)) return;
      this.notice.textContent = isWithdraw && typeof withdrawFailure === 'function'
        ? withdrawFailure(e).text
        : (e?.message || '队列操作失败');
      void this.syncQueue({ force: true });
    } finally {
      this.queueActing = false;
      if (!this.disposed) {
        this.queueRenderKey = '';
        this.renderQueue();
        this.updateDeliveryControls(this.currentCard());
      }
    }
  }
  pruneAttachmentPreviews(forceAll = false) {
    const map = this.attachmentPreviews;
    if (!map?.size) return;
    const revoke = (entry) => {
      if (entry?.blob && entry.url && typeof URL !== 'undefined' && typeof URL.revokeObjectURL === 'function') {
        try { URL.revokeObjectURL(entry.url); } catch { /* already revoked */ }
      }
    };
    if (forceAll) {
      for (const entry of map.values()) revoke(entry);
      map.clear();
      return;
    }
    const used = new Set();
    for (const a of this.attachments || []) if (a?.title) used.add(a.title);
    for (const it of this.pending || []) {
      for (const a of it?.attachments || []) if (a?.title) used.add(a.title);
    }
    for (const it of this.sending || []) {
      for (const a of it?.attachments || []) if (a?.title) used.add(a.title);
    }
    for (const [path, entry] of [...map.entries()]) {
      if (!used.has(path)) {
        revoke(entry);
        map.delete(path);
      }
    }
  }
  renderAttachments() {
    const liveEditEl = this.editingComment ? this.attachmentList?.querySelector?.('.chat-comment-edit') : null;
    const liveEditValue = liveEditEl && liveEditEl._editingComment === this.editingComment ? liveEditEl.value : null;
    this.unbindCommentEditIme?.();
    this.unbindCommentEditIme = null;
    this.flushCommentEdit = null;
    if (this.editingComment && !this.attachments.includes(this.editingComment)) {
      this.editingComment = null;
    }
    const gallery = [];
    const previewByAttachment = new Map();
    for (const a of this.attachments) {
      const preview = a.kind !== 'message' && a.kind !== 'comment' && a.title ? this.attachmentPreviews?.get(a.title) : null;
      if (preview?.url) {
        const file = {
          hostID: this.p.hostID,
          url: preview.url,
          leafUrl: preview.blob ? undefined : preview.leafUrl,
          name: a.label || preview.name,
          path: preview.blob ? undefined : a.title,
          ctx: this.p.ctx,
          terminal: this.p.id,
        };
        previewByAttachment.set(a, { preview, file, index: gallery.length });
        gallery.push(file);
      }
    }
    const removeAttachment = (target, { resize = false } = {}) => {
      this.editDraft();
      this.attachments = this.attachments.filter((it) => it !== target);
      this.pruneAttachmentPreviews();
      const editKeptOpen = !!(this.editingComment && this.flushCommentEdit && !this.flushCommentEdit({ restoreFocus: false, silentInvalid: false, render: false }));
      this.saveDraft();
      this.renderAttachments();
      if (resize) this.resizeInput();
      if (!editKeptOpen) this.focus();
    };
    let commentNumber = 0;
    let focusEditInput = null;
    this.attachmentList.replaceChildren(...this.attachments.map((a) => {
      const item = previewByAttachment.get(a);
      if (item) {
        const { preview, file, index } = item;
        const img = h('img', { src: typeof mediaURL === 'function' ? mediaURL(preview.url) : preview.url, alt: a.label || '图片', loading: 'lazy', decoding: 'async' });
        const previewBtn = h('button.chat-attachment-preview', {
          type: 'button',
          title: a.label || a.title || '预览图片',
          'aria-label': `预览图片 ${a.label || ''}`.trim(),
          onmousedown: (e) => e.preventDefault(),
        }, img);
        previewBtn.addEventListener?.('click', () => {
          this.openChatImage(file, { images: gallery, index });
        });
        img.addEventListener?.('error', () => {
          previewBtn.replaceChildren(h('span.chat-attachment-fallback', a.label || '图片'));
        }, { once: true });
        return h('span.chat-attachment.chat-attachment-image', { title: a.title || a.text },
          previewBtn,
          h('button.chat-attachment-remove', {
            type: 'button',
            'aria-label': `移除附件 ${a.label}`,
            onmousedown: (e) => e.preventDefault(),
            onclick: () => removeAttachment(a),
          }, icon('x')));
      }
      if (a.kind === 'comment') {
        const num = ++commentNumber;
        if (a === this.editingComment) {
          const initialEditValue = liveEditValue !== null ? liveEditValue : (a.comment || '');
          const editInput = h('input.chat-comment-edit', {
            type: 'text',
            value: initialEditValue,
            placeholder: '添加可选评论…',
            'aria-label': `编辑评论 ${num} 内容`,
            autocomplete: 'off',
          });
          editInput.value = initialEditValue;
          editInput._editingComment = a;
          const editIme = createImeGuard();
          this.unbindCommentEditIme = bindImeGuard(editInput, editIme);
          let settled = false;
          const cancelEdit = (restoreFocus = true, { render = true } = {}) => {
            if (settled) return;
            settled = true;
            this.editingComment = null;
            this.flushCommentEdit = null;
            this.unbindCommentEditIme?.();
            this.unbindCommentEditIme = null;
            if (render) this.renderAttachments();
            if (restoreFocus && !this.disposed) this.focus();
          };
          const commitEdit = (nextRaw, { restoreFocus = true, silentInvalid = false, render = true } = {}) => {
            if (settled) return false;
            if (typeof messageComment !== 'function') { cancelEdit(restoreFocus, { render }); return false; }
            const { quote, error } = messageComment(a.excerpt || '', {
              speaker: a.speaker || 'Agent',
              comment: nextRaw,
              messageId: a.messageId || '',
              offset: Number.isInteger(a.offset) ? a.offset : null,
            });
            if (error) {
              if (silentInvalid) { cancelEdit(false, { render }); return false; }
              this.notice.textContent = error;
              return false;
            }
            const refs = this.attachments.map((it) => (it === a ? quote : it));
            if (typeof quoteDraftFits === 'function' && !quoteDraftFits({ text: this.input.value, caret: this.draftCaret ?? this.input.selectionStart, refs, ws: this.p.ws })) {
              if (silentInvalid) { cancelEdit(false, { render }); return false; }
              this.notice.textContent = '修改评论后草稿超过 20 KiB，请缩短评论内容';
              return false;
            }
            settled = true;
            this.selectionBar?.remapCommentAnchor?.(a, quote);
            this.editingComment = null;
            this.flushCommentEdit = null;
            this.unbindCommentEditIme?.();
            this.unbindCommentEditIme = null;
            this.editDraft();
            this.attachments = refs;
            this.saveDraft();
            if (render) {
              this.renderAttachments();
              this.resizeInput();
            }
            if (restoreFocus && !this.disposed) this.focus();
            return true;
          };
          this.flushCommentEdit = ({ restoreFocus = false, silentInvalid = true, render = true } = {}) => {
            if (settled || this.editingComment !== a) return false;
            const nextVal = editInput.value;
            if (nextVal !== (a.comment || '')) {
              return commitEdit(nextVal, { restoreFocus, silentInvalid, render });
            }
            cancelEdit(restoreFocus, { render });
            return true;
          };
          editInput.addEventListener('keydown', (e) => {
            e.stopPropagation();
            if (editIme.ownsKeyDown(e)) return;
            if (e.key === 'Enter' && !e.shiftKey && !e.altKey && !e.ctrlKey && !e.metaKey) {
              e.preventDefault();
              commitEdit(editInput.value, { restoreFocus: true });
              return;
            }
            if (e.key === 'Escape') {
              e.preventDefault();
              cancelEdit(true);
            }
          });
          const saveBtn = h('button.icon-btn.chat-comment-edit-save', {
            type: 'button',
            title: '保存 · Enter',
            'aria-label': '保存评论',
            onmousedown: (e) => e.preventDefault(),
            onclick: () => commitEdit(editInput.value, { restoreFocus: true }),
          }, icon('check'));
          const cancelBtn = h('button.icon-btn.chat-comment-edit-cancel', {
            type: 'button',
            title: '取消 · Esc',
            'aria-label': '取消编辑',
            onmousedown: (e) => e.preventDefault(),
            onclick: () => cancelEdit(true),
          }, icon('x'));
          const chipEl = h('span.chat-attachment.chat-attachment-comment.is-editing', {
            dataset: { commentIndex: String(num) },
            onmousedown: (e) => { if (e.target !== editInput) e.preventDefault(); },
          },
          h('span.chat-comment-badge', { 'aria-hidden': 'true' }, String(num)),
          editInput,
          saveBtn,
          cancelBtn);
          chipEl.addEventListener('focusout', (e) => {
            if (settled || this.editingComment !== a) return;
            if (e.relatedTarget && chipEl.contains(e.relatedTarget)) return;
            this.flushCommentEdit?.({ restoreFocus: false, silentInvalid: false, render: true });
          });
          focusEditInput = editInput;
          return chipEl;
        }
        const { excerptSnippet, noteSnippet } = commentPreviewParts(a.excerpt, a.comment);
        const summary = noteSnippet || excerptSnippet || a.label || '';
        const copyKids = noteSnippet
          ? [h('span.chat-comment-note', noteSnippet), ...(excerptSnippet ? [h('span.chat-comment-excerpt', `「${excerptSnippet}」`)] : [])]
          : [h('span.chat-comment-excerpt-only', `「${excerptSnippet || a.label || ''}」`)];
        return h('span.chat-attachment.chat-attachment-comment', {
          dataset: { commentIndex: String(num) },
          title: a.title || a.text,
        },
        h('button.chat-attachment-comment-body', {
          type: 'button',
          'aria-label': `评论 ${num}：${summary}；点击定位原文并编辑`,
          onmousedown: (e) => { if (this.editingComment) e.preventDefault(); },
          onclick: () => {
            if (this.editingComment && this.flushCommentEdit && !this.flushCommentEdit({ restoreFocus: false, silentInvalid: false, render: false })) return;
            this.locateCommentSource(a);
            this.editingComment = a;
            this.renderAttachments();
          },
        },
        h('span.chat-comment-badge', { 'aria-hidden': 'true' }, String(num)),
        h('span.chat-comment-copy', ...copyKids)),
        h('button.chat-attachment-comment-remove', {
          type: 'button',
          'aria-label': `移除评论 ${num}`,
          title: '移除评论',
          onmousedown: (e) => e.preventDefault(),
          onclick: () => removeAttachment(a, { resize: true }),
        }, icon('x')));
      }
      return h('span.chat-attachment', { title: a.title || a.text },
        icon(a.kind === 'code' ? 'code' : 'file'), h('span', a.label), h('button', {
          type: 'button',
          'aria-label': `移除${a.kind === 'message' ? '引用' : '附件'} ${a.label}`,
          onmousedown: (e) => { if (this.editingComment) e.preventDefault(); },
          onclick: () => removeAttachment(a),
        }, '×'));
    }));
    if (focusEditInput) {
      focusEditInput.focus?.({ preventScroll: true });
      if (liveEditValue === null) focusEditInput.select?.();
    }
    this.updateComposer();
    this.selectionBar?.syncCommentAnchors?.(this.attachments);
    this.selectionBar?.syncBadgeNumber?.();
  }
  bindAttachments() {
    this.input.addEventListener('paste', (e) => {
      if (this.disposed || this.isDead() || this.waiting || this.input?.disabled) return;
      const files = [...(e.clipboardData?.files || [])], text = e.clipboardData?.getData('text/plain') || '';
      const hint = pasteImageHint(files.map((f) => f.type), !!text);
      if (hint) { e.preventDefault(); this.notice.textContent = '图片支持 PNG、JPEG、GIF、WebP；请先转换格式'; return; }
      const pick = pastedImages(files);
      if (!pick.images.length) return;
      e.preventDefault(); e.stopPropagation();
      if (text) { this.editDraft(); this.input.setRangeText(cleanText(text), this.input.selectionStart, this.input.selectionEnd, 'end'); this.resizeInput(); this.updateComposer(); this.saveDraft(); }
      if (pick.dropped) { this.notice.textContent = '一次最多粘贴 20 张图片，请分批添加'; return; }
      this.addFiles(pick.images, unsupportedImagesText(pick.unsupported));
    });
    const wanted = (dt) => dt && (hasFiles(dt.types) || isVscodeDrag(dt.types) || isRemoteDrag(dt.types) || [...dt.types].includes('text/uri-list'));
    this.composer.addEventListener('dragover', (e) => {
      if (this.disposed || !wanted(e.dataTransfer)) return;
      e.preventDefault(); e.stopPropagation();
      const canDrop = !this.isDead() && !this.waiting && !this.input?.disabled;
      this.composer.classList.toggle('drop-target', canDrop);
    });
    this.composer.addEventListener('dragleave', (e) => { if (!this.composer.contains(e.relatedTarget)) this.composer.classList.remove('drop-target'); });
    this.composer.addEventListener('drop', (e) => {
      if (!wanted(e.dataTransfer)) return;
      e.preventDefault(); e.stopPropagation(); this.composer.classList.remove('drop-target');
      if (this.refuseModelAttachment()) return;
      if (this.disposed || this.isDead()) {
        if (!this.disposed) this.notice.textContent = '会话已结束，无法添加附件';
        return;
      }
      // The Mac shell also attaches a transfer offer to a same-host drag.
      // Keep a local path as a draft reference without copying the file.
      const offer = readRemoteDrag(k => e.dataTransfer.getData(k));
      if ((offer || isRemoteDrag(e.dataTransfer.types)) && offer?.host !== this.p.hostID) { this.notice.textContent = '聊天暂不支持跨主机路径拖拽；请上传本地文件，或先传到当前主机'; return; }
      if (e.dataTransfer.files.length) this.addFiles([...e.dataTransfer.files]);
      else {
        const paths = vscodePaths((k) => e.dataTransfer.getData(k), e.dataTransfer.types).filter(safeForTerminal);
        if (!paths.length) { this.notice.textContent = '拖入的内容没有可用文件路径'; return; }
        if (!this.identity && !this.unboundWritable) { this.notice.textContent = '正在等待会话身份，请稍后添加附件'; return; }
        if (this.waiting || this.input?.disabled) return;
        if (this.attachments.length + paths.length > 20) { this.notice.textContent = '一条消息最多添加 20 个附件'; return; }
        for (const path of paths) {
          const img = RASTER_IMAGE_RE.test(path);
          const name = path.split('/').pop();
          this.attachPath(path, name, img);
          if (img && typeof fileURL === 'function') {
            try {
              const url = fileURL({ hostID: this.p.hostID, ws: this.p.ws, path, terminal: this.p.id });
              let leafUrl;
              try { leafUrl = fileURL({ hostID: this.p.hostID, ws: this.p.ws, path, terminal: this.p.id }, true, { leaf: true }); } catch { leafUrl = undefined; }
              const previews = this.attachmentPreviews ||= new Map();
              const prev = previews.get(path);
              if (prev?.blob && prev.url && typeof URL !== 'undefined' && typeof URL.revokeObjectURL === 'function') URL.revokeObjectURL(prev.url);
              previews.set(path, { url, leafUrl, blob: false, name });
            } catch { /* offline host degrades to chip */ }
          }
        }
        this.saveDraft(); this.renderAttachments();
      }
    });
  }
  refuseModelAttachment() {
    if (!this.modelSwitching) return false;
    this.notice.textContent = this.modelSwitching.attachmentNotice = '正在切换模型；这次附件尚未添加，请在恢复后重新粘贴、拖入或选择文件。正文可继续编辑。';
    return true;
  }
  attachPath(path, label, image, target = this.attachments) {
    if (!safeForTerminal(path)) throw Error('附件路径包含不可投递的控制字符');
    if (target.length >= 20) throw Error('一条消息最多添加 20 个附件');
    if (target === this.attachments) this.editDraft();
    if (image) {
      target.push({ label, title: path, image: true, text: path });
      return;
    }
    const engine = this.identity?.engine || this.unboundWritable?.engine || this.currentEngine();
    const ref = engine === 'claude' ? mention(path) : JSON.stringify(path);
    target.push({ label, title: path, text: `文件引用：${ref}` });
  }
  async addFiles(files, pasteWarning = '') {
    if (this.disposed) return;
    this.syncRun();
    if (this.refuseModelAttachment()) return;
    if (this.isDead() || this.p?.info?.alive === false) { this.notice.textContent = '会话已结束，无法添加附件'; return; }
    if (!this.identity && !this.unboundWritable) { this.notice.textContent = '正在等待会话身份，请稍后添加附件'; return; }
    if (this.waiting || this.input?.disabled) return;
    const bad = checkFiles(files);
    if (bad) { this.notice.textContent = bad; return; }
    if (this.attachments.length + files.length > 20) { this.notice.textContent = '一条消息最多添加 20 个附件'; return; }
    if (files.some((f) => f.type.startsWith('image/') && !isImageType(f.type))) { this.notice.textContent = '图片支持 PNG、JPEG、GIF、WebP；请先转换格式'; return; }
    if (files.some((f) => isImageType(f.type) && f.size > 10 << 20)) { this.notice.textContent = '图片超过 10 MiB，请先缩小'; return; }
    const context = this.sessionContext(), hostApi = this.api, batch = [], batchBlobs = [], names = files.map((file) => file.name || '未命名附件');
    const revokeBatchBlobs = () => {
      if (typeof URL === 'undefined' || typeof URL.revokeObjectURL !== 'function') return;
      for (const b of batchBlobs) { try { URL.revokeObjectURL(b.url); } catch { /* noop */ } }
      batchBlobs.length = 0;
    };
    const ctl = new AbortController(), controllers = this.uploadControllers ||= new Set();
    controllers.add(ctl);
    this.uploading = (this.uploading || 0) + 1;
    this.updateComposer();
    this.syncDraftPresence();
    this.updateUploadNotice();
    try {
      for (const file of files) {
        const image = isImageType(file.type);
        const form = new FormData(); form.append('file', file, file.name);
        const result = image ? await hostApi.pasteImage(file, { signal: ctl.signal }) : (await hostApi.upload(form, { signal: ctl.signal }))?.[0];
        // Navigation parks this Chat; its original session still owns the upload.
        if (ctl.signal.aborted || !this.sameSession(context) || this.isDead() || this.p?.info?.alive === false || this.waiting || this.input?.disabled) { revokeBatchBlobs(); return; }
        if (!result?.path) throw Error('上传没有返回文件路径');
        this.attachPath(result.path, file.name, image, batch);
        if (image && typeof URL !== 'undefined' && typeof URL.createObjectURL === 'function') {
          try { batchBlobs.push({ path: result.path, url: URL.createObjectURL(file), name: file.name || '图片' }); } catch { /* noop */ }
        }
      }
      if (ctl.signal.aborted || !this.sameSession(context) || this.isDead() || this.p?.info?.alive === false || this.waiting || this.input?.disabled) { revokeBatchBlobs(); return; }
      if (this.attachments.length + batch.length > 20) throw Error('一条消息最多添加 20 个附件');
      this.editDraft(); this.attachments.push(...batch);
      if (batchBlobs.length) {
        const previews = this.attachmentPreviews ||= new Map();
        for (const b of batchBlobs) {
          const prev = previews.get(b.path);
          if (prev?.blob && prev.url && prev.url !== b.url && typeof URL !== 'undefined' && typeof URL.revokeObjectURL === 'function') {
            try { URL.revokeObjectURL(prev.url); } catch { /* noop */ }
          }
          previews.set(b.path, { url: b.url, blob: true, name: b.name });
        }
        batchBlobs.length = 0;
      }
      this.saveDraft(); this.renderAttachments();
      this.uploadReadyVersion = (this.uploadReadyVersion || 0) + 1;
      this.uploadReady = '附件已就绪；点击发送才投递' + (pasteWarning ? `；${pasteWarning}` : '');
      this.updateUploadNotice();
    } catch (e) {
      revokeBatchBlobs();
      if (!ctl.signal.aborted && this.sameSession(context) && !this.isDead()) {
        (this.uploadFailures ||= []).push({ files: names, message: e.message, pasteWarning });
        this.updateUploadNotice();
      }
    } finally {
      controllers.delete(ctl);
      if (!ctl.signal.aborted && this.sameSession(context)) {
        this.uploading = Math.max(0, (this.uploading || 0) - 1);
        if (!this.isDead()) this.updateUploadNotice();
        this.updateComposer(); this.syncDraftPresence();
      }
    }
  }
  normalizeApprovalItem(item) {
    if (!item || item.status !== 'pending') return item;
    const now = Date.now();
    const expMs = item.expiresAt ? Date.parse(item.expiresAt)
      : item.createdAt ? Date.parse(item.createdAt) + 30 * 60 * 1000 : NaN;
    return Number.isFinite(expMs) && expMs <= now ? { ...item, status: 'expired' } : item;
  }
  async loadApprovals() {
    this.approvalItems ||= new Map();
    this.approvalsLoading = true;
    this.approvalsInFlight = (this.approvalsInFlight || 0) + 1;
    const context = this.sessionContext();
    const cached = typeof getCachedApprovalItems === 'function' ? getCachedApprovalItems(this.p.hostID) : null;
    const snapshot = cached ? cached.snapshot : approvalSnapshotVersion(this.p.hostID);
    const seq = this.approvalSeq || 0, request = this.approvalRequestSeq = (this.approvalRequestSeq || 0) + 1;
    try {
      const response = cached || await this.api.agentApprovals();
      if (!this.sameSession(context) || request < (this.approvalAppliedSeq || 0) || (this.approvalGlobalSnapshot || 0) > snapshot) return;
      this.approvalAppliedSeq = request;
      const pending = new Map((response.items || []).map((it) => this.normalizeApprovalItem(it)).filter((item) => item.status === 'pending').map((item) => [item.id, item]));
      const versions = this.approvalVersions || new Map();
      for (const [id, item] of this.approvalItems) if (item.status === 'pending' && (versions.get(id) || 0) <= seq && !pending.has(id)) this.approvalItems.delete(id);
      for (const [id, item] of pending) if ((versions.get(id) || 0) <= seq) this.approvalItems.set(id, item);
      this.approvalSnapshotBase = snapshot;
      this.approvalsLoaded = true;
      this.renderApprovals();
    } catch (e) {
      if (!this.sameSession(context) || request < (this.approvalAppliedSeq || 0) || (this.approvalGlobalSnapshot || 0) > snapshot) return;
      this.approvalsLoaded = false;
      if (seq === (this.approvalSeq || 0)) this.notice.textContent = `读取审批卡失败：${e.message}`;
    } finally {
      this.approvalsInFlight = Math.max(0, (this.approvalsInFlight || 1) - 1);
      if (this.approvalRequestSeq === request) this.approvalsLoading = false;
    }
  }
  renderApprovals() {
    if (!this.canRender()) return;
    if (!this.approvalItems?.size) {
      if (this.approvalKey === '[]') return;
      this.approvalKey = '[]';
      this.approvalCards = null;
      if (this.approvals.children?.length) this.approvals.replaceChildren();
      this.syncGhostOverlay();
      return;
    }
    const context = this.sessionContext(), previous = this.approvalContext;
    if (!previous || previous.identity !== context.identity || previous.hostID !== context.hostID || previous.ws !== context.ws || previous.run !== context.run) {
      this.approvalCards = null; this.approvalKey = null;
    }
    this.approvalContext = context;
    this.approvalCards ||= new Map();
    const items = [...(this.approvalItems?.values() || [])].map((it) => this.normalizeApprovalItem(it)).filter((it) => it.workspace === context.ws
      && (it.run ? it.run === context.run : !context.run && it.terminal === this.p.id)
      && (it.status !== 'expired' || this.approvalCards.has(it.id)));
    const ids = new Set(items.map((it) => it.id));
    for (const id of this.approvalCards.keys()) if (!ids.has(id)) this.approvalCards.delete(id);
    const nodes = items.map((it) => {
      let card = this.approvalCards.get(it.id);
      if (!card) {
        card = agentApprovalCard(context.hostID, it, () => this.sameSession(context) && this.canRender() && this.approvalCards?.get(it.id) === card);
        card.classList.add('chat-question');
        this.approvalCards.set(it.id, card);
      }
      card.updateApproval(it);
      return card;
    });
    const key = JSON.stringify([...ids]);
    if (key !== this.approvalKey) { this.approvalKey = key; this.approvals.replaceChildren(...nodes); }
    this.syncGhostOverlay();
  }
  recordScrollGeom() {
    if (!this.scroller) return;
    this.lastScrollGeom = {
      top: this.scroller.scrollTop,
      w: this.scroller.clientWidth || 0,
      h: this.scroller.clientHeight || 0,
      sh: this.scroller.scrollHeight || 0,
    };
  }
  hasScrollGeomChanged() {
    if (!this.scroller || !this.lastScrollGeom) return false;
    const w = this.scroller.clientWidth || 0;
    const h = this.scroller.clientHeight || 0;
    const sh = this.scroller.scrollHeight || 0;
    return w !== this.lastScrollGeom.w || h !== this.lastScrollGeom.h || sh !== this.lastScrollGeom.sh;
  }
  reconcileDisclosureToggle() {
    if (this.disposed || !this.active || !this.scroller) return;
    this.cancelLayoutPin();
    this.pendingScrollRestore = null;
    const hasGeom = Number.isFinite(this.scroller.scrollHeight)
      && Number.isFinite(this.scroller.clientHeight)
      && Number.isFinite(this.scroller.scrollTop)
      && this.scroller.clientHeight > 0;
    if (hasGeom) {
      const wasStuck = this.stuck;
      this.stuck = this.mode === 'latest' && nearChatBottom(this.scroller);
      this.recordScrollGeom();
      const jumpHidden = this.stuck && this.mode === 'latest';
      if (this.jump && this.jump.hidden !== jumpHidden) this.jump.hidden = jumpHidden;
      if (!wasStuck && this.stuck && this.mode === 'latest' && this.tailEnd !== undefined && !this.loading) {
        this.schedulePoll(0);
      }
    }
    if (this.selectionBar?.open) this.selectionBar.onResize?.();
  }
  scheduleImageSettle(target = null) {
    if (this.disposed || !this.active || !this.visible) return;
    if (!((this.scroller?.clientHeight || 0) > 0 && (this.el?.clientWidth || 0) > 0)) return;
    if (this.stuck && this.mode === 'latest' && !this.hasRecentUserScrollAwayIntent()) {
      if (this.imageBottomPending) return;
      this.imageBottomPending = true;
      Promise.resolve().then(() => {
        this.imageBottomPending = false;
        if (!this.disposed && this.active && this.visible && this.stuck && this.mode === 'latest'
          && !this.hasRecentUserScrollAwayIntent()
          && (this.scroller?.clientHeight || 0) > 0 && (this.el?.clientWidth || 0) > 0) {
          this.bottom();
        }
      });
      return;
    }
    if (this.stuck || this.hasRecentUserScrollAwayIntent()) {
      this.recordScrollGeom();
      return;
    }
    const cw = this.scroller.clientWidth || 0;
    const ch = this.scroller.clientHeight || 0;
    const sh = this.scroller.scrollHeight || 0;
    const prev = this.lastScrollGeom;
    if (prev && prev.w === cw && prev.h === ch && Number.isFinite(sh) && Number.isFinite(prev.sh)) {
      const delta = sh - prev.sh;
      if (delta !== 0 && target && target !== this.list && target !== this.scroller
        && target.isConnected && (!this.list?.contains || this.list.contains(target))
        && (target.tagName === 'IMG' || target.tagName === 'BUTTON')
        && !target.closest?.('.chat-image-thumb:not(.chat-tool-image)')
        && typeof target.getBoundingClientRect === 'function' && typeof this.scroller.getBoundingClientRect === 'function') {
        const box = target.closest?.('.chat-md-image, .chat-tool-image') || target;
        const sr = this.scroller.getBoundingClientRect();
        const tr = box.getBoundingClientRect();
        const hasBox = (Number.isFinite(tr?.width) && tr.width > 0) || (Number.isFinite(tr?.height) && tr.height > 0);
        const curH = Number.isFinite(tr?.height) ? tr.height : (Number.isFinite(tr?.bottom) && Number.isFinite(tr?.top) ? Math.max(0, tr.bottom - tr.top) : NaN);
        let adj = delta;
        if (Number.isFinite(box._prevSettleH) && box._prevSettleW === cw && Number.isFinite(curH)) {
          const ownDelta = curH - box._prevSettleH;
          adj = (ownDelta !== 0 && Math.sign(delta) === Math.sign(ownDelta))
            ? Math.sign(delta) * Math.min(Math.abs(delta), Math.abs(ownDelta))
            : 0;
        } else if (delta > 0 && Number.isFinite(curH)) {
          adj = Math.min(delta, curH);
        }
        if (Number.isFinite(curH)) {
          box._prevSettleH = curH;
          box._prevSettleW = cw;
        }
        if (sr && tr && hasBox && adj !== 0 && Number.isFinite(sr.top) && Number.isFinite(tr.top) && tr.top < sr.top
          && (!Number.isFinite(tr.bottom) || (tr.bottom - Math.max(0, adj)) <= sr.top)) {
          this.scroller.scrollTop = Math.max(0, (this.scroller.scrollTop || 0) + adj);
        }
      }
    }
    this.recordScrollGeom();
  }
  cancelLayoutPin({ keepPendingRestore = false } = {}) {
    if (!keepPendingRestore) this.pendingScrollRestore = null;
    this.pinningLayout = false;
    this.scrollPinSeq = (this.scrollPinSeq || 0) + 1;
    if (this.scrollPinFrame && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.scrollPinFrame);
    }
    this.scrollPinFrame = 0;
    if (this.scrollPinFrame2 && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.scrollPinFrame2);
    }
    this.scrollPinFrame2 = 0;
    if (this.scrollPinFrame3 && typeof cancelAnimationFrame === 'function') {
      cancelAnimationFrame(this.scrollPinFrame3);
    }
    this.scrollPinFrame3 = 0;
  }
  markUserScrollIntent({ away = true } = {}) {
    if (away || !this.pinningLayout) this.cancelLayoutPin();
    this.pendingScrollRestore = null;
    const until = Date.now() + 600;
    this.userScrollUntil = until;
    this.userScrollAwayUntil = away ? until : 0;
  }
  hasRecentUserScrollIntent() {
    return Date.now() <= (this.userScrollUntil || 0);
  }
  hasRecentUserScrollAwayIntent() {
    return Date.now() <= (this.userScrollAwayUntil || 0);
  }
  onReveal() {
    if (this.disposed || !this.active) return;
    if (this.mode === 'history' && this.hasObservedSessionChange()) {
      if (this.canPoll() && !this.loading) void this.poll();
      return;
    }
    if (this.stuck && this.mode === 'latest' && !this.hasRecentUserScrollAwayIntent()) {
      this.pinToBottomAfterLayout({ immediate: (this.scroller?.clientHeight || 0) > 0 });
      return;
    }
    if (!this.stuck && this.pendingScrollRestore && !this.pendingScrollRestore.stuck
      && !this.hasRecentUserScrollIntent()
      && this.scroller?.isConnected && (this.scroller?.clientHeight || 0) > 0) {
      const saved = this.pendingScrollRestore;
      this.pendingScrollRestore = null;
      this.restoreScrollState(saved);
    }
  }
  revealLatest() {
    if (this.disposed || !this.active) return;
    this.userScrollAwayUntil = 0;
    this.userScrollUntil = 0;
    this.pendingScrollRestore = null;
    this.stuck = true;
    if (this.loading && this.loadingDir !== 'latest' && this.loadingDir !== 'tail') this.cancelRead();
    if (this.mode === 'history' || this.tailEnd !== undefined || !this.identity) {
      void this.latest();
      return;
    }
    this.pinToBottomAfterLayout({ immediate: (this.scroller?.clientHeight || 0) > 0 });
    if (this.canPoll() && !this.loading) void this.poll();
  }
  pinToBottomAfterLayout({ immediate = true } = {}) {
    if (!this.active || !this.scroller || this.disposed) return;
    this.cancelLayoutPin();
    this.pendingScrollRestore = null;
    const seq = (this.scrollPinSeq = (this.scrollPinSeq || 0) + 1);
    this.pinningLayout = true;
    this.stuck = true;
    if (immediate) this.bottom();
    if (typeof requestAnimationFrame === 'function') {
      const canPin = () => seq === this.scrollPinSeq && !this.disposed && this.active && this.stuck && this.mode === 'latest' && !this.hasRecentUserScrollAwayIntent();
      this.scrollPinFrame = requestAnimationFrame(() => {
        this.scrollPinFrame = 0;
        if (seq !== this.scrollPinSeq || this.disposed) return;
        if (!canPin()) {
          this.pinningLayout = false;
          return;
        }
        this.bottom();
        this.scrollPinFrame2 = requestAnimationFrame(() => {
          this.scrollPinFrame2 = 0;
          if (seq !== this.scrollPinSeq || this.disposed) return;
          const before = this.scroller?.scrollTop;
          if (canPin()) this.bottom();
          const after = this.scroller?.scrollTop;
          if (Number.isFinite(before) && Number.isFinite(after) && after !== before) {
            this.scrollPinFrame3 = requestAnimationFrame(() => {
              this.scrollPinFrame3 = 0;
              if (seq === this.scrollPinSeq) this.pinningLayout = false;
            });
          } else {
            Promise.resolve().then(() => {
              if (seq === this.scrollPinSeq) this.pinningLayout = false;
            });
          }
        });
      });
    } else {
      this.pinningLayout = false;
    }
  }
  parkScrollState() {
    if (this.disposed || !this.active || !this.scroller) return null;
    if (!this.scroller.isConnected || !((this.scroller.clientHeight || 0) > 0)) return this.pendingScrollRestore || null;
    const saved = this.captureScrollState();
    if (saved) {
      this.pendingScrollRestore = saved;
      this.userScrollUntil = 0;
      this.userScrollAwayUntil = 0;
    }
    return saved;
  }
  captureScrollState({ reading = false } = {}) {
    if (!this.active || !this.scroller || this.disposed) return null;
    const stuck = !reading && this.stuck && this.mode === 'latest';
    const scrollTop = this.scroller.scrollTop || 0;
    if (stuck) return { stuck: true, scrollTop };
    if (!this.scroller.isConnected || !((this.scroller.clientHeight || 0) > 0)) {
      return this.pendingScrollRestore || null;
    }
    let anchorId = null;
    let anchorOffset = 0;
    let anchorInnerId = null;
    let anchorInnerOffset = 0;
    let anchorInnerEl = null;
    let anchorStepId = null;
    let anchorStepOffset = 0;
    let anchorStepMemberId = null;
    let anchorReadId = null;
    let anchorReadOffset = 0;
    const list = this.list;
    if (list && typeof this.scroller.getBoundingClientRect === 'function') {
      const scrollerRect = this.scroller.getBoundingClientRect();
      const scrollerTop = scrollerRect?.top;
      if (Number.isFinite(scrollerTop)) {
        const kids = list.children || [];
        for (let i = 0; i < kids.length; i++) {
          const child = kids[i];
          const id = child?.dataset?.id;
          if (!id || typeof child.getBoundingClientRect !== 'function') continue;
          const r = child.getBoundingClientRect();
          if (!r || !Number.isFinite(r.top)) continue;
          const bottom = Number.isFinite(r.bottom) ? r.bottom : r.top;
          if (bottom > scrollerTop) {
            anchorId = id;
            anchorOffset = r.top - scrollerTop;
            const body = child._turnBody || child.querySelector?.('.chat-turn-body');
            const innerKids = body?.children || [];
            for (let j = 0; j < innerKids.length; j++) {
              const inner = innerKids[j];
              const innerId = inner?.dataset?.id;
              if (!innerId || typeof inner.getBoundingClientRect !== 'function') continue;
              const ir = inner.getBoundingClientRect();
              if (!ir || !Number.isFinite(ir.top)) continue;
              const ib = Number.isFinite(ir.bottom) ? ir.bottom : ir.top;
              if (ib > scrollerTop) {
                anchorInnerId = innerId;
                anchorInnerOffset = ir.top - scrollerTop;
                anchorInnerEl = inner;
                const procBody = inner.open
                  ? (inner._procBody || (inner.classList?.contains?.('chat-process') ? inner.querySelector?.('.chat-process-body') : null))
                  : null;
                const stepKids = procBody?.children || [];
                for (let k = 0; k < stepKids.length; k++) {
                  const step = stepKids[k];
                  const stepId = step?.dataset?.id;
                  if (!stepId || typeof step.getBoundingClientRect !== 'function') continue;
                  const sr = step.getBoundingClientRect();
                  if (!sr || !Number.isFinite(sr.top)) continue;
                  const sb = Number.isFinite(sr.bottom) ? sr.bottom : sr.top;
                  if (sb > scrollerTop) {
                    anchorStepId = stepId;
                    anchorStepOffset = sr.top - scrollerTop;
                    if (step.chatItem?.kind === 'reads' || step.dataset?.tool === 'reads') {
                      const readKids = step.querySelector?.('.chat-read-run')?.children || [];
                      anchorStepMemberId = step.chatItem?.children?.[0]?.id || readKids[0]?.dataset?.id || null;
                      if (step.open) {
                        for (let m = 0; m < readKids.length; m++) {
                          const readEl = readKids[m];
                          const readId = readEl?.dataset?.id;
                          if (!readId || typeof readEl.getBoundingClientRect !== 'function') continue;
                          const rr = readEl.getBoundingClientRect();
                          if (!rr || !Number.isFinite(rr.top)) continue;
                          const rb = Number.isFinite(rr.bottom) ? rr.bottom : rr.top;
                          if (rb > scrollerTop) {
                            anchorReadId = readId;
                            anchorReadOffset = rr.top - scrollerTop;
                            break;
                          }
                        }
                      }
                    }
                    break;
                  }
                }
                break;
              }
            }
            break;
          }
        }
      }
    }
    return {
      stuck: false, scrollTop, anchorId, anchorOffset, anchorInnerId, anchorInnerOffset, anchorInnerEl,
      anchorStepId, anchorStepOffset, anchorStepMemberId, anchorReadId, anchorReadOffset,
    };
  }
  restoreScrollState(saved) {
    if (!saved || !this.active || !this.scroller || this.disposed) return;
    if (saved.stuck) {
      this.pendingScrollRestore = null;
      if (this.mode === 'latest') this.pinToBottomAfterLayout({ immediate: (this.scroller.clientHeight || 0) > 0 });
      return;
    }
    this.cancelLayoutPin({ keepPendingRestore: true });
    this.stuck = false;
    const applyAnchor = () => {
      if (this.disposed || !this.active || !this.scroller) return;
      if (!this.scroller.isConnected || !((this.scroller.clientHeight || 0) > 0)) {
        this.pendingScrollRestore = saved;
        this.stuck = false;
        if (this.jump && this.jump.hidden !== false) this.jump.hidden = false;
        return;
      }
      this.pendingScrollRestore = null;
      let target = null;
      let offset = saved.anchorOffset;
      if (saved.anchorId && this.list) {
        const kids = this.list.children || [];
        let direct = null;
        for (let i = 0; i < kids.length; i++) {
          if (kids[i]?.dataset?.id === saved.anchorId) { direct = kids[i]; break; }
        }
        // Prepending to a long assistant turn changes the turn's first
        // record and therefore its group ID. Anchor to the same child.
        if (!direct && saved.anchorInnerId) {
          for (const child of kids) {
            const rows = child._turnBody?.children;
            if (rows && Array.from(rows).some(row => row.dataset.id === saved.anchorInnerId || row === saved.anchorInnerEl)) {
              direct = child;
              break;
            }
          }
        }
        if (direct) {
          target = direct;
          if (saved.anchorInnerId) {
            const body = direct._turnBody || direct.querySelector?.('.chat-turn-body');
            const innerKids = body?.children || [];
            let innerMatch = null;
            for (let i = 0; i < innerKids.length; i++) {
              if (innerKids[i]?.dataset?.id === saved.anchorInnerId) {
                innerMatch = innerKids[i];
                break;
              }
            }
            if (!innerMatch && !saved.anchorStepId && saved.anchorInnerEl) {
              for (let i = 0; i < innerKids.length; i++) {
                if (innerKids[i] === saved.anchorInnerEl) {
                  innerMatch = innerKids[i];
                  break;
                }
              }
            }
            const findReadChild = (step, id) => {
              const readKids = step?.querySelector?.('.chat-read-run')?.children || [];
              for (let m = 0; m < readKids.length; m++) if (readKids[m]?.dataset?.id === id) return readKids[m];
              return null;
            };
            const readsHasMember = (step, id) => (step?.chatItem?.kind === 'reads' && !!step.chatItem.children?.some((c) => c?.id === id))
              || (step?.dataset?.tool === 'reads' && !!findReadChild(step, id));
            const matchStepInProc = (procBody, wantId, wantOffset) => {
              const stepKids = procBody?.children || [];
              for (let j = 0; j < stepKids.length; j++) {
                const step = stepKids[j];
                const sid = step?.dataset?.id;
                if (wantId && sid === wantId) {
                  const readEl = saved.anchorReadId && step.open ? findReadChild(step, saved.anchorReadId) : null;
                  return readEl ? { target: readEl, offset: saved.anchorReadOffset } : { target: step, offset: wantOffset };
                }
                if (saved.anchorReadId && sid === saved.anchorReadId) {
                  return { target: step, offset: saved.anchorReadOffset };
                }
                if (saved.anchorStepMemberId && sid === saved.anchorStepMemberId) {
                  return { target: step, offset: wantOffset };
                }
                if (step?.chatItem?.kind === 'reads' || step?.dataset?.tool === 'reads') {
                  if (saved.anchorReadId && readsHasMember(step, saved.anchorReadId)) {
                    const readEl = step.open ? findReadChild(step, saved.anchorReadId) : null;
                    return { target: readEl || step, offset: readEl ? saved.anchorReadOffset : wantOffset };
                  }
                  if (wantId && readsHasMember(step, wantId)) {
                    const readEl = step.open ? findReadChild(step, wantId) : null;
                    return { target: readEl || step, offset: wantOffset };
                  }
                  if (saved.anchorStepMemberId && readsHasMember(step, saved.anchorStepMemberId)) {
                    const readEl = step.open ? findReadChild(step, saved.anchorStepMemberId) : null;
                    return { target: readEl || step, offset: wantOffset };
                  }
                }
              }
              return null;
            };
            if (innerMatch) {
              target = innerMatch;
              offset = saved.anchorInnerOffset;
              if (saved.anchorStepId && innerMatch.open) {
                const procBody = innerMatch._procBody || (innerMatch.classList?.contains?.('chat-process') ? innerMatch.querySelector?.('.chat-process-body') : null);
                const hit = matchStepInProc(procBody, saved.anchorStepId, saved.anchorStepOffset);
                if (hit) { target = hit.target; offset = hit.offset; }
              }
            } else {
              const wantId = saved.anchorStepId || saved.anchorInnerId;
              const wantOffset = saved.anchorStepId ? saved.anchorStepOffset : saved.anchorInnerOffset;
              if (saved.anchorStepId) {
                for (let i = 0; i < innerKids.length; i++) {
                  if (innerKids[i]?.dataset?.id === saved.anchorStepId) {
                    target = innerKids[i];
                    offset = saved.anchorStepOffset;
                    break;
                  }
                }
              }
              if (target === direct) {
                for (let i = 0; i < innerKids.length; i++) {
                  const inner = innerKids[i];
                  if (!inner?.open) continue;
                  const procBody = inner._procBody || (inner.classList?.contains?.('chat-process') ? inner.querySelector?.('.chat-process-body') : null);
                  const hit = matchStepInProc(procBody, wantId, wantOffset);
                  if (hit) {
                    target = hit.target;
                    offset = hit.offset;
                    break;
                  }
                }
              }
            }
          }
        }
      }
      if (target && typeof target.getBoundingClientRect === 'function' && typeof this.scroller.getBoundingClientRect === 'function') {
        const sr = this.scroller.getBoundingClientRect();
        const tr = target.getBoundingClientRect();
        if (sr && tr && Number.isFinite(sr.top) && Number.isFinite(tr.top)) {
          const delta = (tr.top - sr.top) - offset;
          this.scroller.scrollTop = Math.max(0, (this.scroller.scrollTop || 0) + delta);
        } else {
          this.scroller.scrollTop = saved.scrollTop || 0;
        }
      } else {
        this.scroller.scrollTop = saved.scrollTop || 0;
      }
      if (this.scroller.clientHeight > 0) {
        this.stuck = this.mode === 'latest' && nearChatBottom(this.scroller);
        const jumpHidden = this.stuck && this.mode === 'latest';
        if (this.jump && this.jump.hidden !== jumpHidden) this.jump.hidden = jumpHidden;
        this.recordScrollGeom();
      }
    };
    if (this.scroller.isConnected && (this.scroller.clientHeight || 0) > 0) {
      applyAnchor();
    } else {
      this.pendingScrollRestore = saved;
      if (this.jump && this.jump.hidden !== false) this.jump.hidden = false;
      if (this.scroller.isConnected && typeof requestAnimationFrame === 'function') {
        const seq = (this.scrollPinSeq = (this.scrollPinSeq || 0) + 1);
        this.scrollPinFrame = requestAnimationFrame(() => {
          if (seq !== this.scrollPinSeq || this.disposed || this.hasRecentUserScrollIntent()) return;
          this.scrollPinFrame = 0;
          if (this.pendingScrollRestore === saved && this.scroller.isConnected && (this.scroller.clientHeight || 0) > 0) {
            applyAnchor();
          }
        });
      }
    }
  }
  bottom() {
    if (this._inBottom) return;
    this._inBottom = true;
    try {
      this.pendingScrollRestore = null;
      const wasStuck = this.stuck;
      this.recordScrollGeom();
      this.scroller.scrollTop = this.scroller.scrollHeight;
      this.stuck = true;
      if (this.mode === 'latest' && !this.jump.hidden) this.jump.hidden = true;
      if (!wasStuck && this.mode === 'latest' && this.tailEnd !== undefined && !this.loading) {
        this.schedulePoll(0);
      }
    } finally {
      this._inBottom = false;
    }
  }
  async latest() {
    this.jumpFocus?.();
    const restore = this.jumpFocus = this.holdControlFocus(this.jump);
    this.userScrollUntil = 0;
    this.userScrollAwayUntil = 0;
    this.pendingScrollRestore = null;
    this.stuck = true;
    try { await this.load('latest'); }
    finally {
      if (this.jumpFocus === restore) { this.jumpFocus = null; restore(this.jump.hidden ? this.scroller : null); }
      else restore();
    }
  }
  async loadSlashTable(engine) {
    if (!engine) return [];
    if (typeof slashTable === 'function') {
      try { return await slashTable(engine) || []; } catch { return []; }
    }
    return [];
  }
  bindPopoverOutsideClose() {
    if (this.onOutsidePointerDown || typeof document === 'undefined' || typeof document.addEventListener !== 'function') return;
    this.onOutsidePointerDown = (e) => {
      if (this.disposed) return;
      const target = e?.target;
      if (this.slashMenuOpen && this.slashMenu && !this.slashMenu.contains?.(target) && target !== this.input) {
        this.closeSlashMenu();
      }
      if (this.effortOpen && (!this.effortDialog || this.effortDialog.isTop()) && !(typeof menuOpen === 'function' && menuOpen())
        && this.effortPopover && !this.effortPopover.contains?.(target) && !this.effortBtn?.contains?.(target)) {
        this.closeEffortPopover(false);
      }
    };
    document.addEventListener('pointerdown', this.onOutsidePointerDown, true);
  }
  unbindPopoverOutsideClose() {
    if (!this.onOutsidePointerDown) return;
    if (this.slashMenuOpen || this.effortOpen) return;
    document.removeEventListener?.('pointerdown', this.onOutsidePointerDown, true);
    this.onOutsidePointerDown = null;
  }
  currentSlashQuery() {
    const val = this.input?.value || '';
    const caret = Number.isInteger(this.input?.selectionStart) ? this.input.selectionStart : val.length;
    return typeof slashQuery === 'function' ? slashQuery(val, caret) : (() => {
      const m = val.slice(0, caret).match(/^\/([^\s/]*)$/);
      return m ? { start: 0, q: m[1] } : null;
    })();
  }
  async syncSlashMenu() {
    if (this.disposed || !this.slashMenu || !this.isComposerReady()) { this.closeSlashMenu(); return; }
    const sq = this.currentSlashQuery();
    if (!sq) {
      this.closeSlashMenu();
      return;
    }
    await this.openSlashMenu(sq.q, { fromInput: true });
  }
  async openSlashMenu(q = '', { fromInput = false } = {}) {
    if (this.disposed || !this.slashMenu || !this.active || this.visible === false
      || (typeof document !== 'undefined' && document.hidden) || !this.isComposerReady()) {
      this.closeSlashMenu();
      return;
    }
    const engine = this.currentEngine();
    if (!engine) { this.closeSlashMenu(); return; }
    const wasFocused = typeof document !== 'undefined' && document.activeElement === this.input;
    const mine = ++this.slashLookupSeq;
    this.slashLookupPending = true;
    let table;
    try {
      table = await this.loadSlashTable(engine);
    } finally {
      if (mine === this.slashLookupSeq) this.slashLookupPending = false;
    }
    if (this.disposed || mine !== this.slashLookupSeq || !this.active || this.visible === false
      || (typeof document !== 'undefined' && document.hidden) || !this.isComposerReady()) return;
    if (wasFocused && typeof document !== 'undefined'
      && document.activeElement !== this.input && !this.slashMenu?.contains?.(document.activeElement)) return;
    let query = q;
    if (fromInput) {
      const curSq = this.currentSlashQuery();
      if (!curSq) { this.closeSlashMenu(); return; }
      query = curSq.q;
    }
    const matches = typeof chatSlashMatches === 'function'
      ? chatSlashMatches(table, query, engine)
      : (table || []).filter((c) => c?.name?.startsWith(query));
    if (!matches.length) { this.closeSlashMenu(); return; }
    const prevName = this.slashItems[this.slashIndex]?.name || '';
    this.slashItems = matches;
    const keepIdx = prevName ? matches.findIndex((c) => c.name === prevName) : -1;
    this.slashIndex = keepIdx >= 0 ? keepIdx : 0;
    this.slashMenuOpen = true;
    this.slashMenu.hidden = false;
    this.renderSlashMenu();
    this.bindPopoverOutsideClose();
    this.syncGhostOverlay();
  }
  renderSlashMenu() {
    if (!this.slashMenu) return;
    this.slashMenu.replaceChildren(...this.slashItems.map((cmd, idx) => {
      const selected = idx === this.slashIndex;
      return h('button.chat-slash-item', {
        type: 'button',
        role: 'option',
        'aria-selected': String(selected),
        dataset: { command: cmd.name },
        onmousedown: (e) => e.preventDefault(),
        onclick: () => this.executeSlashMenuItem(cmd),
      },
      h('span.chat-slash-name', `/${cmd.name}`),
      cmd.via ? h('span.chat-slash-alias', `/${cmd.via}`) : null,
      h('span.chat-slash-desc', cmd.desc || ''));
    }));
  }
  closeSlashMenu() {
    this.slashLookupSeq = (this.slashLookupSeq || 0) + 1;
    this.slashLookupPending = false;
    if (!this.slashMenuOpen) return;
    this.slashMenuOpen = false;
    this.slashItems = [];
    this.slashIndex = 0;
    if (this.slashMenu) { this.slashMenu.hidden = true; this.slashMenu.replaceChildren(); }
    this.unbindPopoverOutsideClose();
    this.syncGhostOverlay();
  }
  handleSlashKeyDown(e) {
    if (e.key === 'Escape' && (this.slashMenuOpen || this.slashLookupPending)) {
      e.preventDefault();
      this.closeSlashMenu();
      return true;
    }
    if (!this.slashMenuOpen || !this.slashItems?.length) return false;
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      this.slashIndex = (this.slashIndex + 1) % this.slashItems.length;
      this.renderSlashMenu();
      this.slashMenu?.querySelector?.('[aria-selected="true"]')?.scrollIntoView?.({ block: 'nearest' });
      return true;
    }
    if (e.key === 'ArrowUp') {
      e.preventDefault();
      this.slashIndex = (this.slashIndex - 1 + this.slashItems.length) % this.slashItems.length;
      this.renderSlashMenu();
      this.slashMenu?.querySelector?.('[aria-selected="true"]')?.scrollIntoView?.({ block: 'nearest' });
      return true;
    }
    if (e.key === 'Escape') {
      e.preventDefault();
      this.closeSlashMenu();
      return true;
    }
    if (e.key === 'Tab') {
      e.preventDefault();
      const cmd = this.slashItems[this.slashIndex];
      if (!cmd) return true;
      const val = this.input.value || '';
      const caret = Number.isInteger(this.input.selectionStart) ? this.input.selectionStart : val.length;
      if (val.startsWith('/') && typeof applySlash === 'function') {
        const applied = applySlash(val, caret, cmd);
        this.input.value = applied.value;
        this.input.setSelectionRange?.(applied.caret, applied.caret);
      } else {
        const next = `/${cmd.name} `;
        this.input.value = next;
        this.input.setSelectionRange?.(next.length, next.length);
      }
      this.draftCaret = null;
      this.closeSlashMenu();
      this.editDraft();
      this.resizeInput();
      this.updateComposer();
      this.saveDraft();
      this.focus();
      return true;
    }
    if (e.key === 'Enter' && !e.shiftKey && !e.altKey && !e.metaKey && !e.ctrlKey) {
      e.preventDefault();
      const cmd = this.slashItems[this.slashIndex];
      if (cmd) void this.executeSlashMenuItem(cmd);
      return true;
    }
    return false;
  }
  clearComposerDraft() {
    this.draftCaret = null;
    this.input.value = '';
    this.editDraft();
    this.resizeInput();
    this.updateComposer();
    this.saveDraft();
  }
  async executeSlashMenuItem(cmd) {
    if (!cmd?.name) return;
    this.closeSlashMenu();
    const name = cmd.name.toLowerCase();
    if (name === 'rename') {
      const next = '/rename ';
      this.input.value = next;
      this.input.setSelectionRange?.(next.length, next.length);
      this.draftCaret = null;
      this.editDraft();
      this.resizeInput();
      this.updateComposer();
      this.saveDraft();
      this.focus();
      return;
    }
    if (this.attachments?.length > 0) {
      this.notice.textContent = '斜杠命令不能携带附件或引用，请先移除附件后再执行';
      return;
    }
    const nativeNames = new Set(['model', 'effort', 'usage', 'cost', 'stats', 'status', 'resume', 'continue', 'permissions']);
    if (nativeNames.has(name)) {
      if (String(this.input?.value || '').trim().startsWith('/')) this.clearComposerDraft();
      await this.handleNativeSlashCommand(name, '', this.currentCard());
      return;
    }
    this.input.value = `/${cmd.name}`;
    this.updateComposer();
    await this.send('auto');
  }
  async tryHandleNativeSlash(draft, card) {
    const m = String(draft || '').trim().match(/^\/([A-Za-z][A-Za-z0-9_:-]*)(?:[ \t]+([^\r\n]*))?$/);
    if (!m) return false;
    const rawName = m[1].toLowerCase();
    const args = (m[2] || '').trim();
    const canonical = rawName === 'cost' || rawName === 'stats' ? 'usage'
      : rawName === 'continue' ? 'resume'
        : rawName;
    const engine = this.currentEngine();
    if (canonical === 'model') {
      if (!args) {
        this.clearComposerDraft();
        void this.changeModel();
        return true;
      }
      if (engine === 'codex') {
        this.clearComposerDraft();
        void this.changeModel(null, { prefill: args });
        return true;
      }
      if (engine === 'claude') {
        const state = card?.state || '';
        if (state === 'working' || state === 'waiting') return false;
        const okName = typeof chatModelNameOK === 'function' ? chatModelNameOK(args) : (args.length <= 200 && !args.startsWith('-') && !/\s/.test(args));
        if (!okName) {
          this.notice.textContent = '模型 ID 格式无效，请检查后重试';
          return true;
        }
        await this.switchClaudeModelInPlace(args, card, { clearDraft: true });
        return true;
      }
      return false;
    }
    if (canonical === 'effort' && engine === 'claude') {
      if (!args) {
        this.clearComposerDraft();
        this.openEffortPopover();
        return true;
      }
      return false;
    }
    if (canonical === 'usage' && !args) {
      this.clearComposerDraft();
      this.showUsageCard(card);
      return true;
    }
    if (canonical === 'status' && !args) {
      this.clearComposerDraft();
      this.showStatusCard(card);
      return true;
    }
    if (canonical === 'resume' && !args) {
      this.clearComposerDraft();
      await this.openNativeHistory(engine);
      return true;
    }
    if (canonical === 'permissions' && !args) {
      this.clearComposerDraft();
      this.showTerminalDialogCard({
        command: '/permissions',
        message: '权限设置（/permissions）需要在终端交互菜单中选择；你可以切到终端操作，或发送 Esc 关闭已有对话框。',
      });
      return true;
    }
    return false;
  }
  async handleNativeSlashCommand(name, args, card) {
    const canonical = name === 'cost' || name === 'stats' ? 'usage'
      : name === 'continue' ? 'resume'
        : name;
    const engine = this.currentEngine();
    if (canonical === 'model') { void this.changeModel(null, args ? { prefill: args } : null); return; }
    if (canonical === 'effort') { this.openEffortPopover(); return; }
    if (canonical === 'usage') { this.showUsageCard(card); return; }
    if (canonical === 'status') { this.showStatusCard(card); return; }
    if (canonical === 'resume') { await this.openNativeHistory(engine); return; }
    if (canonical === 'permissions') {
      this.showTerminalDialogCard({
        command: '/permissions',
        message: '权限设置（/permissions）需要在终端交互菜单中选择；你可以切到终端操作，或发送 Esc 关闭已有对话框。',
      });
    }
  }
  async openNativeHistory(engine) {
    try {
      const mod = this._loadHistoryModule ? await this._loadHistoryModule() : await import('./agent-history.js');
      mod?.openAgentHistory?.({ engine });
    } catch (e) {
      this.notice.textContent = `无法打开历史会话面板：${e?.message || e}`;
    }
  }
  async switchClaudeModelInPlace(modelId, card = this.currentCard(), { clearDraft = false } = {}) {
    if (this.modelSwitching) return;
    const context = this.sessionContext();
    if (activeHostID() !== context.hostID || app.wsId !== context.ws) {
      this.notice.textContent = '请切到此会话所属的主机和工作区后再切换模型';
      return;
    }
    const block = typeof chatModelBlock === 'function' ? chatModelBlock(this, card) : '';
    if (block) {
      this.notice.textContent = block;
      return;
    }
    this.modelSwitching = context;
    this.modelBtn.disabled = true;
    if (clearDraft) this.clearComposerDraft();
    else this.updateComposer();
    const run = context.run || '';
    this.notice.textContent = `正在将模型原地切换为 ${modelId}…`;
    const restoreCommand = () => {
      if (!this.input.value && !this.attachments.length) {
        this.input.value = `/model ${modelId}`;
        this.editDraft();
        this.resizeInput();
        this.saveDraft();
        this.updateComposer();
      }
    };
    try {
      const res = run
        ? await this.api.switchModel(run, modelId, { resume: false, ...(context.identity ? { target: context.identity } : {}) })
        : await this.api.terminalModel(this.p.id, { model: modelId, ...(context.identity ? { target: context.identity } : {}) });
      if (!this.sameSession(context)) return;
      if (res?.switched === false) {
        this.notice.textContent = res.message ? `模型未切换：${res.message}` : `未能确认切换到 ${modelId}，请检查终端输出`;
        this.showTerminalDialogCard({ message: res.message || `请在下方确认或取消切换到 ${modelId}` });
        restoreCommand();
        return;
      }
      if (this.failedModelSwitch?.context.identity === context.identity) this.failedModelSwitch = null;
      this.notice.textContent = `已将模型切换为 ${res?.model || modelId}${res?.message ? `（${res.message}）` : ''}；后续请求生效。${context.attachmentNotice || ''}`;
      bus.emit('agents-changed');
      this.poll();
    } catch (e) {
      if (!this.sameSession(context)) return;
      if (e?.code === 'dialog' || e?.code === 'dialog_enter' || /正显示对话框/.test(e?.message || '')) {
        this.showTerminalDialogCard({ message: e.message || '终端当前存在对话框，模型切换未执行。' });
      }
      const failed = this.failedModelSwitch = { context, agent: card, model: modelId };
      this.notice.textContent = `切换模型失败：${e.message}`;
      restoreCommand();
      if (typeof toast === 'function') {
        toast(this.notice.textContent, 'err', { action: { label: '重试', run: () => {
          if (this.sameSession(context) && this.failedModelSwitch === failed) return this.changeModel(failed);
        } } });
      }
    } finally {
      if (this.modelSwitching === context) {
        this.modelSwitching = null;
        if (!this.disposed) {
          this.modelBtn.disabled = false;
          this.updateComposer();
        }
      }
    }
  }
  openEffortPopover() {
    if (this.disposed || !this.effortPopover || !this.active || this.visible === false
      || (typeof document !== 'undefined' && document.hidden) || !this.isComposerReady() || !!this.uploading || this.currentEngine() !== 'claude') return;
    if (typeof activeHostID === 'function' && this.p?.hostID && activeHostID() !== this.p.hostID) {
      this.notice.textContent = '请切到此会话所属主机后再切换推理强度';
      return;
    }
    this.closeSlashMenu();
    const card = this.currentCard();
    if (card?.state === 'working' || card?.state === 'waiting' || card?.compacting === true) {
      this.notice.textContent = card.compacting ? '正在压缩上下文，请稍候再切换推理强度' : '当前回合结束后再切换推理强度';
      return;
    }
    const currentEffort = String(card?.effort || '').toLowerCase();
    const options = EFFORT_OPTIONS.map((opt) => {
      const isCurrent = !!currentEffort && currentEffort === opt.id;
      return h('button.btn.sm.chat-effort-option', {
        type: 'button',
        'aria-current': isCurrent ? 'true' : undefined,
        dataset: { effort: opt.id },
        onclick: () => {
          this.closeEffortPopover(false);
          if (this.input.value || this.attachments.length) {
            this.notice.textContent = '草稿已保留，发送后再切换推理强度。';
            this.focus();
            return;
          }
          if (typeof activeHostID === 'function' && this.p?.hostID && activeHostID() !== this.p.hostID) {
            this.notice.textContent = '请切到消息所属主机再发送';
            return;
          }
          if (this.uploading) {
            this.notice.textContent = '附件正在上传，请稍候再切换推理强度';
            return;
          }
          const latestCard = this.currentCard();
          if (!this.isComposerReady() || !deliverMessage || this.pendingQuestionReply || this.currentEngine() !== 'claude'
            || latestCard?.state === 'working' || latestCard?.state === 'waiting' || latestCard?.compacting === true) {
            this.notice.textContent = '当前无法切换推理强度，请等待会话就绪后重试';
            return;
          }
          this.input.value = `/effort ${opt.id}`;
          this.updateComposer();
          void this.send('auto');
        },
      },
      h('span.chat-effort-name', opt.label),
      h('span.chat-effort-desc', opt.desc),
      isCurrent ? h('span.chat-effort-badge', '当前') : null);
    });
    const closeBtn = h('button.icon-btn.chat-effort-close', {
      type: 'button', 'aria-label': '关闭推理强度选择', title: '关闭',
      onclick: () => this.closeEffortPopover(true),
    }, icon('x'));
    this.effortPopover.replaceChildren(
      h('div.chat-effort-head', h('span.chat-effort-title', '选择推理强度（/effort）'), closeBtn),
      h('div.chat-effort-grid', ...options));
    this.effortPopover.hidden = false;
    this.effortOpen = true;
    this.effortBtn?.setAttribute?.('aria-expanded', 'true');
    this.effortDialog?.remove();
    this.effortDialog = typeof registerDialog === 'function' ? registerDialog({
      close: () => this.closeEffortPopover(false),
      onShortcut: (id) => { if (id === 'closeTab') this.closeEffortPopover(true); },
    }) : null;
    this.unsubEffortHost?.();
    this.unsubEffortWorkspace?.();
    this.unsubEffortHost = typeof bus?.on === 'function' ? bus.on('host', () => this.closeEffortPopover(false)) : null;
    this.unsubEffortWorkspace = typeof bus?.on === 'function' ? bus.on('workspace', () => this.closeEffortPopover(false)) : null;
    if (this.onEffortKeyDown && typeof document !== 'undefined') {
      document.removeEventListener?.('keydown', this.onEffortKeyDown, true);
      this.onEffortKeyDown = null;
    }
    if (typeof document !== 'undefined' && typeof document.addEventListener === 'function') {
      this.onEffortKeyDown = (e) => {
        if (!this.effortOpen || this.disposed || (this.effortDialog && !this.effortDialog.isTop()) || (typeof menuOpen === 'function' && menuOpen())) return;
        const imeOwned = (typeof isImeOwned === 'function' ? isImeOwned(e) : (e?.isComposing === true || e?.keyCode === 229))
          || !!this.ime?.composing || !!this.navigation?.ime?.composing;
        if (imeOwned) return;
        if (e.key === 'Escape' && !e.defaultPrevented) {
          e.preventDefault();
          e.stopPropagation();
          this.closeEffortPopover(true);
          return;
        }
        if (e.key === 'Tab' && !e.defaultPrevented && !e.metaKey && !e.ctrlKey && !e.altKey) {
          const items = [...(this.effortPopover?.querySelectorAll?.('button:not([disabled]), [tabindex]:not([tabindex="-1"])') || [])]
            .filter((el) => !el.hidden && !el.disabled && (el.offsetParent === undefined || el.offsetParent !== null));
          e.preventDefault();
          if (!items.length) return;
          const active = typeof document !== 'undefined' ? document.activeElement : null;
          const i = items.indexOf(active);
          const next = e.shiftKey
            ? (i <= 0 ? items[items.length - 1] : items[i - 1])
            : (i < 0 || i >= items.length - 1 ? items[0] : items[i + 1]);
          next?.focus?.({ preventScroll: true });
        }
      };
      document.addEventListener('keydown', this.onEffortKeyDown, true);
    }
    this.bindPopoverOutsideClose();
    this.syncGhostOverlay();
    this.effortPopover.querySelector?.('.chat-effort-option')?.focus?.({ preventScroll: true });
  }
  closeEffortPopover(restoreFocus = false) {
    const kd = this.onEffortKeyDown;
    this.onEffortKeyDown = null;
    if (kd && typeof document !== 'undefined') document.removeEventListener?.('keydown', kd, true);
    const d = this.effortDialog;
    this.effortDialog = null;
    d?.remove();
    const uh = this.unsubEffortHost, uw = this.unsubEffortWorkspace;
    this.unsubEffortHost = null;
    this.unsubEffortWorkspace = null;
    uh?.();
    uw?.();
    if (!this.effortOpen) return;
    this.effortOpen = false;
    this.effortBtn?.setAttribute?.('aria-expanded', 'false');
    if (this.effortPopover) { this.effortPopover.hidden = true; this.effortPopover.replaceChildren(); }
    this.unbindPopoverOutsideClose();
    this.syncGhostOverlay();
    if (restoreFocus && !this.disposed) this.focus();
  }
  dismissInlineCard() {
    this.inlineDialogKey = null;
    this.inlineDialogMenu = null;
    this.inlineDialogProbe?.abort?.();
    this.inlineDialogProbe = null;
    this.inlineDialogToken = (this.inlineDialogToken || 0) + 1;
    if (!this.inlineCardHost) return;
    this.inlineCardHost.hidden = true;
    this.inlineCardHost.replaceChildren();
  }
  showInlineCard(kind, title, rows, actions = []) {
    this.inlineDialogKey = kind === 'terminal-dialog' ? this.dialogKey() : null;
    this.inlineDialogMenu = null;
    this.inlineDialogProbe?.abort?.();
    this.inlineDialogProbe = null;
    this.inlineDialogToken = (this.inlineDialogToken || 0) + 1;
    if (!this.inlineCardHost) return;
    const closeBtn = h('button.icon-btn.chat-inline-card-close', {
      type: 'button', 'aria-label': '关闭卡片', title: '关闭',
      onclick: () => { this.dismissInlineCard(); this.focus(); },
    }, icon('x'));
    const cardEl = h('div.chat-inline-card', { role: 'region', 'aria-label': title, dataset: { card: kind } },
      h('div.chat-inline-card-head', h('strong.chat-inline-card-title', title), ...actions, closeBtn),
      h('div.chat-inline-card-body', ...rows));
    this.inlineCardHost.replaceChildren(cardEl);
    this.inlineCardHost.hidden = false;
  }
  showUsageCard(card = this.currentCard()) {
    const u = card?.usage || null;
    const m = typeof usageMetrics === 'function' ? usageMetrics(u) : null;
    const spend = m && typeof consumptionRows === 'function' ? consumptionRows(m) : [];
    const cacheExtra = u && typeof cacheExpiryNote === 'function' ? cacheExpiryNote(u) : '';
    const row = (k, v) => h('div.chat-inline-row', h('span.chat-inline-k', k), h('span.chat-inline-v', v));
    const modelText = m?.model || u?.model || card?.modelSelection || 'CLI 尚未报告';
    const ctxText = m
      ? (m.percent !== null ? `${m.context || '—'} / ${m.window || '—'} · ${m.percent}%` : (m.context || '—'))
      : (u?.percent !== undefined ? `${u.percent}%` : '—');
    const compactionsText = m?.compactions != null ? `${m.compactions} 次` : (Number.isFinite(u?.compactions) ? `${u.compactions} 次` : '—');
    const cacheText = m?.cacheHit != null ? `${m.cacheHit}%${m.cacheCold ? ' · 未预热' : ''}${cacheExtra}` : '—';
    const rows = [
      row('模型', modelText),
      row('上下文占用', ctxText),
      row('压缩次数', compactionsText),
      row('缓存命中', cacheText),
      ...spend.map((r) => row(r.label, r.value)),
    ];
    if (m?.fiveHourText && m.fiveHourText !== '—') rows.push(row('5 小时额度', m.fiveHourText));
    if (m?.sevenDay != null && m.sevenDayText) rows.push(row('7 天额度', m.sevenDayText));
    const openStatsBtn = h('button.btn.sm.chat-inline-action', {
      type: 'button',
      onclick: () => {
        const loader = this._loadUsageModule ? this._loadUsageModule() : import('./usagestats.js');
        Promise.resolve(loader).then((mod) => mod?.openUsagePanel?.()).catch(() => {});
      },
    }, '打开用量统计');
    this.showInlineCard('usage', '本会话用量（/usage）', rows, [openStatsBtn]);
  }
  showStatusCard(card = this.currentCard()) {
    const u = card?.usage || null;
    const m = typeof usageMetrics === 'function' ? usageMetrics(u) : null;
    const observed = u?.model || '';
    const selected = card?.modelSelection || '';
    const modelText = observed
      ? (selected && selected !== observed ? `${observed}（启动选择：${selected}）` : observed)
      : (selected ? `CLI 尚未报告（启动选择：${selected}）` : 'CLI 尚未报告');
    const sessionId = this.identity?.session || card?.id || card?.session?.id || '尚未绑定';
    const cwd = card?.cwd || this.p?.info?.cwdNow || this.p?.info?.cwd || '—';
    const ctxText = m
      ? (m.percent !== null ? `${m.context || '—'} / ${m.window || '—'} · ${m.percent}%` : (m.context || '—'))
      : '—';
    const stateLabel = card?.state === 'working' ? '运行中'
      : card?.state === 'waiting' ? '等你回答'
        : card?.state === 'error' ? '出错'
          : '空闲';
    const runStatusText = card?.compacting ? `${stateLabel} · 正在压缩上下文` : stateLabel;
    const row = (k, ...v) => h('div.chat-inline-row', h('span.chat-inline-k', k), h('span.chat-inline-v', ...v));
    const copySessionBtn = sessionId && sessionId !== '尚未绑定'
      ? h('button.btn.sm.chat-inline-copy', { type: 'button', onclick: () => copyText(sessionId, '已复制会话 ID') }, '复制')
      : null;
    const rows = [
      row('引擎 / 配置', `${this.agentLabel}${card?.profile ? ` · ${card.profile}` : ''}`),
      row('模型', modelText),
      row('推理强度', card?.effort || '未报告'),
      ...(this.access && !this.access.hidden ? [row('启动权限', this.accessLabel.textContent)] : []),
      row('会话 ID', h('code.chat-inline-code', sessionId), copySessionBtn),
      row('工作目录', cwd),
      row('上下文占用', ctxText),
      row('运行状态', runStatusText),
    ];
    this.showInlineCard('status', '会话状态（/status）', rows);
  }
  showTerminalDialogCard({ command = '', message = '' } = {}) {
    if (this.answeredDialog?.unknown && this.answeredDialog.key === this.dialogKey()) {
      this.notice.textContent = this.answeredDialog.status;
      return;
    }
    const msg = message || '终端当前存在交互对话框，本次操作未自动切到终端。';
    const makeGoTermBtn = () => h('button.btn.sm.chat-inline-action', {
      type: 'button',
      onclick: () => {
        this.dismissInlineCard();
        if (command && deliverMessage) {
          const run = this.p?.agent?.run || this.unboundWritable?.run || '';
          void deliverMessage({
            terminal: this.p.id,
            run: run || undefined,
            hostID: this.p.hostID,
            ...(this.identity ? { target: this.identity } : {}),
            text: command,
            submit: true,
            source: 'chat',
            when: 'auto',
            focus: false,
            notify: false,
          }).catch(() => {});
        }
        this.setActive(false, true);
      },
    }, '切到终端操作');
    const makeEscBtn = () => this.dialogButton('button.btn.sm.chat-inline-action', 'esc', '发 Esc 取消',
      () => this.cancelTerminalDialog(this.inlineDialogMenu || this.screenDialog));
    this.showInlineCard('terminal-dialog', '终端交互提示', [
      h('p.chat-inline-msg', msg),
      h('div.chat-inline-acts', makeGoTermBtn(), makeEscBtn()),
    ]);
    const canProbeDialog = !command
      && typeof this.api?.terminalDialog === 'function'
      && typeof this.api?.answerTerminalDialog === 'function'
      && (!this.p?.hostID || this.p.hostID !== activeHostID() || typeof hasCap !== 'function' || hasCap(CAP.terminalDialog));
    if (!canProbeDialog) return;
    const context = this.sessionContext();
    const ask = this.currentCard()?.ask;
    const ctl = typeof AbortController === 'function' ? new AbortController() : { signal: null, abort() {} };
    this.inlineDialogProbe = ctl;
    const probeToken = this.inlineDialogToken;
    Promise.resolve(this.api.terminalDialog(this.p.id, ctl.signal)).then((res) => {
      if (this.inlineDialogProbe !== ctl) return;
      this.inlineDialogProbe = null;
      if (this.disposed || this.inlineDialogToken !== probeToken || this.inlineCardHost?.hidden || !this.sameSession(context)) return;
      const menu = res?.open && Array.isArray(res.menu?.options) && res.menu.options.length ? res.menu : null;
      if (!menu) return;
      if (this.dialogKey() !== this.inlineDialogKey) return;
      if (menu.fingerprint && this.answeredDialog?.fingerprint === menu.fingerprint) {
        this.dismissInlineCard();
        return;
      }
      const current = () => this.sameSession(context) && this.inlineDialogToken === cardToken;
      const acts = h('div.chat-inline-acts');
      menu.options.forEach((label, idx) => {
        const tone = this.optionTone(label, idx);
        acts.append(this.dialogButton('button.btn.sm.chat-inline-action' + (tone === 'affirm' ? '.primary' : ''), 'opt', label,
          () => this.sendDialogChoice(context, ask, menu, idx, current), tone));
      });
      acts.append(makeEscBtn(), makeGoTermBtn());
      const bodyNodes = [
        h('p.chat-inline-msg', menu.prompt || msg),
        ...(menu.warning ? [h('p.chat-inline-msg', `⚠ ${menu.warning}`)] : []),
        ...(menu.hiddenLines ? [h('p.chat-inline-msg', `终端上方还有 ${menu.hiddenLines} 行`)] : []),
        ...(menu.detail ? [h('p.chat-inline-msg', menu.detail)] : []),
        acts,
      ];
      this.showInlineCard('terminal-dialog', '终端确认选项', bodyNodes);
      this.inlineDialogMenu = menu;
      const cardToken = this.inlineDialogToken;
    }, () => {
      if (this.inlineDialogProbe === ctl) this.inlineDialogProbe = null;
    });
  }
  async cancelTerminalDialog(menu = this.screenDialog) {
    if (this.pendingDialogAction || activeHostID() !== this.p.hostID) return;
    if (this.disposed || typeof this.api?.cancelTerminalDialog !== 'function') {
      this.notice.textContent = '当前服务不支持发送 Esc 取消终端对话框';
      return;
    }
    const context = this.sessionContext(), pending = {};
    const key = this.dialogKey();
    if (this.answeredDialog?.key === key) return;
    const target = this.dialogTarget(context, this.currentCard()?.ask, menu);
    const current = () => this.pendingDialogAction === pending && this.sameSession(context) && this.dialogKey() === key;
    this.setDialogAction(pending);
    let unknown = false;
    try {
      const res = await this.api.cancelTerminalDialog(this.p.id, target, { attempt: newAttemptID() });
      if (!current()) return;
      if (res?.sent === false) {
        this.notice.textContent = '终端当前没有打开的对话框';
        this.refreshStaleDialog(key, menu);
        return;
      }
      unknown = res?.sent !== true;
    } catch (e) {
      if (!current()) return;
      if (!e?.mayHaveBeenDelivered) {
        if (e?.status === 409) this.refreshStaleDialog(key, menu);
        this.notice.textContent = `发送 Esc 失败：${e?.message || e}`;
        return;
      }
      unknown = true;
    } finally {
      if (this.pendingDialogAction === pending) this.setDialogAction(null);
    }
    this.retireInlineDialog(key, menu);
    this.notice.textContent = unknown ? '取消的送达状态未知，请先到终端核对' : '已发送 Esc 取消终端对话框';
    this.finishScreenDialog(menu, this.notice.textContent, unknown);
    if (!unknown) this.refreshTerminalCardAfterDialog(context);
  }
  hasPendingApproval() {
    if (!this.approvalItems?.size) return false;
    const ws = this.p?.ws, run = this.p?.agent?.run || '';
    for (const raw of this.approvalItems.values()) {
      const it = typeof this.normalizeApprovalItem === 'function' ? this.normalizeApprovalItem(raw) : raw;
      if (it?.status === 'pending' && it.workspace === ws && (it.run ? it.run === run : !run && it.terminal === this.p?.id)) return true;
    }
    return false;
  }
  isGhostVisible(card = this.currentCard()) {
    const plainTextWaiting = card?.state === 'waiting' && this.isPlainTextAsk?.(card) && !this.screenDialog;
    return !!(
      this.active && !this.disposed && !this.ghostUnsupported && this.ghostOverlay
      && this.ghostSuggestion && this.ghostStintKey && this.ghostConsumedKey !== this.ghostStintKey
      && this.isComposerReady()
      && !this.uploading && !this.pendingQuestionReply && !this.editingComment && !(this.sending?.size > 0)
      && !this.ime?.composing
      && !this.slashMenuOpen && !this.effortOpen
      && !(this.input?.value?.length > 0) && !(this.attachments?.length > 0)
      && card?.state !== 'working' && (card?.state !== 'waiting' || plainTextWaiting) && card?.state !== 'error'
      && !card?.compacting && (!card?.ask || plainTextWaiting) && !this.screenDialog
      && !this.hasPendingApproval()
      && (this.runStatus ? this.runStatus.hidden : true)
    );
  }
  syncGhostOverlay(card = this.currentCard()) {
    if (!this.ghostOverlay || !this.input) return;
    const show = this.isGhostVisible(card);
    const text = show ? this.ghostSuggestion : '';
    if (this.ghostTextEl.textContent !== text) this.ghostTextEl.textContent = text;
    if (this.ghostBadgeEl) {
      const badgeTitle = show ? `点击或按 Tab / → 填入：${text}` : '';
      if (this.ghostBadgeEl.title !== badgeTitle) this.ghostBadgeEl.title = badgeTitle;
    }
    if (this.ghostOverlay.hidden !== !show) this.ghostOverlay.hidden = !show;
    const baseHint = this.basePlaceholder || '描述目标，或输入 / 使用命令…';
    const wantPlaceholder = show ? '' : baseHint;
    if (this.input.placeholder !== wantPlaceholder) this.input.placeholder = wantPlaceholder;
  }
  cancelGhostProbe({ clearState = false } = {}) {
    this.ghostProbe?.abort();
    this.ghostProbe = null;
    if (this.ghostRetryTimer && typeof clearTimeout === 'function') clearTimeout(this.ghostRetryTimer);
    this.ghostRetryTimer = null;
    if (clearState) {
      this.ghostSuggestion = '';
      this.ghostStintKey = '';
      this.ghostProbeDoneKey = '';
      this.ghostConsumedKey = '';
    } else if (this.ghostStintKey && this.ghostConsumedKey !== this.ghostStintKey && this.ghostProbeDoneKey !== this.ghostStintKey) {
      // Allow probing to resume if eligibility was transiently interrupted before exhausting retries.
      this.ghostStintKey = '';
    }
  }
  computeGhostStintKey(card = this.currentCard()) {
    if (!this.p?.id) return '';
    const end = this.identity ? Math.max(this.latestTranscriptEnd || 0, this.end || 0, this.tailEnd || 0) : 0;
    const rev = this.identity && end > 0
      ? `e:${end}`
      : `s:${card?.stateStartedAt || card?.stateAt || ''}`;
    const who = this.identity?.session || this.identity?.id || this.identity?.run || this.p?.agent?.run || this.unboundWritable?.run || '';
    return `${this.p.id}|${who}|${rev}`;
  }
  supportsTerminalSuggestion() {
    if (typeof hasCap !== 'function' || typeof CAP !== 'object' || !CAP?.terminalSuggestion) return true;
    const hostID = this.p?.hostID;
    return !hostID || hostID === activeHostID()
      ? hasCap(CAP.terminalSuggestion)
      : !!hostDirectory?.()?.get?.(hostID)?.capabilities?.includes(CAP.terminalSuggestion);
  }
  hasEarlierInFlightUnmanaged(target) {
    if (!Array.isArray(this.pending)) return false;
    const idx = this.pending.indexOf(target);
    const list = idx >= 0 ? this.pending.slice(0, idx) : this.pending;
    return list.some((it) => it && it !== target && !it.failed && !it.notSent && !it.confirmed
      && (it.kind === 'delivered' || it.kind === 'steered' || it.kind === 'local-queued' || it.kind === 'sending')
      && this.canRetry(it));
  }
  async flushLocalQueuedUnmanaged(card = this.currentCard(), { fromTimer = false } = {}) {
    if (this.disposed || this.localQueueDispatching || (this.sending?.size > 0) || !Array.isArray(this.pending)) return;
    if (typeof document !== 'undefined' && document.hidden) return;
    const it = this.pending.find((p) => p?.kind === 'local-queued');
    if (!it) return;
    if (this.isDead() || !this.canRetry(it)) {
      it.kind = 'failed';
      it.notSent = true;
      it.failed = this.isDead() ? '当前 CLI 已退出，排队消息未发送' : '当前会话已切换，排队消息未发送';
      delete it.localQueuePayload;
      this.renderPending();
      return this.flushLocalQueuedUnmanaged(card, { fromTimer });
    }
    const payload = it.localQueuePayload;
    if (!payload || typeof deliverMessage !== 'function') return;
    const targetHost = payload.hostID || this.p?.hostID;
    if (targetHost && activeHostID() !== targetHost) return;
    const stillWorking = card?.state === 'working';
    if (stillWorking && this.hasEarlierInFlightUnmanaged(it)) {
      if (this.canPoll()) this.schedulePoll();
      return;
    }
    if (stillWorking && this.localQueueTimer && !fromTimer) return;
    if (this.localQueueTimer && typeof clearTimeout === 'function') {
      clearTimeout(this.localQueueTimer);
      this.localQueueTimer = 0;
    }
    this.localQueueDispatching = it;
    this.sending?.add?.(it);
    it.status = '正在发送排队消息…';
    this.renderPending();
    let dispatched = false;
    let res;
    try {
      if (payload.identity && typeof this.api?.terminalChat === 'function') {
        const boundary = await this.api.terminalChat(this.p.id, { identity: 1 });
        if (!this.pending.includes(it) || !this.canRetry(it)) {
          throw Object.assign(new Error('当前会话已切换，消息未发送'), { notSent: true, code: 'session_changed' });
        }
        if (targetHost && activeHostID() !== targetHost) {
          throw Object.assign(new Error('已切离目标主机'), { notSent: true, code: 'host_switched' });
        }
        this.applyLifecycle(boundary);
        if (this.isDead()) {
          throw Object.assign(new Error(boundary?.released ? '原 Agent 已退出并返回终端 shell，消息未发送' : '当前 CLI 已退出，消息未发送'), { notSent: true, code: 'terminal_exited' });
        }
        const expectedSource = it.context?.source || '';
        if (!boundary?.identity || boundary.waiting || JSON.stringify(boundary.identity) !== JSON.stringify(payload.identity)
          || (expectedSource && boundary.source && boundary.source !== expectedSource)) {
          throw Object.assign(new Error('当前会话已切换，消息未发送'), { notSent: true, code: 'session_changed' });
        }
        it.boundaryOffset = Number.isFinite(boundary?.end) ? boundary.end : Math.max(this.tailEnd ?? 0, this.end || 0);
      }
      res = await deliverMessage({
        terminal: this.p.id,
        hostID: payload.hostID,
        ...(payload.identity ? { target: payload.identity } : {}),
        text: payload.text,
        ...(payload.images?.length ? { images: payload.images } : {}),
        submit: true,
        source: 'chat',
        when: 'auto',
        focus: false,
        notify: false,
        attempt: it.id,
        waitLink: LINK_WAIT_MS,
        valid: () => !this.disposed && this.pending.includes(it) && this.canRetry(it) && (!targetHost || activeHostID() === targetHost),
        onDispatch: () => { dispatched = true; },
      });
    } catch (e) {
      res = dispatched && !e.notSent
        ? { ok: true, unknown: true }
        : { ok: false, notSent: true, error: e.message, ...(e.code ? { code: e.code } : {}), ...(e.cancelled ? { cancelled: true } : {}) };
    } finally {
      this.sending?.delete?.(it);
      if (this.localQueueDispatching === it) this.localQueueDispatching = null;
    }
    if (this.disposed || !this.pending.includes(it)) return;
    // Defer rather than fail if the user switched hosts mid-flight before dispatch!
    if (!dispatched && res.notSent && this.canRetry(it) && !this.isDead()
      && (res.code === 'host_switched' || (targetHost && activeHostID() !== targetHost))) {
      it.status = '已排队 · 等待切回该主机后自动发送';
      this.renderPending();
      return;
    }
    if (!res.ok && !res.notSent) res = { ...res, ok: true, unknown: true };
    if (res.ok) {
      delete it.localQueuePayload;
      delete it.failed;
      it.notSent = false;
      it.unknown = !!res.unknown;
      it.kind = it.unknown ? 'unknown' : 'delivered';
      it.deliveredAt = Date.now();
      it.status = chatReceiptStatus(res);
      if (this.notice?.textContent?.includes('上一条消息仍在终端排队中')) this.notice.textContent = '';
      this.reconcilePending(this.windowPage?.items);
      this.renderPending();
      this.poll();
      void this.flushLocalQueuedUnmanaged();
      return;
    }
    const errText = typeof normalizeDeliveryError === 'function'
      ? normalizeDeliveryError(res.error || '', 'chat')
      : String(res.error || '').replaceAll('常用命令没有发送', '消息没有发送');
    if (res.notSent && res.code === 'guard' && /终端输入框里有你还没发出的内容/.test(errText)
      && this.currentCard()?.state === 'working' && (it.localQueueRetries || 0) < 4) {
      it.localQueueRetries = (it.localQueueRetries || 0) + 1;
      it.status = '已排队 · 等待当前回合空闲后自动发送';
      this.renderPending();
      if (typeof setTimeout === 'function') {
        this.localQueueTimer = setTimeout(() => {
          this.localQueueTimer = 0;
          void this.flushLocalQueuedUnmanaged(this.currentCard(), { fromTimer: true });
        }, 1200 * it.localQueueRetries);
      }
      return;
    }
    delete it.localQueuePayload;
    it.kind = 'failed';
    it.notSent = true;
    it.code = res.code || '';
    it.failed = errText || '发送未完成，请检查终端';
    if (this.canRetry(it) && !this.input?.value && !this.attachments?.length) {
      this.retryIntent = it;
      this.draftCaret = null;
      this.input.value = it.draft ?? it.text;
      this.attachments = [...(it.attachments || [])];
      this.renderAttachments();
      this.resizeInput();
      this.saveDraft?.();
      this.notice.textContent = `${it.failed}；原消息已放回输入框`;
    } else if (this.notice) {
      this.notice.textContent = it.failed;
    }
    this.renderPending();
    void this.flushLocalQueuedUnmanaged();
  }
  syncGhostSuggestionProbe(card = this.currentCard()) {
    const engine = this.currentEngine();
    const plainTextWaiting = this.isPlainTextAsk?.(card) && !this.screenDialog;
    const settledTranscript = !this.hydratingTranscript && (!this.identity || (this.end !== undefined && this.end !== null));
    const hasHistory = !!(this.windowPage?.items?.length || card?.state === 'done' || card?.state === 'seen'
      || card?.state === 'unread-done' || card?.lastReply || card?.reply || plainTextWaiting);
    const eligible = this.active && this.visible !== false && !this.disposed && !this.ghostUnsupported
      && settledTranscript
      && this.supportsTerminalSuggestion()
      && (typeof document === 'undefined' || !document.hidden)
      && this.isComposerReady()
      && !(this.sending?.size > 0)
      && typeof this.api?.terminalSuggestion === 'function'
      && !!this.p?.id
      && (engine === 'claude' || engine === 'codex')
      && hasHistory
      && card?.state !== 'working' && (card?.state !== 'waiting' || plainTextWaiting) && card?.state !== 'error'
      && !card?.compacting && (!card?.ask || plainTextWaiting) && !this.screenDialog
      && (this.runStatus ? this.runStatus.hidden : true);
    if (!eligible) {
      this.cancelGhostProbe({ clearState: card?.state === 'working' || (card?.state === 'waiting' && !plainTextWaiting) || this.isDead() || (!this.identity && !this.unboundWritable) });
      return;
    }
    const stintKey = this.computeGhostStintKey(card);
    if (stintKey === this.ghostStintKey) return;
    this.cancelGhostProbe({ clearState: false });
    this.ghostStintKey = stintKey;
    if (this.ghostConsumedKey === stintKey || this.ghostProbeDoneKey === stintKey) return;
    if (this.ghostSuggestion) {
      this.ghostSuggestion = '';
      this.syncGhostOverlay(card);
    }
    const delays = [700, 1800, 3500];
    let attempt = 0;
    const context = this.sessionContext();
    const runProbe = () => {
      this.ghostRetryTimer = null;
      if (this.disposed || !this.active || this.visible === false || this.ghostUnsupported || this.ghostStintKey !== stintKey
        || this.ghostConsumedKey === stintKey || this.ghostProbeDoneKey === stintKey || !this.sameSession(context)
        || (this.sending?.size > 0) || (typeof document !== 'undefined' && document.hidden)) {
        if (this.ghostConsumedKey !== stintKey && this.ghostProbeDoneKey !== stintKey) this.ghostStintKey = '';
        return;
      }
      const ctl = this.ghostProbe = typeof AbortController === 'function' ? new AbortController() : { signal: null, abort() {} };
      Promise.resolve(this.api.terminalSuggestion(this.p.id, ctl.signal, { surface: 'chat' })).then((res) => {
        if (this.ghostProbe !== ctl) return;
        this.ghostProbe = null;
        if (this.disposed || this.ghostStintKey !== stintKey || !this.sameSession(context)) return;
        const text = typeof res?.suggestion === 'string' ? res.suggestion.replace(/\s+/g, ' ').trim() : '';
        if (text) {
          this.ghostSuggestion = text;
          this.ghostProbeDoneKey = stintKey;
          this.syncGhostOverlay();
          return;
        }
        if (attempt < delays.length && typeof setTimeout === 'function') {
          this.ghostRetryTimer = setTimeout(runProbe, delays[attempt++]);
        } else {
          this.ghostProbeDoneKey = stintKey;
          if (this.ghostSuggestion) {
            this.ghostSuggestion = '';
            this.syncGhostOverlay();
          }
        }
      }, (err) => {
        if (this.ghostProbe === ctl) this.ghostProbe = null;
        if (err?.status === 404) {
          this.ghostUnsupported = true;
          this.cancelGhostProbe({ clearState: true });
          this.syncGhostOverlay();
          return;
        }
        if (this.ghostProbeDoneKey !== stintKey && this.ghostStintKey === stintKey) this.ghostStintKey = '';
      });
    };
    if (typeof setTimeout === 'function') {
      this.ghostRetryTimer = setTimeout(runProbe, 10);
    } else {
      runProbe();
    }
  }
  dismissGhostSuggestion() {
    if (!this.isGhostVisible()) return false;
    this.ghostConsumedKey = this.ghostStintKey;
    this.ghostSuggestion = '';
    this.cancelGhostProbe({ clearState: false });
    this.syncGhostOverlay();
    return true;
  }
  acceptGhostSuggestion() {
    if (!this.isGhostVisible()) return false;
    const text = this.ghostSuggestion;
    this.ghostSuggestion = '';
    this.ghostConsumedKey = this.ghostStintKey;
    this.cancelGhostProbe({ clearState: false });
    this.input.value = text;
    this.input.setSelectionRange?.(text.length, text.length);
    this.draftCaret = null;
    this.editDraft();
    this.syncDraftPresence();
    this.resizeInput();
    this.updateComposer();
    this.saveDraft();
    this.focus();
    return true;
  }
  dispose({ saveDraft = true } = {}) {
    if (!saveDraft) this.dropDraft = true;
    this.cancelGhostProbe({ clearState: true });
    this.planPreviewProbe?.abort?.(); this.planPreviewProbe = null;
    this.clearScreenDialog();
    this.inlineDialogProbe?.abort?.(); this.inlineDialogProbe = null;
    if (this.inlineDialogPollTimer && typeof clearTimeout === 'function') { clearTimeout(this.inlineDialogPollTimer); this.inlineDialogPollTimer = 0; }
    if (this.dialogRefreshTimer) { clearTimeout(this.dialogRefreshTimer); this.dialogRefreshTimer = null; }
    if (this.localQueueTimer) { clearTimeout(this.localQueueTimer); this.localQueueTimer = 0; }
    this.closeSlashMenu?.(); this.closeEffortPopover?.(false); this.unbindPopoverOutsideClose?.();
    this.flushCommentEdit?.({ restoreFocus: false, silentInvalid: true, render: false });
    this.editingComment = null; this.flushCommentEdit = null; this.unbindCommentEditIme?.(); this.unbindCommentEditIme = null;
    this.stopFocus?.(); this.jumpFocus?.(); this.modelSwitching?.restoreFocus?.(); this.clearQuestionForm();
    if (saveDraft && !this.dropDraft) this.saveDraft();
    else if (this.draftSaveTimer && typeof clearTimeout === 'function') { clearTimeout(this.draftSaveTimer); this.draftSaveTimer = 0; }
    this.disposed = true; this.stopRunTick?.(); this.cancelLayoutPin?.(); this.pendingScrollRestore = null; this.cancelRead(); this.cancelUploads(); this.cancelQueueRead();
    this.pruneAttachmentPreviews(true);
    this.uploadFailures = []; this.uploadReady = ''; this.uploadReadyVersion = 0;
    this.observer.disconnect(); this.resizeObserver.disconnect(); this.unbindIme(); this.unsub(); this.unsubAgentEvent?.(); this.unsubTerminalState?.(); this.unsubApproval(); this.unsubReplySuggestionSettings?.(); this.unsubSettingsVisibility?.();
    this.promptObserver?.disconnect();
    this.delegations?.dispose();
    this.statusFloat?.dispose?.();
    this.navigation.dispose();
    this.rail?.dispose?.();
    this.selectionBar?.dispose?.();
    this.items?.clear?.();
    this.windowPage?.clear?.();
    this.projected = this.projectedRows = this.renderedProjection = null;
    this.latestProcessNodes = [];
    this.approvalItems?.clear?.();
    this.approvalVersions?.clear?.();
    this.approvalCards = null;
    this.sourceProber?.dispose?.();
    this.sourceProber = null;
    this._planPreviewCache?.clear?.();
    if (this.resizeFrame && typeof cancelAnimationFrame === 'function') cancelAnimationFrame(this.resizeFrame);
    this.resizeFrame = 0;
    document.removeEventListener('visibilitychange', this.onVisibility);
    window.removeEventListener('pagehide', this.onPageHide);
    this.toggle.remove(); this.el.remove();
  }
}
