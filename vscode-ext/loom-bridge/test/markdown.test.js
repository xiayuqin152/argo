'use strict';

const { test } = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs/promises');
const fsSync = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const vm = require('node:vm');
const { extendMarkdownIt, fileLink, codeSymbol, symbolMatches, invalidateFileStatCache } = require('../markdown-plugin');
const { serveDocument, renderPDF, activate: activatePDF, _resetMermaidCache } = require('../markdown-pdf');

test('markdown-it plugin counts actual fences, escapes source and preserves other renderers', () => {
  const md = { utils: { escapeHtml: (s) => s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;') }, renderer: {
    rules: { fence: (tokens, i) => `original:${tokens[i].info}`, code_inline: () => '' },
    render(tokens) { return tokens.map((_, i) => this.rules.fence(tokens, i, {}, {}, this)).join(''); },
  } };
  extendMarkdownIt(md); extendMarkdownIt(md);
  const tokens = [{ type: 'fence', info: 'mermaid', content: 'graph LR\nA[<script>bad()</script>]-->B', map: [3, 5] },
    { type: 'fence', info: 'js', content: '```mermaid' }, { type: 'fence', info: 'Mermaid title', content: 'sequenceDiagram', map: [7, 9] }];
  const result = md.renderer.render(tokens, {}, {});
  assert.equal((result.match(/发布到飞书/g) || []).length, 1);
  assert.match(result, /2 个 mermaid 块，发布到飞书后应有 2 个画板/);
  assert.match(result, /data-line="3"/); assert.match(result, /&lt;script&gt;/); assert.ok(!result.includes('<script>'));
  assert.match(result, /original:js/);
  assert.match(md.renderer.render([], {}, {}), /0 个 mermaid 块/);
});

test('FT85-01 code spans link existing files: absolute, writer checkout, then editor roots', async (t) => {
  const dir = await fs.realpath(await fs.mkdtemp(path.join(os.tmpdir(), 'loom-links-')));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));
  const put = async (p) => { await fs.mkdir(path.dirname(path.join(dir, p)), { recursive: true }); await fs.writeFile(path.join(dir, p), 'x\n'); };
  for (const p of ['wt/internal/a.go', 'main/internal/a.go', 'main/only-main.go', 'main/docs/设计 稿.md', 'main/ab.go', 'main/dir/x.go']) await put(p);
  await fs.symlink(path.join(dir, 'main'), path.join(dir, 'link'));
  const doc = { fsPath: path.join(dir, 'reports', 'r.md') };
  const asked = [];
  const links = { roots: () => [path.join(dir, 'main')], writer: (p) => { asked.push(p); return { run: 'run-7', cwd: path.join(dir, 'wt') }; } };
  const at = (text, env = { currentDocument: doc }, l = links) => { const r = fileLink(text, env, l); return r && [path.relative(dir, r.path), r.line, r.href]; };
  for (const [text, want] of [
    ['internal/a.go:57-67', ['wt/internal/a.go', 57, '../wt/internal/a.go#L57']], // writer checkout before the editor's
    ['only-main.go', ['main/only-main.go', 0, '../main/only-main.go']], // not in the checkout: editor root
    [path.join(dir, 'main/ab.go') + ':3', ['main/ab.go', 3, '../main/ab.go#L3']],
    [path.join(dir, 'link/ab.go'), ['link/ab.go', 0, '../link/ab.go']], // through a symlinked directory
    ['docs/设计 稿.md:2', ['main/docs/设计 稿.md', 2, '../main/docs/%E8%AE%BE%E8%AE%A1%20%E7%A8%BF.md#L2']],
    ['a*.go', null], ['a?.go', null], ['[a]b.go', null], // literal names, never globbed
    [path.join(dir, 'main', 'dir'), null], ['dir/', null], // directories are not opened
    ['missing.go:3', null], ['go test ./...', null], ['https://h/a.go', null], ['a.go:9-3', null],
  ]) assert.deepEqual(at(text), want, text);
  assert.match(fileLink('internal/a.go', { currentDocument: doc }, links).title, /按 run-7 的检出解析/);
  assert.doesNotMatch(fileLink('only-main.go', { currentDocument: doc }, links).title, /检出/);
  assert.ok(asked.every((p) => p === doc.fsPath));
  assert.deepEqual(at('internal/a.go', { currentDocument: doc }, { ...links, writer: () => undefined }), ['main/internal/a.go', 0, '../main/internal/a.go']);
  assert.equal(at('internal/a.go', {}), null); // PDF export / markdown.api.render: no document, no links
  assert.equal(at('only-main.go', { currentDocument: { fsPath: path.join(dir, 'main', 'r.md') } })[2], './only-main.go');
  // In the renderer: escaped attributes, never inside an existing link.
  const md = { utils: { escapeHtml: (s) => s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;') },
    renderer: { rules: { fence: () => '', code_inline: (tokens, i) => `<code>${tokens[i].content}</code>` }, render(tokens, o, env) { return tokens.map((tk, i) => tk.type === 'code_inline' ? this.rules.code_inline(tokens, i, o, env, this) : '').join(''); } } };
  extendMarkdownIt(md, links);
  const html = md.renderer.render([{ type: 'code_inline', content: 'internal/a.go:5' }, { type: 'link_open' }, { type: 'code_inline', content: 'only-main.go' }, { type: 'link_close' }, { type: 'code_inline', content: 'only-main.go' }], {}, { currentDocument: doc });
  assert.equal((html.match(/<a /g) || []).length, 2);
  assert.match(html, /^<aside[^]*<a class="loom-path" href="\.\.\/wt\/internal\/a\.go#L5" data-loom-path="[^"]+\/wt\/internal\/a\.go" data-loom-line="5" title="按 run-7[^"]*"><code>internal\/a\.go:5<\/code><\/a><code>only-main\.go<\/code><a /);
});

