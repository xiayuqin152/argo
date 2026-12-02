// Real vendored xterm coverage for the shared terminal link buffer collector.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import vm from 'node:vm';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { findUrls, findPathTokens, resolveTermPath } from '../../js/linkage.js';
import { isHttpUrl } from '../../js/link-routing.js';

const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const part = (start, end) => {
  const a = source.indexOf(start), b = source.indexOf(end, a);
  assert.ok(a >= 0 && b > a, start);
  return source.slice(a, b);
};
const providers = [];
const requestedPaths = [], pressedPaths = [];
let pathRouteCalls = 0;
let commitLinks = () => null;
const LinkProbe = vm.runInNewContext('class LinkProbe {\n'
  + part('  urlAtEvent(ev) {', '  // FT69-03:')
  + part('  linkLine(y) {', '  // Path tokens of a line')
  + part('  pathLinks(toks, cells) {', '  // EX1-08: the links a click')
  + part('  // EX1-08: the links a click', '  dispose(')
  + '}\nLinkProbe', {
  findUrls, findPathTokens, isHttpUrl, linkProviders: providers,
  terminalCommitLinks: (...args) => commitLinks(...args), leaveImage() {},
  resolveTermPath, isMac: false, app: { home: os.homedir() },
  setTimeout, clearTimeout,
  pathRoutes: async (files) => {
    pathRouteCalls++;
    return files.map((file) => {
      requestedPaths.push(file?.path);
      return file && fs.existsSync(file.path) ? 'edit' : null;
    });
  },
  openPathMenu: (file) => pressedPaths.push(file.path),
});
const flush = () => new Promise(setImmediate);
const defer = () => {
  let resolve;
  const promise = new Promise((r) => { resolve = r; });
  return { promise, resolve };
};
const URI = 'https://example.invalid/scout';

async function fixture(text, { cols = 80, rows = 24, scrollback = 5000, realApi = false } = {}) {
  const term = new Terminal({ cols, rows, scrollback, allowProposedApi: true });
  await new Promise((resolve) => term.write(text, resolve));
  const buf = term.buffer.active, stats = { rows: 0, cells: 0 };
  const active = {
    get length() { return buf.length; },
    get viewportY() { return buf.viewportY; },
    ...(realApi ? { getNullCell: () => buf.getNullCell() } : {}),
    getLine(y) {
      stats.rows++;
      const line = buf.getLine(y);
      if (!line) return line;
      return realApi
        ? {
            isWrapped: line.isWrapped,
            getCell(x, cell) { stats.cells++; return line.getCell(x, cell); },
            translateToString: (...args) => line.translateToString(...args),
          }
        : { isWrapped: line.isWrapped, getCell(x) { stats.cells++; return line.getCell(x); } };
    },
  };
  const probe = new LinkProbe();
  probe.term = { cols: term.cols, rows: term.rows, _core: term._core, buffer: { active } };
  probe.host = { querySelector: () => ({ getBoundingClientRect: () => ({ left: 0, top: 0, width: cols * 10, height: rows * 10 }) }) };
  probe.info = { cwd: '/repo' };
  probe.ctx = 'fixture-context';
  probe.pathLinks = () => Promise.resolve([]);
  const target = buf.baseY + buf.cursorY;
  assert.ok(buf.getLine(target), 'fixture has a real final content row');
  return {
    term, buf, probe, stats, y: target + 1, vrow: target - buf.viewportY,
    click(col = 1, row = target) {
      return probe.urlAtEvent({ clientX: col * 10 + 5, clientY: (row - buf.viewportY) * 10 + 5 });
    },
    dispose: () => term.dispose(),
  };
}

const wrapped = (padding, scrollback = 5000) => fixture('x'.repeat(padding * 80) + ' ' + URI, { scrollback });
const provideRawUrl = () => providers.push(({ text }) => {
  const token = findUrls(text)[0];
  return token ? [{ text: 'provider-edge', start: token.start, end: token.rawEnd }] : [];
});

