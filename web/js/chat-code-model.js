// Pure, Node-testable helpers for ChatUI code blocks, unified diffs, Mermaid
// SVG sanitization, and Markdown table alignment / summary-row detection.
import { numericColumns } from './table-model.js';

const DIFF_LANGS = new Set(['diff', 'patch', 'udiff', 'git-diff']);

export function isDiffLanguage(lang) {
  return DIFF_LANGS.has(String(lang || '').trim().toLowerCase());
}

export function isMermaidLanguage(lang) {
  return String(lang || '').trim().toLowerCase() === 'mermaid';
}

// Classifies each line of a unified diff / patch block:
//   'meta' -> diff --git, index, --- a/..., +++ b/..., similarity, rename
//   'hunk' -> @@ -l,s +l,s @@
//   'add'  -> +... (excluding +++ header)
//   'del'  -> -... (excluding --- header)
//   'ctx'  -> unchanged context line
export function parseDiffLines(text) {
  const lines = String(text ?? '').split('\n');
  return lines.map((line) => {
    if (/^(?:diff --git\b|index [0-9a-f]+\.\.[0-9a-f]+|---\s|\+\+\+\s|new file mode\b|deleted file mode\b|similarity index\b|rename (?:from|to)\b)/i.test(line)) {
      return { kind: 'meta', text: line };
    }
    if (/^@@\s+-\d+(?:,\d+)?\s+\+\d+(?:,\d+)?\s+@@/.test(line)) {
      return { kind: 'hunk', text: line };
    }
    if (line.startsWith('+') && !line.startsWith('+++')) {
      return { kind: 'add', text: line };
    }
    if (line.startsWith('-') && !line.startsWith('---')) {
      return { kind: 'del', text: line };
    }
    return { kind: 'ctx', text: line };
  });
}

// Parses the GFM separator line (line 2 of table.source) into per-column
// explicit alignments: 'left' | 'center' | 'right' | '' (unspecified).
export function parseTableRuleAlignments(source) {
  const lines = String(source || '').split('\n');
  if (lines.length < 2) return [];
  let rule = lines[1].trim();
  if (rule.startsWith('|')) rule = rule.slice(1);
  if (rule.endsWith('|') && !rule.endsWith('\\|')) rule = rule.slice(0, -1);
  return rule.split('|').map((raw) => {
    const c = raw.trim();
    const left = c.startsWith(':');
    const right = c.endsWith(':');
    if (left && right) return 'center';
    if (right) return 'right';
    if (left) return 'left';
    return '';
  });
}

// Author's explicit GFM alignment wins; unspecified columns auto-right-align
// only when all non-placeholder data cells are unambiguous numbers/units.
export function resolveTableColumnAlignments(table) {
  if (!table?.head?.length) return [];
  const explicit = parseTableRuleAlignments(table.source);
  const numeric = numericColumns(table);
  return table.head.map((_, i) => {
    const exp = explicit[i] || '';
    if (exp) return exp;
    return numeric[i] ? 'right' : '';
  });
}

function cellHasContent(nodes) {
  if (!Array.isArray(nodes) || !nodes.length) return false;
  return nodes.some((n) => (n.children ? cellHasContent(n.children) : Boolean(String(n.text || '').trim())));
}

function cellIsAllStrong(nodes) {
  if (!Array.isArray(nodes) || !nodes.length) return false;
  let sawStrong = false;
  for (const n of nodes) {
    if (!n) continue;
    if (n.type === 'strong' && cellHasContent(n.children)) {
      sawStrong = true;
      continue;
    }
    if (n.type === 'text' && !String(n.text || '').trim()) continue;
    return false;
  }
  return sawStrong;
}

// Detects a bold summary footer row (when a table has >= 2 rows and every
// non-empty cell in the last row is wrapped in **bold**).
export function isBoldSummaryRow(rows, rowIndex) {
  if (!Array.isArray(rows) || rows.length < 2 || rowIndex !== rows.length - 1) return false;
  const row = rows[rowIndex];
  if (!Array.isArray(row) || !row.length) return false;
  let nonEmpty = 0;
  for (const cell of row) {
    if (!cellHasContent(cell)) continue;
    nonEmpty++;
    if (!cellIsAllStrong(cell)) return false;
  }
  return nonEmpty > 0;
}

// Defense-in-depth sanitizer over Mermaid's strict SVG output.
export function sanitizeMermaidSVG(rawSvg) {
  const src = String(rawSvg || '').trim();
  if (!src.startsWith('<svg')) return '';
  return src
    .replace(/<script[\s\S]*?<\/script>/gi, '')
    .replace(/\son[a-z]+\s*=\s*(?:"[^"]*"|'[^']*'|[^\s>]+)/gi, '')
    .replace(/(?:href|xlink:href)\s*=\s*(?:"\s*(?:javascript:|data:text\/html)[^"]*"|'\s*(?:javascript:|data:text\/html)[^']*')/gi, '');
}
