// FT73-02 / FT134-03: the page keeps the last 50 toasts; the list shows the
// current page load first (errors first, each group newest first), then what
// came before the latest reloads, each behind a divider. A toast whose text
// changes in place (toastUpdate) stays one entry.
import test from 'node:test';
import assert from 'node:assert/strict';
import { createToastLog, TOAST_LOG_MAX, ENTRY_CHARS, STORE_KEY } from '../../js/toast-log.js';

const memStore = () => { const m = new Map(); return { getItem: (k) => m.get(k) ?? null, setItem: (k, v) => { m.set(k, String(v)); }, m }; };
const texts = (log, n = Infinity) => log.list().map((e) => (e.divider ? `— ${e.at}` : e.text.slice(0, n)));

test('keeps only the newest TOAST_LOG_MAX entries', () => {
  const log = createToastLog();
  for (let i = 0; i < TOAST_LOG_MAX + 3; i++) log.add('', `第 ${i} 条`);
  const t = texts(log);
  assert.equal(t.length, TOAST_LOG_MAX);
  assert.equal(t[0], `第 ${TOAST_LOG_MAX + 2} 条`);
  assert.equal(t.at(-1), '第 3 条');
});

test('errors first, then the rest, each newest first', () => {
  const log = createToastLog();
  for (const [kind, text, at] of [['err', 'e1', 1], ['', 'i1', 2], ['warn', 'w1', 3], ['err', 'e2', 4], ['', 'i2', 5]]) log.add(kind, text, { where: '工作区 A', at });
  assert.deepEqual(texts(log), ['e2', 'e1', 'i2', 'w1', 'i1']);
  const { id, kind, text, where, at } = log.list()[0];
  assert.deepEqual({ id, kind, text, where, at }, { id: 4, kind: 'err', text: 'e2', where: '工作区 A', at: 4 });
});

test('update changes the entry in place', () => {
  const log = createToastLog();
  const e = log.add('warn', '连接断开');
  log.update(e, '连接断开（第 2 次）');
  assert.deepEqual(texts(log), ['连接断开（第 2 次）']);
});

// FT142-01: a toast's button is kept with its entry and runs once, whether
// clicked on the toast or in the list.
test('take hands out one of the entry actions once', () => {
  const log = createToastLog();
  const ran = [];
  const e = log.add('', '新端口 3000', { acts: [{ label: 'Argo 打开', run: () => ran.push('argo') }, { label: '系统浏览器', run: () => ran.push('system') }] });
  const plain = log.add('', '已保存');
  assert.deepEqual(log.list()[1].acts.map((a) => a.label), ['Argo 打开', '系统浏览器']);
  log.take(e, 1)?.();
  log.take(e, 0)?.();
  log.take(e, 1)?.();
  assert.deepEqual(ran, ['system'], 'the first button used wins; the entry is then done');
  assert.equal(e.done, true);
  assert.equal(log.take(plain), null);
});

// FT134-03: a reload in the same window keeps the list. What was stored is
// masked first, then cut; buttons do not survive (their code is gone).
test('a reload keeps the entries behind a divider, masked then cut', () => {
  const store = memStore();
  const first = createToastLog({ store, now: () => 1000 });
  const long = 'git push 失败：remote: token=abc123def456 ' + '测'.repeat(3000);
  first.add('err', long, { where: 'svc-web — demo', at: 1100, acts: [{ label: '打开', run: () => {} }], detail: 'GET /api/x?t=abc123' });
  first.update(first.add('', '已保存', { at: 1200 }), '已保存（2）');
  assert.equal(first.list()[0].text, long, 'the page that showed it keeps the text as shown');

  const second = createToastLog({ store, now: () => 5000 });
  second.add('err', '读取失败', { at: 5100 });
  const list = second.list();
  assert.deepEqual(texts(second, 29), ['读取失败', '— 5000', 'git push 失败：remote: token=***', '已保存（2）']);
  const old = list[2];
  assert.equal(Array.from(old.text).length, ENTRY_CHARS + 1, 'cut at ENTRY_CHARS code points plus …');
  assert.ok(!old.acts && !old.text.includes('abc123') && old.detail === 'GET /api/x?t=***', 'stored text and detail are masked; the button is gone');
  assert.equal(new Set(list.filter((e) => !e.divider).map((e) => e.id)).size, 3, 'ids stay unique across loads');

  const third = createToastLog({ store, now: () => 9000 });
  assert.deepEqual(texts(third, 29), ['— 9000', '读取失败', '— 5000', 'git push 失败：remote: token=***', '已保存（2）'], 'a reload with nothing new yet starts with its divider');
});

test('the cap counts every load, and an unreadable store starts over', () => {
  const store = memStore();
  const a = createToastLog({ store, now: () => 1 });
  for (let i = 0; i < TOAST_LOG_MAX; i++) a.add('', `旧 ${i}`, { at: 2 });
  const b = createToastLog({ store, now: () => 3 });
  b.add('', '新', { at: 4 });
  assert.equal(b.list().filter((e) => !e.divider).length, TOAST_LOG_MAX);
  assert.ok(!texts(b).includes('旧 0'));

  store.setItem(STORE_KEY, '{not json');
  const c = createToastLog({ store, now: () => 5 });
  assert.deepEqual(texts(c), []);
  c.add('', '重新开始', { at: 6 });
  assert.deepEqual(JSON.parse(store.getItem(STORE_KEY)).items.map((e) => e.text), ['重新开始']);
});

// sessionStorage can refuse (quota, a locked-down profile): the list still
// works for this page and the toast still shows.
test('a store that refuses writes keeps the in-page list', () => {
  const refuse = { getItem: () => null, setItem: () => { throw new DOMException('quota', 'QuotaExceededError'); } };
  const log = createToastLog({ store: refuse, now: () => 1 });
  log.add('err', '保存失败', { at: 2 });
  assert.deepEqual(texts(log), ['保存失败']);
});

// Masking first: a key cut in half by ENTRY_CHARS no longer has the shape
// the rules know, so cutting first would store its first half.
test('a key at the cut is masked before the cut', () => {
  const store = memStore();
  const log = createToastLog({ store, now: () => 1 });
  log.add('err', '测'.repeat(ENTRY_CHARS - 12) + ' sk-ant-api03-AbCdEfGhIjKlMnOp', { at: 2 });
  const [saved] = JSON.parse(store.getItem(STORE_KEY)).items;
  assert.ok(!saved.text.includes('sk-ant'), saved.text.slice(-20));
});
