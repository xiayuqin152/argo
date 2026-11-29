#!/usr/bin/env node
import './safe-path.mjs';
// morph() (web/js/util.js), the keyed in-place update primitive, in real
// Chromium and WebKit: minimal attribute/text writes, kept nodes, new closures,
// focus/selection/IME/scroll kept, keyed reordering, repeated keys, opaque
// hosts (canvas/iframe/xterm), persistent nodes, and the structure hold while
// the pointer is pressed or resting on a row (head, or {freeze: 'all'}).
//
// Then every key behaviour is broken on purpose (a string replacement in the
// served util.js) and the case guarding it must turn red; a mutation that
// leaves its case green fails the run.
//
//   node web/dev/e2e-morph.mjs [--engine chromium|webkit|both] [--no-mutations]
//   ... [--loomd <unused>] [--shots <unused>]
//
// Serves web/ from this worktree on a private loopback port; no loomd, no mock.
// WebKit needs the private Playwright/WPE tree documented by mac_perf:
//   source /tmp/mac_perf-wk/wk-env.sh
//   LOOM_PLAYWRIGHT=/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs
// If an engine cannot launch, the run fails with 「… 环境不可用」; it is never skipped.
import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const DIR = path.dirname(fileURLToPath(import.meta.url));
const WEB = path.resolve(DIR, '..');
const argv = process.argv.slice(2);
const opt = (k, d = null) => (argv.includes(k) ? argv[argv.indexOf(k) + 1] : d);
const ENGINE = opt('--engine', 'both');
const ENGINES = ENGINE === 'both' ? ['chromium', 'webkit'] : [ENGINE];
const MUTATIONS = !argv.includes('--no-mutations');

async function loadPlaywright() {
  const candidates = [process.env.LOOM_PLAYWRIGHT, '/tmp/loom-integ-tc/pw/node_modules/playwright-core/index.mjs'].filter(Boolean);
  for (const c of candidates) {
    if (!fs.existsSync(c)) continue;
    const mod = await import(pathToFileURL(c).href);
    return mod.default?.webkit ? mod.default : mod;
  }
  throw new Error(`Playwright 环境不可用：找不到 playwright-core（设置 LOOM_PLAYWRIGHT；尝试过 ${candidates.join(', ')}）`);
}

async function launch(pw, engine) {
  if (engine === 'webkit') {
    try { return await pw.webkit.launch({ headless: true, timeout: 60000 }); } catch (e) { throw new Error(`WebKit 环境不可用：${e.message.split('\n')[0]}`); }
  }
  const home = process.env.HOME || os.homedir();
  const chrome = process.env.LOOM_CHROME || path.join(home, '.cache/ms-playwright/chromium_headless_shell-1248/chrome-headless-shell-linux64/chrome-headless-shell');
  try {
    return await pw.chromium.launch({ executablePath: chrome, headless: true, timeout: 60000, args: ['--no-sandbox', '--disable-gpu'] });
  } catch (e) { throw new Error(`Chromium 环境不可用：${e.message.split('\n')[0]}`); }
}

// ---------- static server: web/ plus the test page, util.js optionally mutated ----------
let mutation = null; // { from, to }
const PAGE = `<!doctype html><meta charset="utf-8"><style>
  body { margin: 0; font: 13px sans-serif; }
  #list > * { display: block; height: 24px; line-height: 24px; box-sizing: border-box; }
  #scroll { height: 120px; overflow: auto; }
  #scroll > * { height: 24px; }
</style><div id="list"></div><div id="scroll"></div><div id="misc"></div><div id="away" style="height:200px">away</div>`;
const TYPES = { '.js': 'text/javascript', '.mjs': 'text/javascript', '.css': 'text/css', '.svg': 'image/svg+xml', '.json': 'application/json' };
function serve() {
  const server = http.createServer((req, res) => {
    const url = new URL(req.url, 'http://x');
    if (url.pathname === '/morph.html') { res.writeHead(200, { 'Content-Type': 'text/html', 'Cache-Control': 'no-store' }); res.end(PAGE); return; }
    const file = path.join(WEB, path.normalize(url.pathname));
    if (!file.startsWith(WEB + path.sep) || !fs.existsSync(file) || !fs.statSync(file).isFile()) { res.writeHead(404); res.end(); return; }
    let body = fs.readFileSync(file);
    if (mutation && url.pathname === '/js/util.js') body = body.toString().replace(mutation.from, mutation.to);
    res.writeHead(200, { 'Content-Type': TYPES[path.extname(file)] || 'application/octet-stream', 'Cache-Control': 'no-store' });
    res.end(body);
  });
  return new Promise((resolve) => server.listen(0, '127.0.0.1', () => resolve(server)));
}

