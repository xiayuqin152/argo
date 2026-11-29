import { codeMention } from './linkage.js';
import { redactText } from './redact.js';

const scopeKey = (s) => JSON.stringify([s.ws, s.context, s.terminal, s.run]);
const editorKey = (s, source) => JSON.stringify([s.ws, source?.tabID || s.context]);
// The reference a chip names: the same path and range is the same reference
// even when the buffer version moves on.
const referenceKey = (e) => JSON.stringify([e.ref?.path, e.mode, e.mode === 'selection' ? e.ref.startLine : 0, e.mode === 'selection' ? e.ref.endLine : 0]);
const signature = (m) => JSON.stringify([m.window, m.path, m.version || 0, !!m.hasSelection, m.startLine, m.endLine, m.selectionEndLine, m.startCharacter || 0, m.endCharacter || 0]);
// Only a real non-empty selection (or non-empty selected text) stages a
// draft automatically. Opening or focusing a file is not a reference.
export const hasRealSelection = (m) => !!m?.hasSelection || !!m?.text && m.startLine > 0;

// One message carries at most this many references (AG-05).
export const MAX_CODE_CONTEXTS = 5;

// Pending references live only in memory and belong to one workspace, editor
// context and managed Agent. Clipboard history is deliberately a separate state.
// entries holds the one live reference per Agent (it follows the editor's
// selection); pins holds earlier explicit references the user kept (AG-05).
export class CodeContexts {
  entries = new Map();
  editors = new Map();
  dismissed = new Map();
  displaced = [];
  pins = new Map(); // scope key -> [{...entry, scope, key: unique, text}]
  #seq = 0;

  bound(source, msg) {
    return [...this.entries.values()].find(e => e.source?.ws === source.ws && e.source?.tabID === source.tabID && e.signature === signature(msg)) || null;
  }

