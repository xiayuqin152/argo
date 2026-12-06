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

export function chatEchoMatchSpan(sentText, residualText, { allowPrefix = false, prefixOnly = false } = {}) {
  const a = normalizeEchoText(sentText);
  if (!a || typeof residualText !== 'string' || !residualText) return null;
  const segs = residualText.split('\u0000').map(normalizeEchoText).filter(Boolean);
  if (!segs.length) return null;
  if (!prefixOnly) {
    for (let i = 0; i < segs.length; i++) {
      if (segs[i] === a) {
        const next = [...segs.slice(0, i), ...segs.slice(i + 1)];
        return { kind: 'exact', start: 0, end: segs[i].length, residual: next.join('\u0000') };
      }
    }
  }
  const aLen = cpLength(a);
  if (aLen < 8) return null;
  if (!prefixOnly) {
    for (let i = 0; i < segs.length; i++) {
      const seg = segs[i];
      const bLen = cpLength(seg);
      if (bLen < 8) continue;
      const idx = seg.indexOf(a);
      if (idx >= 0) {
        const pieces = [];
        if (idx > 0) pieces.push(seg.slice(0, idx));
        if (idx + a.length < seg.length) pieces.push(seg.slice(idx + a.length));
        const next = [...segs.slice(0, i), ...pieces, ...segs.slice(i + 1)];
        return { kind: 'substring', start: idx, end: idx + a.length, residual: next.join('\u0000') };
      }
    }
  }
  for (let i = 0; i < segs.length; i++) {
    const seg = segs[i];
    if (!(allowPrefix || seg.endsWith('…'))) continue;
    const clipped = seg.endsWith('…') ? seg.slice(0, -1) : seg;
    if (cpLength(clipped) >= 8 && a.startsWith(clipped)) {
      const next = [...segs.slice(0, i), ...segs.slice(i + 1)];
      return { kind: 'prefix', start: 0, end: seg.length, residual: next.join('\u0000') };
    }
  }
  return null;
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
  const map = claimed instanceof Map ? claimed : new Map();
  const byOffset = new Map();
  if (rows && typeof rows[Symbol.iterator] === 'function') {
    for (const row of rows) {
      if (!row || row.type !== 'message' || row.role !== 'user' || !Number.isFinite(row.offset)) continue;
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
  const records = [...byOffset.values()]
    .sort((a, b) => a.offset - b.offset)
    .map((rec) => {
      const normalized = normalizeEchoText(rec.texts.join('\n'));
      return {
        offset: rec.offset,
        key: `${rec.offset}:${rec.firstId}`,
        normalized,
        truncated: rec.truncated,
        imageCount: rec.imageCount,
        imageOnly: !normalized && rec.imageCount > 0,
      };
    });

  const isImageOnlyReceipt = (it) => !normalizeEchoText(it.text)
    || (!String(it.draft ?? '').trim() && Array.isArray(it.attachments) && it.attachments.length > 0);
  const eligible = list.map((it) => receiptEligible(it, identity, source));
  const matched = new Array(list.length).fill(false);
  let changed = false;

  // Pass 1: exact and substring matches across all eligible receipts before any
  // prefix fallback, so a shorter complete message never steals a longer send.
  for (let idx = 0; idx < list.length; idx++) {
    if (!eligible[idx]) continue;
    const it = list[idx];
    const boundary = Number.isFinite(it.boundaryOffset) ? it.boundaryOffset : 0;
    for (const rec of records) {
      if (rec.offset < boundary) continue;
      const residual = map.has(rec.key) ? map.get(rec.key) : rec.normalized;
      if (!residual) continue;
      const hit = chatEchoMatchSpan(it.text, residual, { allowPrefix: false });
      if (hit && hit.kind !== 'prefix') {
        map.set(rec.key, hit.residual);
        matched[idx] = true;
        changed = true;
        break;
      }
    }
  }

  // Pass 2: prefix fallback only for truncated records (row.truncated or trailing '…').
  for (let idx = 0; idx < list.length; idx++) {
    if (!eligible[idx] || matched[idx]) continue;
    const it = list[idx];
    const boundary = Number.isFinite(it.boundaryOffset) ? it.boundaryOffset : 0;
    for (const rec of records) {
      if (rec.offset < boundary) continue;
      const residual = map.has(rec.key) ? map.get(rec.key) : rec.normalized;
      if (!residual) continue;
      const hit = chatEchoMatchSpan(it.text, residual, { allowPrefix: rec.truncated, prefixOnly: true });
      if (hit) {
        map.set(rec.key, hit.residual);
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
    if (!isImageOnlyReceipt(it)) continue;
    const boundary = Number.isFinite(it.boundaryOffset) ? it.boundaryOffset : 0;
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
