import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { El, all, app, bus, settings, control, number, saved, settle, openPage, closePage,
  disk, writes, reads, processWrite, finish, holdNextRead, switchHost } from './support/settings-fixture.mjs';
const { syncCheckpointSettings } = await import('../../js/checkpoint-settings.js');
document.hasFocus = () => false;
const { answerAutoHint, enableAutoCheckpoints, openCheckpoints, createCheckpoint } = await import('../../js/checkpoints.js');

const mirror = () => ({ auto: app.settings.checkpointAuto, keep: app.settings.checkpointKeep,
  error: app.settings.checkpointAutoError, answered: app.checkpointHintAnswered,
  synced: app.checkpointSynced, cache: saved() });

test('first B checkpoint PUT confirms the rollback value without replacing a queued sibling draft', async () => {
  const host = await openPage('automation');
  try {
    const firstB = holdNextRead('checkpoint', 'other');
    await switchHost(host, 'other');
    assert.ok(firstB.release);
    const enabling = enableAutoCheckpoints();
    number(host, 'checkpointKeep', 90);
    assert.equal(writes.length, 1, 'entry point and settings page share one queue');
    assert.deepEqual(writes[0].body, { auto: true });
    await finish(0); await enabling;
    assert.equal(app.settings.checkpointKeep, 90, 'unknown sibling keeps its pending intent');
    assert.equal(control(host, 'checkpointKeep').getAttribute('value'), '90');
    assert.deepEqual(writes[1].body, { keep: 90 });
    await finish(1, 500);
    assert.equal(app.settings.checkpointKeep, 80, 'PUT confirmed the B rollback value before GET settled');
    assert.equal(control(host, 'checkpointKeep').getAttribute('value'), '80');
    assert.equal(saved().checkpointKeep, 80);
    assert.equal(app.checkpointHintAnswered, true);
    assert.equal(reads.filter((r) => r.hostID === 'other' && r.group === 'checkpoint').length, 1);
    firstB.release(); await settle();
    assert.equal(app.settings.checkpointAuto, true, 'retired GET cannot undo successful auto write');
    assert.equal(app.settings.checkpointKeep, disk.other.keep);
  } finally { await closePage(host); }
});

test('bootstrap GET cannot reapply fields or metadata after a same-host settings write', async () => {
  const host = await openPage('automation', { autoError: { message: 'old error' } });
  try {
    const old = holdNextRead('checkpoint');
    const loading = syncCheckpointSettings();
    assert.ok(old.release);
    disk.self.autoError = { message: 'current error' };
    number(host, 'checkpointKeep', 50); await finish(0);
    const before = mirror(); let saves = 0;
    const off = bus.on('settings', () => saves++);
    try { old.release(); await loading; await settle(); } finally { off(); }
    assert.deepEqual(mirror(), before);
    assert.equal(saves, 0, 'retired read has no cache/save side effects');
    assert.equal(app.settings.checkpointKeep, 50);
    assert.equal(app.settings.checkpointAutoError, 'current error');
  } finally { await closePage(host); }
});

test('bootstrap with the settings page closed retires A reads across A to B to A', async () => {
  const host = await openPage('automation');
  try {
    settings.closeSettings({ focus: false });
    const old = holdNextRead('checkpoint');
    const loadingA = syncCheckpointSettings();
    await switchHost(host, 'other', false);
    await syncCheckpointSettings();
    assert.equal(app.settings.checkpointKeep, 80);
    await switchHost(host, 'self', false);
    disk.self.keep = 45;
    const loadingFreshA = syncCheckpointSettings();
    const before = reads.filter((r) => r.hostID === 'self' && r.group === 'checkpoint').length;
    old.release(); await loadingA; await loadingFreshA;
    assert.equal(reads.filter((r) => r.hostID === 'self' && r.group === 'checkpoint').length, before + 1);
    assert.equal(app.settings.checkpointKeep, 45);
    assert.equal(saved().checkpointKeep, 45);
  } finally { await closePage(host); }
});

