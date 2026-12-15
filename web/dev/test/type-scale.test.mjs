// OR-010: the page's type sizes are tokens (--fs-xs 10 / --fs-sm 11 / --fs-md 12 /
// --fs-lg 13 px, and --fs-xl 14 px for page and project titles). Every font
// size in web/css goes through one of them; the sidebar Agent row reads at
// 11 px, matching Orca's Agent disclosure list.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const CSS = path.join(path.dirname(fileURLToPath(import.meta.url)), '../../css');
const strip = (t) => t.replace(/\/\*[\s\S]*?\*\//g, '');
const files = fs.readdirSync(CSS).filter((f) => f.endsWith('.css'));
const app = strip(fs.readFileSync(path.join(CSS, 'app.css'), 'utf8'));
// Display numbers, not text levels: the usage panel's headline figure and
// the monitor's KPI values (U164).
const DISPLAY = new Set(['.us-big', '.hm-kpi-value', '.hm-kpi.unsupported .hm-kpi-value', '.rs-total b']);

test('type scale for chrome, standard titles, sessions and page headings', () => {
  const tokens = Object.fromEntries([...app.matchAll(/(--fs-[a-z]+):\s*([\d.]+px)/g)].map((m) => [m[1], m[2]]));
  assert.deepEqual(tokens, { '--fs-xs': '10px', '--fs-sm': '11px', '--fs-md': '12px', '--fs-lg': '13px', '--fs-xl': '14px', '--fs-reading': '15px', '--fs-brand': '19px', '--fs-title': '20px' });
});

// 14 px for page, dialog and project titles; the page body stays at 13 px.
const TITLES = ['.dialog header h2', '.asp-title', '.ctx-empty h3', '.no-project h3', '.ov-empty h3', '.bw-start h3', '.consult-form h2, .consult-record h2', '.t-row.project-row', '.team-detail-heading h2'];
// Chat transcript reading uses the same 14 px tier.
// Page/dialog body copy below retains the independent 13 px requirement.
const CHAT_READING = ['.agent-chat', '.chat-empty h3'];
test('--fs-xl is used by page/project titles and chat reading', () => {
  const users = [];
  for (const f of files) {
    for (const m of strip(fs.readFileSync(path.join(CSS, f), 'utf8')).matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
      if (/var\(--fs-xl\)/.test(m[2])) users.push(m[1].trim());
    }
  }
  assert.deepEqual(users.sort(), [...TITLES, ...CHAT_READING].sort());
  const rule = (sel) => [...app.matchAll(/([^{}]+)\{([^{}]*)\}/g)].find((m) => m[1].trim() === sel)?.[2] || '';
  assert.match(rule('html, body'), /var\(--fs-lg\)/, 'page body stays at 13 px');
  assert.match(rule('.dialog .body'), /var\(--fs-lg\)/, 'dialog body stays at 13 px');
});

test('no stylesheet sets a literal font size outside the tokens', () => {
  const bad = [];
  for (const f of files) {
    for (const m of strip(fs.readFileSync(path.join(CSS, f), 'utf8')).matchAll(/([^{}]+)\{([^{}]*)\}/g)) {
      const sel = m[1].trim();
      for (const d of m[2].matchAll(/(?:^|[;\s])(font-size|font):\s*([^;]+)/g)) {
        const sizePart = d[1] === 'font' ? d[2].split('/')[0] : d[2];
        if (/\d(?:\.\d+)?(px|rem|em|pt)\b/.test(sizePart) && !DISPLAY.has(sel)) bad.push(`${f} ${sel}: ${d[0].trim()}`);
      }
    }
  }
  assert.deepEqual(bad, []);
});

test('the sidebar uses compact disclosure typography and the topic follows row selection', () => {
  const rule = (sel) => [...app.matchAll(/([^{}]+)\{([^{}]*)\}/g)].find((m) => m[1].trim() === sel)?.[2] || '';
  assert.match(rule('.t-row.agent-row'), /font-size:\s*var\(--fs-sm\)/);
  assert.match(rule('.t-row.agent-row .agent-title-topic'), /color:\s*inherit/);
  assert.match(rule('.t-row.agent-row .agent-title-field'), /color:\s*var\(--muted-foreground\)/);
  assert.match(rule('.t-row.agent-row'), /min-height:\s*28px/, 'published 4438 agent rows keep a 28px minimum single line');
  assert.match(rule('.t-row.ws-row .nm'), /font-size:\s*var\(--fs-lg\)/);
});
