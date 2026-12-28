// Pure rules of the 「本轮回答」 layer (FT2-01), apart from the DOM so node
// can test them.
import { whenText } from './time-text.js';
import { findPathTokens, resolveTermPath } from './linkage.js';
import { parseMarkdown, plainMarkdownExcerpt } from './markdown-model.js';
import { chatSourceFile } from './chat-source-links-model.js';

// Only Claude and Codex runs have the native transcript the answer is read from.
export const answerable = (card) => !!card?.run && (card.engine === 'claude' || card.engine === 'codex');

// pathSegments splits text into plain runs and local path candidates, the
// tokens the terminal's link provider would underline. abs is null when the
// path cannot be resolved without a cwd.
export function pathSegments(text, cwd, home) {
  const s = String(text || '');
  const out = [];
  let at = 0;
  for (const t of findPathTokens(s)) {
    if (t.start < at) continue;
    if (t.start > at) out.push({ text: s.slice(at, t.start) });
    out.push({ text: s.slice(t.start, t.end), abs: resolveTermPath(t.path, cwd, home), line: t.line, col: t.col });
    at = t.end;
  }
  if (at < s.length) out.push({ text: s.slice(at) });
  return out;
}

// processSummary is the one folded line for the turn before its answer.
export function processSummary(items) {
  const messages = (items || []).filter((it) => it.type === 'message').length;
  const steps = (items || []).reduce((n, it) => n + (it.type === 'steps' ? (it.steps || []).length : 0), 0);
  return ['过程', messages && `${messages} 条消息`, steps && `${steps} 个工具调用`].filter(Boolean).join(' · ');
}

// processNeedsImages reports whether a compact process response kept image
// entries without their embedded data. Expanding the process triggers one full
// query for exactly this turn; a full response (or an older server that ignored
// the compact parameter) already has the payloads and needs no second read.
export function processNeedsImages(view) {
  return (view?.process || []).some((it) => Array.isArray(it?.images) && it.images.some((img) => img && !img.data));
}

// extractAnswerPathCandidates collects unique resolved path candidates from
// Markdown prose, inline code, and relative links while skipping fenced code
// and math blocks so large code blocks never exhaust the probe budget.
export function extractAnswerPathCandidates(text, cwd, home) {
  const seen = new Set();
  const addAbs = (abs) => {
    if (abs && typeof abs === 'string') seen.add(abs);
  };
  const scanText = (raw) => {
    for (const seg of pathSegments(raw, cwd, home)) {
      if (seg.abs) addAbs(seg.abs);
    }
  };
  const walkInline = (nodes) => {
    for (const n of nodes || []) {
      if (!n) continue;
      if (n.type === 'text' || n.type === 'code') {
        scanText(n.text);
      } else if (n.type === 'link') {
        if (n.relative && typeof chatSourceFile === 'function') {
          const f = chatSourceFile(n.href, { hostID: '_', ws: '_', ctx: '_', cwd: cwd || '', home: home || '' }, true);
          if (f?.path) addAbs(f.path);
        }
      } else if (Array.isArray(n.children)) {
        walkInline(n.children);
      }
    }
  };
  const walkBlocks = (blocks) => {
    for (const b of blocks || []) {
      if (!b || b.type === 'code' || b.type === 'math' || b.type === 'rule') continue;
      if (b.type === 'quote' || b.type === 'callout') {
        walkBlocks(b.blocks);
      } else if (b.type === 'list') {
        for (const it of b.items || []) {
          if (Array.isArray(it)) walkInline(it);
          else if (it && Array.isArray(it.blocks)) walkBlocks(it.blocks);
        }
      } else if (b.type === 'table') {
        for (const c of b.head || []) walkInline(c);
        for (const r of b.rows || []) for (const c of r || []) walkInline(c);
      } else if (Array.isArray(b.inline)) {
        walkInline(b.inline);
      }
    }
  };
  walkBlocks(parseMarkdown(String(text || ''), { relativeLinks: true }));
  return [...seen];
}

// ---------- tables in the answer (FT41-01) ----------