// ---------- cases ----------
// Each case returns { ok, detail }; page.U is util.js, page.P is perf.js.
const CASES = {};

// Shared page helpers, installed once per page.
const HELPERS = () => {
  window.$id = (id) => document.getElementById(id);
  window.delta = (before) => {
    const now = window.P.snapshot();
    const out = {};
    for (const k of ['morph.created', 'morph.removed', 'morph.moved', 'morph.patched', 'morph.dupKey']) out[k.slice(6)] = (now[k] || 0) - (before[k] || 0);
    return out;
  };
  window.observe = (root) => {
    const recs = [];
    const mo = new MutationObserver((rs) => recs.push(...rs));
    mo.observe(root, { childList: true, attributes: true, characterData: true, subtree: true, attributeOldValue: true });
    return () => { recs.push(...mo.takeRecords()); mo.disconnect(); return recs; };
  };
};

CASES['同 key 保留节点、按新顺序排列'] = async (page) => page.evaluate(() => {
  const { h, morph } = window.U;
  const list = $id('misc'); list.textContent = '';
  const rows = (ids, tag = '') => ids.map((id) => h('div.row', { key: id, 'data-id': id }, id + tag));
  morph(list, rows(['a', 'b', 'c']));
  const [a, b, c] = list.children;
  const before = window.P.snapshot();
  morph(list, rows(['c', 'a', 'b'], '!'));
  const d = delta(before);
  const now = [...list.children];
  const ok = now[0] === c && now[1] === a && now[2] === b && now.map((n) => n.textContent).join() === 'c!,a!,b!'
    && !a.hasAttribute('key') && d.created === 0 && d.removed === 0;
  return { ok, detail: `order=${now.map((n) => n.dataset.id).join('')} same=${now[0] === c},${now[1] === a},${now[2] === b} ${JSON.stringify(d)}` };
});

CASES['不变的重绘零写入，变化只写变的属性和文字'] = async (page) => page.evaluate(() => {
  const { h, morph } = window.U;
  const list = $id('misc'); list.textContent = '';
  const row = (id, title, text) => h('div.row.live', { key: id, title, style: { color: 'red' }, dataset: { id } }, h('span.t', text), h('b', 'x'));
  const build = (bt, ct) => [row('a', 'A', 'alpha'), row('b', bt, 'beta'), row('c', 'C', ct)];
  morph(list, build('B', 'gamma'));
  const textC = list.children[2].firstChild.firstChild;
  let stop = observe(list);
  let before = window.P.snapshot();
  morph(list, build('B', 'gamma'));
  const same = stop(), d0 = delta(before);
  stop = observe(list);
  before = window.P.snapshot();
  morph(list, build('B2', 'gamma2'));
  const recs = stop(), d1 = delta(before);
  const attrs = recs.filter((r) => r.type === 'attributes').map((r) => r.attributeName);
  const texts = recs.filter((r) => r.type === 'characterData');
  const lists = recs.filter((r) => r.type === 'childList');
  const ok = same.length === 0 && Object.values(d0).every((v) => v === 0)
    && attrs.join() === 'title' && texts.length === 1 && texts[0].target === textC && textC.nodeValue === 'gamma2'
    && lists.length === 0 && d1.patched === 2 && d1.created === 0;
  return { ok, detail: `unchanged records=${same.length} ${JSON.stringify(d0)}; changed attrs=[${attrs}] text=${texts.length} childList=${lists.length} ${JSON.stringify(d1)}` };
});

CASES['处理器换成最新闭包，去掉的处理器不再运行'] = async (page) => page.evaluate(() => {
  const { h, morph } = window.U;
  const list = $id('misc'); list.textContent = '';
  const log = [];
  morph(list, [h('button', { key: 'b', onclick() { log.push(['v1', this === list.firstChild]); } }, 'go')]);
  const btn = list.firstChild;
  morph(list, [h('button', { key: 'b', onclick() { log.push(['v2', this === btn]); }, onmouseover: () => log.push(['over']) }, 'go')]);
  btn.click();
  btn.dispatchEvent(new MouseEvent('mouseover', { bubbles: true }));
  morph(list, [h('button', { key: 'b' }, 'go')]);
  btn.click();
  btn.dispatchEvent(new MouseEvent('mouseover', { bubbles: true }));
  const ok = list.firstChild === btn && JSON.stringify(log) === JSON.stringify([['v2', true], ['over']]);
  return { ok, detail: JSON.stringify(log) };
});

