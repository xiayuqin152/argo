// Token-saving snapshots and find in real headless Chromium: --diff against
// the last snapshot, --viewport, --max, --root, and getBy* semantics.
import test from 'node:test';
import assert from 'node:assert/strict';
import { openPage, serve } from '../browser-agent-page.mjs';

const items = Array.from({ length: 60 }, (_, i) => `<li><a href="#i${i}">条目 ${i}</a></li>`).join('');
const fixture = `<!doctype html><meta charset="utf-8"><title>快照</title>
<style>body { margin: 0; font: 14px sans-serif; } li { height: 40px; }</style>
<main>
  <h1>订单</h1>
  <form id="form" aria-label="筛选">
    <label for="kw">关键词</label><input id="kw" placeholder="输入订单号">
    <label><input type="checkbox" id="paid"> 已付款</label>
    <button type="button" id="search">搜索</button>
    <button type="button" data-testid="reset">重置条件</button>
    <button type="button" style="display:none">隐藏的搜索</button>
  </form>
  <p id="status">共 0 条</p>
  <ul id="list">${items}</ul>
  <iframe id="frame" srcdoc="<button>框内搜索</button>"></iframe>
</main>
<script>
  document.getElementById('search').addEventListener('click', () => {
    document.getElementById('status').textContent = '共 3 条';
    const h = document.createElement('h2'); h.textContent = '结果'; document.querySelector('main').insertBefore(h, document.getElementById('list'));
  });
</script>`;

let page, server;
const ref = (text, re) => { const m = re.exec(text); assert.ok(m, `${re} not in\n${text}`); return m[1]; };

test.before(async () => {
  server = await serve({ '/': fixture });
  page = await openPage({ width: 1000, height: 600 });
  await page.goto(server.origin + '/');
  await page.evaluate(`new Promise(r => { const f = document.getElementById('frame'); if (f.contentDocument?.querySelector('button')) r(); else f.onload = r; })`);
  await page.frames.waitFrames(1);
});
test.after(async () => { await page?.close(); await server?.close(); });

