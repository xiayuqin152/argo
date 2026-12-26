import { h, icon } from './util.js';
import { openLocalPath } from './file-links.js';
import { copyText } from './clipboard.js';
import { chatDiffLines } from './agent-chat-model.js';
import { resolveToolFile, readRunLabel, thinkingSummaryText } from './agent-chat-tools-model.js';
import { renderMarkdown, renderInlineRichText } from './session-markdown.js';
import { chatImageURL } from './images-model.js';
import { viewImage } from './images.js';
import { mediaURL, retryImageWithMediaKey } from './page-key.js';

const DIFF_LINE_LIMIT = 200;
function diffView(diff, saved) {
  const lines = chatDiffLines(diff);
  const all = saved?.diffAll || false;
  const makeFrag = (slice) => {
    const frag = document.createDocumentFragment();
    for (let i = 0; i < slice.length; i++) {
      const l = slice[i];
      const div = document.createElement('div');
      div.dataset.kind = l.kind;
      div.textContent = l.text || ' ';
      frag.append(div);
    }
    return frag;
  };
  const pre = h('pre.chat-diff', { tabindex: '0', 'aria-label': '文件改动 diff', dataset: { chatFocus: 'diff' } }, makeFrag(all ? lines : lines.slice(0, DIFF_LINE_LIMIT)));
  if (lines.length <= DIFF_LINE_LIMIT) return pre;
  const btn = h('button.btn.sm.chat-diff-all', {
    type: 'button',
    'aria-expanded': String(all),
    dataset: { chatFocus: 'all:diff' },
    onclick: (e) => {
      const next = e.currentTarget.getAttribute('aria-expanded') !== 'true';
      if (next) {
        if (pre.childNodes.length <= DIFF_LINE_LIMIT) pre.append(makeFrag(lines.slice(pre.childNodes.length)));
      } else {
        while (pre.childNodes.length > DIFF_LINE_LIMIT) pre.childNodes[pre.childNodes.length - 1].remove();
      }
      e.currentTarget.setAttribute('aria-expanded', String(next));
      e.currentTarget.textContent = next ? '收起改动' : `查看全部（${lines.length.toLocaleString()} 行）`;
    },
  }, all ? '收起改动' : `查看全部（${lines.length.toLocaleString()} 行）`);
  return h('div.chat-diff-box', pre, btn);
}
function outputView(text, label = '输出', key = 'output', saved) {
  const limit = 4000, all = saved?.all || false;
  const pre = h('pre.chat-tool-text', { tabindex: '0', 'aria-label': label, dataset: { chatFocus: `text:${key}` } }, all ? text : text.slice(0, limit));
  const box = h('div.chat-output', { dataset: { output: key } }, pre);
  if (text.length > limit) box.append(h('button.btn.sm.chat-output-all', { type: 'button', onclick: (e) => {
    const all = e.currentTarget.getAttribute('aria-expanded') !== 'true';
    pre.textContent = all ? text : text.slice(0, limit);
    e.currentTarget.setAttribute('aria-expanded', String(all));
    e.currentTarget.textContent = all ? '收起输出' : `查看全部（${text.length.toLocaleString()} 字）`;
  }, 'aria-expanded': String(all), dataset: { chatFocus: `all:${key}` } }, all ? '收起输出' : `查看全部（${text.length.toLocaleString()} 字）`));
  return box;
}
function richMarkdownOutputView(text, label, key, saved, mdOpts, extraClass = '') {
  const src = String(text ?? '');
  if (typeof renderMarkdown !== 'function') return outputView(src, label, key, saved);
  const limit = 4000, initialAll = saved?.all || false;
  const renderSlice = (showAll) => {
    const slice = showAll || src.length <= limit ? src : `${src.slice(0, limit)}\n…`;
    const rendered = renderMarkdown(slice, mdOpts || {});
    return Array.isArray(rendered) ? rendered : [document.createTextNode(slice)];
  };
  const cls = extraClass ? `div.${extraClass}.sv-text` : 'div.sv-text';
  const contentEl = h(cls, { tabindex: '0', 'aria-label': label, dataset: { chatFocus: `text:${key}` } }, ...renderSlice(initialAll));
  const box = h('div.chat-output.chat-output-rich', { dataset: { output: key } }, contentEl);
  if (src.length > limit) {
    box.append(h('button.btn.sm.chat-output-all', {
      type: 'button',
      'aria-expanded': String(initialAll),
      dataset: { chatFocus: `all:${key}` },
      onclick: (e) => {
        const nextAll = e.currentTarget.getAttribute('aria-expanded') !== 'true';
        contentEl.replaceChildren(...renderSlice(nextAll));
        e.currentTarget.setAttribute('aria-expanded', String(nextAll));
        e.currentTarget.textContent = nextAll ? '收起输出' : `查看全部（${src.length.toLocaleString()} 字）`;
      },
    }, initialAll ? '收起输出' : `查看全部（${src.length.toLocaleString()} 字）`));
  }
  return box;
}
function lazy(details, fill, saved) {
  let pending = fill;
  const mount = () => {
    if (!details.chatFilled) {
      details.chatFilled = true;
      const fn = pending;
      pending = null;
      fn?.();
    }
  };
  details.addEventListener('toggle', () => { if (details.open) mount(); });
  if (saved?.open) details.open = true;
  if (saved?.filled || saved?.open) mount();
  return details;
}
function rememberView(node) {
  const views = new Map();
  for (const tool of [node, ...node.querySelectorAll('.chat-tool')]) {
    const outputs = new Map([...tool.querySelectorAll('.chat-output')].filter((box) => box.closest('.chat-tool') === tool).map((box) => {
      const scrollEl = box.querySelector('pre, .sv-text');
      return [box.dataset.output, { all: box.querySelector('.chat-output-all')?.getAttribute('aria-expanded') === 'true', top: scrollEl?.scrollTop || 0, left: scrollEl?.scrollLeft || 0 }];
    }));
    const diffPre = [...tool.querySelectorAll('.chat-diff')].find((el) => el.closest('.chat-tool') === tool) || null;
    const diffBtn = [...tool.querySelectorAll('.chat-diff-all')].find((el) => el.closest('.chat-tool') === tool) || null;
    views.set(tool.dataset.id, {
      open: tool.open, filled: tool.chatFilled, raw: tool.querySelector('.chat-raw')?.open, outputs,
      diffAll: diffBtn?.getAttribute('aria-expanded') === 'true',
      diffTop: diffPre?.scrollTop || 0, diffLeft: diffPre?.scrollLeft || 0,
    });
  }
  const active = document.activeElement;
  return { views, focus: node.contains(active) && active.dataset.chatFocus ? { tool: active.closest('.chat-tool').dataset.id, key: active.dataset.chatFocus } : null };
}
function defaultToolImageEntry(pane, session, spec) {
  if (typeof chatImageURL !== 'function' || !pane?.id) return null;
  const params = {
    hostID: pane.hostID,
    terminal: pane.id,
    session: session || '',
    offset: spec.offset,
    ...(spec.path ? { path: spec.path } : { item: spec.item, index: spec.index }),
  };
  try {
    const url = chatImageURL(params, { leaf: false });
    let leafUrl;
    try { leafUrl = chatImageURL(params, { leaf: true }); } catch { leafUrl = undefined; }
    return { ...spec, url, leafUrl, failed: false };
  } catch {
    return { ...spec, url: '', leafUrl: undefined, failed: true };
  }
}

