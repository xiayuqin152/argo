// OR-008 color roles (css/app.css header): agent state colors (--agent-*) are
// used only by agent selectors; system state (link, broadcast, quota, checks)
// uses --status-*; every role token a stylesheet names is defined in :root, so
// no fallback literal (`var(--agent-waiting, #d19a00)`) paints a stray color.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const CSS = path.join(path.dirname(fileURLToPath(import.meta.url)), '..', '..', 'css');
const sheets = fs.readdirSync(CSS).filter((f) => f.endsWith('.css')).map((f) => [f, fs.readFileSync(path.join(CSS, f), 'utf8')]);
const app = sheets.find(([f]) => f === 'app.css')[1];
const root = app.slice(app.indexOf(':root {'), app.indexOf('}', app.indexOf(':root {')));

// [selector chain, declarations] for every block, @-rule preludes included.
function rules(css) {
  const out = [], stack = [];
  let buf = '';
  for (const ch of css.replace(/\/\*[\s\S]*?\*\//g, '')) {
    if (ch === '{') { stack.push(buf.trim()); buf = ''; }
    else if (ch === '}') { if (buf.trim()) out.push([stack.join(' '), buf.trim()]); stack.pop(); buf = ''; }
    else if (ch === ';' && stack.length && /^@(import|charset)/.test(buf.trim())) buf = '';
    else buf += ch;
  }
  return out;
}

// Selectors that draw an Agent's own state: the status glyph, needs-you badge,
// question card, overview cards, plan progress, stuck/busy markers, the
// Agent-driven browser/phone markers, digest/continue chips (managed and the
// unmanaged terminal's auto-continue line), unread tabs and
// the status bar's 「N 等你回答」 and the away summary's parts (FT5-01), plus
// the team member counts and task-state labels.
const AGENT = /agent|\.st\b|needs-you|\.ask\b|\.ov-|plan|\.pp-|\.dr-(busy|stuck|step)|\.bw-(busy|act|agentbar|flash)|bw-flash|\.phone-dot|\.dg-tag|\.continue-chip|\.terminal-continue|\.tab\.unread|\.tab \.bell|\.sb-item \.wait|\.sb-away-seg|\.team-(?:count|task-state|task-match)\b/;

// These two worker lanes show Agent waiting/running state; other lanes use system roles.
const TEAM_AGENT_LANES = new Set(['.team-lane[data-lane="waiting"]', '.team-lane[data-lane="running"]']);

test('--agent-* colors appear only in agent selectors', () => {
  const stray = [];
  for (const [f, css] of sheets) {
    for (const [sel, body] of rules(css)) {
      if (sel === ':root' || !/var\(--agent-/.test(body)) continue;
      if (!AGENT.test(sel) && !TEAM_AGENT_LANES.has(sel)) stray.push(`${f}: ${sel}`);
    }
  }
  assert.deepEqual(stray, []);
});

test('system status items use --status-*: link, broadcast, quota, unknown', () => {
  const decl = (sel) => {
    const hit = rules(app).filter(([s]) => s.split(',').map((x) => x.trim()).includes(sel));
    assert.ok(hit.length, 'missing rule ' + sel);
    return hit.map(([, b]) => b).join(';');
  };
  assert.match(decl('.conn-dot'), /var\(--status-ok\)/);
  assert.match(decl('.sb-item.retry .conn-dot'), /var\(--status-warn\)/);
  assert.match(decl('.sb-item.bcast'), /var\(--status-warn\)/);
  // OR-027: a host figure over its threshold is a system warning, not Agent amber.
  assert.match(decl('.sb-item.hostres .warn'), /color: var\(--status-warn\)/);
  assert.match(decl('.pane.bcast::before'), /var\(--status-warn\)/);
  assert.match(decl('.pane-usage.warn'), /var\(--status-warn\)/);
  assert.match(decl('.sb-item.unknown'), /color: var\(--status-unknown\)/);
  assert.match(decl('.sb-item.unknown .conn-dot'), /dashed var\(--status-unknown\)/);
  assert.match(decl('.pane-link-state[data-kind="unknown"]'), /var\(--status-unknown\)/);
});

test('every role token a stylesheet uses is defined in :root, without fallbacks', () => {
  const role = /^--(agent|status|data|unread|danger|destructive|link|brand)\b/;
  const missing = [];
  for (const [f, css] of sheets) {
    for (const m of css.matchAll(/var\((--[\w-]+)\s*(,[^)]*)?\)/g)) {
      if (!role.test(m[1])) continue;
      if (!new RegExp(`${m[1]}:`).test(root)) missing.push(`${f}: ${m[1]}`);
      else if (m[2]) missing.push(`${f}: ${m[1]} has a fallback ${m[2].trim()}`);
    }
  }
  assert.deepEqual(missing, []);
});

test('system and agent colors stay apart (status-warn is not the working amber)', () => {
  const tok = (n) => root.match(new RegExp(`--${n}:\\s*(#[0-9a-f]{6})`, 'i'))[1].toLowerCase();
  const lin = (c) => { c /= 255; return c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4; };
  const oklab = (hex) => {
    const [r, g, b] = [1, 3, 5].map((i) => lin(parseInt(hex.slice(i, i + 2), 16)));
    const l = Math.cbrt(0.4122214708 * r + 0.5363325363 * g + 0.0514459929 * b);
    const m = Math.cbrt(0.2119034982 * r + 0.6806995451 * g + 0.1073969566 * b);
    const s = Math.cbrt(0.0883024619 * r + 0.2817188376 * g + 0.6299787005 * b);
    return [0.2104542553 * l + 0.7936177850 * m - 0.0040720468 * s, 1.9779984951 * l - 2.4285922050 * m + 0.4505937099 * s, 0.0259040371 * l + 0.7827717662 * m - 0.8086757660 * s];
  };
  const dist = (a, b) => { const x = oklab(tok(a)), y = oklab(tok(b)); return Math.hypot(...x.map((v, i) => v - y[i])); };
  // The yardstick is the pair the agent palette already relies on: waiting
  // orange vs working amber. A system color must be at least that far from
  // the agent color of the same family.
  const apart = dist('agent-question', 'agent-working');
  for (const [s, a] of [['status-warn', 'agent-working'], ['status-warn', 'agent-question-text'], ['status-ok', 'agent-done'], ['status-unknown', 'agent-idle']]) {
    assert.ok(dist(s, a) >= apart, `--${s} vs --${a}: ${dist(s, a).toFixed(3)} < ${apart.toFixed(3)}`);
  }
  const [, a, b] = oklab(tok('status-unknown'));
  assert.ok(Math.hypot(a, b) < 0.01, 'unknown is neutral grey');
  assert.ok(!/(^|[^-])--unread\b/.test(app), 'no separate orange --unread token');
  assert.ok(!/rgb\(249 156 0/.test(app), 'no hard-coded unread orange');
});