CASES['重排时含焦点的节点不动，焦点不丢'] = async (page) => page.evaluate(() => {
  const { h, morph } = window.U;
  const list = $id('misc'); list.textContent = '';
  const rows = (ids) => ids.map((id) => h('button', { key: id, 'data-id': id }, id));
  morph(list, rows(['a', 'b', 'c', 'd']));
  const a = list.firstChild;
  a.focus();
  const blurs = [];
  a.addEventListener('blur', () => blurs.push('blur'));
  morph(list, rows(['b', 'c', 'd', 'a']));
  const order = [...list.children].map((n) => n.dataset.id).join('');
  const ok = document.activeElement === a && order === 'bcda' && blurs.length === 0;
  return { ok, detail: `order=${order} active=${document.activeElement?.dataset?.id || document.activeElement?.tagName} blurs=${blurs.length}` };
});

CASES['没变的文字上的选区保留'] = async (page) => page.evaluate(() => {
  const { h, morph } = window.U;
  const list = $id('misc'); list.textContent = '';
  const build = (title) => [h('p', { key: 'p', title }, 'hello selection world'), h('p', { key: 'q' }, 'other')];
  morph(list, build('one'));
  const text = list.firstChild.firstChild;
  const sel = getSelection();
  sel.removeAllRanges();
  const r = document.createRange(); r.setStart(text, 6); r.setEnd(text, 15); sel.addRange(r);
  morph(list, build('two'));
  const got = sel.rangeCount ? sel.getRangeAt(0) : null;
  const ok = !!got && got.startContainer === text && got.startOffset === 6 && got.endOffset === 15 && String(sel) === 'selection';
  const detail = `selected=${JSON.stringify(String(sel))} start=${got?.startOffset} end=${got?.endOffset}`;
  sel.removeAllRanges();
  return { ok, detail };
});

CASES['改过的输入框：值、光标保留，只比属性'] = async (page) => {
  await page.evaluate(() => {
    const { h, morph } = window.U;
    const list = $id('misc'); list.textContent = '';
    morph(list, [h('input', { key: 'name', value: 'server', placeholder: 'p1' })]);
    window.__input = list.firstChild;
    list.firstChild.focus();
    list.firstChild.select();
  });
  await page.keyboard.type('draft');
  return page.evaluate(() => {
    const { h, morph } = window.U;
    const list = $id('misc');
    const input = window.__input;
    input.setSelectionRange(2, 2);
    morph(list, [h('input', { key: 'name', value: 'server2', placeholder: 'p2' })]);
    const ok = list.firstChild === input && input.value === 'draft' && input.selectionStart === 2 && input.placeholder === 'p2' && document.activeElement === input;
    return { ok, detail: `same=${list.firstChild === input} value=${input.value} caret=${input.selectionStart} placeholder=${input.placeholder}` };
  });
};

CASES['输入法组合中重绘，组合不断'] = async (page, engine) => {
  await page.evaluate(() => {
    const { h, morph } = window.U;
    const list = $id('misc'); list.textContent = '';
    morph(list, [h('input', { key: 'q', placeholder: 'a' })]);
    const input = window.__input = list.firstChild;
    window.__ime = [];
    for (const t of ['compositionstart', 'compositionupdate', 'compositionend']) input.addEventListener(t, (e) => window.__ime.push(t + ':' + e.data));
    input.focus();
  });
  const rerender = () => page.evaluate(() => {
    const { h, morph } = window.U;
    morph($id('misc'), [h('input', { key: 'q', placeholder: 'b' + Math.random() })]);
  });
  if (engine === 'chromium') {
    // A real composition through the input method API.
    const cdp = await page.context().newCDPSession(page);
    await cdp.send('Input.imeSetComposition', { text: 'ni', selectionStart: 2, selectionEnd: 2 });
    await rerender();
    await cdp.send('Input.imeSetComposition', { text: 'nih', selectionStart: 3, selectionEnd: 3 });
    await rerender();
    await cdp.send('Input.insertText', { text: '你好' });
    await cdp.detach();
  } else {
    // Playwright has no IME API on WebKit: the composition events are synthetic,
    // the text is inserted through the engine's own input path.
    await page.evaluate(() => window.__input.dispatchEvent(new CompositionEvent('compositionstart', { data: '' })));
    await rerender();
    await page.keyboard.insertText('你');
    await rerender();
    await page.keyboard.insertText('好');
    await page.evaluate(() => window.__input.dispatchEvent(new CompositionEvent('compositionend', { data: '你好' })));
  }
  return page.evaluate(() => {
    const input = window.__input;
    const ends = window.__ime.filter((x) => x.startsWith('compositionend'));
    const ok = $id('misc').firstChild === input && input.value === '你好' && document.activeElement === input && ends.length === 1 && ends[0] === 'compositionend:你好';
    return { ok, detail: `same=${$id('misc').firstChild === input} value=${input.value} events=${window.__ime.join(' ')}` };
  });
};

