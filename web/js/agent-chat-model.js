// Delivery receipts are local state, not proof that a native row has the same
// author. Without a real native attempt link, same-text rows stay unconfirmed.
import { isDeliveryUnknown, UNKNOWN_DELIVERY_MESSAGE } from './delivery-model.js';

export const CHAT_WINDOW = 300;
export const CHAT_RECEIPT_LIMIT = 20;
export function capChatReceipts(items) {
 return (items || []).slice(-CHAT_RECEIPT_LIMIT);
}
export function chatReceiptStatus(result) {
 if (isDeliveryUnknown(result)) return UNKNOWN_DELIVERY_MESSAGE;
 if (!result?.ok) return result?.error || '发送未完成，请检查终端';
 if (result.item?.native) return result.item.native.state === 'accepted' ? 'Codex 已接收' : '接收结果未知 · 请查看原会话';
 if (result.queued) return '已排队 · 等待 Agent 接收';
 if (result.pasted) return '已粘贴 · 请到终端确认';
 return '已投递 · 等待原生确认';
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
