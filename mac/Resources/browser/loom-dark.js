// Argo's thin Dark Reader integration. The two libraries above this file are
// vendored from Dark Reader 4.9.134; see DARKREADER_VERSION and
// mac/browser-dark-vendor.sh. This file owns only configuration and lifetime.
(() => {
  const DarkReader = globalThis.DarkReader;
  const detector = globalThis.DarkReaderDetector || (typeof DarkReaderDetector !== 'undefined' ? DarkReaderDetector : null);
  if (!DarkReader || !detector) throw new Error('Argo: Dark Reader resources are incomplete');

  const nativeDarkFetch = globalThis.webkit?.messageHandlers?.argoDarkFetch;
  const inflightFetches = new Map();
  const FETCH_CACHE_MAX_ENTRIES = 32;
  const FETCH_CACHE_MAX_BYTES = 4 * 1024 * 1024;
  const fetchedTexts = new Map();
  let fetchedTextBytes = 0;
  const FAILED_FETCH_TTL_MS = 60_000;
  const FAILED_FETCH_MAX = 256;
  const failedFetches = new Map();

  function getCachedFetchedText(key) {
    const entry = fetchedTexts.get(key);
    if (!entry) return null;
    fetchedTexts.delete(key);
    fetchedTexts.set(key, entry);
    return entry.text;
  }

  function rememberFetchedText(key, text) {
    const bytes = text.length * 2;
    if (bytes > FETCH_CACHE_MAX_BYTES) return;
    if (fetchedTexts.has(key)) {
      fetchedTextBytes -= fetchedTexts.get(key).bytes;
      fetchedTexts.delete(key);
    }
    while (
      fetchedTexts.size >= FETCH_CACHE_MAX_ENTRIES ||
      fetchedTextBytes + bytes > FETCH_CACHE_MAX_BYTES
    ) {
      const oldest = fetchedTexts.keys().next().value;
      if (oldest === undefined) break;
      fetchedTextBytes -= fetchedTexts.get(oldest).bytes;
      fetchedTexts.delete(oldest);
    }
    fetchedTexts.set(key, { text, bytes });
    fetchedTextBytes += bytes;
  }

  function clearFetchedTexts() {
    fetchedTexts.clear();
    fetchedTextBytes = 0;
  }

  function rememberFailedFetch(key, message) {
    if (failedFetches.has(key)) failedFetches.delete(key);
    while (failedFetches.size >= FAILED_FETCH_MAX) {
      const oldest = failedFetches.keys().next().value;
      if (oldest === undefined) break;
      failedFetches.delete(oldest);
    }
    failedFetches.set(key, { expiresAt: Date.now() + FAILED_FETCH_TTL_MS, message });
  }

  async function fetchAsset(url, responseType = 'text', mimeType = '') {
    if (responseType === 'data-url') {
      throw new Error('image data-url fetch disabled');
    }
    const resolved = new URL(String(url), location.href).href;
    const key = `${responseType}\0${resolved}`;
    if (responseType === 'text') {
      const cached = getCachedFetchedText(key);
      if (cached !== null) return cached;
    }
    const failed = failedFetches.get(key);
    if (failed) {
      if (Date.now() < failed.expiresAt) throw new Error(failed.message);
      failedFetches.delete(key);
    }
    const existing = inflightFetches.get(key);
    if (existing) return existing;
    const task = (async () => {
      if (nativeDarkFetch && typeof nativeDarkFetch.postMessage === 'function') {
        const res = await nativeDarkFetch.postMessage({ url: resolved, responseType, mimeType });
        if (!res || res.ok !== true) throw new Error(res?.error || `dark fetch failed: ${resolved}`);
        return typeof res.text === 'string' ? res.text : '';
      }
      const res = await globalThis.fetch(resolved, { credentials: 'omit' });
      if (!res.ok) throw new Error(`Unable to load ${resolved} ${res.status}`);
      return await res.text();
    })();
    inflightFetches.set(key, task);
    try {
      const text = await task;
      if (responseType === 'text') {
        rememberFetchedText(key, text);
      }
      return text;
    } catch (err) {
      rememberFailedFetch(key, err?.message || `dark fetch failed: ${resolved}`);
      throw err;
    } finally {
      inflightFetches.delete(key);
    }
  }

  if (typeof DarkReader.setFetchMethod === 'function') {
    DarkReader.setFetchMethod(async (url) => {
      if (nativeDarkFetch && typeof nativeDarkFetch.postMessage === 'function') {
        const text = await fetchAsset(url, 'text', 'text/css');
        return new Response(text, { status: 200, headers: { 'Content-Type': 'text/css; charset=utf-8' } });
      }
      return globalThis.fetch(url, { credentials: 'omit' });
    });
  }
  try {
    DarkReader.Plugins = Object.assign({}, DarkReader.Plugins, {
      fetch: (req) => fetchAsset(req?.url, req?.responseType || 'text', req?.mimeType || ''),
    });
  } catch { /* frozen DarkReader export falls back to setFetchMethod */ }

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
      clearFetchedTexts();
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
        disableStyleSheetsProxy: true,
        disableCustomElementRegistryProxy: true,
        // Charts and canvas pixels are content, not page chrome: keep their
        // authored colors instead of running inline-style/image recoloring.
        ignoreInlineStyle: ['canvas', 'svg', 'svg *'],
        ignoreImageAnalysis: ['*'],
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