test('link controls: 2/22 wrapped rows and 23 ordinary physical rows keep full HTTP URLs', async () => {
  for (const [padding, soft] of [[2, true], [21, true], [22, false]]) {
    const p = soft ? await wrapped(padding)
      : await fixture(('x'.repeat(80) + '\r\n').repeat(padding) + URI);
    try {
      assert.ok(p.probe.lineLinks(p.y).now.some((link) => link.text === URI));
      assert.equal(p.click(soft ? 1 : 0), URI);
    } finally { p.dispose(); }
  }
});

test('long wrapped hover: a complete URL in physical row 23 is linkable', async () => {
  const p = await wrapped(22);
  try {
    assert.ok(p.buf.getLine(p.y - 1).translateToString(true).includes(URI));
    assert.ok(p.probe.lineLinks(p.y).now.some((link) => link.text === URI));
  } finally { p.dispose(); }
});

test('long wrapped click: a complete URL in physical row 23 resolves its destination', async () => {
  const p = await wrapped(22);
  try { assert.equal(p.click(), URI); }
  finally { p.dispose(); }
});

test('HTTP tokens and UTF-16 offsets stay intact across a soft wrap after CJK and an astral character', async () => {
  const cols = 40, lead = '中文😀';
  const prefix = lead + 'x'.repeat(cols - 5 - 12) + ' ';
  const p = await fixture(prefix + URI, { cols });
  try {
    assert.equal(p.y, 2);
    for (const y of [1, 2]) {
      const link = p.probe.lineLinks(y).now.find((item) => item.text === URI);
      assert.ok(link, `URL touches physical row ${y}`);
      assert.deepEqual({ ...link.range.start }, { x: cols - 10, y: 1 });
      assert.deepEqual({ ...link.range.end }, { x: URI.length - 11, y: 2 });
    }
    assert.equal(p.click(0), URI);
  } finally { p.dispose(); }
});

test('edge integrity: a URL cut at one trimmed punctuation character is not activated', async () => {
  const cols = 16, head = 'https://example.invalid/';
  const prefix = 'x'.repeat(39 * cols - 1) + ' ';
  const atEdge = head + 'a'.repeat(23 * cols - head.length - 1) + '.';
  const p = await fixture(prefix + atEdge + 'b'.repeat(60 * cols), { cols });
  try {
    assert.ok(p.buf.getLine(39).translateToString(true).includes('https://'));
    assert.equal(p.buf.getLine(61).translateToString(true).endsWith('.'), true);
    assert.equal(p.probe.lineLinks(40).now.some((link) => link.text.startsWith('https://')), false);
    p.term.scrollToLine(39);
    assert.equal(p.click(1, 39), null);
  } finally { p.dispose(); }
});

test('edge integrity: a whole boundary row of trimmed punctuation does not activate a URL prefix', async () => {
  const cols = 16, row = 39, head = 'https://example.invalid/';
  const core = head + 'a'.repeat(22 * cols - head.length);
  const full = core + '.'.repeat(cols) + 'b'.repeat(3 * cols);
  assert.equal(findUrls(full)[0].url, full);
  provideRawUrl();
  const p = await fixture('x'.repeat(row * cols - 1) + ' ' + full, { cols });
  try {
    assert.equal(p.buf.getLine(row + 22).translateToString(true), '.'.repeat(cols));
    assert.equal(p.buf.getLine(row + 23).isWrapped, true);
    const context = p.probe.linkLine(row + 1), token = findUrls(context.str)[0];
    assert.equal(token.url, core);
    assert.equal(token.rawEnd, context.str.length);
    const links = p.probe.lineLinks(row + 1).now;
    assert.equal(links.length, 0, 'HTTP and provider must reject the same truncated raw match');
    p.term.scrollToLine(row);
    assert.equal(p.click(1, row), null);
  } finally { providers.length = 0; p.dispose(); }
});