test('FT133-02 relative names resolve against the document directory first', async (t) => {
  const dir = await fs.realpath(await fs.mkdtemp(path.join(os.tmpdir(), 'loom-sibling-')));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));
  for (const p of ['plans/lead.md', 'plans/design-*.md', 'wt/lead.md', 'main/lead.md', 'main/demo.md', 'up.md']) {
    await fs.mkdir(path.dirname(path.join(dir, p)), { recursive: true }); await fs.writeFile(path.join(dir, p), 'x\n');
  }
  await fs.symlink(path.join(dir, 'plans'), path.join(dir, 'tmp-link'));
  const links = { roots: () => [path.join(dir, 'main')], writer: () => ({ run: 'run-7', cwd: path.join(dir, 'wt') }) };
  const at = (text, doc = path.join(dir, 'plans', 'backlog.md')) => {
    const r = fileLink(text, { currentDocument: { fsPath: doc } }, links);
    return r && [path.relative(dir, r.path), r.href, r.title.split('\n')[0]];
  };
  for (const [text, want, doc] of [
    ['lead.md', ['plans/lead.md', './lead.md', '按文档所在目录解析（另有 2 处同名：run-7 的检出、编辑器根目录）']], // three roots have it: the document's wins
    ['../up.md', ['up.md', '../up.md', `打开 ${path.join(dir, 'up.md')}`]],
    ['demo.md', ['main/demo.md', '../main/demo.md', `打开 ${path.join(dir, 'main/demo.md')}`]], // not beside the document: the next root
    ['design-*.md', ['plans/design-*.md', './design-*.md', `打开 ${path.join(dir, 'plans/design-*.md')}`]], // a literal name, not a glob
    ['lead.md', ['tmp-link/lead.md', './lead.md', '按文档所在目录解析（另有 2 处同名：run-7 的检出、编辑器根目录）'], path.join(dir, 'tmp-link', 'b.md')], // document opened through a symlink
    ['missing.md', null],
  ]) assert.deepEqual(at(text, doc), want, text);
});

