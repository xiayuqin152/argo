import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

class TextNode {
  constructor(text) { this.textContent = String(text); }
}
class FakeNode {
  constructor(sel) { this.sel = sel; this.attrs = {}; this.dataset = {}; this.children = []; this._text = ''; this.hidden = false; this.disabled = false; }
  append(...kids) { this.children.push(...flat(kids)); }
  replaceChildren(...kids) { this._text = ''; this.children = flat(kids); }
  setAttribute(name, value) { this.attrs[name] = String(value); }
  get textContent() { return this._text + this.children.map((kid) => kid.textContent).join(''); }
  set textContent(value) { this._text = String(value); this.children = []; }
}
const flat = (kids) => kids.flat(Infinity).filter((kid) => kid !== null && kid !== undefined && kid !== false).map((kid) => kid instanceof FakeNode || kid instanceof TextNode ? kid : new TextNode(kid));
function h(sel, attrs, ...kids) {
  const node = new FakeNode(sel);
  if (attrs && (typeof attrs !== 'object' || attrs instanceof FakeNode || Array.isArray(attrs))) { kids.unshift(attrs); attrs = null; }
  for (const [key, value] of Object.entries(attrs || {})) {
    if (value === undefined || value === null || value === false) continue;
    if (key === 'dataset') Object.assign(node.dataset, value);
    else node.attrs[key] = value;
    if (key === 'hidden') node.hidden = !!value;
    if (key === 'disabled') node.disabled = !!value;
  }
  node.append(...kids);
  return node;
}
function descendants(node) {
  return node.children.flatMap((kid) => kid instanceof FakeNode ? [kid, ...descendants(kid)] : []);
}
const button = (node, label) => descendants(node).find((kid) => kid.sel.startsWith('button') && kid.attrs['aria-label'] === label);
const row = (node, id) => descendants(node).find((kid) => kid.dataset.session === id);

function harness(pages, { restore } = {}) {
  const calls = [], restored = [], notices = [], errors = [], modals = [];
  const client = {
    sessionTrash: async (params, signal) => {
      calls.push({ params, signal });
      const page = typeof pages === 'function' ? pages(params) : pages;
      if (!page) throw new Error('missing fixture page');
      return page;
    },
    restoreSession: restore || (async (token) => { restored.push(token); return { restored: true }; }),
  };
  const source = fs.readFileSync(new URL('../../js/session-trash.js', import.meta.url), 'utf8')
    .replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const sandbox = {
    h, AbortController,
    apiFor: (host) => { calls.push({ host }); return client; },
    modal: async (options) => { modals.push(options); return null; },
    toast: (message) => notices.push(message),
    toastError: (...args) => errors.push(args),
    fullText: (value) => value,
    engineLabel: (engine) => engine.toUpperCase(),
  };
  vm.runInNewContext(source + '\nthis.create = createSessionTrashView; this.open = openSessionTrash;', sandbox);
  return { client, calls, restored, notices, errors, modals, create: sandbox.create, open: sandbox.open };
}

const receipt = (id) => ({ token: `token-${id}`, engine: 'claude', id, originalPath: `/private/sessions/${id}.jsonl`, deletedAt: '2026-11-10T01:00:00Z', expiresAt: '2026-11-17T01:00:00Z' });

test('trash view paints metadata, warnings and bounded pages', async () => {
  const h = harness((params) => params.offset === 0
    ? { entries: [receipt('a'), receipt('b')], total: 3, offset: 0, nextOffset: 2, warnings: ['broken manifest'] }
    : { entries: [receipt('c')], total: 3, offset: 2, nextOffset: 0 });
  const view = h.create(h.client);
  await view.load();
  assert.equal(view.node.textContent.includes('/private/sessions/a.jsonl'), true);
  assert.equal(view.node.textContent.includes('2026-11-17T01:00:00Z'), true);
  assert.equal(view.node.textContent.includes('broken manifest'), true);
  assert.deepEqual({ ...h.calls[0].params }, { offset: 0, limit: 100 });
  const next = descendants(view.node).find((kid) => kid.textContent === '下一页');
  assert.equal(next.disabled, false);
  await next.attrs.onclick();
  assert.deepEqual({ ...h.calls[1].params }, { offset: 2, limit: 100 });
  assert.ok(row(view.node, 'c'));
  assert.equal(row(view.node, 'a'), undefined);
  view.dispose();
});

test('successful restore refreshes both lists and permits the next restore', async () => {
  let remaining = [receipt('a'), receipt('b')];
  const refreshed = [];
  const h = harness(() => ({ entries: remaining, total: remaining.length, offset: 0, nextOffset: 0 }), {
    restore: async (token) => { remaining = remaining.filter((entry) => entry.token !== token); },
  });
  const view = h.create(h.client, { onRestored: (entry) => refreshed.push(entry.id) });
  await view.load();
  await button(view.node, '恢复 a').attrs.onclick();
  assert.equal(row(view.node, 'a'), undefined);
  assert.ok(row(view.node, 'b'));
  assert.deepEqual(refreshed, ['a']);
  await button(view.node, '恢复 b').attrs.onclick();
  assert.equal(view.node.textContent.includes('回收站为空'), true);
  assert.deepEqual(refreshed, ['a', 'b']);
  assert.deepEqual(h.notices, ['已恢复会话', '已恢复会话']);
  view.dispose();
});

test('restore failure keeps the receipt and announces the server reason inline', async () => {
  const h = harness({ entries: [receipt('a')], total: 1, offset: 0, nextOffset: 0 }, {
    restore: async () => { throw new Error('原会话日志路径已存在，未覆盖：/private/sessions/a.jsonl'); },
  });
  let refreshed = 0;
  const view = h.create(h.client, { onRestored: () => refreshed++ });
  await view.load();
  const restore = button(view.node, '恢复 a');
  await restore.attrs.onclick();
  const alert = descendants(row(view.node, 'a')).find((kid) => kid.attrs.role === 'alert');
  assert.equal(alert.hidden, false);
  assert.match(alert.textContent, /恢复失败：原会话日志路径已存在/);
  assert.equal(restore.disabled, false);
  assert.equal(refreshed, 0);
  view.dispose();
});

test('dialog uses the captured host API and shared modal lifecycle', async () => {
  const h = harness({ entries: [], total: 0, offset: 0, nextOffset: 0 });
  await h.open('host-a');
  assert.equal(h.calls[0].host, 'host-a');
  assert.equal(h.calls[1].params.offset, 0);
  assert.equal(h.modals.length, 1);
  assert.equal(h.modals[0].title, '会话回收站');
  h.modals[0].init({ box: { classList: { add: (name) => assert.equal(name, 'session-trash-dialog') } } });
});
