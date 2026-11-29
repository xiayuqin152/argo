// E1 guard: the page has no window-message path into the VS Code bridge.
//
// An editor iframe is cross-origin, and a `message` listener that forwarded
// `event.data.type` to `onBridge` handlers would let one host's editor speak
// for the active host's terminals/agents. The bridge has exactly one inbound
// channel (the host-bound WebSocket); this test fails if a window `message`
// listener or a page -> editor `postMessage` is ever added back.
// node --test web/dev/test/editor-message-guard.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..', 'js');

function files(dir) {
  return fs.readdirSync(dir, { withFileTypes: true }).flatMap((entry) => {
    const full = path.join(dir, entry.name);
    return entry.isDirectory() ? files(full) : entry.name.endsWith('.js') ? [full] : [];
  });
}

const source = (name) => fs.readFileSync(path.join(ROOT, name), 'utf8');

test('no page module listens for window messages or posts to the editor', () => {
  for (const file of files(ROOT)) {
    const rel = path.relative(ROOT, file).split(path.sep).join('/');
    const text = fs.readFileSync(file, 'utf8');
    assert.doesNotMatch(text, /addEventListener\s*\(\s*['"`]message['"`]/, `${rel} must not listen for window messages`);
    assert.doesNotMatch(text, /\bwindow\s*\.\s*onmessage\b/, `${rel} must not install window.onmessage`);
    assert.doesNotMatch(text, /\b(?:window|parent|top)\s*\.\s*postMessage\s*\(/, `${rel} must not post window messages`);
    assert.doesNotMatch(text, /\bpostToEditor\b|\bacceptEditorMessage\b|\bregisterEditorFrame\b/, `${rel} must not carry the removed editor message channel`);
  }
});

test('vsbridge dispatches only from its host-bound socket', () => {
  const bridge = source('vsbridge.js');
  // The only handler lookup is inside the host-bound event feed callback.
  const start = bridge.indexOf("subscribeFeed('bridge', wsId");
  const onText = bridge.slice(start, bridge.indexOf('onStale:', start));
  assert.ok(onText.includes('client: activeClient()'), 'subscription binds the source host');
  assert.ok(onText.includes('if (own !== generation) return'), 'retired host subscriptions cannot dispatch');
  assert.ok(onText.includes('extra.get('), 'bridge handlers are reached from the socket');
  assert.equal((bridge.match(/extra\.get\(/g) || []).length, (onText.match(/extra\.get\(/g) || []).length,
    'no handler lookup may exist outside the socket callback');
  assert.doesNotMatch(bridge, /\bmessage\s*:\s*\(/, 'no message-event property');
});

test('editor-origin has no window-message validator left', () => {
  const origin = source('editor-origin.js');
  assert.doesNotMatch(origin, /editorMessageHost|acceptEditorMessage|postMessage/);
});
