import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';

const sourcePath = process.env.ATTACHMENT_RECOVERY_SOURCE || fileURLToPath(new URL('../../js/terminals.js', import.meta.url));
const source = fs.readFileSync(sourcePath, 'utf8');
const start = source.indexOf("  async pasteImages(files, text = '') {");
const end = source.indexOf('\n  // Resolve the raw http', start);
assert.ok(start >= 0 && end > start, 'production pasteImages boundaries changed');
const methods = source.slice(start, end);
const deferred = () => {
  let resolve;
  const promise = new Promise(done => { resolve = done; });
  return { promise, resolve };
};
const image = name => new File(['controlled image'], name, { type: 'image/png' });

function terminal() {
  const uploads = [], requests = [], toasts = [], copies = [];
  const state = { host: 'host', app: { wsId: 'workspace' } };
  let next = 0;
  const identity = () => p.agent
    ? { run: p.agent.run, engine: p.agent.engine, session: p.agent.session }
    : { engine: p.info.unmanaged?.engine, session: p.info.unmanaged?.session?.id, pid: 123, start: '456', started: '2026-11-14T00:00:00Z' };
  const context = {
    app: state.app, activeHostID: () => state.host, panes: { get: () => p },
    newAttemptID: () => `attempt-${++next}`,
    apiFor: hostID => ({
      async terminalChat() { return { identity: identity() }; },
      async pasteImage(file) { uploads.push(file.name); return { path: `/uploads/${file.name}` }; },
      async terminalWrite(id, text, opts) { requests.push({ kind: 'write', hostID, id, text, opts }); return {}; },
    }),
    agentDeliver: request => { requests.push({ kind: 'agent', ...request }); return { ok: true }; },
    async orderedWrite(id, fn, handled) {
      try { return (await fn(null)) !== false; }
      catch (error) { handled?.(error); return false; }
    },
    toast: (message, kind, opts) => toasts.push({ message, kind, opts }),
    toastError: (message, error) => toasts.push({ message: message + error.message, kind: 'err' }),
    copyText: async text => { copies.push(text); return true; },
  };
  const proto = vm.runInNewContext(`(class { ${methods} }).prototype`, context);
  const p = Object.create(proto);
  Object.assign(p, {
    hostID: 'host', ws: 'workspace', id: 'term', key: 'terminal:term',
    info: { ws: 'workspace', alive: true, unmanaged: { engine: 'claude', session: { id: 'one' } } },
    term: {}, released: false, floating: false, isAgentPane: true, fanOut() {},
  });
  return { p, context, state, uploads, requests, toasts, copies };
}

function changeTarget(f, kind) {
  if (kind === 'workspace') f.state.app.wsId = 'other';
  else if (kind === 'host') f.state.host = 'other';
  else if (kind === 'run') f.p.agent = { run: 'other', engine: 'claude', session: 'one' };
  else if (kind === 'session') f.p.info.unmanaged.session.id = 'two';
  else throw new Error(`unknown target change ${kind}`);
}

test('ordinary paste delivers once without a recovery notice', async () => {
  const f = terminal();
  await f.p.pasteImages([image('one.png')], 'mixed text');
  assert.deepEqual(f.uploads, ['one.png']);
  assert.deepEqual(f.requests.map(x => x.text), ['/uploads/one.png ', 'mixed text']);
  assert.deepEqual(f.toasts, []);
  assert.deepEqual(f.copies, []);
});

test('post-upload target changes retain explicit path and text recovery', async t => {
  for (const kind of ['workspace', 'run', 'session', 'host']) await t.test(kind, async () => {
    const f = terminal(), gate = deferred(), entered = deferred();
    const old = f.context.apiFor;
    f.context.apiFor = hostID => ({
      ...old(hostID),
      pasteImage: async file => {
        f.uploads.push(file.name);
        entered.resolve();
        await gate.promise;
        return { path: `/uploads/${file.name}` };
      },
    });
    const batch = f.p.pasteImages([image('one.png')], 'mixed text');
    await entered.promise;
    changeTarget(f, kind);
    gate.resolve();
    await batch;
    assert.deepEqual(f.uploads, ['one.png'], 'the original file is uploaded exactly once');
    assert.equal(f.requests.length, 0, 'nothing is delivered to the replacement target');
    assert.deepEqual(f.copies, [], 'cancellation itself performs no clipboard or delivery action');
    const actions = f.toasts.filter(x => x.opts?.action?.label === '复制待发内容');
    assert.equal(actions.length, 2, 'the uploaded path and accompanying text each have an explicit recovery action');
    for (const notice of actions) await notice.opts.action.run();
    assert.deepEqual(f.copies, ['/uploads/one.png ', 'mixed text']);
    assert.equal(f.requests.length, 0, 'explicit copy recovery never turns into delivery');
    assert.equal(f.uploads.length, 1, 'recovery never reuploads');
  });
});

test('a failed upload cannot invent a successful path recovery or external action', async () => {
  const f = terminal(), gate = deferred(), entered = deferred();
  const old = f.context.apiFor;
  f.context.apiFor = hostID => ({
    ...old(hostID),
    pasteImage: async file => {
      f.uploads.push(file.name);
      entered.resolve();
      await gate.promise;
      throw new Error('fixture upload refused');
    },
  });
  const batch = f.p.pasteImages([image('one.png')], 'mixed text');
  await entered.promise;
  changeTarget(f, 'session');
  gate.resolve();
  await batch;
  assert.deepEqual(f.uploads, ['one.png']);
  assert.equal(f.requests.length, 0);
  assert.deepEqual(f.copies, []);
  assert.equal(f.toasts.filter(x => x.opts?.action).length, 0);
  assert.ok(f.toasts.some(x => x.message.includes('fixture upload refused')));
  assert.ok(f.toasts.every(x => !x.message.includes('/uploads/one.png')));
});
