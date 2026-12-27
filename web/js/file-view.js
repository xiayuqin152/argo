import { h, icon, bus, basename, debounce, asset, ensureStylesheet } from './util.js';
import { app } from './state.js';
import { activeHostID, clientFor } from './host-client.js';
import { apiFor } from './api.js';
import { contextRoots } from './contexts.js';
import { registerPaneType, addPane, allPanes, revealPane, notePaneFocus, closePane } from './terminals.js';
import { FileGroup } from './file-group.js';
import { createPaneCloseButton } from './pane-close.js';
import { readRange } from './file-read.js';
import { isImage, fileURL } from './images-model.js';
import { ensureMediaKey, mediaKey, mediaURL, pageKey, retryImageWithMediaKey } from './page-key.js';
import { renderFileMarkdown, extractMarkdownHeadings, renderFileInlineNodes } from './file-markdown.js';
import { resolveDocPath } from './file-markdown-model.js';
import { prepareHTMLPreview } from './html-preview.js';
import { noteRecentFile } from './quick-open-model.js';
import { openLocalPath } from './file-links.js';
import { openSystem } from './link-actions.js';
import { downloadFile } from './path-menu.js';
import { copyText } from './clipboard.js';
import { toast, confirmDialog } from './ui.js';

const MAX_BYTES = 1 << 20, MAX_LINES = 10000, MAX_HTML_MIB = 20, MAX_NOTEBOOK_MIB = 20;
const MAX_HIGHLIGHTS = 2000;
const CHUNK_LINES = 100;
const appendNode = (parent, child) => (parent.appendChild ? parent.appendChild(child) : parent.append(child));
const removeNode = (node) => (node.remove ? node.remove() : node.replaceWith());
// A visible tab polls its file's stamp; an Agent writing the
// file refreshes the preview instead of leaving stale text on screen.
const WATCH_MS = 2500;
// File panes are disposed on workspace/host navigation. Drafts share the
// page's lifetime, keyed by their original host and file, rather than the DOM.
const textDrafts = new Map();
let draftVersion = 0;

// Hidden files and other workspaces on this host can still own a draft.
// Cleanup needs only its path and edit sequence, never the document text.
export function fileDrafts(hostID) {
  const files = [];
  for (const { file, version } of textDrafts.values()) {
    if (file.hostID === hostID) files.push({ path: file.path, version });
  }
  return files;
}
window.addEventListener('beforeunload', (e) => {
  if ([...textDrafts.values()].some(({ edit }) => edit.dirty || edit.saving)) { e.preventDefault(); e.returnValue = ''; }
});
bus.on('hosts-removed', (ids) => {
  if (!Array.isArray(ids) || !ids.length) return;
  const gone = new Set(ids);
  for (const [key, { file }] of textDrafts) {
    if (gone.has(file.hostID)) textDrafts.delete(key);
  }
});
bus.on('workspace-deleted', ({ hostID, wsID } = {}) => {
  if (!wsID) return;
  const targetHost = hostID || activeHostID();
  for (const [key, { file }] of textDrafts) {
    if (file.ws === wsID && file.hostID === targetHost) textDrafts.delete(key);
  }
});
function pruneDraftWorkspaces(hostID, workspaces) {
  if (!hostID || !Array.isArray(workspaces)) return;
  const present = new Set(workspaces.map((w) => w.id));
  for (const [key, { file }] of textDrafts) {
    if (file.hostID === hostID && file.ws && !present.has(file.ws)) textDrafts.delete(key);
  }
}
bus.on('workspace-lists', () => pruneDraftWorkspaces(activeHostID(), app.workspaces));
bus.on('workspace-list-read', ({ hostID, workspaces } = {}) => pruneDraftWorkspaces(hostID, workspaces));
function liveSiblings(draftKey, exclude = null) {
  const out = [];
  for (const group of allPanes()) {
    if (group?.kind !== 'file' || group.disposed) continue;
    for (const f of group.files?.values() || []) {
      const pane = f?.doc;
      if (pane && !pane.disposed && pane !== exclude && pane.draftKey === draftKey) out.push(pane);
    }
  }
  return out;
}
const PDF = (path) => /\.pdf$/i.test(path);
function fileIdentity({ path, terminal, session, engine, source, skill }) {
  return { path, terminal, session, engine, source, skill };
}
export function openFileView(file, { focus = true, intent, pin = false, travel } = {}) {
  if (intent && !intent()) return null;
  const ctx = file.ctx || app.ui.ctx;
  if (!file.path || !ctx || file.ws !== app.wsId || file.hostID && file.hostID !== activeHostID()) {
    toast('请先切回文件所在的工作区', 'warn'); return null;
  }
  const id = `${file.ws}@${ctx}`;
  const key = 'file:' + id;
  const identity = fileIdentity(file);
  let group = allPanes().find(p => p.key === key);
  if (group && !focus) {
    if (file.preview && group.following) group.follow(identity);
    if (!file.preview) toast(basename(file.path), '', { action: { label: '查看', run: () => openFileView(file) } });
    return group;
  }
  if (!group) {
    group = addPane({ k: 'file', id, ws: file.ws, files: [identity], current: file.path, preview: pin ? undefined : file.path }, { ctx, focus: false });
  }
  if (!group) return null;
  if (!focus && file.preview) {
    // A parked follow has no document until the reader is first revealed.
    group.following = !group.activeDocument;
    return group;
  }
  const doc = group.open(identity, { pin, travel, line: file.line, column: file.column });
  if (focus) { revealPane(key, { focus: true, intent }); bus.emit('file-selected', file); }
  if (!file.skill) noteRecentFile({ hostID: activeHostID(), ws: file.ws, path: file.path });
  return doc;
}

