// Real AgentSessionPane and renderer with the accepted inert DOM fixture.
import test from 'node:test';
import assert from 'node:assert/strict';
import { teamFixture, deferred, settle } from '../team-workspace-fixture.mjs';

const source = process.env.ARGO_TEAM_AGENTS_SOURCE;
const flush = async () => { await settle(); await settle(); };

async function ready(t, { leader = true } = {}) {
  const fixture = await teamFixture({ members: [], agentsSource: source });
  fixture.card.leader = leader;
  const reads = [];
  fixture.state.agent = async (run) => ({ ...fixture.detail(), leader, id: run, title: run });
  fixture.state.artifacts = (ws, run, options = {}) => {
    const response = deferred();
    reads.push({ ...response, host: fixture.state.hostID, ws, run, signal: options.signal });
    return response.promise;
  };
  fixture.agents.drawerSections.push((_agent, detail) => fixture.util.h(
    'p.fixture-artifacts', (detail.artifacts || []).map((artifact) => artifact.path).join(' ')));
  const pane = fixture.createPane();
  t.after(() => pane.dispose());
  await flush();
  assert.equal(reads.length, 1);
  return { fixture, pane, reads };
}

test('disposing an agent pane aborts its in-flight artifact read', async (t) => {
  const { pane, reads } = await ready(t);
  pane.dispose();
  reads[0].resolve([]);
  await flush();
  assert.equal(reads[0].signal?.aborted, true);
});

test('changing run, workspace and host aborts only the superseded artifact read', async (t) => {
  const { fixture, pane, reads } = await ready(t);
  const previous = reads[0];
  pane.run = 'next-run';
  fixture.app.wsId = 'next-workspace';
  fixture.state.hostID = 'next-host';
  await pane.load();
  await flush();

  assert.equal(reads.length, 2);
  const current = reads[1];
  previous.resolve([{ path: 'stale.md' }]);
  current.resolve([{ path: 'current.md' }]);
  await flush();
  assert.equal(previous.signal?.aborted, true);
  assert.equal(current.signal?.aborted, false);
  assert.deepEqual([current.host, current.ws, current.run], ['next-host', 'next-workspace', 'next-run']);
  assert.equal(pane.body.querySelector('.fixture-artifacts').textContent, 'current.md');
});

for (const field of ['host', 'workspace', 'run']) test(`changing only ${field} isolates artifact reads and retirement`, async (t) => {
  const { fixture, pane, reads } = await ready(t);
  const previous = reads[0];
  if (field === 'host') fixture.state.hostID = 'next-host';
  if (field === 'workspace') fixture.app.wsId = 'next-workspace';
  if (field === 'run') pane.run = 'next-run';
  await pane.load(); await flush();
  assert.equal(reads.length, 2);
  const current = reads[1], controller = pane.artifactsAbort;
  assert.equal(previous.signal.aborted, true);
  assert.equal(current.signal.aborted, false);

  // The old transport ignores abort and settles while the new one is pending.
  // It must neither publish its list nor retire the new request's identity.
  previous.resolve([{ path: 'stale.md' }]);
  await flush();
  assert.equal(pane.artifactsAbort, controller);
  assert.doesNotMatch(pane.body.textContent, /stale\.md/);
  fixture.api.agent = async (_run, options) => ({ notModified: true, etag: 'lead', data: options.conditional.data });
  await pane.load(); await flush();
  assert.equal(reads.length, 2, 'the current in-flight request still coalesces');
  current.resolve([{ path: 'current.md' }]);
  await flush();
  assert.equal(pane.artifactsAbort, null);
  assert.equal(pane.body.querySelector('.fixture-artifacts').textContent, 'current.md');
});

test('a late artifact reply cannot overwrite content after leaving and returning to its scope', async (t) => {
  const { pane, reads } = await ready(t);
  const stale = reads[0];
  const original = pane.run;
  pane.run = 'temporary-run';
  await pane.load();
  await flush();
  pane.run = original;
  await pane.load();
  await flush();
  assert.equal(reads.length, 3);
  const current = reads[2];
  reads[1].resolve([]);
  current.resolve([{ path: 'current.md' }]);
  await flush();
  assert.equal(pane.body.querySelector('.fixture-artifacts').textContent, 'current.md');

  // A transport can still settle after its caller was aborted. The old reply
  // must remain invalid even when it arrives after the current reply.
  stale.resolve([{ path: 'stale.md' }]);
  await flush();
  assert.equal(pane.body.querySelector('.fixture-artifacts').textContent, 'current.md');
});

test('a failed artifact read retries on Lead 304 and keeps its error until the retry succeeds', async (t) => {
  const { fixture, pane, reads } = await ready(t);
  reads[0].reject(new Error('artifact-list-unavailable'));
  await flush();
  assert.match(pane.body.textContent, /artifact-list-unavailable/);
  assert.equal(pane.artifactsAbort, null);
  fixture.api.agent = async (_run, options) => ({ notModified: true, etag: 'lead', data: options.conditional.data });
  await pane.load(); await flush();
  assert.equal(reads.length, 2);
  assert.match(pane.body.textContent, /artifact-list-unavailable/, 'Lead success does not clear a separate catalog error');
  reads[1].resolve([{ path: 'recovered.md' }]);
  await flush();
  assert.equal(pane.detail.artifactsError, '');
  assert.doesNotMatch(pane.body.textContent, /artifact-list-unavailable/);
  assert.equal(pane.body.querySelector('.fixture-artifacts').textContent, 'recovered.md');
});

test('an in-flight catalog cannot recreate a non-leader detail cleared by a failed refresh', async (t) => {
  const { fixture, pane, reads } = await ready(t, { leader: false });
  fixture.api.agent = async () => { throw new Error('detail-unavailable'); };
  await pane.load(); await flush();
  assert.equal(pane.detail, null);
  assert.match(pane.detailError, /detail-unavailable/);
  reads[0].resolve([{ path: 'orphaned-preview.md' }]);
  await flush();
  assert.equal(pane.artifactsAbort, null);
  assert.equal(pane.detail, null);
  assert.match(pane.body.textContent, /detail-unavailable/);
  assert.doesNotMatch(pane.body.textContent, /orphaned-preview/);
});
