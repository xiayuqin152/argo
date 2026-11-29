// Light-appearance probe for the page-driving e2e scripts. One module serves
// both drivers: Playwright (pw-appearance.mjs wraps the library) and the CDP
// driver (cdp.mjs connectTarget calls instrumentCdp). With
// LOOM_E2E_APPEARANCE=light|dark every page the script opens starts with that
// 界面外观 stored in loom.settings; in light, a scanner inside the page
// measures what is on screen (text under 3:1 against what is behind it, big
// opaque dark blocks) every 700 ms and at each screenshot, and reports each
// new finding on the console. The reports are appended to LOOM_E2E_PROBE_OUT
// (one JSON object per line) for e2e-appearance-features.mjs to judge.
//
// LOOM_E2E_VOCAB_OUT=file (any mode) makes the page also report its "style
// vocabulary": for every visible element kind (tag + classes) each distinct
// vector of computed colors it was seen with. Two runs of the same script, on
// the baseline's loomd and on this branch's, give two vocabularies;
// vocab-compare.mjs shows what only one of them contains (dark must be none).
import fs from 'node:fs';
import path from 'node:path';

export const MODE = process.env.LOOM_E2E_APPEARANCE || '';
export const ACTIVE = !!(MODE || process.env.LOOM_E2E_VOCAB_OUT);
export const PREFIX = '__argo_probe__';

// What is unreadable or wrong on a light screen, measured on the page's own
// computed styles. Terminal canvases, the editor/browser frames and images are
// not the page's chrome and are skipped; so are disabled controls (inactive
// components are exempt from contrast, WCAG 1.4.3); the primary button is dark on purpose.
export const SCAN_SOURCE = `(() => {
  const parse = (c) => {
    const m = String(c).match(/(?:rgba?|color)\\(([^)]+)\\)/);
    if (!m) return null;
    const p = m[1].replace('srgb', '').split(/[ ,/]+/).filter(Boolean).map(Number);
    const scaled = String(c).startsWith('color(') ? p.map((v) => v * 255) : p;
    return { r: scaled[0], g: scaled[1], b: scaled[2], a: p.length > 3 ? p[3] : 1 };
  };
  const over = (top, under) => ({ r: top.r * top.a + under.r * (1 - top.a), g: top.g * top.a + under.g * (1 - top.a), b: top.b * top.a + under.b * (1 - top.a), a: 1 });
  const lin = (v) => { v /= 255; return v <= 0.03928 ? v / 12.92 : ((v + 0.055) / 1.055) ** 2.4; };
  const lum = (c) => 0.2126 * lin(c.r) + 0.7152 * lin(c.g) + 0.0722 * lin(c.b);
  const ratio = (a, b) => { const [hi, lo] = [lum(a), lum(b)].sort((x, y) => y - x); return (hi + 0.05) / (lo + 0.05); };
  const skip = (el) => !!el.closest('.xterm, canvas, iframe, img, svg, .code-frame, .bw-view, .scheme-swatch, [data-scan-skip], :disabled, [aria-disabled="true"]');
  const behind = (el) => {
    const chain = [];
    for (let e = el; e; e = e.parentElement) chain.push(parse(getComputedStyle(e).backgroundColor));
    let acc = { r: 255, g: 255, b: 255, a: 1 };
    for (const c of chain.reverse()) if (c && c.a > 0) acc = over(c, acc);
    return acc;
  };
  const label = (el) => (el.id ? '#' + el.id : '') + '.' + [...el.classList].join('.') + ' <' + el.tagName.toLowerCase() + '> "' + (el.textContent || '').trim().slice(0, 24) + '"';
  const faint = [], dark = [];
  const all = document.body.querySelectorAll('*');
  for (const el of all) {
    if (skip(el) || !el.getClientRects().length) continue;
    const cs = getComputedStyle(el);
    if (cs.visibility === 'hidden' || cs.display === 'none' || Number(cs.opacity) === 0) continue;
    const r = el.getBoundingClientRect();
    const hasText = [...el.childNodes].some((n) => n.nodeType === 3 && n.textContent.trim());
    if (hasText && r.width > 1 && r.height > 1) {
      const fg = parse(cs.color), bg = behind(el);
      if (fg) {
        const eff = over({ ...fg, a: fg.a * Number(cs.opacity) }, bg);
        const c = ratio(eff, bg);
        if (c < 3) faint.push({ el: label(el), ratio: Math.round(c * 100) / 100, fg: cs.color, bg: 'rgb(' + [bg.r, bg.g, bg.b].map(Math.round).join(',') + ')' });
      }
    }
    const own = parse(cs.backgroundColor);
    if (own && own.a >= 0.9 && r.width >= 24 && r.height >= 24 && lum(own) < 0.06 && !el.matches('.btn.primary')) {
      dark.push({ el: label(el), bg: cs.backgroundColor, size: Math.round(r.width) + 'x' + Math.round(r.height) });
    }
  }
  return { faint, dark };
})()`;

