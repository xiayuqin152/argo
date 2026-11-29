'use strict';

const fs = require('fs');
const os = require('os');
const path = require('path');
const { codePath } = require('./path-tokens');
const { driftTitle } = require('./report-version');

const installed = new WeakSet();
const isMermaid = (token) => token.type === 'fence' && token.info.trim().split(/\s+/)[0].toLowerCase() === 'mermaid';

const isFile = (p) => { try { return fs.statSync(p).isFile(); } catch { return false; } };

// fileLink is FT85-01's reading of an inline code span in a previewed
// document: when the whole span is a path[:line[-line]] of an existing file,
// the file it names. Relative paths are resolved, in order, against the
// document's own directory (Markdown's convention, FT133-02), the checkout of
// the run that wrote the document (links.writer, cached /api/files/writer)
// and the editor's folders (links.roots); the first existing file wins, and
// when other roots have the same name the title says which one was taken. A render with no current document (PDF
// export, markdown.api.render) gets no links.
function fileLink(text, env, links) {
  const doc = env && env.currentDocument;
  if (!doc || typeof doc.fsPath !== 'string' || !links) return null;
  const ref = codePath(text);
  if (!ref) return null;
  const candidates = [];
  if (ref.path.startsWith('/')) candidates.push({ abs: ref.path });
  else if (ref.path.startsWith('~/')) candidates.push({ abs: path.join(os.homedir(), ref.path.slice(2)) });
  else {
    candidates.push({ abs: path.join(path.dirname(doc.fsPath), ref.path), from: '文档所在目录' });
    const writer = links.writer && links.writer(doc.fsPath);
    if (writer && writer.cwd) candidates.push({ abs: path.join(writer.cwd, ref.path), writer, from: `${writer.run} 的检出` });
    for (const root of (links.roots && links.roots()) || []) candidates.push({ abs: path.join(root, ref.path), from: '编辑器根目录' });
  }
  const found = candidates.filter((c) => isFile(c.abs));
  const hit = found[0];
  if (!hit) return null;
  const others = [...new Set(found.slice(1).filter((c) => c.abs !== hit.abs).map((c) => c.from))];
  const also = others.length ? `（另有 ${others.length} 处同名：${others.join('、')}）` : '';
  const at = ref.line ? `:${ref.line}${ref.endLine > ref.line ? '-' + ref.endLine : ''}` : '';
  const source = hit.writer ? `按 ${hit.writer.run} 的检出解析（${hit.writer.cwd}）${also}\n`
    : also ? `按${hit.from}解析${also}\n` : '';
  return { href: hrefTo(doc.fsPath, hit.abs, ref.line), path: hit.abs, line: ref.line, title: source + `打开 ${hit.abs}${at}` };
}

// hrefTo is a document-relative href: the preview's own link handling opens
// it in this window's file system and reads #L<line> as the line to reveal.
function hrefTo(docPath, abs, line) {
  let rel = path.relative(path.dirname(docPath), abs).split(path.sep).map(encodeURIComponent).join('/');
  if (rel !== '..' && !rel.startsWith('../')) rel = './' + rel;
  return rel + (line ? `#L${line}` : '');
}

// codeSymbol is FT161-02's reading of an inline code span that is, as a
// whole, one identifier, optionally qualified with "." or "::"
// (`HandleAgent`, `ledger.Split`, `index::Manager`): the name to look up and
// its nearest qualifier. File names (`lead.md`) are left to fileLink.
const FILE_NAME = /\.(?:md|markdown|txt|log|jsonl?|ya?ml|toml|go|mod|sum|[cm]?js|jsx|tsx?|py|sh|c|cc|cpp|h|hpp|swift|java|kt|rs|proto|thrift|html|css|csv|png|svg|pdf|zip)$/;
function codeSymbol(text) {
  const s = String(text);
  const m = s.length <= 128 && !FILE_NAME.test(s) && /^((?:[A-Za-z_$][\w$]*(?:\.|::))*)([A-Za-z_$][\w$]*)$/.exec(s);
  if (!m) return null;
  return { key: s, name: m[2], qual: m[1].split(/\.|::/).filter(Boolean).pop() || '' };
}

// symbolMatches keeps, of the index's fuzzy answer for sym.name, the
// definitions named exactly that (Markdown headings are not definitions),
// once each. A qualifier must be the container (`T.Method`, a C++
// namespace) or, for Go's `pkg.Name`, the definition's directory.
function symbolMatches(sym, res) {
  const seen = new Set();
  return res.filter((m) => {
    if (!m || m.name !== sym.name || m.kind === 'heading' || typeof m.path !== 'string') return false;
    const c = m.container || '';
    if (sym.qual && c !== sym.qual && !c.endsWith('.' + sym.qual) && !c.endsWith('::' + sym.qual) && path.basename(path.dirname(m.path)) !== sym.qual) return false;
    const at = `${m.path}:${m.line}`;
    return !seen.has(at) && seen.add(at);
  });
}