test('the production checkpoint dialog uses the same read ownership before touching the mirror', async () => {
  const host = await openPage('automation', { autoError: { message: 'A only error' } });
  const getElement = document.getElementById, fetch = globalThis.fetch;
  const overlays = new El('div'); document.body.append(overlays);
  document.getElementById = (id) => id === 'overlays' ? overlays : getElement(id);
  globalThis.fetch = (url, init) => new URL(url, location.origin).pathname === '/api/checkpoints'
    ? Promise.resolve({ ok: true, status: 200, headers: new Map(), text: async () => '[]' }) : fetch(url, init);
  let dialog;
  try {
    const old = holdNextRead('checkpoint');
    dialog = openCheckpoints({ id: 'fixture-ws', hostID: 'self', name: 'A' });
    await settle(); assert.ok(old.release, 'real dialog starts the settings read');
    await switchHost(host, 'other');
    const before = mirror(); let saves = 0;
    const off = bus.on('settings', () => saves++);
    try { old.release(); await settle(); } finally { off(); }
    assert.deepEqual(mirror(), before);
    assert.equal(saves, 0);
    const close = all(overlays).find((el) => el.classList.contains('dlg-close'));
    assert.equal(close, undefined, 'stale checkpoint dialog is suppressed after host switch');
    await dialog;
  } finally {
    all(overlays).find((el) => el.classList.contains('dlg-close'))?.click();
    if (dialog) await dialog;
    document.getElementById = getElement; globalThis.fetch = fetch; overlays.remove();
    await closePage(host);
  }
});

test('checkpoint enable, keep and hint writes serialize together and late A hint cannot save B', async () => {
  const host = await openPage('automation');
  try {
    const enabling = enableAutoCheckpoints();
    number(host, 'checkpointKeep', 50);
    const answering = answerAutoHint();
    assert.equal(writes.length, 1);
    await finish(0); await enabling;
    assert.equal(app.settings.checkpointKeep, 50);
    assert.deepEqual(writes[1].body, { keep: 50 });
    await finish(1);
    assert.deepEqual(writes[2].body, { hintAnswered: true });
    assert.equal(writes[2].hostID, 'self');
    await switchHost(host, 'other');
    const before = mirror(); let saves = 0;
    const off = bus.on('settings', () => saves++);
    try { await finish(2); await answering; } finally { off(); }
    assert.deepEqual(mirror(), before);
    assert.equal(saves, 0);
    assert.equal(disk.self.keep, 50); assert.equal(disk.self.hintAnswered, true);
    assert.equal(disk.other.keep, 80); assert.equal(disk.other.auto, false);
  } finally { await closePage(host); }
});

test('a refused checkpoint hint write rejects and still releases the shared queue', async () => {
  const host = await openPage('automation');
  try {
    const answering = answerAutoHint();
    const rejected = assert.rejects(answering, /controlled refusal/);
    number(host, 'checkpointKeep', 50);
    assert.equal(writes.length, 1);
    assert.equal(app.checkpointHintAnswered, false, 'unacknowledged hint does not mutate metadata');
    await finish(0, 500); await rejected;
    assert.deepEqual(writes[1].body, { keep: 50 });
    await finish(1);
    assert.equal(app.settings.checkpointKeep, 50);
    assert.equal(app.checkpointHintAnswered, false);
    const retry = answerAutoHint();
    processWrite(2);
    // This fixture's ordinary checkpoint response derives hintAnswered from
    // auto. Supply the real API's explicit acknowledgement for dismiss-only.
    writes[2].answer.hintAnswered = true;
    await finish(2); await retry;
    assert.equal(app.checkpointHintAnswered, true);
    assert.equal(app.settings.checkpointKeep, 50);
  } finally { await closePage(host); }
});

