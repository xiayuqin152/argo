// Pure rules behind the 「更多标签」 searchable list (node --test covers them).
//
// The list itself reuses the same tab/pane data the strip renders
// (terminals.js builds TabEntry rows from tabState); this module only owns the
// query language: what a row matches and how matches are ranked. No DOM here.

// One row's searchable text, in match priority order:
//   1. title  — the tab label (pane label plus its same-title suffix)
//   2. tag    — the workspace/CLI suffix the strip shows
//   3. words  — status words the row already displays (等你回答/出错/未读 …)
// Matches in an earlier field always outrank matches in a later one.
export function rowHaystack(row) {
  return {
    title: String(row?.title || ''),
    tag: String(row?.tag || ''),
    words: String(row?.words || ''),
  };
}

// Case-insensitive substring matching with the match positions inside `text`
// (the renderer reuses util.highlight with them). Returns null on no hit.
// Whitespace in the query is ignored, matching fuzzy.js/palette conventions.
export function substringMatch(query, text) {
  const q = String(query || '').replace(/\s+/g, '').toLowerCase();
  if (!q) return { pos: [], score: 0 };
  const t = String(text || '').toLowerCase();
  const at = t.indexOf(q);
  if (at < 0) return null;
  const pos = [];
  for (let i = 0; i < q.length; i++) pos.push(at + i);
  // A word-start hit reads better than a mid-word hit; a contiguous run is
  // the only shape substring matching produces, so length is the main weight.
  const wordStart = at === 0 || '/._- ·，：'.includes(t[at - 1]);
  return { pos, score: q.length * 4 + (wordStart ? 2 : 0) - at * 0.01 };
}

// A query may carry several space-separated terms; every term must hit at
// least one field of the row (AND across terms, OR across fields). The first
// field each term hits decides that term's rank bucket.
//
// Returns { score, pos, via } where pos indexes the title for highlighting,
// or null when any term misses.
export function matchTabRow(query, row) {
  const terms = String(query || '').toLowerCase().split(/\s+/).filter(Boolean);
  if (!terms.length) return { score: 0, pos: [], via: '' };
  const { title, tag, words } = rowHaystack(row);
  const fields = [title, tag, words];
  const FIELD_WEIGHT = [100, 60, 30];
  let score = 0;
  let pos = [];
  let via = '';
  for (const term of terms) {
    let best = null;
    fields.forEach((text, i) => {
      const m = substringMatch(term, text);
      if (!m) return;
      const candidate = { field: i, score: FIELD_WEIGHT[i] + m.score, pos: m.pos };
      if (!best || candidate.score > best.score) best = candidate;
    });
    if (!best) return null;
    score += best.score;
    if (best.field === 0) pos = pos.concat(best.pos);
    else if (!via) via = ['标题', '工作区标记', '状态'][best.field];
  }
  return { score, pos: [...new Set(pos)].sort((a, b) => a - b), via };
}

// Apply a query to freshly read rows. With no query the strip's own order is
// kept (caller supplies it); matches keep that order among equal scores, so
// the active tab and nearby tabs stay where the user expects. Rows that no
// longer exist are simply absent: callers pass current state on every refresh.
export function filterTabRows(rows, query) {
  const q = String(query || '').trim();
  if (!q) return { items: rows.map((row, i) => ({ row, i, pos: [] })), total: rows.length };
  const hits = [];
  // Only these two leading tokens are type filters. Any other prefix remains
  // ordinary title/tag/status text; rows without an exact type are never guessed.
  const typeMatch = /^type:(agent|shell)(?:\s+|$)/.exec(q);
  const type = typeMatch?.[1] || '';
  const rest = type ? q.slice(typeMatch[0].length).trim() : q;
  rows.forEach((row, i) => {
    if (type && row.type !== type) return;
    const m = matchTabRow(rest, row);
    if (m) hits.push({ row, i, pos: m.pos, score: m.score, via: m.via });
  });
  hits.sort((a, b) => (b.score - a.score) || (a.i - b.i));
  return { items: hits, total: hits.length };
}
