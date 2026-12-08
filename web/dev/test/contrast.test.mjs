// WCAG AA contrast (4.5:1 for text) of the text color tokens on the surfaces
// they sit on. Reads the values from css/app.css (first :root block).
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { appCss as css, darkRoot as root, reader, solid, mix, ratio } from './contrast-helpers.mjs';

const tok = reader(root);
const surfaces = ['background', 'card', 'popover', 'worktree-sidebar', 'worktree-sidebar-accent', 'secondary', 'pane', 'editor-surface'];
const pairs = [];
for (const s of surfaces) for (const f of ['foreground', 'muted-foreground']) pairs.push([f, s]);
pairs.push(['primary-foreground', 'primary'], ['link', 'card'], ['link', 'background'], ['destructive', 'popover'],
  ...['status-ok', 'status-warn', 'status-bad', 'status-unknown'].flatMap((s) => [[s, 'card'], [s, 'popover'], [s, 'pane']]),
  ['agent-question-text', 'popover'], ['muted-foreground', 'accent-half'], ['foreground', 'accent']);
for (const [f, b] of pairs) {
  test(`--${f} on --${b} ≥ 4.5:1`, () => {
    const r = ratio(tok(f), tok(b));
    assert.ok(r >= 4.5, `${f} on ${b} = ${r.toFixed(2)}`);
  });
}
test('user message surface separates the dark bubble from page, text and code', () => {
  const user = tok('message-user-bg');
  assert.ok(ratio(tok('background'), user) >= 1.25, `page/user = ${ratio(tok('background'), user).toFixed(3)}`);
  assert.ok(ratio(tok('foreground'), user) >= 4.5, `foreground/user = ${ratio(tok('foreground'), user).toFixed(3)}`);
  assert.ok(ratio(tok('muted-foreground'), user) >= 4.5, `quote/user = ${ratio(tok('muted-foreground'), user).toFixed(3)}`);
  assert.notEqual(user, tok('secondary'));
  assert.match(css, /\.sv-msg\[data-role="user"\] \{ background: var\(--message-user-bg\); \}/);
  assert.match(css, /\.sv-text code \{[^}]*background: var\(--secondary\)/);
  const chat = fs.readFileSync(new URL('../../css/agent-chat.css', import.meta.url), 'utf8');
  assert.match(chat, /\.chat-message\[data-role="user"\] \.chat-message-content \{[^}]*background: var\(--message-user-bg\)/);
  assert.match(chat, /\.chat-message \.sv-text pre \{[^}]*background: var\(--secondary\)/);
});
test('dark: chat Markdown emphasis tokens clear WCAG AA on chat-surface, user bubble, inline code and blockquote', () => {
  const surface = tok('background');
  const user = tok('message-user-bg');
  const codeBg = mix(tok('foreground'), 0.07, tok('secondary'));
  const userCodeBg = mix(surface, 0.28, user);
  const codeHoverBg = mix(tok('chat-code-fg'), 0.10, tok('secondary'));
  const userCodeHoverBg = mix(tok('chat-code-fg'), 0.08, tok('card'));
  const copiedBg = mix(tok('agent-done'), 0.14, tok('card'));
  const quoteBg = mix(tok('chat-quote-border'), 0.06, tok('card'));
  for (const name of ['chat-strong', 'chat-code-fg', 'chat-quote-fg', 'chat-link']) {
    assert.ok(ratio(tok(name), surface) >= 4.5, `--${name} on chat-surface = ${ratio(tok(name), surface).toFixed(2)}`);
    assert.ok(ratio(tok(name), user) >= 4.5, `--${name} on message-user-bg = ${ratio(tok(name), user).toFixed(2)}`);
    assert.ok(ratio(tok(name), quoteBg) >= 4.5, `--${name} on quoteBg = ${ratio(tok(name), quoteBg).toFixed(2)}`);
  }
  assert.ok(ratio(tok('chat-code-fg'), codeBg) >= 4.5, `--chat-code-fg on codeBg = ${ratio(tok('chat-code-fg'), codeBg).toFixed(2)}`);
  assert.ok(ratio(tok('chat-code-fg'), userCodeBg) >= 4.5, `--chat-code-fg on userCodeBg = ${ratio(tok('chat-code-fg'), userCodeBg).toFixed(2)}`);
  assert.ok(ratio(tok('chat-code-fg'), codeHoverBg) >= 4.5, `--chat-code-fg on codeHoverBg = ${ratio(tok('chat-code-fg'), codeHoverBg).toFixed(2)}`);
  assert.ok(ratio(tok('chat-code-fg'), userCodeHoverBg) >= 4.5, `--chat-code-fg on userCodeHoverBg = ${ratio(tok('chat-code-fg'), userCodeHoverBg).toFixed(2)}`);
  assert.ok(ratio(tok('agent-done'), copiedBg) >= 4.5, `--agent-done on copiedBg = ${ratio(tok('agent-done'), copiedBg).toFixed(2)}`);
  assert.ok(ratio(tok('chat-link'), codeBg) >= 4.5, `--chat-link on codeBg = ${ratio(tok('chat-link'), codeBg).toFixed(2)}`);
  assert.ok(ratio(tok('chat-link'), userCodeBg) >= 4.5, `--chat-link on userCodeBg = ${ratio(tok('chat-link'), userCodeBg).toFixed(2)}`);
  assert.ok(ratio(tok('chat-quote-border'), surface) >= 3, `--chat-quote-border on surface = ${ratio(tok('chat-quote-border'), surface).toFixed(2)}`);
  assert.ok(ratio(tok('chat-quote-border'), user) >= 3, `--chat-quote-border on user = ${ratio(tok('chat-quote-border'), user).toFixed(2)}`);
  assert.ok(ratio(tok('chat-quote-border'), quoteBg) >= 3, `--chat-quote-border on quoteBg = ${ratio(tok('chat-quote-border'), quoteBg).toFixed(2)}`);
});
test('「等你回答」 badge text on its orange 15% wash (sidebar and selected row)', () => {
  for (const under of [tok('worktree-sidebar'), tok('worktree-sidebar-accent'), mix(tok('foreground'), 0.10, tok('worktree-sidebar'))]) {
    const bg = mix(tok('agent-question'), 0.15, under);
    const r = ratio(tok('agent-question-text'), bg);
    assert.ok(r >= 4.5, `badge on ${bg} = ${r.toFixed(2)}`);
  }
});
test('WOW-03/06 question and error text on sidebar rows and the pane-head chip', () => {
  const sb = tok('worktree-sidebar');
  const rows = [sb, mix(tok('accent'), 0.18, sb), mix(tok('foreground'), 0.10, sb)]; // plain, hover, selected
  const heads = [tok('background'), tok('pane'), tok('card')]; // single tab, split pane, chrome
  for (const [text, wash] of [['agent-question-text', 'agent-question'], ['agent-error-text', 'agent-error']]) {
    for (const bg of rows) assert.ok(ratio(tok(text), bg) >= 4.5, `${text} on row ${bg} = ${ratio(tok(text), bg).toFixed(2)}`);
    for (const under of heads) for (const pct of [0.15, 0.25]) {
      const bg = mix(tok(wash), pct, under);
      assert.ok(ratio(tok(text), bg) >= 4.5, `${text} chip on ${bg} = ${ratio(tok(text), bg).toFixed(2)}`);
    }
  }
});
test('Orca project folder glyph and empty-focus hint stay readable', () => {
  assert.match(css, /\.t-row\.project-row \.project-ico \{[^}]*color: var\(--muted-foreground\)/, 'project folder uses muted foreground');
  assert.ok(ratio(tok('muted-foreground'), tok('worktree-sidebar')) >= 4.5, 'project glyph on the sidebar');
  const hint = mix(tok('agent-question'), 0.10, tok('worktree-sidebar'));
  assert.ok(ratio(tok('agent-question-text'), hint) >= 4.5, 'empty-focus hint on its orange wash');
});
test('muted text on the hover/selected sidebar row', () => {
  const sel = mix(tok('foreground'), 0.10, tok('worktree-sidebar'));
  assert.ok(ratio(tok('sidebar-current-muted'), sel) >= 4.5, `sidebar-current-muted on ${sel} = ${ratio(tok('sidebar-current-muted'), sel).toFixed(2)}`);
  // New Orca-style hover surfaces: the card hover and the Agent row hover.
  assert.ok(ratio(tok('muted-foreground'), mix(tok('secondary'), 0.40, tok('worktree-sidebar'))) >= 4.5);
  assert.ok(ratio(tok('muted-foreground'), mix(tok('accent'), 0.18, tok('worktree-sidebar'))) >= 4.5);
  assert.ok(ratio(tok('muted-foreground'), mix(tok('accent'), 0.5, tok('popover'))) >= 4.5); // menu hover
  assert.equal(tok('accent-half'), mix(tok('accent'), 0.5, tok('popover')));
  assert.ok(ratio(tok('foreground'), solid(tok('border'), tok('card'))) >= 4.5);
});