test('failed bootstrap reads reject, retain the mirror and allow the next read', async () => {
  const host = await openPage('automation');
  try {
    const before = mirror(), failed = holdNextRead('checkpoint');
    const rejected = assert.rejects(syncCheckpointSettings(), /controlled read refusal/);
    failed.release(500); await rejected;
    assert.deepEqual(mirror(), before);
    disk.self.keep = 60;
    await syncCheckpointSettings();
    assert.equal(app.settings.checkpointKeep, 60); assert.equal(saved().checkpointKeep, 60);
  } finally { await closePage(host); }
});

test('removeFromAll routes removeCheckpointPath and gcRepo to dialog hostApi after host switch', async () => {
  const host = await openPage('automation');
  const getElement = document.getElementById, origFetch = globalThis.fetch;
  const overlays = new El('div'); document.body.append(overlays);
  document.getElementById = (id) => id === 'overlays' ? overlays : getElement(id);
  const calls = [];
  const json = (obj) => Promise.resolve({ ok: true, status: 200, headers: new Map(), text: async () => JSON.stringify(obj) });
  globalThis.fetch = (url, init) => {
    const pathname = new URL(url, location.origin).pathname;
    if (pathname.endsWith('/checkpoints/usage')) return json({ bytes: 0, refs: 0, repos: [] });
    if (pathname.endsWith('/checkpoints/remove-path')) {
      const body = JSON.parse(init?.body || '{}');
      calls.push({ pathname, body });
      return json(body.preview ? { checkpoints: 2, workspaces: 1 } : { checkpoints: 2, packed: true });
    }
    if (pathname.endsWith('/repos/gc') || pathname.endsWith('/checkpoints/gc')) {
      const body = JSON.parse(init?.body || '{}');
      calls.push({ pathname, body });
      return json({ ok: true });
    }
    if (pathname.endsWith('/checkpoints')) {
      return json([{
        id: 'cp-1', created: new Date().toISOString(), trigger: 'manual',
        repos: [{ name: 'app', path: '/repo-a', files: 1, untrackedCount: 1, untracked: ['secret.env'] }],
      }]);
    }
    return origFetch(url, init);
  };
  let dialog;
  try {
    // Cross-host floating-pane flow: active host is 'other', dialog opens for ws-a on 'self'.
    await switchHost(host, 'other');
    dialog = openCheckpoints({ id: 'ws-a', hostID: 'self', name: 'A' });
    await settle();

    const toggle = all(overlays).find((el) => el.classList.contains('ck-untracked-toggle'));
    assert.ok(toggle, 'untracked toggle button rendered');
    const untrackedBox = all(overlays).find((el) => el.classList.contains('ck-untracked'));
    assert.ok(untrackedBox && untrackedBox.hasAttribute('hidden'));
    untrackedBox.hidden = true; // settings-fixture El does not reflect hidden attr to .hidden IDL property
    toggle.click();
    await settle();

    const removeBtn = all(overlays).find((el) => el.tagName === 'BUTTON' && el.textContent === '移除…');
    assert.ok(removeBtn, '移除… button rendered');
    removeBtn.click();
    await settle();

    const confirmBtn = all(overlays).find((el) => el.tagName === 'BUTTON' && el.textContent === '移除');
    assert.ok(confirmBtn, 'confirm removal modal opened');
    confirmBtn.click();
    await settle();

    const gcBtn = all(overlays).find((el) => el.tagName === 'BUTTON' && el.textContent === '执行 git gc --prune=now');
    assert.ok(gcBtn, 'packed gc confirmation opened');
    gcBtn.click();
    await settle();

    assert.equal(calls.length, 3, 'preview + confirm removeCheckpointPath + gcRepo all sent');
    for (const c of calls) {
      assert.ok(!c.pathname.includes('/hosts/other/'), `destructive request must stay on self, got ${c.pathname}`);
    }
    assert.equal(calls[0].body.preview, true);
    assert.equal(calls[1].body.confirm, true);
    assert.equal(calls[2].body.repo, '/repo-a');

    // Switching host AFTER openCheckpoints opened suppresses stale destructive modals:
    await switchHost(host, 'self');
    removeBtn.click();
    await settle();
    assert.equal(all(overlays).find((el) => el.tagName === 'BUTTON' && el.textContent === '移除'), undefined, 'stale confirm modal suppressed after host switch');
  } finally {
    for (const btn of all(overlays).filter((el) => el.classList.contains('dlg-close')).reverse()) btn.click();
    if (dialog) await dialog;
    document.getElementById = getElement; globalThis.fetch = origFetch; overlays.remove();
    await closePage(host);
  }
});