test('edge integrity: a complete URL and provider ending before whitespace in the last context row stay usable', async () => {
  const cols = 16, row = 39, head = 'https://example.invalid/';
  const full = head + 'a'.repeat(22 * cols + 5 - head.length);
  provideRawUrl();
  const p = await fixture('x'.repeat(row * cols - 1) + ' ' + full + ' ' + 'x'.repeat(3 * cols), { cols });
  try {
    const context = p.probe.linkLine(row + 1), token = findUrls(context.str)[0];
    assert.equal(token.url, full);
    assert.equal(context.str[token.rawEnd], ' ');
    const links = p.probe.lineLinks(row + 1).now;
    assert.ok(links.some((link) => link.text === full));
    assert.ok(links.some((link) => link.text === 'provider-edge'));
    p.term.scrollToLine(row);
    assert.equal(p.click(1, row), full);
  } finally { providers.length = 0; p.dispose(); }
});

test('edge integrity: a complete URL and provider starting after whitespace in the first context row stay usable', async () => {
  const cols = 16, row = 45, head = 'https://example.invalid/';
  const full = head + 'a'.repeat(22 * cols - head.length);
  provideRawUrl();
  const p = await fixture('x'.repeat((row - 22) * cols + 4) + ' ' + full + ' ' + 'x'.repeat(25 * cols), { cols });
  try {
    const context = p.probe.linkLine(row + 1), token = findUrls(context.str)[0];
    assert.equal(token.url, full);
    assert.equal(context.str[token.start - 1], ' ');
    const links = p.probe.lineLinks(row + 1).now;
    assert.ok(links.some((link) => link.text === full));
    assert.ok(links.some((link) => link.text === 'provider-edge'));
    p.term.scrollToLine(row);
    assert.equal(p.click(1, row), full);
  } finally { providers.length = 0; p.dispose(); }
});

for (const edge of ['clipped suffix', 'right delimiter', 'left delimiter']) {
  test(`real path boundary: ${edge} uses the actual tokenizer and existing-file route`, async () => {
    const cols = 16, row = edge === 'left delimiter' ? 45 : 39;
    const lead = 'd/' + 'a'.repeat(170) + '/';
    const core = lead + 'b'.repeat(22 * cols + (edge === 'right delimiter' ? 5 : 0) - lead.length - 3) + '.js';
    const full = edge === 'clipped suffix' ? core + '.'.repeat(cols) + 'b'.repeat(3 * cols) : core;
    const prefix = edge === 'left delimiter' ? 'x'.repeat((row - 22) * cols + 4) + ' ' : 'x'.repeat(row * cols - 1) + ' ';
    const suffix = edge === 'clipped suffix' ? '' : ' ' + 'x'.repeat(25 * cols);
    const root = fs.mkdtempSync(path.join(os.homedir(), 'real-path-boundary-'));
    let p;
    try {
      const existing = path.join(root, core);
      fs.mkdirSync(path.dirname(existing), { recursive: true });
      fs.writeFileSync(existing, 'private path fixture\n');
      assert.equal(fs.existsSync(existing), true);
      if (full !== core) assert.equal(fs.existsSync(path.join(root, full)), false);
      p = await fixture(prefix + full + suffix, { cols });
      Object.assign(p.probe, { info: { cwd: root }, hostID: 'fixture', ws: 'fixture', id: 'fixture' });
      delete p.probe.pathLinks; // Exercise the production method, not the default no-path seam.
      const context = p.probe.linkLine(row + 1);
      const token = findPathTokens(context.str).find((t) => t.path === core);
      assert.ok(token, 'the real producer recognizes the visible path');
      if (edge === 'clipped suffix') {
        assert.equal(p.buf.getLine(row + 22).translateToString(true), '.'.repeat(cols));
        assert.equal(p.buf.getLine(row + 23).isWrapped, true);
        assert.equal(context.str.slice(token.end), '.'.repeat(cols));
      } else {
        assert.equal(context.str[edge === 'right delimiter' ? token.end : token.start - 1], ' ');
      }
      const beforeRequests = requestedPaths.length, beforePresses = pressedPaths.length;
      const { now, all } = p.probe.lineLinks(row + 1), links = all ? await all : now;
      const link = links.find((l) => l.text === core);
      link?.press({});
      const complete = edge !== 'clipped suffix';
      assert.equal(links.length, complete ? 1 : 0, 'a clipped path must not activate its existing prefix file');
      assert.equal(context.onRow(token), complete);
      assert.deepEqual(requestedPaths.slice(beforeRequests), complete ? [existing] : []);
      assert.deepEqual(pressedPaths.slice(beforePresses), complete ? [existing] : []);
      if (complete) {
        const expectedStart = edge === 'left delimiter' ? { x: 6, y: row - 21 } : { x: 1, y: row + 1 };
        assert.deepEqual({ ...link.range.start }, expectedStart);
        assert.deepEqual({ ...link.range.end }, { x: 5, y: edge === 'left delimiter' ? row + 1 : row + 23 });
      }
    } finally {
      p?.dispose();
      fs.rmSync(root, { recursive: true, force: true });
    }
  });
}