class FilePane {
  constructor(leaf, group) {
    const ctx = group.ctx;
    this.group = group;
    ensureStylesheet('rich-markdown', asset('/css/rich-markdown.css'));
    ensureStylesheet('images', asset('/css/images.css'));
    this.key = group.key; this.ctx = ctx;
    this.file = { ws: leaf.ws, path: leaf.path, terminal: leaf.terminal, session: leaf.session, engine: leaf.engine, source: leaf.source, skill: leaf.skill, ctx, hostID: activeHostID() };
    this.draftKey = JSON.stringify([this.file.hostID, leaf.ws, leaf.path]);
    const parked = this.findExistingDraft();
    if (parked) {
      this.edit = parked.edit;
      this.applySourceInput = parked.applySourceInput;
      if (parked.textEtag) this.textEtag = parked.textEtag;
    }
    this.markdown = !leaf.skill && /\.(md|markdown|mdx)$/i.test(leaf.path);
    this.html = !leaf.skill && /\.html?$/i.test(leaf.path);
    this.notebook = !leaf.skill && /\.ipynb$/i.test(leaf.path);
    this.mermaid = !leaf.skill && /\.(mmd|mermaid)$/i.test(leaf.path);
    this.source = !this.html && !this.notebook && !this.mermaid;
    this.codeFile = !leaf.skill && !this.markdown && !isImage(leaf.path) && !PDF(leaf.path);
    this.text = ''; this.targetLine = 0; this.disposed = false;
    this.stamp = null; this.probing = false; this.note = parked?.saveNote || ''; this.noteTimer = 0;
    this.matchStatus = ''; this.plainView = null; this.markdownView = null; this.loadedLines = null;
    this.tocOpen = true; this.tocText = null;
    this.statusEl = h('span.file-status', { role: 'status' });
    const onFindInput = debounce(() => { if (!this.disposed) { this.edit ? this.findInDraft() : this.render(); } }, 120);
    this.cancelFindInput = () => onFindInput.cancel();
    this.find = h('input.text.file-find', { type: 'search', placeholder: '在文件中查找…', 'aria-label': '在文件中查找', oninput: onFindInput });
    this.replace = h('input.text.file-replace', { placeholder: '替换为…', 'aria-label': '替换为', hidden: true });
    this.replaceButton = h('button.btn.sm', { hidden: true, onclick: () => this.replaceDraft(false) }, '替换');
    this.replaceAllButton = h('button.btn.sm', { hidden: true, onclick: () => this.replaceDraft(true) }, '全部替换');
    this.tocButton = h('button.btn.sm.file-toc-toggle', { type: 'button', hidden: true, 'aria-pressed': 'true', title: '显示或隐藏文档目录', onclick: () => { this.tocOpen = !this.tocOpen; this.syncMarkdownTOC(); } }, '目录');
    this.sourceButton = h('button.btn.sm', { type: 'button', hidden: !this.markdown && !this.html && !this.notebook && !this.mermaid, onclick: () => this.showSource(!this.source) }, '查看源文');
    this.richButton = h('button.btn.sm', { type: 'button', hidden: !this.markdown, disabled: true, onclick: () => { this.rich = !this.rich; this.source = true; this.render(); } }, '所见即所得');
    this.saveButton = h('button.btn.sm.primary', { type: 'button', hidden: true, disabled: true, onclick: () => this.save() }, '保存');
    this.readonlyEl = h('span.file-readonly', '只读');
    this.conflictBar = h('div.file-conflict', { hidden: true, role: 'alert' }, h('span', '磁盘文件已更改，草稿已保留。'),
      h('button.btn.sm', { onclick: () => this.mergeDraft() }, '合并'),
      h('button.btn.sm', { onclick: () => this.overwriteDraft() }, '覆盖磁盘'),
      h('button.btn.sm', { onclick: () => this.discardDraft() }, '放弃草稿'));
    this.body = h('div.file-body', { tabindex: '0', 'aria-label': `文件 ${basename(leaf.path)}` });
    this.tocPanel = h('aside.file-toc', { hidden: true, 'aria-label': '文档目录' });
    this.bodySplit = h('div.file-body-split', this.body, this.tocPanel);
    const location = leaf.skill ? `${leaf.skill.review ? '待安装版本' : '技能文件'} / ${leaf.skill.file}` : leaf.path;
    this.el = h('div.file-view-pane', { dataset: { file: leaf.path } },
      h('div.file-bar', h('span.file-location', { title: location }, location), this.readonlyEl,
        h('div.file-actions', this.tocButton, this.richButton, this.sourceButton, this.saveButton,
          h('button.icon-btn', { type: 'button', title: '重新读取文件', 'aria-label': '重新读取文件', onclick: () => this.load() }, icon('refresh')),
          h('button.icon-btn', { type: 'button', title: '复制文件路径', 'aria-label': '复制文件路径', onclick: () => copyText(leaf.skill?.file || leaf.path, '已复制路径') }, icon('copy')),
          !leaf.skill ? h('button.icon-btn', { type: 'button', title: '下载文件', 'aria-label': '下载文件', onclick: () => downloadFile(this.file) }, icon('download')) : null),
        createPaneCloseButton(() => closePane(this.key))),
      h('div.file-find-row', this.find, this.replace, this.replaceButton, this.replaceAllButton, this.statusEl), this.conflictBar, this.bodySplit);
    this.el.addEventListener('focusin', () => notePaneFocus(this.key));
    this.el.addEventListener('mousedown', () => notePaneFocus(this.key));
    this.el.addEventListener('keydown', (e) => {
      if (e.defaultPrevented) return;
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'f') { e.preventDefault(); e.stopPropagation(); this.code ? this.code.find() : this.find.focus(); }
      if (this.edit && (e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 's') { e.preventDefault(); e.stopPropagation(); this.save(); }
    });
    if (this.edit) {
      this.ctl = new AbortController();
      this.render();
    } else if (group.preview === leaf.path) {
      // Fast navigation can replace a preview several times in one frame.
      // Start only the read that can reach the screen.
      requestAnimationFrame(() => { if (!this.disposed && !this.ctl) this.load(); });
    } else this.load();
  }
  label() { return basename(this.file.path) + (this.edit?.dirty ? ' *' : ''); }
  refit() { this.code?.view.requestMeasure(); }
  focus() { if (this.code) this.code.focus(); else if (this.richEditor) this.richEditor.focus(); else (this.sourceInput || this.body).focus({ preventScroll: true }); notePaneFocus(this.key); this.checkChanged(); }
  findExistingDraft() {
    const parked = textDrafts.get(this.draftKey);
    if (parked) return parked;
    const sib = liveSiblings(this.draftKey, this).find((p) => p.edit);
    return sib ? { edit: sib.edit, applySourceInput: sib.applySourceInput, saveNote: sib.note, textEtag: sib.textEtag } : null;
  }
  hasLiveSibling() {
    return !!this.edit && liveSiblings(this.draftKey, this).some((p) => p.edit === this.edit);
  }
  syncSiblings({ textChanged = false, note, flash = false, disk = false } = {}) {
    if (!this.edit) return;
    for (const pane of liveSiblings(this.draftKey, this)) {
      if (pane.edit !== this.edit) continue;
      pane.text = pane.edit.draft;
      if (disk) {
        pane.textEtag = this.textEtag;
        pane.diskGeneration = (pane.diskGeneration || 0) + 1;
      }
      if (textChanged) {
        if (pane.edit.blocked && pane.rich) { pane.rich = false; pane.source = true; }
        if (pane.code) pane.code.sync(pane.edit.draft);
        else if (pane.sourceInput) {
          const nextVal = pane.edit.draft.replace(/\r\n?/g, '\n');
          if (pane.sourceInput.value !== nextVal) pane.sourceInput.value = nextVal;
        } else if (pane.richEditor || !pane.source || !pane.body?.firstChild) {
          pane.render();
        }
      }
      if (flash && note !== undefined) pane.flash(note);
      else if (note !== undefined) pane.note = note;
      pane.updateEditUI();
    }
  }
  dispose({ closed = false } = {}) {
    this.disposed = true; this.ctl?.abort();
    this.cancelFindInput?.();
    this.clearHTMLPreview();
    this.plainView = null; this.markdownView = null; this.loadedLines = null;
    clearTimeout(this.noteTimer);
    this.richEditor?.destroy(); this.code?.destroy(); this.code = null;
    const survivor = this.edit ? liveSiblings(this.draftKey, this).find((p) => p.edit === this.edit) : null;
    const parked = textDrafts.get(this.draftKey);
    if (!parked || parked.edit === this.edit) {
      if (!this.edit?.dirty && !this.edit?.saving || (closed && !survivor)) textDrafts.delete(this.draftKey);
      else if (parked && survivor && parked.file === this.file) parked.file = survivor.file;
    }
    if (this.blob) URL.revokeObjectURL(this.blob);
    this.blob = null;
    this.richEditor = null;
    this.htmlText = undefined;
    this.notebookText = undefined;
    this.mermaidText = undefined;
  }
  previewToggleLabel() {
    if (!this.source) return '查看源文';
    if (this.html) return '预览 HTML';
    if (this.notebook) return '预览 Notebook';
    if (this.mermaid) return '预览流程图';
    return '预览 Markdown';
  }
  syncMarkdownTOC() {
    const showForMd = !!(this.markdown && !this.source && !this.rich && typeof extractMarkdownHeadings === 'function');
    if (!showForMd) {
      if (this.tocButton) this.tocButton.hidden = true;
      if (this.tocPanel) this.tocPanel.hidden = true;
      return;
    }
    if (this.tocText !== this.text) {
      const headings = extractMarkdownHeadings(this.text || '');
      const list = h('nav.file-toc-list',
        h('div.file-toc-head', '目录'),
        ...headings.map((hd) => h(`button.file-toc-item.file-toc-l${hd.level}`, {
          type: 'button',
          title: hd.text,
          onclick: () => this.scrollToAnchor(hd.id),
        }, ...(typeof renderFileInlineNodes === 'function' ? renderFileInlineNodes(hd.inline, { inLink: true, plainImages: true }) : [hd.text]))));
      this.tocPanel.replaceChildren(list);
      this.tocHeadings = headings;
      this.tocText = this.text;
    }
    const hasHeadings = Array.isArray(this.tocHeadings) && this.tocHeadings.length > 0;
    this.tocButton.hidden = !hasHeadings;
    this.tocButton.setAttribute('aria-pressed', String(!!this.tocOpen));
    this.tocPanel.hidden = !hasHeadings || !this.tocOpen;
  }
  syncSelectedLine() {
    const pv = this.plainView;
    if (!pv || pv.selectedLine === this.targetLine) return;
    const prev = pv.rowEls[pv.selectedLine - 1];
    if (prev) prev.className = 'file-line';
    const next = pv.rowEls[this.targetLine - 1];
    if (next) next.className = 'file-line selected';
    pv.selectedLine = this.targetLine;
  }
  showSource(source) {
    this.rich = false;
    this.source = source;
    if ((this.html || this.notebook || this.mermaid) && source && !this.edit && !this.readonlyText) {
      this.sourceButton.textContent = this.previewToggleLabel();
      // An in-flight document read will honour the latest mode when it returns.
      if (this.htmlText !== undefined || this.notebookText !== undefined || this.mermaidText !== undefined) {
        this.load({ fromPreview: true });
      }
      return;
    }
    this.render();
  }
  jump(line, column) {
    this.targetColumn = Number(column) || 1;
    this.targetLine = Number(line) || 0;
    if (this.targetLine && (this.rich || !this.source)) this.showSource(true);
    else this.syncSelectedLine();
    this.scrollToLine();
  }
  scrollToLine() {
    // Explicit jumps switch to source; loads preserve a later rich choice.
    if (!this.targetLine || this.rich) return;
    if (!this.source) { this.source = true; this.render(); return; }
    if (this.code) { this.code.jump(this.targetLine, this.targetColumn); return; }
    if (this.edit && this.sourceInput) {
      const input = this.sourceInput, val = input.value, target = this.targetLine - 1;
      let start = 0;
      for (let lineIdx = 0; lineIdx < target; lineIdx++) {
        const nl = val.indexOf('\n', start);
        if (nl < 0) { start = val.length; break; }
        start = nl + 1;
      }
      input.setSelectionRange(start, Math.min(val.length, start));
      input.scrollTop = Math.max(0, this.targetLine - 4) * parseFloat(getComputedStyle(input).lineHeight);
      return;
    }
    requestAnimationFrame(() => {
      const row = this.plainView?.root.parentNode === this.body
        ? this.plainView.rowEls[this.targetLine - 1]
        : this.body.querySelector(`[data-line="${this.targetLine}"]`);
      row?.scrollIntoView({ block: 'center' });
    });
  }
  scrollToAnchor(fragment) {
    let id = String(fragment || '');
    try { id = decodeURIComponent(id); } catch { /* keep as written */ }
    if (!id) return;
    requestAnimationFrame(() => this.body.querySelector(`[id="${CSS.escape(id)}"]`)?.scrollIntoView({ block: 'start' }));
  }
  roots() { return contextRoots(app.ws, this.ctx) || []; }
  // A local Markdown link/image resolves only inside the context's folders.
  targetOf(dest) { return resolveDocPath(this.file.path, dest, this.roots()); }
  openTarget(target) {
    if (!target) return;
    if (target.path === this.file.path) {
      if (target.line) this.jump(target.line);
      else if (target.fragment) this.scrollToAnchor(target.fragment);
      return;
    }
    openLocalPath({ ...this.file, path: target.path, line: target.line || 0 });
  }
  renderMarkdown() {
    return renderFileMarkdown(this.text, {
      imageURL: (src) => {
        const target = this.targetOf(src);
        return target ? fileURL({ ...this.file, path: target.path }) : null;
      },
      linkTarget: (dest) => this.targetOf(dest),
      onOpenLink: (target) => this.openTarget(target),
      onExternal: (href) => openSystem(href, this.file.hostID),
    });
  }
  readText(signal, etag = '') {
    const api = apiFor(this.file.hostID);
    const read = this.markdown ? api.markdownContent : api.sourceContent;
    return read(this.file.ws, this.file.path, signal, { conditional: etag ? { etag } : {} });
  }
  async load({ keepScroll = false, quiet = false, fromPreview = false } = {}) {
    if (this.edit?.saving) { this.ctl ||= new AbortController(); this.updateEditUI(); return false; }
    this.ctl?.abort(); const ctl = this.ctl = new AbortController(); this.probing = false;
    this.clearHTMLPreview();
    if (!fromPreview) {
      if (this.html) this.htmlText = undefined;
      if (this.notebook) this.notebookText = undefined;
      if (this.mermaid) this.mermaidText = undefined;
      // A large file can be replaced with an editable one at the same path.
      this.readonlyText = false;
    }
    const diskGeneration = this.diskGeneration || 0;
    const top = keepScroll ? this.body.scrollTop : 0;
    this.statusEl.textContent = '读取中…';
    if (this.blob) { URL.revokeObjectURL(this.blob); this.blob = null; }
    try {
      if (!this.readonlyText && (this.edit || this.markdown || this.codeFile && this.source)) {
        try {
          const res = await this.readText(ctl.signal);
          const { TextEditModel, applySourceInput } = await import('./text-edit-model.js');
          if (this.disposed || ctl !== this.ctl || diskGeneration !== (this.diskGeneration || 0)) return false;
          if (fromPreview && !this.source) return true;
          const snapshot = res && 'notModified' in res ? (this.textEtag = res.etag || '', res.data) : res;
          this.applySourceInput = applySourceInput;
          const hadOwnEdit = !!this.edit;
          if (!this.edit) {
            const existing = this.findExistingDraft?.();
            if (existing?.edit) this.edit = existing.edit;
          }
          const hadEdit = !!this.edit;
          const result = hadEdit ? this.edit.receive(snapshot) : (this.edit = new TextEditModel(snapshot), 'reloaded');
          this.text = this.edit.draft; this.partial = false; this.loadedLines = null; this.readOnlyCode = false;
          const modeMismatch = this.markdown
            ? (this.rich ? !this.richEditor : (this.source !== false ? !this.sourceInput : !this.markdownView))
            : (this.source !== false ? !this.code : !(this.htmlPreview || this.notebookPreview || this.mermaidPreview));
          if (!hadOwnEdit || result === 'reloaded' || !this.body.firstChild || modeMismatch) {
            this.render(); this.scrollToLine(); if (keepScroll) this.body.scrollTop = top;
          } else {
            this.updateEditUI();
          }
          if (hadEdit) this.syncSiblings?.({ textChanged: result === 'reloaded', disk: true });
          return true;
        } catch (e) {
          if (this.disposed || ctl !== this.ctl || diskGeneration !== (this.diskGeneration || 0)) return false;
          // Temp/terminal-only paths, invalid encodings and over-size files
          // retain the existing bounded read-only viewer. Never enable saving
          // from the download route's wider authorization scope.
          if (this.edit || ![400, 403, 404, 413].includes(e.status)) throw e;
          this.readonlyText = true;
          if (fromPreview) {
            this.render();
            if (this.source) this.scrollToLine();
            this.refreshStamp();
            return true;
          }
        }
      }
      if (!this.file.skill && isImage(this.file.path)) {
        if (typeof mediaKey === 'function' && typeof pageKey === 'function' && !mediaKey() && pageKey() && typeof ensureMediaKey === 'function') {
          await ensureMediaKey();
          if (this.disposed || ctl !== this.ctl) return false;
        }
        this.find.hidden = true;
        this.plainView = null; this.markdownView = null; this.loadedLines = null;
        const rawUrl = fileURL(this.file);
        const img = h('img.file-image', { src: typeof mediaURL === 'function' ? mediaURL(rawUrl) : rawUrl, alt: this.label() });
        const onFail = () => { this.statusEl.textContent = '图片无法读取，请检查文件是否仍存在'; };
        if (typeof retryImageWithMediaKey === 'function') retryImageWithMediaKey(img, rawUrl, onFail);
        else img.addEventListener('error', onFail);
        this.body.replaceChildren(h('div.file-image-wrap', img)); this.statusEl.textContent = ''; this.refreshStamp(); return true;
      }
      if (!this.file.skill && PDF(this.file.path)) {
        this.find.hidden = true;
        this.plainView = null; this.markdownView = null; this.loadedLines = null;
        const response = await clientFor(this.file.hostID).fetch(fileURL(this.file, 'download', { leaf: true }), { signal: ctl.signal });
        if (!response.ok) throw new Error(`读取 PDF 失败（HTTP ${response.status}）`);
        const data = await response.blob();
        if (this.disposed || ctl !== this.ctl) return false;
        if (!(await data.slice(0, 5).text()).startsWith('%PDF-')) throw new Error('文件不是有效的 PDF');
        if (this.disposed || ctl !== this.ctl) return false;
        this.blob = URL.createObjectURL(new Blob([data], { type: 'application/pdf' }));
        this.body.replaceChildren(h('iframe.file-pdf', { src: this.blob, title: this.label(), sandbox: '' })); this.statusEl.textContent = ''; this.refreshStamp(); return true;
      }
      const fullDoc = this.html || this.notebook;
      const maxReadBytes = this.html ? MAX_HTML_MIB << 20 : this.notebook ? MAX_NOTEBOOK_MIB << 20 : MAX_BYTES;
      const r = await readRange(this.file, maxReadBytes,
        { signal: ctl.signal, prefixBytes: fullDoc ? MAX_BYTES : undefined });
      if (this.disposed || ctl !== this.ctl) return false;
      if (r.binary && this.file.skill) {
        this.text = `二进制 · ${r.total} 字节 · 十六进制预览（前 4096 字节）\n${r.hex}`;
        this.loadedLines = null;
        this.partial = r.total > 4096; this.render(); return true;
      }
      if (r.binary) throw new Error('此文件为二进制格式，可下载后查看');
      // HTML and Jupyter Notebooks are structured documents, not line streams.
      if (this.html) {
        this.htmlText = r.complete ? r.text : null;
        if (!r.complete || r.prefix !== undefined) this.readonlyText = true;
      } else if (this.notebook) {
        this.notebookText = r.complete ? r.text : null;
        if (!r.complete || r.prefix !== undefined) this.readonlyText = true;
      } else if (this.mermaid) {
        this.mermaidText = r.complete ? r.text : null;
        if (!r.complete) this.readonlyText = true;
      }
      const all = (r.prefix ?? r.text).split(/\r?\n/, MAX_LINES + 2);
      if (all.at(-1) === '') all.pop();
      // Beyond the DOM line cap, keep the whole bounded source range.
      // Its read-only view mounts only the visible lines.
      this.readOnlyCode = this.codeFile && !this.html && !this.notebook && !this.mermaid && all.length > MAX_LINES;
      if (this.readOnlyCode) {
        this.text = r.text;
        this.loadedLines = null;
        this.partial = !r.complete;
        this.render();
        this.refreshStamp();
        return true;
      }
      const bounded = all.slice(0, MAX_LINES);
      this.text = bounded.join('\n');
      this.loadedLines = bounded.length ? { text: this.text, lines: bounded } : null;
      this.partial = !r.complete || r.prefix !== undefined || all.length > MAX_LINES;
      if ((this.html || this.notebook || this.mermaid) && this.source && !this.readonlyText) return this.load({ fromPreview: true });
      this.render(); this.scrollToLine();
      if (keepScroll) this.body.scrollTop = top;
      this.refreshStamp();
      return true;
    } catch (e) {
      if (e.name === 'AbortError' || this.disposed || ctl !== this.ctl) return false;
      if (quiet) { this.statusEl.textContent = `文件已更新，但读取失败：${e.message}`; return false; }
      // Keep an already open document usable when a refresh fails.
      if (!this.edit && !this.code) { this.plainView = null; this.markdownView = null; this.loadedLines = null; this.body.replaceChildren(h('div.file-empty', e.message)); }
      this.statusEl.textContent = `读取失败：${e.message}`;
      return false;
    }
  }
  // probe identifies the on-disk revision: /api/stat for workspace files, a
  // 1-byte HEAD through /api/download for a terminal-scoped temp file.
  async probe(ctl = this.ctl) {
    const signal = ctl?.signal;
    const stale = () => this.disposed || ctl !== this.ctl || signal?.aborted;
    if (stale()) return null;
    try {
      const st = await apiFor(this.file.hostID).stat(this.file.ws, this.file.path, signal);
      if (stale()) return null;
      if (st) return st.stamp || `${st.mtime}:${st.size}`;
    } catch (e) {
      // Outside the workspace, or gone: try the reader's own route. Cancellation
      // and a replacement load instead retire the whole probe.
      if (e.name === 'AbortError' || stale()) return null;
    }
    if (stale()) return null;
    try {
      const res = await clientFor(this.file.hostID).fetch(fileURL(this.file, 'download', { leaf: true }), {
        method: 'HEAD', headers: { Range: 'bytes=0-0' }, credentials: 'same-origin', signal,
      });
      if (stale()) return null;
      if (!res.ok && res.status !== 416) return null;
      return res.headers.get('x-loom-file-stamp') || [res.headers.get('last-modified'), res.headers.get('content-range'), res.headers.get('content-length')].join('|');
    } catch { return null; }
  }
  refreshStamp() {
    if (this.file.skill || this.disposed) return;
    const ctl = this.ctl;
    this.probe(ctl).then((s) => { if (!this.disposed && ctl === this.ctl && s) this.stamp = s; }, () => {});
  }
  checkChanged() {
    if (!this.ctl || this.file.skill || this.disposed || this.probing || document.hidden) return;
    if (!this.el.isConnected || this.el.offsetParent === null) return;
    const ctl = this.ctl;
    if (this.edit) {
      if (this.edit.saving) return;
      const generation = this.diskGeneration || 0;
      this.probing = true;
      this.readText(ctl?.signal, this.textEtag).then((res) => {
        if (this.disposed || ctl !== this.ctl || generation !== (this.diskGeneration || 0)) return;
        if (res?.notModified) {
          if (res.etag) this.textEtag = res.etag;
          if (!this.edit.remote || this.edit.dirty || this.edit.saving) return;
        }
        const snapshot = res?.notModified
          ? this.edit.remote
          : (res && 'notModified' in res ? (this.textEtag = res.etag || '', res.data) : res);
        const result = this.edit.receive(snapshot);
        if (result === 'reloaded') {
          this.text = this.edit.draft;
          this.render();
          this.flash('文件已更新，已重新加载');
          this.syncSiblings?.({ textChanged: true, note: '文件已更新，已重新加载', flash: true, disk: true });
        } else {
          this.updateEditUI();
          this.syncSiblings?.({ textChanged: false, disk: !res?.notModified });
        }
      }).catch((e) => {
        if (!this.disposed && ctl === this.ctl && e.name !== 'AbortError') this.statusEl.textContent = `磁盘检查失败：${e.message}；草稿已保留`;
      }).finally(() => { if (ctl === this.ctl) this.probing = false; });
      return;
    }
    this.probing = true;
    this.probe(ctl).then((s) => {
      if (this.disposed || ctl !== this.ctl || !s) return;
      if (this.stamp && s !== this.stamp) {
        this.stamp = s;
        this.load({ keepScroll: true, quiet: true }).then((ok) => { if (ok && !this.disposed) this.flash('文件已更新，已重新加载'); });
      } else if (!this.stamp) this.stamp = s;
    }, () => {}).finally(() => { if (ctl === this.ctl) this.probing = false; });
  }
  updateStatus() {
    if (this.disposed) return;
    if (this.edit) { this.updateEditUI(); return; }
    if (!this.file.skill && (isImage(this.file.path) || PDF(this.file.path))) { this.statusEl.textContent = this.note; return; }
    if (this.html && !this.source) {
      if (this.htmlText === null) this.statusEl.textContent = `文件超过 ${MAX_HTML_MIB} MiB 预览上限`;
      else if (this.htmlPreview) this.statusEl.textContent = [this.note, '静态预览（不执行脚本）', ...this.htmlPreview.warnings].filter(Boolean).join(' · ');
      return;
    }
    if (this.notebook && !this.source) {
      if (this.notebookText === null) this.statusEl.textContent = `Notebook 超过 ${MAX_NOTEBOOK_MIB} MiB 预览上限`;
      else if (this.notebookPreview?.error) this.statusEl.textContent = this.notebookPreview.error;
      else this.statusEl.textContent = [this.note, 'Notebook 只读预览'].filter(Boolean).join(' · ');
      return;
    }
    if (this.mermaid && !this.source) {
      if (this.mermaidText === null) this.statusEl.textContent = '流程图过大，请切换源文查看';
      else this.statusEl.textContent = [this.note, '流程图预览'].filter(Boolean).join(' · ');
      return;
    }
    this.statusEl.textContent = [this.note, this.partial && !this.readOnlyCode ? '显示文件开头部分' : '', this.matchStatus].filter(Boolean).join(' · ');
  }
  flash(text) {
    this.note = text;
    clearTimeout(this.noteTimer);
    if (text) this.noteTimer = setTimeout(() => {
      if (this.note === text) { this.note = ''; this.updateStatus(); }
    }, 3000);
    this.updateStatus();
  }
  clearHTMLPreview() {
    this.htmlPreview?.ctl.abort(); this.htmlPreview = null;
    this.notebookPreview = null;
    this.mermaidPreview = null;
  }
  async renderNotebook() {
    if (this.notebookText === undefined) {
      this.body.replaceChildren(h('div.file-empty', '读取中…'));
      this.updateStatus();
      return;
    }
    if (this.notebookText === null) {
      this.body.replaceChildren(h('div.file-empty', `Notebook 超过 ${MAX_NOTEBOOK_MIB} MiB 预览上限，可查看源文开头或下载完整文件。`));
      this.updateStatus();
      return;
    }
    const generation = this.renderGeneration;
    if (this.notebookPreview?.text === this.notebookText && this.notebookPreview.root?.parentNode === this.body) {
      this.updateStatus();
      return;
    }
    try {
      const mod = this._loadNotebookModule ? await this._loadNotebookModule() : await import('./notebook-view.js');
      if (this.disposed || generation !== this.renderGeneration || this.source) return;
      const res = mod.renderNotebookPreview(this.notebookText, {
        imageURL: (src) => {
          if (/^https?:\/\//i.test(src)) return src;
          const target = this.targetOf(src);
          return target ? fileURL({ ...this.file, path: target.path }) : null;
        },
        linkTarget: (dest) => this.targetOf(dest),
        onOpenLink: (target) => this.openTarget(target),
        onExternal: (href) => openSystem(href, this.file.hostID),
      });
      this.notebookPreview = { text: this.notebookText, root: res.root, error: res.ok ? '' : res.error };
      this.body.replaceChildren(res.root);
    } catch (err) {
      if (this.disposed || generation !== this.renderGeneration) return;
      this.notebookPreview = { text: this.notebookText, root: null, error: err.message };
      this.body.replaceChildren(h('div.file-empty', `Notebook 预览失败：${err.message}；可切换源文查看`));
    }
    this.updateStatus();
  }
  async renderMermaid() {
    if (this.mermaidText === undefined) {
      this.body.replaceChildren(h('div.file-empty', '读取中…'));
      this.updateStatus();
      return;
    }
    if (this.mermaidText === null) {
      this.body.replaceChildren(h('div.file-empty', '流程图文件过大，请切换源文查看。'));
      this.updateStatus();
      return;
    }
    const generation = this.renderGeneration;
    if (this.mermaidPreview?.text === this.mermaidText && this.mermaidPreview.root?.parentNode === this.body) {
      this.updateStatus();
      return;
    }
    try {
      const mod = this._loadMermaidModule ? await this._loadMermaidModule() : await import('./chat-mermaid.js');
      if (this.disposed || generation !== this.renderGeneration || this.source) return;
      const diagram = mod.renderChatMermaidBlock({ text: this.mermaidText }, {
        copyValue: (v, msg) => copyText(v, msg),
        flashMdCopied: () => {},
      });
      const root = h('article.file-markdown.file-mermaid-preview', diagram);
      this.mermaidPreview = { text: this.mermaidText, root };
      this.body.replaceChildren(root);
    } catch (err) {
      if (this.disposed || generation !== this.renderGeneration) return;
      this.body.replaceChildren(h('div.file-empty', `流程图渲染失败：${err.message}；可切换源文查看`));
    }
    this.updateStatus();
  }
  renderHTML() {
    if (this.htmlText === undefined) {
      this.body.replaceChildren(h('div.file-empty', '读取中…'));
      return;
    }
    if (this.htmlText === null) {
      this.body.replaceChildren(h('div.file-empty', 'HTML 过大，无法完整预览。可查看源文开头或下载完整文件。'));
    } else if (!this.htmlPreview) {
      const preview = this.htmlPreview = { ctl: new AbortController(), warnings: [] };
      const current = () => !this.disposed && this.htmlPreview === preview && !this.source
        && this.file.hostID === activeHostID() && this.file.ws === app.wsId;
      this.body.replaceChildren(h('div.file-empty', '加载静态预览…'));
      prepareHTMLPreview(this.htmlText, { ...this.file }, [...this.roots()], {
        signal: preview.ctl.signal, current, textBytes: MAX_BYTES,
      }).then(({ html, warnings }) => {
        if (!current()) return;
        preview.warnings = warnings;
        // WebKit applies the app's frame-ancestors policy to blob frames.
        // Keep one opaque sandbox per prepared document, including on status updates.
        this.body.replaceChildren(h('iframe.file-html.artifact-frame', { sandbox: '', srcdoc: html, title: this.label() }));
        this.updateStatus();
      }).catch((e) => {
        if (!current() || e.name === 'AbortError') return;
        this.body.replaceChildren(h('div.file-empty', '静态预览失败，可切换源文查看'));
        this.statusEl.textContent = `预览失败：${e.message}`;
      });
    }
    this.updateStatus();
  }
  mountAndHighlightMarkdown(rawQuery, caseSensitive = false) {
    if (this.markdownView?.text !== this.text || this.markdownView?.root.parentNode !== this.body || this.markdownView?.root.dataset?.mathFallbackReplaced === 'true') {
      const root = h('article.file-markdown', ...this.renderMarkdown());
      this.body.replaceChildren(root);
      const skipMathText = (n) => {
        for (let cur = n?.parentNode; cur && cur !== root; cur = cur.parentNode) {
          const tag = String(cur.tagName || cur.localName || '').toLowerCase();
          if (tag === 'math' || tag === 'annotation' || tag === 'annotation-xml' || tag === 'svg' || tag === 'button') return true;
          if (cur.classList?.contains?.('sv-math-block') || cur.classList?.contains?.('sv-math-inline') || cur.classList?.contains?.('sv-math-inline-display')) return true;
        }
        return false;
      };
      const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT), texts = [];
      while (walker.nextNode()) {
        if (!skipMathText(walker.currentNode)) texts.push(walker.currentNode);
      }
      const mathEls = [...(root.querySelectorAll?.('[data-tex]') || [])];
      this.markdownView = { text: this.text, root, texts, lowerTexts: null, mathEls, highlighted: [], mathHits: [] };
    } else {
      const mv = this.markdownView;
      for (let k = 0; k < mv.highlighted.length; k++) {
        const { original, parts } = mv.highlighted[k];
        if (parts.length && parts[0].parentNode) {
          parts[0].replaceWith(original);
          for (let j = 1; j < parts.length; j++) removeNode(parts[j]);
        }
      }
      mv.highlighted.length = 0;
      for (let k = 0; k < mv.mathHits.length; k++) mv.mathHits[k].classList.remove('chat-math-hit');
      mv.mathHits.length = 0;
    }
    const query = caseSensitive ? String(rawQuery || '') : String(rawQuery || '').trim().toLocaleLowerCase();
    let matches = 0, first = null;
    if (query) {
      const mv = this.markdownView;
      if (!caseSensitive && !mv.lowerTexts) {
        const lower = new Array(mv.texts.length);
        for (let i = 0; i < mv.texts.length; i++) lower[i] = mv.texts[i].data.toLocaleLowerCase();
        mv.lowerTexts = lower;
      }
      const qLen = query.length;
      for (let i = 0; i < mv.texts.length; i++) {
        const original = mv.texts[i], text = original.data;
        const hay = caseSensitive ? text : mv.lowerTexts[i];
        let index = hay.indexOf(query);
        if (index < 0) continue;
        let from = 0, parts = null;
        while (index >= 0) {
          matches++;
          if (matches <= MAX_HIGHLIGHTS) {
            parts ||= [];
            if (index > from) parts.push(document.createTextNode(text.slice(from, index)));
            const mark = document.createElement('mark');
            mark.textContent = text.slice(index, index + qLen);
            parts.push(mark);
            first ||= mark;
            from = index + qLen;
          }
          index = hay.indexOf(query, index + qLen);
        }
        if (parts && original.parentNode) {
          if (from < text.length) parts.push(document.createTextNode(text.slice(from)));
          const fragment = document.createDocumentFragment();
          for (let p = 0; p < parts.length; p++) appendNode(fragment, parts[p]);
          original.replaceWith(fragment);
          mv.highlighted.push({ original, parts });
        }
      }
      for (let i = 0; i < mv.mathEls.length; i++) {
        const mEl = mv.mathEls[i];
        if (!mEl?.parentNode) continue;
        const rawTex = String(mEl.dataset?.tex || '');
        const texHay = caseSensitive ? rawTex : rawTex.toLocaleLowerCase();
        let idx = texHay.indexOf(query);
        if (idx < 0) continue;
        while (idx >= 0) {
          matches++;
          idx = texHay.indexOf(query, idx + qLen);
        }
        mEl.classList.add('chat-math-hit');
        mv.mathHits.push(mEl);
        first ||= mEl;
      }
    }
    return { matches, first };
  }
  render() {
    if (this.disposed || !this.file.skill && (isImage(this.file.path) || PDF(this.file.path))) return;
    this.renderGeneration = (this.renderGeneration || 0) + 1;
    this.richEditor?.destroy(); this.richEditor = null; this.sourceInput = null;
    const viewState = this.code?.snapshot();
    if (this.code) { this.code.destroy(); this.code = null; }
    if (this.readOnlyCode) {
      this.syncMarkdownTOC();
      this.readonlyEl.textContent = this.partial ? '只读 · 前 1 MiB' : '只读';
      this.find.hidden = true;
      this.plainView = null;
      this.matchStatus = '';
      this.updateStatus();
      this.renderCode(viewState);
      return;
    }
    if (this.edit && !this.markdown) {
      this.syncMarkdownTOC();
      this.text = this.edit.draft;
      this.updateEditUI();
      if (this.source) {
        this.htmlText = undefined;
        this.notebookText = undefined;
        this.mermaidText = undefined;
        this.clearHTMLPreview();
        this.renderCode(viewState);
      } else if (this.notebook) {
        if (this.notebookText !== this.text) this.clearHTMLPreview();
        this.notebookText = this.text;
        void this.renderNotebook();
      } else if (this.mermaid) {
        if (this.mermaidText !== this.text) this.clearHTMLPreview();
        this.mermaidText = this.text;
        void this.renderMermaid();
      } else {
        if (this.htmlText !== this.text) this.clearHTMLPreview();
        this.htmlText = this.text;
        this.renderHTML();
      }
      return;
    }
    if (this.edit) { this.plainView = null; this.loadedLines = null; this.renderEditor(); return; }
    this.sourceButton.textContent = this.previewToggleLabel();
    this.readonlyEl.textContent = '只读';
    this.find.hidden = (this.html || this.notebook || this.mermaid) && !this.source;
    if (this.html && !this.source) {
      this.syncMarkdownTOC();
      this.plainView = null; this.markdownView = null; this.matchStatus = '';
      this.renderHTML(); return;
    }
    if (this.notebook && !this.source) {
      this.syncMarkdownTOC();
      this.plainView = null; this.markdownView = null; this.matchStatus = '';
      void this.renderNotebook(); return;
    }
    if (this.mermaid && !this.source) {
      this.syncMarkdownTOC();
      this.plainView = null; this.markdownView = null; this.matchStatus = '';
      void this.renderMermaid(); return;
    }
    this.clearHTMLPreview();
    this.syncMarkdownTOC();
    const query = this.find.value.trim().toLocaleLowerCase();
    let matches = 0, first = null;
    if (this.markdown && !this.source) {
      this.plainView = null;
      const res = this.mountAndHighlightMarkdown(query, false);
      matches = res.matches;
      first = res.first;
    } else {
      this.markdownView = null;
      if (this.plainView?.text !== this.text || this.plainView?.root.parentNode !== this.body) {
        const root = document.createElement('div');
        root.className = 'file-code';
        const fileLines = this.loadedLines?.text === this.text ? this.loadedLines.lines : this.text.split('\n');
        const n = fileLines.length;
        const rowEls = new Array(n);
        const codeEls = new Array(n);
        const chunked = n > CHUNK_LINES;
        let container = root;
        for (let i = 0; i < n; i++) {
          if (chunked && i % CHUNK_LINES === 0) {
            container = document.createElement('div');
            container.className = 'file-chunk';
            const remaining = n - i;
            if (remaining < CHUNK_LINES) container.style.containIntrinsicBlockSize = `auto ${remaining * 20}px`;
            appendNode(root, container);
          }
          const row = document.createElement('div');
          row.className = i + 1 === this.targetLine ? 'file-line selected' : 'file-line';
          row.dataset.line = String(i + 1);
          const num = document.createElement('span');
          num.className = 'file-line-number';
          num.setAttribute('aria-hidden', 'true');
          num.textContent = String(i + 1);
          const code = document.createElement('code');
          code.textContent = fileLines[i] || '​';
          appendNode(row, num);
          appendNode(row, code);
          appendNode(container, row);
          rowEls[i] = row;
          codeEls[i] = code;
        }
        this.body.replaceChildren(root);
        this.plainView = { text: this.text, root, lines: fileLines, lowerLines: null, rowEls, codeEls, highlighted: [], selectedLine: this.targetLine };
      } else {
        this.syncSelectedLine();
        const pv = this.plainView;
        for (let k = 0; k < pv.highlighted.length; k++) {
          const idx = pv.highlighted[k];
          pv.codeEls[idx].textContent = pv.lines[idx] || '​';
        }
        pv.highlighted.length = 0;
      }
      if (query) {
        const pv = this.plainView;
        if (!pv.lowerLines) {
          const lower = new Array(pv.lines.length);
          for (let i = 0; i < pv.lines.length; i++) lower[i] = pv.lines[i].toLocaleLowerCase();
          pv.lowerLines = lower;
        }
        const qLen = query.length;
        for (let i = 0; i < pv.lines.length; i++) {
          const lower = pv.lowerLines[i];
          let index = lower.indexOf(query);
          if (index < 0) continue;
          const text = pv.lines[i];
          let from = 0, fragment = null;
          while (index >= 0) {
            matches++;
            if (matches <= MAX_HIGHLIGHTS) {
              fragment ||= document.createDocumentFragment();
              const mark = document.createElement('mark');
              mark.textContent = text.slice(index, index + qLen);
              fragment.append(text.slice(from, index), mark);
              first ||= mark;
              from = index + qLen;
            }
            index = lower.indexOf(query, index + qLen);
          }
          if (fragment) {
            fragment.append(text.slice(from));
            pv.codeEls[i].childNodes[0].replaceWith(fragment);
            pv.highlighted.push(i);
          }
        }
      }
    }
    this.matchStatus = query ? (matches > MAX_HIGHLIGHTS ? `共${matches}处，仅高亮前${MAX_HIGHLIGHTS}处` : `${matches} 处匹配`) : '';
    this.updateStatus();
    if (first) requestAnimationFrame(() => first.scrollIntoView({ block: 'center' }));
  }
  updateEditUI() {
    if (!this.edit || this.disposed) return;
    const draft = this.edit;
    const status = draft.blocked ? '请在源文中解决合并冲突后保存' : draft.saving ? '保存中…' : draft.dirty ? '未保存 · ⌘/Ctrl+S 保存' : '已与磁盘同步';
    if (this.markdown) {
      this.readonlyEl.textContent = draft.dirty ? '未保存' : 'Markdown';
      this.richButton.disabled = false; this.richButton.textContent = this.rich ? '源文' : '所见即所得';
      this.richButton.setAttribute('aria-pressed', String(!!this.rich));
      this.replace.hidden = this.replaceButton.hidden = this.replaceAllButton.hidden = false;
    } else {
      this.readonlyEl.hidden = true;
      this.find.hidden = true;
    }
    this.sourceButton.textContent = this.previewToggleLabel();
    this.saveButton.hidden = !this.markdown && (!!draft.remote || !draft.dirty && !draft.saving);
    this.saveButton.disabled = !!draft.saving || !draft.dirty || !!draft.remote || draft.blocked;
    this.saveButton.textContent = draft.saving ? '保存中…' : '保存';
    this.conflictBar.hidden = !draft.remote;
    for (const b of this.conflictBar.querySelectorAll('button')) b.disabled = !!draft.saving;
    const recovery = draft.recovery ? `恢复文件保留在 ${draft.recovery}` : '';
    const note = this.markdown || draft.blocked ? status : '';
    this.statusEl.textContent = [draft.remote && !this.markdown ? '' : this.note, note, recovery].filter(Boolean).join(' · ');
    if (this.lastDirty !== draft.dirty) {
      const changed = this.lastDirty !== undefined || draft.dirty;
      this.lastDirty = draft.dirty;
      if (changed) this.group.changed(this);
    }
  }
  rememberDraft(saveNote = '') {
    if (this.edit.dirty || this.edit.saving) textDrafts.set(this.draftKey, { file: this.file, version: ++draftVersion, edit: this.edit, applySourceInput: this.applySourceInput, saveNote });
    else textDrafts.delete(this.draftKey);
  }
  notifySaveResult(note, { reloaded = false, transient = false } = {}) {
    // Navigation can replace the view while the same draft finishes saving.
    if (textDrafts.get(this.draftKey)?.edit === this.edit) this.rememberDraft(note);
    for (const pane of [this, ...liveSiblings(this.draftKey, this)]) {
      if (pane.disposed || pane.edit !== this.edit) continue;
      if (reloaded) {
        pane.text = pane.edit.draft;
        if (pane.code) pane.code.sync(pane.edit.draft);
        else pane.render();
      }
      if (transient || reloaded) pane.flash(note);
      else { pane.note = note; pane.updateEditUI(); }
    }
  }
  setDraft(text) {
    this.edit.edit(text);
    this.text = text;
    this.note = '';
    this.rememberDraft();
    this.updateEditUI();
    this.syncSiblings({ textChanged: true, note: '' });
  }
  async renderCode(viewState) {
    const generation = this.renderGeneration;
    this.body.replaceChildren(h('div.file-empty', '正在打开…'));
    try {
      const { CodeView } = await import('./code-view.js');
      if (this.disposed || generation !== this.renderGeneration) return;
      const focus = document.activeElement === this.body;
      this.code = new CodeView(this, viewState);
      if (!viewState) this.code.jump(this.targetLine, this.targetColumn);
      if (focus) this.code.focus();
    } catch (err) {
      if (this.disposed || generation !== this.renderGeneration) return;
      this.body.replaceChildren(h('div.file-empty', '代码无法显示：' + err.message));
    }
  }
  fileActions() {
    const pin = this.group.preview === this.file.path ? [{ label: '保留此文件', onClick: () => this.group.pin(this.file.path) }] : [];
    return ['-', ...pin, { label: '在文件树中定位', onClick: () => bus.emit('files-reveal', this.file) },
      { label: '重新读取', onClick: () => this.load() },
      { label: '复制文件路径', onClick: () => copyText(this.file.path, '已复制路径') },
      { label: '下载文件', onClick: () => downloadFile(this.file) }];
  }
  async renderEditor() {
    this.text = this.edit.draft; this.find.hidden = false; this.updateEditUI();
    this.syncMarkdownTOC();
    if (this.rich) {
      this.markdownView = null;
      const generation = this.renderGeneration;
      this.body.replaceChildren(h('div.file-empty', '加载编辑器…'));
      try {
        const { RichMarkdownEditor } = await import('./rich-markdown.js');
        if (this.disposed || generation !== this.renderGeneration) return;
        const editor = new RichMarkdownEditor({ text: this.edit.draft, onChange: (text) => { if (!this.disposed && this.richEditor === editor) this.setDraft(text); },
          imageURL: (src) => /^https?:\/\//i.test(src) ? src : (() => { const target = this.targetOf(src); return target ? fileURL({ ...this.file, path: target.path }) : null; })(),
          onLink: (dest) => { const target = this.targetOf(dest); if (target) this.openTarget(target); else if (/^(https?:|mailto:)/i.test(dest)) openSystem(dest, this.file.hostID); },
        });
        this.richEditor = editor;
        this.body.replaceChildren(editor.el);
      } catch (e) { if (!this.disposed && generation === this.renderGeneration) this.body.replaceChildren(h('div.file-empty', `编辑器加载失败：${e.message}。草稿仍可在源文中编辑。`)); }
    } else if (this.source) {
      this.markdownView = null;
      this.sourceInput = h('textarea.file-source-input', { 'aria-label': 'Markdown 源文', spellcheck: 'false', oninput: () => this.setDraft(this.applySourceInput(this.edit.draft, this.sourceInput.value)) });
      this.sourceInput.value = this.text; this.body.replaceChildren(this.sourceInput);
    } else {
      const q = this.find.value.trim().toLocaleLowerCase();
      const { matches, first } = this.mountAndHighlightMarkdown(q, false);
      if (q) {
        this.statusEl.textContent = matches > MAX_HIGHLIGHTS ? `共${matches}处，仅高亮前${MAX_HIGHLIGHTS}处` : `${matches} 处匹配`;
        if (first) requestAnimationFrame(() => first.scrollIntoView({ block: 'center' }));
      }
    }
  }
  findInDraft() {
    const query = this.find.value;
    if (this.markdown && !this.rich && !this.source) {
      this.text = this.edit.draft;
      this.updateEditUI();
      const q = query.trim().toLocaleLowerCase();
      const { matches, first } = this.mountAndHighlightMarkdown(q, false);
      if (q) {
        this.statusEl.textContent = matches > MAX_HIGHLIGHTS ? `共${matches}处，仅高亮前${MAX_HIGHLIGHTS}处` : `${matches} 处匹配`;
        if (first) requestAnimationFrame(() => first.scrollIntoView({ block: 'center' }));
      }
      return;
    }
    const count = query ? this.edit.draft.split(query).length - 1 : 0;
    this.updateEditUI();
    if (query) {
      this.statusEl.textContent = `${count} 处匹配（区分大小写）`;
      if (this.sourceInput && count) {
        const index = this.sourceInput.value.indexOf(query);
        if (index >= 0) this.sourceInput.setSelectionRange(index, index + query.length);
      }
    }
    this.richEditor?.highlight(query);
  }
  replaceDraft(all) {
    const query = this.find.value;
    if (!query) return;
    const next = all ? this.edit.draft.split(query).join(this.replace.value) : this.edit.draft.replace(query, () => this.replace.value);
    if (next !== this.edit.draft) { this.setDraft(next); this.render(); }
    this.findInDraft();
  }
  mergeDraft() {
    if (this.edit.saving) return;
    const result = this.edit.merge(); this.rich = false; this.source = true;
    this.rememberDraft();
    const note = result.conflicts ? `${result.conflicts} 处合并冲突，请编辑标记处` : '已合并磁盘更新，请检查后保存';
    this.note = note;
    this.render();
    this.syncSiblings({ textChanged: true, note });
  }
  async overwriteDraft() {
    if (!this.edit || this.disposed || this.edit.saving) return false;
    const edit = this.edit, { hostID, ws, path } = this.file;
    const baseRevision = edit.base.revision, remoteRevision = edit.remote?.revision;
    if (!await confirmDialog('覆盖磁盘文件？', '使用当前草稿替换已看到的磁盘版本。若磁盘再次变化，保存会再次提示冲突。', { ok: '覆盖磁盘', danger: true })) return false;
    // The dialog authorizes this file and the versions observed before it
    // opened; polling must not silently advance that authorization.
    if (this.disposed || this.edit !== edit || this.file.hostID !== hostID || this.file.ws !== ws || this.file.path !== path
        || edit.base.revision !== baseRevision || edit.remote?.revision !== remoteRevision) {
      toast('文件或磁盘版本已变化，本次未覆盖。草稿已保留，请重新查看并确认。', 'warn');
      return false;
    }
    return this.save({ overwrite: true });
  }
  async discardDraft() {
    if (!this.edit || this.disposed || this.edit.saving) return;
    const edit = this.edit, ctl = this.ctl, draft = edit.draft, generation = this.diskGeneration || 0;
    const current = () => !this.disposed && this.edit === edit && ctl === this.ctl && !ctl.signal.aborted
      && !edit.saving && edit.draft === draft && generation === (this.diskGeneration || 0);
    if (!await confirmDialog('放弃草稿？', '重新载入磁盘文件，当前未保存的修改将丢弃。', { ok: '放弃草稿', danger: true }) || !current()) return;
    // Read the latest disk version, but only discard the draft confirmed by
    // this pane. Navigation, reload, typing and saving retire that decision.
    try {
      const res = await this.readText(ctl.signal);
      if (!current()) return;
      const snapshot = res && 'notModified' in res ? (this.textEtag = res.etag || '', res.data) : res;
      edit.receive(snapshot); edit.discard();
      this.diskGeneration = generation + 1;
      this.rememberDraft(); this.render();
      this.syncSiblings({ textChanged: true, note: '', disk: true });
    } catch (e) {
      if (current() && e.name !== 'AbortError') this.statusEl.textContent = `重新读取失败：${e.message}；草稿已保留`;
    }
  }
  async save(options) {
    if (!this.edit || this.disposed || this.edit.saving) return false;
    if (!this.edit.dirty && !options?.overwrite) return !this.edit.remote && !this.edit.blocked;
    try {
      const request = this.edit.beginSave(options); this.note = ''; this.textEtag = ''; this.rememberDraft(); this.updateEditUI();
      this.diskGeneration = (this.diskGeneration || 0) + 1;
      this.syncSiblings({ note: '', disk: true });
      const api = apiFor(this.file.hostID);
      const save = this.markdown ? api.saveMarkdownContent : api.saveSourceContent;
      const snapshot = await save(this.file.ws, this.file.path, request.text, request.revision);
      this.edit.saved(snapshot); this.notifySaveResult('已保存', { transient: true });
      return !this.edit.dirty;
    } catch (e) {
      const prevBase = this.edit.base;
      this.edit.failed(e.body?.current, e.body?.recovery);
      const reloaded = this.edit.base !== prevBase;
      const note = reloaded && !e.body?.recovery ? '文件已更新，已重新加载' : `保存失败：${e.message}；草稿已保留`;
      this.notifySaveResult(note, { reloaded });
      return false;
    }
  }
}
registerPaneType('file', {
  create(leaf, ctx) {
    if (leaf.ws !== app.wsId || !Array.isArray(leaf.files) || !leaf.files.length ||
        !leaf.files.every(f => typeof f?.path === 'string' && f.path.startsWith('/'))) return null;
    const group = new FileGroup(leaf, ctx, (file, parent) => new FilePane({ ...file, ws: leaf.ws }, parent));
    group.watchTimer = setInterval(() => group.activeDocument?.checkChanged(), WATCH_MS);
    // A parked draft must participate in a close even before its tab is shown.
    for (const [path, file] of group.files) {
      if (textDrafts.has(JSON.stringify([activeHostID(), leaf.ws, path]))) {
        file.doc = group.create(file, group);
        group.el.append(file.doc.el);
        file.doc.el.hidden = path !== group.current;
      }
    }
    if (group.activeDocument) group.paint();
    return group;
  },
});
