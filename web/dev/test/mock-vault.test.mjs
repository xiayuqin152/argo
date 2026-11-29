// The UI mock derives native history ownership from Project directories,
// exactly as the real Vault does; raw Workspace state has no directory list.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { createInterface } from 'node:readline';
import { seed } from '../seed.mjs';
import { createProjectFixture } from '../project-fixture.mjs';

test('Vault mock resolves native records through Project directories before workspace filtering', async () => {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), 'argo-mock-vault-'));
  const roots = seed(home);
  const child = spawn(process.execPath, [new URL('../mock.mjs', import.meta.url).pathname, '--home', home, '--fast'], { stdio: ['ignore', 'pipe', 'pipe'] });
  const lines = createInterface({ input: child.stdout });
  let stderr = '';
  child.stderr.on('data', b => { stderr += b; });
  try {
    const info = await new Promise((resolve, reject) => {
      lines.on('line', line => { if (line.startsWith('LOOM_MOCK ')) resolve(JSON.parse(line.slice(10))); });
      child.once('error', reject); child.once('exit', code => reject(Error(`mock exited ${code}: ${stderr}`)));
    });
    const api = async (route, body, method = body === undefined ? 'GET' : 'POST') => {
      const response = await fetch(`http://127.0.0.1:${info.port}` + route, { method, headers: { Authorization: 'Bearer ' + info.token, 'Content-Type': 'application/json' }, body: body === undefined ? undefined : JSON.stringify(body) });
      assert.equal(response.status, 200, route);
      return response.json();
    };
    const ws = await createProjectFixture(api, 'Vault ownership', [roots.api]);
    const id = '7647dada-0037-47da-84fd-fbfb389086c8';
    await api('/__mock/sessions', [{ id, engine: 'claude', cwd: path.join(roots.api, 'src'), title: 'Native conversation', messages: 1, kind: 'interactive', updated: '2026-11-11T00:00:00Z' }]);
    const result = await api('/api/sessions/vault?' + new URLSearchParams({ ws: ws.id, hideEmpty: '0' }));
    assert.equal(result.total, 1, 'workspace filtering includes the native record in its Project directory');
    assert.equal(result.sessions[0].ws, ws.id);
    assert.equal(result.sessions[0].project, ws.projectId);
    const detail = await api(`/api/sessions/${id}/details?engine=claude`);
    assert.equal(detail.ws, ws.id, 'details and list derive the same owner for resume/fork actions');
  } finally {
    lines.close();
    if (child.exitCode === null && child.signalCode === null) { const closed = once(child, 'exit'); child.kill('SIGTERM'); await closed; }
    fs.rmSync(home, { recursive: true, force: true });
  }
});
