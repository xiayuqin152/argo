// The light appearance (css/theme-light.css) keeps the dark set's guarantees:
// the same text pairs clear WCAG AA (4.5:1), status glyphs and chart colors
// clear 3:1, and the color roles stay apart (OR-008). Also: the light set is
// complete, and the light set's prefers-contrast block raises what the dark
// one does.
import test from 'node:test';
import assert from 'node:assert/strict';
import { appCss, lightCss, darkRoot, lightRoot, reader, solid, mix, ratio } from './contrast-helpers.mjs';

const dark = reader(darkRoot);
const tok = reader(lightRoot, dark);

const surfaces = ['background', 'card', 'popover', 'worktree-sidebar', 'worktree-sidebar-accent', 'secondary', 'pane'];
const text = [];
for (const s of surfaces) for (const f of ['foreground', 'muted-foreground']) text.push([f, s]);
text.push(['primary-foreground', 'primary'], ['link', 'card'], ['link', 'background'], ['destructive', 'popover'],
  ...['status-ok', 'status-warn', 'status-bad', 'status-unknown'].flatMap((s) => ['card', 'popover', 'pane', 'worktree-sidebar'].map((b) => [s, b])),
  ['agent-question-text', 'popover'], ['muted-foreground', 'accent-half'], ['foreground', 'accent'],
  ['data-add', 'pane'], ['data-add', 'card'], ['data-del', 'pane'], ['data-del', 'card'], ['on-status-warn', 'status-warn']);