test('FT161-02 code spans naming a symbol: exact definitions from the index, 1–3 become links', () => {
  for (const [text, want] of [
    ['HandleAgent', { key: 'HandleAgent', name: 'HandleAgent', qual: '' }],
    ['ledger.Split', { key: 'ledger.Split', name: 'Split', qual: 'ledger' }],
    ['index::Manager', { key: 'index::Manager', name: 'Manager', qual: 'index' }],
    ['a.b.reportError', { key: 'a.b.reportError', name: 'reportError', qual: 'b' }],
    ['lead.md', null], ['ext.go', null], ['foo()', null], ['go test ./...', null], ['1x', null], ['a.', null], ['x'.repeat(200), null],
  ]) assert.deepEqual(codeSymbol(text), want, text);
  const m = (name, path, line, extra = {}) => ({ name, kind: 'function', path, line, column: 1, container: '', ...extra });
  const pick = (text, res) => symbolMatches(codeSymbol(text), res).map((x) => `${x.path}:${x.line}`);
  const res = [m('Split', '/r/internal/ledger/split.go', 9), m('SplitN', '/r/a.go', 3), m('split', '/r/b.go', 4), m('Split', '/r/internal/other/x.go', 2),
    m('Split', '/r/c.go', 7, { kind: 'method', container: 'ledger' }), m('Split', '/r/README.md', 1, { kind: 'heading' }), m('Split', '/r/internal/ledger/split.go', 9)];
  assert.deepEqual(pick('Split', res), ['/r/internal/ledger/split.go:9', '/r/internal/other/x.go:2', '/r/c.go:7']); // exact, no headings, once each
  assert.deepEqual(pick('ledger.Split', res), ['/r/internal/ledger/split.go:9', '/r/c.go:7']); // package directory or container
  assert.deepEqual(pick('nope.Split', res), []);
  // Rendering: unknown or none → plain; 1–3 → links; more → a hint, no link.
  const doc = { fsPath: '/r/docs/report.md' };
  const many = [1, 2, 3, 4].map((i) => m('Run', `/r/p${i}.go`, i));
  const table = { One: [m('One', '/r/internal/a.go', 5)], Three: many.slice(0, 3).map((x) => ({ ...x, name: 'Three' })), Run: many, None: [] };
  const asked = [];
  const md = { utils: { escapeHtml: (s) => s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;') },
    renderer: { rules: { fence: () => '', code_inline: (tokens, i) => `<code>${tokens[i].content}</code>` }, render(tokens, o, env) { return tokens.map((tk, i) => tk.type === 'code_inline' ? this.rules.code_inline(tokens, i, o, env, this) : '').join('\0'); } } };
  extendMarkdownIt(md, { roots: () => [], symbols: (p, sym) => { asked.push([p, sym.key]); return table[sym.key]; } });
  const out = md.renderer.render(['One', 'Three', 'Run', 'None', 'Pending'].map((content) => ({ type: 'code_inline', content })), {}, { currentDocument: doc }).split('\0');
  out[0] = out[0].replace(/^<aside[^]*?<\/aside>\n/, '');
  assert.equal(out[0], '<a class="loom-path loom-symbol" href="../internal/a.go#L5" data-loom-path="/r/internal/a.go" data-loom-line="5" title="function One\n打开 /r/internal/a.go:5"><code>One</code></a>');
  assert.equal((out[1].match(/<a /g) || []).length, 3);
  assert.match(out[1], /title="3 处定义\n1\. \/r\/p1\.go:1\n2\. \/r\/p2\.go:2\n3\. \/r\/p3\.go:3"><code>Three<\/code><\/a><sup><a [^>]*href="\.\.\/p2\.go#L2"[^>]*aria-label="第 2 处定义"[^>]*>2<\/a> <a [^>]*href="\.\.\/p3\.go#L3"/);
  assert.equal(out[2], '<span class="loom-symbol-many" title="4 处同名，按 ⌘T 查"><code>Run</code></span>');
  assert.deepEqual(out.slice(3), ['<code>None</code>', '<code>Pending</code>']);
  assert.ok(asked.every(([p]) => p === doc.fsPath));
  // Inside a link, or without a document (PDF export), nothing is asked.
  asked.length = 0;
  md.renderer.render([{ type: 'link_open' }, { type: 'code_inline', content: 'One' }, { type: 'link_close' }], {}, { currentDocument: doc });
  md.renderer.render([{ type: 'code_inline', content: 'One' }], {}, {});
  assert.deepEqual(asked, []);
});

test('FT133-01 links with a line: drift mark, title and the report-version menu context', async (t) => {
  const dir = await fs.realpath(await fs.mkdtemp(path.join(os.tmpdir(), 'loom-based-')));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));
  for (const f of ['moved.go', 'same.go', 'gone.go', 'loose.go', 'deleted.go']) await fs.writeFile(path.join(dir, f), 'x\n');
  const v1 = { commit: '5df97ef5'.padEnd(40, 'a'), label: 'fix/ws-delete' };
  const d = { moved: { versions: [v1], head: '0cba2406'.padEnd(40, 'b'), same: false }, same: { versions: [v1], head: 'h', same: true },
    gone: { versions: [], missing: '5df97ef5', head: 'h', same: false }, deleted: { versions: [v1], gone: true, same: false, head: 'h' } };
  const drift = (doc, abs) => ({ named: true, d: d[path.basename(abs, '.go')] }); // loose.go: outside any checkout
  const md = { utils: { escapeHtml: (s) => s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;') },
    renderer: { rules: { fence: () => '', code_inline: (tokens, i) => `<code>${tokens[i].content}</code>` }, render(tokens, o, env) { return tokens.map((tk, i) => this.rules.code_inline(tokens, i, o, env, this)).join('\0'); } } };
  extendMarkdownIt(md, { roots: () => [dir], drift });
  const lines = md.renderer.render(['moved.go:3', 'same.go:1', 'gone.go:1', 'loose.go:1', 'deleted.go:2', 'moved.go'].map((content) => ({ type: 'code_inline', content })), {}, { currentDocument: { fsPath: path.join(dir, 'r.md') } }).split('\0');
  lines[0] = lines[0].replace(/^<aside[^]*?<\/aside>\n/, '');
  const ctx = (l) => JSON.parse(/data-vscode-context="([^"]*)"/.exec(l)[1].replace(/&quot;/g, '"'));
  const said = '报告的行号基于 5df97ef5（fix/ws-delete），这个检出在 0cba2406，行号可能已变';
  assert.match(lines[0], new RegExp(`title="${said}\\n打开 [^"]*moved\\.go:3"><code>moved\\.go:3</code><span class="loom-drift" role="img" aria-label="${said}">≠</span></a>$`));
  assert.deepEqual(ctx(lines[0]), { webviewSection: 'loomPath', loomRevOk: true, loomPath: path.join(dir, 'moved.go'), loomLine: 3, loomVersions: [v1] });
  assert.ok(!lines[1].includes('loom-drift') && ctx(lines[1]).loomRevOk, 'unchanged file: no mark, version still offered');
  assert.match(lines[2], /这个仓库里没有这个提交.*loom-drift/s); assert.equal(ctx(lines[2]).loomRevOk, false);
  assert.match(lines[3], /这个文件不在 Git 检出里，无法按报告的版本打开/); assert.ok(!lines[3].includes('loom-drift')); assert.equal(ctx(lines[3]).loomRevOk, false);
  assert.match(lines[4], /这个文件已不在检出里/); assert.equal(ctx(lines[4]).loomRevOk, false);
  assert.doesNotMatch(lines[5], /data-vscode-context|loom-drift/, 'no line number: no version to keep');
  // A document that names no version, for a file outside any checkout: as before.
  const plain = { ...md, renderer: { ...md.renderer, rules: { ...md.renderer.rules, code_inline: (tokens, i) => `<code>${tokens[i].content}</code>` } } };
  extendMarkdownIt(plain, { roots: () => [dir], drift: () => ({ named: false, d: undefined }) });
  assert.doesNotMatch(plain.renderer.render([{ type: 'code_inline', content: 'moved.go:3' }], {}, { currentDocument: { fsPath: path.join(dir, 'r.md') } }), /data-vscode-context|loom-drift/);
});