CASES['滚动位置保留（容器与行内滚动区）'] = async (page) => page.evaluate(() => {
  const { h, morph } = window.U;
  const box = $id('scroll'); box.textContent = '';
  const build = (tag) => Array.from({ length: 40 }, (_, i) => h('div', { key: 'r' + i }, `row ${i}${tag}`));
  morph(box, build(''));
  box.scrollTop = 300;
  const misc = $id('misc'); misc.textContent = '';
  const inner = (tag) => [h('div', { key: 'pane', style: { height: '50px', overflow: 'auto' } }, Array.from({ length: 20 }, (_, i) => h('div', { style: { height: '20px' } }, `l${i}${tag}`)))];
  morph(misc, inner(''));
  const pane = misc.firstChild;
  pane.scrollTop = 120;
  morph(box, build('*'));
  morph(misc, inner('*'));
  const ok = box.scrollTop === 300 && misc.firstChild === pane && pane.scrollTop === 120 && box.children[39].textContent === 'row 39*';
  const detail = `box.scrollTop=${box.scrollTop} inner=${pane.scrollTop} same=${misc.firstChild === pane}`;
  box.textContent = '';
  return { ok, detail };
});

CASES['canvas、iframe、xterm 宿主整个保留'] = async (page) => {
  await page.evaluate(() => new Promise((resolve) => {
    const { h, morph } = window.U;
    const misc = $id('misc'); misc.textContent = '';
    morph(misc, [
      h('canvas', { key: 'cv', width: 20, height: 20 }),
      h('iframe', { key: 'fr', srcdoc: '<p>one</p>' }),
      h('div.xterm-host', { key: 'term', 'data-opaque': '', title: 'host' }),
    ]);
    const cv = misc.children[0].getContext('2d'); cv.fillStyle = '#f00'; cv.fillRect(0, 0, 20, 20);
    // xterm builds its own DOM inside the host.
    misc.children[2].append(Object.assign(document.createElement('div'), { className: 'xterm', textContent: 'screen' }));
    misc.children[1].addEventListener('load', resolve, { once: true });
  }));
  await page.evaluate(() => { window.__frame = $id('misc').children[1].contentWindow; window.__frame.__state = 7; });
  return page.evaluate(async () => {
    const { h, morph } = window.U;
    const misc = $id('misc');
    const [cv, fr, host] = misc.children;
    morph(misc, [
      h('canvas', { key: 'cv', width: 30, height: 30 }),
      h('iframe', { key: 'fr', srcdoc: '<p>two</p>' }),
      h('div.xterm-host', { key: 'term', 'data-opaque': '', title: 'new' }),
    ]);
    await new Promise((r) => setTimeout(r, 100));
    const pixel = [...cv.getContext('2d').getImageData(5, 5, 1, 1).data].join();
    const ok = misc.children[0] === cv && cv.width === 20 && pixel === '255,0,0,255'
      && misc.children[1] === fr && fr.contentWindow.__state === 7 && fr.getAttribute('srcdoc') === '<p>one</p>'
      && misc.children[2] === host && host.querySelector('.xterm')?.textContent === 'screen' && host.title === 'host';
    return { ok, detail: `canvas width=${cv.width} pixel=${pixel}; iframe state=${fr.contentWindow?.__state}; host .xterm=${!!host.querySelector('.xterm')} title=${host.title}` };
  });
};

CASES['重复 key 报错并计数，节点都在'] = async (page) => page.evaluate(() => {
  const { h, morph } = window.U;
  const list = $id('misc'); list.textContent = '';
  const errors = [];
  const orig = console.error;
  console.error = (...a) => { errors.push(a.join(' ')); };
  const before = window.P.snapshot();
  try {
    morph(list, [h('div', { key: 'x' }, '1'), h('div', { key: 'x' }, '2'), h('div', { key: 'y' }, '3')]);
    morph(list, [h('div', { key: 'x' }, '1'), h('div', { key: 'x' }, '2'), h('div', { key: 'y' }, '3')]);
  } finally { console.error = orig; }
  const d = delta(before);
  const text = list.textContent;
  const ok = d.dupKey === 2 && errors.length === 2 && /duplicate key x/.test(errors[0]) && text === '123';
  return { ok, detail: `dupKey=${d.dupKey} errors=${errors.length} text=${text}` };
});