// FT38-01: under 「增加对比度」 the focus ring, the idle dot and separators
// clear 3:1 (non-text, WCAG 1.4.11) on the hover/selected --accent wash and
// the --card chrome; text stays ≥ 7:1 on --accent; the ring is ≥ 3 px.
test('prefers-contrast: more raises the non-text and text tokens', () => {
  const at = css.indexOf('@media (prefers-contrast: more)');
  assert.ok(at > 0, 'missing @media (prefers-contrast: more)');
  const block = css.slice(at, css.indexOf('}', css.indexOf(':root {', at)));
  const hi = (name) => { const m = block.match(new RegExp(`--${name}:\\s*(#[0-9a-f]{6,8})`, 'i')); return m ? m[1] : tok(name); };
  const checks = [
    ['ring', 'accent', 3], ['ring', 'card', 3], ['agent-idle', 'accent', 3], ['agent-idle', 'card', 3],
    ['muted-foreground', 'accent', 4.5], ['foreground', 'accent', 7], ['muted-foreground', 'background', 7],
  ];
  for (const [f, b, min] of checks) assert.ok(ratio(hi(f), hi(b)) >= min, `${f} on ${b} = ${ratio(hi(f), hi(b)).toFixed(2)} < ${min}`);
  assert.ok(ratio(solid(hi('border'), hi('card')), hi('card')) >= 3, 'border on card');
  // R-05 (a11y_more) already lifted the default ring to ≥ 3:1; the block
  // still raises it further and widens it.
  assert.ok(ratio(hi('ring'), hi('accent')) >= ratio(tok('ring'), tok('accent')), 'the block never weakens the ring');
  assert.match(block, /--ring-w:\s*3px/);
  assert.match(root, /--ring-w:\s*2px/);
});