test('OSC 8 clicks still use the hidden raw destination rather than the label', async () => {
  const raw = 'https://example.invalid/osc-destination';
  const p = await fixture(`\x1b]8;;${raw}\x07label\x1b]8;;\x07`);
  try { assert.equal(p.click(0), raw); }
  finally { p.dispose(); }
});

test('module providers keep cross-row ranges and UTF-16 cell mapping', async () => {
  const cols = 24, token = 'MODULE_TOKEN', lead = '中😀';
  const prefix = lead + 'x'.repeat(cols - 3 - 6) + ' ';
  providers.push(({ text }) => {
    const start = text.indexOf(token);
    return start < 0 ? [] : [{ text: token, start, end: start + token.length }];
  });
  const p = await fixture(prefix + token, { cols });
  try {
    const link = p.probe.lineLinks(p.y).now.find((item) => item.text === token);
    assert.ok(link);
    assert.deepEqual({ ...link.range.start }, { x: 20, y: 1 });
    assert.deepEqual({ ...link.range.end }, { x: token.length - 5, y: 2 });
  } finally { providers.length = 0; p.dispose(); }
});

test('path replies keep absolute coordinates and a superseded async reply is not delivered', async () => {
  const pending = [];
  const p = await fixture('看😀 src/a.js:12\r\nother');
  p.probe.pathLinks = (tokens, cells) => {
    const reply = defer();
    pending.push({ reply, links: tokens.map((token) => ({
      text: token.text, range: { start: cells[token.start], end: cells[token.end - 1] },
    })) });
    return reply.promise;
  };
  const oldReplies = [], otherReplies = [], freshReplies = [];
  try {
    p.probe.provideLinks(1, (links) => oldReplies.push(links));
    assert.equal(pending.length, 1);
    p.probe.provideLinks(2, (links) => otherReplies.push(links));
    pending[0].reply.resolve(pending[0].links);
    await flush();
    assert.equal(oldReplies.length, 1, 'only the old synchronous reply was delivered');
    assert.equal(otherReplies.length, 1);

    p.probe.provideLinks(1, (links) => freshReplies.push(links));
    assert.equal(pending.length, 2);
    pending[1].reply.resolve(pending[1].links);
    await flush();
    assert.equal(freshReplies.length, 2);
    const link = freshReplies[1].find((item) => item.text === 'src/a.js:12');
    assert.ok(link);
    assert.deepEqual({ ...link.range.start }, { x: 5, y: 1 });
    assert.deepEqual({ ...link.range.end }, { x: 15, y: 1 });
  } finally { p.dispose(); }
});

