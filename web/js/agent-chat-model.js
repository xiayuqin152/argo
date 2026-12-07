// Delivery receipts are local state, not proof that a native row has the same
// author. Without a real native attempt link, same-text rows stay unconfirmed.
import { isDeliveryUnknown, UNKNOWN_DELIVERY_MESSAGE } from './delivery-model.js';

export const CHAT_WINDOW = 300;
export const CHAT_RECEIPT_LIMIT = 20;
export const CHAT_DELIVERED_GRACE_MS = 60_000;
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

export function normalizeEchoText(text) {
  return String(text ?? '')
    .replace(/<attached_images>[\s\S]*?<\/attached_images>/gi, '')
    .replace(/<\/?pasted_content[^>]*>/gi, '')
    .replace(/\[Image #\d+\]/gi, '')
    .replace(/\s+/gu, '');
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

const NON_IMAGE_ATTACHMENT_KINDS = new Set(['message', 'terminal', 'web', 'code', 'restored']);
const RECEIPT_IMAGE_EXT_RE = /\.(?:png|jpe?g|gif|webp|bmp|svg|ico|heic|heif|avif)$/i;

function isImageAttachment(a) {
  if (!a || typeof a !== 'object') return false;
  if (typeof a.kind === 'string' && NON_IMAGE_ATTACHMENT_KINDS.has(a.kind)) return false;
  const text = typeof a.text === 'string' ? a.text.trim() : '';
  if (text.startsWith('文件引用：') || text.startsWith('以下引用自')) return false;
  if (text.startsWith('请用 Read查看图片：') || text.startsWith('请用图片查看工具查看图片：')) return true;
  const path = typeof a.title === 'string' && a.title ? a.title : (typeof a.label === 'string' ? a.label : '');
  return !!path && RECEIPT_IMAGE_EXT_RE.test(path.trim());
}

function matchNormalizedEchoSegments(a, aLen, segs, { allowPrefix = false, prefixOnly = false, exactOnly = false, allowPrefixMatch = !exactOnly } = {}) {
  if (!a || !segs.length) return null;
  if (!prefixOnly) {
    for (let i = 0; i < segs.length; i++) {
      if (segs[i] === a) {
        const next = [...segs.slice(0, i), ...segs.slice(i + 1)];
        return { kind: 'exact', start: 0, end: segs[i].length, segs: next };
      }
    }
    if (exactOnly) return null;
  }
  if (aLen < 8) return null;
  if (!prefixOnly) {
    for (let i = 0; i < segs.length; i++) {
      const seg = segs[i];
      if (cpLength(seg) < 8) continue;
      const idx = seg.indexOf(a);
      if (idx >= 0) {
        const pieces = [];
        if (idx > 0) pieces.push(seg.slice(0, idx));
        if (idx + a.length < seg.length) pieces.push(seg.slice(idx + a.length));
        const next = [...segs.slice(0, i), ...pieces, ...segs.slice(i + 1)];
        return { kind: 'substring', start: idx, end: idx + a.length, segs: next };
      }
    }
  }
  if (allowPrefixMatch || prefixOnly) {
    for (let i = 0; i < segs.length; i++) {
      const seg = segs[i];
      if (!(allowPrefix || seg.endsWith('…'))) continue;
      const clipped = seg.endsWith('…') ? seg.slice(0, -1) : seg;
      if (cpLength(clipped) >= 8 && a.startsWith(clipped)) {
        const next = [...segs.slice(0, i), ...segs.slice(i + 1)];
        return { kind: 'prefix', start: 0, end: seg.length, segs: next };
      }
    }
  }
  return null;
}

export function chatEchoMatchSpan(sentText, residualText, { allowPrefix = false, prefixOnly = false, exactOnly = false } = {}) {
  const a = normalizeEchoText(sentText);
  if (!a || typeof residualText !== 'string' || !residualText) return null;
  const segs = residualText.split('\u0000').map(normalizeEchoText).filter(Boolean);
  if (!segs.length) return null;
  const hit = matchNormalizedEchoSegments(a, cpLength(a), segs, { allowPrefix, prefixOnly, exactOnly, allowPrefixMatch: !exactOnly });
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
  if (it.kind === 'sending' || it.kind === 'failed' || it.kind === 'unknown' || it.kind === 'pasted') return false;
  if (it.kind === 'queued' && !it.queueDelivered) return false;
  if (!it.kind && !it.status) return false;
  if (!sameReceiptIdentity(it.context?.identity, identity)) return false;
  if ((it.context?.source ?? '') !== (source ?? '')) return false;
  if (it.kind === 'delivered' || it.kind === 'steered' || it.kind === 'native-accepted') return true;
  if (it.kind === 'queued' && it.queueDelivered === true) return true;
  return it.reconcilable === true && !!it.status;
}

export function reconcileChatReceipts(pending, rows, { identity, source = '', claimed, now = Date.now(), working = false } = {}) {
  const list = Array.isArray(pending) ? pending : [];
  if (!list.length || !identity) return { remaining: [...list], changed: false };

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

  const map = claimed instanceof Map ? claimed : new Map();
  const byOffset = new Map();
  if (rows && typeof rows[Symbol.iterator] === 'function') {
    for (const row of rows) {
      if (!row || row.type !== 'message' || row.role !== 'user' || !Number.isFinite(row.offset) || row.offset < minBoundary) continue;
      let rec = byOffset.get(row.offset);
      if (!rec) {
        rec = { offset: row.offset, firstId: String(row.id ?? ''), texts: [], truncated: false, imageCount: 0 };
        byOffset.set(row.offset, rec);
      }
      if (typeof row.text === 'string' && row.text) rec.texts.push(row.text);
      if (row.truncated === true) rec.truncated = true;
      if (Array.isArray(row.images) && row.images.length) rec.imageCount += row.images.length;
    }
  }

  const matched = new Array(list.length).fill(false);
  let changed = false;

  if (byOffset.size > 0) {
    const records = [];
    for (const rec of [...byOffset.values()].sort((a, b) => a.offset - b.offset)) {
      const key = `${rec.offset}:${rec.firstId}`;
      let segs;
      let imageOnly = false;
      if (map.has(key)) {
        const claimedVal = map.get(key);
        if (!claimedVal && rec.imageCount === 0) continue;
        segs = claimedVal ? claimedVal.split('\u0000').map(normalizeEchoText).filter(Boolean) : [];
        imageOnly = !claimedVal && rec.imageCount > 0 && !normalizeEchoText(rec.texts.join('\n'));
      } else {
        const normalized = normalizeEchoText(rec.texts.join('\n'));
        segs = normalized ? [normalized] : [];
        imageOnly = !normalized && rec.imageCount > 0;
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
      const normTexts = new Array(list.length);
      const normLens = new Array(list.length);
      for (let idx = 0; idx < list.length; idx++) {
        if (!eligible[idx]) continue;
        const norm = normalizeEchoText(list[idx].text);
        normTexts[idx] = norm;
        normLens[idx] = cpLength(norm);
      }

      const isImageOnlyReceipt = (it, idx) => !normTexts[idx]
        || (!String(it.draft ?? '').trim()
          && Array.isArray(it.attachments) && it.attachments.length > 0
          && it.attachments.every(isImageAttachment));

      // Pass 1a: exact matches across all eligible receipts first, so a shorter
      // receipt never steals a longer exact echo via substring match.
      for (let idx = 0; idx < list.length; idx++) {
        if (!eligible[idx] || !normTexts[idx]) continue;
        const boundary = boundaries[idx];
        const a = normTexts[idx];
        const aLen = normLens[idx];
        for (const rec of records) {
          if (rec.offset < boundary || !rec.segs.length) continue;
          const hit = matchNormalizedEchoSegments(a, aLen, rec.segs, { exactOnly: true });
          if (hit) {
            rec.segs = hit.segs;
            map.set(rec.key, hit.segs.join('\u0000'));
            matched[idx] = true;
            changed = true;
            break;
          }
        }
      }

      // Pass 1b: substring and residual exact matches across unmatched receipts
      // (keeping exact enabled so a <8 cp second receipt in a merged rapid send matches).
      for (let idx = 0; idx < list.length; idx++) {
        if (!eligible[idx] || matched[idx] || !normTexts[idx]) continue;
        const boundary = boundaries[idx];
        const a = normTexts[idx];
        const aLen = normLens[idx];
        for (const rec of records) {
          if (rec.offset < boundary || !rec.segs.length) continue;
          const hit = matchNormalizedEchoSegments(a, aLen, rec.segs, { allowPrefix: false, allowPrefixMatch: false });
          if (hit) {
            rec.segs = hit.segs;
            map.set(rec.key, hit.segs.join('\u0000'));
            matched[idx] = true;
            changed = true;
            break;
          }
        }
      }

      // Pass 2: prefix fallback only for truncated records (row.truncated or trailing '…').
      for (let idx = 0; idx < list.length; idx++) {
        if (!eligible[idx] || matched[idx] || normLens[idx] < 8) continue;
        const boundary = boundaries[idx];
        const a = normTexts[idx];
        const aLen = normLens[idx];
        for (const rec of records) {
          if (rec.offset < boundary || !rec.segs.length) continue;
          const hit = matchNormalizedEchoSegments(a, aLen, rec.segs, { allowPrefix: rec.truncated, prefixOnly: true, allowPrefixMatch: true });
          if (hit) {
            rec.segs = hit.segs;
            map.set(rec.key, hit.segs.join('\u0000'));
            matched[idx] = true;
            changed = true;
            break;
          }
        }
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
