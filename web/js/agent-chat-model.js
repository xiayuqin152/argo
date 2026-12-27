// Delivery receipts are local state, not proof that a native row has the same
// author. Without a real native attempt link, same-text rows stay unconfirmed.
import { isDeliveryUnknown, UNKNOWN_DELIVERY_MESSAGE, answerTarget, WAITING_REFUSAL } from './delivery-model.js';
import { runningWorkflows, workflowPhaseText } from './agent-insight-model.js';

export const CHAT_WINDOW = 300;
export const CHAT_RECEIPT_LIMIT = 20;
export const CHAT_DELIVERED_GRACE_MS = 60_000;
export const CHAT_WORKING_ENTER_KEY = 'argo.chat.workingEnter';

export function readWorkingEnterMode(storage) {
  try {
    return storage?.getItem?.(CHAT_WORKING_ENTER_KEY) === 'queue' ? 'queue' : 'cli';
  } catch {
    return 'cli';
  }
}

export function writeWorkingEnterMode(storage, mode) {
  const value = mode === 'queue' ? 'queue' : 'cli';
  try { storage?.setItem?.(CHAT_WORKING_ENTER_KEY, value); } catch { /* storage blocked */ }
  return value;
}

const SLASH_COMMAND_RE = /^\/([A-Za-z][A-Za-z0-9_:-]*)(?:[ \t]+[^\r\n]*)?$/;
export function isSlashCommandText(text) {
  if (typeof text !== 'string') return false;
  const trimmed = text.trim();
  if (!trimmed || /[\r\n]/.test(trimmed)) return false;
  return SLASH_COMMAND_RE.test(trimmed);
}

function firstWord(text) {
  const s = String(text ?? '').trim();
  if (!s) return '';
  const idx = s.search(/\s/);
  return idx < 0 ? s : s.slice(0, idx);
}

function slashCommandWord(text) {
  if (!isSlashCommandText(text)) return '';
  return firstWord(text).toLowerCase();
}

function eventMatchesCommand(evText, cmd) {
  const fw = firstWord(evText).toLowerCase();
  if (!fw) return false;
  return fw === cmd || (!fw.startsWith('/') && `/${fw}` === cmd);
}

const PINNED_SLASH = {
  claude: ['compact', 'clear', 'model', 'effort'],
  codex: ['compact', 'clear', 'new', 'model'],
};

export function chatSlashMatches(table, q = '', engine = '') {
  const query = String(q ?? '').toLowerCase();
  const list = Array.isArray(table) ? table : [];
  const matched = [];
  for (const c of list) {
    if (!c?.name) continue;
    if (c.name.toLowerCase().startsWith(query)) {
      matched.push(c);
    } else {
      const via = (c.aliases || []).find((a) => String(a || '').toLowerCase().startsWith(query));
      if (via) matched.push({ ...c, via });
    }
  }
  const pinned = PINNED_SLASH[engine] || [];
  if (!pinned.length || matched.length < 2) return matched;
  const rank = new Map(pinned.map((name, idx) => [name, idx]));
  return matched
    .map((item, idx) => ({ item, idx, pin: rank.has(item.name) ? rank.get(item.name) : pinned.length }))
    .sort((a, b) => (a.pin - b.pin) || (a.idx - b.idx))
    .map((x) => x.item);
}