test('checkpointCounts isolates bare workspace IDs per host across maybeAutoHint and createCheckpoint', async () => {
  const host = await openPage('automation');
  const origFetch = globalThis.fetch;
  const origWsId = app.wsId;
  const seenHosts = [];
  const json = (obj) => Promise.resolve({ ok: true, status: 200, headers: new Map(), text: async () => JSON.stringify(obj) });
  globalThis.fetch = (url, init) => {
    const pathname = new URL(url, location.origin).pathname;
    if (pathname.endsWith('/checkpoints') && (!init?.method || init.method === 'GET')) {
      const target = pathname.includes('/hosts/other/') ? 'other' : 'self';
      seenHosts.push(target);
      // Host 'self' has 1 checkpoint; host 'other' has 0 checkpoints for the same bare wsId.
      return json(target === 'self' ? [{ id: 'cp-self' }] : []);
    }
    if (pathname.endsWith('/checkpoints') && init?.method === 'POST') {
      return json({ checkpoint: { id: 'cp-new', repos: [{ name: 'r' }], files: 1 } });
    }
    return origFetch(url, init);
  };
  try {
    app.wsId = 'shared-ws';
    app.checkpointSynced = true;
    app.checkpointHintAnswered = false;
    app.settings.checkpointAuto = false;
    app.agentsByWs.bound('self').set('shared-ws', [{ run: 'r-self', edited: true, terminal: 't1' }]);
    app.agentsByWs.bound('other').set('shared-ws', [{ run: 'r-other', edited: true, terminal: 't1' }]);

    // Trigger maybeAutoHint on 'self' -> populates checkpointCounts for ('self', 'shared-ws') = 1.
    bus.emit('agents', { wsID: 'shared-ws' });
    await settle();
    assert.deepEqual(seenHosts, ['self']);

    // Switch to 'other' with the SAME bare wsId 'shared-ws': must NOT reuse 'self' cache entry.
    await switchHost(host, 'other');
    app.wsId = 'shared-ws';
    app.checkpointSynced = true;
    app.checkpointHintAnswered = false;
    app.settings.checkpointAuto = false;
    bus.emit('agents', { wsID: 'shared-ws' });
    await settle();
    assert.deepEqual(seenHosts, ['self', 'other'], 'other host fetches its own checkpoint count for colliding wsId');

    // Creating a checkpoint for 'self' while active host is 'other' keeps per-host counts isolated.
    await createCheckpoint({ id: 'shared-ws', hostID: 'self' }, { silent: true });
    assert.deepEqual(seenHosts, ['self', 'other']);
  } finally {
    app.wsId = origWsId;
    app.agentsByWs.bound('self').delete('shared-ws');
    app.agentsByWs.bound('other').delete('shared-ws');
    globalThis.fetch = origFetch;
    await closePage(host);
  }
});

