// Requirement-ledger rules shared by the team card (docs/api.md v1.33). Pure,
// so `node --test` covers the status/evidence contract without a browser.
export const LEDGER_STATUS = [
  { id: 'open', label: '待办' },
  { id: 'doing', label: '进行中' },
  { id: 'done', label: '完成' },
  { id: 'declined', label: '不做' },
  { id: 'superseded', label: '被取代' },
  { id: 'dismissed', label: '不是需求' },
];

// UD-12: the card's 不是需求 is one click; the Lead's CLI writes its own reason.
export const DISMISS_REASON = '用户标记：不是需求';

export const ledgerStatusLabel = (s) => LEDGER_STATUS.find((x) => x.id === s)?.label || s;

// Build the PATCH body. Throws Error(中文) when the chosen status needs a
// field the user did not fill; the server applies the same rules.
export function ledgerChange(status, fields = {}) {
  const trim = (v) => (typeof v === 'string' ? v.trim() : '');
  const body = { status };
  if (status === 'done') {
    body.evidence = trim(fields.evidence);
    body.task = trim(fields.task);
    if (!body.evidence && !body.task) throw new Error('完成需要证据文字或任务 id');
  } else if (status === 'declined') {
    body.reason = trim(fields.reason);
    if (!body.reason) throw new Error('不做需要原因');
  } else if (status === 'superseded') {
    body.reason = trim(fields.reason);
    body.supersededBy = trim(fields.supersededBy);
    if (!body.reason) throw new Error('被取代需要原因');
    if (!body.supersededBy) throw new Error('需要填写取代它的台账项编号');
  } else if (status === 'dismissed') {
    body.reason = DISMISS_REASON;
  } else if (!LEDGER_STATUS.some((x) => x.id === status)) {
    throw new Error('未知的台账状态');
  }
  return body;
}

// The compact row's input set for a status.
export function ledgerFields(status) {
  if (status === 'done') return ['evidence', 'task'];
  if (status === 'declined') return ['reason'];
  if (status === 'superseded') return ['reason', 'supersededBy'];
  return [];
}

// FT159-02: the split box's first text: the original cut at 、；。 and line
// breaks, one part per line (the user edits it before splitting).
export function splitDraft(text) {
  return String(text || '').split(/[、；;。\n]/).map((s) => s.trim()).filter(Boolean).join('\n');
}
// The parts a split sends: the box's non-empty lines.
export const splitParts = (value) => String(value || '').split('\n').map((s) => s.trim()).filter(Boolean);
// Why a split cannot go out yet, '' when it can (the server checks the same).
export function splitRefusal(item, parts) {
  if (item?.status === 'done') return '已标完成的台账项不能拆分，先把状态改回待办';
  if (parts && parts.length < 2) return '至少要拆成两条，每行一条';
  return '';
}

// FT159-01: the rail turn of an item's native user record; -1 when the item
// has no id or the transcript has no such record (never a guessed row).
export const turnIndexOf = (turns, item) => (item?.nativeId ? (turns || []).findIndex((t) => t.nativeId === item.nativeId) : -1);
// The search 「在历史会话里打开」 starts with: the original's first 20 characters.
export const historyQuery = (item) => [...String(item?.text || item?.summary || '').replace(/\s+/g, ' ').trim()].slice(0, 20).join('');
