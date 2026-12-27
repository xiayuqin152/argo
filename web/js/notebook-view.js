// Read-only Jupyter Notebook (.ipynb) cell-by-cell renderer for FilePane.
// Markdown cells use renderFileMarkdown (KaTeX, Mermaid, GFM tables, Callouts,
// inline cell attachments); Code cells use syntax highlighting + copy; outputs
// render stream stdout/stderr, ANSI-cleaned tracebacks, base64/SVG plots, LaTeX,
// Markdown, JSON, and strictly sandboxed HTML tables/widgets.

import { h, icon } from './util.js';
import { copyText } from './clipboard.js';
import { highlight } from './highlight-model.js';
import { renderFileMarkdown } from './file-markdown.js';
import { renderMathBlockNode } from './chat-math.js';
import { parseNotebook, buildNotebookHtmlSrcdoc } from './notebook-model.js';

const HL_CLASS = { kw: 'hl-kw', str: 'hl-str', num: 'hl-num', com: 'hl-com', tag: 'hl-tag', attr: 'hl-attr' };

function renderHighlightedPre(source, lang) {
  const pre = h('pre.nb-code-pre');
  const code = h('code');
  const tokens = typeof highlight === 'function' ? highlight(source, lang) : [{ t: source }];
  for (let i = 0; i < tokens.length; i++) {
    const tok = tokens[i];
    if (tok.c) code.append(h(`span.${HL_CLASS[tok.c] || ('hl-' + tok.c)}`, tok.t));
    else code.append(document.createTextNode(tok.t));
  }
  pre.append(code);
  return pre;
}

function renderOutputItem(out, mdOpts) {
  switch (out.kind) {
    case 'stream':
      return h(`pre.nb-out-stream.nb-out-${out.name}`, out.text);
    case 'error':
      return h('div.nb-out-error',
        h('div.nb-out-error-head', `${out.ename}${out.evalue ? ': ' + out.evalue : ''}`),
        h('pre.nb-out-traceback', out.text));
    case 'image': {
      const attrs = {
        src: out.src,
        alt: out.alt || 'Notebook output image',
        loading: 'lazy',
        ...(out.width ? { width: String(out.width) } : {}),
        ...(out.height ? { height: String(out.height) } : {}),
      };
      return h('div.nb-out-media', h('img.nb-out-img', attrs));
    }
    case 'latex': {
      const cleanTex = out.tex.replace(/^\$\$|\$\$$/g, '').replace(/^\\\[|\\\]$/g, '').trim();
      return h('div.nb-out-latex',
        typeof renderMathBlockNode === 'function'
          ? renderMathBlockNode(cleanTex || out.tex)
          : h('pre.nb-out-text', out.tex));
    }
    case 'markdown':
      return h('div.nb-out-md.file-markdown', ...renderFileMarkdown(out.text, mdOpts));
    case 'html':
      return h('div.nb-out-html',
        h('iframe.nb-out-html-frame', {
          sandbox: '',
          srcdoc: buildNotebookHtmlSrcdoc(out.html),
          title: 'Notebook HTML 输出（静态沙箱）',
          loading: 'lazy',
        }),
        out.plain ? h('details.nb-out-html-plain', h('summary', '纯文本回退'), h('pre.nb-out-text', out.plain)) : null);
    case 'json':
      return h('div.nb-out-json', renderHighlightedPre(out.text, 'json'));
    default:
      return h('pre.nb-out-text', out.text || '');
  }
}

export function renderNotebookPreview(rawText, {
  imageURL = () => null,
  linkTarget = () => null,
  onOpenLink = () => {},
  onExternal = () => {},
} = {}) {
  const parsed = parseNotebook(rawText);
  if (!parsed.ok) {
    return {
      ok: false,
      error: parsed.error,
      root: h('div.file-empty', parsed.error),
    };
  }
  const metaBadges = [
    parsed.kernelDisplayName || parsed.language.toUpperCase(),
    `${parsed.totalCells} 个单元格`,
    `nbformat v${parsed.nbformat}`,
  ].filter(Boolean);

  const cellNodes = parsed.cells.map((cell) => {
    const mdOpts = {
      allowAttachments: cell.cellType === 'markdown',
      imageURL: (src) => {
        if (typeof src === 'string' && src.startsWith('attachment:')) {
          const attName = src.slice('attachment:'.length);
          return cell.attachments?.get(attName) || null;
        }
        return imageURL(src);
      },
      linkTarget,
      onOpenLink,
      onExternal,
    };

    if (cell.cellType === 'markdown') {
      return h('section.nb-cell.nb-cell-markdown', { dataset: { cellIndex: String(cell.index), cellType: 'markdown' } },
        h('div.nb-cell-md.file-markdown', ...renderFileMarkdown(cell.source || '', mdOpts)));
    }

    if (cell.cellType === 'raw') {
      return h('section.nb-cell.nb-cell-raw', { dataset: { cellIndex: String(cell.index), cellType: 'raw' } },
        h('div.nb-cell-bar', h('span.nb-prompt', 'Raw')),
        h('pre.nb-raw-pre', cell.source || ''));
    }

    const promptText = cell.executionCount !== null ? `In [${cell.executionCount}]:` : 'In [ ]:';
    const copyBtn = h('button.icon-btn.nb-copy', {
      type: 'button',
      title: '复制单元格代码',
      'aria-label': '复制单元格代码',
      onclick: () => copyText(cell.source || '', '已复制单元格代码'),
    }, icon('copy'));
    const outputsEl = cell.outputs.length
      ? h('div.nb-outputs', ...cell.outputs.map((o) => {
          const outPrompt = o.executionCount !== null && o.executionCount !== undefined
            ? h('span.nb-prompt.nb-out-prompt', `Out [${o.executionCount}]:`)
            : null;
          return h('div.nb-output-row', outPrompt, h('div.nb-output-body', renderOutputItem(o, mdOpts)));
        }))
      : null;
    return h('section.nb-cell.nb-cell-code', { dataset: { cellIndex: String(cell.index), cellType: 'code' } },
      h('div.nb-cell-bar',
        h('span.nb-prompt', promptText),
        h('span.nb-lang', parsed.language),
        copyBtn),
      renderHighlightedPre(cell.source || '', parsed.language),
      outputsEl);
  });

  if (parsed.truncatedCells > 0) {
    cellNodes.push(h('div.nb-truncated-note', `已展示前 ${parsed.cells.length} 个单元格（另有 ${parsed.truncatedCells} 个单元格，可切换源文查看）`));
  }

  const root = h('article.notebook-preview',
    h('header.nb-header', ...metaBadges.map((b) => h('span.nb-badge', b))),
    ...cellNodes);
  return { ok: true, parsed, root };
}