test('diff: first call has no baseline, then only changed lines with their ancestors', async () => {
  const first = await page.snapshot({ diff: true });
  assert.equal(first.diff, false);
  assert.match(first.text, /^\[没有可比较的上次快照/);
  assert.match(first.text, /button "搜索"/);
  const same = await page.snapshot({ diff: true });
  assert.equal(same.diff, true);
  assert.equal(same.text, '[与上次快照相比没有变化]');
  const search = ref(first.text, /button "搜索" (?:\[active\] )?\[ref=(e\d+)\]/);
  await page.click(await page.actionable(search, 'click'));
  const d = await page.snapshot({ diff: true });
  assert.equal(d.diff, true);
  const lines = d.text.split('\n');
  assert.match(lines[0], /^\[与上次快照相比：\+\d+ -\d+ 行\]$/);
  assert.ok(lines.some((l) => /^\+ \s*- heading "结果" \[level=2\]/.test(l)), d.text);
  assert.ok(lines.some((l) => /^- \s*- paragraph \[ref=e\d+\]: 共 0 条/.test(l)), d.text);
  assert.ok(lines.some((l) => /^\+ \s*- paragraph \[ref=e\d+\]: 共 3 条/.test(l)), d.text);
  // Unchanged context: the ancestor main element, not the unchanged list.
  assert.ok(lines.some((l) => /^ {2}\s*- main/.test(l)), d.text);
  assert.ok(!d.text.includes('条目 30'), 'unchanged siblings are not repeated');
  assert.ok(d.text.length < first.text.length / 4, `${d.text.length} vs ${first.text.length}`);
});

test('viewport keeps elements near the viewport and says what it left out', async () => {
  const full = await page.snapshot({});
  const v = await page.snapshot({ viewport: true });
  assert.match(v.text, /条目 0/);
  assert.doesNotMatch(v.text, /条目 59/);
  assert.match(v.text, /\[--viewport：省略视口外 \d+ 行\]/);
  assert.ok(v.lines < full.lines, `${v.lines} < ${full.lines}`);
  await page.evaluate('document.querySelector(\'a[href="#i59"]\').scrollIntoView()');
  const bottom = await page.snapshot({ viewport: true });
  assert.match(bottom.text, /条目 59/);
  assert.doesNotMatch(bottom.text, /条目 0"/);
  await page.evaluate('scrollTo(0, 0)');
});

test('max truncates with a note; root limits the snapshot to one subtree', async () => {
  const m = await page.snapshot({ max: 5 });
  const lines = m.text.split('\n').filter((l) => !/^\[与上次快照相同的行占/.test(l));
  assert.equal(lines.length, 6);
  assert.match(lines[5], /^\[已截断：还有 \d+ 行；用 --root @eN、--viewport 或 find 缩小范围\]$/);
  const full = await page.snapshot({});
  const form = ref(full.text, /form "筛选" \[ref=(e\d+)\]/);
  const r = await page.snapshot({ root: '@' + form });
  assert.match(r.text, /^- form "筛选"/);
  assert.match(r.text, /textbox "关键词"/);
  assert.doesNotMatch(r.text, /条目/);
  // A root keeps its own diff baseline.
  assert.equal((await page.snapshot({ root: form, diff: true })).text, '[与上次快照相比没有变化]');
});

test('interactive snapshot lists only actionable elements, refs match the full snapshot', async () => {
  const full = await page.snapshot({});
  const i = await page.snapshot({ interactive: true });
  assert.doesNotMatch(i.text, /heading/);
  assert.equal(ref(i.text, /button "搜索" (?:\[active\] )?\[ref=(e\d+)\]/), ref(full.text, /button "搜索" (?:\[active\] )?\[ref=(e\d+)\]/));
});

test('a snapshot taken again says how much of it is unchanged and points at --diff', async () => {
  const full = await page.snapshot({});
  const list = '@' + ref(full.text, /- list \[ref=(e\d+)\]/);
  const first = await page.snapshot({ root: list });
  assert.doesNotMatch(first.text, /与上次快照相同/, 'no earlier snapshot of this root, nothing to compare');
  const again = await page.snapshot({ root: list });
  assert.match(again.text, /\n\[与上次快照相同的行占 100%（共 \d+ 行）；操作后只想看变化，用 --diff\]$/);
  assert.equal(again.lines, first.lines, 'the note is not counted as a snapshot line');
  // Asking for the diff is the answer, not a repeat.
  assert.doesNotMatch((await page.snapshot({ root: list, diff: true })).text, /与上次快照相同/);
  // The interactive list taken after the full one shares its lines (refs stay with their elements).
  await page.snapshot({});
  assert.match((await page.snapshot({ interactive: true })).text, /\n\[与上次快照相同的行占 \d+%（共 \d+ 行）；/);
  // A page that really changed is not "the same".
  await page.evaluate(`document.getElementById('list').innerHTML = ${JSON.stringify(Array.from({ length: 60 }, (_, i) => `<li><a href="#n${i}">新条目 ${i}</a></li>`).join(''))}`);
  assert.doesNotMatch((await page.snapshot({ root: list })).text, /与上次快照相同/);
  // A short snapshot is cheap to read again: no note.
  const small = '@' + ref(full.text, /form "筛选" \[ref=(e\d+)\]/);
  await page.snapshot({ root: small });
  assert.doesNotMatch((await page.snapshot({ root: small })).text, /与上次快照相同/);
});

test('a diff of a page that was mostly replaced is a re-read the way the last read went, not a bigger diff', async () => {
  // A route change: sixty other links and sixty paragraphs in place of the list.
  const replaced = Array.from({ length: 60 }, (_, i) => `<li><a href="#r${i}">路由条目 ${i}</a> 说明文字第 ${i} 段，这一行只是文字</li>`).join('');
  const reset = (html) => page.evaluate(`document.getElementById('list').innerHTML = ${JSON.stringify(html)}`);
  await reset(Array.from({ length: 60 }, (_, i) => `<li><a href="#i${i}">条目 ${i}</a></li>`).join(''));
  await page.snapshot({ interactive: true });
  await reset(replaced);
  const moved = await page.snapshot({ diff: true });
  assert.match(moved.text, /^\[变化太多，返回完整快照；上次是 -i，这次同样只列可交互元素，要整页文字用 snapshot\]\n/);
  assert.doesNotMatch(moved.text, /^\+ /m, 'no diff lines');
  assert.match(moved.text, /link "路由条目 59"/);
  assert.doesNotMatch(moved.text, /说明文字/, 'the way the last read went: interactive elements only');
  assert.equal(moved.diff, false);
  // The re-read is the new baseline: a small change is a diff again.
  await page.evaluate(`document.querySelector('#list li').insertAdjacentHTML('afterend', '<li><a href="#extra">额外条目</a></li>')`);
  const small = await page.snapshot({ diff: true });
  assert.match(small.text, /^\[与上次快照相比：\+\d+ -0 行\]/);
  assert.equal(small.diff, true);
  // After a whole non-interactive read the fallback is the whole read, as before.
  await page.snapshot({});
  await reset(Array.from({ length: 60 }, (_, i) => `<li><a href="#z${i}">另一批 ${i}</a> 又一段文字 ${i}</li>`).join(''));
  const full = await page.snapshot({ diff: true });
  assert.match(full.text, /^\[变化太多，返回完整快照\]\n/);
  assert.match(full.text, /又一段文字 59/);
  assert.doesNotMatch(full.text, /^\+ /m);
  // A local change after an interactive read stays a diff that carries its text.
  await page.snapshot({ interactive: true });
  await page.evaluate(`document.querySelector('#list li').insertAdjacentHTML('afterend', '<li>只是新增的一行文字</li>')`);
  const text = await page.snapshot({ diff: true });
  assert.match(text.text, /\+ .*只是新增的一行文字/);
});

test('find: getByRole with name (substring, case-insensitive) and --exact', async () => {
  const r = await page.find({ role: 'button', name: '搜索' });
  // Substring match like getByRole: the iframe's 框内搜索 matches too, the
  // hidden 隐藏的搜索 does not; the top document comes first.
  assert.deepEqual(r.matches.map((m) => m.name), ['搜索', '框内搜索']);
  const all = await page.find({ role: 'button' });
  assert.ok(all.matches.some((m) => /^f\d+e\d+$/.test(m.ref) && m.name === '框内搜索'), JSON.stringify(all));
  assert.ok(!all.matches.some((m) => m.name === '隐藏的搜索'));
  const inexact = await page.find({ role: 'button', name: '搜' });
  assert.equal(inexact.total, 2);
  assert.equal((await page.find({ role: 'button', name: '搜', exact: true })).total, 0);
  assert.match(r.matches[0].line, /^- button "搜索" \[ref=e\d+\]$/);
  // The ref is the same one snapshots use, and is actionable.
  const full = await page.snapshot({});
  assert.equal(r.matches[0].ref, ref(full.text, /button "搜索" (?:\[active\] )?\[ref=(e\d+)\]/));
  assert.equal((await page.actionable(r.matches[0].ref, 'click')).ok, true);
});

test('find: text, label, placeholder, testId, limit and root', async () => {
  assert.deepEqual((await page.find({ text: '共 3' })).matches.map((m) => m.role), ['paragraph']);
  const label = await page.find({ label: '关键词' });
  assert.deepEqual(label.matches.map((m) => [m.role, m.name]), [['textbox', '关键词']]);
  assert.equal(label.selector, 'internal:label="关键词"i');
  const ph = await page.find({ placeholder: '订单号' });
  assert.equal(ph.matches[0].ref, label.matches[0].ref);
  assert.equal((await page.find({ testId: 'reset' })).matches[0].name, '重置条件');
  const limited = await page.find({ role: 'link', limit: 3 });
  assert.equal(limited.matches.length, 3);
  assert.equal(limited.total, 60);
  const full = await page.snapshot({});
  const form = ref(full.text, /form "筛选" \[ref=(e\d+)\]/);
  assert.equal((await page.find({ role: 'link', root: form })).total, 0);
  assert.equal((await page.find({ role: 'checkbox', root: form })).matches[0].name, '已付款');
  await assert.rejects(page.find({ role: 'button', text: '搜索' }), /find 需要 role、text、label、placeholder、testId 之一/);
  await assert.rejects(page.find({ name: '搜索' }), /find 需要/);
});
