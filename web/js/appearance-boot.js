// Sets html[data-theme] before the first paint, so a light window does not
// flash dark while the modules load. A classic script (the page's CSP allows no
// inline script) that reads the same record the page does; the rules are
// appearance-model.js's resolveAppearance (appearance.test.mjs runs both).
(function () {
  var setting = 'dark';
  try {
    var raw = localStorage.getItem('loom.settings');
    // A new tunnel port starts with empty storage; the Mac shell injects its mirror (page-state.js).
    if (raw === null) {
      var mirrored = window.loomNative && window.loomNative.pageState && window.loomNative.pageState.keys && window.loomNative.pageState.keys['loom.settings'];
      raw = mirrored && typeof mirrored.value === 'string' ? mirrored.value : null;
    }
    var saved = raw === null ? null : JSON.parse(raw);
    if (saved && (saved.uiAppearance === 'light' || saved.uiAppearance === 'system')) setting = saved.uiAppearance;
  } catch (e) { /* unreadable settings: the page runs on its defaults, dark */ }
  var dark = setting === 'dark' || (setting === 'system' && !!window.matchMedia && matchMedia('(prefers-color-scheme: dark)').matches);
  document.documentElement.setAttribute('data-theme', dark ? 'dark' : 'light');
  var meta = document.querySelector('meta[name="color-scheme"]');
  if (meta) meta.setAttribute('content', dark ? 'dark' : 'light');
})();
