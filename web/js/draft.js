// Unsaved form content (FT54-01): what the user has typed, ticked or picked in
// a form since it was shown, and the per-kind memory of the last discarded
// dialog. Shared by modal() and (FT52-03) the settings page sections.
//
// A field counts only after the user changed it (a trusted input/change event,
// or restore()): a select the dialog fills after an API reply is not a draft.
// Its baseline is the value it had when tracking began, re-read when the user
// first focuses or presses on it, so a value set by the dialog itself after
// opening is not mistaken for the user's.

const SKIP_TYPES = new Set(['search', 'hidden', 'button', 'submit', 'reset', 'file', 'image']);

// fieldsOf lists the fields of root that hold user content, in DOM order.
// List filters (type=search), comboboxes and anything under [data-draft="off"]
// (a picker's path box, a browse query) steer the dialog; they are not content.
export function fieldsOf(root) {
  return [...root.querySelectorAll('input, textarea, select')]
    .filter((el) => !(el.tagName === 'INPUT' && SKIP_TYPES.has(el.type)) && el.getAttribute('role') !== 'combobox' && !el.closest('[data-draft="off"]'));
}

const checkable = (el) => el.tagName === 'INPUT' && (el.type === 'checkbox' || el.type === 'radio');
const valueOf = (el) => (checkable(el) ? el.checked : el.value);
function defaultOf(el) {
  if (checkable(el)) return el.defaultChecked;
  if (el.tagName === 'SELECT') { const o = [...el.options]; return (o.find((x) => x.defaultSelected) || o[0])?.value ?? ''; }
  return el.defaultValue;
}

// keysOf names each field so a later, rebuilt copy of the same form finds it:
// id, else the value of a check box or radio (a group's name may be random per
// copy), else name, else aria-label; inside a [data-draft-row="<stable id>"]
// (one row of a list the user can add to and delete from) the row id comes
// first. A field with no name, or whose name repeats, gets null: its place
// is only a position, and a position moves when a row is added or deleted
// (BG93-01), so it is never restored.
function keysOf(root, fields) {
  const keys = fields.map((el) => {
    const own = el.id || (checkable(el) ? '=' + el.value : el.name || el.getAttribute('aria-label') || '');
    if (!own) return null;
    const row = el.closest('[data-draft-row]');
    return row && root.contains(row) ? `${row.dataset.draftRow}/${own}` : own;
  });
  const n = new Map();
  for (const k of keys) if (k) n.set(k, (n.get(k) || 0) + 1);
  return keys.map((k) => (k && n.get(k) === 1 ? k : null));
}

// trackFields(root) → { dirty(), changes(), restore(changes), stop() }.
// changes() is [{ key, value }] for each changed field (passwords excluded:
// they make the form dirty but are never kept; key null: no stable name).
// restore() writes them back into the fields with the same key and fires
// input/change so the form reacts → { first, missing }: the first field
// written and how many changes had no field to go back to (dropped).
export function trackFields(root) {
  const base = new Map(); // field → baseline value
  const touched = new Set();
  for (const el of fieldsOf(root)) base.set(el, valueOf(el));
  const field = (t) => (t && !t.closest?.('[data-draft="off"]') && (base.has(t) || fieldsOf(root).includes(t)) ? t : null);
  const rebase = (e) => {
    const el = field(e.target);
    if (el && !touched.has(el)) base.set(el, valueOf(el));
  };
  const touch = (e) => {
    const el = field(e.target);
    if (!el || !e.isTrusted) return;
    if (!base.has(el)) base.set(el, defaultOf(el));
    touched.add(el);
  };
  const on = [['focusin', rebase], ['pointerdown', rebase], ['input', touch], ['change', touch]];
  for (const [t, fn] of on) root.addEventListener(t, fn, true);
  const changed = () => [...touched].filter((el) => el.isConnected !== false && root.contains(el) && !el.closest?.('[data-draft="off"]') && valueOf(el) !== base.get(el));
  return {
    dirty: () => changed().length > 0,
    changes() {
      const all = fieldsOf(root), keys = keysOf(root, all), mine = new Set(changed());
      return all.flatMap((el, i) => (mine.has(el) && el.type !== 'password' ? [{ key: keys[i], value: valueOf(el) }] : []));
    },
    restore(list) {
      const all = fieldsOf(root), keys = keysOf(root, all);
      let first = null, missing = 0;
      for (const { key, value } of list) {
        const el = key == null ? null : all[keys.indexOf(key)];
        if (!el || el.disabled || (el.tagName === 'SELECT' && ![...el.options].some((o) => o.value === value))) { missing++; continue; }
        if (checkable(el)) el.checked = value;
        else el.value = value;
        touched.add(el);
        first ||= el;
        el.dispatchEvent(new Event('input', { bubbles: true }));
        el.dispatchEvent(new Event('change', { bubbles: true }));
      }
      return { first, missing };
    },
    stop() { for (const [t, fn] of on) root.removeEventListener(t, fn, true); },
  };
}

// Last discarded content per dialog kind. Page memory only: a reload forgets it.
const drafts = new Map();
export const drafted = (key) => drafts.get(key) || null;
export function keepDraft(key, changes) { if (changes.length) drafts.set(key, changes); }
export const dropDraft = (key) => { drafts.delete(key); };