  // stage puts msg in as scope's live reference. Explicit references it
  // removes are left in this.displaced for the caller to keep as pins.
  stage(scope, msg, explicit = false, source = null) {
    this.displaced = [];
    const ek = editorKey(scope, source), key = scopeKey(scope);
    if (!msg?.path || !msg.path.startsWith('/') || /[\x00-\x1f\x7f]/.test(msg.path)) { this.invalidate(scope.ws, scope.context); return null; }
    const ref = { ...msg, hasSelection: hasRealSelection(msg) };
    const sig = signature(ref);
    this.editors.set(ek, ref);
    // A file or selection change invalidates another Agent's pending snapshot.
    for (const [k, entry] of this.entries) {
      if (entry.ws === scope.ws && editorKey(entry, entry.source) === ek && k !== key) {
        if (!explicit && entry.signature === sig) return entry;
        if (entry.active === false) this.displaced.push(entry);
        this.entries.delete(k);
      }
    }
    const old = this.entries.get(key);
    if (!explicit && this.dismissed.get(key) === sig) return null;
    // A passive file open/focus without a real non-empty selection never
    // attaches the whole file. Whole files come from an explicit send
    // (Cmd+L / Explorer) or the existing drag/upload path.
    if (!ref.hasSelection && !explicit) {
      if (old?.mode === 'file' && old.ref.path === ref.path) {
        if (old.signature === sig) return old;
        const next = { ...old, ref, signature: sig, active: false };
        this.entries.set(key, next);
        return next;
      }
      if (old?.active === false) this.displaced.push(old);
      if (old) this.entries.delete(key);
      return null;
    }
    if (old?.signature === sig && !explicit) return old;
    const entry = { ...scope, source, key, ref, mode: ref.hasSelection ? 'selection' : 'file', signature: sig, active: !explicit };
    if (this.displaces(old, entry)) this.displaced.push(old);
    this.entries.set(key, entry);
    this.dismissed.delete(key);
    return entry;
  }
  get(scope) { return this.entries.get(scopeKey(scope)) || null; }
  // editorFor is the most recent editor message of one editor source (a
  // passive file open is recorded even when it stages no live reference), so
  // a recipe's {file}/{selection} can read the file the user is looking at.
  editorFor(source) {
    return source ? this.editors.get(editorKey(source, source)) || null : null;
  }
  // AG-05 pins. An explicit reference (⌘L / Explorer) that gets displaced —
  // by a passive selection or another explicit one — is kept instead of
  // dropped: it moves to its Agent's pin list, in order. A pin starts
  // pending (text null) while its selection-independent snapshot is taken.
  pinned(scope) { return [...(this.pins.get(scopeKey(scope)) || [])]; }
  // displaces reports whether replacing old by next should keep old as a pin:
  // old was added explicitly and next is another reference (not an update of
  // the same path/range).
  displaces(old, next) {
    return !!old && !!next && old !== next && old.active === false && referenceKey(old) !== referenceKey(next);
  }
  count(scope) { return (this.pins.get(scopeKey(scope))?.length || 0) + (this.get(scope) ? 1 : 0); }
  // pin appends entry (no longer live) as a pending pin. → the pin, or null
  // when the Agent already carries MAX_CODE_CONTEXTS references.
  pin(entry) {
    const list = this.pins.get(entry.key) || [];
    if (list.length >= MAX_CODE_CONTEXTS - 1) return null; // room is left for the live one
    const pinned = { ...entry, scope: entry.key, key: entry.key + '#' + ++this.#seq, text: null, pinned: true };
    this.pins.set(entry.key, [...list, pinned]);
    return pinned;
  }
  // addQuote appends a ready quote (U158 terminal output, B-05 web page) to
  // scope's list, after the earlier references; it shares their chips, their
  // limit and their send. → the entry, or null when the list is full.
  addQuote(scope, quote) {
    const key = scopeKey(scope);
    const list = this.pins.get(key) || [];
    if (list.length >= MAX_CODE_CONTEXTS - (this.entries.get(key) ? 1 : 0) || !quote?.text) return null;
    const pinned = { ...scope, key: key + '#' + ++this.#seq, scope: key, quote, text: quote.text, pinned: true };
    this.pins.set(key, [...list, pinned]);
    return pinned;
  }
  // settle fills a pending pin's reference text; false when it was removed.
  settle(pinned, text) {
    const cur = this.pins.get(pinned?.scope)?.find((x) => x.key === pinned.key);
    if (!cur || !text) return false;
    cur.text = text;
    return true;
  }
  unpin(pinned) {
    const list = this.pins.get(pinned?.scope);
    if (!list) return false;
    const next = list.filter((x) => x.key !== pinned.key);
    if (next.length === list.length) return false;
    if (next.length) this.pins.set(pinned.scope, next); else this.pins.delete(pinned.scope);
    return true;
  }
  // move gives a pending reference — the live one, a pin or a quote — to
  // another Agent (AG-12), at the end of that Agent's list. The live
  // reference becomes the other Agent's live one when it has none, else a
  // pin. → the moved entry, or null (gone, same Agent, or that list is full).
  move(entry, scope) {
    const to = scopeKey(scope);
    if (!entry || to === (entry.scope || entry.key)) return null;
    const live = !entry.pinned && this.current(entry);
    if (!live && !this.isPinned(entry)) return null;
    const list = this.pins.get(to) || [];
    const hasLive = !!this.entries.get(to);
    if (list.length + (hasLive ? 1 : 0) >= MAX_CODE_CONTEXTS) return null;
    const { ws, context, terminal, run } = scope;
    let moved;
    if (live && !hasLive) {
      moved = { ...entry, ws, context, terminal, run, key: to };
      this.entries.delete(entry.key);
      this.entries.set(to, moved);
      return moved;
    }
    moved = { ...entry, ws, context, terminal, run, scope: to, key: to + '#' + ++this.#seq, pinned: true };
    if (live) this.entries.delete(entry.key); else this.unpin(entry);
    this.pins.set(to, [...list, moved]);
    return moved;
  }
  isPinned(pinned) { return !!this.pins.get(pinned?.scope)?.some((x) => x.key === pinned.key); }
  current(entry) { return !!entry && this.entries.get(entry.key) === entry; }
  clear(entry) {
    if (!this.current(entry)) return;
    this.entries.delete(entry.key);
    this.dismissed.set(entry.key, entry.signature);
  }
  invalidate(ws, context) {
    for (const [key, entry] of this.entries) if (!ws || entry.ws === ws && (!context || entry.context === context)) this.entries.delete(key);
    // Quotes do not depend on an editor source; they stay with their Agent.
    for (const [key, list] of this.pins) {
      if (ws && (list[0]?.ws !== ws || context && list[0]?.context !== context)) continue;
      const kept = list.filter((x) => x.quote);
      if (kept.length) this.pins.set(key, kept); else this.pins.delete(key);
    }
    for (const [key] of this.editors) { const [w, c] = JSON.parse(key); if (!ws || w === ws && (!context || c === context)) this.editors.delete(key); }
    for (const [key] of this.dismissed) { const [w, c] = JSON.parse(key); if (!ws || w === ws && (!context || c === context)) this.dismissed.delete(key); }
  }
}

// contextReference is the compact @path#L-L mention (plus the unsaved-buffer
// snapshot it was taken from). code: the selected text to send with it, for
// a CLI that does not read a mention itself (AG-22: Codex 0.163 sends
// "@calc.py#12-14" to the model as bare text; Claude Code reads the file).
export function contextReference(snapshot, cwd, snapshotPath, code = '') {
  code = redactText(code);
  const range = snapshot.mode === 'selection' ? { startLine: snapshot.startLine, endLine: snapshot.endLine } : {};
  let ref = codeMention({ path: snapshot.path, cwd, ...range });
  if (snapshot.dirty) {
    if (!snapshotPath) throw new Error('缺少未保存的编辑器快照');
    ref += '（未保存快照：' + codeMention({ path: snapshotPath, cwd, ...range }) + '）';
  }
  if (snapshot.mode !== 'selection' || !code) return ref;
  const fence = '`'.repeat(Math.max(3, ...[...code.matchAll(/`+/g)].map((m) => m[0].length + 1)));
  return `${ref}\n${fence}${snapshot.language || ''}\n${code.replace(/\n$/, '')}\n${fence}`;
}
// Which CLIs need the code itself next to a mention.
export const needsCodeText = (engine) => engine !== 'claude';
export const withCodeContext = (prompt, reference) => reference ? (prompt ? prompt + '\n\n' : '') + reference : prompt;
// Several references go one per line, in the order they were added.
export const joinCodeContexts = (texts) => texts.filter(Boolean).join('\n');
export const matchesCodeSelection = (entry, selection) => entry?.mode === 'selection' && entry.signature === signature({ ...selection, hasSelection: true });