const COLOR_PROPS = ['color', 'background-color', 'background-image', 'border-top-color', 'border-right-color', 'border-bottom-color', 'border-left-color', 'outline-color',
  'box-shadow', 'text-decoration-color', 'caret-color', 'fill', 'stroke', 'accent-color', 'color-scheme', 'opacity', 'text-shadow', 'column-rule-color'];
export const VOCAB_PREFIX = '__argo_vocab__';

export const probeSource = (mode = MODE, vocab = !!process.env.LOOM_E2E_VOCAB_OUT) => `(() => {
  const mode = ${JSON.stringify(mode)};
  // The dark look is the default: nothing is written for it, so the page is what a user has.
  if (mode === 'light') {
    try {
      const raw = localStorage.getItem('loom.settings');
      const s = raw ? JSON.parse(raw) : {};
      if (s.uiAppearance !== 'light') { s.uiAppearance = 'light'; localStorage.setItem('loom.settings', JSON.stringify(s)); }
    } catch {}
  }
  if (${JSON.stringify(vocab)}) {
    // Animations and transitions make one element's colors depend on timing.
    document.addEventListener('DOMContentLoaded', () => {
      const style = document.createElement('style');
      style.textContent = '*{caret-color:transparent!important;animation:none!important;transition:none!important}';
      document.head.append(style);
    });
    const props = ${JSON.stringify(COLOR_PROPS)};
    const sent = new Set();
    const kind = (el) => el.tagName.toLowerCase() + '.' + [...el.classList].join('.') + (el.dataset && el.dataset.key ? '[' + el.dataset.key + ']' : '');
    const collect = () => {
      if (!document.body) return;
      const batch = [];
      for (const el of document.body.querySelectorAll('*')) {
        if (el.closest('.xterm-screen, canvas') && el.tagName !== 'DIV') continue;
        if (!el.getClientRects().length) continue;
        const cs = getComputedStyle(el);
        if (cs.display === 'none') continue;
        const k = kind(el), v = props.map((p) => cs.getPropertyValue(p)).join('|');
        const id = k + '\u0001' + v;
        if (!sent.has(id)) { sent.add(id); batch.push([k, v]); }
      }
      if (batch.length) console.debug(${JSON.stringify(VOCAB_PREFIX)} + JSON.stringify(batch));
    };
    window.__argoProbeCollect = collect;
    setInterval(collect, 700);
  }
  if (mode !== 'light') return;
  const scan = () => ${SCAN_SOURCE};
  const seen = new Set();
  const run = () => {
    if (document.documentElement.getAttribute('data-theme') !== 'light' || !document.body) return;
    const r = scan();
    for (const kind of ['faint', 'dark']) {
      for (const f of r[kind]) {
        const key = kind + f.el;
        if (seen.has(key)) continue;
        seen.add(key);
        console.debug(${JSON.stringify(PREFIX)} + JSON.stringify({ kind, ...f, at: location.pathname + location.hash }));
      }
    }
  };
  window.__argoProbeScan = run;
  setInterval(run, 700);
})()`;

export function record(engine, text) {
  if (text.startsWith(VOCAB_PREFIX)) {
    const vocabOut = process.env.LOOM_E2E_VOCAB_OUT;
    if (!vocabOut) return;
    fs.mkdirSync(path.dirname(vocabOut), { recursive: true });
    fs.appendFileSync(vocabOut, JSON.stringify({ engine, script: path.basename(process.argv[1] || ''), batch: JSON.parse(text.slice(VOCAB_PREFIX.length)) }) + '\n');
    return;
  }
  const out = process.env.LOOM_E2E_PROBE_OUT;
  if (!out || !text.startsWith(PREFIX)) return;
  const finding = JSON.parse(text.slice(PREFIX.length));
  fs.mkdirSync(path.dirname(out), { recursive: true });
  fs.appendFileSync(out, JSON.stringify({ engine, script: path.basename(process.argv[1] || ''), ...finding }) + '\n');
}

// The CDP driver's page object: seed + scanner on every new document, reports from the console.
export async function instrumentCdp(page) {
  if (!MODE && !process.env.LOOM_E2E_VOCAB_OUT) return page;
  await page.send('Page.enable');
  await page.send('Runtime.enable');
  await page.send('Page.addScriptToEvaluateOnNewDocument', { source: probeSource() });
  page.on('Runtime.consoleAPICalled', (p) => { const v = p.args?.[0]?.value; if (typeof v === 'string') record('chromium', v); });
  const send = page.send.bind(page);
  page.send = async (method, ...args) => {
    if (method === 'Page.captureScreenshot') await page.evaluate('window.__argoProbeScan?.(); window.__argoProbeCollect?.()');
    return send(method, ...args);
  };
  return page;
}
