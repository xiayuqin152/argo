// Argo's thin Dark Reader integration. The two libraries above this file are
// vendored from Dark Reader 4.9.134; see DARKREADER_VERSION and
// mac/browser-dark-vendor.sh. This file owns only configuration and lifetime.
(() => {
  const DarkReader = globalThis.DarkReader;
  const detector = globalThis.DarkReaderDetector || (typeof DarkReaderDetector !== 'undefined' ? DarkReaderDetector : null);
  if (!DarkReader || !detector) throw new Error('Argo: Dark Reader resources are incomplete');

  let config = globalThis.__argoDarkConfig || { mode: 'force', exceptions: [] };
  let revision = 0;
  let nativeDark = null;
  let booted = false;
  const exceptions = () => new Set(Array.isArray(config.exceptions) ? config.exceptions : []);
  const site = () => location.hostname.toLowerCase();
  const wanted = () => config.mode === 'force' && /^https?:$/.test(location.protocol) && !exceptions().has(site());

  function apply(next) {
    config = next || { mode: 'site', exceptions: [] };
    const own = ++revision;
    detector.stopDarkThemeDetector();
    nativeDark = null;
    if (!wanted()) {
      DarkReader.disable();
      return;
    }

    // WebKit does not necessarily reflect styleSheet.disabled synchronously:
    // enabling first would let the detector see Dark Reader's own dark theme.
    // Detect first, then enable only a page that does not already have one.
    DarkReader.disable();
    detector.runDarkThemeDetector((hasDarkTheme) => {
      if (own !== revision) return;
      nativeDark = hasDarkTheme;
      if (!hasDarkTheme) DarkReader.enable({ mode: 1 }, {
        // Charts and canvas pixels are content, not page chrome: keep their
        // authored colors instead of running inline-style/image recoloring.
        ignoreInlineStyle: ['canvas', 'svg', 'svg *'],
        ignoreImageAnalysis: ['canvas', 'svg', 'svg *'],
      });
    }, []);
  }

  function update(next) {
    config = next || { mode: 'site', exceptions: [] };
    if (booted) apply(config);
  }

  function boot() {
    if (!document.documentElement) return false;
    const start = () => { booted = true; apply(config); };
    // A root node alone is too early in WebKit: getComputedStyle may not yet
    // include the page's <style> rules, which breaks native-dark detection.
    if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', start, { once: true });
    else start();
    return true;
  }

  globalThis.__argoDarkMode = Object.freeze({
    set: update,
    state: () => ({ wanted: wanted(), nativeDark, enabled: DarkReader.isEnabled(), site: site() }),
  });
  // WKUserScript.atDocumentStart can precede the root element in WebKit. Wait
  // for the root, then let boot() choose a style-ready detection point.
  if (!boot()) {
    const observer = new MutationObserver(() => { if (boot()) observer.disconnect(); });
    observer.observe(document, { childList: true });
  }
})();
