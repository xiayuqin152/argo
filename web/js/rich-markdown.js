import { EditorState, EditorView, TextSelection, Plugin, Decoration, DecorationSet, history, undo, redo, keymap, baseKeymap, setBlockType, toggleMark, wrapInList, splitListItem, liftListItem, sinkListItem, tableEditing, addRowAfter, deleteRow, addColumnAfter, deleteColumn, deleteTable, goToNextCell, exitCode, katex } from '../vendor/rich-markdown/rich-markdown.mjs';
import { parseRichMarkdown, richSchema as schema, safeDestination } from './rich-markdown-model.js';
import { bus, h } from './util.js';
import { promptDialog, toast, registerDialog, menuOpen } from './ui.js';
import { clientFor, pageHostID } from './host-client.js';
import { ensureMediaKey, mediaURL, retryImageWithMediaKey } from './page-key.js';

let mermaidPromise, renderQueue = Promise.resolve(), diagramID = 0;
function mermaidLibrary() {
  if (!mermaidPromise) {
    const load = (async () => {
      await ensureMediaKey();
      return await new Promise((resolve, reject) => {
        const libraryURL = mediaURL(clientFor(pageHostID()).path('/api/files/mermaid.js'));
        const script = h('script', {
          src: libraryURL,
          onload: () => globalThis.mermaid ? resolve(globalThis.mermaid) : (script.remove(), reject(new Error('Mermaid 发行包加载失败'))),
          onerror: () => { script.remove(); reject(new Error('Mermaid 发行包加载失败')); },
        });
        document.head.append(script);
      });
    })().catch((err) => {
      if (mermaidPromise === load) mermaidPromise = null;
      throw err;
    });
    mermaidPromise = load;
  }
  return mermaidPromise;
}
const darkTheme = () => getComputedStyle(document.documentElement).colorScheme.includes('dark');
function mathPreview(el, text, displayMode) {
  // KaTeX only emits MathML; trust is disabled, no document HTML is accepted.
  el.innerHTML = katex.renderToString(text, { output: 'mathml', displayMode, throwOnError: false, trust: false, strict: 'error' });
}

function codeView(initial) {
  let node = initial, timer = 0, generation = 0, destroyed = false;
  const contentDOM = h('code');
  const label = h('div.rmd-block-label', { contenteditable: 'false' });
  const preview = h('div.rmd-block-preview', { contenteditable: 'false', 'aria-live': 'polite' });
  const dom = h('section.rmd-code-block', label, h('pre', contentDOM), preview);
  const update = () => {
    const math = node.type.name === 'math_block', source = node.type.name === 'source_block';
    const mermaid = !source && node.attrs.language?.toLowerCase() === 'mermaid';
    label.textContent = source ? `${node.attrs.syntax} · 原样保留的源文块` : math ? '数学块' : mermaid ? 'Mermaid' : node.attrs.language || '代码';
    dom.classList.toggle('rmd-preserved', source); preview.hidden = !math && !mermaid;
    clearTimeout(timer); const current = ++generation, text = node.textContent;
    if (math) mathPreview(preview, text, true);
    if (mermaid) timer = setTimeout(() => {
      renderQueue = renderQueue.catch(() => {}).then(async () => {
        if (destroyed || current !== generation) return;
        try {
          const library = await mermaidLibrary();
          library.initialize({ startOnLoad: false, securityLevel: 'strict', suppressErrorRendering: true, theme: darkTheme() ? 'dark' : 'default',
            secure: ['secure', 'securityLevel', 'startOnLoad', 'suppressErrorRendering', 'maxTextSize', 'maxEdges'] });
          const { svg } = await library.render(`argo-markdown-${++diagramID}`, text);
          if (!destroyed && current === generation) { preview.innerHTML = svg; preview.dataset.rendered = 'true'; }
        } catch (e) { if (!destroyed && current === generation) { preview.textContent = `Mermaid 渲染失败：${e.message}`; delete preview.dataset.rendered; } }
      });
    }, 200);
  };
  update();
  return { dom, contentDOM,
    update(next) { if (next.type !== node.type) return false; node = next; update(); return true; },
    ignoreMutation: (m) => !contentDOM.contains(m.target) && m.type !== 'selection',
    destroy() { destroyed = true; generation++; clearTimeout(timer); },
  };
}

