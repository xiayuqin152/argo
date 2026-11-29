import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

// Run the shipped navigation boundary with controlled list completion. The
// browser fixture covers real palette selection; these cases exercise races
// and failed reads without launching a daemon or a terminal process.
function harness() {
  const source = fs.readFileSync(new URL('../../js/main.js', import.meta.url), 'utf8');
  const code = source.slice(source.indexOf('let switcherTerminalSeq ='), source.indexOf('\nasync function focusLastTerminal()'));
  let hostID = 'alpha', status = 'ready';
  const focused = [], forgotten = [], notices = [];
  const app = { wsId: 'w1', ui: { ctx: 'c1' }, workspaces: [{ id: 'w1' }, { id: 'w2' }],
    terms: new Map([['target', { hostID: 'alpha', ws: 'w2', context: 'c2', alive: true }]]) };
  let switchFn = async (ws, context) => { app.wsId = ws; app.ui.ctx = context; };
  const sandbox = { app, activeHostID: () => hostID,
    switchWorkspace: (...args) => switchFn(...args),
    term: { workspaceStatus: () => status, openTerminal: async (id) => { focused.push(id); return true; }, forgetTerminal: (...args) => forgotten.push(args) },
    toast: (message) => notices.push(message), toastError: (prefix, error) => notices.push(prefix + error.message),
  };
  vm.runInNewContext(code + '\nthis.pick = focusSwitcherTerminal;', sandbox);
  return { app, focused, forgotten, notices, pick: sandbox.pick,
    target: { hostID: 'alpha', ws: 'w2', context: 'c2', terminal: 'target', requireAlive: true },
    host: (value) => { hostID = value; }, status: (value) => { status = value; },
    switch: (fn) => { switchFn = fn; },
  };
}

test('a confirmed target list lands in the requested workspace/context and focuses that terminal', async () => {
  const h = harness();
  assert.equal(await h.pick(h.target), true);
  assert.equal(h.app.wsId, 'w2');
  assert.equal(h.app.ui.ctx, 'c2');
  assert.deepEqual(h.focused, ['target']);
});

test('a terminal created after the current list goes through the shared open path', async () => {
  const h = harness();
  h.app.terms.delete('target');
  assert.equal(await h.pick(h.target), true);
  assert.deepEqual(h.focused, ['target']);
  assert.deepEqual(h.forgotten, []);
});

test('a workspace switch that did not reach the requested workspace never focuses a same-id terminal', async () => {
  const h = harness();
  h.switch(async () => {});
  assert.equal(await h.pick(h.target), false);
  assert.deepEqual(h.focused, []);
});

test('a failed terminal list read leaves parked same-id panes unfocused', async () => {
  const h = harness();
  h.status('unknown');
  assert.equal(await h.pick(h.target), false);
  assert.deepEqual(h.focused, []);
  assert.match(h.notices[0], /读取成功/);
});

test('a host move during a pending switch cannot focus the other host same-id terminal', async () => {
  const h = harness();
  let finish;
  h.switch(() => new Promise((resolve) => { finish = resolve; }));
  const pending = h.pick(h.target);
  h.host('beta'); h.app.wsId = 'w2'; h.app.ui.ctx = 'c2';
  h.app.terms.set('target', { hostID: 'beta', ws: 'w2', context: 'c2', alive: true });
  finish();
  assert.equal(await pending, false);
  assert.deepEqual(h.focused, []);
});

test('a newer terminal selection wins even when both target the same workspace/context', async () => {
  const h = harness();
  let finish;
  h.switch(() => new Promise((resolve) => { finish = resolve; }));
  const first = h.pick(h.target);
  const finishFirst = finish;
  h.switch(async (ws, context) => { h.app.wsId = ws; h.app.ui.ctx = context; });
  h.app.terms.set('newer', { hostID: 'alpha', ws: 'w2', context: 'c2', alive: true });
  assert.equal(await h.pick({ ...h.target, terminal: 'newer' }), true);
  finishFirst();
  assert.equal(await first, false);
  assert.deepEqual(h.focused, ['newer']);
});

test('closed and wrong-owner same-id metadata are rejected', async () => {
  for (const info of [
    { hostID: 'alpha', ws: 'w2', context: 'c2', alive: false },
    { hostID: 'alpha', ws: 'w1', context: 'c2', alive: true },
    { hostID: 'beta', ws: 'w2', context: 'c2', alive: true },
  ]) {
    const h = harness(); h.app.terms.set('target', info);
    assert.equal(await h.pick(h.target), false);
    assert.deepEqual(h.focused, []);
    assert.deepEqual(h.forgotten, [['target', 'alpha']]);
  }
});

test('existing previous-terminal and typed Agent entries can still view a retained exited pane', async () => {
  const h = harness();
  h.app.terms.get('target').alive = false;
  const { requireAlive, ...existingTarget } = h.target;
  assert.equal(await h.pick(existingTarget), true);
  assert.deepEqual(h.focused, ['target']);
});

test('stale context metadata or a superseding context switch cannot focus the target', async () => {
  const moved = harness(); moved.app.terms.get('target').context = 'c3';
  assert.equal(await moved.pick(moved.target), false);
  assert.deepEqual(moved.focused, []);
  const superseded = harness();
  superseded.switch(async () => { superseded.app.wsId = 'w2'; superseded.app.ui.ctx = 'c3'; });
  assert.equal(await superseded.pick(superseded.target), false);
  assert.deepEqual(superseded.focused, []);
});

test('missing workspace and switch errors give an explicit result without focusing', async () => {
  const gone = harness(); gone.app.workspaces = [{ id: 'w1' }];
  assert.equal(await gone.pick(gone.target), false);
  assert.match(gone.notices[0], /工作区已经不存在/);
  const failed = harness(); failed.switch(async () => { throw new Error('fixture read failed'); });
  assert.equal(await failed.pick(failed.target), false);
  assert.match(failed.notices[0], /fixture read failed/);
  assert.deepEqual(failed.focused, []);
});