for (const [f, b] of text) {
  test(`light: --${f} on --${b} ≥ 4.5:1`, () => {
    const r = ratio(tok(f), tok(b));
    assert.ok(r >= 4.5, `${f} on ${b} = ${r.toFixed(2)}`);
  });
}
test('light: user message surface separates the bubble from page, text and code', () => {
  const user = tok('message-user-bg');
  assert.ok(ratio(tok('background'), user) >= 1.25, `page/user = ${ratio(tok('background'), user).toFixed(3)}`);
  assert.ok(ratio(tok('foreground'), user) >= 4.5, `foreground/user = ${ratio(tok('foreground'), user).toFixed(3)}`);
  assert.ok(ratio(tok('muted-foreground'), user) >= 4.5, `quote/user = ${ratio(tok('muted-foreground'), user).toFixed(3)}`);
  assert.notEqual(user, tok('secondary'));
});
test('light: chat Markdown emphasis tokens clear WCAG AA on chat-surface, user bubble, inline code and blockquote', () => {
  const surface = tok('pane');
  const user = tok('message-user-bg');
  const codeBg = tok('secondary');
  const userCodeBg = mix(tok('background'), 0.28, user);
  const codeHoverBg = mix(tok('chat-code-fg'), 0.10, tok('secondary'));
  const userCodeHoverBg = mix(tok('chat-code-fg'), 0.08, tok('card'));
  const copiedBg = mix(tok('agent-done'), 0.14, tok('card'));
  const quoteBg = mix(tok('chat-quote-border'), 0.06, tok('card'));
  for (const name of ['chat-strong', 'chat-code-fg', 'chat-quote-fg', 'chat-link']) {
    assert.ok(ratio(tok(name), surface) >= 4.5, `light --${name} on chat-surface = ${ratio(tok(name), surface).toFixed(2)}`);
    assert.ok(ratio(tok(name), user) >= 4.5, `light --${name} on message-user-bg = ${ratio(tok(name), user).toFixed(2)}`);
    assert.ok(ratio(tok(name), quoteBg) >= 4.5, `light --${name} on quoteBg = ${ratio(tok(name), quoteBg).toFixed(2)}`);
  }
  assert.ok(ratio(tok('chat-code-fg'), codeBg) >= 4.5, `light --chat-code-fg on codeBg = ${ratio(tok('chat-code-fg'), codeBg).toFixed(2)}`);
  assert.ok(ratio(tok('chat-code-fg'), userCodeBg) >= 4.5, `light --chat-code-fg on userCodeBg = ${ratio(tok('chat-code-fg'), userCodeBg).toFixed(2)}`);
  assert.ok(ratio(tok('chat-code-fg'), codeHoverBg) >= 4.5, `light --chat-code-fg on codeHoverBg = ${ratio(tok('chat-code-fg'), codeHoverBg).toFixed(2)}`);
  assert.ok(ratio(tok('chat-code-fg'), userCodeHoverBg) >= 4.5, `light --chat-code-fg on userCodeHoverBg = ${ratio(tok('chat-code-fg'), userCodeHoverBg).toFixed(2)}`);
  assert.ok(ratio(tok('agent-done'), copiedBg) >= 4.5, `light --agent-done on copiedBg = ${ratio(tok('agent-done'), copiedBg).toFixed(2)}`);
  assert.ok(ratio(tok('chat-link'), codeBg) >= 4.5, `light --chat-link on codeBg = ${ratio(tok('chat-link'), codeBg).toFixed(2)}`);
  assert.ok(ratio(tok('chat-link'), userCodeBg) >= 4.5, `light --chat-link on userCodeBg = ${ratio(tok('chat-link'), userCodeBg).toFixed(2)}`);
  assert.ok(ratio(tok('chat-quote-border'), surface) >= 3, `light --chat-quote-border on surface = ${ratio(tok('chat-quote-border'), surface).toFixed(2)}`);
  assert.ok(ratio(tok('chat-quote-border'), user) >= 3, `light --chat-quote-border on user = ${ratio(tok('chat-quote-border'), user).toFixed(2)}`);
  assert.ok(ratio(tok('chat-quote-border'), quoteBg) >= 3, `light --chat-quote-border on quoteBg = ${ratio(tok('chat-quote-border'), quoteBg).toFixed(2)}`);
});
// Some agent colors also color small text (stuck label, plan chips, error counts):
// 4.5:1 on the surfaces that text sits on. --agent-question has its own text token.
for (const f of ['agent-working', 'agent-done', 'agent-error']) {
  for (const b of ['card', 'popover', 'pane', 'worktree-sidebar']) {
    test(`light: --${f} on --${b} ≥ 4.5:1`, () => assert.ok(ratio(tok(f), tok(b)) >= 4.5, `${f} on ${b} = ${ratio(tok(f), tok(b)).toFixed(2)}`));
  }
}
// Glyphs and bars are not text: 3:1 (WCAG 1.4.11) on the surfaces they sit on.
for (const f of ['agent-working', 'agent-question', 'agent-done', 'agent-error']) {
  for (const b of ['card', 'pane', 'worktree-sidebar', 'worktree-sidebar-accent']) {
    test(`light: --${f} on --${b} ≥ 3:1`, () => assert.ok(ratio(tok(f), tok(b)) >= 3, `${f} on ${b} = ${ratio(tok(f), tok(b)).toFixed(2)}`));
  }
}
for (const f of ['data-series', 'data-1', 'data-2', 'data-3']) {
  for (const b of ['card', 'pane', 'background']) {
    test(`light: --${f} on --${b} ≥ 3:1`, () => assert.ok(ratio(tok(f), tok(b)) >= 3, `${f} on ${b} = ${ratio(tok(f), tok(b)).toFixed(2)}`));
  }
}
test('light: 「等你回答」 badge and the WOW-03/06 chips keep their text readable', () => {
  const sb = tok('worktree-sidebar');
  const rows = [sb, tok('worktree-sidebar-accent'), mix(tok('foreground'), 0.10, sb)];
  for (const under of rows) {
    const bg = mix(tok('agent-question'), 0.15, under);
    assert.ok(ratio(tok('agent-question-text'), bg) >= 4.5, `badge on ${bg}`);
  }
  const plain = [sb, mix(tok('accent'), 0.18, sb), mix(tok('foreground'), 0.10, sb)];
  const heads = [tok('background'), tok('pane'), tok('card')];
  for (const [t, wash] of [['agent-question-text', 'agent-question'], ['agent-error-text', 'agent-error']]) {
    for (const bg of plain) assert.ok(ratio(tok(t), bg) >= 4.5, `${t} on row ${bg}`);
    for (const under of heads) for (const pct of [0.15, 0.25]) {
      const bg = mix(tok(wash), pct, under);
      assert.ok(ratio(tok(t), bg) >= 4.5, `${t} chip on ${bg} = ${ratio(tok(t), bg).toFixed(2)}`);
    }
  }
});
test('light: muted text on the hover and selected rows', () => {
  const sb = tok('worktree-sidebar');
  const sel = mix(tok('foreground'), 0.10, sb);
  assert.ok(ratio(tok('sidebar-current-muted'), sel) >= 4.5);
  for (const bg of [mix(tok('secondary'), 0.40, sb), mix(tok('accent'), 0.18, sb), mix(tok('accent'), 0.5, tok('popover'))]) {
    assert.ok(ratio(tok('muted-foreground'), bg) >= 4.5, bg);
  }
  assert.equal(tok('accent-half'), mix(tok('accent'), 0.5, tok('popover')));
  assert.ok(ratio(tok('foreground'), solid(tok('border'), tok('card'))) >= 4.5);
  // R-05: the focus ring clears 3:1 on the hover/selected washes and the chrome.
  for (const bg of [tok('accent'), tok('card'), sel]) assert.ok(ratio(tok('ring'), bg) >= 3, `ring on ${bg}`);
});

