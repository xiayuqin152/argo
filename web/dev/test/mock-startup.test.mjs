import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import readline from 'node:readline';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { seed } from '../seed.mjs';
import { createProjectFixture } from '../project-fixture.mjs';
import { RawWebSocket } from '../raw-ws.mjs';

test('mock covers the integrated page read contracts', async (t) => {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-mock-startup-'));
  const roots = seed(home);
  const child = spawn(process.execPath, [new URL('../mock.mjs', import.meta.url).pathname, '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'pipe'] });
  const lines = readline.createInterface({ input: child.stdout });
  let stderr = '';
  child.stderr.on('data', (b) => { stderr += b; });
  t.after(async () => {
    lines.close();
    if (child.exitCode === null && child.signalCode === null) { const closed = once(child, 'exit'); child.kill('SIGTERM'); await closed; }
    fs.rmSync(home, { recursive: true, force: true });
  });
  const info = await new Promise((resolve, reject) => {
    lines.on('line', (line) => { if (line.startsWith('LOOM_MOCK ')) resolve(JSON.parse(line.slice(10))); });
    child.once('error', reject);
    child.once('exit', (code) => reject(Error(`mock exited ${code}: ${stderr}`)));
  });
  const base = `http://127.0.0.1:${info.port}`;
  const headers = { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' };
  const api = async (route, body, method = body === undefined ? 'GET' : 'POST') => {
    const r = await fetch(base + route, { method, headers, body: body === undefined ? undefined : JSON.stringify(body) });
    assert.equal(r.status, 200, route);
    return r.json();
  };
  const ws = await createProjectFixture(api, 'Page contracts', [roots.api]);
  await t.test('review settings read and save use the daemon response shape', async () => {
    assert.deepEqual(await api('/api/review-debates/settings'), { maxRounds: 3, quietRounds: 1, argueSuggestions: false });
    const changed = { maxRounds: 4, quietRounds: 2, argueSuggestions: true, tokenBudget: 5000 };
    assert.deepEqual(await api('/api/review-debates/settings', changed, 'PUT'), changed);
    assert.deepEqual(await api('/api/review-debates/settings'), changed);
    assert.equal((await fetch(base + '/api/review-debates/settings', { method: 'PUT', headers, body: JSON.stringify({ ...changed, maxRounds: 0 }) })).status, 400);
  });
  await t.test('empty workspace reviews validate workspace ownership', async () => {
    assert.deepEqual(await api(`/api/workspaces/${ws.id}/review-debates`), { items: [] });
    assert.equal((await fetch(base + '/api/workspaces/missing/review-debates', { headers })).status, 404);
  });
  await t.test('empty trash retains pagination metadata and validates its bounds', async () => {
    assert.deepEqual(await api('/api/sessions/trash?limit=2&offset=5'), { entries: [], total: 0, offset: 5, nextOffset: 0 });
    assert.equal((await fetch(base + '/api/sessions/trash?limit=0', { headers })).status, 400);
  });
  await t.test('the empty review window feed accepts the page draft reports', async () => {
    const socket = new RawWebSocket(base.replace('http:', 'ws:') + '/api/events', { headers: { Authorization: headers.Authorization, Origin: base } });
    const frames = [];
    try {
      await new Promise((resolve, reject) => {
        const timer = setTimeout(() => reject(Error('window feed did not reach the UI snapshot')), 5000);
        socket.onopen = () => {
          socket.send(JSON.stringify({ type: 'subscribe', src: 'review-debates', sub: 1 }));
          socket.send(JSON.stringify({ src: 'review-debates', id: 'draft-report', data: { drafts: [] } }));
          socket.send(JSON.stringify({ type: 'subscribe', src: 'ui', ws: ws.id, sub: 2 }));
        };
        socket.onmessage = ({ data }) => {
          const m = JSON.parse(data); frames.push(m);
          if (m.src === 'ui' && m.data) { clearTimeout(timer); resolve(); }
        };
        socket.onerror = (e) => { clearTimeout(timer); reject(e); };
      });
      assert.deepEqual(frames.filter((m) => m.type === 'error'), []);
    } finally { socket.close(); }
  });
});
