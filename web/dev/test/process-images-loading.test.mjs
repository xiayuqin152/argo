// Compact process reads omit embedded image data; explicit full reads and
// process expansion keep images available without changing legacy defaults.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { pageEvents } from './events-harness.mjs';
import { processNeedsImages } from '../../js/agent-answer-model.js';

globalThis.window ??= { addEventListener() {} };
globalThis.document ??= { addEventListener() {}, visibilityState: 'visible' };
globalThis.localStorage ??= { getItem: () => null, setItem() {}, removeItem() {} };
const { createApi } = await import('../../js/api.js');

test('Web detail, member, answer and seen reads opt into compact process images by default', async () => {
  const requests = [];
  const api = createApi({
    hostID: '00000000-0000-4000-8000-00000000000b',
    async fetch(path, init) {
      requests.push({ path, init });
      return new Response(JSON.stringify({}), { headers: { 'Content-Type': 'application/json', ETag: '"x"' } });
    },
  });
  await api.agent('run/a');
  await api.agent('run/a', { kit: true });
  await api.agent('run/a', { images: true });
  await api.agent('run/a', { kit: true, images: true });
  await api.member('run/a', 'task:m');
  await api.member('run/a', 'task:m', { images: true });
  await api.agentAnswer('run/a');
  await api.agentAnswer('run/a', { turn: 2, prompt: 'p1', session: 's1' });
  await api.agentAnswer('run/a', { images: true });
  await api.agentAnswer('run/a', { turn: 2, prompt: 'p1', session: 's1', images: true });
  await api.sessionAnswer('s 1', { ws: 'ws', engine: 'claude' });
  await api.sessionAnswer('s 1', { ws: 'ws', engine: 'claude', images: true });
  await api.agentSeen('run/a', ['q1'], { stateStartedAt: '2026-12-28T00:00:00Z' });
  await api.agentReset('run/a');
  const paths = requests.map((r) => r.path);
  assert.deepEqual(paths, [
    '/api/agents/run%2Fa?images=0',
    '/api/agents/run%2Fa?kit=1&images=0',
    '/api/agents/run%2Fa',
    '/api/agents/run%2Fa?kit=1',
    '/api/agents/run%2Fa/members/task%3Am?images=0',
    '/api/agents/run%2Fa/members/task%3Am',
    '/api/agents/run%2Fa/answer?images=0',
    '/api/agents/run%2Fa/answer?turn=2&prompt=p1&session=s1&images=0',
    '/api/agents/run%2Fa/answer',
    '/api/agents/run%2Fa/answer?turn=2&prompt=p1&session=s1',
    '/api/sessions/s%201/answer?ws=ws&engine=claude&images=0',
    '/api/sessions/s%201/answer?ws=ws&engine=claude',
    '/api/agents/run%2Fa/seen?images=0',
    '/api/agents/run%2Fa/reset?images=0',
  ]);
  assert.ok(requests.every((r) => !r.path.includes('data=')), 'image data never travels in URLs');
  const seen = JSON.parse(requests.at(-2).init.body);
  assert.deepEqual(seen, { waitingIDs: ['q1'], stateStartedAt: '2026-12-28T00:00:00Z' });
});

test('processNeedsImages distinguishes compact metadata from full/legacy payloads', () => {
  assert.equal(processNeedsImages({ process: [] }), false);
  assert.equal(processNeedsImages({ process: [{ type: 'message', text: 'hi' }] }), false);
  assert.equal(processNeedsImages({ process: [{ type: 'message', images: [{ type: 'image/png' }] }] }), true);
  assert.equal(processNeedsImages({ process: [{ type: 'message', images: [{ type: 'image/png', data: 'YWJj' }] }] }), false);
  assert.equal(processNeedsImages({ process: [
    { type: 'message', images: [{ type: 'image/png', data: 'YWJj' }] },
    { type: 'message', images: [{ type: 'image/png' }] },
  ] }), true, 'one compact image still needs the full process');
});

test('readAnswer forwards the images opt-in for agent and external session turns', async () => {
  const calls = [];
  const api = {
    agentAnswer: async (run, pick) => { calls.push(['agent', run, pick]); return { text: 'ok', process: [] }; },
    sessionAnswer: async (id, q) => { calls.push(['session', id, q]); return { text: 'ok', process: [] }; },
  };
  const p = pageEvents([{ file: 'agent-answer.js', names: ['readAnswer'] }], { globals: {
    app: { wsId: 'w1', ui: { ctx: 'root:/fixture' } }, api, activeHostID: () => 'host-a', toastError: () => {}, toast: () => {}, answerable: () => false,
  } });
  const agent = { hostID: 'host-a', ws: 'w1', run: 'run-1' };
  await p.readAnswer(agent);
  await p.readAnswer(agent, { turn: 2 }, { images: true });
  const session = { hostID: 'host-a', ws: 'w1', external: true, session: { engine: 'claude', id: 's-1', source: 'home-a' } };
  await p.readAnswer(session);
  await p.readAnswer(session, {}, { images: true });
  assert.deepEqual(JSON.parse(JSON.stringify(calls)), [
    ['agent', 'run-1', {}],
    ['agent', 'run-1', { turn: 2, images: true }],
    ['session', 's-1', { ws: 'w1', engine: 'claude', source: 'home-a', external: '1' }],
    ['session', 's-1', { ws: 'w1', engine: 'claude', source: 'home-a', external: '1', images: true }],
  ]);
});