CASES['常驻节点原位保留，不进入比较'] = async (page) => page.evaluate(() => {
  const { h, morph } = window.U;
  const bar = $id('misc'); bar.textContent = '';
  const item = h('span.item', { title: 'mine' }, 'live');
  morph(bar, [h('b', { key: 'a' }, 'a'), item, h('b', { key: 'c' }, 'c')]);
  item.firstChild.nodeValue = 'updated by its owner';
  const stop = observe(item);
  // A new unkeyed span of the same tag comes first: it must not take the item.
  morph(bar, [h('span', 'new'), h('b', { key: 'c' }, 'c'), h('b', { key: 'a' }, 'a2'), item]);
  const recs = stop();
  const text = [...bar.childNodes].map((n) => n.textContent).join('|');
  const ok = bar.children[3] === item && text === 'new|c|a2|updated by its owner' && recs.length === 0;
  return { ok, detail: `same=${bar.children[3] === item} children=${text} records=${recs.length}` };
});

CASES['标签不同就换节点'] = async (page) => page.evaluate(() => {
  const { h, morph } = window.U;
  const bar = $id('misc'); bar.textContent = '';
  morph(bar, [h('span', { key: 'conn' }, 'x')]);
  const old = bar.firstChild;
  morph(bar, [h('button', { key: 'conn' }, 'x')]);
  const ok = bar.firstChild !== old && bar.firstChild.tagName === 'BUTTON' && bar.children.length === 1;
  return { ok, detail: `tag=${bar.firstChild.tagName} children=${bar.children.length}` };
});

// Rows r1..r5 in #list; returns the click log. `hold` is the morph option.
const LIST = (hold) => {
  const { h, morph } = window.U;
  window.__clicks = [];
  window.__hold = hold;
  window.__rows = (ids, tag = '') => ids.map((id) => h('div.row', { key: id, 'data-id': id, onclick: () => window.__clicks.push(id + tag) }, id + tag));
  window.__morph = (ids, tag) => morph($id('list'), window.__rows(ids, tag), { hold: window.__hold });
  $id('list').textContent = '';
  window.__morph(['r1', 'r2', 'r3', 'r4', 'r5']);
  const r = $id('list').children[2].getBoundingClientRect();
  return { x: r.left + 20, y: r.top + r.height / 2 };
};
const ids = () => [...document.getElementById('list').children].map((n) => n.dataset.id + (n.hasAttribute('inert') ? '~' : '')).join(' ');

CASES['按下期间上方插行：被按的行不移位，抬起后补上'] = async (page) => {
  const at = await page.evaluate(LIST, 'press');
  await page.mouse.move(at.x, at.y);
  await page.mouse.down();
  const during = await page.evaluate(() => {
    const r3 = $id('list').children[2];
    const top = r3.getBoundingClientRect().top;
    window.__morph(['r0', 'r00', 'r1', 'r3', 'r4', 'r9', 'r5'], '+'); // r0, r00 above, r2 dropped, r9 below
    return { same: $id('list').children[2] === r3, moved: r3.getBoundingClientRect().top - top, text: r3.textContent };
  });
  const held = await page.evaluate(ids);
  await page.mouse.up();
  await page.evaluate(() => new Promise((r) => setTimeout(r, 0)));
  const after = await page.evaluate(ids);
  const clicks = await page.evaluate(() => window.__clicks);
  const ok = during.same && during.moved === 0 && during.text === 'r3+' && held === 'r1 r2~ r3 r4 r9 r5'
    && after === 'r0 r00 r1 r3 r4 r9 r5' && JSON.stringify(clicks) === '["r3+"]';
  return { ok, detail: `moved=${during.moved}px held=[${held}] after=[${after}] clicks=${JSON.stringify(clicks)}` };
};

CASES['悬停期间上方插行：指针下的行不移位，离开后补上'] = async (page) => {
  const at = await page.evaluate(LIST, 'hover');
  await page.mouse.move(at.x, at.y - 3);
  await page.mouse.move(at.x, at.y);
  const during = await page.evaluate(() => {
    const r3 = $id('list').children[2];
    const top = r3.getBoundingClientRect().top;
    window.__morph(['r0', 'r1', 'r2', 'r3', 'r4', 'r5'], '+');
    return { moved: r3.getBoundingClientRect().top - top };
  });
  const held = await page.evaluate(ids);
  const away = await page.evaluate(() => { const r = $id('away').getBoundingClientRect(); return { x: r.left + 10, y: r.top + 100 }; });
  await page.mouse.move(away.x, away.y);
  const after = await page.evaluate(ids);
  const ok = during.moved === 0 && held === 'r1 r2 r3 r4 r5' && after === 'r0 r1 r2 r3 r4 r5';
  return { ok, detail: `moved=${during.moved}px held=[${held}] after=[${after}]` };
};