test('wrapped-link work is bounded per query and independent of configured scrollback N', async () => {
  const samples = [];
  for (const scrollback of [5000, 10000, 20000]) {
    const p = await wrapped(scrollback, scrollback);
    const measure = (fn) => {
      p.stats.rows = p.stats.cells = 0;
      for (let n = 0; n < 12; n++) fn();
      return { rows: p.stats.rows / 12, cells: p.stats.cells / 12 };
    };
    try {
      const hover = measure(() => p.probe.lineLinks(p.y));
      const click = measure(() => p.click());
      samples.push({ scrollback, hover, click });
      assert.ok(hover.rows <= 47 && click.rows <= 48, JSON.stringify(samples.at(-1)));
      assert.ok(hover.cells <= 45 * 80 && click.cells <= 45 * 80 + 80, JSON.stringify(samples.at(-1)));
    } finally { p.dispose(); }
  }
  for (const path of ['hover.rows', 'hover.cells', 'click.rows', 'click.cells']) {
    const [kind, key] = path.split('.');
    assert.equal(new Set(samples.map((sample) => sample[kind][key])).size, 1, JSON.stringify(samples));
  }
  console.log('wrapped-link work samples: ' + JSON.stringify(samples));
});

test('oscLinks with reused getNullCell has no stale urlId bleed across cells or rows', async () => {
  const raw = 'https://example.invalid/osc-no-bleed';
  const p = await fixture(`\x1b]8;;${raw}\x07click\x1b]8;;\x07 plain tail\r\nsecond plain row`, { realApi: true });
  try {
    const links = p.probe.oscLinks({ top: 1, bottom: 2 });
    assert.equal(links.length, 1);
    assert.equal(links[0].text, raw);
    assert.deepEqual({ ...links[0].range.start }, { x: 1, y: 1 });
    assert.deepEqual({ ...links[0].range.end }, { x: 5, y: 1 });
  } finally { p.dispose(); }
});

test('urlAtEvent fast path skips linkLine on unwrapped non-URL lines while preserving URLs and OSC 8 labels', async () => {
  const url = 'https://example.invalid/fastpath';
  const osc = 'https://example.invalid/osc-label';
  const p = await fixture(`plain shell output\r\ncheck ${url} ok\r\n\x1b]8;;${osc}\x07plain label\x1b]8;;\x07`, { realApi: true });
  let linkLineCalls = 0;
  const origLinkLine = p.probe.linkLine.bind(p.probe);
  p.probe.linkLine = (y) => { linkLineCalls++; return origLinkLine(y); };
  try {
    assert.equal(p.click(2, 0), null);
    assert.equal(linkLineCalls, 0, 'unwrapped non-URL line must return null without scanning cells');
    assert.equal(p.click(8, 1), url);
    assert.equal(linkLineCalls, 1, 'URL line resolves via linkLine');
    assert.equal(p.click(2, 2), osc);
    assert.equal(linkLineCalls, 1, 'OSC 8 link with non-URL label resolves before fast path');
  } finally { p.dispose(); }
});

