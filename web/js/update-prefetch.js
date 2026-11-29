// N3: the Mac shell reloads a shown page when loomd brings new server code
// (LoomWindow.reloadForServerCode). Before it does, this old page reads the
// new index.html and caches every hashed file whose URL changed, so the reload
// starts from the cache instead of fetching ~150 modules in front of the user.
// Hashed files are immutable at "<path>?v=<hash>" (internal/server/static.go);
// the import map lists all of them.

const MAP = /<script type="importmap">([\s\S]*?)<\/script>/;
const PARALLEL = 6; // what a browser opens per host anyway

// How the page itself loads each kind, so the copy lands in the cache entry
// the reload will look up. WebKit keeps a fetch() copy apart from the one a
// <script type=module> or <link rel=stylesheet> uses, and drops preloads the
// document never used when it unloads (measured on WebKit: after fetch() or
// <link rel=preload>, the reload downloaded every file again). So each file
// is loaded the way the page uses it and stays referenced until the reload:
// a stylesheet that applies to no medium, an image that is decoded but not
// shown, a module that is preloaded but not run.
export function preloadKind(url) {
  const ext = /\.(\w+)\?/.exec(url)?.[1] || '';
  if (ext === 'js' || ext === 'mjs') return { tag: 'link', rel: 'modulepreload' };
  if (ext === 'css') return { tag: 'link', rel: 'stylesheet', media: 'not all' };
  if (/^(svg|png|jpe?g|gif|webp|ico)$/.test(ext)) return { tag: 'img' };
  if (/^(woff2?|ttf|otf)$/.test(ext)) return { tag: 'link', rel: 'preload', as: 'font', crossOrigin: 'anonymous' };
  return { tag: 'link', rel: 'preload', as: 'fetch', crossOrigin: 'anonymous' };
}

const sameOrigin = (u) => typeof u === 'string' && u.startsWith('/') && !u.startsWith('//');

// changedAssets: the new page's hashed URLs this page does not have, sorted.
export function changedAssets(currentImports, nextHtml) {
  let next;
  try { next = JSON.parse(MAP.exec(nextHtml)?.[1] ?? 'null')?.imports; } catch { return []; }
  if (!next || typeof next !== 'object') return [];
  const have = new Set(Object.values(currentImports || {}));
  return [...new Set(Object.values(next))].filter((u) => sameOrigin(u) && !have.has(u)).sort();
}

export function currentImports(doc = document) {
  try { return JSON.parse(doc.querySelector('script[type="importmap"]')?.textContent || '{}').imports || {}; } catch { return {}; }
}

// Loaded files stay referenced here until the page unloads (the reload).
const kept = [];

// One file, loaded as preloadKind says; true once loaded, false on error.
function load(url, doc = document) {
  return new Promise((resolve) => {
    const k = preloadKind(url);
    const el = k.tag === 'img' ? new Image() : doc.createElement('link');
    if (k.rel) el.rel = k.rel;
    if (k.as) el.as = k.as;
    if (k.media) el.media = k.media;
    if (k.crossOrigin) el.crossOrigin = k.crossOrigin;
    if (k.tag === 'link') el.dataset.prefetch = '';
    el.onload = () => { kept.push(el); resolve(true); };
    el.onerror = () => { el.remove?.(); resolve(false); };
    if (k.tag === 'img') el.src = url; else { el.href = url; doc.head.append(el); }
  });
}

// prefetchUpdate never throws: whatever fails is fetched again by the reload.
export async function prefetchUpdate({ fetchImpl = fetch, preload = load, currentImports: have = currentImports(), path = location.pathname } = {}) {
  let html;
  try {
    const res = await fetchImpl(path, { cache: 'no-store', credentials: 'same-origin' });
    if (!res.ok) return { fetched: 0, failed: 1 };
    html = await res.text();
  } catch { return { fetched: 0, failed: 1 }; }
  const queue = changedAssets(have, html);
  let fetched = 0, failed = 0;
  const worker = async () => {
    for (let url = queue.shift(); url; url = queue.shift()) {
      if (await preload(url).catch(() => false)) fetched++; else failed++;
    }
  };
  await Promise.all(Array.from({ length: PARALLEL }, worker));
  return { fetched, failed };
}
