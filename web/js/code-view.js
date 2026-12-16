import {
  Compartment, EditorSelection, EditorState, Prec, EditorView, drawSelection, dropCursor,
  highlightActiveLine, highlightActiveLineGutter, highlightSpecialChars, lineNumbers,
  rectangularSelection, keymap, bracketMatching, foldGutter, foldKeymap, indentOnInput, indentUnit,
  syntaxHighlighting, defaultKeymap, history, historyKeymap, indentWithTab, search, searchKeymap,
  openSearchPanel, gotoLine, highlightSelectionMatches, classHighlighter,
} from '../vendor/code-editor/dist/editor.mjs';
import { applySourceChanges, sourceFormat, sourceBody, positionAt, offsetAt, sourceLanguage, indentation } from './code-source-model.js';
import { h, icon, bus, basename, asset, ensureStylesheet, isMac } from './util.js';
import { refreshNavigation, navigateSource } from './code-navigation.js';
import { registerSource, stageCodeContext, forgetSource } from './code-context.js';
import { apiFor } from './api.js';
import { app } from './state.js';
import { containingRoot, contextRoots } from './contexts.js';
import { focusFileSearch } from './file-explorer.js';
import { contextMenu, toastError } from './ui.js';

const legacy = {
  'C#': 'csharp', Dart: 'dart', Kotlin: 'kotlin', 'Objective-C': 'objectiveC', 'Objective-C++': 'objectiveCpp',
  Scala: 'scala', TOML: 'toml', Shell: 'shell', Swift: 'swift', Ruby: 'ruby', Lua: 'lua', Dockerfile: 'dockerFile',
  Properties: 'properties', Diff: 'diff', Protobuf: 'protobuf', XML: 'xml', PowerShell: 'powerShell',
};
async function parser(name) {
  switch (name) {
    case 'Go': return (await import('../vendor/code-editor/dist/go.mjs')).goLanguage;
    case 'C': case 'C++': return (await import('../vendor/code-editor/dist/cpp.mjs')).cppLanguage;
    case 'Rust': return (await import('../vendor/code-editor/dist/rust.mjs')).rustLanguage;
    case 'Python': return (await import('../vendor/code-editor/dist/python.mjs')).pythonLanguage;
    case 'Java': return (await import('../vendor/code-editor/dist/java.mjs')).javaLanguage;
    case 'SQL': return (await import('../vendor/code-editor/dist/sql.mjs')).StandardSQL.language;
    case 'HTML': return (await import('../vendor/code-editor/dist/html.mjs')).htmlLanguage;
    case 'CSS': return (await import('../vendor/code-editor/dist/css.mjs')).cssLanguage;
    case 'YAML': return (await import('../vendor/code-editor/dist/yaml.mjs')).yamlLanguage;
    case 'Markdown': return (await import('../vendor/code-editor/dist/markdown.mjs')).markdownLanguage;
    case 'JSON': return (await import('../vendor/code-editor/dist/json.mjs')).jsonLanguage;
    case 'JavaScript': case 'JSX': case 'TypeScript': case 'TSX':
      return (await import('../vendor/code-editor/dist/javascript.mjs'))[name.toLowerCase() + 'Language'];
    default:
      return legacy[name] ? (await import('../vendor/code-editor/dist/extra.mjs')).legacyLanguage(legacy[name]) : [];
  }
}

const phrases = {
  Find: '在文件中查找', Replace: '替换为', next: '下一处', previous: '上一处', all: '全部选中',
  'match case': '区分大小写', regexp: '正则', 'by word': '全词', replace: '替换', 'replace all': '全部替换',
  close: '关闭', 'Go to line': '转到行', go: '前往', 'current match': '当前匹配', 'on line': '所在行',
  'Delete character': '删除字符', 'Fold line': '折叠行', 'Unfold line': '展开行', 'Go to line:': '转到行',
  'replaced $ matches': '已替换 $ 处', 'replaced match on line $': '已替换第 $ 行的匹配',
};
const jump = (view, line, column) => {
  const pos = offsetAt(view.state.doc, line, column);
  view.dispatch({ selection: EditorSelection.cursor(pos), effects: EditorView.scrollIntoView(pos, { y: 'center' }) });
};

function sourceLocation(file) {
  const root = containingRoot(contextRoots(app.ws, file.ctx), file.path);
  const name = basename(file.path);
  const parent = file.path.slice(0, -(name.length + 1)) || '/';
  const folder = root && root !== '/' ? basename(root) + parent.slice(root.length) : parent;
  const reveal = path => () => bus.emit('files-reveal', { ...file, path });
  return h('span.file-location.code-path', { title: file.path },
    h('button.code-directory', { type: 'button', title: '在文件树中展开 ' + parent, onclick: reveal(parent) }, folder),
    h('span.code-separator', { 'aria-hidden': 'true' }, '/'),
    h('button.code-current', { type: 'button', title: '在文件树中定位 ' + file.path, onclick: reveal(file.path) }, name));
}