// answerTables is every pipe table of an answer, in order, as the Markdown
// parser reads it ({head, rows, source}); a table in a code fence is code.
export function answerTables(text) {
  const out = [];
  const walk = (blocks) => {
    for (const b of blocks || []) {
      if (!b) continue;
      if (b.type === 'table') out.push(b);
      else if (b.type === 'quote' || b.type === 'callout') walk(b.blocks);
      else if (b.type === 'list') {
        for (const it of b.items || []) {
          if (!Array.isArray(it) && Array.isArray(it?.blocks)) walk(it.blocks);
        }
      }
    }
  };
  walk(parseMarkdown(text));
  return out;
}

// ---------- conclusions (FT93-01) ----------

const line = (s) => String(s || '').replace(/\s+/g, ' ').trim();

// conclusionsMarkdown is 「复制全部」: one list item per conclusion, the
// question on its first line and the answer below it, indented so a
// multi-line answer (its own lists and code included) stays in the item.
export function conclusionsMarkdown(items) {
  return (items || []).map((c) => {
    const answer = String(c.text || '').replace(/\r\n?/g, '\n').trim().split('\n')
      .map((l, i) => (i === 0 || !l ? l : '  ' + l)).join('\n');
    return `- 问：${line(c.question) || `第 ${c.turn} 轮`}\n  答：${answer}`;
  }).join('\n');
}

// conclusionPreview is a conclusion's answer as one plain line for its list
// row: Markdown marks dropped, the words kept.
export const conclusionPreview = (text) => (
  typeof plainMarkdownExcerpt === 'function'
    ? plainMarkdownExcerpt(text, Infinity)
    : line(String(text || '').replace(/^\s{0,3}(#{1,6}|>|[-*+]|\d+[.)])\s+/gm, '').replace(/[*_`|]+/g, ''))
);

// conclusionClock is a conclusion's time in the list: HH:MM today, with the
// date on other days.
export function conclusionClock(at, now = new Date()) {
  return whenText(at, now);
}

// ---------- stepping through turns (FT93-01) ----------

// turnCache wraps fetch(n) for the answer layer's 上一轮/下一轮. A fetch in
// flight is shared; a result for which latest(v) holds (the latest turn:
// still growing, and the only one that learns about new turns) and a failed
// fetch are not kept, so the next step reads them again.
export function turnCache(read, latest) {
  const kept = new Map();
  return (n) => {
    if (kept.has(n)) return kept.get(n);
    const p = read(n);
    kept.set(n, p);
    p.then((v) => { if (latest(v)) kept.delete(n); }, () => kept.delete(n));
    return p;
  };
}

// FT10-02: where a full-text hit of the session search is in one turn's
// layer: the turn's prompt, a message of its process (index into
// view.process) or the answer. The search snippet is the message's first hit
// with control characters as spaces and "…" at a cut end, so the message is
// the one holding the snippet (or, when the layer's copy is clipped, the
// hit's text); term is the hit, which is the first one in that message.
// null: no part of this turn holds it.
export function locateHit(view, match, { caseSensitive = false } = {}) {
  const chars = Array.from(String(match?.snippet || ''));
  const r = (match?.ranges || [])[0];
  if (!view || !r) return null;
  const term = chars.slice(r[0], r[1]).join('');
  if (!term.trim()) return null;
  const core = chars.join('').replace(/^…/, '').replace(/…$/, '');
  const user = match.role === 'user';
  const parts = [];
  if (user && view.prompt) parts.push({ where: 'prompt', index: -1, text: view.prompt.text });
  (view.process || []).forEach((it, index) => {
    if (it.type === 'message' && (it.role === 'user') === user) parts.push({ where: 'process', index, text: it.text });
  });
  if (!user) parts.push({ where: 'answer', index: -1, text: view.text });
  const plain = (s) => String(s || '').replace(/[\u0000-\u001f\u007f-\u009f]/g, ' ');
  const fold = (s) => (caseSensitive ? s : s.toLowerCase());
  const found = parts.find((p) => plain(p.text).includes(core)) || parts.find((p) => fold(plain(p.text)).includes(fold(term)));
  return found ? { where: found.where, index: found.index, term } : null;
}
