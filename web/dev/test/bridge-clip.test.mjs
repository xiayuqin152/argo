// bridge.js clipboard entries (MAC-01 / MAC-02) with a stand-in window: the
// Mac shell's message handler and capability object, or a plain browser.
import test from 'node:test';
import assert from 'node:assert/strict';

const posts = [];
const win = new EventTarget();
globalThis.window = win;
const nav = { userActivation: { isActive: false }, clipboard: { writes: [], writeText(t) { this.writes.push(t); return Promise.resolve(); } } };
Object.defineProperty(globalThis, 'navigator', { value: nav, configurable: true });
const bridge = await import('../../js/bridge.js');

const shell = (caps, answer) => {
  win.loom = { shell: { build: 1, caps } };
  win.webkit = { messageHandlers: { loom: { postMessage: (m) => {
    posts.push(m);
    if (m.type === 'clipboardImage' && answer) {
      setTimeout(() => win.dispatchEvent(Object.assign(new Event('loom:native'), { detail: { type: 'clipboardImage', id: m.id, ...answer } })), 1);
    }
  } } } };
};
const browser = () => { delete win.loom; delete win.webkit; };

test('OSC 52 text goes to a shell with clipboard.write, never to navigator.clipboard', () => {
  posts.length = 0; nav.clipboard.writes.length = 0;
  shell(['clipboard.write']);
  nav.userActivation.isActive = true;
  bridge.writeClipboardText('hi');
  assert.deepEqual(posts, [{ hostID: 'self', type: 'clipboardWrite', text: 'hi' }]);
  assert.deepEqual(nav.clipboard.writes, []);
});

test('an old shell without the capability drops the write', () => {
  posts.length = 0; nav.clipboard.writes.length = 0;
  shell([]);
  nav.userActivation.isActive = true;
  bridge.writeClipboardText('hi');
  assert.deepEqual(posts, []);
  assert.deepEqual(nav.clipboard.writes, []);
});

test('a plain browser writes only during a user activation', () => {
  posts.length = 0; nav.clipboard.writes.length = 0;
  browser();
  nav.userActivation.isActive = false;
  bridge.writeClipboardText('quiet');
  assert.deepEqual(nav.clipboard.writes, []);
  nav.userActivation.isActive = true;
  bridge.writeClipboardText('typed');
  assert.deepEqual(nav.clipboard.writes, ['typed']);
});

test('clipboardImage resolves with the shell answer for its own id', async () => {
  posts.length = 0;
  shell(['clipboard.image'], { png: 'iVBORw0KGgo=' });
  assert.equal(bridge.canAskClipboardImage(), true);
  const [a, b] = await Promise.all([bridge.clipboardImage(), bridge.clipboardImage()]);
  assert.equal(posts.length, 2);
  assert.notEqual(posts[0].id, posts[1].id);
  assert.equal(a.png, 'iVBORw0KGgo=');
  assert.equal(a.id, posts[0].id);
  assert.equal(b.id, posts[1].id);
});

test('clipboardImage is null only when no supported shell can be asked', async () => {
  shell([]);
  assert.equal(bridge.canAskClipboardImage(), false);
  assert.equal(await bridge.clipboardImage(), null);
  browser();
  assert.equal(bridge.canAskClipboardImage(), false);
  assert.equal(await bridge.clipboardImage(), null);
});

test('clipboardImage distinguishes no image, failed reads and denied reads', async () => {
  for (const answer of [{ none: true }, { failed: true }, { denied: true }]) {
    shell(['clipboard.image'], answer);
    const got = await bridge.clipboardImage();
    for (const [key, value] of Object.entries(answer)) assert.equal(got[key], value);
  }
});

test('clipboardImage reports timeout and a refused bridge post as failed reads', async () => {
  shell(['clipboard.image'], null); // the shell never answers
  const t0 = Date.now();
  assert.deepEqual(await bridge.clipboardImage(), { failed: true, reason: 'timeout' });
  assert.ok(Date.now() - t0 >= bridge.CLIP_ANSWER_MS - 50, 'waits for the answer bound');
  win.webkit.messageHandlers.loom.postMessage = () => { throw Error('fixture: post refused'); };
  assert.deepEqual(await bridge.clipboardImage(), { failed: true, reason: 'unavailable' });
});

test('screenCapture waits for its own answer and is null without screen.capture', async () => {
  posts.length = 0;
  shell(['screen.capture']);
  const pending = bridge.screenCapture();
  assert.deepEqual(posts.map((m) => m.type), ['screenCapture']);
  // An answer for another id does not settle it; the user may frame for long.
  win.dispatchEvent(Object.assign(new Event('loom:native'), { detail: { type: 'screenCapture', id: posts[0].id + 99, cancelled: true } }));
  win.dispatchEvent(Object.assign(new Event('loom:native'), { detail: { type: 'screenCapture', id: posts[0].id, png: 'AA==' } }));
  assert.equal((await pending).png, 'AA==');
  shell(['clipboard.image']);
  assert.equal(await bridge.screenCapture(), null);
  browser();
  assert.equal(await bridge.screenCapture(), null);
});