async function fixture(t) {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'loom-pdf-'));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));
  const root = path.join(dir, 'repo'); await fs.mkdir(root);
  await fs.writeFile(path.join(root, 'image.png'), Buffer.from('png fixture'));
  await fs.writeFile(path.join(dir, 'private.png'), Buffer.from('private'));
  await fs.symlink(path.join(dir, 'private.png'), path.join(root, 'escape.png'));
  return { documentPath: path.join(root, 'doc.md'), roots: [root] };
}

test('PDF page uses a private URL, pinned local assets, CSP and scoped relative images', async (t) => {
  const { documentPath, roots } = await fixture(t);
  const page = await serveDocument('<h1>doc</h1><img src="image.png"><script>bad()</script>', documentPath, roots);
  t.after(() => page.close());
  const response = await fetch(page.url), html = await response.text();
  assert.match(html, /<h1>doc<\/h1>/); assert.match(html, /script nonce=/);
  assert.match(response.headers.get('content-security-policy'), /script-src 'nonce-/);
  assert.ok(!response.headers.get('content-security-policy').includes("script-src 'unsafe-inline'"));
  assert.equal(await (await fetch(new URL('image.png', page.url))).text(), 'png fixture');
  assert.equal((await fetch(new URL('escape.png', page.url))).status, 403);
  assert.equal((await fetch(new URL('../private.png', page.url))).status, 403);
  assert.equal((await fetch(new URL('../../../../../../../../etc/hostname', page.url))).status, 404); // URL resolution stops at /, outside the capability
  assert.equal((await fetch(new URL('not-a-source.go', page.url))).status, 403);
  assert.equal((await fetch(new URL('/', page.url))).status, 404);
  assert.equal((await fetch(new URL('image.png', page.url), { method: 'POST' })).status, 404);
  // markdown-preview.js loads the bundle next to itself, under the capability prefix.
  const prefix = `/${new URL(page.url).pathname.split('/')[1]}/`;
  assert.match(html, new RegExp(`src="${prefix}markdown-preview.js"`));
  const vendor = await (await fetch(new URL(prefix + 'mermaid.min.js', page.url))).text();
  assert.match(vendor, /globalThis\["mermaid"\]/);
  assert.match(await fs.readFile(path.join(__dirname, '../MERMAID_VERSION'), 'utf8'), /^11\.12\.1\n$/);
});

test('PDF reuses browser open/wait/eval/pdf, checks content and closes resources', async (t) => {
  const scope = await fixture(t), calls = [];
  let url;
  const pdf = await renderPDF({ ...scope, html: '<p>PDF</p>', paper: 'Letter', landscape: true, call: async (request) => {
    calls.push(request);
    if (request.op === 'open') { url = request.args.url; assert.equal((await fetch(url)).status, 200); return { tab: { id: 't7' } }; }
    if (request.op === 'eval') { assert.match(request.args.script, /loomMarkdownReady/); return { value: true }; }
    if (request.op === 'pdf') return { pdf: Buffer.from('%PDF-1.7\nfixture').toString('base64') };
    return {};
  } });
  assert.match(pdf.toString(), /^%PDF-1.7/);
  assert.deepEqual(calls.map((c) => c.op), ['open', 'wait', 'eval', 'pdf', 'close']);
  assert.deepEqual(calls[3], { op: 'pdf', tab: 't7', args: { paper: 'Letter', landscape: true } });
  await assert.rejects(fetch(url));
});

test('render and PDF errors remain visible; cleanup runs after failure', async (t) => {
  const scope = await fixture(t);
  for (const failedOp of ['eval', 'pdf']) {
    const calls = [];
    await assert.rejects(renderPDF({ ...scope, html: '<p>doc</p>', call: async (request) => {
      calls.push(request.op);
      if (request.op === 'open') return { tab: { id: 't1' } };
      if (request.op === failedOp) throw new Error('fixture failure');
      if (request.op === 'eval') return { value: true };
      return {};
    } }), /fixture failure/);
    assert.equal(calls.at(-1), 'close');
  }
  await assert.rejects(renderPDF({ ...scope, html: '', call: async (r) => r.op === 'open' ? { tab: { id: 't1' } } : r.op === 'eval' ? { value: true } : { pdf: 'bm90IHBkZg==' } }), /PDF 数据无效/);
});

test('PDF page resolves ../ images like the preview and hides the preview-only board hint', async (t) => {
  const { roots } = await fixture(t);
  const sub = path.join(roots[0], 'docs', 'guide 中文'); await fs.mkdir(sub, { recursive: true });
  await fs.mkdir(path.join(roots[0], 'docs', 'img'));
  await fs.writeFile(path.join(roots[0], 'docs', 'img', 'up.png'), Buffer.from('parent image'));
  const page = await serveDocument('<img src="../img/up.png">', path.join(sub, 'design.md'), roots);
  t.after(() => page.close());
  const html = await (await fetch(page.url)).text();
  assert.match(html, /\.loom-mermaid-count\{display:none\}/);
  assert.equal(await (await fetch(new URL('../img/up.png', page.url))).text(), 'parent image');
  assert.equal(await (await fetch(new URL('../../image.png', page.url))).text(), 'png fixture');
});

test('fileLink caches stat/writer/roots/resolved metadata and extendMarkdownIt resets renderCache on error without mutating env', async (t) => {
  const dir = await fs.realpath(await fs.mkdtemp(path.join(os.tmpdir(), 'loom-md-cache-')));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));
  await fs.mkdir(path.join(dir, 'sub'), { recursive: true });
  await fs.writeFile(path.join(dir, 'sub', 'a.go'), 'x\n');
  const doc = { fsPath: path.join(dir, 'sub', 'r.md') };
  let writerCalls = 0, rootsCalls = 0;
  const links = {
    writer: () => { writerCalls++; return { run: 'r1', cwd: path.join(dir, 'sub') }; }, // same dir as doc: deduped by seenAbs
    roots: () => { rootsCalls++; return [path.join(dir, 'sub')]; },
  };
  const cache = {};
  const r1 = fileLink('a.go:5', { currentDocument: doc }, links, cache);
  const r2 = fileLink('a.go:12-15', { currentDocument: doc }, links, cache);
  assert.equal(r1.href, './a.go#L5');
  assert.equal(r2.href, './a.go#L12');
  assert.match(r2.title, /a\.go:12-15$/);
  assert.equal(writerCalls, 1, 'writer cached across calls');
  assert.equal(rootsCalls, 1, 'roots cached across calls');
  assert.doesNotMatch(r1.title, /另有/, 'duplicate candidate abs deduplicated');

  let shouldThrow = true;
  const md = {
    utils: { escapeHtml: (s) => s },
    renderer: {
      rules: { fence: () => '', code_inline: (tokens, i) => `<code>${tokens[i].content}</code>` },
      render(tokens, o, env) {
        if (shouldThrow) throw new Error('boom');
        return tokens.map((tk, i) => (tk.type === 'code_inline' ? this.rules.code_inline(tokens, i, o, env, this) : '')).join('');
      },
    },
  };
  writerCalls = 0; rootsCalls = 0;
  extendMarkdownIt(md, links);
  const env = Object.freeze({ currentDocument: doc });
  assert.throws(() => md.renderer.render([{ type: 'code_inline', content: 'a.go:1' }], {}, env), /boom/);
  shouldThrow = false;
  const html = md.renderer.render([{ type: 'code_inline', content: 'a.go:1' }, { type: 'code_inline', content: 'a.go:2' }], {}, env);
  assert.equal((html.match(/<a /g) || []).length, 2);
  assert.equal(writerCalls, 1, 'per-render cache active across tokens in one render');
  md.renderer.render([{ type: 'code_inline', content: 'a.go:3' }], {}, env);
  assert.equal(writerCalls, 2, 'renderCache reset between renders');
});