// Groups of rows (the 总览 wall: workspace groups of cards): the hold applies
// at every level the pointer is in, not only to the parent morph() was given.
CASES['嵌套：悬停的行在子容器里也不移位，离开后补上'] = async (page) => {
  const at = await page.evaluate(() => {
    const { h, morph } = window.U;
    window.__groups = (spec) => spec.map(([g, rows]) => h('section', { key: g, 'data-id': g }, h('b', g), h('div.rows', ...rows.map((id) => h('i', { key: id, 'data-id': id, style: { display: 'block', height: '24px' } }, id)))));
    window.__gmorph = (spec) => morph($id('misc'), window.__groups(spec), { hold: 'hover' });
    $id('misc').textContent = '';
    window.__gmorph([['g1', ['a1']], ['g2', ['b1', 'b2', 'b3']]]);
    const r = $id('misc').querySelector('[data-id=b2]').getBoundingClientRect();
    return { x: r.left + 20, y: r.top + r.height / 2 };
  });
  await page.mouse.move(at.x, at.y - 3);
  await page.mouse.move(at.x, at.y);
  const flat = () => [...document.querySelectorAll('#misc [data-id]')].map((n) => n.dataset.id).join(' ');
  const during = await page.evaluate(() => {
    const b2 = $id('misc').querySelector('[data-id=b2]');
    const top = b2.getBoundingClientRect().top;
    window.__gmorph([['g0', ['z1']], ['g1', ['a1']], ['g2', ['b0', 'b1', 'b2', 'b3']]]);
    return { same: $id('misc').querySelector('[data-id=b2]') === b2, moved: b2.getBoundingClientRect().top - top };
  });
  const held = await page.evaluate(flat);
  const away = await page.evaluate(() => { const r = $id('away').getBoundingClientRect(); return { x: r.left + 10, y: r.top + 100 }; });
  await page.mouse.move(away.x, away.y);
  const after = await page.evaluate(flat);
  const ok = during.same && during.moved === 0 && held === 'g1 a1 g2 b1 b2 b3' && after === 'g0 z1 g1 a1 g2 b0 b1 b2 b3';
  return { ok, detail: `moved=${during.moved}px held=[${held}] after=[${after}]` };
};

CASES['整体冻结：两侧和嵌套都不变，click 看到冻结的结构，松开后补上'] = async (page) => {
  const at = await page.evaluate(() => {
    const { h, morph } = window.U;
    const list = $id('list');
    const shown = () => [...list.children].map((n) => n.dataset.id + (n.hasAttribute('inert') ? '~' : '')).join(' ')
      + ' | ' + [...list.querySelector('[data-id=r3] .sub').children].map((n) => n.textContent + (n.hasAttribute('inert') ? '~' : '')).join(' ');
    window.__clicks = [];
    window.__shown = shown;
    window.__all = (ids, subs, tag = '') => morph(list, ids.map((id) => h('div.row', { key: id, 'data-id': id, onclick: () => window.__clicks.push(id + tag + ' @ ' + shown()) },
      id + tag, id === 'r3' ? h('span.sub', subs.map((t) => h('i', { key: t }, t))) : null)), { freeze: 'all' });
    list.textContent = '';
    window.__all(['r1', 'r2', 'r3', 'r4', 'r5'], ['a', 'b']);
    const r = list.children[2].getBoundingClientRect();
    return { x: r.left + 10, y: r.top + r.height / 2 };
  });
  await page.mouse.move(at.x, at.y);
  await page.mouse.down();
  const during = await page.evaluate(() => {
    const r3 = $id('list').children[2];
    const top = r3.getBoundingClientRect().top;
    window.__all(['r0', 'r1', 'r3', 'r4', 'r9'], ['a', 'c'], '+'); // r0 above, r9 below, r2/r5/b dropped, c new
    return { moved: r3.getBoundingClientRect().top - top, text: r3.firstChild.nodeValue, shown: window.__shown() };
  });
  await page.mouse.up();
  await page.evaluate(() => new Promise((r) => setTimeout(r, 0)));
  const after = await page.evaluate(() => window.__shown());
  const clicks = await page.evaluate(() => window.__clicks);
  const held = 'r1 r2~ r3 r4 r5~ | a b~';
  const ok = during.moved === 0 && during.text === 'r3+' && during.shown === held
    && JSON.stringify(clicks) === JSON.stringify([`r3+ @ ${held}`]) && after === 'r0 r1 r3 r4 r9 | a c';
  return { ok, detail: `moved=${during.moved}px held=[${during.shown}] clicks=${JSON.stringify(clicks)} after=[${after}]` };
};

