// N8: a new/split terminal is created over its first io socket. The page
// acknowledges `created` (only then the terminal is its), rejects a refusal
// with the POST's status and body, and hands the open socket with every
// frame that arrived meanwhile to the pane's LiveSocket (an EarlySocket).
// node --test web/dev/test/create-attach.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';

globalThis.window = { addEventListener() {} };
globalThis.document = { visibilityState: 'visible', addEventListener() {} };
globalThis.location = { protocol: 'http:', host: 'h:1', hash: '', pathname: '/', search: '' };

class FakeWS {
  static CONNECTING = 0;
  static OPEN = 1;
  static all = [];
  constructor(url) { this.url = url; this.readyState = 0; this.sent = []; this.closed = false; FakeWS.all.push(this); }
  send(d) { this.sent.push(d); }
  close() { this.closed = true; }
  // server side
  open() { this.readyState = 1; this.onopen?.(); }
  text(o) { this.onmessage({ data: JSON.stringify(o) }); }
  binary(s) { this.onmessage({ data: new TextEncoder().encode(s).buffer }); }
  end(code, reason = '') { this.readyState = 3; this.onclose({ code, reason }); }
}
globalThis.WebSocket = FakeWS;

const { api, ApiError, LiveSocket, EarlySocket } = await import('../../js/api.js');
const { bus } = await import('../../js/util.js');
const { activeClient } = await import('../../js/host-client.js');
const tick = () => new Promise((r) => setTimeout(r, 0));

test('created: POST fields in the query, ack sent once, reply is the POST view', async () => {
  const p = api.createTerminalIO({ ws: 'w1', cwd: '/r/a b', context: 'root:/r', sourceTerminal: 't1', cols: 90, rows: 20 });
  const ws = FakeWS.all.at(-1);
  const u = new URL(ws.url);
  assert.equal(u.pathname, '/api/terminals/new/io');
  assert.deepEqual(Object.fromEntries(u.searchParams), { ws: 'w1', cwd: '/r/a b', context: 'root:/r', sourceTerminal: 't1', cols: '90', rows: '20', flow: '1' });
  ws.open();
  assert.deepEqual(ws.sent, [], 'nothing before created');
  ws.text({ type: 'created', terminal: { id: 't9', cwd: '/r/a b' } });
  const { info, socket } = await p;
  assert.deepEqual(info, { id: 't9', cwd: '/r/a b' });
  assert.ok(socket instanceof EarlySocket);
  assert.deepEqual(ws.sent, ['{"type":"created"}']);
  socket.close();
  assert.equal(ws.closed, true, 'a socket no pane takes closes its stream');
  assert.equal(socket.take(), null);
});

test('refusal: the error frame is the POST answer (status, text, detail, code; disk banner)', async () => {
  const banners = [];
  bus.on('disk-refused', (d) => banners.push(d.code));
  for (const frame of [
    { type: 'error', status: 403, error: '拒绝访问：路径不在工作区内', detail: '路径不在工作区内', code: 'forbidden' },
    { type: 'error', status: 507, error: '磁盘已满', code: 'disk_full', mount: '/', free: 0 },
  ]) {
    const p = api.createTerminalIO({ ws: 'w1', cwd: '/nope' });
    const ws = FakeWS.all.at(-1);
    ws.open();
    ws.text(frame);
    ws.end(4000 + frame.status, frame.error);
    await assert.rejects(p, (e) => e instanceof ApiError && e.status === frame.status && e.message === frame.error && e.code === frame.code && e.detail === (frame.detail || 'GET /api/terminals/new/io'));
    assert.deepEqual(ws.sent, [], 'no ack');
  }
  assert.deepEqual(banners, ['disk_full']);
});

test('a socket that ends before created is a failed create, not a terminal', async () => {
  const p = api.createTerminalIO({ ws: 'w1', cwd: '/r' });
  FakeWS.all.at(-1).end(1006);
  await assert.rejects(p, (e) => e instanceof ApiError && e.status === 0 && e.message === '无法连接 Argo');
});

test('adopt: the LiveSocket opens on the handed socket and replays frames in order, then reconnects on its own path', async () => {
  const p = api.createTerminalIO({ ws: 'w1', cwd: '/r' });
  const ws = FakeWS.all.at(-1);
  ws.open();
  ws.text({ type: 'created', terminal: { id: 't9' } });
  const { socket } = await p;
  // Frames that arrive before the pane connects are kept.
  ws.text({ type: 'snapshot', offset: 0 });
  ws.binary('$ ');
  const seen = [];
  let sock;
  sock = new LiveSocket(() => '/api/terminals/t9/io?flow=1&since=2', {
    client: activeClient(), adopt: socket,
    // The pane acks through its socket from these handlers.
    onOpen: () => seen.push(['open', sock?.open]),
    onText: (m) => { seen.push(['text', m.type]); sock.sendJSON({ type: 'ack', n: 1 }); },
    onBinary: (b) => seen.push(['bin', new TextDecoder().decode(b)]),
  });
  const before = FakeWS.all.length;
  await tick();
  assert.deepEqual(seen, [['open', true], ['text', 'snapshot'], ['bin', '$ ']]);
  assert.equal(FakeWS.all.length, before, 'no second upgrade');
  assert.equal(ws.sent.at(-1), '{"type":"ack","n":1}', 'acks go out on the handed socket');
  ws.binary('ls\r\n');
  assert.deepEqual(seen.at(-1), ['bin', 'ls\r\n'], 'later frames reach the LiveSocket directly');
  ws.end(1006);
  assert.equal(sock.state, 'retry');
  sock.wake();
  assert.match(FakeWS.all.at(-1).url, /\/api\/terminals\/t9\/io\?flow=1&since=2$/);
  sock.close();
});

