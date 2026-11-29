// The user's element pick (toolbar 选取元素) in real headless Chromium: the
// agent world reads the element under a point — through open shadow roots
// and same-origin iframes — without touching the page.
import test from 'node:test';
import assert from 'node:assert/strict';
import { openPage, serve } from '../browser-agent-page.mjs';

const fixture = `<!doctype html><meta charset="utf-8"><title>点选</title>
<style>body{margin:0;font:16px sans-serif} .card{padding:12px;margin:8px;border-radius:6px;background:#eef} .hover:hover{background:red}</style>
<div id="app"><ul><li>一</li><li>二</li><li class="item hot">三</li></ul>
<form class="card"><input name="user" value="alice" aria-label="用户名"><input type="password" value="hunter2" aria-label="密码">
<input type="hidden" name="csrf" value="tok"><button class="btn primary hover" data-testid="save">保存</button><button class="btn">取消</button></form></div>
<div id="dup">a</div><div id="dup">b</div>
<x-card id="host"></x-card>
<iframe id="inner" style="border:5px solid #000;padding:7px;width:300px;height:120px;display:block" srcdoc="<button id='deep' style='margin:20px'>里面</button>"></iframe>
<section id="tables"><table id="t"><thead><tr><th>PSM</th><th>QPS</th></tr></thead><tbody><tr><td>a.b\tc</td><td>12\n3</td></tr><tr style="display:none"><td>藏</td><td>0</td></tr><tr><td id="cell">x.y</td><td>45</td></tr></tbody></table>
<div role="grid" id="g"><div role="row"><span role="columnheader">名</span><span role="columnheader">值</span></div><div role="row"><span role="gridcell" id="gc">甲</span><span role="gridcell">1</span></div></div>
<table id="big"></table></section>
<script>document.getElementById('big').innerHTML = Array.from({ length: 600 }, (_, i) => '<tr><td>r' + i + '</td></tr>').join('');</script>
<script>customElements.define('x-card', class extends HTMLElement { constructor() { super(); this.attachShadow({mode:'open'}).innerHTML = '<span class="in">影子</span>'; } });</script>`;

let page, server;
test.before(async () => {
  server = await serve({ '/': fixture });
  page = await openPage({ width: 900, height: 700 });
  await page.goto(server.origin + '/');
  await page.evaluate(`new Promise((r) => { const f = document.getElementById('inner'); f.contentDocument?.readyState === 'complete' ? r() : f.onload = r; })`);
  await page.frames.waitFrames(1);
  // Anything the pick changes in the page would show up here.
  await page.evaluate(`window.__muts = 0; new MutationObserver((l) => { window.__muts += l.length; }).observe(document, { subtree: true, childList: true, attributes: true, characterData: true }); 0`);
});
test.after(async () => { await page?.close(); await server?.close(); });

const center = async (sel) => JSON.parse(await page.evaluate(`(() => { const r = document.querySelector(${JSON.stringify(sel)}).getBoundingClientRect(); return JSON.stringify({ x: r.left + r.width / 2, y: r.top + r.height / 2, r: [r.left, r.top, r.width, r.height] }); })()`));

test('pickAt gives the hovered element box and a short label', async () => {
  const c = await center('[data-testid=save]');
  const at = await page.pickAt(c.x, c.y);
  assert.deepEqual(at.rect, c.r);
  assert.match(at.label, /^button\.btn\.primary \d+×\d+$/);
  assert.equal(await page.pickAt(-5, -5), null);
});