CASES['press 模式不因悬停冻结'] = async (page) => {
  const at = await page.evaluate(LIST, 'press');
  await page.mouse.move(at.x, at.y - 3);
  await page.mouse.move(at.x, at.y);
  await page.evaluate(() => window.__morph(['r0', 'r1', 'r2', 'r3', 'r4', 'r5']));
  const now = await page.evaluate(ids);
  return { ok: now === 'r0 r1 r2 r3 r4 r5', detail: now };
};

CASES['h() 原有行为：this、多种事件、patchChildren 不变'] = async (page) => page.evaluate(() => {
  const { h, patchChildren, stamp } = window.U;
  const log = [];
  const el = h('div', { onclick(e) { log.push(['click', this === el, e.currentTarget === el]); }, onKeyDown: (e) => log.push(['key', e.key]) });
  el.click();
  el.dispatchEvent(new KeyboardEvent('keydown', { key: 'x' }));
  const box = $id('misc'); box.textContent = '';
  const mk = (t) => stamp(h('span', { onclick: () => log.push(['p', t]) }, 'same'), 'sig');
  patchChildren(box, [mk(1)]);
  const kept = box.firstChild;
  patchChildren(box, [mk(2)]);
  kept.click();
  const ok = JSON.stringify(log) === JSON.stringify([['click', true, true], ['key', 'x'], ['p', 1]]) && box.firstChild === kept;
  return { ok, detail: JSON.stringify(log) };
});

// ---------- mutations: each breaks one behaviour; its cases must turn red ----------
const MUTATIONS_LIST = [
  { name: 'morph 不拷 _on（旧闭包留着）', from: 'for (const t in n._on) listen(o, t, n._on[t]);', to: 'for (const t in n._on) if (!(t in on)) listen(o, t, n._on[t]);', red: ['处理器换成最新闭包，去掉的处理器不再运行'] },
  { name: '不按 key 匹配', from: 'o = byKey.get(keys[i]);', to: 'o = undefined;', red: ['同 key 保留节点、按新顺序排列'] },
  { name: '属性相同也写', from: 'if (o.getAttributeNS(a.namespaceURI, a.localName) === a.value) continue;', to: '', red: ['不变的重绘零写入，变化只写变的属性和文字'] },
  { name: '文字相同也写', from: 'if (o.nodeValue !== n.nodeValue) {', to: '{', red: ['不变的重绘零写入，变化只写变的属性和文字', '没变的文字上的选区保留'] },
  { name: '重排不强制保留含焦点的节点', from: 'if (focused) forced.push(focused);', to: '', red: ['重排时含焦点的节点不动，焦点不丢'] },
  { name: '输入框同步 value', from: 'if (o.matches(FIELD)) return;', to: 'if (o.matches(FIELD)) { o.value = n.value; return; }', red: ['改过的输入框：值、光标保留，只比属性', '输入法组合中重绘，组合不断'] },
  { name: '不保留 canvas/iframe/宿主', from: 'if (o.matches(OPAQUE)) return;', to: '', red: ['canvas、iframe、xterm 宿主整个保留'] },
  { name: '不检测重复 key', from: "if (seen.has(k)) { console.error('morph: duplicate key', k, 'under', parent); count('morph.dupKey'); return; }", to: '', red: ['重复 key 报错并计数，节点都在'] },
  { name: '去掉结构冻结', from: 'const pin = target ? olds.findIndex((o) => o.contains(target)) : -1;', to: 'const pin = -1;', red: ['按下期间上方插行：被按的行不移位，抬起后补上', '悬停期间上方插行：指针下的行不移位，离开后补上'] },
  { name: '冻结时新行照样插到上方', from: '(match[i] || i > cut)', to: 'true', red: ['按下期间上方插行：被按的行不移位，抬起后补上', '悬停期间上方插行：指针下的行不移位，离开后补上'] },
  { name: '冻结结束不重跑', from: 'try { morph(parent, plan, opts); }', to: 'try { void plan; }', red: ['按下期间上方插行：被按的行不移位，抬起后补上', '悬停期间上方插行：指针下的行不移位，离开后补上', '整体冻结：两侧和嵌套都不变，click 看到冻结的结构，松开后补上'] },
  { name: '子容器不传悬停钉住（只钉 morph 的那一层）', from: 'reconcile(o, Array.from(n.childNodes), hold, active, frozen);', to: 'reconcile(o, Array.from(n.childNodes), null, active, frozen);', red: ['嵌套：悬停的行在子容器里也不移位，离开后补上'] },
  { name: '整体冻结不生效', from: "const frozen = opts.freeze === 'all' && !!target;", to: 'const frozen = false;', red: ['整体冻结：两侧和嵌套都不变，click 看到冻结的结构，松开后补上'] },
  { name: '整体冻结不深入嵌套', from: 'reconcile(o, Array.from(n.childNodes), hold, active, frozen);', to: 'reconcile(o, Array.from(n.childNodes), hold, active, false);', red: ['整体冻结：两侧和嵌套都不变，click 看到冻结的结构，松开后补上'] },
  { name: '按压在 click 处理器之前结束（微任务）', from: 'if (press) setTimeout(pressEnd, 0);', to: 'if (press) queueMicrotask(pressEnd);', red: ['整体冻结：两侧和嵌套都不变，click 看到冻结的结构，松开后补上'] },
  { name: '悬停不算钉住', from: "if (hold === 'hover' && hover && parent.contains(hover.target)) return hover.target;", to: '', red: ['悬停期间上方插行：指针下的行不移位，离开后补上'] },
  { name: '常驻节点当作新模板比较', from: 'if (current.has(n)) { match[i] = n; taken.add(n); }', to: '', red: ['常驻节点原位保留，不进入比较'] },
];