test('adopt: a create socket that ended before the pane connected is not replayed; the pane dials its io path', async () => {
  const p = api.createTerminalIO({ ws: 'w1', cwd: '/r' });
  const a = FakeWS.all.at(-1);
  a.open(); a.text({ type: 'created', terminal: { id: 'ta' } });
  const { socket } = await p;
  a.end(1006);
  const sa = new LiveSocket('/api/terminals/ta/io?flow=1', { client: activeClient(), adopt: socket });
  assert.match(FakeWS.all.at(-1).url, /\/api\/terminals\/ta\/io\?flow=1$/);
  assert.notEqual(FakeWS.all.at(-1), a);
  sa.close();
});

test('creation sends the selected palette to the local daemon and capable remote hosts only', async t => {
  const { apiFor } = await import('../../js/api.js');
  const { setHostDirectory, pageHostID } = await import('../../js/host-client.js');
  const old = '00000000-0000-0000-0000-000000000001', current = '00000000-0000-0000-0000-000000000002';
  setHostDirectory([{ id: old, kind: 'remote' }, { id: current, kind: 'remote', capabilities: ['terminal.display'] }]);
  t.after(() => setHostDirectory([]));
  const fg = '#234567', bg = '#eeffee', cursor = '#765432';
  bus.emit('term-scheme', { foreground: fg, background: bg, cursor });
  const posted = [];
  t.mock.method(globalThis, 'fetch', async (_, init) => {
    posted.push(JSON.parse(init.body));
    return new Response('{}');
  });
  const body = Object.freeze({ ws: 'ws', cwd: '/repo' });
  for (const host of [old, current, pageHostID()]) {
    const client = apiFor(host);
    const expected = host === old ? undefined : { fg, bg, cursor };
    await client.createTerminal(body);
    await client.createAgent(body);
    assert.deepEqual(posted.shift().display, expected);
    assert.deepEqual(posted.shift().display, expected);
    const created = client.createTerminalIO(body);
    const ws = FakeWS.all.at(-1);
    assert.equal(new URL(ws.url).searchParams.get('display'), expected ? JSON.stringify(expected) : null);
    ws.open(); ws.text({ type: 'created', terminal: { id: 't' } });
    (await created).socket.close();
  }
});

test('opening images require host support and upload once per draft before the launch', async t => {
  const { apiFor } = await import('../../js/api.js');
  const { pageHostID } = await import('../../js/host-client.js');
  const client = apiFor(pageHostID());
  const events = [], capabilities = ['agents.await-viewer'];
  const openingImages = ['a', 'b'].map(text => ({ file: new Blob([text], { type:'image/png' }) }));
  const body = Object.freeze({ ws: 'ws', cwd: '/repo', awaitViewer: true });
  let failSecond = true, valid = true;
  t.mock.method(globalThis, 'fetch', async (path, init) => {
    if (path === '/api/health') return Response.json({ capabilities });
    if (path === '/api/paste-image') {
      const name = await init.body.text();
      events.push(name);
      if (name === 'b' && failSecond) return Response.json({ error:'full' }, { status:507 });
      valid = false; // switched workspaces before the next POST
      return Response.json({ path: '/uploads/' + name + '.png' });
    }
    assert.equal(path, '/api/agents');
    events.push(JSON.parse(init.body).images);
    return Response.json({ id: 'agent' });
  });
  const dispatch = () => client.createAgent(body, { openingImages, onDispatch() { if (!valid) throw Error('changed'); } });
  await assert.rejects(dispatch(), /不支持首条消息带图/);
  assert.deepEqual(events, []);
  capabilities.push('agents.opening-images');
  await assert.rejects(dispatch(), /changed/);
  assert.deepEqual(events, ['a']);
  valid = true;
  await assert.rejects(dispatch(), /full/);
  assert.deepEqual(events, ['a', 'b']);
  failSecond = false;
  await assert.rejects(dispatch(), /changed/);
  valid = true;
  await dispatch();
  assert.deepEqual(events, ['a', 'b', 'b', ['/uploads/a.png', '/uploads/b.png']]);
});
