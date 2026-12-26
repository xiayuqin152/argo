import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { handoffCache } from '../../js/automation-model.js';

const readWeb = (rel) => fs.readFileSync(new URL('../../' + rel, import.meta.url), 'utf8');

test('api.js detaches EarlySocket/LiveSocket handlers, drains early replay events outside _connect scope, and cleans anySignal fallback listeners', () => {
  const src = readWeb('js/api.js');
  assert.ok(src.includes('static _scheduleEarlyReplay(events, isCurrent, install, onopen, onmessage, onclose)'), 'replay helper isolated as LiveSocket static method outside _connect lexical scope');
  assert.ok(src.includes('if (!isCurrent()) return;'), 'stale or closed LiveSocket skips install() during early replay');
  assert.ok(src.includes('events.length = 0;'), 'replayed early events array is emptied immediately');
  assert.ok(src.includes('merged?.cleanup?.()'), 'readOnce removes fallback abort listeners in finally');
  assert.ok(src.includes('static _detachSocket(ws)'), 'LiveSocket defines self-contained _detachSocket helper');
  assert.ok(src.includes('LiveSocket._detachSocket(ws)'), 'closed/replaced LiveSocket WebSockets detach event closures');
  assert.ok(src.includes('ws.onopen = ws.onmessage = ws.onclose = ws.onerror = null;'), 'EarlySocket detaches event closures inline');
});

test('cmdblocks.js releases scrolled-out decorations instead of leaving disposed markers pinned', () => {
  const src = readWeb('js/cmdblocks.js');
  assert.ok(src.includes("const wasAnchor = field === 'prompt' || (field === 'start' && !r.marks.prompt);"));
  assert.ok(src.includes('deco.onDispose?.(() => {'));
});

test('termflow.js hoists chunk byte length so pre-merge Uint8Arrays are not captured by write callbacks', () => {
  const src = readWeb('js/termflow.js');
  assert.ok(src.includes('const len = b.length;'));
  assert.ok(src.includes('if (ack) this.ackNow(len);'));
});

test('ChatRail and AgentRail bind document pointerdown/keydown listeners lazily and slot-key excerpt cache', () => {
  const chatRail = readWeb('js/agent-chat-rail.js');
  assert.ok(chatRail.includes('this.docListenersBound = false;'));
  assert.ok(chatRail.includes('cachedMarkdownExcerpt(text, slotKey = null)'));

  const agentRail = readWeb('js/agentrail.js');
  assert.ok(agentRail.includes('this.docListenersBound = false;'));
  assert.ok(!agentRail.includes('makeTurnIndex('), 'unused turnIndex allocation removed from AgentRail');
});

test('automation handoffCache.delete removes closed terminal state and change counters', async () => {
  const cache = handoffCache({
    on: () => true,
    get: async () => ({ all: true, blocks: [1, 2] }),
    put: async (_id, _seq, val) => ({ all: !!val, blocks: [] }),
  });
  await cache.load({ id: 't-dead' });
  assert.deepEqual(cache.cached({ id: 't-dead' }), { all: true, blocks: [1, 2] });
  cache.delete('t-dead');
  assert.equal(cache.cached({ id: 't-dead' }), null);
});