const TOOL_IMAGE_STRIP_SEL = 'button.chat-image-thumb';
function handleToolImageStripKey(container, e) {
  if (!container || !e || e.metaKey || e.ctrlKey || e.altKey || e.shiftKey) return;
  if (e.isComposing || e.keyCode === 229) return;
  if (e.key !== 'ArrowLeft' && e.key !== 'ArrowRight') return;
  const current = e.target?.closest?.(TOOL_IMAGE_STRIP_SEL);
  if (!current || !container.contains?.(current)) return;
  if (typeof container.querySelectorAll !== 'function') return;
  const items = [...container.querySelectorAll(TOOL_IMAGE_STRIP_SEL)].filter((el) => !el.disabled && !el.hidden);
  const i = items.indexOf(current);
  if (i < 0 || items.length < 2) return;
  const nextIndex = Math.max(0, Math.min(items.length - 1, i + (e.key === 'ArrowRight' ? 1 : -1)));
  e.preventDefault();
  e.stopPropagation();
  if (nextIndex === i) return;
  const target = items[nextIndex];
  target.focus();
  target.scrollIntoView?.({ block: 'nearest', inline: 'nearest' });
}

function buildToolImages(it, pane, opts) {
  const hasNative = Array.isArray(it.images) && it.images.length > 0;
  const hasFallback = !hasNative && !!it.imagePath && !!it.done && !it.failed;
  if (!hasNative && !hasFallback) return null;
  const resolveEntry = typeof opts?.imageURL === 'function'
    ? (spec) => opts.imageURL(spec)
    : (spec) => defaultToolImageEntry(pane, opts?.session || '', spec);
  const openImage = typeof opts?.openImage === 'function'
    ? opts.openImage
    : (typeof viewImage === 'function' ? (file, viewOpts) => viewImage(file, viewOpts).catch?.(() => {}) : null);
  const entries = [];
  const seen = new Set();
  const push = (spec) => {
    if (!spec || seen.has(spec.key)) return;
    const entry = resolveEntry(spec);
    if (!entry) return;
    seen.add(spec.key);
    entries.push(entry);
  };
  if (hasNative) {
    for (const img of it.images) {
      const offset = Number.isInteger(img.offset) ? img.offset : it.offset;
      if (!Number.isInteger(offset) || offset < 0) continue;
      if (img.path) {
        const target = resolveToolFile(it, img.path, opts?.home);
        if (!target.open) continue;
        push({
          key: `path:${target.path}`,
          offset,
          path: target.path,
          width: img.width,
          height: img.height,
          type: img.type,
          name: target.path.split('/').pop(),
        });
      } else {
        const item = img.itemId || it.id;
        const index = Number.isInteger(img.index) ? img.index : 0;
        if (!item) continue;
        push({
          key: `item:${item}:${index}`,
          offset,
          item,
          index,
          width: img.width,
          height: img.height,
          type: img.type,
          name: `图片 #${index + 1}`,
        });
      }
    }
  } else if (hasFallback) {
    const offset = Number.isInteger(it.imageOffset) ? it.imageOffset : it.offset;
    const target = resolveToolFile(it, it.imagePath, opts?.home);
    if (target.open && Number.isInteger(offset) && offset >= 0) {
      push({
        key: `path:${target.path}`,
        offset,
        path: target.path,
        name: target.path.split('/').pop(),
      });
    }
  }
  if (!entries.length) return null;
  const toolGallery = [];
  const galleryByEntry = new Map();
  for (const entry of entries) {
    if (entry.failed || !entry.url) continue;
    const file = {
      hostID: pane?.hostID,
      url: entry.url,
      leafUrl: entry.leafUrl,
      name: entry.name,
      path: entry.path || undefined,
      ctx: pane?.ctx,
      terminal: pane?.id,
    };
    galleryByEntry.set(entry, { file, index: toolGallery.length });
    toolGallery.push(file);
  }
  const tiles = entries.map((entry) => {
    const item = galleryByEntry.get(entry);
    if (!item) {
      return h('div.chat-image-thumb.chat-tool-image.chat-image-failed', {
        role: 'img',
        'aria-label': '图片无法读取或已过期',
        title: entry.name || entry.path || '图片无法读取或已过期',
      }, h('span.chat-image-failed-label', '图片无法读取或已过期'));
    }
    const img = h('img', {
      src: typeof mediaURL === 'function' ? mediaURL(entry.url) : entry.url,
      alt: entry.name || '图片',
      loading: 'lazy',
      decoding: 'async',
      ...(entry.width > 0 && entry.height > 0 ? { width: String(entry.width), height: String(entry.height) } : {}),
    });
    const btn = h('button.chat-image-thumb.chat-tool-image', {
      type: 'button',
      title: entry.name || entry.path || '查看图片',
      'aria-label': `查看图片 ${entry.name || ''}`.trim(),
      onclick: () => {
        openImage?.(item.file, { images: toolGallery, index: item.index });
      },
    }, img);
    const notifySettle = () => {
      if (typeof CustomEvent === 'function' && typeof btn.dispatchEvent === 'function') {
        btn.dispatchEvent(new CustomEvent('chat-image-settle', { bubbles: true }));
      }
    };
    const onFail = () => {
      btn.classList.add('chat-image-failed');
      btn.title = '图片无法读取或已过期';
      btn.replaceChildren(h('span.chat-image-failed-label', '图片无法读取或已过期'));
      notifySettle();
    };
    if (typeof retryImageWithMediaKey === 'function') retryImageWithMediaKey(img, entry.url, onFail, notifySettle);
    else img.addEventListener('error', onFail, { once: true });
    return btn;
  });
  const strip = h('div.chat-tool-images', { role: 'group', 'aria-label': '工具图片' }, ...tiles);
  strip.addEventListener?.('keydown', (e) => handleToolImageStripKey(strip, e));
  return strip;
}