test('visibleLinks deduplicates unclipped wrapped paragraphs, excludes out-of-viewport links, and preserves clipped boundaries', async () => {
  const root = fs.mkdtempSync(path.join(os.homedir(), 'visible-links-'));
  let p, clipped;
  try {
    const relPath = 'sub/file.js';
    const absPath = path.join(root, relPath);
    fs.mkdirSync(path.dirname(absPath), { recursive: true });
    fs.writeFileSync(absPath, 'export const ok = 1;\n');

    const uOff = 'https://example.invalid/offscreen';
    const uAbove = 'https://example.invalid/above';
    const uFirst = 'https://example.invalid/first';
    const uLast = 'https://example.invalid/last';
    // Build a 4-row unclipped wrapped paragraph starting above the viewport (row 0 has uAbove,
    // rows 1..3 are in the viewport with uFirst, relPath, and uLast), preceded by an off-screen row.
    const cols = 40;
    const padTo = (s, n) => s + ' '.repeat(Math.max(1, n - s.length));
    const para = padTo(uAbove, cols)
      + padTo(uFirst, cols)
      + padTo(`see ${relPath} here`, cols)
      + uLast;
    p = await fixture(`${uOff}\r\n${para}\r\nplain`, { cols, rows: 4, realApi: true });
    // Scroll so row 0 (uOff) and row 1 (uAbove) are above the viewport; viewport shows rows 2..5.
    p.term.scrollToLine(2);
    Object.assign(p.probe, { info: { cwd: root }, hostID: 'fixture', ws: 'fixture', id: 'fixture' });
    delete p.probe.pathLinks;

    const linkLineRows = [];
    const origLinkLine = p.probe.linkLine.bind(p.probe);
    p.probe.linkLine = (y) => { linkLineRows.push(y); return origLinkLine(y); };
    const routesBefore = pathRouteCalls;

    const res = await p.probe.visibleLinks(1500);
    const texts = res.links.map((l) => l.text);
    assert.ok(texts.includes(uFirst), 'visible link on first visible row of wrapped block');
    assert.ok(texts.includes(relPath), 'visible path on middle row of wrapped block');
    assert.ok(texts.includes(uLast), 'visible link on last row of wrapped block');
    assert.equal(texts.includes(uOff), false, 'link on separate row outside viewport is excluded');
    assert.equal(texts.includes(uAbove), false, 'link on off-viewport row of same wrapped block is excluded');
    // Viewport rows are [3, 4, 5, 6] (1-based): rows 3..5 belong to the unclipped wrapped block (1 linkLine call),
    // row 6 is "plain" (1 linkLine call) => 2 total linkLine calls, 1 pathRoutes call.
    assert.deepEqual(linkLineRows, [3, 6], 'wrapped block runs linkLine once instead of per physical row');
    assert.equal(pathRouteCalls - routesBefore, 1, 'pathRoutes runs once for the wrapped block');

    // Clipped (>23 rows) wrapped block: truncated URL crossing clipped seam must stay rejected.
    const cCols = 16, cRow = 39, head = 'https://example.invalid/';
    const core = head + 'a'.repeat(22 * cCols - head.length);
    const full = core + '.'.repeat(cCols) + 'b'.repeat(3 * cCols);
    clipped = await fixture('x'.repeat(cRow * cCols - 1) + ' ' + full, { cols: cCols, rows: 24, realApi: true });
    clipped.term.scrollToLine(cRow);
    const clippedRes = await clipped.probe.visibleLinks(1500);
    assert.equal(
      clippedRes.links.some((l) => l.text === core),
      false,
      'clipped (>23 rows) wrapped block must not emit truncated URL prefix',
    );
  } finally {
    p?.dispose();
    clipped?.dispose();
    fs.rmSync(root, { recursive: true, force: true });
  }
});