export class CodeView {
  constructor(pane, snapshot) {
    ensureStylesheet('code-view', asset('/css/code-view.css'));
    this.pane = pane;
    this.version = 1;
    this.format = sourceFormat(pane.edit.draft);
    this.baseline = pane.edit.draft;
    const name = sourceLanguage(pane.file.path);
    const lang = new Compartment(), indent = indentation(this.baseline, name);
    const jumpTo = (action, at) => this.navigate(action, at);
    this.label = h('button.code-position', { type: 'button', title: '转到行', onclick: () => gotoLine(this.view) });
    const wrap = h('button.code-wrap', { type: 'button', 'aria-pressed': 'false', onclick: () => {
      const enabled = wrap.getAttribute('aria-pressed') === 'false';
      wrap.setAttribute('aria-pressed', String(enabled));
      this.view.dispatch({ effects: wrapping.reconfigure(enabled ? EditorView.lineWrapping : []) });
      this.view.focus();
    } }, '自动换行');
    const wrapping = new Compartment();
    const eol = this.format.eol === '\r\n' ? 'CRLF' : this.format.eol === '\r' ? 'CR' : 'LF';
    this.footer = h('div.code-meta', h('span', name), h('span.code-encoding', (this.format.bom ? 'UTF-8 BOM' : 'UTF-8') + ' · ' + eol), h('div.fill'), wrap, this.label);
    this.toolbar = this.makeToolbar();
    const bindings = [
      { key: 'Mod-l', run: () => this.quote() },
      { key: 'Mod-Shift-f', run: () => { focusFileSearch('content'); return true; } },
      { key: 'F12', run: () => jumpTo('definition') },
      { key: 'Shift-F12', run: () => jumpTo('references') },
      { key: 'Mod-Shift-o', run: () => jumpTo('outline') },
      { key: 'Mod-t', run: () => jumpTo('symbols') },
      { key: 'Mod-p', run: () => jumpTo('files') },
      { key: 'Mod-s', run: () => { pane.save(); return true; } },
      { key: 'Mod-h', mac: 'Alt-Mod-f', run: view => this.find(true, view) },
      { key: 'Alt-ArrowLeft', mac: 'Ctrl--', run: () => jumpTo('back') },
      { key: 'Alt-ArrowRight', mac: 'Ctrl-Shift--', run: () => jumpTo('forward') },
      { key: 'Ctrl-g', run: gotoLine },
    ];
    this.view = new EditorView({
      doc: sourceBody(this.baseline),
      extensions: [
        EditorState.phrases.of(phrases), EditorState.tabSize.of(4), indentUnit.of(indent), lang.of([]), wrapping.of([]),
        EditorView.contentAttributes.of({ 'aria-label': '代码 · ' + pane.label(), spellcheck: 'false', autocorrect: 'off' }),
        lineNumbers(), highlightSpecialChars(), foldGutter(), drawSelection(), rectangularSelection(), dropCursor(),
        history(), indentOnInput(), highlightActiveLine(), highlightActiveLineGutter(), bracketMatching(),
        syntaxHighlighting(classHighlighter), search({ top: true }), highlightSelectionMatches(),
        Prec.highest(keymap.of(bindings)), keymap.of([...historyKeymap, ...searchKeymap, ...foldKeymap, ...defaultKeymap, indentWithTab]),
        EditorView.updateListener.of(update => {
          if (update.docChanged) {
            const draft = update.state.doc.eq(this.original) ? this.baseline : applySourceChanges(pane.edit.draft, update.changes, this.format);
            this.version++;
            pane.setDraft(draft);
          }
          if (update.selectionSet || update.docChanged) this.updateLabel(update.state);
          if (update.view.hasFocus && (update.selectionSet || update.docChanged || update.focusChanged)) this.changed();
        }),
        EditorView.domEventHandlers({
          mousedown: (event, view) => {
            if (event.button !== 0 || !(isMac ? event.metaKey : event.ctrlKey)) return false;
            const at = view.posAtCoords({ x: event.clientX, y: event.clientY });
            if (at == null) return false;
            event.preventDefault();
            return jumpTo('definition', at);
          },
        }),
      ],
    });
    this.original = this.view.state.doc;
    this.source = registerSource(this);
    refreshNavigation(this);
    this.updateLabel(this.view.state);
    pane.body.replaceChildren(this.view.dom, this.footer);
    pane.body.classList.add('with-code');
    if (snapshot) {
      this.jump(snapshot.line, snapshot.column);
      this.view.scrollDOM.scrollTop = snapshot.scroll;
      if (snapshot.focused) this.focus();
    }
    parser(name).then(extension => {
      if (!this.view) return;
      this.view.dispatch({ effects: lang.reconfigure(extension) });
    }).catch(e => { if (this.view) toastError('无法加载语法高亮：', e); });
  }
  makeToolbar() {
    const open = action => this.navigate(action);
    const back = h('button.icon-btn', { type: 'button', title: '返回上个位置', 'aria-label': '返回上个位置', onclick: () => open('back') }, icon('back'));
    const forward = h('button.icon-btn', { type: 'button', title: '前进', 'aria-label': '前进', onclick: () => open('forward') }, icon('chevron'));
    this.back = back; this.forward = forward;
    back.disabled = forward.disabled = true;
    const outline = h('button.code-outline', { type: 'button', title: '文件大纲', 'aria-label': '文件大纲', onclick: () => open('outline') }, icon('outline'), h('span', '大纲'));
    const more = h('button.icon-btn', { type: 'button', title: '代码操作', 'aria-label': '代码操作', 'aria-haspopup': 'menu', onclick: () => {
      const r = more.getBoundingClientRect();
      const cmd = isMac ? '⌘' : 'Ctrl+';
      contextMenu(r.left, r.bottom + 4, [
        { label: '引用到会话', key: cmd + 'L', onClick: () => this.quote() },
        '-',
        { label: '转到定义', key: 'F12', onClick: () => open('definition') },
        { label: '查找引用', key: '⇧F12', onClick: () => open('references') },
        { label: '仓库符号', key: cmd + 'T', onClick: () => open('symbols') },
        { label: '转到行…', key: 'Ctrl+G', onClick: () => gotoLine(this.view) },
        '-',
        { label: '查找和替换', key: cmd + 'F', onClick: () => this.find() },
        ...this.pane.fileActions(),
      ], { anchor: more, label: '代码操作' });
    } }, icon('more'));
    const bar = this.pane.el.querySelector('.file-bar');
    const nav = h('div.code-nav', back, forward);
    const actions = h('div.code-tools', outline, more);
    bar.prepend(nav);
    this.locationText = bar.querySelector('.file-location');
    this.path = sourceLocation(this.pane.file);
    this.locationText.replaceWith(this.path);
    bar.querySelector('.file-actions').append(actions);
    return [nav, actions];
  }
  quote() {
    clearTimeout(this.selectionTimer);
    void stageCodeContext(this.source, true);
    this.publishSelection(this.reference());
    return true;
  }
  reference() {
    const { doc, selection: { main: { from, to, empty } } } = this.view.state;
    if (to - from > 65536) return null;
    const text = doc.sliceString(from, to);
    if (text.length > 16384 && new TextEncoder().encode(text).length > 65536) return null;
    const start = positionAt(doc, from), end = positionAt(doc, to);
    const { path } = this.pane.file;
    return { path, text, dirty: this.pane.edit.dirty, language: sourceLanguage(path).toLowerCase(),
      version: this.version, hasSelection: !empty, startLine: start.line,
      endLine: !empty && end.column === 1 ? end.line - 1 : end.line, selectionEndLine: end.line,
      startCharacter: start.column - 1, endCharacter: end.column - 1 };
  }
  changed() {
    clearTimeout(this.selectionTimer);
    const hasSelection = !this.view.state.selection.main.empty;
    if (!hasSelection && !this.selected && !this.view.hasFocus) return;
    this.selectionTimer = setTimeout(() => {
      void stageCodeContext(this.source);
      this.publishSelection(this.reference());
    }, 140);
  }
  publishSelection(ref) {
    const hasText = !!ref?.text;
    if (!hasText && !this.selected) return;
    this.selected = hasText;
    const { hostID, ws, path } = this.pane.file;
    const selection = hasText
      ? { text: ref.text, startLine: ref.startLine, endLine: ref.selectionEndLine, startCharacter: ref.startCharacter, endCharacter: ref.endCharacter }
      : { text: '', startLine: 1, endLine: 1, startCharacter: 0, endCharacter: 0 };
    this.sending = (this.sending || Promise.resolve()).then(() => apiFor(hostID).codeSelection({ ws, path, ...selection }))
      .catch(err => console.warn('同步选区失败', err.message));
  }
  updateLabel(state) {
    const { line, column } = positionAt(state.doc, state.selection.main.head);
    this.label.textContent = `行 ${line}，列 ${column}`;
  }
  location(at = this.view.state.selection.main.head) {
    return { ...this.pane.file, ...positionAt(this.view.state.doc, at) };
  }
  navigate(action, at) {
    navigateSource(action, this.pane, at);
    return true;
  }
  find(replace = false, view = this.view) {
    openSearchPanel(view);
    if (replace) view.dom.querySelector('input[name=replace]')?.focus();
    return true;
  }
  goToLine() { gotoLine(this.view); }
  jump(line, column = 1) { if (line) jump(this.view, line, column); }
  focus() { refreshNavigation(this); this.view.focus(); }
  snapshot() {
    return { ...this.location(), scroll: this.view.scrollDOM.scrollTop, focused: this.view.hasFocus };
  }
  destroy() {
    clearTimeout(this.selectionTimer);
    this.publishSelection(null);
    forgetSource(this.source);
    this.pane.body.classList.remove('with-code');
    this.path.replaceWith(this.locationText);
    for (const node of this.toolbar) node.remove();
    this.view.destroy();
    this.view = null;
  }
}