async function runCases(browser, engine, base) {
  const context = await browser.newContext({ viewport: { width: 800, height: 700 } });
  const page = await context.newPage();
  const pageErrors = [];
  page.on('pageerror', (e) => pageErrors.push(String(e)));
  await page.goto(base + '/morph.html');
  await page.evaluate(async () => {
    window.U = await import('/js/util.js');
    window.P = await import('/js/perf.js');
  });
  await page.evaluate(HELPERS);
  const results = {};
  for (const [name, fn] of Object.entries(CASES)) {
    try { results[name] = await fn(page, engine); } catch (e) { results[name] = { ok: false, detail: 'threw: ' + String(e.message || e).split('\n')[0] }; }
    // Let any hold from this case end before the next one.
    await page.mouse.move(5, 690);
    await page.evaluate(() => new Promise((r) => setTimeout(r, 20)));
  }
  if (pageErrors.length) results['页面无未捕获异常'] = { ok: false, detail: pageErrors.join(' | ') };
  await context.close();
  return results;
}

const failures = [];
const server = await serve();
const base = `http://127.0.0.1:${server.address().port}`;
const UTIL = fs.readFileSync(path.join(WEB, 'js/util.js'), 'utf8');
let pw;
try {
  pw = await loadPlaywright();
  for (const engine of ENGINES) {
    console.log(`\n== ${engine}`);
    const browser = await launch(pw, engine);
    try {
      mutation = null;
      const base0 = await runCases(browser, engine, base);
      for (const [name, r] of Object.entries(base0)) {
        console.log(`  ${r.ok ? '✓' : '✗'} ${name} — ${r.detail}`);
        if (!r.ok) failures.push(`${engine}: ${name}`);
      }
      if (!MUTATIONS) continue;
      console.log(`  -- 变异（每个都必须让对应用例变红）`);
      for (const m of MUTATIONS_LIST) {
        const n = UTIL.split(m.from).length - 1;
        if (n !== 1) { failures.push(`${engine}: 变异「${m.name}」的原文出现 ${n} 次（应为 1）`); console.log(`  ✗ 变异「${m.name}」原文出现 ${n} 次`); continue; }
        mutation = m;
        const res = await runCases(browser, engine, base);
        mutation = null;
        const red = m.red.filter((c) => res[c] && !res[c].ok);
        const ok = red.length === m.red.length;
        console.log(`  ${ok ? '✓' : '✗'} 变异「${m.name}」→ 红：${red.length}/${m.red.length}${ok ? '' : `（仍绿：${m.red.filter((c) => !red.includes(c)).join('、')}）`}`);
        for (const c of red) console.log(`      ${c} — ${res[c].detail}`);
        if (!ok) failures.push(`${engine}: 变异「${m.name}」没有变红`);
      }
    } finally { await browser.close(); }
  }
} catch (e) {
  failures.push(String(e.message || e));
  console.log(`✗ ${e.message || e}`);
} finally {
  server.close();
}

if (failures.length) {
  console.log(`\nFAIL ${failures.length}:\n  ${failures.join('\n  ')}`);
  process.exit(1);
}
console.log(`\nPASS e2e-morph (${ENGINES.join(' + ')}${MUTATIONS ? `，${MUTATIONS_LIST.length} 个变异全部变红` : ''})`);