test('light: the roles stay apart — status is not the agent color of its family, unknown is grey', () => {
  const lin = (c) => { c /= 255; return c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4; };
  const oklab = (hex) => {
    const [r, g, b] = [1, 3, 5].map((i) => lin(parseInt(hex.slice(i, i + 2), 16)));
    const l = Math.cbrt(0.4122214708 * r + 0.5363325363 * g + 0.0514459929 * b);
    const m = Math.cbrt(0.2119034982 * r + 0.6806995451 * g + 0.1073969566 * b);
    const s = Math.cbrt(0.0883024619 * r + 0.2817188376 * g + 0.6299787005 * b);
    return [0.2104542553 * l + 0.7936177850 * m - 0.0040720468 * s, 1.9779984951 * l - 2.4285922050 * m + 0.4505937099 * s, 0.0259040371 * l + 0.7827717662 * m - 0.8086757660 * s];
  };
  const dist = (a, b) => { const x = oklab(tok(a)), y = oklab(tok(b)); return Math.hypot(...x.map((v, i) => v - y[i])); };
  // The dark set measures against the waiting-vs-working pair (0.111). On light
  // surfaces text must be dark (4.5:1), which squeezes every hue family into a
  // narrower band, so the light yardstick is a fixed 0.08 OKLab distance (a
  // clearly visible difference; 0.02 is a just-noticeable one).
  const apart = 0.08;
  for (const [s, a] of [['status-warn', 'agent-working'], ['status-warn', 'agent-question-text'], ['status-ok', 'agent-done'], ['status-unknown', 'agent-idle']]) {
    assert.ok(dist(s, a) >= apart, `--${s} vs --${a}: ${dist(s, a).toFixed(3)} < ${apart.toFixed(3)}`);
  }
  const [, a, b] = oklab(tok('status-unknown'));
  assert.ok(Math.hypot(a, b) < 0.01, 'unknown is neutral grey');
  // Light is not all grey: every role has a color of its own.
  for (const name of ['agent-working', 'agent-question', 'agent-done', 'agent-error', 'status-ok', 'status-bad', 'data-series', 'data-1', 'data-2', 'data-3']) {
    const [, ca, cb] = oklab(tok(name));
    assert.ok(Math.hypot(ca, cb) > 0.08, `--${name} has a hue`);
  }
});

test('light: every literal color token of the dark set has a light value or is deliberately shared', () => {
  // Same in both appearances on purpose: they sit on the terminal canvas or
  // the VS Code frame, which follow their own scheme/theme, not Argo's look.
  const shared = new Set(['term-hint-bg', 'term-hint-fg', 'code-skel-bg', 'code-skel-rail', 'code-skel-line', 'code-skel-bar',
    'mark-prompt', 'mark-run', 'mark-ok', 'mark-fail', 'mark-sel', 'mark-run-wash', 'mark-fail-wash', 'data-series-unused']);
  const literal = /^\s*--([\w-]+):\s*(#[0-9a-f]{3,8}|rgba?\(|\d+px \d+px \d+px #|0 \d+px \d+px (#|rgb))/gim;
  const missing = [];
  for (const m of darkRoot.matchAll(literal)) {
    const name = m[1];
    if (shared.has(name) || new RegExp(`--${name}:`).test(lightRoot)) continue;
    missing.push(name);
  }
  assert.deepEqual(missing, []);
});

test('light: prefers-contrast: more raises the ring, idle dot, separators and secondary text', () => {
  const at = lightCss.indexOf('@media (prefers-contrast: more)');
  assert.ok(at > 0, 'missing @media (prefers-contrast: more)');
  const block = lightCss.slice(at, lightCss.indexOf('}', lightCss.indexOf(":root[data-theme='light']", at)));
  const hi = (name) => { const m = block.match(new RegExp(`--${name}:\\s*(#[0-9a-f]{6,8})`, 'i')); return m ? m[1] : tok(name); };
  for (const [f, b, min] of [['ring', 'accent', 3], ['ring', 'card', 3], ['agent-idle', 'accent', 3], ['agent-idle', 'card', 3],
    ['muted-foreground', 'accent', 4.5], ['foreground', 'accent', 7], ['muted-foreground', 'background', 7]]) {
    assert.ok(ratio(hi(f), hi(b)) >= min, `${f} on ${b} = ${ratio(hi(f), hi(b)).toFixed(2)} < ${min}`);
  }
  assert.ok(ratio(solid(hi('border'), hi('card')), hi('card')) >= 3, 'border on card');
  // The dark block's own values (white washes) would vanish on light surfaces.
  assert.ok(appCss.includes('@media (prefers-contrast: more)'));
});

test('source tokens remain legible on normal and highlighted lines in both themes', () => {
  for (const theme of [dark, tok]) {
    const canvas = theme('background');
    const current = mix(theme('foreground'), .04, canvas);
    for (const color of ['hl-kw', 'hl-str', 'hl-num', 'hl-com', 'hl-attr']) {
      for (const surface of [canvas, current]) {
        const r = ratio(theme(color), surface);
        assert.ok(r >= 4.5, `${color} on ${surface} = ${r.toFixed(2)}`);
      }
    }
  }
});