export function resolveChatSendMode({
  managed = false,
  engine = '',
  card = null,
  queueView = null,
  text = '',
  hasAttachments = false,
  isSlash = undefined,
  workingEnterMode = 'cli',
  answeredQuestion = null,
  isMac = false,
} = {}) {
  const state = card?.state || '';
  const steerableEngine = !!managed && (engine === 'claude' || engine === 'codex');
  const codexApprovalsOK = engine !== 'codex'
    || ((!card?.permission || card.permission === 'full') && (!card?.autonomy || card.autonomy === 'full'));
  const qItems = Array.isArray(queueView?.items) ? queueView.items : [];
  const hasArgoQueuePending = (card?.queued || 0) > 0
    || qItems.some((it) => !it.native && !it.deliveryUnknown)
    || (queueView?.later?.length || 0) > 0
    || qItems.some((it) => !!it.pasted || !!it.deliveryUnknown || (it.native && it.native.state !== 'accepted'))
    || !!queueView?.hold;
  const slash = isSlash !== undefined ? !!isSlash : isSlashCommandText(text);
  const enterMode = workingEnterMode === 'queue' ? 'queue' : 'cli';
  const replyInfo = managed && state === 'waiting' && !hasAttachments && !slash ? answerTarget(card) : null;
  const canDirectReply = !!(replyInfo?.mode === 'reply' && (!answeredQuestion || answeredQuestion !== card?.ask?.questionID));
  const modEnter = isMac ? '⌘Enter' : 'Ctrl+Enter';
  const modShiftEnter = isMac ? '⌘⇧Enter' : 'Ctrl+Shift+Enter';

  if (managed && state === 'working') {
    const canDefaultSteer = steerableEngine && codexApprovalsOK && enterMode === 'cli'
      && !slash && !hasArgoQueuePending && !card?.ask;
    if (canDefaultSteer) {
      return {
        enter: 'steer',
        modEnter: 'queue',
        modShiftEnter: 'steer',
        canDirectReply: false,
        hasArgoQueuePending,
        codexApprovalsOK,
        showEnterModeToggle: true,
        secondary: {
          show: true,
          label: '排队',
          when: 'queue',
          disabled: false,
          title: `排到本轮结束后按顺序送达 · ${modEnter}`,
        },
        interrupt: {
          show: true,
          label: '打断并发送',
          disabled: false,
          title: '先按 Esc 打断当前回合，等 Agent 回到输入框再发送这条消息',
        },
        keyboardHint: `Enter 发给 CLI · ${modEnter} 排队 · Shift+Enter 换行`,
      };
    }
    const steerDisabled = slash || (steerableEngine && !codexApprovalsOK);
    const steerTitle = slash
      ? '斜杠命令会在本轮结束后执行，不支持运行中插话'
      : (steerableEngine && !codexApprovalsOK)
        ? 'Codex 当前需要终端审批确认，暂不支持运行中插话'
        : steerableEngine
          ? `工作中把这句插进当前回合：它在下一步（当前工具调用之后）就看到，不打断 · ${modShiftEnter}`
          : `Agent 工作中立即写入，不打断当前回合 · ${modShiftEnter}`;
    return {
      enter: 'auto',
      modEnter: 'queue',
      modShiftEnter: slash ? 'auto' : (steerableEngine ? (codexApprovalsOK ? 'steer' : 'blocked') : 'now'),
      canDirectReply: false,
      hasArgoQueuePending,
      codexApprovalsOK,
      showEnterModeToggle: steerableEngine,
      secondary: {
        show: true,
        label: '插话',
        when: steerableEngine ? 'steer' : 'now',
        disabled: steerDisabled,
        title: steerTitle,
      },
      interrupt: {
        show: steerableEngine,
        label: '打断并发送',
        disabled: slash,
        title: slash ? '斜杠命令不支持打断并发送' : '先按 Esc 打断当前回合，等 Agent 回到输入框再发送这条消息',
      },
      keyboardHint: `Enter 排队 · ${modShiftEnter} 插话 · Shift+Enter 换行`,
    };
  }

  if (managed && state === 'waiting') {
    if (canDirectReply) {
      return {
        enter: 'reply',
        modEnter: 'queue',
        modShiftEnter: 'refuse-waiting',
        canDirectReply: true,
        hasArgoQueuePending,
        codexApprovalsOK,
        showEnterModeToggle: steerableEngine && hasArgoQueuePending,
        secondary: {
          show: true,
          label: '排队',
          when: 'queue',
          disabled: false,
          title: `回答后再送达 · ${modEnter}`,
        },
        interrupt: { show: false, label: '打断并发送', disabled: true, title: '' },
        keyboardHint: `Enter 回复此问题 · ${modEnter} 回答后排队 · Shift+Enter 换行`,
      };
    }
    return {
      enter: 'auto',
      modEnter: 'queue',
      modShiftEnter: 'refuse-waiting',
      canDirectReply: false,
      hasArgoQueuePending,
      codexApprovalsOK,
      showEnterModeToggle: steerableEngine && hasArgoQueuePending,
      secondary: {
        show: true,
        label: '插话',
        when: 'steer',
        disabled: true,
        title: WAITING_REFUSAL,
      },
      interrupt: { show: false, label: '打断并发送', disabled: true, title: '' },
      keyboardHint: 'Enter 排队 · Shift+Enter 换行',
    };
  }

  if (managed && (state === 'error' || hasArgoQueuePending)) {
    return {
      enter: 'auto',
      modEnter: 'queue',
      modShiftEnter: 'now',
      canDirectReply: false,
      hasArgoQueuePending,
      codexApprovalsOK,
      showEnterModeToggle: steerableEngine && hasArgoQueuePending,
      secondary: {
        show: true,
        label: '立即发送',
        when: 'now',
        disabled: false,
        title: `跳过排队，立即写入终端 · ${modShiftEnter}`,
      },
      interrupt: { show: false, label: '打断并发送', disabled: true, title: '' },
      keyboardHint: `Enter 排队 · ${modShiftEnter} 立即发送 · Shift+Enter 换行`,
    };
  }

  return {
    enter: 'auto',
    modEnter: managed ? 'queue' : 'auto',
    modShiftEnter: managed ? 'auto' : null,
    canDirectReply: false,
    hasArgoQueuePending,
    codexApprovalsOK,
    showEnterModeToggle: false,
    secondary: { show: false, label: '插话', when: 'steer', disabled: true, title: '' },
    interrupt: { show: false, label: '打断并发送', disabled: true, title: '' },
    keyboardHint: 'Enter 发送 · Shift+Enter 换行',
  };
}
export function capChatReceipts(items) {
 return (items || []).slice(-CHAT_RECEIPT_LIMIT);
}
export function chatReceiptStatus(result) {
 if (isDeliveryUnknown(result)) return UNKNOWN_DELIVERY_MESSAGE;
 if (!result?.ok) return result?.error || '发送未完成，请检查终端';
 if (result.item?.native) return result.item.native.state === 'accepted' ? 'Codex 已接收' : '接收结果未知 · 请查看原会话';
 if (result.steered) return '已插话 · 等待 Agent 看到';
 if (result.queued) return result.note || '已排队 · 等待 Agent 接收';
 if (result.pasted) return '已粘贴 · 请到终端确认';
 return '已投递 · 等待原生确认';
}