export class RichMarkdownEditor {
  constructor({ text, onChange, imageURL, onLink }) {
    this.onChange = onChange; this.imageURL = imageURL; this.onLink = onLink;
    this.destroyed = false; this.slashTimer = 0;
    this.model = parseRichMarkdown(text);
    this.el = h('div.rich-markdown-editor');
    this.toolbar = h('div.rmd-toolbar', { role: 'toolbar', 'aria-label': 'Markdown 编辑工具栏' });
    this.mount = h('div.rmd-mount'); this.el.append(this.toolbar, this.mount);
    const run = (fn) => {
      if (this.isDead()) return;
      const res = fn();
      if (!this.isDead() && typeof res?.then !== 'function') this.view.focus();
    };
    this.commands = [
      ...[1, 2, 3].map((level) => ({ id: 'h' + level, label: '标题 ' + level, short: 'H' + level, run: () => this.command(setBlockType(schema.nodes.heading, { level })) })),
      { id: 'paragraph', label: '正文', short: '正文', run: () => this.command(setBlockType(schema.nodes.paragraph)) },
      { id: 'bullet', label: '无序列表', short: '列表', run: () => this.command(wrapInList(schema.nodes.bullet_list)) },
      { id: 'ordered', label: '有序列表', short: '1. 列表', run: () => this.command(wrapInList(schema.nodes.ordered_list)) },
      { id: 'task', label: '任务列表', short: '☑ 任务', run: () => this.taskList() },
      { id: 'table', label: '插入 3×3 表格', short: '表格', run: () => this.insertTable() },
      { id: 'code', label: '代码块', short: '代码', run: () => this.codeBlock() },
      { id: 'mermaid', label: 'Mermaid 块', short: 'Mermaid', run: () => this.insertBlock(schema.node('code_block', { language: 'mermaid' }, schema.text('graph LR\n  A --> B'))) },
      { id: 'math', label: '数学块', short: '数学', run: () => this.insertBlock(schema.node('math_block', null, schema.text('E = mc^2'))) },
      { id: 'inline-math', label: '行内数学', short: '$x$', run: () => this.inlineMath() },
      { id: 'image', label: '图片', short: '图片', run: () => this.image() },
      { id: 'link', label: '链接', short: '链接', run: () => this.link() },
    ];
    for (const command of this.commands) this.toolbar.append(this.button(command.short, command.label, () => run(command.run), command.id));
    this.toolbar.append(
      this.button('B', '加粗', () => run(() => this.command(toggleMark(schema.marks.strong)))),
      this.button('I', '斜体', () => run(() => this.command(toggleMark(schema.marks.em)))),
      this.button('撤销', '撤销', () => run(() => this.command(undo))),
      this.button('重做', '重做', () => run(() => this.command(redo))),
      this.button('行列…', '表格行列操作', () => this.openMenu(this.tableCommands(), this.toolbar.getBoundingClientRect(), false), 'table-menu'));
    const list = schema.nodes.list_item;
    this.view = new EditorView(this.mount, {
      state: EditorState.create({ doc: this.model.doc, plugins: [
        history(), keymap({ 'Mod-z': undo, 'Mod-Shift-z': redo, 'Mod-y': redo, 'Mod-b': toggleMark(schema.marks.strong), 'Mod-i': toggleMark(schema.marks.em),
          Enter: (state, dispatch) => {
            const { $from } = state.selection;
            for (let d = $from.depth; d > 0; d--) if ($from.node(d).type === list) return splitListItem(list, { checked: $from.node(d).attrs.checked === null ? null : false })(state, dispatch);
            return false;
          }, Tab: (state, dispatch) => goToNextCell(1)(state, dispatch) || sinkListItem(list)(state, dispatch),
          'Shift-Tab': (state, dispatch) => goToNextCell(-1)(state, dispatch) || liftListItem(list)(state, dispatch), 'Mod-Enter': exitCode }),
        keymap(baseKeymap), tableEditing(),
        new Plugin({ props: { decorations: (state) => {
          const hits = [];
          if (this.query) state.doc.descendants((node, pos) => {
            if (!node.isText) return;
            let at = 0;
            while ((at = node.text.indexOf(this.query, at)) >= 0) { hits.push(Decoration.inline(pos + at, pos + at + this.query.length, { class: 'rmd-search-hit' })); at += this.query.length; }
          });
          return DecorationSet.create(state.doc, hits);
        } } }),
        new Plugin({ props: { handleTextInput: (_v, _from, _to, value) => {
          if (value === '/' && this.view.state.selection.$from.parent.type === schema.nodes.paragraph && !this.view.state.selection.$from.parentOffset) {
            clearTimeout(this.slashTimer);
            this.slashTimer = setTimeout(() => { this.slashTimer = 0; if (!this.isDead()) this.slashMenu(); }, 0);
          }
          return false;
        } } }),
      ] }),
      attributes: { class: 'rmd-document', role: 'textbox', 'aria-label': '所见即所得 Markdown', 'aria-multiline': 'true', spellcheck: 'true' },
      dispatchTransaction: (tr) => {
        if (this.isDead()) return;
        this.view.updateState(this.view.state.apply(tr));
        if (tr.docChanged) this.onChange(this.model.serialize(this.view.state.doc));
        if (this.slash && !this.isDead()) this.slashMenu();
        else if (this.menu && !this.slash && !this.isDead()) this.closeMenu();
      },
      handleKeyDown: (_view, e) => this.menuKey(e),
      handleClickOn: (_v, _pos, node, _nodePos, e) => {
        if (e.metaKey || e.ctrlKey) { const mark = node.marks.find((m) => m.type === schema.marks.link); if (mark) { this.onLink(mark.attrs.href); return true; } }
        return false;
      },
      nodeViews: {
        code_block: codeView, math_block: codeView, source_block: codeView,
        inline_math: (n) => { const dom = h('span.rmd-inline-math', { title: n.attrs.value }); mathPreview(dom, n.attrs.value, false); return { dom }; },
        image: (n) => {
          const src = this.imageURL(n.attrs.src);
          if (!src) return { dom: h('span.rmd-image-off', `图片：${n.attrs.alt || n.attrs.src}`) };
          const dom = h('img.rmd-image', { src: mediaURL(src), alt: n.attrs.alt, title: n.attrs.title, loading: 'lazy' });
          if (typeof retryImageWithMediaKey === 'function') retryImageWithMediaKey(dom, src);
          return { dom };
        },
        list_item: (n, view, getPos) => {
          let node = n;
          const box = h('input', { type: 'checkbox', checked: !!node.attrs.checked, contenteditable: 'false', 'aria-label': '完成任务', onchange: () => view.dispatch(view.state.tr.setNodeMarkup(getPos(), null, { ...node.attrs, checked: box.checked })) });
          const contentDOM = h('div.rmd-list-content'), dom = h('li', box, contentDOM);
          const update = () => { box.hidden = node.attrs.checked === null; box.checked = !!node.attrs.checked; dom.classList.toggle('rmd-task', node.attrs.checked !== null); };
          update();
          return { dom, contentDOM, update(next) { if (next.type !== node.type) return false; node = next; update(); return true; }, stopEvent: (e) => e.target === box, ignoreMutation: (m) => !contentDOM.contains(m.target) && m.type !== 'selection' };
        },
      },
    });
    this.outside = (e) => {
      if ((this.menuDialog && !this.menuDialog.isTop()) || (typeof menuOpen === 'function' && menuOpen())) return;
      if (this.menu && !this.menu.contains(e.target) && (!this.slash || !this.view.dom.contains(e.target))) this.closeMenu();
    };
    document.addEventListener('pointerdown', this.outside);
    this.offHost = typeof bus?.on === 'function' ? bus.on('host', () => this.closeMenu()) : null;
    this.offWorkspace = typeof bus?.on === 'function' ? bus.on('workspace', () => this.closeMenu()) : null;
    this.onWindowBlur = () => this.closeMenu();
    if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') window.addEventListener('blur', this.onWindowBlur);
    this.themeObserver = new MutationObserver(() => {
      if (this.isDead()) return;
      // Rebuild node previews for a theme change without changing the document.
      this.view.setProps({ nodeViews: { ...this.view.props.nodeViews, code_block: (n) => codeView(n) } });
    });
    this.themeObserver.observe(document.documentElement, { attributes: true, attributeFilter: ['class', 'style', 'data-theme'] });
  }
  isDead() { return this.destroyed || !this.view || !!this.view.isDestroyed; }
  button(text, title, onclick, id) {
    return h('button.btn.sm', { type: 'button', title, 'aria-label': title, dataset: id ? { command: id } : {}, onmousedown: (e) => e.preventDefault(), onclick }, text);
  }
  command(command) { return command(this.view.state, this.view.dispatch, this.view); }
  insertBlock(node) {
    const { $from } = this.view.state.selection;
    let tr = this.view.state.tr;
    const empty = $from.depth === 1 && $from.parent.type === schema.nodes.paragraph && !$from.parent.content.size;
    const start = $from.depth ? $from.before(1) : 0, end = empty ? $from.after(1) : start;
    const pos = empty ? start : ($from.depth ? $from.after(1) : this.view.state.doc.content.size);
    tr = empty ? tr.replaceWith(start, end, node) : tr.insert(pos, node);
    const after = pos + node.nodeSize;
    if (after === tr.doc.content.size) tr.insert(after, schema.node('paragraph'));
    tr.setSelection(TextSelection.near(tr.doc.resolve(pos + 1)));
    this.view.dispatch(tr.scrollIntoView()); this.view.focus();
  }
  insertTable() {
    const rows = Array.from({ length: 3 }, (_, row) => schema.node('table_row', null, Array.from({ length: 3 }, (_, col) => schema.node(row ? 'table_cell' : 'table_header', null, schema.node('paragraph', null, row ? null : schema.text('列 ' + (col + 1)))))));
    this.insertBlock(schema.node('table', null, rows));
  }
  tableCommands() {
    return [
      { label: '插入 3×3 表格', run: () => this.insertTable() },
      ...[['增加行', addRowAfter], ['删除行', deleteRow], ['增加列', addColumnAfter], ['删除列', deleteColumn], ['删除表格', deleteTable]].map(([label, command]) => ({ label, run: () => { if (!this.command(command)) toast('请先把光标放在表格中'); } })),
    ];
  }
  taskList() {
    let { $from } = this.view.state.selection;
    if (!Array.from({ length: $from.depth }, (_, i) => $from.node(i + 1)).some((n) => n.type === schema.nodes.list_item)) this.command(wrapInList(schema.nodes.bullet_list));
    $from = this.view.state.selection.$from;
    for (let d = $from.depth; d > 0; d--) if ($from.node(d).type === schema.nodes.list_item) {
      this.view.dispatch(this.view.state.tr.setNodeMarkup($from.before(d), null, { ...$from.node(d).attrs, checked: $from.node(d).attrs.checked === null ? false : null })); break;
    }
  }
  async codeBlock() {
    const language = await promptDialog('代码块语言', { placeholder: 'text、js、go…' });
    if (this.isDead()) return;
    if (language !== null) this.insertBlock(schema.node('code_block', { language }, schema.text('代码')));
  }
  async inlineMath() {
    const value = await promptDialog('行内数学', { value: 'x^2', code: true });
    if (this.isDead()) return;
    if (value) { this.view.dispatch(this.view.state.tr.replaceSelectionWith(schema.node('inline_math', { value }))); this.view.focus(); }
  }
  async image() {
    const src = await promptDialog('图片路径或 URL', { placeholder: 'images/diagram.png', validate: (v) => safeDestination(v) ? '' : '请输入相对路径或安全的图片 URL' });
    if (this.isDead()) return;
    if (src) { this.view.dispatch(this.view.state.tr.replaceSelectionWith(schema.node('image', { src, alt: src.split('/').at(-1) }))); this.view.focus(); }
  }
  async link() {
    const href = await promptDialog('链接地址', { placeholder: 'docs/guide.md 或 https://…', validate: (v) => safeDestination(v) ? '' : '请输入相对路径或安全的链接 URL' });
    if (this.isDead() || !href) return;
    const { from, to } = this.view.state.selection, mark = schema.mark('link', { href });
    let tr = this.view.state.tr;
    if (from === to) tr = tr.replaceSelectionWith(schema.text(href, [mark]), false);
    else tr = tr.addMark(from, to, mark);
    this.view.dispatch(tr); this.view.focus();
  }
  slashMenu() {
    if (this.isDead()) return;
    const { $from } = this.view.state.selection;
    const match = /^\/([^\n]*)$/.exec($from.parent.textContent);
    if (!match || $from.parent.type !== schema.nodes.paragraph) { this.closeMenu(); return; }
    this.slash = { from: $from.start(), to: $from.end() };
    const query = match[1].toLocaleLowerCase();
    const commands = [...this.commands, ...this.tableCommands().slice(1)].filter((c) => (c.label + ' ' + (c.id || '')).toLocaleLowerCase().includes(query));
    const rect = this.view.coordsAtPos($from.pos);
    this.openMenu(commands, rect, true);
  }
  openMenu(commands, rect, slash) {
    if (this.isDead()) return;
    this.menu?.remove(); if (!slash) this.slash = null;
    this.menuCommands = commands; this.menuIndex = 0;
    this.menu = h('div.rmd-menu', { role: 'menu', 'aria-label': slash ? '插入 Markdown 块' : '表格行列操作', 'data-native-overlay': true, onkeydown: (e) => this.menuKey(e) });
    for (const [i, cmd] of commands.entries()) this.menu.append(h('button', { type: 'button', role: 'menuitem', tabindex: '-1', onmousedown: (e) => e.preventDefault(), onmouseenter: () => { this.menuIndex = i; this.highlightMenu(); }, onclick: () => this.pickMenu() }, cmd.label));
    if (!commands.length) this.menu.append(h('span', '没有匹配的块'));
    (document.getElementById('overlays') || document.body).append(this.menu);
    if (!this.menuDialog && typeof registerDialog === 'function') {
      this.menuDialog = registerDialog({
        close: () => this.closeMenu(),
        onShortcut: (id) => {
          if (id === 'closeTab') {
            const restore = !!this.menu?.contains?.(document.activeElement) || !this.slash;
            this.closeMenu();
            if (restore && !this.isDead()) this.view.focus();
          }
        },
      });
    }
    if (!this.onMenuKeyDown && typeof document !== 'undefined' && typeof document.addEventListener === 'function') {
      this.onMenuKeyDown = (e) => {
        if (!this.menu || this.isDead() || (this.menuDialog && !this.menuDialog.isTop()) || (typeof menuOpen === 'function' && menuOpen()) || e?.defaultPrevented) return;
        const imeOwned = typeof isImeOwned === 'function' ? isImeOwned(e) : (e?.isComposing === true || e?.keyCode === 229);
        if (imeOwned) return;
        if (e.key === 'Escape') {
          e.preventDefault();
          e.stopPropagation();
          this.closeMenu();
          if (!this.isDead()) this.view.focus();
          return;
        }
        if (e.key === 'Tab' && !e.metaKey && !e.ctrlKey && !e.altKey) {
          if (this.slash) {
            this.closeMenu();
            return;
          }
          e.preventDefault();
          e.stopPropagation();
          if (this.menuCommands.length) {
            this.menuIndex = (this.menuIndex + (e.shiftKey ? -1 : 1) + this.menuCommands.length) % this.menuCommands.length;
            this.highlightMenu();
          }
        }
      };
      document.addEventListener('keydown', this.onMenuKeyDown, true);
    }
    this.menu.style.left = Math.max(8, Math.min(rect.left, innerWidth - 240)) + 'px';
    this.menu.style.top = Math.max(8, Math.min(rect.bottom + 4, innerHeight - this.menu.offsetHeight - 8)) + 'px';
    this.highlightMenu();
  }
  highlightMenu() {
    [...this.menu.querySelectorAll('button')].forEach((b, i) => {
      b.classList.toggle('selected', i === this.menuIndex); b.setAttribute('aria-current', String(i === this.menuIndex));
      if (!this.slash && i === this.menuIndex) b.focus();
    });
  }
  pickMenu() {
    const command = this.menuCommands[this.menuIndex], slash = this.slash;
    this.closeMenu();
    if (!command || this.isDead()) return;
    if (slash) this.view.dispatch(this.view.state.tr.delete(slash.from, slash.to));
    const res = command.run();
    if (!this.isDead() && typeof res?.then !== 'function') this.view.focus();
  }
  menuKey(e) {
    if (!this.menu || (this.menuDialog && !this.menuDialog.isTop()) || (typeof menuOpen === 'function' && menuOpen()) || e?.isComposing || e?.keyCode === 229) return false;
    if (e.key === 'Escape') { this.closeMenu(); if (!this.isDead()) this.view.focus(); }
    else if (e.key === 'Enter') this.pickMenu();
    else if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
      this.menuIndex = (this.menuIndex + (e.key === 'ArrowDown' ? 1 : -1) + this.menuCommands.length) % (this.menuCommands.length || 1); this.highlightMenu();
    } else return false;
    e.preventDefault(); e.stopPropagation(); return true;
  }
  closeMenu() { clearTimeout(this.slashTimer); this.slashTimer = 0; const kd = this.onMenuKeyDown; this.onMenuKeyDown = null; if (kd && typeof document !== 'undefined' && typeof document.removeEventListener === 'function') document.removeEventListener('keydown', kd, true); const d = this.menuDialog; this.menuDialog = null; d?.remove(); this.menu?.remove(); this.menu = null; this.slash = null; }
  highlight(query) { if (this.isDead()) return; this.query = query; this.view.updateState(this.view.state); }
  destroy() {
    if (this.destroyed) return;
    this.destroyed = true;
    clearTimeout(this.slashTimer); this.slashTimer = 0;
    this.closeMenu(); this.offHost?.(); this.offWorkspace?.();
    if (typeof window !== 'undefined' && typeof window.removeEventListener === 'function' && this.onWindowBlur) window.removeEventListener('blur', this.onWindowBlur);
    this.themeObserver.disconnect(); document.removeEventListener('pointerdown', this.outside); this.view.destroy();
  }
  focus() { if (!this.isDead()) this.view.focus(); }
}
