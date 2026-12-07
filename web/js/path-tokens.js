// Path recognition shared by the page (terminal links, Agent answers) and
// loom-bridge (report previews, FT85-01). One source, two payloads: loomd
// embeds web/ and vscode-ext/loom-bridge/ separately and go:embed follows no
// symlinks, so web/js/path-tokens.js is a byte-identical copy (guarded by
// web/dev/test/path-tokens.test.mjs). No ES module syntax: the extension host
// requires it, the page imports it for its side effect (globalThis).
(function () {
  'use strict';
  // Ordinary tokens use the same ranges as xterm links. Explicit Markdown
  // destinations and quoted paths retain spaces.
  const TOKEN = /(?:~|\.{1,2})?\/?(?:[\p{L}\p{M}\p{N}_@+\-.]+\/)*[\p{L}\p{M}\p{N}_@+\-.]+(?::\d+(?::\d+)?)?/gu;
  const URI = /\b[a-z][\w+.-]*:(?!\d)[^\s"'`<>]+|\/\/[^\s"'`<>]+/gi;
  const CONSTRUCT = /!?\[[^\[\]\r\n]*\]\([ \t]*(?:<([^><\r\n]+)>|([^\s()<>\r\n]+))(?:[ \t]+"[^"\r\n]*")?[ \t]*\)|"([^"\r\n]+)"|`([^`\r\n]+)`|(?<![\p{sc=Latin}\p{N}])'([^'\r\n]+)'(?![\p{sc=Latin}\p{N}])/gu;

  // pathOf splits "path[:line[:col]]" and applies the file-like rules; null
  // when the value is a URI, a bare dot/tilde, or a word without an extension.
  function pathOf(value) {
    if (/^[a-z][\w+.-]*:(?!\d)/i.test(value) || value.startsWith('//') || /[\x00-\x1f]/.test(value)) return null;
    const m = /^(.*?)(?::(\d+))?(?::(\d+))?$/.exec(value);
    const path = m[1], base = path.split('/').pop();
    if (!path || /^[.~]+\/?$/.test(path) || !/\p{L}/u.test(base)) return null;
    if (!path.includes('/') && !/\.[\p{L}][\p{L}\p{N}_]{0,9}$/u.test(base)) return null;
    return { path, line: +(m[2] || 0), col: +(m[3] || 0) };
  }

  function findPathTokens(text) {
    const uris = [];
    for (const m of text.matchAll(URI)) uris.push(m.index, m.index + m[0].length);
    const constructs = [];
    const out = [];
    let ui = 0, ci = 0;
    const overlapsURI = (start, end) => {
      while (ui < uris.length && uris[ui + 1] <= start) ui += 2;
      return ui < uris.length && uris[ui] < end;
    };
    const overlapsConstruct = (start, end) => {
      while (ci < constructs.length && constructs[ci + 1] <= start) ci += 2;
      return ci < constructs.length && constructs[ci] < end;
    };
    const add = (raw, start, end, markdown = false, rawEnd = end, checkConstructs = false) => {
      if (overlapsURI(start, end) || (checkConstructs && overlapsConstruct(start, end))) return;
      let value = raw;
      if (markdown) { try { value = decodeURIComponent(raw); } catch { return; } }
      const p = pathOf(value);
      if (p) out.push({ text: raw, start, end, rawEnd, ...p });
    };
    // Mask the whole construct after visiting its target. Labels and URL
    // fragments must never become additional file operations.
    for (const m of text.matchAll(CONSTRUCT)) {
      const quoted = m[3] || m[4] || m[5];
      const raw = m[1] || m[2] || quoted;
      const start = m.index + (quoted ? 1 : m[0].indexOf(raw, m[0].indexOf('](') + 2));
      add(raw, start, start + raw.length, !quoted, start + raw.length, false);
      constructs.push(m.index, m.index + m[0].length);
    }
    ui = 0;
    for (const m of text.matchAll(TOKEN)) {
      if (m.index > 0 && /[\p{L}\p{N}_@~/%]/u.test(text[m.index - 1])) continue;
      const raw = m[0].replace(/[.,;:)]+$/, '');
      if (!raw) continue;
      // Keep the match boundary for bounded collectors; display/path fields
      // still use the token after trailing punctuation has been trimmed.
      add(raw, m.index, m.index + raw.length, false, m.index + m[0].length, true);
    }
    return out.sort((a, b) => a.start - b.start);
  }

  // codePath reads an inline code span that is, as a whole, a path with an
  // optional line or line range ("a/b.go:57-67" → line 57, endLine 67), by
  // the rules of a quoted token above; null for anything else (FT85-01).
  function codePath(text) {
    const s = String(text);
    const m = /^(.*:(\d+))-(\d+)$/.exec(s);
    const p = pathOf(m ? m[1] : s);
    if (!p || (m && (p.col || +m[3] < p.line))) return null;
    return { ...p, endLine: m ? +m[3] : p.line };
  }

  const api = { findPathTokens, codePath };
  globalThis.loomPathTokens = api;
  if (typeof module === 'object' && module) module.exports = api;
})();
