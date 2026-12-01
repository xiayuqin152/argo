// Workspace files are independent tabs. File bodies stay in memory;
// only the source identity belongs in the existing pane layout.
import { h, icon, bus, basename, debounce, asset, ensureStylesheet } from './util.js';
import { app } from './state.js';
import { activeHostID, clientFor } from './host-client.js';
import { apiFor } from './api.js';
import { contextRoots } from './contexts.js';
import { registerPaneType, addPane, allPanes, revealPane, notePaneFocus, closePane } from './terminals.js';
import { createPaneCloseButton } from './pane-close.js';
import { readRange, lines } from './file-read.js';
import { isImage, fileURL } from './images-model.js';
import { renderFileMarkdown } from './file-markdown.js';
import { resolveDocPath } from './file-markdown-model.js';
import { prepareHTMLPreview } from './html-preview.js';
import { noteRecentFile } from './quick-open-model.js';
import { openLocalPath } from './file-links.js';
import { openExternal } from './bridge.js';
import { downloadFile } from './path-menu.js';
import { copyText } from './clipboard.js';
import { hasCap, CAP } from './caps.js';
import { toast, modal, confirmDialog } from './ui.js';

const MAX_BYTES = 1 << 20, MAX_LINES = 10000;
const MAX_HIGHLIGHTS = 2000;
// A visible tab polls its file's stamp (size + mtime); an Agent writing the
// file refreshes the preview instead of leaving stale text on screen.
const WATCH_MS = 2500;
// File panes are disposed on workspace/host navigation. Drafts share the
// page's lifetime, keyed by their original host and file, rather than the DOM.
const markdownDrafts = new Map();
window.addEventListener('beforeunload', (e) => {
  if ([...markdownDrafts.values()].some(({ edit }) => edit.dirty || edit.saving)) { e.preventDefault(); e.returnValue = ''; }
});
const PDF = (path) => /\.pdf$/i.test(path);
export const filePaneKey = (file) => `file:${file.ws}@${file.path}`;
export function openFileView(file, { focus = true, intent } = {}) {
  if (intent && !intent()) return null;
  const ctx = file.ctx || app.ui.ctx;
  if (!file.path || !ctx || file.ws !== app.wsId || file.hostID && file.hostID !== activeHostID()) {
    toast('请先切回文件所在的工作区', 'warn'); return null;
  }
  const key = filePaneKey(file);
  let pane = allPanes().find((p) => p.key === key);
  if (!pane) pane = addPane({ k: 'file', id: `${file.ws}@${file.path}`, ws: file.ws, path: file.path, terminal: file.terminal || '', session: file.session || '', engine: file.engine || '', ...(file.source ? { source: file.source } : {}), ...(file.skill ? { skill: file.skill } : {}) }, { ctx, focus });
  if (pane) {
    pane.jump(file.line);
    if (focus) { revealPane(key, { focus: true, intent }); bus.emit('file-selected', file); }
  }
  if (pane && !file.skill) noteRecentFile({ hostID: activeHostID(), ws: file.ws, path: file.path });
  return pane;
}

