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
let commitLinks = () => null;
const LinkProbe = vm.runInNewContext('class LinkProbe {\n'
  + part('  urlAtEvent(ev) {', '  // FT69-03:')
  + part('  linkLine(y) {', '  // Path tokens of a line')
  + part('  pathLinks(toks, cells) {', '  // EX1-08: the links a click')
  + '}\nLinkProbe', {
  findUrls, findPathTokens, isHttpUrl, linkProviders: providers,
  terminalCommitLinks: (...args) => commitLinks(...args), leaveImage() {},
  resolveTermPath, isMac: false, app: { home: os.homedir() },
  pathRoutes: async (files) => files.map((file) => {
    requestedPaths.push(file?.path);
    return file && fs.existsSync(file.path) ? 'edit' : null;
  }),
  openPathMenu: (file) => pressedPaths.push(file.path),
});
const flush = () => new Promise(setImmediate);
const defer = () => {
  let resolve;
  const promise = new Promise((r) => { resolve = r; });
  return { promise, resolve };
};
const URI = 'https://example.invalid/scout';

async function fixture(text, { cols = 80, rows = 24, scrollback = 5000 } = {}) {
  const term = new Terminal({ cols, rows, scrollback, allowProposedApi: true });
  await new Promise((resolve) => term.write(text, resolve));
  const buf = term.buffer.active, stats = { rows: 0, cells: 0 };
  const active = {
    get length() { return buf.length; },
    get viewportY() { return buf.viewportY; },
    getLine(y) {
      stats.rows++;
      const line = buf.getLine(y);
      if (!line) return line;
      return { isWrapped: line.isWrapped, getCell(x) { stats.cells++; return line.getCell(x); } };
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
