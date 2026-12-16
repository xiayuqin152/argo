// File state is independent of the view, so switching modes, an async save,
// and an Agent's disk write use the same conflict/dirty rules.
import { diff3Merge } from '../vendor/rich-markdown/diff3.mjs';

export const hasMergeMarkers = (text) => /^(?:<<<<<<< Argo|>>>>>>> 磁盘)\r?$/m.test(text);
// A textarea normalizes line endings. Apply its one contiguous input change
// to the original draft so all surrounding CRLF/mixed endings stay untouched.
export function applySourceInput(source, value) {
  const normalized = source.replace(/\r\n?/g, '\n');
  let from = 0, oldEnd = normalized.length, newEnd = value.length;
  while (from < oldEnd && from < newEnd && normalized[from] === value[from]) from++;
  while (oldEnd > from && newEnd > from && normalized[oldEnd - 1] === value[newEnd - 1]) { oldEnd--; newEnd--; }
  const offset = (index) => {
    let i = 0, n = 0;
    while (n < index) { if (source[i] === '\r' && source[i + 1] === '\n') i++; i++; n++; }
    return i;
  };
  const eol = source.includes('\r\n') ? '\r\n' : '\n';
  return source.slice(0, offset(from)) + value.slice(from, newEnd).replace(/\n/g, eol) + source.slice(offset(oldEnd));
}
const lines = (text) => text.match(/[^\n]*\n|[^\n]+$/g) || [];
export function mergeText(base, local, remote) {
  if (local === remote || base === remote) return { text: local, conflicts: 0 };
  if (base === local) return { text: remote, conflicts: 0 };
  let conflicts = 0;
  const eol = base.includes('\r\n') ? '\r\n' : '\n';
  const section = (parts) => { const s = parts.join(''); return s && !s.endsWith('\n') ? s + eol : s; };
  const text = diff3Merge(lines(local), lines(base), lines(remote)).map((r) => {
    if (r.ok) return r.ok.join('');
    conflicts++;
    return `<<<<<<< Argo${eol}${section(r.conflict.a)}=======${eol}${section(r.conflict.b)}>>>>>>> 磁盘${eol}`;
  }).join('');
  return { text, conflicts };
}

export class TextEditModel {
  constructor(snapshot) {
    this.base = snapshot; this.draft = snapshot.text; this.remote = null; this.saving = null; this.mergeConflicts = 0; this.recovery = '';
  }
  get dirty() { return this.draft !== this.base.text; }
  get blocked() { return this.mergeConflicts > 0 && hasMergeMarkers(this.draft); }
  edit(text) { this.draft = text; if (this.mergeConflicts && !hasMergeMarkers(text)) this.mergeConflicts = 0; }
  receive(snapshot) {
    if (snapshot.revision === this.base.revision) { this.remote = null; return 'same'; }
    if (!this.dirty && !this.saving) {
      this.base = snapshot; this.draft = snapshot.text; this.remote = null; return 'reloaded';
    }
    this.remote = snapshot; return 'conflict';
  }
  discard() {
    if (this.saving) throw new Error('正在保存，请等待保存结果');
    this.base = this.remote || this.base; this.draft = this.base.text; this.remote = null; this.mergeConflicts = 0;
  }
  merge() {
    if (!this.remote) return { text: this.draft, conflicts: 0 };
    const result = mergeText(this.base.text, this.draft, this.remote.text);
    this.base = this.remote; this.remote = null; this.draft = result.text; this.mergeConflicts = result.conflicts;
    return result;
  }
  beginSave({ overwrite = false } = {}) {
    if (this.saving) throw new Error('正在保存，请等待保存结果');
    if (this.blocked) throw new Error('请先解决源文中的合并冲突标记');
    if (this.remote && !overwrite) throw new Error('磁盘文件已更改，请先合并、覆盖或放弃草稿');
    this.saving = { text: this.draft, revision: (overwrite && this.remote ? this.remote : this.base).revision };
    return this.saving;
  }
  saved(snapshot) {
    if (!this.saving) throw new Error('没有待完成的保存');
    const request = this.saving;
    this.base = snapshot; this.saving = null;
    // Keep edits entered while the request was in flight. Also keep a newer
    // watcher snapshot; a late save response must not dismiss that conflict.
    if (this.remote?.revision === snapshot.revision || this.remote?.revision === request.revision) this.remote = null;
  }
  failed(snapshot, recovery = '') { this.saving = null; if (recovery) this.recovery = recovery; if (snapshot) this.receive(snapshot); }
}
