// FT65-02: may this page be released? Run by the shell with
// callAsyncJavaScript in the page world of the main frame, as a function body.
// A page asks to keep the user the way a real navigation would see it (a
// cancelled or message-carrying beforeunload), or a field differs from its
// default value. Returns {unsaved, x, y}; the shell keeps a page that throws.
let unsaved = false;
try {
  let e;
  try { e = document.createEvent('BeforeUnloadEvent'); e.initEvent('beforeunload', false, true); }
  catch (_) { e = new Event('beforeunload', { cancelable: true }); }
  window.dispatchEvent(e);
  unsaved = e.defaultPrevented || (typeof e.returnValue === 'string' && e.returnValue !== '');
} catch (_) { unsaved = true; }
if (!unsaved) {
  for (const el of document.querySelectorAll('input, textarea, select')) {
    if (el.disabled) continue;
    if (el.tagName === 'SELECT') {
      const opts = [...el.options];
      // An untouched single select shows its last `selected` option, else the first.
      const first = opts.findLastIndex((o) => o.defaultSelected);
      const edited = el.multiple ? opts.some((o) => o.selected !== o.defaultSelected)
        : el.selectedIndex !== (first >= 0 ? first : opts.length ? 0 : -1);
      if (edited) { unsaved = true; break; }
      continue;
    }
    const type = (el.type || '').toLowerCase();
    if (type === 'file') { if (el.files && el.files.length) { unsaved = true; break; } continue; }
    if (['button', 'submit', 'reset', 'image', 'hidden'].includes(type)) continue;
    if (type === 'checkbox' || type === 'radio') { if (el.checked !== el.defaultChecked) { unsaved = true; break; } continue; }
    if (el.value !== el.defaultValue) { unsaved = true; break; }
  }
}
return { unsaved, x: window.scrollX || 0, y: window.scrollY || 0 };
