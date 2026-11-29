// FT51-02 「全部标为已看」, without the page: which cards are marked, the toast
// words and the marking loop. seen-all.js gives it the page's live cards,
// the existing POST /api/agents/{run}/seen and the toast.
// node --test web/dev/test/seen-all.test.mjs
import { attentionKind } from './agentstate.js';

// The cards of list that are finished and unread now (attentionKind
// 'unread': not waiting, asking, failed, stuck or working). A card the page
// has a live copy of is judged by that copy.
export function unseenOf(list, live, now = Date.now()) {
  return (list || []).filter((a) => a?.run && attentionKind(live(a.run, a) || a, now) === 'unread');
}

export const seenText = (n, failed = 0) => (n ? `已标记 ${n} 个` : '没有做完未看的 Agent') + (failed ? `，${failed} 个没标上` : '');

// markAllSeen marks the finished-unread cards of list one by one, each
// checked again just before its own request: one that started waiting
// since the list was drawn is left alone. A failed request leaves its card
// unread. The toast carries 「撤销」, which puts the marks back in the page
// only (loomd keeps them seen): kept remembers each restored turn so the
// next read of the cards does not drop the mark again (keepUnread). The card
// is passed to live/seen/kept too: a card may belong to another host, and its
// read, write and undo entry must use that host.
export async function markAllSeen(list, { live, seen, emit, say, kept = new Map(), now = () => Date.now() }) {
  const marked = [];
  let failed = 0;
  for (const a of list || []) {
    const cur = live(a.run, a) || a;
    if (attentionKind(cur, now()) !== 'unread') continue;
    const at = cur.stateStartedAt;
    try { await seen(a.run, a); } catch { failed++; continue; }
    for (const c of new Set([cur, a])) if (c.state === 'done' && c.stateStartedAt === at) c.unread = false;
    marked.push([a, cur, at]);
  }
  emit();
  const undo = () => {
    for (const [a, cur, at] of marked) {
      if (cur.state !== 'done' || cur.stateStartedAt !== at) continue;
      for (const c of new Set([cur, a])) if (c.state === 'done' && c.stateStartedAt === at) c.unread = true;
      kept.set(a.run, at, a);
    }
    emit();
  };
  say(seenText(marked.length, failed), failed ? 'warn' : '', marked.length ? { action: { label: '撤销', run: undo } } : undefined);
  return marked.length;
}

// keepUnread applies the page's restored marks to freshly read cards: a card
// still at the restored turn (same finish time, still done) is unread again;
// any other card drops its entry. The Agent's own 「已看」 (focusing it)
// deletes the entry first.
export function keepUnread(kept, list) {
  for (const a of list || []) {
    if (!kept.has(a?.run)) continue;
    if (a.state === 'done' && a.stateStartedAt === kept.get(a.run)) a.unread = true;
    else kept.delete(a.run);
  }
  return list;
}
