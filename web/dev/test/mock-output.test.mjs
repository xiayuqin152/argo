// /__mock/terminals/{id}/output writes what the e2e scripts ask for: `repeat`
// is honoured (e2e-mac-perf, e2e-pointer-quiet count on it) and a bad value is
// refused instead of quietly writing once. node --test web/dev/test/*.test.mjs
import test, { after, before } from 'node:test';
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { seed } from '../seed.mjs';
import { createProjectFixture } from '../project-fixture.mjs';

const DIR = path.dirname(fileURLToPath(import.meta.url));
let home, mock, base, token, term;
const post = async (p, body) => {
  const r = await fetch(base + p, { method: 'POST', headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
  return { status: r.status, body: await r.json() };
};

before(async () => {
  home = fs.mkdtempSync(path.join(os.tmpdir(), 'loom-mock-output-'));
  const roots = seed(home);
  mock = spawn(process.execPath, [path.join(DIR, '..', 'mock.mjs'), '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'inherit'] });
  const info = await new Promise((r) => mock.stdout.on('data', (d) => { const m = d.toString().match(/LOOM_MOCK (.*)/); if (m) r(JSON.parse(m[1])); }));
  base = `http://127.0.0.1:${info.port}`;
  token = info.token;
  const ws = await createProjectFixture(async (p, b, m) => (await fetch(base + p, { method: m, headers: { Authorization: 'Bearer ' + token, 'Content-Type': 'application/json' }, body: JSON.stringify(b) })).json(), 'out', [roots.api]);
  term = (await post('/api/terminals', { ws: ws.id, cwd: roots.api, command: ['/bin/sh'], cols: 80, rows: 24 })).body;
});
after(() => { mock?.kill(); fs.rmSync(home, { recursive: true, force: true }); });

test('repeat writes the data that many times; without it once', async () => {
  const data = '帧\r\n', len = Buffer.byteLength(data);
  for (const [repeat, n] of [[undefined, 1], [1, 1], [40, 40], [1000, 1000]]) {
    const before = (await post(`/__mock/terminals/${term.id}/output`, { data: '' })).body.total;
    const r = await post(`/__mock/terminals/${term.id}/output`, { data, ...(repeat === undefined ? {} : { repeat }) });
    assert.equal(r.status, 200);
    assert.equal(r.body.total - before, n * len, `repeat ${repeat}`);
  }
});

test('a repeat outside 1–1000, or with every, is refused and writes nothing', async () => {
  const before = (await post(`/__mock/terminals/${term.id}/output`, { data: '' })).body.total;
  for (const body of [{ repeat: 0 }, { repeat: -1 }, { repeat: 1001 }, { repeat: 1.5 }, { repeat: '10' }, { repeat: 2, every: 40 }]) {
    const r = await post(`/__mock/terminals/${term.id}/output`, { data: 'x', ...body });
    assert.equal(r.status, 400, JSON.stringify(body));
  }
  assert.equal((await post(`/__mock/terminals/${term.id}/output`, { data: '' })).body.total, before);
});