class FilePane {
  constructor(leaf, ctx) {
    ensureStylesheet('rich-markdown', asset('/css/rich-markdown.css'));
    ensureStylesheet('images', asset('/css/images.css'));
    this.kind = 'file'; this.id = leaf.id; this.key = 'file:' + leaf.id; this.ctx = ctx;
    this.file = { ws: leaf.ws, path: leaf.path, terminal: leaf.terminal, session: leaf.session, engine: leaf.engine, source: leaf.source, skill: leaf.skill, ctx, hostID: activeHostID() };
    this.draftKey = JSON.stringify([this.file.hostID, leaf.ws, leaf.path]);
    const parked = markdownDrafts.get(this.draftKey);
    if (parked) { this.edit = parked.edit; this.applySourceInput = parked.applySourceInput; }
    this.markdown = !leaf.skill && /\.(md|markdown)$/i.test(leaf.path); this.html = !leaf.skill && /\.html?$/i.test(leaf.path); this.source = !this.html;
    this.text = ''; this.targetLine = 0; this.disposed = false;
    this.stamp = null; this.probing = false; this.note = parked?.saveNote || ''; this.noteTimer = 0;
    this.statusEl = h('span.file-status', { role: 'status' });
    this.find = h('input.text.file-find', { type: 'search', placeholder: '在文件中查找…', 'aria-label': '在文件中查找', oninput: debounce(() => this.edit ? this.findInDraft() : this.render(), 120) });
    this.replace = h('input.text.file-replace', { placeholder: '替换为…', 'aria-label': '替换为', hidden: true });
    this.replaceButton = h('button.btn.sm', { hidden: true, onclick: () => this.replaceDraft(false) }, '替换');
    this.replaceAllButton = h('button.btn.sm', { hidden: true, onclick: () => this.replaceDraft(true) }, '全部替换');
    this.sourceButton = h('button.btn.sm', { type: 'button', hidden: !this.markdown && !this.html, onclick: () => { this.rich = false; this.source = !this.source; this.render(); } }, '查看源文');
    this.richButton = h('button.btn.sm', { type: 'button', hidden: !this.markdown, disabled: true, onclick: () => { this.rich = !this.rich; this.source = true; this.render(); } }, '所见即所得');
    this.saveButton = h('button.btn.sm.primary', { type: 'button', hidden: true, disabled: true, onclick: () => this.save() }, '保存');
    this.readonlyEl = h('span.file-readonly', '只读');
    this.conflictBar = h('div.file-conflict', { hidden: true, role: 'alert' }, h('span', '磁盘文件已更改，草稿已保留。'),
      h('button.btn.sm', { onclick: () => this.mergeDraft() }, '合并'),
      h('button.btn.sm', { onclick: () => this.overwriteDraft() }, '覆盖磁盘'),
      h('button.btn.sm', { onclick: () => this.discardDraft() }, '放弃草稿'));
    this.body = h('div.file-body', { tabindex: '0', 'aria-label': `文件 ${basename(leaf.path)}` });
    const location = leaf.skill ? `${leaf.skill.review ? '待安装版本' : '技能文件'} / ${leaf.skill.file}` : leaf.path;
    this.el = h('div.pane.file-view-pane', { dataset: { pane: this.key, file: leaf.path } },
      h('div.file-bar', h('span.file-location', { title: location }, location), this.readonlyEl,
        h('div.file-actions', this.richButton, this.sourceButton, this.saveButton,
          h('button.icon-btn', { type: 'button', title: '重新读取文件', 'aria-label': '重新读取文件', onclick: () => this.load() }, icon('refresh')),
          h('button.icon-btn', { type: 'button', title: '复制文件路径', 'aria-label': '复制文件路径', onclick: () => copyText(leaf.skill?.file || leaf.path, '已复制路径') }, icon('copy')),
          !leaf.skill ? h('button.icon-btn', { type: 'button', title: '下载文件', 'aria-label': '下载文件', onclick: () => downloadFile(this.file) }, icon('download')) : null,
          !leaf.skill && hasCap(CAP.editor) ? h('button.btn.sm', { type: 'button', onclick: () => bus.emit('open-path', this.file) }, 'VS Code') : null),
        createPaneCloseButton(() => closePane(this.key))),
      h('div.file-find-row', this.find, this.replace, this.replaceButton, this.replaceAllButton, this.statusEl), this.conflictBar, this.body);
    this.el.addEventListener('focusin', () => notePaneFocus(this.key));
    this.el.addEventListener('mousedown', () => notePaneFocus(this.key));
    this.el.addEventListener('keydown', (e) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'f') { e.preventDefault(); e.stopPropagation(); this.find.focus(); }
      if (this.edit && (e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 's') { e.preventDefault(); e.stopPropagation(); this.save(); }
    });
    if (!leaf.skill) this.watchTimer = setInterval(() => this.checkChanged(), WATCH_MS);
    if (this.edit) this.render();
    this.load();
  }
  label() { return basename(this.file.path) + (this.edit?.dirty ? ' *' : ''); }
  logo() { return icon(isImage(this.file.path) ? 'image' : 'file'); }
  status() { return null; }
  update() {}
  ensureOpen() { this.checkChanged(); }
  refit() {}
  focus() { if (this.richEditor) this.richEditor.focus(); else (this.sourceInput || this.body).focus({ preventScroll: true }); notePaneFocus(this.key); this.checkChanged(); }
  dispose({ closed = false } = {}) {
    this.disposed = true; this.ctl?.abort();
    this.clearHTMLPreview();
    clearInterval(this.watchTimer); clearTimeout(this.noteTimer);
    this.richEditor?.destroy();
    if (closed || !this.edit?.dirty && !this.edit?.saving) markdownDrafts.delete(this.draftKey);
    if (this.blob) URL.revokeObjectURL(this.blob);
  }
  jump(line) {
    this.targetLine = Number(line) || 0;
    if (this.targetLine && (this.rich || !this.source)) { this.rich = false; this.source = true; this.render(); }
    this.scrollToLine();
  }
  scrollToLine() {
    // Explicit jumps switch to source; loads preserve a later rich choice.
    if (!this.targetLine || this.rich) return;
    if (!this.source) { this.source = true; this.render(); return; }
    if (this.edit && this.sourceInput) {
      const input = this.sourceInput, start = input.value.split('\n').slice(0, this.targetLine - 1).reduce((n, line) => n + line.length + 1, 0);
      input.setSelectionRange(start, Math.min(input.value.length, start));
      input.scrollTop = Math.max(0, this.targetLine - 4) * parseFloat(getComputedStyle(input).lineHeight);
      return;
    }
    requestAnimationFrame(() => this.body.querySelector(`[data-line="${this.targetLine}"]`)?.scrollIntoView({ block: 'center' }));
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
      onExternal: (href) => openExternal(href),
    });
  }
  async load({ keepScroll = false, quiet = false } = {}) {
    if (this.edit?.saving) { this.ctl ||= new AbortController(); this.updateEditUI(); return false; }
    this.ctl?.abort(); const ctl = this.ctl = new AbortController(); this.probing = false;
    this.clearHTMLPreview();
    const diskGeneration = this.diskGeneration || 0;
    const top = keepScroll ? this.body.scrollTop : 0;
    this.statusEl.textContent = '读取中…';
    if (this.blob) { URL.revokeObjectURL(this.blob); this.blob = null; }
    try {
      if (this.markdown && !this.readonlyMarkdown) {
        try {
          const res = await apiFor(this.file.hostID).markdownContent(this.file.ws, this.file.path, ctl.signal, { conditional: {} });
          const snapshot = res && 'notModified' in res ? (this.markdownEtag = res.etag || '', res.data) : res;
          const { MarkdownEditModel, applySourceInput } = await import('./markdown-edit-model.js');
          if (this.disposed || ctl !== this.ctl || diskGeneration !== (this.diskGeneration || 0)) return false;
          this.applySourceInput = applySourceInput;
          if (this.edit) this.edit.receive(snapshot);
          else this.edit = new MarkdownEditModel(snapshot);
          this.text = this.edit.draft; this.partial = false;
          this.render(); this.scrollToLine(); if (keepScroll) this.body.scrollTop = top;
          return true;
        } catch (e) {
          if (this.disposed || ctl !== this.ctl || diskGeneration !== (this.diskGeneration || 0)) return false;
          // Temp/terminal-only paths, invalid encodings and over-size files
          // retain the existing bounded read-only viewer. Never enable saving
          // from the download route's wider authorization scope.
          if (!this.edit && (e.status === 403 || e.status === 400)) this.readonlyMarkdown = true;
          else throw e;
        }
      }
      if (!this.file.skill && isImage(this.file.path)) {
        this.find.hidden = true;
        const img = h('img.file-image', { src: fileURL(this.file), alt: this.label() });
        img.addEventListener('error', () => { this.statusEl.textContent = '图片无法读取，请检查文件是否仍存在'; });
        this.body.replaceChildren(h('div.file-image-wrap', img)); this.statusEl.textContent = ''; this.refreshStamp(); return true;
      }
      if (!this.file.skill && PDF(this.file.path)) {
        this.find.hidden = true;
        const response = await clientFor(this.file.hostID).fetch(fileURL(this.file, 'download', { leaf: true }), { signal: ctl.signal });
        if (!response.ok) throw new Error(`读取 PDF 失败（HTTP ${response.status}）`);
        const data = await response.blob();
        if (this.disposed || ctl !== this.ctl) return false;
        if (!(await data.slice(0, 5).text()).startsWith('%PDF-')) throw new Error('文件不是有效的 PDF');
        if (this.disposed || ctl !== this.ctl) return false;
        this.blob = URL.createObjectURL(new Blob([data], { type: 'application/pdf' }));
        this.body.replaceChildren(h('iframe.file-pdf', { src: this.blob, title: this.label(), sandbox: '' })); this.statusEl.textContent = ''; this.refreshStamp(); return true;
      }
      const r = await readRange(this.file, MAX_BYTES, { signal: ctl.signal });
      if (this.disposed || ctl !== this.ctl) return false;
      if (r.binary && this.file.skill) {
        this.text = `二进制 · ${r.total} 字节 · 十六进制预览（前 4096 字节）\n${r.hex}`;
        this.partial = r.total > 4096; this.render(); return true;
      }
      if (r.binary) throw new Error('此文件为二进制格式，可下载后查看');
      const all = lines(r);
      // Record readers drop an unfinished final line; a single-line text
      // preview still shows its bounded prefix instead of an empty file.
      if (!all.length && r.text) all.push(r.text);
      this.text = all.slice(0, MAX_LINES).join('\n');
      this.partial = !r.complete || all.length > MAX_LINES;
      this.render(); this.scrollToLine();
      if (keepScroll) this.body.scrollTop = top;
      this.refreshStamp();
      return true;
    } catch (e) {
      if (e.name === 'AbortError' || this.disposed || ctl !== this.ctl) return false;
      if (quiet) { this.statusEl.textContent = `文件已更新，但读取失败：${e.message}`; return false; }
      if (!this.edit) this.body.replaceChildren(h('div.file-empty', e.message));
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
      if (st) return `${st.mtime}:${st.size}`;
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
      return [res.headers.get('last-modified'), res.headers.get('content-range'), res.headers.get('content-length')].join('|');
    } catch { return null; }
  }
  refreshStamp() {
    if (this.file.skill || this.disposed) return;
    const ctl = this.ctl;
    this.probe(ctl).then((s) => { if (!this.disposed && ctl === this.ctl && s) this.stamp = s; }, () => {});
  }
  checkChanged() {
    if (this.file.skill || this.disposed || this.probing || document.hidden) return;
    if (!this.el.isConnected || this.el.offsetParent === null) return;
    const ctl = this.ctl;
    if (this.edit) {
      if (this.edit.saving) return;
      const generation = this.diskGeneration || 0;
      this.probing = true;
      apiFor(this.file.hostID).markdownContent(this.file.ws, this.file.path, ctl?.signal, { conditional: { etag: this.markdownEtag || '' } }).then((res) => {
        if (this.disposed || ctl !== this.ctl || generation !== (this.diskGeneration || 0)) return;
        if (res?.notModified) {
          if (res.etag) this.markdownEtag = res.etag;
          return;
        }
        const snapshot = res && 'notModified' in res ? (this.markdownEtag = res.etag || '', res.data) : res;
        const result = this.edit.receive(snapshot);
        if (result === 'reloaded') { this.text = this.edit.draft; this.render(); this.flash('文件已更新，已重新加载'); }
        else this.updateEditUI();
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
  flash(text) {
    this.note = text;
    clearTimeout(this.noteTimer);
    this.noteTimer = setTimeout(() => { this.note = ''; if (!this.disposed) { if (this.edit) this.updateEditUI(); else this.render(); } }, 4000);
    if (isImage(this.file.path) || PDF(this.file.path)) this.statusEl.textContent = text;
    else if (this.edit) this.updateEditUI();
    else this.render();
  }
  clearHTMLPreview() {
    this.htmlPreview?.ctl.abort(); this.htmlPreview = null;
    if (this.html && this.blob) { URL.revokeObjectURL(this.blob); this.blob = null; }
  }
  renderHTML() {
    if (!this.htmlPreview) {
      const preview = this.htmlPreview = { ctl: new AbortController(), warnings: [] };
      const current = () => !this.disposed && this.htmlPreview === preview && !this.source
        && this.file.hostID === activeHostID() && this.file.ws === app.wsId;
      this.body.replaceChildren(h('div.file-empty', '加载静态预览…'));
      prepareHTMLPreview(this.text, { ...this.file }, [...this.roots()], {
        signal: preview.ctl.signal, current, textBytes: MAX_BYTES,
      }).then(({ html, warnings }) => {
        if (!current()) return;
        preview.warnings = warnings;
        this.blob = URL.createObjectURL(new Blob([html], { type: 'text/html' }));
        // Mount once per prepared document: status updates must preserve the
        // iframe's browsing context and reading position.
        this.body.replaceChildren(h('iframe.file-html.artifact-frame', { src: this.blob, title: this.label(), sandbox: '' }));
        this.renderHTML();
      }).catch((e) => {
        if (!current() || e.name === 'AbortError') return;
        this.body.replaceChildren(h('div.file-empty', '静态预览失败，可切换源文查看'));
        this.statusEl.textContent = `预览失败：${e.message}`;
      });
    }
    this.statusEl.textContent = [this.note, this.partial ? '预览文件开头部分' : '', '静态预览（不执行脚本）', ...this.htmlPreview.warnings].filter(Boolean).join(' · ');
  }
  render() {
    if (this.disposed || !this.file.skill && (isImage(this.file.path) || PDF(this.file.path))) return;
    this.renderGeneration = (this.renderGeneration || 0) + 1;
    this.richEditor?.destroy(); this.richEditor = null; this.sourceInput = null;
    if (this.edit) { this.plainView = null; this.renderEditor(); return; }
    this.sourceButton.textContent = this.source ? (this.html ? '预览 HTML' : '预览 Markdown') : '查看源文';
    this.find.hidden = this.html && !this.source;
    if (this.html && !this.source) {
      this.plainView = null;
      // A repository's HTML never runs on Argo's origin: a blob frame with an
      // empty sandbox (no scripts, no same-origin access).
      this.renderHTML(); return;
    }
    this.clearHTMLPreview();
    const query = this.find.value.trim().toLocaleLowerCase();
    if (this.markdown && !this.source) {
      this.plainView = null;
      this.body.replaceChildren(h('article.file-markdown', ...this.renderMarkdown()));
    } else {
      if (this.plainView?.text !== this.text || this.plainView?.targetLine !== this.targetLine || this.plainView?.root.parentNode !== this.body) {
        const rows = this.text.split('\n').map((text, i) => h('div.file-line', { dataset: { line: String(i + 1) }, class: i + 1 === this.targetLine ? 'selected' : undefined },
          h('span.file-line-number', { 'aria-hidden': 'true' }, String(i + 1)), h('code', text || '​')));
        const root = h('div.file-code', ...rows);
        this.body.replaceChildren(root);
        this.plainView = { text: this.text, targetLine: this.targetLine, root, highlighted: [] };
      } else {
        for (const code of this.plainView.highlighted) code.replaceChildren(code.textContent);
        this.plainView.highlighted = [];
      }
    }
    let matches = 0, first = null;
    if (query) {
      const walker = document.createTreeWalker(this.body, NodeFilter.SHOW_TEXT), texts = [];
      while (walker.nextNode()) if (!walker.currentNode.parentElement.closest('.file-line-number')) texts.push(walker.currentNode);
      for (const node of texts) {
        const text = node.data, lower = text.toLocaleLowerCase();
        let from = 0, index = lower.indexOf(query); if (index < 0) continue;
        let fragment = null;
        while (index >= 0) {
          matches++;
          if (matches <= MAX_HIGHLIGHTS) {
            fragment ||= document.createDocumentFragment();
            const mark = h('mark', text.slice(index, index + query.length));
            fragment.append(text.slice(from, index), mark);
            first ||= mark;
            from = index + query.length;
          }
          index = lower.indexOf(query, index + query.length);
        }
        if (fragment) {
          if (this.plainView) this.plainView.highlighted.push(node.parentElement);
          fragment.append(text.slice(from)); node.replaceWith(fragment);
        }
      }
    }
    const matchStatus = matches > MAX_HIGHLIGHTS ? `共${matches}处，仅高亮前${MAX_HIGHLIGHTS}处` : `${matches} 处匹配`;
    this.statusEl.textContent = [this.note, this.partial ? '显示文件开头部分' : '', query ? matchStatus : ''].filter(Boolean).join(' · ');
    if (first) requestAnimationFrame(() => first.scrollIntoView({ block: 'center' }));
  }
  updateEditUI() {
    if (!this.edit || this.disposed) return;
    this.readonlyEl.textContent = this.edit.dirty ? '未保存' : 'Markdown';
    this.richButton.disabled = false; this.richButton.textContent = this.rich ? '源文' : '所见即所得';
    this.richButton.setAttribute('aria-pressed', String(!!this.rich));
    this.sourceButton.textContent = this.source ? '预览 Markdown' : '查看源文';
    this.saveButton.hidden = false; this.saveButton.disabled = !!this.edit.saving || !this.edit.dirty || !!this.edit.remote || this.edit.blocked;
    this.saveButton.textContent = this.edit.saving ? '保存中…' : '保存';
    this.conflictBar.hidden = !this.edit.remote;
    for (const b of this.conflictBar.querySelectorAll('button')) b.disabled = !!this.edit.saving;
    this.replace.hidden = this.replaceButton.hidden = this.replaceAllButton.hidden = false;
    this.statusEl.textContent = [this.note, this.edit.blocked ? '请在源文中解决合并冲突后保存' : this.edit.saving ? '保存中…' : this.edit.dirty ? '未保存 · ⌘/Ctrl+S 保存' : '已与磁盘同步', this.edit.recovery ? `恢复文件保留在 ${this.edit.recovery}` : ''].filter(Boolean).join(' · ');
    if (this.lastDirty !== this.edit.dirty) { this.lastDirty = this.edit.dirty; bus.emit('file-dirty'); }
  }
  rememberDraft(saveNote = '') {
    if (this.edit.dirty || this.edit.saving) markdownDrafts.set(this.draftKey, { edit: this.edit, applySourceInput: this.applySourceInput, saveNote });
    else markdownDrafts.delete(this.draftKey);
  }
  notifySaveResult(note) {
    // Navigation can replace the view while the same draft finishes saving.
    if (markdownDrafts.get(this.draftKey)?.edit === this.edit) this.rememberDraft(note);
    for (const pane of allPanes()) {
      if (pane.disposed || pane.draftKey !== this.draftKey || pane.edit !== this.edit) continue;
      pane.note = note; pane.updateEditUI();
    }
  }
  setDraft(text) { this.edit.edit(text); this.text = text; this.note = ''; this.rememberDraft(); this.updateEditUI(); }
  async renderEditor() {
    this.text = this.edit.draft; this.find.hidden = false; this.updateEditUI();
    if (this.rich) {
      const generation = this.renderGeneration;
      this.body.replaceChildren(h('div.file-empty', '加载编辑器…'));
      try {
        const { RichMarkdownEditor } = await import('./rich-markdown.js');
        if (this.disposed || generation !== this.renderGeneration) return;
        this.richEditor = new RichMarkdownEditor({ text: this.edit.draft, onChange: (text) => this.setDraft(text),
          imageURL: (src) => /^https?:\/\//i.test(src) ? src : (() => { const target = this.targetOf(src); return target ? fileURL({ ...this.file, path: target.path }) : null; })(),
          onLink: (dest) => { const target = this.targetOf(dest); if (target) this.openTarget(target); else if (/^(https?:|mailto:)/i.test(dest)) openExternal(dest); },
        });
        this.body.replaceChildren(this.richEditor.el);
      } catch (e) { if (!this.disposed && generation === this.renderGeneration) this.body.replaceChildren(h('div.file-empty', `编辑器加载失败：${e.message}。草稿仍可在源文中编辑。`)); }
    } else if (this.source) {
      this.sourceInput = h('textarea.file-source-input', { 'aria-label': 'Markdown 源文', spellcheck: 'false', oninput: () => this.setDraft(this.applySourceInput(this.edit.draft, this.sourceInput.value)) });
      this.sourceInput.value = this.text; this.body.replaceChildren(this.sourceInput);
    } else this.body.replaceChildren(h('article.file-markdown', ...this.renderMarkdown()));
  }
  findInDraft() {
    const query = this.find.value;
    const count = query ? this.edit.draft.split(query).length - 1 : 0;
    this.updateEditUI();
    if (query) {
      this.statusEl.textContent = `${count} 处匹配（区分大小写）`;
      if (this.sourceInput && count) {
        const index = this.edit.draft.indexOf(query); this.sourceInput.setSelectionRange(index, index + query.length);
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
    this.note = result.conflicts ? `${result.conflicts} 处合并冲突，请编辑标记处` : '已合并磁盘更新，请检查后保存';
    this.render();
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
      const res = await apiFor(this.file.hostID).markdownContent(this.file.ws, this.file.path, ctl.signal, { conditional: {} });
      if (!current()) return;
      const snapshot = res && 'notModified' in res ? (this.markdownEtag = res.etag || '', res.data) : res;
      edit.receive(snapshot); edit.discard();
      this.diskGeneration = generation + 1;
      this.rememberDraft(); this.render();
    } catch (e) {
      if (current() && e.name !== 'AbortError') this.statusEl.textContent = `重新读取失败：${e.message}；草稿已保留`;
    }
  }
  async save(options) {
    if (!this.edit || this.disposed || this.edit.saving) return false;
    try {
      const request = this.edit.beginSave(options); this.note = ''; this.markdownEtag = ''; this.rememberDraft(); this.updateEditUI();
      this.diskGeneration = (this.diskGeneration || 0) + 1;
      const snapshot = await apiFor(this.file.hostID).saveMarkdownContent(this.file.ws, this.file.path, request.text, request.revision);
      this.edit.saved(snapshot); this.notifySaveResult('已保存');
      return !this.edit.dirty;
    } catch (e) {
      this.edit.failed(e.body?.current, e.body?.recovery); this.notifySaveResult(`保存失败：${e.message}；草稿已保留`); return false;
    }
  }
  beforeClose() {
    if (this.closeDecision) return this.closeDecision;
    // Register before entering the modal/save path: every close entry shares
    // this decision, and a settled cancel/failure permits a fresh retry.
    let start;
    const pending = new Promise(resolve => { start = resolve; });
    const decision = pending.finally(() => { this.closeDecision = null; });
    this.closeDecision = decision;
    start(this.decideClose());
    return decision;
  }
  async decideClose() {
    if (this.edit?.saving) { toast('正在保存，请等待保存结果'); return false; }
    if (!this.edit?.dirty) return true;
    const choice = await modal({ title: `保存 ${basename(this.file.path)} 的修改？`, body: h('p', '关闭后未保存的草稿将丢弃。'), buttons: [
      { label: '继续编辑', value: 'cancel' }, { label: '放弃修改', value: 'discard', danger: true }, { label: '保存', value: 'save', primary: true },
    ] });
    return choice === 'discard' || choice === 'save' && await this.save();
  }
}
registerPaneType('file', { create: (leaf, ctx) => typeof leaf.ws === 'string' && typeof leaf.path === 'string' && leaf.path.startsWith('/') ? new FilePane(leaf, ctx) : null });