function stripEchoFraming(text) {
  return String(text ?? '')
    .replace(/<attached_images>[\s\S]*?<\/attached_images>/gi, '')
    .replace(/<\/?pasted_content(?:\s[^>]*)?>/gi, '')
    .replace(/<image(?:\s[^>]*)?>|<\/image>/gi, '')
    .replace(/\[Image #\d+\]/gi, '');
}

function normalizeEchoStrict(text) {
  return stripEchoFraming(text).replace(/\r\n?/g, '\n').trim();
}

export function normalizeEchoText(text) {
  return stripEchoFraming(text).replace(/\s+/gu, ' ').trim();
}

function cpLength(s) {
  let n = 0;
  for (let i = 0; i < s.length; i++) {
    const c = s.charCodeAt(i);
    if (c >= 0xd800 && c <= 0xdbff && i + 1 < s.length) {
      const lo = s.charCodeAt(i + 1);
      if (lo >= 0xdc00 && lo <= 0xdfff) i++;
    }
    n++;
  }
  return n;
}

function nonWsCpLength(s) {
  return cpLength(String(s ?? '').replace(/\s+/gu, ''));
}

function collapseWs(s) {
  return String(s ?? '').replace(/\s+/gu, ' ').trim();
}

function collapseWithMap(strictSeg) {
  const s = String(strictSeg ?? '');
  let text = '';
  const starts = [];
  const ends = [];
  const re = /\s+/gu;
  let last = 0;
  let m;
  while ((m = re.exec(s)) !== null) {
    if (m.index > last) {
      for (let i = last; i < m.index; i++) {
        text += s[i];
        starts.push(i);
        ends.push(i + 1);
      }
    }
    const wsEnd = m.index + m[0].length;
    if (text.length > 0 && wsEnd < s.length) {
      text += ' ';
      starts.push(m.index);
      ends.push(wsEnd);
    }
    last = wsEnd;
  }
  if (last < s.length) {
    for (let i = last; i < s.length; i++) {
      text += s[i];
      starts.push(i);
      ends.push(i + 1);
    }
  }
  return { text, starts, ends };
}

const NON_IMAGE_ATTACHMENT_KINDS = new Set(['message', 'comment', 'terminal', 'web', 'page', 'answer', 'path', 'requirements', 'code', 'restored']);
const RECEIPT_IMAGE_EXT_RE = /\.(?:png|jpe?g|gif|webp|bmp|svg|ico|heic|heif|avif)$/i;
const ATTACHED_IMAGES_BLOCK_RE = /<attached_images>[\s\S]*?<\/attached_images>/i;
const ATTACHED_IMAGES_EXACT_RE = /^<attached_images>(?:(?!<\/attached_images>)[\s\S])*<\/attached_images>$/i;

export function isImageAttachment(a) {
  if (!a || typeof a !== 'object') return false;
  if (typeof a.kind === 'string' && NON_IMAGE_ATTACHMENT_KINDS.has(a.kind)) return false;
  if (a.image === true) return true;
  const text = typeof a.text === 'string' ? a.text.trim() : '';
  if (text.startsWith('文件引用：') || text.startsWith('以下引用自')) return false;
  if (ATTACHED_IMAGES_EXACT_RE.test(text)) return true;
  if (text.startsWith('请用 Read查看图片：') || text.startsWith('请用图片查看工具查看图片：')) return true;
  const path = typeof a.title === 'string' && a.title ? a.title : (typeof a.label === 'string' ? a.label : '');
  return !!path && RECEIPT_IMAGE_EXT_RE.test(path.trim());
}

function matchStrictExact(strictA, segs) {
  if (!strictA || !segs.length) return null;
  for (let i = 0; i < segs.length; i++) {
    if (segs[i] === strictA) {
      return { kind: 'exact', start: 0, end: segs[i].length, segs: [...segs.slice(0, i), ...segs.slice(i + 1)] };
    }
  }
  return null;
}

function matchCollapsedExact(collapsedA, segs) {
  if (!collapsedA || !segs.length) return null;
  for (let i = 0; i < segs.length; i++) {
    if (collapseWs(segs[i]) === collapsedA) {
      return { kind: 'exact', start: 0, end: segs[i].length, segs: [...segs.slice(0, i), ...segs.slice(i + 1)] };
    }
  }
  return null;
}

function matchStrictSubstring(strictA, nonWsLen, segs) {
  if (!strictA || nonWsLen < 8 || !segs.length) return null;
  for (let i = 0; i < segs.length; i++) {
    const seg = segs[i];
    if (seg.length < strictA.length) continue;
    const idx = seg.indexOf(strictA);
    if (idx >= 0) {
      const end = idx + strictA.length;
      const pieces = [];
      const left = seg.slice(0, idx).trim();
      const right = seg.slice(end).trim();
      if (left) pieces.push(left);
      if (right) pieces.push(right);
      return { kind: 'substring', start: idx, end, segs: [...segs.slice(0, i), ...pieces, ...segs.slice(i + 1)] };
    }
  }
  return null;
}

function matchCollapsedSubstring(collapsedA, nonWsLen, segs) {
  if (!collapsedA || nonWsLen < 8 || !segs.length) return null;
  for (let i = 0; i < segs.length; i++) {
    const seg = segs[i];
    if (seg.length < collapsedA.length) continue;
    const mapped = collapseWithMap(seg);
    const idx = mapped.text.indexOf(collapsedA);
    if (idx >= 0) {
      const rawStart = mapped.starts[idx];
      const rawEnd = mapped.ends[idx + collapsedA.length - 1];
      const pieces = [];
      const left = seg.slice(0, rawStart).trim();
      const right = seg.slice(rawEnd).trim();
      if (left) pieces.push(left);
      if (right) pieces.push(right);
      return { kind: 'substring', start: rawStart, end: rawEnd, segs: [...segs.slice(0, i), ...pieces, ...segs.slice(i + 1)] };
    }
  }
  return null;
}

function matchStrictPrefix(strictA, nonWsLen, segs, allowPrefix = false) {
  if (!strictA || nonWsLen < 8 || !segs.length) return null;
  for (let i = 0; i < segs.length; i++) {
    const seg = segs[i];
    if (!(allowPrefix || seg.endsWith('…'))) continue;
    const clipped = seg.endsWith('…') ? seg.slice(0, -1) : seg;
    if (nonWsCpLength(clipped) >= 8 && strictA.startsWith(clipped)) {
      return { kind: 'prefix', start: 0, end: seg.length, segs: [...segs.slice(0, i), ...segs.slice(i + 1)] };
    }
  }
  return null;
}

function matchCollapsedPrefix(collapsedA, nonWsLen, segs, allowPrefix = false) {
  if (!collapsedA || nonWsLen < 8 || !segs.length) return null;
  for (let i = 0; i < segs.length; i++) {
    const seg = segs[i];
    if (!(allowPrefix || seg.endsWith('…'))) continue;
    const clipped = seg.endsWith('…') ? seg.slice(0, -1) : seg;
    const collapsedClipped = String(clipped ?? '').replace(/\s+/gu, ' ').replace(/^ /, '');
    if (nonWsCpLength(collapsedClipped) >= 8 && collapsedA.startsWith(collapsedClipped)) {
      return { kind: 'prefix', start: 0, end: seg.length, segs: [...segs.slice(0, i), ...segs.slice(i + 1)] };
    }
  }
  return null;
}

export function chatEchoMatchSpan(sentText, residualText, { allowPrefix = false, prefixOnly = false, exactOnly = false } = {}) {
  const strictA = normalizeEchoStrict(sentText);
  if (!strictA || typeof residualText !== 'string' || !residualText) return null;
  const segs = residualText.split('\u0000').map(normalizeEchoStrict).filter(Boolean);
  if (!segs.length) return null;
  const collapsedA = collapseWs(strictA);
  const nonWsLen = nonWsCpLength(strictA);
  const allowPrefixMatch = !exactOnly;
  let hit = null;
  if (!prefixOnly) {
    hit = matchStrictExact(strictA, segs) || matchCollapsedExact(collapsedA, segs);
    if (!hit && exactOnly) return null;
  }
  if (!hit && nonWsLen >= 8) {
    if (!prefixOnly) {
      hit = matchStrictSubstring(strictA, nonWsLen, segs) || matchCollapsedSubstring(collapsedA, nonWsLen, segs);
    }
    if (!hit && (allowPrefixMatch || prefixOnly)) {
      hit = matchStrictPrefix(strictA, nonWsLen, segs, allowPrefix) || matchCollapsedPrefix(collapsedA, nonWsLen, segs, allowPrefix);
    }
  }
  return hit ? { kind: hit.kind, start: hit.start, end: hit.end, residual: hit.segs.join('\u0000') } : null;
}

function sameReceiptIdentity(a, b) {
  if (a === b) return true;
  if (!a || !b) return false;
  if (typeof a === 'string' || typeof b === 'string') return String(a) === String(b);
  if (typeof a !== 'object' || typeof b !== 'object') return false;
  return (a.run || '') === (b.run || '')
    && (a.engine || '') === (b.engine || '')
    && (a.session || '') === (b.session || '')
    && (a.pid || 0) === (b.pid || 0)
    && (a.start || '') === (b.start || '')
    && (a.started || '') === (b.started || '');
}

function receiptEligible(it, identity, source) {
  if (!it || typeof it !== 'object') return false;
  if (it.failed || it.notSent === true || it.unknown === true) return false;
  if (it.kind === 'sending' || it.kind === 'local-queued' || it.kind === 'failed' || it.kind === 'unknown' || it.kind === 'pasted') return false;
  if (it.kind === 'queued' && !it.queueDelivered) return false;
  if (!it.kind && !it.status) return false;
  if (!sameReceiptIdentity(it.context?.identity, identity)) return false;
  if ((it.context?.source ?? '') !== (source ?? '')) return false;
  if (it.kind === 'delivered' || it.kind === 'steered' || it.kind === 'native-accepted') return true;
  if (it.kind === 'queued' && it.queueDelivered === true) return true;
  return it.reconcilable === true && !!it.status;
}

const receiptRetentionStates = new WeakMap();

export function reconcileChatReceipts(pending, rows, { identity, source = '', claimed, now = Date.now(), working = false } = {}) {
  const list = Array.isArray(pending) ? pending : [];
  if (!list.length || !identity) return { remaining: [...list], changed: false };

  const map = claimed instanceof Map ? claimed : new Map();
  let retentionBoundary = Infinity;
  let hasProtected = false;
  let reliableBoundary = true;
  for (const it of list) {
    if (!it || typeof it !== 'object' || it.notSent === true) continue;
    const context = it.context;
    if (!sameReceiptIdentity(context?.identity, identity) || (context?.source ?? '') !== (source ?? '')) continue;
    hasProtected = true;
    const boundary = it.boundaryOffset;
    if (!Number.isSafeInteger(boundary) || boundary < 0) reliableBoundary = false;
    else if (boundary < retentionBoundary) retentionBoundary = boundary;
  }
  // Claimed rows are replay guards, not a history cache. Retire only offsets
  // strictly before every related unresolved send. Geometric growth avoids
  // repeated full scans; a large pinned map also retries when its floor moves.
  if (hasProtected && reliableBoundary) {
    let state = receiptRetentionStates.get(map);
    if (!state || state.size > map.size) state = { size: 0, boundary: -1 };
    const growth = map.size - state.size;
    const grown = growth >= CHAT_RECEIPT_LIMIT && growth >= state.size;
    const advanced = map.size >= CHAT_RECEIPT_LIMIT && retentionBoundary > state.boundary;
    if (grown || advanced) {
      for (const key of map.keys()) {
        if (typeof key !== 'string') continue;
        const match = key.startsWith('event:') ? /^event:(\d+):.+/.exec(key) : /^(\d+):/.exec(key);
        if (!match) continue;
        const offset = Number(match[1]);
        if (Number.isSafeInteger(offset) && offset < retentionBoundary) map.delete(key);
      }
      receiptRetentionStates.set(map, { size: map.size, boundary: retentionBoundary });
    }
  }

  const eligible = new Array(list.length);
  const boundaries = new Array(list.length);
  let hasEligible = false;
  let minBoundary = Infinity;
  for (let idx = 0; idx < list.length; idx++) {
    const ok = receiptEligible(list[idx], identity, source);
    eligible[idx] = ok;
    if (ok) {
      hasEligible = true;
      const b = Number.isFinite(list[idx].boundaryOffset) ? list[idx].boundaryOffset : 0;
      boundaries[idx] = b;
      if (b < minBoundary) minBoundary = b;
    }
  }
  if (!hasEligible) return { remaining: [...list], changed: false };

  const byOffset = new Map();
  const events = [];
  if (rows && typeof rows[Symbol.iterator] === 'function') {
    for (const row of rows) {
      if (!row || !Number.isFinite(row.offset) || row.offset < minBoundary) continue;
      if (row.type === 'event') {
        events.push(row);
        continue;
      }
      if (row.type !== 'message' || row.role !== 'user') continue;
      let rec = byOffset.get(row.offset);
      if (!rec) {
        rec = { offset: row.offset, firstId: String(row.id ?? ''), texts: [], truncated: false, imageCount: 0, hasAttachedImages: false };
        byOffset.set(row.offset, rec);
      }
      if (typeof row.text === 'string' && row.text) {
        rec.texts.push(row.text);
        if (ATTACHED_IMAGES_BLOCK_RE.test(row.text)) rec.hasAttachedImages = true;
      }
      if (row.truncated === true) rec.truncated = true;
      if (Array.isArray(row.images) && row.images.length) rec.imageCount += row.images.length;
    }
  }

  const matched = new Array(list.length).fill(false);
  let changed = false;

  // Pass 0: a command-specific native event confirms one post-boundary send.
  // Bare command_output has no command or attempt identity, so it cannot
  // confirm a receipt. /compact is confirmed only by its non-auto boundary:
  // the command and output may be projected on either side of that boundary
  // and belong to the same invocation. Claimed events survive page replay.
  if (events.length > 0) {
    for (const ev of events) {
      const eventKey = `event:${ev.offset}:${String(ev.id ?? '')}`;
      if (map.has(eventKey)) continue;
      if (ev.name === 'compact' && /^已自动压缩/.test(String(ev.text || '').trim())) continue;
      if (ev.name !== 'command' && ev.name !== 'compact') continue;
      for (let idx = 0; idx < list.length; idx++) {
        if (!eligible[idx] || matched[idx] || ev.offset < boundaries[idx]) continue;
        const cmd = slashCommandWord(list[idx].text);
        const ok = cmd === '/compact'
          ? ev.name === 'compact'
          : ev.name === 'command' && eventMatchesCommand(ev.text, cmd);
        if (ok) {
          map.set(eventKey, list[idx].id || true);
          matched[idx] = true;
          changed = true;
          break;
        }
      }
    }
  }

  if (byOffset.size > 0) {
    const records = [];
    for (const rec of [...byOffset.values()].sort((a, b) => a.offset - b.offset)) {
      const key = `${rec.offset}:${rec.firstId}`;
      const hasImages = rec.imageCount > 0 || !!rec.hasAttachedImages;
      let segs;
      let imageOnly = false;
      if (map.has(key)) {
        const claimedVal = map.get(key);
        if (!claimedVal && !hasImages) continue;
        segs = claimedVal ? claimedVal.split('\u0000').map(normalizeEchoStrict).filter(Boolean) : [];
        imageOnly = !claimedVal && hasImages && !normalizeEchoStrict(rec.texts.join('\n'));
      } else {
        const normalized = normalizeEchoStrict(rec.texts.join('\n'));
        segs = normalized ? [normalized] : [];
        imageOnly = !normalized && hasImages;
      }
      if (!segs.length && !imageOnly) continue;
      records.push({
        offset: rec.offset,
        key,
        segs,
        truncated: rec.truncated,
        imageCount: rec.imageCount,
        imageOnly,
      });
    }

    if (records.length > 0) {
      const strictTexts = new Array(list.length);
      const collapsedTexts = new Array(list.length);
      const nonWsLens = new Array(list.length);
      for (let idx = 0; idx < list.length; idx++) {
        if (!eligible[idx]) continue;
        const strict = normalizeEchoStrict(list[idx].text);
        strictTexts[idx] = strict;
        collapsedTexts[idx] = collapseWs(strict);
        nonWsLens[idx] = nonWsCpLength(strict);
      }

      const isImageOnlyReceipt = (it, idx) => !strictTexts[idx]
        || (!String(it.draft ?? '').trim()
          && Array.isArray(it.attachments) && it.attachments.length > 0
          && it.attachments.every(isImageAttachment));

      const applyMatch = (idx, tryRec) => {
        const boundary = boundaries[idx];
        for (const rec of records) {
          if (rec.offset < boundary || !rec.segs.length) continue;
          const hit = tryRec(rec);
          if (hit) {
            rec.segs = hit.segs;
            map.set(rec.key, hit.segs.join('\u0000'));
            matched[idx] = true;
            changed = true;
            return true;
          }
        }
        return false;
      };

      const sweepStrictExact = () => {
        for (let idx = 0; idx < list.length; idx++) {
          if (!eligible[idx] || matched[idx] || !strictTexts[idx]) continue;
          applyMatch(idx, (rec) => matchStrictExact(strictTexts[idx], rec.segs));
        }
      };

      const sweepCollapsedExact = (minNonWsLen = 0) => {
        for (let idx = 0; idx < list.length; idx++) {
          if (!eligible[idx] || matched[idx] || !collapsedTexts[idx] || nonWsLens[idx] < minNonWsLen) continue;
          applyMatch(idx, (rec) => matchCollapsedExact(collapsedTexts[idx], rec.segs));
        }
      };

      // Pass 1a: strict exact matches across ALL eligible receipts first, so
      // whitespace-distinct receipts (e.g. 'A  B' vs 'A B') never cross-match
      // and a shorter receipt never steals a longer exact echo via substring.
      sweepStrictExact();

      // Pass 1b: collapsed exact matches across remaining unmatched receipts
      // (handles framing double spaces / '\n' vs ' ', never matches 'A B' with 'AB').
      sweepCollapsedExact();

      // Pass 1c: strict substring (nonWsLen >= 8); after each cut, sweep strict
      // exact across all remaining receipts so strict residuals (including <8 cp
      // receipts) always win before any later substring cut or collapsed match.
      let pass1cHit = false;
      for (let idx = 0; idx < list.length; idx++) {
        if (!eligible[idx] || matched[idx] || !strictTexts[idx] || nonWsLens[idx] < 8) continue;
        if (applyMatch(idx, (rec) => matchStrictSubstring(strictTexts[idx], nonWsLens[idx], rec.segs))) {
          pass1cHit = true;
          sweepStrictExact();
        }
      }
      if (pass1cHit) sweepCollapsedExact();

      // Pass 1d: collapsed substring (nonWsLen >= 8), back-mapped to strict segs.
      // After each cut, sweep strict exact (all lengths) and collapsed exact
      // (nonWsLen >= 8, which cannot have an unconsumed strict match after Pass 1c)
      // before later receipts attempt collapsed substring; defer <8 cp collapsed
      // exact until Pass 1d finishes so strict residuals across records still win.
      let pass1dHit = false;
      for (let idx = 0; idx < list.length; idx++) {
        if (!eligible[idx] || matched[idx] || !collapsedTexts[idx] || nonWsLens[idx] < 8) continue;
        if (applyMatch(idx, (rec) => matchCollapsedSubstring(collapsedTexts[idx], nonWsLens[idx], rec.segs))) {
          pass1dHit = true;
          sweepStrictExact();
          sweepCollapsedExact(8);
        }
      }
      if (pass1dHit) sweepCollapsedExact();

      // Pass 2a: strict prefix fallback only for truncated records (row.truncated or trailing '…').
      for (let idx = 0; idx < list.length; idx++) {
        if (!eligible[idx] || matched[idx] || nonWsLens[idx] < 8) continue;
        const a = strictTexts[idx];
        const aLen = nonWsLens[idx];
        applyMatch(idx, (rec) => matchStrictPrefix(a, aLen, rec.segs, rec.truncated));
      }

      // Pass 2b: collapsed prefix fallback only for truncated records.
      for (let idx = 0; idx < list.length; idx++) {
        if (!eligible[idx] || matched[idx] || nonWsLens[idx] < 8) continue;
        const a = collapsedTexts[idx];
        const aLen = nonWsLens[idx];
        applyMatch(idx, (rec) => matchCollapsedPrefix(a, aLen, rec.segs, rec.truncated));
      }

      // Pass 3: image-only user records (where CLI stripped/converted text to image blocks only).
      for (let idx = 0; idx < list.length; idx++) {
        if (!eligible[idx] || matched[idx]) continue;
        const it = list[idx];
        if (!isImageOnlyReceipt(it, idx)) continue;
        const boundary = boundaries[idx];
        for (const rec of records) {
          if (rec.offset < boundary || !rec.imageOnly) continue;
          const imgKey = `${rec.key}#img`;
          const avail = map.has(imgKey) ? map.get(imgKey) : 1;
          if (avail <= 0) continue;
          map.set(imgKey, avail - 1);
          matched[idx] = true;
          changed = true;
          break;
        }
      }
    }
  }

  const remaining = [];
  for (let idx = 0; idx < list.length; idx++) {
    if (matched[idx]) continue;
    const it = list[idx];
    if (eligible[idx]
      && (it.kind === 'delivered' || it.kind === 'steered')
      && !working && Number.isFinite(it.deliveredAt) && now - it.deliveredAt >= CHAT_DELIVERED_GRACE_MS) {
      changed = true;
      continue;
    }
    remaining.push(it);
  }
  return { remaining, changed };
}
export const nearChatBottom = (el) => el.scrollHeight - el.clientHeight - el.scrollTop <= 48;
export const chatScope = (p) => `argo.chat:${encodeURIComponent(p.hostID)}:${encodeURIComponent(p.ws)}:${encodeURIComponent(p.id)}`;
// Only a paired file header is metadata: ---/+++ inside hunks is content.
export function chatDiffLines(diff) {
  let hunk = false;
  return String(diff || '').split('\n').map((text, i, lines) => {
    let kind = '';
    if (text.startsWith('@@') || text.startsWith('***')) { kind = 'head'; hunk = text.startsWith('@@'); }
    else if (!hunk && (text.startsWith('--- ') && lines[i + 1]?.startsWith('+++ ') || text.startsWith('+++ ') && lines[i - 1]?.startsWith('--- '))) kind = 'head';
    else if (text.startsWith('+')) kind = 'add';
    else if (text.startsWith('-')) kind = 'del';
    return { text, kind };
  });
}
// Zero-allocation single-pass count matching chatDiffLines(diff) exactly.
export function chatDiffCounts(diff) {
  const s = String(diff || '');
  const len = s.length;
  let added = 0, removed = 0, hunk = false, prevMinusHeader = false, start = 0;
  while (start <= len) {
    let end = s.indexOf('\n', start);
    if (end < 0) end = len;
    const width = end - start;
    const c0 = width > 0 ? s.charCodeAt(start) : 0;
    let minusHeader = false;
    if ((c0 === 64 && width >= 2 && s.charCodeAt(start + 1) === 64)
      || (c0 === 42 && width >= 3 && s.charCodeAt(start + 1) === 42 && s.charCodeAt(start + 2) === 42)) {
      hunk = c0 === 64;
    } else if (!hunk && c0 === 45 && width >= 4 && s.startsWith('--- ', start) && end < len && s.startsWith('+++ ', end + 1)) {
      minusHeader = true;
    } else if (!hunk && c0 === 43 && width >= 4 && s.startsWith('+++ ', start) && prevMinusHeader) {
      // paired '+++ ' file header
    } else if (c0 === 43) {
      added++;
    } else if (c0 === 45) {
      removed++;
    }
    prevMinusHeader = minusHeader;
    if (end === len) break;
    start = end + 1;
  }
  return { added, removed };
}

const BG_EPOCH_2000 = Date.UTC(2000, 0, 1);
const isZeroStamp = (t) => {
  if (!t) return true;
  const ms = Date.parse(t);
  return !(ms >= BG_EPOCH_2000);
};
const isRunningSubagent = (m) => !m?.task
  && (m?.status === 'active' || m?.status === 'working' || m?.status === 'running')
  && isZeroStamp(m.ended);

// Summarize background activity (background shell commands, plus running
// workflows and active non-task subagents when the main turn is not working).
export function backgroundActivitySummary(card, inlineMembers = false) {
  if (!card || typeof card !== 'object') return null;
  if (card.state === 'exited' || card.state === 'closed' || card.state === 'dead'
    || card.exited === true || card.released === true || card.alive === false
    || Number.isInteger(card.exitCode)) {
    return null;
  }
  const rawBg = Number(card.backgroundCommands);
  const bgCount = Number.isFinite(rawBg) && rawBg > 0 ? Math.floor(rawBg) : 0;
  const bgNames = bgCount > 0 && Array.isArray(card.backgroundNames)
    ? card.backgroundNames.map((s) => String(s ?? '').trim()).filter(Boolean)
    : [];
  const mainWorking = card.state === 'working';
  const wfs = !mainWorking ? runningWorkflows(card.workflows) : [];
  const hasWorkflow = wfs.length > 0;
  const activeMemberList = !inlineMembers && !mainWorking && Array.isArray(card.members)
    ? card.members.filter(isRunningSubagent)
    : [];
  const activeMembers = activeMemberList.length;

  if (!bgCount && !hasWorkflow && !activeMembers) return null;

  const textParts = [];
  const titleParts = [];

  if (bgCount > 0) {
    if (bgNames.length > 0) {
      const namePreview = bgCount === 1 ? bgNames[0] : `${bgNames[0]} 等`;
      textParts.push(`后台 ${bgCount} 个命令运行中 · ${namePreview}`);
      const allNames = bgNames.join('、');
      titleParts.push(
        bgCount > bgNames.length
          ? `后台 ${bgCount} 个命令运行中：${allNames} 等`
          : `后台 ${bgCount} 个命令运行中：${allNames}`,
      );
    } else {
      textParts.push(`后台 ${bgCount} 个命令运行中`);
      titleParts.push(`后台 ${bgCount} 个命令运行中`);
    }
  }

  if (hasWorkflow) {
    const w = wfs[0];
    const wfName = String(w.name || '').trim();
    const phase = workflowPhaseText(w);
    const head = wfName ? `后台工作流 ${wfName}` : '后台工作流';
    textParts.push(phase ? `${head}（${phase}）运行中` : `${head} 运行中`);
    const wfDetails = wfs.map((item) => {
      const n = String(item.name || '').trim();
      const p = workflowPhaseText(item);
      const counts = item.agents > 0 ? `${item.done || 0}/${item.agents}` : '';
      return [n ? `工作流 ${n}` : '工作流', p, counts].filter(Boolean).join(' · ');
    });
    titleParts.push(wfDetails.join('；'));
  }

  const runningWfIDs = new Set(wfs.map((w) => w?.id).filter(Boolean));
  const standaloneMembers = hasWorkflow
    ? activeMemberList.filter((m) => !m.workflow || (runningWfIDs.size > 0 && !runningWfIDs.has(m.workflow)))
    : activeMemberList;
  if (standaloneMembers.length > 0) {
    textParts.push(`${standaloneMembers.length} 个后台子 Agent 运行中`);
    const memberNames = standaloneMembers.map((m) => String(m.name || m.id || '').trim()).filter(Boolean);
    titleParts.push(
      memberNames.length
        ? `${standaloneMembers.length} 个后台子 Agent 运行中：${memberNames.slice(0, 5).join('、')}${memberNames.length > 5 ? ' 等' : ''}`
        : `${standaloneMembers.length} 个后台子 Agent 运行中`,
    );
  }

  return {
    text: textParts.join(' · '),
    title: titleParts.join('\n'),
    bgCount,
    hasWorkflow,
    activeMembers,
  };
}