test('pickInfo collects selector facts, role/name, styles, a usable ref and no input values', async () => {
  const c = await center('[data-testid=save]');
  const info = await page.pickInfo(c.x, c.y);
  assert.equal(info.url, server.origin + '/');
  assert.equal(info.title, '点选');
  assert.equal(info.tag, 'button');
  assert.deepEqual(info.classes, ['btn', 'primary', 'hover']);
  assert.equal(info.role, 'button');
  assert.equal(info.name, '保存');
  assert.equal(info.password, false);
  assert.equal(info.html, '<button class="btn primary hover" data-testid="save">保存</button>');
  const last = info.selectorPath.at(-1);
  assert.deepEqual(last, { tag: 'button', id: null, testId: 'save', classes: ['btn', 'primary', 'hover'], index: 1, count: 2, idUnique: false, testIdUnique: true });
  assert.deepEqual(info.selectorPath.map((s) => s.tag), ['html', 'body', 'div', 'form', 'button']);
  assert.equal(info.selectorPath[2].idUnique, true);
  const styles = Object.fromEntries(info.styles);
  assert.deepEqual(info.styles.slice(0, 2), [['display', 'inline-block'], ['position', 'static']]);
  assert.ok(styles['font-size'] && !('opacity' in styles), JSON.stringify(info.styles));
  // The picked element is addressable by the Agent right away.
  assert.match(info.ref, /^e\d+$/);
  const ok = await page.actionable(info.ref, 'click');
  assert.equal(ok.ok, true);

  // outerHTML carries markup attributes (LoomKit scrubs password/hidden
  // values); what the user typed is a property and never read.
  await page.evaluate(`document.querySelector('[name=user]').value = 'typed-secret'; 0`);
  const form = await center('form');
  const whole = await page.pickInfo(form.x, form.y + 20);
  assert.equal(whole.tag, 'form');
  assert.ok(!whole.html.includes('typed-secret') && whole.html.includes('value="alice"'), whole.html);
  const pw = await center('input[type=password]');
  assert.equal((await page.pickInfo(pw.x, pw.y)).password, true);
});

test('duplicate ids are not unique; shadow roots and same-origin iframes are entered', async () => {
  const dup = await center('#dup');
  const d = await page.pickInfo(dup.x, dup.y);
  assert.equal(d.selectorPath.at(-1).idUnique, false);
  assert.deepEqual([d.selectorPath.at(-1).index, d.selectorPath.at(-1).count], [2, 3]);

  const host = await center('#host');
  const s = await page.pickInfo(host.x, host.y);
  assert.equal(s.tag, 'span');
  assert.equal(s.shadow, true);
  assert.deepEqual(s.selectorPath.map((x) => x.tag), ['span']);

  const frame = JSON.parse(await page.evaluate(`(() => { const f = document.getElementById('inner'); const r = f.getBoundingClientRect(); const b = f.contentDocument.getElementById('deep').getBoundingClientRect(); return JSON.stringify({ x: r.left + 12 + b.left + b.width / 2, y: r.top + 12 + b.top + b.height / 2, want: [r.left + 12 + b.left, r.top + 12 + b.top, b.width, b.height] }); })()`));
  const inner = await page.pickInfo(frame.x, frame.y);
  assert.equal(inner.tag, 'button');
  assert.equal(inner.frameURL, 'about:srcdoc');
  assert.deepEqual([inner.rect.x, inner.rect.y, inner.rect.width, inner.rect.height], frame.want);
  assert.match(inner.ref, /^f\d+e\d+$/);
  assert.equal((await page.actionable(inner.ref, 'click')).ok, true);
});

test('picking never changes the page', async () => {
  assert.equal(await page.evaluate('window.__muts'), 0);
  assert.equal(await page.evaluate(`getComputedStyle(document.querySelector('[data-testid=save]')).backgroundColor`), 'rgb(239, 239, 239)');
});

// FT42-03: a picked table (or one of its cells, or an ARIA grid) comes with
// its rendered rows as TSV: header first, cell text flattened, hidden rows
// skipped, at most 500 body rows with the true count.
test('pickInfo reads a picked table as TSV', async () => {
  await page.evaluate('scrollTo(0, 0)');
  const at = async (sel) => { await page.evaluate(`document.querySelector(${JSON.stringify(sel)}).scrollIntoView({ block: 'center' })`); const c = await center(sel); return page.pickInfo(c.x, c.y); };
  const cell = await at('#cell');
  assert.deepEqual(cell.table, { tsv: 'PSM\tQPS\na.b c\t12 3\nx.y\t45', header: true, rows: 2, kept: 2 });
  const grid = await at('#gc');
  assert.deepEqual(grid.table, { tsv: '名\t值\n甲\t1', header: true, rows: 1, kept: 1 });
  const big = await at('#big td');
  assert.equal(big.table.rows, 600);
  assert.equal(big.table.kept, 500);
  assert.equal(big.table.tsv.split('\n').length, 500);
  assert.equal(big.table.header, false);
  assert.equal((await at('[data-testid=save]')).table, undefined, 'not a table');
  await page.evaluate('scrollTo(0, 0)');
});