test('WPBV-03: shared TTL stat cache avoids repeated fs.statSync across renders and invalidates on file changes', async (t) => {
  const dir = await fs.realpath(await fs.mkdtemp(path.join(os.tmpdir(), 'loom-stat-cache-')));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));
  const fileA = path.join(dir, 'a.go');
  const fileB = path.join(dir, 'b.go');
  await fs.writeFile(fileA, 'x\n');
  const doc = { fsPath: path.join(dir, 'doc.md') };
  const links = { roots: () => [dir] };
  const md = {
    utils: { escapeHtml: (s) => s },
    renderer: {
      rules: { fence: () => '', code_inline: (tokens, i) => `<code>${tokens[i].content}</code>` },
      render(tokens, o, env) { return tokens.map((tk, i) => (tk.type === 'code_inline' ? this.rules.code_inline(tokens, i, o, env, this) : '')).join(''); },
    },
  };
  extendMarkdownIt(md, links);
  invalidateFileStatCache();

  let statCalls = 0;
  const origStatSync = fsSync.statSync;
  fsSync.statSync = (...args) => { statCalls++; return origStatSync(...args); };
  t.after(() => { fsSync.statSync = origStatSync; });

  const tokens = [{ type: 'code_inline', content: 'a.go:1' }, { type: 'code_inline', content: 'b.go:1' }];
  const r1 = md.renderer.render(tokens, {}, { currentDocument: doc });
  assert.match(r1, /data-loom-path/);
  assert.equal(statCalls, 2, 'first render stats both candidate paths once');

  const r2 = md.renderer.render(tokens, {}, { currentDocument: doc });
  assert.equal(r2, r1);
  assert.equal(statCalls, 2, 'second render reuses shared TTL stat cache with 0 fs.statSync calls');

  // Create b.go and invalidate its cache entry: next render picks up b.go immediately.
  await fs.writeFile(fileB, 'y\n');
  invalidateFileStatCache(fileB);
  const r3 = md.renderer.render(tokens, {}, { currentDocument: doc });
  assert.equal((r3.match(/<a /g) || []).length, 2, 'invalidation lets newly created file resolve');
  assert.equal(statCalls, 3, 'only invalidated path is re-statted');
});