test('WTC-05: linkLine avoids per-cell walks on plain rows, preserves CJK/combining coords, and visibleLinks batches path + commit probes', async () => {
  const root = fs.mkdtempSync(path.join(os.homedir(), 'wtc05-links-'));
  let pPlain, pWide, pBatch;
  try {
    // 1. Plain wrapped paragraph hover with realApi does zero getCell calls when no link matches.
    const plain = 'plain output without any links '.repeat(12);
    pPlain = await fixture(plain, { cols: 40, rows: 12, realApi: true });
    pPlain.stats.cells = 0;
    const resPlain = pPlain.probe.lineLinks(1);
    assert.equal(resPlain.now.length, 0);
    assert.equal(resPlain.all, null);
    assert.equal(pPlain.stats.cells, 0, 'plain row hover must not walk individual cells');

    // 2. CJK + combining grapheme + emoji before URL produces exact 1-based cell range
    // matching the reference per-cell walk.
    const comb = '中é😀 ' + URI;
    pWide = await fixture(comb, { cols: 60, rows: 5, realApi: true });
    const wideLink = pWide.probe.lineLinks(1).now.find((l) => l.text === URI);
    assert.ok(wideLink);
    // Compute expected coordinates via reference cell walk on row 0.
    const refLine = pWide.buf.getLine(0);
    let refStr = '';
    const refCells = [];
    for (let x = 0; x < 60; x++) {
      const c = refLine.getCell(x);
      if (!c || c.getWidth() === 0) continue;
      const ch = c.getChars() || ' ';
      for (let k = 0; k < ch.length; k++) refCells.push({ x: x + 1, y: 1 });
      refStr += ch;
    }
    const idx = refStr.indexOf(URI);
    assert.deepEqual({ ...wideLink.range.start }, refCells[idx]);
    assert.deepEqual({ ...wideLink.range.end }, refCells[idx + URI.length - 1]);

    // 3. 20 unwrapped lines each with a file path and a commit sha fire <=1 pathRoutes and <=1 probeCommits.
    const { findCommitTokens } = await import('../../js/linkage.js');
    let batchPathCalls = 0, batchCommitCalls = 0;
    const BatchedProbe = vm.runInNewContext('class BatchedProbe {\n'
      + part('  urlAtEvent(ev) {', '  // FT69-03:')
      + part('  linkLine(y) {', '  // Path tokens of a line')
      + part('  pathLinks(toks, cells) {', '  // EX1-08: the links a click')
      + part('  // EX1-08: the links a click', '  dispose(')
      + '}\nBatchedProbe', {
      findUrls, findPathTokens, findCommitTokens, isHttpUrl, linkProviders: [],
      terminalCommitLinks: () => null, leaveImage() {}, resolveTermPath, isMac: false,
      app: { home: os.homedir() }, setTimeout, clearTimeout, MAX_COMMITS: 60,
      openCommitMenu() {}, commitHint: (c) => c.sha,
      pathRoutes: async (files) => {
        batchPathCalls++;
        return files.map((file) => (file && fs.existsSync(file.path) ? 'edit' : null));
      },
      probeCommits: async (_src, tokens) => {
        batchCommitCalls++;
        return new Map(tokens.map((tok) => [tok, { sha: tok + '00000000000000000000000000000000', title: 'commit ' + tok }]));
      },
      openPathMenu() {},
    });
    const lines = [];
    for (let i = 0; i < 20; i++) {
      const f = `src/f${i}.js`;
      const abs = path.join(root, f);
      fs.mkdirSync(path.dirname(abs), { recursive: true });
      fs.writeFileSync(abs, '// ok\n');
      const sha = (0xabcdef00 + i).toString(16);
      lines.push(`see ${f} at ${sha}`);
    }
    pBatch = await fixture(lines.join('\r\n'), { cols: 80, rows: 24, realApi: true });
    const bp = new BatchedProbe();
    bp.term = pBatch.probe.term;
    bp.host = pBatch.probe.host;
    bp.info = { cwd: root };
    bp.hostID = 'fixture'; bp.ws = 'fixture'; bp.id = 'fixture'; bp.ctx = 'fixture-context';
    const vis = await bp.visibleLinks(1500);
    assert.equal(batchPathCalls, 1, '20 lines must batch into 1 pathRoutes call');
    assert.equal(batchCommitCalls, 1, '20 lines must batch into 1 probeCommits call');
    assert.equal(vis.links.length, 40, 'all 20 paths and 20 commits resolved');
  } finally {
    pPlain?.dispose();
    pWide?.dispose();
    pBatch?.dispose();
    fs.rmSync(root, { recursive: true, force: true });
  }
});