// symbolLink renders a symbol span from its definitions (links.symbols;
// undefined while not known yet): 1–3 become links, the first on the span,
// the others as numbered marks after it; more get a hint instead (FT161-02).
const MAX_SYMBOL_LINKS = 3;
function symbolLink(html, hits, docPath, e) {
  if (!hits || !hits.length) return html;
  if (hits.length > MAX_SYMBOL_LINKS) return `<span class="loom-symbol-many" title="${e(`${hits.length} 处同名，按 ⌘T 查`)}">${html}</span>`;
  const a = (m, title, body, label = '') => `<a class="loom-path loom-symbol" href="${e(hrefTo(docPath, m.path, m.line))}" data-loom-path="${e(m.path)}" data-loom-line="${m.line}"${label} title="${e(title)}">${body}</a>`;
  const at = (m) => `${m.path}:${m.line}`;
  if (hits.length === 1) {
    const m = hits[0];
    return a(m, `${m.kind} ${m.container ? m.container + '.' : ''}${m.name}\n打开 ${at(m)}`, html);
  }
  const title = `${hits.length} 处定义\n` + hits.map((m, i) => `${i + 1}. ${at(m)}`).join('\n');
  const rest = hits.slice(1).map((m, i) => a(m, `打开 ${at(m)}`, String(i + 2), ` aria-label="第 ${i + 2} 处定义"`)).join(' ');
  return a(hits[0], title, html) + `<sup>${rest}</sup>`;
}

// insideLink: the span is already a link's label ([`a.go`](…)).
function insideLink(tokens, index) {
  for (let i = index - 1; i >= 0; i--) {
    if (tokens[i].type === 'link_close') return false;
    if (tokens[i].type === 'link_open') return true;
  }
  return false;
}

// Use VS Code's own markdown-it instance, including its existing fence and
// source-line renderers. No markdown parser or third-party extension is added.
function extendMarkdownIt(md, links) {
  if (installed.has(md)) return md;
  installed.add(md);
  const fence = md.renderer.rules.fence;
  md.renderer.rules.fence = (tokens, index, options, env, self) => {
    const token = tokens[index];
    if (!isMermaid(token)) return fence(tokens, index, options, env, self);
    const line = token.map ? ` data-line="${token.map[0]}"` : '';
    return `<pre class="loom-mermaid code-line"${line}><code>${md.utils.escapeHtml(token.content)}</code></pre>\n`;
  };
  const codeInline = md.renderer.rules.code_inline;
  md.renderer.rules.code_inline = (tokens, index, options, env, self) => {
    const html = codeInline(tokens, index, options, env, self);
    if (insideLink(tokens, index)) return html;
    const link = fileLink(tokens[index].content, env, links);
    const e = md.utils.escapeHtml;
    if (!link) {
      const doc = env && env.currentDocument;
      const sym = doc && typeof doc.fsPath === 'string' && links && links.symbols && codeSymbol(tokens[index].content);
      return sym ? symbolLink(html, links.symbols(doc.fsPath, sym), doc.fsPath, e) : html;
    }
    // FT133-01 / BG194: a link with a line number into a file that differs
    // from the version the report read it at gets a mark; that version is
    // offered in the link's context menu.
    const v = link.line && links.drift && links.drift(env.currentDocument.fsPath, link.path);
    let title = link.title, mark = '', menu = '';
    if (v && (v.d || v.named)) {
      const drift = v.d && driftTitle(v.d);
      if (drift) mark = `<span class="loom-drift" role="img" aria-label="${e(drift)}">≠</span>`;
      // Outside any checkout nothing can be compared: a note, no mark.
      const note = drift || (!v.d && '这个文件不在 Git 检出里，无法按报告的版本打开');
      if (note) title = note + '\n' + title;
      const versions = v.d && !v.d.gone ? v.d.versions : [];
      menu = ` data-vscode-context="${e(JSON.stringify({ webviewSection: 'loomPath', loomRevOk: versions.length > 0, loomPath: link.path, loomLine: link.line, loomVersions: versions }))}"`;
    }
    return `<a class="loom-path" href="${e(link.href)}" data-loom-path="${e(link.path)}" data-loom-line="${link.line}"${menu} title="${e(title)}">${html}${mark}</a>`;
  };
  const render = md.renderer.render;
  md.renderer.render = function (tokens, options, env) {
    const n = tokens.filter(isMermaid).length;
    return `<aside class="loom-mermaid-count" role="status">${n} 个 mermaid 块，发布到飞书后应有 ${n} 个画板</aside>\n` + render.call(this, tokens, options, env);
  };
  return md;
}

module.exports = { extendMarkdownIt, isMermaid, fileLink, codeSymbol, symbolMatches };