test('WPBV-03: extension.js avoids eager onDidOpenTextDocument prepareLinks and evicts/bounds preview caches', () => {
  const src = fsSync.readFileSync(path.join(__dirname, '../extension.js'), 'utf8');
  assert.doesNotMatch(src, /onDidOpenTextDocument\([^)]*\)\s*=>\s*\{[^}]*prepareLinks/, 'no eager prepareLinks on plain Markdown opens');
  assert.match(src, /if \(msg\.markdown\) await prepareLinks\(msg\.path\);/, 'openFile still pre-warms Markdown previews');

  // Verify evictDocCaches and 512-entry LRU cap directly.
  const Module = require('node:module');
  const origLoad = Module._load;
  Module._load = (request, parent, isMain) => (request === 'vscode' ? {} : origLoad(request, parent, isMain));
  let ext;
  try {
    delete require.cache[require.resolve('../extension')];
    ext = require('../extension');
  } finally {
    Module._load = origLoad;
  }
  const caches = ext._docCaches;
  assert.equal(caches.MAX_DOC_CACHE, 512);
  assert.equal(caches.MAX_OUTLINES, 512);
  assert.equal(ext._limits.MAX_SELECTION, 64 * 1024, 'selection safety cap preserved');
  assert.equal(ext._limits.MAX_DOCUMENT, 5 * 1024 * 1024, 'document safety cap preserved');
  for (let i = 0; i < 530; i++) {
    const p = `/doc/${i}.md`;
    caches.lruSet(caches.writers, p, { w: null, at: i });
    caches.lruSet(caches.drifts, p, { named: false, files: new Map(), at: i });
    caches.lruSet(caches.symbolSets, p, { hits: new Map(), at: i });
  }
  assert.equal(caches.writers.size, 512, 'writers Map bounded at 512 entries');
  assert.equal(caches.drifts.size, 512, 'drifts Map bounded at 512 entries');
  assert.equal(caches.symbolSets.size, 512, 'symbolSets Map bounded at 512 entries');
  assert.equal(caches.writers.has('/doc/0.md'), false, 'oldest entries evicted');
  assert.equal(caches.writers.has('/doc/17.md'), false, 'first 18 entries evicted');
  assert.equal(caches.writers.has('/doc/18.md'), true, '512 newest entries kept');
  assert.equal(caches.writers.has('/doc/529.md'), true, 'newest entries kept');

  caches.evictDocCaches('/doc/529.md');
  assert.equal(caches.writers.has('/doc/529.md'), false, 'evictDocCaches clears writers');
  assert.equal(caches.drifts.has('/doc/529.md'), false, 'evictDocCaches clears drifts');
  assert.equal(caches.symbolSets.has('/doc/529.md'), false, 'evictDocCaches clears symbolSets');
});