test('process messages keep image-only entries and show metadata placeholders until full data loads', () => {
  const file = fs.readFileSync(new URL('../../js/agent-answer.js', import.meta.url), 'utf8');
  const source = file.slice(file.indexOf('function processImages('), file.indexOf('// Feature modules turn spans'));
  const h = (sel, attrs, ...children) => {
    if (!attrs || typeof attrs !== 'object' || Array.isArray(attrs)) { children.unshift(attrs); attrs = {}; }
    return { tag: sel, attrs, children: children.flat(Infinity).filter((x) => x != null && x !== false) };
  };
  let imageMode = 'compact';
  const messageImages = (_text, images) => (imageMode === 'full' && images.every((img) => img.data)
    ? { tag: 'div.message-images', full: images.length, childNodes: images, children: images }
    : { tag: 'div.message-images', childNodes: [], children: [] });
  const sandbox = { h, app: { home: '/home/u' }, renderMarkdown: (text) => [text], messageImages };
  vm.runInNewContext(source + '\nthis.processItem = processItem;', sandbox);
  const link = { cwd: '/repo', hostID: 'host-a', ctx: 'root:/repo' };
  const pinned = { hostID: 'host-a', ws: 'w1', ctx: 'root:/repo' };
  const lite = sandbox.processItem({ type: 'message', role: 'user', text: '', images: [{ type: 'image/png' }] }, link, 3, pinned);
  assert.equal(lite.tag, 'div.answer-msg');
  assert.equal(lite.attrs.dataset.item, '3');
  const placeholder = lite.children.flat(Infinity).find((node) => node?.attrs?.role === 'group');
  assert.ok(placeholder, 'compact image-only message stays visible');
  assert.match(placeholder.children.map((c) => c.children.join('')).join(''), /图片 1 张/);
  imageMode = 'full';
  const full = sandbox.processItem({ type: 'message', role: 'user', text: '', images: [{ type: 'image/png', data: 'YWJj' }] }, link, 4, pinned);
  const strip = full.children.flat(Infinity).find((node) => node?.tag === 'div.message-images');
  assert.equal(strip.full, 1, 'full payload renders the shared image gallery strip');
  const error = sandbox.processItem({ type: 'message', role: 'error', label: '错误', text: 'original failure' }, link, 5, pinned);
  assert.equal(error.attrs.dataset.item, '5');
  assert.ok(error.children.some((node) => node.tag === 'div.md'));
});

test('only enriches the current disclosure, retries after switching turns, and leaves the compact cache intact', async () => {
  const src = fs.readFileSync(new URL('../../js/agent-answer.js', import.meta.url), 'utf8');
  const code = src.slice(src.indexOf('  const answerPick ='), src.indexOf('  const show = () =>'));
  const item = { role: 'user', at: 'a', images: [{ type: 'image/png' }] };
  const entry = { view: { prompt: { nativeId: 'p' }, turn: 1, turns: 2, process: [item] } };
  const full = { ...entry.view, turns: 3, process: [{ ...item, images: [{ type: 'image/png', data: 'png' }] }] };
  let busy = false, result, finish, calls = 0;
  const slot = { replaceWith: v => { result = v; } };
  const proc = { open: true, isConnected: true, querySelector: () => result ? null : slot,
    hasAttribute: () => busy, setAttribute: () => { busy = true; }, removeAttribute: () => { busy = false; } };
  const errors = [];
  const env = { cur: entry, ctl: {}, pinned: {}, processNeedsImages, processImages: imgs => imgs,
    toastError: (...args) => errors.push(args),
    readAnswer: (_pin, pick, flags) => {
      assert.equal(pick.prompt, 'p');
      assert.equal(flags.images, true);
      calls++;
      return new Promise(resolve => { finish = resolve; });
    },
  };
  const load = vm.runInNewContext(code + '\nloadProcessMedia', env);
  const first = load(proc, entry);
  await load(proc, entry);
  assert.equal(calls, 1);
  env.cur = {};
  finish(full);
  await first;
  assert.equal(result, undefined);
  assert.equal(busy, false);
  env.cur = entry;
  const second = load(proc, entry);
  finish({ ...full, prompt: { nativeId: 'wrong' } });
  await second;
  assert.equal(result, undefined);
  assert.equal(errors.length, 1);
  const third = load(proc, entry);
  finish(full);
  await third;
  assert.equal(result[0].data, 'png');
  assert.equal(item.images[0].data, undefined);
  await load(proc, entry);
  assert.equal(calls, 3);
});