test('linkLine keys _linkBlockCache on post-parse parsedVersion so in-place overwrites, buffer switches, and resets never serve stale links', async () => {
  const term = new Terminal({ cols: 60, rows: 10, scrollback: 100, allowProposedApi: true });
  try {
    await new Promise((resolve) => term.write('plain placeholder before link', resolve));
    const probe = new LinkProbe();
    probe.term = term;
    probe.host = { querySelector: () => ({ getBoundingClientRect: () => ({ left: 0, top: 0, width: 600, height: 100 }) }) };
    probe.info = { cwd: '/repo' };
    probe.ctx = 'fixture-context';
    probe.pathLinks = () => Promise.resolve([]);
    probe.parsedVersion = 0;

    // Mirror terminals.js wiring: parsedVersion advances and _linkBlockCache clears on parse and buffer change.
    term.onWriteParsed(() => {
      probe.parsedVersion = (probe.parsedVersion || 0) + 1;
      probe._linkBlockCache = null;
    });
    term.buffer.onBufferChange(() => {
      probe.parsedVersion = (probe.parsedVersion || 0) + 1;
      probe._linkBlockCache = null;
    });

    // Simulate TerminalPane.write() incrementing enqueue-time writeVersion BEFORE xterm parses the chunk.
    probe.writeVersion = 1;
    const lenBefore = term.buffer.active.length;
    const baseYBefore = term.buffer.active.baseY;

    // Hover/collect runs BEFORE xterm finishes parsing the queued chunk: caches pre-parse text.
    const preParse = probe.lineLinks(1);
    assert.equal(preParse.now.length, 0);
    assert.ok(probe._linkBlockCache, 'cache populated with pre-parse state');
    assert.equal(probe._linkBlockCache.parsedVersion, 0);

    // Xterm parses an in-place overwrite (\r) on row 1 without changing buf.length, baseY, or writeVersion.
    const updatedUrl = 'https://example.invalid/post-parse-link';
    await new Promise((resolve) => term.write('\r' + updatedUrl, resolve));
    assert.equal(term.buffer.active.length, lenBefore, 'in-place overwrite keeps buf.length unchanged');
    assert.equal(term.buffer.active.baseY, baseYBefore, 'in-place overwrite keeps buf.baseY unchanged');
    assert.equal(probe.writeVersion, 1, 'writeVersion remained at enqueue-time value');
    assert.ok(probe.parsedVersion > 0, 'onWriteParsed bumped parsedVersion');

    const postParse = probe.lineLinks(1);
    assert.equal(postParse.now.length, 1, 'post-parse hover sees new URL after in-place overwrite');
    assert.equal(postParse.now[0].text, updatedUrl);

    // Alternate screen switch clears/invalidates cache and parses alt buffer content cleanly.
    const altUrl = 'https://example.invalid/alt-screen';
    await new Promise((resolve) => term.write('\x1b[?1049h' + altUrl, resolve));
    const altLinks = probe.lineLinks(1);
    assert.equal(altLinks.now.length, 1);
    assert.equal(altLinks.now[0].text, altUrl);

    // Direct CAN + RIS reset (as in flow.reset()) invalidates cached links.
    await new Promise((resolve) => term.write(Uint8Array.of(0x18, 0x1b, 0x63), resolve));
    assert.equal(probe.lineLinks(1).now.length, 0, 'CAN + RIS reset clears stale links');

    // Verify terminals.js wires parsedVersion and clears _linkBlockCache in all lifecycle hooks.
    const makeTermSrc = part('    term.onWriteParsed(', '    this.released = false;');
    assert.match(makeTermSrc, /term\.onWriteParsed\([\s\S]*?this\.parsedVersion[\s\S]*?this\._linkBlockCache = null/);
    assert.match(makeTermSrc, /term\.buffer\.onBufferChange\([\s\S]*?this\._linkBlockCache = null/);
    assert.match(makeTermSrc, /0x18, 0x1b, 0x63[\s\S]*?this\._linkBlockCache = null/);
    const releaseSrc = part('  release() {', '  revive() {');
    assert.match(releaseSrc, /this\._linkBlockCache = null/);
    const disposeSrc = part('  dispose({ closed = false } = {}) {', 'registerPaneType(');
    assert.match(disposeSrc, /this\._linkBlockCache = null/);
  } finally {
    term.dispose();
  }
});