test('WPBV-04: markdown-preview.js loads mermaid lazily, caches SVGs per theme/source, skips caching errors, and markdown-pdf.js reads mermaid.min.js lazily', async (t) => {
  const previewSrc = fsSync.readFileSync(path.join(__dirname, '../markdown-preview.js'), 'utf8');
  function createPreviewHarness(initialBlocks = [], { dark = false } = {}) {
    const scriptsAppended = [];
    const initThemes = [];
    const renderedSources = [];
    const listeners = new Map();
    const bodyClasses = new Set(dark ? ['vscode-dark'] : []);
    let blocks = [];

    const makeNode = (src) => {
      const classes = new Set();
      const attrs = {};
      const node = {
        textContent: src,
        innerHTML: '',
        dataset: {},
        isConnected: true,
        alerts: [],
        classList: {
          add: (c) => classes.add(c),
          contains: (c) => classes.has(c),
        },
        setAttribute: (k, v) => { attrs[k] = v; },
        getAttribute: (k) => attrs[k],
        prepend: (el) => node.alerts.push(el),
      };
      return node;
    };
    const setBlocks = (sources) => { blocks = sources.map(makeNode); };
    setBlocks(initialBlocks);

    const sandbox = {
      URL,
      mermaid: {
        initialize(cfg) { initThemes.push(cfg.theme); },
        async render(id, src) {
          renderedSources.push({ id, src, theme: initThemes.at(-1) });
          if (src.includes('BAD')) throw new Error('syntax error');
          return { svg: `<svg data-src="${src}" data-theme="${initThemes.at(-1)}"></svg>` };
        },
      },
      window: {
        addEventListener(type, fn) { listeners.set(type, fn); },
      },
      document: {
        currentScript: { src: 'http://127.0.0.1/tok/markdown-preview.js', nonce: 'n1' },
        head: {
          append(script) {
            scriptsAppended.push(script);
            if (script.onload) queueMicrotask(() => script.onload());
          },
        },
        body: {
          classList: {
            contains: (c) => bodyClasses.has(c),
            add: (c) => bodyClasses.add(c),
            remove: (c) => bodyClasses.delete(c),
          },
          prepend() {},
        },
        fonts: { ready: Promise.resolve() },
        images: [],
        createElement(tag) {
          return { tag, className: '', textContent: '', attrs: {}, setAttribute(k, v) { this.attrs[k] = v; } };
        },
        querySelectorAll(sel) {
          if (sel === 'pre.loom-mermaid:not([data-rendered])') return blocks.filter((b) => b.dataset.rendered !== 'true');
          if (sel === '.loom-mermaid-error') return blocks.flatMap((b) => b.alerts);
          return [];
        },
      },
    };
    sandbox.globalThis = sandbox;
    vm.runInNewContext(previewSrc, sandbox);
    return {
      sandbox,
      scriptsAppended,
      initThemes,
      renderedSources,
      getBlocks: () => blocks,
      setBlocks,
      fireUpdate: () => listeners.get('vscode.markdown.updateContent')(),
    };
  }

  // (a) Plain Markdown with 0 Mermaid blocks resolves loomMarkdownReady without injecting mermaid.min.js.
  const plain = createPreviewHarness([]);
  await plain.sandbox.loomMarkdownReady;
  assert.equal(plain.scriptsAppended.length, 0, 'zero Mermaid blocks never inject mermaid.min.js');
  assert.deepEqual([...plain.sandbox.loomMarkdownErrors], []);

  // (b) Re-firing updateContent with unchanged Mermaid source reuses cached SVG synchronously without calling mermaid.render().
  const withDiagrams = createPreviewHarness(['graph LR\nA-->B']);
  await withDiagrams.sandbox.loomMarkdownReady;
  assert.equal(withDiagrams.scriptsAppended.length, 1);
  assert.equal(withDiagrams.renderedSources.length, 1);
  assert.equal(withDiagrams.getBlocks()[0].innerHTML, '<svg data-src="graph LR\nA-->B" data-theme="default"></svg>');

  // Simulate VS Code replacing preview HTML on a prose edit (new unrendered DOM node with same source).
  withDiagrams.setBlocks(['graph LR\nA-->B']);
  withDiagrams.fireUpdate();
  // Applied synchronously BEFORE awaiting loomMarkdownReady!
  assert.equal(withDiagrams.getBlocks()[0].dataset.rendered, 'true');
  assert.equal(withDiagrams.getBlocks()[0].innerHTML, '<svg data-src="graph LR\nA-->B" data-theme="default"></svg>');
  await withDiagrams.sandbox.loomMarkdownReady;
  assert.equal(withDiagrams.renderedSources.length, 1, 'cached SVG skips mermaid.render()');

  // Changing diagram text OR dark-mode class re-renders.
  withDiagrams.setBlocks(['graph TD\nX-->Y']);
  withDiagrams.fireUpdate();
  await withDiagrams.sandbox.loomMarkdownReady;
  assert.equal(withDiagrams.renderedSources.length, 2, 'modified source triggers mermaid.render()');

  withDiagrams.sandbox.document.body.classList.add('vscode-dark');
  withDiagrams.setBlocks(['graph LR\nA-->B']);
  withDiagrams.fireUpdate();
  await withDiagrams.sandbox.loomMarkdownReady;
  assert.equal(withDiagrams.renderedSources.length, 3, 'theme change invalidates cache key and re-renders');
  assert.deepEqual(withDiagrams.initThemes, ['default', 'dark'], 'Mermaid re-initializes on theme switch');
  assert.equal(withDiagrams.getBlocks()[0].innerHTML, '<svg data-src="graph LR\nA-->B" data-theme="dark"></svg>');

  // (c) Invalid Mermaid syntax is never cached as a valid SVG.
  withDiagrams.setBlocks(['BAD diagram']);
  withDiagrams.fireUpdate();
  await withDiagrams.sandbox.loomMarkdownReady;
  assert.equal(withDiagrams.renderedSources.length, 4);
  assert.equal(withDiagrams.sandbox.loomMarkdownErrors.length, 1);
  withDiagrams.setBlocks(['BAD diagram']);
  withDiagrams.fireUpdate();
  await withDiagrams.sandbox.loomMarkdownReady;
  assert.equal(withDiagrams.renderedSources.length, 5, 'invalid syntax is never cached');

  // (c2) Mermaid SVG cache retains up to 256 distinct diagrams before evicting the oldest.
  const largeCache = createPreviewHarness([]);
  const batch = Array.from({ length: 256 }, (_, i) => `graph LR\nN${i}-->M${i}`);
  largeCache.setBlocks(batch);
  largeCache.fireUpdate();
  await largeCache.sandbox.loomMarkdownReady;
  assert.equal(largeCache.renderedSources.length, 256, 'all 256 distinct diagrams render once');

  // Re-showing diagram #0 hits the cache synchronously without re-rendering.
  largeCache.setBlocks([batch[0]]);
  largeCache.fireUpdate();
  assert.equal(largeCache.getBlocks()[0].dataset.rendered, 'true', 'diagram #0 still cached at 256 entries');
  await largeCache.sandbox.loomMarkdownReady;
  assert.equal(largeCache.renderedSources.length, 256, 'no re-render for cached 256-entry hit');

  // Adding a 257th diagram evicts the LRU entry (batch[1], since batch[0] was just touched).
  largeCache.setBlocks(['graph LR\nEXTRA-->END']);
  largeCache.fireUpdate();
  await largeCache.sandbox.loomMarkdownReady;
  assert.equal(largeCache.renderedSources.length, 257);
  largeCache.setBlocks([batch[1]]);
  largeCache.fireUpdate();
  await largeCache.sandbox.loomMarkdownReady;
  assert.equal(largeCache.renderedSources.length, 258, 'oldest LRU diagram evicted once cache exceeds 256');

  // (d) serveDocument does not read mermaid.min.js until explicitly requested over HTTP.
  _resetMermaidCache();
  const scope = await fixture(t);
  let mermaidReads = 0;
  const origReadFile = fs.readFile;
  fs.readFile = (...args) => {
    if (String(args[0]).endsWith('mermaid.min.js')) mermaidReads++;
    return origReadFile(...args);
  };
  t.after(() => { fs.readFile = origReadFile; });

  const page = await serveDocument('<h1>plain</h1>', scope.documentPath, scope.roots);
  t.after(() => page.close());
  assert.equal(mermaidReads, 0, 'serveDocument skips reading mermaid.min.js on startup');
  const prefix = `/${new URL(page.url).pathname.split('/')[1]}/`;
  const r1 = await fetch(new URL(prefix + 'mermaid.min.js', page.url));
  assert.equal(r1.status, 200);
  await r1.text();
  assert.equal(mermaidReads, 1, 'mermaid.min.js is read lazily on first HTTP request');
  const r2 = await fetch(new URL(prefix + 'mermaid.min.js', page.url));
  assert.equal(r2.status, 200);
  await r2.text();
  assert.equal(mermaidReads, 1, 'subsequent mermaid.min.js requests reuse module cache');
});