test('fileRows and openPlan guard createImageDiff on row collapse and modal close and destroy open views', async () => {
  const src = fs.readFileSync(new URL('../../js/checkpoints.js', import.meta.url), 'utf8');
  const start = src.indexOf('const DIFF_LINES = 400;');
  const end = src.indexOf('\nfunction skippedList(', start);
  assert.ok(start > 0 && end > start);

  let created = 0, destroyed = 0;
  const pendingDiffs = [];
  const makeEl = (tag = 'div', attrs = {}, ...kids) => {
    const el = new El(tag);
    if (attrs && (typeof attrs !== 'object' || attrs.nodeType || Array.isArray(attrs))) { kids.unshift(attrs); attrs = {}; }
    for (const [k, v] of Object.entries(attrs || {})) {
      if (v == null || v === false) continue;
      if (k === 'dataset') Object.assign(el.dataset, v);
      else if (k.startsWith('on') && typeof v === 'function') el[k] = v;
      else el.setAttribute(k, v === true ? '' : v);
    }
    for (const k of kids.flat(Infinity)) if (k != null && k !== false) el.append(k);
    el.replaceWith = function (next) {
      const p = this.parentNode;
      if (!p) return;
      p.insertBefore(next, this);
      p.removeChild(this);
    };
    return el;
  };
  const ctx = vm.createContext({
    URLSearchParams,
    h: (spec, ...args) => makeEl(spec.split('.')[0] || 'div', ...args),
    ensureStylesheet() {},
    asset: (x) => x,
    activeHostID: () => 'host-a',
    clientFor: () => ({ path: (p) => p, fetchRouted: async () => ({ ok: true, blob: async () => ({}) }) }),
    fileURL: ({ path }) => `/api/image?path=${path}`,
    mediaURL: (u) => u,
    isImagePath: () => true,
    groupByDir: (items) => [{ dir: '', files: items }],
    apiFor: () => ({
      checkpointDiff: () => new Promise((resolve) => { pendingDiffs.push(resolve); }),
    }),
    createImageDiff: () => {
      created++;
      const view = { el: new El('div'), destroyed: false, destroy() { if (!this.destroyed) { this.destroyed = true; destroyed++; } } };
      return view;
    },
  });
  const fileRows = vm.runInContext(`${src.slice(start, end)}\nfileRows`, ctx);

  const imgScope = { views: new Set(), closed: false };
  const disposeImgScope = () => {
    if (imgScope.closed) return;
    imgScope.closed = true;
    for (const v of imgScope.views) v.destroy();
    imgScope.views.clear();
  };
  const sel = { boxes: new Map(), dirs: [], selected: new Set(['img.png']), changed() {} };
  const rowsEl = fileRows(
    { id: 'ws1', hostID: 'host-a' },
    { id: 'cp1' },
    '/repo',
    [{ path: '/repo/img.png', rel: 'img.png' }],
    'rewrite',
    sel,
    imgScope,
  );
  const nameBtn = all(rowsEl).find((el) => el.tagName === 'BUTTON');
  assert.ok(nameBtn);

  // 1. Expand -> collapse BEFORE checkpointDiff resolves: createImageDiff must NOT be called.
  const p1 = nameBtn.onclick();
  assert.equal(pendingDiffs.length, 1);
  await nameBtn.onclick(); // collapse while in flight
  pendingDiffs.shift()({ image: true, before: true, after: true });
  await p1;
  assert.equal(created, 0, 'collapsed row must never allocate createImageDiff');
  assert.equal(imgScope.views.size, 0);

  // 2. Expand -> resolve while open -> collapse: allocates 1 view and destroys + removes it on collapse.
  const p2 = nameBtn.onclick();
  pendingDiffs.shift()({ image: true, before: true, after: true });
  await p2;
  assert.equal(created, 1);
  assert.equal(imgScope.views.size, 1);
  await nameBtn.onclick(); // collapse open image diff
  assert.equal(destroyed, 1, 'row collapse destroys image diff view');
  assert.equal(imgScope.views.size, 0, 'row collapse removes view from imgScope.views');

  // 3. Expand -> close modal (onDispose) BEFORE checkpointDiff resolves: createImageDiff must NOT be called!
  const p3 = nameBtn.onclick();
  assert.equal(pendingDiffs.length, 1);
  disposeImgScope();
  pendingDiffs.shift()({ image: true, before: true, after: true });
  await p3;
  assert.equal(created, 1, 'post-close checkpointDiff response must never allocate createImageDiff');
  assert.equal(imgScope.views.size, 0);
});