export function chatToolNode(it, pane, previous, opts = null) {
  const saved = previous ? rememberView(previous) : null;
  const node = toolNode(it, pane, saved?.views, opts);
  if (saved) {
    node.chatRestoreFocus = () => {
      delete node.chatRestoreFocus;
      for (const box of node.querySelectorAll('.chat-output')) {
        const view = saved.views.get(box.closest('.chat-tool').dataset.id)?.outputs.get(box.dataset.output);
        if (view) {
          const scrollEl = box.querySelector('pre, .sv-text');
          if (scrollEl) { scrollEl.scrollTop = view.top; scrollEl.scrollLeft = view.left; }
        }
      }
      for (const pre of node.querySelectorAll('.chat-diff')) {
        const view = saved.views.get(pre.closest('.chat-tool').dataset.id);
        if (view) { pre.scrollTop = view.diffTop; pre.scrollLeft = view.diffLeft; }
      }
      if (saved.focus) [...node.querySelectorAll('[data-chat-focus]')].find((el) => el.dataset.chatFocus === saved.focus.key && el.closest('.chat-tool').dataset.id === saved.focus.tool)?.focus({ preventScroll: true });
    };
  }
  return node;
}
function toolNode(it, pane, views, opts = null) {
  const saved = views?.get(it.id), output = (text, label, key = 'output') => outputView(text, label, key, saved?.outputs.get(key));
  const summary = h('summary', { tabindex: '0', dataset: { chatFocus: 'summary' } }, icon('chevron', 'chat-tool-chevron'));
  const details = h('details.chat-tool', { dataset: { type: it.type || it.kind, tool: it.kind, id: it.id } }, summary);
  details.chatItem = it;
  if (it.kind === 'reads') {
    const label = h('span.chat-tool-label', readRunLabel(it.children));
    summary.append(label);
    let failure = null;
    if (it.children.some((c) => c.failed)) {
      failure = h('span.chat-tool-failure', '有失败');
      summary.append(failure);
    }
    details.chatUpdateSummary = (next) => {
      details.chatItem = next;
      const text = readRunLabel(next.children);
      if (label.textContent !== text) label.textContent = text;
      const hasFailure = next.children.some((c) => c.failed);
      if (hasFailure && !failure) {
        failure = h('span.chat-tool-failure', '有失败');
        summary.append(failure);
      } else if (!hasFailure && failure) {
        failure.remove();
        failure = null;
      }
    };
    return lazy(details, () => details.append(h('div.chat-read-run', ...details.chatItem.children.map((c) => toolNode(c, pane, views, opts)))), saved);
  }
  const mdOptsForTool = () => (typeof opts?.markdownOpts === 'function' ? opts.markdownOpts(it.cwd || '') : {});
  const inlineRich = (txt, interactive = true) => (
    typeof renderInlineRichText === 'function'
      ? renderInlineRichText(txt, interactive ? mdOptsForTool() : { interactive: false })
      : [String(txt ?? '')]
  );
  if (it.type === 'thinking') {
    const preview = typeof thinkingSummaryText === 'function' ? thinkingSummaryText(it.text) : '';
    summary.append(h('span.chat-tool-label', preview ? `思考 · ${preview}` : '思考'));
    return lazy(details, () => details.append(richMarkdownOutputView(it.text, '思考内容', 'thinking', saved?.outputs.get('thinking'), mdOptsForTool(), 'chat-thinking-body')), saved);
  }
  if (it.kind === 'plan-doc') {
    summary.append(h('span.chat-tool-label', it.label || '提交计划'));
    if (it.failed) summary.append(h('span.chat-tool-failure', '失败'));
    else if (it.done) summary.append(h('span.chat-tool-done', icon('check', 'chat-tool-done-ico'), '已返回'));
    else summary.append(h('span.chat-tool-running', h('span.chat-tool-running-dot', { 'aria-hidden': 'true' }), '待批准'));
    const defaultSaved = saved || { open: true, filled: true, outputs: new Map() };
    return lazy(details, () => {
      const body = h('div.chat-tool-body');
      const copyBtn = h('button.btn.sm.chat-plan-copy', {
        type: 'button',
        onclick: () => copyText(it.planText, '已复制计划 Markdown'),
      }, icon('copy'), '复制计划 Markdown');
      body.append(
        h('div.chat-plan-doc-head', copyBtn),
        richMarkdownOutputView(it.planText, '计划内容', 'plan-doc', defaultSaved.outputs?.get?.('plan-doc'), mdOptsForTool(), 'chat-plan-doc'),
      );
      if (it.output && it.output !== it.planText) body.append(output(it.output));
      details.append(body);
    }, defaultSaved);
  }
  if (it.kind === 'edit' && it.paths.length) {
    summary.append(h('span', it.verb + ' '));
    for (const [i, path] of it.paths.entries()) {
      const target = resolveToolFile(it, path, opts?.home);
      if (i) summary.append('、');
      if (target.open) {
        summary.append(h('button.chat-file', { type: 'button', title: `在 Argo 打开 ${path}`, dataset: { chatFocus: `file:${path}` }, onclick: (e) => {
          e.preventDefault(); e.stopPropagation();
          openLocalPath({ hostID: pane.hostID, ws: pane.ws, terminal: pane.id, ctx: pane.ctx, path: target.path });
        } }, path));
      } else {
        summary.append(h('span.chat-file-name', path));
        summary.append(h('button.chat-file-copy', { type: 'button', title: '无法确定工具调用目录，仅复制路径', dataset: { chatFocus: `copy:${path}` }, onclick: () => copyText(path, '已复制文件路径') }, '复制'));
        summary.append(h('small.chat-file-unresolved', '目录未知'));
      }
    }
    summary.append(it.hasDeletion ? h('span.chat-diff-stat', '含删除文件') : h('span.chat-diff-stat', h('span.chat-added', `+${it.added}`), ' ', h('span.chat-removed', `−${it.removed}`)));
  } else {
    let label = it.delegate ? `原始调用 · ${it.name}` : it.label;
    if (it.kind === 'plan') label = `计划 · ${it.steps.filter((s) => s.status === 'completed').length}/${it.steps.length} 已完成`;
    if (it.kind === 'question') label = `询问你 · ${it.questions[0]?.question || it.questions[0]?.title || '问题与选项'}`;
    summary.append(h('span.chat-tool-label', label));
  }
  if (it.exit !== null && it.exit !== undefined) summary.append(h('span.chat-exit', `退出 ${it.exit}`));
  if (it.failed) summary.append(h('span.chat-tool-failure', '失败'));
  else if (it.done) summary.append(h('span.chat-tool-done', icon('check', 'chat-tool-done-ico'), '已返回'));
  else if (it.type === 'tool') summary.append(h('span.chat-tool-running', h('span.chat-tool-running-dot', { 'aria-hidden': 'true' }), '运行中'));
  return lazy(details, () => {
    const body = h('div.chat-tool-body');
    if (it.diff) body.append(diffView(it.diff, saved));
    if (it.kind === 'question') {
      for (const q of it.questions) {
        body.append(h('div.chat-question-detail',
          h('p', ...inlineRich(q.question || q.title, true)),
          h('ul', ...(q.options || []).map((o) => {
            if (typeof o === 'string') return h('li', ...inlineRich(o, true));
            return h('li',
              h('span.chat-q-opt-label', ...inlineRich(o.label, true)),
              typeof o.description === 'string' && o.description ? h('span.chat-q-opt-desc', ' · ', ...inlineRich(o.description, true)) : null,
              typeof o.preview === 'string' && o.preview ? h('pre.chat-ask-opt-preview', null, o.preview) : null);
          }))));
      }
    }
    if (it.kind === 'plan') {
      if (it.detail) body.append(h('p.chat-plan-explanation', ...inlineRich(it.detail, true)));
      body.append(h('ul.chat-plan', ...it.steps.map((s) => {
        const status = s.status || 'pending';
        const label = status === 'completed' ? '已完成' : status === 'in_progress' ? '进行中' : '未开始';
        return h('li', { dataset: { status } },
          h('span.chat-plan-mark', { role: 'img', 'aria-label': label }, status === 'completed' ? icon('circleCheckSoft') : h('span.chat-plan-dot', { 'aria-hidden': 'true' })),
          h('span.chat-plan-text', ...inlineRich(s.step || s.content, true)));
      })));
    }
    if (it.detail && it.kind !== 'plan') body.append(output(it.detail, '调用详情', 'detail'));
    const imagesNode = buildToolImages(it, pane, opts);
    if (imagesNode) body.append(imagesNode);
    if (it.output) body.append(output(it.output));
    if (it.kind === 'other') body.append(h('details.chat-raw', { open: saved?.raw }, h('summary', { tabindex: '0', dataset: { chatFocus: 'raw' } }, '原始参数'), output(it.text, '原始参数', 'raw')));
    if (!body.childElementCount) body.append(h('p.chat-tool-empty', { dataset: { pending: String(!it.done) } }, it.done ? '工具已返回，没有文本输出' : '等待原生工具结果…'));
    details.append(body);
  }, saved);
}