test('VSC-04: markdown-pdf tolerates deleted/virtual workspace folders while staying fail-closed on escapes and empty roots', async (t) => {
  const dir = await fs.realpath(await fs.mkdtemp(path.join(os.tmpdir(), 'loom-pdf-vsc04-')));
  t.after(() => fs.rm(dir, { recursive: true, force: true }));
  const realRoot = path.join(dir, 'real-repo');
  const linkRoot = path.join(dir, 'link-repo');
  const missingRoot = path.join(dir, 'deleted-repo');
  await fs.mkdir(realRoot);
  await fs.symlink(realRoot, linkRoot);
  await fs.writeFile(path.join(realRoot, 'ok.png'), Buffer.from('valid-png'));
  await fs.writeFile(path.join(dir, 'secret.png'), Buffer.from('secret-png'));
  await fs.symlink(path.join(dir, 'secret.png'), path.join(realRoot, 'escape.png'));

  const docPath = path.join(linkRoot, 'doc.md');
  await fs.writeFile(docPath, '# hello\n');

  // 1) 3-arg serveDocument tolerates a missing root alongside a valid symlinked root.
  const page = await serveDocument('<img src="ok.png">', docPath, [missingRoot, linkRoot]);
  t.after(() => page.close());
  assert.equal(await (await fetch(new URL('ok.png', page.url))).text(), 'valid-png');
  assert.equal((await fetch(new URL('escape.png', page.url))).status, 403, 'symlink escape still rejected');
  assert.equal((await fetch(new URL('../secret.png', page.url))).status, 403, 'outside file still rejected');

  // 2) WorkspaceFolder objects with virtual + deleted folders resolve valid root; all-invalid fails closed.
  const logs = [];
  const pageWithFolders = await serveDocument('<img src="ok.png">', docPath, [
    { uri: { scheme: 'vscode-vfs', fsPath: '/vfs/x' } },
    { uri: { scheme: 'file', fsPath: missingRoot } },
    { uri: { scheme: 'file', fsPath: linkRoot } },
  ], (m) => logs.push(m));
  t.after(() => pageWithFolders.close());
  assert.equal(await (await fetch(new URL('ok.png', pageWithFolders.url))).text(), 'valid-png');
  assert.equal(logs.length, 1);

  const emptyPage = await serveDocument('<img src="ok.png">', docPath, [
    { uri: { scheme: 'vscode-vfs', fsPath: '/vfs/x' } },
    { uri: { scheme: 'file', fsPath: missingRoot } },
  ]);
  t.after(() => emptyPage.close());
  assert.equal((await fetch(new URL('ok.png', emptyPage.url))).status, 403, 'fail-closed when no valid root remains');

  // 3) activate() exportPDF command succeeds past deleted/virtual folders up to save-dialog cancel, and fails closed when all roots gone.
  const commands = {};
  const errors = [];
  let saveDialogs = 0;
  const fakeVscode = {
    ProgressLocation: { Notification: 15 },
    commands: { registerCommand: (id, fn) => { commands[id] = fn; return { dispose() {} }; } },
    workspace: {
      workspaceFolders: [
        { uri: { scheme: 'vscode-vfs', fsPath: '/vfs/x' } },
        { uri: { scheme: 'file', fsPath: missingRoot } },
        { uri: { scheme: 'file', fsPath: linkRoot } },
      ],
      openTextDocument: async () => ({ getText: () => '# hello' }),
    },
    window: {
      showSaveDialog: async () => { saveDialogs++; return undefined; },
      showErrorMessage: (m) => errors.push(m),
      showInformationMessage: () => {},
    },
  };
  activatePDF({ subscriptions: [] }, fakeVscode, { log: () => {} });
  const sourceUri = { scheme: 'file', path: docPath, fsPath: docPath, with: (o) => ({ ...sourceUri, ...o }) };
  await commands['loom.markdown.exportPDF'](sourceUri);
  assert.equal(saveDialogs, 1, 'valid symlinked root passed workspace check despite deleted/virtual siblings');
  assert.equal(errors.length, 0);

  fakeVscode.workspace.workspaceFolders = [{ uri: { scheme: 'file', fsPath: missingRoot } }];
  await commands['loom.markdown.exportPDF'](sourceUri);
  assert.equal(saveDialogs, 1, 'fail-closed when no valid root exists');
  assert.match(errors[0], /不在当前工作区内/);
});
