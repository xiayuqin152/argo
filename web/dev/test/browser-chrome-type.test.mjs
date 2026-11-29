// U139 「浏览器字体太大」: the browser pane's own chrome (tabs, address bar, banners,
// buttons) is drawn at the app's compact pane-header scale and never above the
// terminal tab strip it sits next to. The page inside the pane is native and is
// checked on the Mac (docs: 真机清单); this audits the CSS the pane itself uses.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const css = (name) => fs.readFileSync(path.join(path.dirname(fileURLToPath(import.meta.url)), '../../css', name), 'utf8').replace(/\/\*[\s\S]*?\*\//g, '');
const rules = (text) => [...text.matchAll(/([^{}]+)\{([^{}]*)\}/g)].map((m) => ({ sel: m[1].trim(), body: m[2] }));
// OR-010: sizes are the four --fs-* tokens from app.css :root; resolve them.
const tokens = Object.fromEntries([...css('app.css').matchAll(/(--fs-[a-z]+):\s*([\d.]+)px/g)].map((m) => [m[1], Number(m[2])]));
const sizeOf = (body) => {
  const m = body.match(/(?:^|[;\s])font-size:\s*(?:([\d.]+)px|var\((--fs-[a-z]+)\))/) || body.match(/(?:^|[;\s])font:\s*(?:[\w-]+\s+)*(?:([\d.]+)px|var\((--fs-[a-z]+)\))/);
  return m ? (m[1] ? Number(m[1]) : tokens[m[2]] ?? null) : null;
};
const browser = rules(css('browser.css')).filter((r) => /\.bw-/.test(r.sel));
const sizes = browser.map((r) => ({ sel: r.sel, size: sizeOf(r.body) })).filter((r) => r.size !== null);
// The new-tab page is content in the pane, drawn like every other empty state.
const chrome = sizes.filter((r) => !/\.bw-start/.test(r.sel));
// The terminal tab strip's label size is the ceiling for the pane's chrome.
const tabSize = sizeOf(rules(css('app.css')).find((r) => r.sel === '.tab').body);

test('the reference sizes are what the audit assumes', () => {
  assert.equal(tabSize, 12);
  assert.ok(chrome.length >= 10, `browser.css declares ${chrome.length} chrome font sizes`);
});

test('no browser pane chrome text is larger than the terminal tab strip', () => {
  const tooBig = chrome.filter((r) => r.size > tabSize);
  assert.deepEqual(tooBig, [], `larger than ${tabSize}px: ${JSON.stringify(tooBig)}`);
});

test('the new-tab page heading is the app\'s empty-state heading size', () => {
  const empty = sizeOf(rules(css('app.css')).find((r) => r.sel === '.ctx-empty h3').body);
  assert.equal(sizes.find((r) => r.sel === '.bw-start h3').size, empty);
});

test('the monospace address bar is compact: smaller than the 12px labels beside it', () => {
  const addr = browser.find((r) => r.sel === '.bw-addr');
  assert.ok(addr, '.bw-addr rule');
  assert.ok(sizeOf(addr.body) <= 11.5, `address bar is ${sizeOf(addr.body)}px`);
});

test('the tab labels match the terminal tab strip, not exceed it', () => {
  const tab = browser.find((r) => r.sel === '.bw-tab');
  assert.equal(sizeOf(tab.body), tabSize);
});
